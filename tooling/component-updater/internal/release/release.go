// Copyright 2026 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package release orchestrates one component version bump as its own pull
// request: verify a clean checkout at the base commit, update the component,
// render the configuration, then publish the change set through the
// component-updater publish package.
package release

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Azure/ARO-HCP/tooling/component-updater/internal/output"
	"github.com/Azure/ARO-HCP/tooling/component-updater/internal/publish"
	"github.com/Azure/ARO-HCP/tooling/component-updater/internal/updater"
)

// Request describes one component publication.
type Request struct {
	Component  string
	Repo       string
	Base       string
	BaseCommit string
	HeadRepo   string
	// BaseRepo is the repository the pull request targets; empty means the
	// head repository.
	BaseRepo      string
	Branch        string
	Title         string
	Marker        string
	CommitMessage string
	GitName       string
	GitEmail      string
	Actor         string
	ArtifactDir   string
	JobURL        string
	DryRun        bool
	AllowedPaths  *regexp.Regexp
}

// Git prepares the checkout and reports the paths a run produced.
type Git interface {
	Reset(ctx context.Context, revision string) error
	// Anchor verifies the base commit is on the current tip of the base
	// branch in the base repository, before any write work runs.
	Anchor(ctx context.Context, repository, ref, revision string) error
	ChangedPaths(ctx context.Context) ([]string, error)
}

// Updater resolves and writes the component's version bump.
type Updater interface {
	Update(ctx context.Context) ([]updater.ComponentResult, error)
}

// Renderer runs the repository render targets.
type Renderer interface {
	Render(ctx context.Context) error
}

// Publisher commits the change set and returns the pull request URL, its
// head, a human-readable detail and what the publication did.
type Publisher interface {
	Publish(ctx context.Context, input publish.Input) (url, headSHA, detail string, outcome Outcome, err error)
}

// Outcome describes what a publication did.
type Outcome int

const (
	// Published reports a new or updated proposal that carries the update.
	Published Outcome = iota
	// Unchanged reports a proposal that already carried the change set.
	Unchanged
	// Held reports a proposal left untouched because it is held, which may not
	// carry the update.
	Held
	// NeedsAttention reports a proposal whose retest budget is exhausted on a
	// failing head: a human must look before the component can move again.
	NeedsAttention
)

// Dependencies are the injected operations of a run. NewUpdater runs after
// the checkout verification, so the configuration is read after the reset
// restored it.
type Dependencies struct {
	Git        Git
	NewUpdater func(ctx context.Context) (Updater, error)
	Renderer   Renderer
	Publisher  Publisher
	Now        func() time.Time
}

// Result reports what a run produced.
type Result struct {
	NoChanges bool
	// Blocked reports a discovery that found a candidate but at least one
	// region refuses it for a reason a human must resolve (an upgrade-path
	// gap or a constraint refusal). A blocked run is always a NoChanges run.
	Blocked bool
	// NeedsAttention reports a proposal whose automatic retest budget is
	// exhausted on a failing head.
	NeedsAttention bool
	// Paused reports a component whose automatic updates are paused in the
	// component-updater configuration.
	Paused bool
	// Held reports a proposal left untouched because it is held, which may
	// not carry the update.
	Held    bool
	DryRun  bool
	URL     string
	HeadSHA string
	// Detail carries human-readable context for an outcome, such as the
	// failing checks behind a needs-attention result.
	Detail  string
	Results []updater.ComponentResult
}

// BlockedDetail returns the discovery detail of the first blocked component
// result, or the empty string when the run is not blocked.
func (r Result) BlockedDetail() string {
	for _, result := range r.Results {
		if result.Blocked {
			return result.Detail
		}
	}
	return ""
}

