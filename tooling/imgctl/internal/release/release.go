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

// Package release publishes one bundle of image digest updates as its own pull
// request.
package release

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/Azure/ARO-HCP/tooling/imgctl/internal/publish"
	"github.com/Azure/ARO-HCP/tooling/imgctl/internal/summary"
)

// Git prepares the checkout and reports the paths a run produced.
type Git interface {
	Reset(ctx context.Context, revision string) error
	ChangedPaths(ctx context.Context) ([]string, error)
}

// Updater resolves and writes the bundle's digests.
type Updater interface {
	Update(ctx context.Context) error
}

// Renderer runs the repository render targets.
type Renderer interface {
	Render(ctx context.Context) error
}

// Outcome describes what a publication did.
type Outcome int

const (
	// Published reports a new or updated proposal that carries the updates.
	Published Outcome = iota
	// Unchanged reports a proposal that already carried the rendered tree.
	Unchanged
	// Held reports a proposal left untouched because it is held, which may not
	// carry the rendered updates.
	Held
	// Closed reports a held proposal closed as superseded; a fresh proposal
	// opens on the next run if the registry state still differs. Treated like
	// Held for artifact reporting so the summary does not claim updates landed.
	Closed
)

// Publisher commits the change set and returns the pull request URL and what
// the publication did.
type Publisher interface {
	Publish(ctx context.Context, input publish.Input) (url string, outcome Outcome, err error)
	Retire(ctx context.Context, input publish.Input) (bool, error)
}

// Dependencies are the injected operations of a run. NewUpdater runs after the
// checkout reset, so the YAML editors read the restored files.
type Dependencies struct {
	Git        Git
	NewUpdater func(ctx context.Context) (Updater, error)
	Renderer   Renderer
	Publisher  Publisher
	Now        func() time.Time
}

// Request describes one bundle publication.
type Request struct {
	Bundle        string
	Repo          string
	Base          string
	BaseCommit    string
	HeadRepo      string
	Branch        string
	Title         string
	Marker        string
	CommitMessage string
	GitName       string
	GitEmail      string
	Actor         string
	UpdatesPath   string
	ArtifactDir   string
	JobURL        string
	Prebuilt      bool
	DryRun        bool
	AllowedPaths  *regexp.Regexp
}

// Result reports what a run produced.
type Result struct {
	NoChanges  bool
	DryRun     bool
	URL        string
	Components int
}

