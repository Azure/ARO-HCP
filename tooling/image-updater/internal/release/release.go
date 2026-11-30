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
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Azure/ARO-HCP/tooling/image-updater/internal/output"
	"github.com/Azure/ARO-HCP/tooling/image-updater/internal/publish"
	"github.com/Azure/ARO-HCP/tooling/image-updater/internal/summary"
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

// Publisher commits the change set and returns the pull request URL.
type Publisher interface {
	Publish(ctx context.Context, input publish.Input) (string, error)
}

// Dependencies are the injected operations of a run.
type Dependencies struct {
	Git       Git
	Updater   Updater
	Renderer  Renderer
	Publisher Publisher
	Now       func() time.Time
}

// Request describes one bundle publication.
type Request struct {
	Bundle        string
	Groups        []string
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
	URL        string
	Components int
}

// Run executes one bundle: reset, update, render, publish, then report.
func Run(ctx context.Context, request Request, deps Dependencies) (Result, error) {
	if request.AllowedPaths == nil {
		return Result{}, fmt.Errorf("an allowed path pattern is required")
	}
	if deps.Git == nil || deps.Updater == nil || deps.Renderer == nil || deps.Publisher == nil {
		return Result{}, fmt.Errorf("all release dependencies are required")
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}

	if err := deps.Git.Reset(ctx, request.BaseCommit); err != nil {
		return Result{}, fmt.Errorf("reset the checkout: %w", err)
	}
	if err := deps.Updater.Update(ctx); err != nil {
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
		return Result{NoChanges: true}, nil
	}
	paths, err := publishablePaths(changes, request.AllowedPaths)
	if err != nil {
		return Result{}, fmt.Errorf("validate the %s changes: %w", request.Bundle, err)
	}
	updates, err := readUpdates(request.UpdatesPath)
	if err != nil {
		return Result{}, err
	}
	body := renderBody(request, updates, now().UTC())

	url, err := deps.Publisher.Publish(ctx, publish.Input{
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
		Paths:         paths,
		Body:          body,
		DryRun:        request.DryRun,
	})
	if err != nil {
		return Result{}, fmt.Errorf("publish the %s bundle: %w", request.Bundle, err)
	}

	result := Result{URL: url, Components: changedComponents(updates)}
	if err := writeArtifacts(request, updates, url, now().UTC()); err != nil {
		return result, fmt.Errorf("write the %s artifacts: %w", request.Bundle, err)
	}
	return result, nil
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

// readUpdates parses the update results file.
func readUpdates(path string) ([]summary.Update, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read the update results %s: %w", path, err)
	}
	var results []output.UpdateResult
	if err := json.Unmarshal(data, &results); err != nil {
		return nil, fmt.Errorf("parse the update results %s: %w", path, err)
	}
	updates := make([]summary.Update, 0, len(results))
	for _, result := range results {
		updates = append(updates, summary.Update{
			Name:      result.Name,
			OldDigest: result.OldDigest,
			NewDigest: result.NewDigest,
			Tag:       result.Tag,
			Date:      result.Date,
			Status:    result.Status,
		})
	}
	return updates, nil
}

// changedComponents counts the reported components that changed.
func changedComponents(updates []summary.Update) int {
	changed := 0
	for _, update := range updates {
		if update.Status != "unchanged" {
			changed++
		}
	}
	return changed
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
	fmt.Fprintf(&body, "**Schedule:** Monday through Friday at 2 AM UTC\n")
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
		UpdatedComponents: changedComponents(updates),
		PullRequest:       pullRequest(url),
	}

	var page strings.Builder
	if err := summary.RenderHTML(&page, report); err != nil {
		return err
	}
	if err := summary.WriteArtifact(fmt.Sprintf("%s/image-updater-%s.html", request.ArtifactDir, request.Bundle), []byte(page.String())); err != nil {
		return err
	}

	var encoded strings.Builder
	if err := summary.EncodeJSON(&encoded, report); err != nil {
		return err
	}
	return summary.WriteArtifact(fmt.Sprintf("%s/image-updater-%s.json", request.ArtifactDir, request.Bundle), []byte(encoded.String()))
}

// pullRequest derives the pull request identity from its URL.
func pullRequest(url string) summary.PullRequest {
	if url == "" {
		return summary.PullRequest{}
	}
	number := 0
	trimmed := strings.TrimSuffix(url, "/")
	if index := strings.LastIndex(trimmed, "/"); index >= 0 {
		if parsed, err := strconv.Atoi(trimmed[index+1:]); err == nil {
			number = parsed
		}
	}
	return summary.PullRequest{Number: number, URL: url}
}