// report is the JSON artifact a run writes when a directory is set.
type report struct {
	Component      string                    `json:"component"`
	Revision       string                    `json:"revision"`
	BaseBranch     string                    `json:"baseBranch"`
	HeadBranch     string                    `json:"headBranch"`
	HeadSHA        string                    `json:"headSHA,omitempty"`
	GeneratedAt    string                    `json:"generatedAt"`
	JobURL         string                    `json:"jobUrl,omitempty"`
	URL            string                    `json:"url,omitempty"`
	DryRun         bool                      `json:"dryRun"`
	NoChanges      bool                      `json:"noChanges"`
	Blocked        bool                      `json:"blocked,omitempty"`
	NeedsAttention bool                      `json:"needsAttention,omitempty"`
	Paused         bool                      `json:"paused,omitempty"`
	Held           bool                      `json:"held,omitempty"`
	Error          string                    `json:"error,omitempty"`
	Detail         string                    `json:"detail,omitempty"`
	Results        []updater.ComponentResult `json:"results"`
}

// Run executes one component: verify the checkout, anchor the base, update,
// render, publish, then report. The JSON report is written on every exit
// where results exist, and a report failure never masks the run error.
func Run(ctx context.Context, request Request, deps Dependencies) (Result, error) {
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	result, err := run(ctx, request, deps, now)
	if err == nil || len(result.Results) > 0 {
		if writeErr := writeArtifacts(request, result, err, now().UTC()); writeErr != nil && err == nil {
			return result, fmt.Errorf("write the %s report: %w", request.Component, writeErr)
		}
	}
	return result, err
}

// run executes the release lifecycle; Run wraps it with the report.
func run(ctx context.Context, request Request, deps Dependencies, now func() time.Time) (Result, error) {
	if request.AllowedPaths == nil {
		return Result{}, fmt.Errorf("an allowed path pattern is required")
	}
	if deps.Git == nil || deps.NewUpdater == nil || deps.Renderer == nil || deps.Publisher == nil {
		return Result{}, fmt.Errorf("all release dependencies are required")
	}
	baseRepo := request.BaseRepo
	if baseRepo == "" {
		baseRepo = request.HeadRepo
	}
	if err := deps.Git.Reset(ctx, request.BaseCommit); err != nil {
		return Result{}, fmt.Errorf("reset the checkout: %w", err)
	}
	if err := deps.Git.Anchor(ctx, baseRepo, request.Base, request.BaseCommit); err != nil {
		return Result{}, fmt.Errorf("anchor the %s base: %w", request.Component, err)
	}
	updater, err := deps.NewUpdater(ctx)
	if err != nil {
		return Result{}, fmt.Errorf("prepare the %s updater: %w", request.Component, err)
	}
	results, err := updater.Update(ctx)
	if err != nil {
		return Result{Results: results}, fmt.Errorf("update the %s component: %w", request.Component, err)
	}

	updated := false
	paused := false
	for _, result := range results {
		if result.Updated {
			updated = true
		}
		if result.Paused {
			paused = true
		}
	}
	if !updated {
		// Paused, blocked or no eligible update: nothing to render or
		// publish. A dirty tree at the base commit is pre-existing render
		// drift that must not ship as a bump pull request.
		changes, err := deps.Git.ChangedPaths(ctx)
		if err != nil {
			return Result{Results: results}, fmt.Errorf("list the %s changes: %w", request.Component, err)
		}
		if len(changes) > 0 {
			return Result{Results: results}, fmt.Errorf("no component was updated but the tree changed; the base commit's rendered configuration is stale — rerun make -C config materialize on a clean base and commit the result")
		}
		return Result{NoChanges: true, Blocked: blockedResult(results), Paused: paused, Results: results}, nil
	}

	if err := deps.Renderer.Render(ctx); err != nil {
		return Result{Results: results}, fmt.Errorf("render the %s component: %w", request.Component, err)
	}
	changes, err := deps.Git.ChangedPaths(ctx)
	if err != nil {
		return Result{Results: results}, fmt.Errorf("list the %s changes: %w", request.Component, err)
	}
	if len(changes) == 0 {
		// The updater reported a write that produced no difference.
		return Result{NoChanges: true, Results: results}, nil
	}
	paths, err := publishablePaths(changes, request.AllowedPaths)
	if err != nil {
		return Result{Results: results}, fmt.Errorf("validate the %s changes: %w", request.Component, err)
	}
	body := renderBody(request, results, now().UTC())

	url, headSHA, detail, outcome, err := deps.Publisher.Publish(ctx, publish.Input{
		Repo:          request.Repo,
		Base:          request.Base,
		BaseCommit:    request.BaseCommit,
		HeadRepo:      request.HeadRepo,
		BaseRepo:      request.BaseRepo,
		Branch:        request.Branch,
		Title:         request.Title,
		Marker:        request.Marker,
		CommitMessage: request.CommitMessage,
		GitName:       request.GitName,
		GitEmail:      request.GitEmail,
		Actor:         request.Actor,
		Paths:         paths,
		Body:          body,
		DryRun:        request.DryRun,
	})
	if err != nil {
		return Result{Results: results}, fmt.Errorf("publish the %s component: %w", request.Component, err)
	}

	result := Result{URL: url, HeadSHA: headSHA, Detail: detail, DryRun: request.DryRun, Results: results}
	switch outcome {
	case Held:
		// A held proposal may carry an older tree, so do not report the
		// update as present.
		result.NoChanges = true
		result.Held = true
	case Unchanged:
		result.NoChanges = true
	case NeedsAttention:
		result.NoChanges = true
		result.NeedsAttention = true
	}
	return result, nil
}