// Run executes one bundle: reset, update, render, publish, then report.
func Run(ctx context.Context, request Request, deps Dependencies) (Result, error) {
	if request.AllowedPaths == nil {
		return Result{}, fmt.Errorf("an allowed path pattern is required")
	}
	if deps.Git == nil || deps.NewUpdater == nil || deps.Renderer == nil || deps.Publisher == nil {
		return Result{}, fmt.Errorf("all release dependencies are required")
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}

	if err := deps.Git.Reset(ctx, request.BaseCommit); err != nil {
		return Result{}, fmt.Errorf("reset the checkout: %w", err)
	}
	updater, err := deps.NewUpdater(ctx)
	if err != nil {
		return Result{}, fmt.Errorf("prepare the %s updater: %w", request.Bundle, err)
	}
	if err := updater.Update(ctx); err != nil {
		return Result{}, fmt.Errorf("update the %s bundle: %w", request.Bundle, err)
	}
	if err := deps.Renderer.Render(ctx); err != nil {
		return Result{}, fmt.Errorf("render the %s bundle: %w", request.Bundle, err)
	}
	changes, err := deps.Git.ChangedPaths(ctx)
	if err != nil {
		return Result{}, fmt.Errorf("list the %s changes: %w", request.Bundle, err)
	}
	if len(changes) == 0 {
		if !request.DryRun {
			if _, err := deps.Publisher.Retire(ctx, retireInput(request)); err != nil {
				return Result{NoChanges: true}, fmt.Errorf("retire the %s proposal: %w", request.Bundle, err)
			}
		}
		// Report the empty result directly: the results file may still hold a
		// previous run's changes.
		if err := writeArtifacts(request, []summary.Update{}, "", now().UTC()); err != nil {
			return Result{NoChanges: true}, fmt.Errorf("write the %s artifacts: %w", request.Bundle, err)
		}
		return Result{NoChanges: true}, nil
	}
	paths, err := publishablePaths(changes, request.AllowedPaths)
	if err != nil {
		return Result{}, fmt.Errorf("validate the %s changes: %w", request.Bundle, err)
	}
	updates, err := summary.ReadUpdates(request.UpdatesPath)
	if err != nil {
		return Result{}, err
	}
	body := renderBody(request, updates, now().UTC())

	url, outcome, err := deps.Publisher.Publish(ctx, publish.Input{
		Repo:          request.Repo,
		Base:          request.Base,
		BaseCommit:    request.BaseCommit,
		HeadRepo:      request.HeadRepo,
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
		return Result{}, fmt.Errorf("publish the %s bundle: %w", request.Bundle, err)
	}

	result := Result{URL: url, DryRun: request.DryRun}
	if outcome == Held || outcome == Closed {
		// The held proposal may carry an older tree, so do not report the
		// rendered updates as present. A closed proposal is not a ready
		// proposal: report no URL so run automation does not announce it.
		if outcome == Closed {
			result.URL = ""
		}
		result.NoChanges = true
		if err := writeArtifacts(request, []summary.Update{}, url, now().UTC()); err != nil {
			return result, fmt.Errorf("write the %s artifacts: %w", request.Bundle, err)
		}
		return result, nil
	}
	result.Components = summary.ChangedComponents(updates)
	if outcome == Unchanged {
		result.NoChanges = true
	}
	if err := writeArtifacts(request, updates, url, now().UTC()); err != nil {
		return result, fmt.Errorf("write the %s artifacts: %w", request.Bundle, err)
	}
	return result, nil
}

// retireInput builds the proposal identity for an empty bundle.
func retireInput(request Request) publish.Input {
	return publish.Input{
		Repo:     request.Repo,
		Base:     request.Base,
		HeadRepo: request.HeadRepo,
		Branch:   request.Branch,
		Marker:   request.Marker,
		Actor:    request.Actor,
	}
}

// publishablePaths rejects any change outside the allowed pattern.
func publishablePaths(changes []string, allowed *regexp.Regexp) ([]string, error) {
	paths := make([]string, 0, len(changes))
	for _, path := range changes {
		if !allowed.MatchString(path) {
			return nil, fmt.Errorf("unexpected change outside the digest outputs: %s", path)
		}
		paths = append(paths, path)
	}
	return paths, nil
}

// renderBody builds the pull request body for one bundle.
func renderBody(request Request, updates []summary.Update, generated time.Time) []byte {
	var body strings.Builder
	fmt.Fprintf(&body, "This automated PR updates the %s image digests in ARO-HCP to the latest versions from registries.\n\n", request.Bundle)
	var table strings.Builder
	if err := summary.RenderMarkdown(&table, summary.Report{Updates: updates}); err != nil {
		fmt.Fprintf(&body, "The update table could not be rendered: %v\n", err)
	} else {
		body.WriteString(table.String())
	}
	fmt.Fprintf(&body, "\n---\n**Bundle:** %s\n", request.Bundle)
	if request.JobURL != "" {
		fmt.Fprintf(&body, "**Generated by:** [%s](%s)\n", "image-updater", request.JobURL)
	}
	fmt.Fprintf(&body, "**Generated at:** %s\n", generated.Format(time.RFC3339))
	return []byte(body.String())
}

// writeArtifacts renders the card and the JSON report when a directory is set.
func writeArtifacts(request Request, updates []summary.Update, url string, generated time.Time) error {
	if request.ArtifactDir == "" {
		return nil
	}
	templatizeSource := "built from source"
	if request.Prebuilt {
		templatizeSource = "prebuilt from the image"
	}
	report := summary.Report{
		Revision:          request.BaseCommit,
		Branch:            request.Base,
		Bundle:            request.Bundle,
		TemplatizeSource:  templatizeSource,
		GeneratedAt:       generated.Format(time.RFC3339),
		JobURL:            request.JobURL,
		Updates:           updates,
		UpdatedComponents: summary.ChangedComponents(updates),
		PullRequest:       summary.PullRequestFromURL(url),
	}

	var page strings.Builder
	if err := summary.RenderHTML(&page, report); err != nil {
		return fmt.Errorf("render the %s summary: %w", request.Bundle, err)
	}
	if err := summary.WriteArtifact(fmt.Sprintf("%s/imgctl-update-summary-%s.html", request.ArtifactDir, request.Bundle), []byte(page.String())); err != nil {
		return fmt.Errorf("write the %s HTML summary: %w", request.Bundle, err)
	}

	var encoded strings.Builder
	if err := summary.EncodeJSON(&encoded, report); err != nil {
		return fmt.Errorf("encode the %s summary: %w", request.Bundle, err)
	}
	return summary.WriteArtifact(fmt.Sprintf("%s/imgctl-update-summary-%s.json", request.ArtifactDir, request.Bundle), []byte(encoded.String()))
}