// blockedResult reports whether a discovery deferred the update because a
// region refuses the candidate.
func blockedResult(results []updater.ComponentResult) bool {
	for _, result := range results {
		if result.Blocked {
			return true
		}
	}
	return false
}

// publishablePaths rejects any change outside the allowed pattern.
func publishablePaths(changes []string, allowed *regexp.Regexp) ([]string, error) {
	paths := make([]string, 0, len(changes))
	for _, path := range changes {
		if !allowed.MatchString(path) {
			return nil, fmt.Errorf("unexpected change outside the component outputs: %s", path)
		}
		paths = append(paths, path)
	}
	return paths, nil
}

// renderBody builds the pull request body for one component.
func renderBody(request Request, results []updater.ComponentResult, generated time.Time) []byte {
	var body strings.Builder
	fmt.Fprintf(&body, "This automated PR updates the %s component version in ARO-HCP.\n\n", request.Component)
	body.WriteString(output.FormatMarkdownTable(results))
	fmt.Fprintf(&body, "\n---\n**Component:** %s\n", request.Component)
	if request.JobURL != "" {
		fmt.Fprintf(&body, "**Generated by:** [component-updater](%s)\n", request.JobURL)
	}
	fmt.Fprintf(&body, "**Generated at:** %s\n", generated.Format(time.RFC3339))
	fmt.Fprintf(&body, "**Rollback:** upgrade-only. Before rollout, close or revert this PR; after rollout, recovery follows the operational runbooks, not a configuration downgrade.\n")
	fmt.Fprintf(&body, "**Evidence:** the region table above is the pre-merge validation; rollout validation runs post-merge via the dev-ci and global postsubmits.\n")
	return []byte(body.String())
}

// writeArtifacts writes the JSON report when a directory is set. The run
// error, when there is one, rides along so the artifact is self-describing.
func writeArtifacts(request Request, result Result, runErr error, generated time.Time) error {
	if request.ArtifactDir == "" {
		return nil
	}
	errorText := ""
	if runErr != nil {
		errorText = runErr.Error()
	}
	encoded, err := json.MarshalIndent(report{
		Component:      request.Component,
		Revision:       request.BaseCommit,
		BaseBranch:     request.Base,
		HeadBranch:     request.Branch,
		HeadSHA:        result.HeadSHA,
		GeneratedAt:    generated.Format(time.RFC3339),
		JobURL:         request.JobURL,
		URL:            result.URL,
		DryRun:         request.DryRun,
		NoChanges:      result.NoChanges,
		Blocked:        result.Blocked,
		NeedsAttention: result.NeedsAttention,
		Paused:         result.Paused,
		Held:           result.Held,
		Error:          errorText,
		Detail:         result.Detail,
		Results:        result.Results,
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode the report: %w", err)
	}
	// The checkout clean may have removed a directory created earlier.
	if err := os.MkdirAll(request.ArtifactDir, 0o755); err != nil {
		return fmt.Errorf("create the report directory: %w", err)
	}
	path := filepath.Join(request.ArtifactDir, "component-update-report.json")
	if err := os.WriteFile(path, append(encoded, '\n'), 0o644); err != nil {
		return fmt.Errorf("write the report: %w", err)
	}
	return nil
}
