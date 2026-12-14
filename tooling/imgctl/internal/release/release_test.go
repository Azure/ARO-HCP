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

package release

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Azure/ARO-HCP/tooling/imgctl/internal/publish"
)

type fakeGit struct {
	resetTo    string
	changes    []string
	resetErr   error
	changesErr error
}

func (g *fakeGit) Reset(_ context.Context, revision string) error {
	g.resetTo = revision
	return g.resetErr
}

func (g *fakeGit) ChangedPaths(context.Context) ([]string, error) {
	if g.changesErr != nil {
		return nil, g.changesErr
	}
	return g.changes, nil
}

type fakeUpdater struct {
	called bool
	err    error
}

func (u *fakeUpdater) Update(context.Context) error {
	u.called = true
	return u.err
}

type fakeRenderer struct {
	called bool
	err    error
}

func (r *fakeRenderer) Render(context.Context) error {
	r.called = true
	return r.err
}

type fakePublisher struct {
	input        publish.Input
	url          string
	outcome      Outcome
	err          error
	called       bool
	retired      bool
	retireErr    error
	retireCalled bool
	retireInput  publish.Input
}

// Retire records the retired proposal request.
func (p *fakePublisher) Retire(_ context.Context, input publish.Input) (bool, error) {
	p.retireCalled = true
	p.retireInput = input
	return p.retired, p.retireErr
}

func (p *fakePublisher) Publish(_ context.Context, input publish.Input) (string, Outcome, error) {
	p.called = true
	p.input = input
	return p.url, p.outcome, p.err
}

const testUpdates = `[
  {"name": "hypershift", "old_digest": "sha256:1111", "new_digest": "sha256:2222", "tag": "v1", "date": "2026-11-30 09:12", "status": "updated"},
  {"name": "thanos", "old_digest": "sha256:3333", "new_digest": "sha256:3333", "status": "unchanged"}
]`

// testRequest returns a request with one allowed path and a temporary artifact dir.
func testRequest(t *testing.T) Request {
	t.Helper()
	updatesPath := filepath.Join(t.TempDir(), "updates.json")
	if err := os.WriteFile(updatesPath, []byte(testUpdates), 0o600); err != nil {
		t.Fatalf("failed to write updates: %v", err)
	}
	return Request{
		Bundle:        "control-plane",
		Base:          "main",
		BaseCommit:    "0123456789abcdef0123456789abcdef01234567",
		HeadRepo:      "Azure/ARO-HCP",
		Branch:        "bot/image-updater-control-plane",
		Title:         "chore: update control-plane image digests",
		Marker:        "<!-- aro-hcp-image-updater-control-plane -->",
		CommitMessage: "chore: update control-plane image digests",
		GitName:       "bot",
		GitEmail:      "bot@example.com",
		Actor:         "aro-hcp-robot[bot]",
		UpdatesPath:   updatesPath,
		ArtifactDir:   t.TempDir(),
		AllowedPaths:  regexp.MustCompile(`^(config/.*|tooling/imgctl/config\.yaml)$`),
	}
}

// testDeps returns fakes that succeed by default.
func testDeps() (*fakeGit, *fakeUpdater, *fakeRenderer, *fakePublisher) {
	return &fakeGit{changes: []string{"config/config.yaml"}}, &fakeUpdater{}, &fakeRenderer{}, &fakePublisher{url: "https://github.com/Azure/ARO-HCP/pull/42"}
}

// depsFor wires the fakes into release dependencies.
func depsFor(git *fakeGit, updater *fakeUpdater, renderer *fakeRenderer, publisher *fakePublisher) Dependencies {
	return Dependencies{
		Git:       git,
		Renderer:  renderer,
		Publisher: publisher,
		NewUpdater: func(context.Context) (Updater, error) {
			return updater, nil
		},
	}
}

// TestRunPublishesBundle covers the happy path.
func TestRunPublishesBundle(t *testing.T) {
	request := testRequest(t)
	git, updater, renderer, publisher := testDeps()
	now := func() time.Time { return time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC) }
	deps := depsFor(git, updater, renderer, publisher)
	deps.Now = now

	result, err := Run(context.Background(), request, deps)
	if err != nil {
		t.Fatalf("Run returned an error: %v", err)
	}
	if result.URL != "https://github.com/Azure/ARO-HCP/pull/42" {
		t.Fatalf("result URL is %q", result.URL)
	}
	if result.Components != 1 {
		t.Fatalf("result components is %d", result.Components)
	}
	if !updater.called || !renderer.called || !publisher.called {
		t.Fatalf("a dependency was not called: updater=%t renderer=%t publisher=%t", updater.called, renderer.called, publisher.called)
	}
	if git.resetTo != request.BaseCommit {
		t.Fatalf("reset to %q", git.resetTo)
	}
	if publisher.input.Actor != request.Actor {
		t.Fatalf("publication actor is %q", publisher.input.Actor)
	}
	if publisher.input.Branch != request.Branch || publisher.input.Marker != request.Marker {
		t.Fatalf("publication identity is %#v", publisher.input)
	}
	body := string(publisher.input.Body)
	for _, want := range []string{"updates the control-plane image digests", "| hypershift |", "**Bundle:** control-plane", "2026-11-30T10:00:00Z"} {
		if !strings.Contains(body, want) {
			t.Fatalf("body does not contain %q: %s", want, body)
		}
	}

	page, err := os.ReadFile(filepath.Join(request.ArtifactDir, "imgctl-update-summary-control-plane.html"))
	if err != nil {
		t.Fatalf("failed to read the card: %v", err)
	}
	if !strings.Contains(string(page), "pull/42") || !strings.Contains(string(page), "bundle <strong>control-plane</strong>") {
		t.Fatalf("card does not carry the bundle and pull request: %s", page)
	}
	report, err := os.ReadFile(filepath.Join(request.ArtifactDir, "imgctl-update-summary-control-plane.json"))
	if err != nil {
		t.Fatalf("failed to read the report: %v", err)
	}
	if !strings.Contains(string(report), `"bundle": "control-plane"`) {
		t.Fatalf("report does not carry the bundle: %s", report)
	}
}

// TestRunSkipsBundleWithoutChanges covers the no-op path.
func TestRunSkipsBundleWithoutChanges(t *testing.T) {
	request := testRequest(t)
	git, updater, renderer, publisher := testDeps()
	git.changes = nil
	publisher.retired = true
	// The results path keeps a changed component from a previous run.

	result, err := Run(context.Background(), request, depsFor(git, updater, renderer, publisher))
	if err != nil {
		t.Fatalf("Run returned an error: %v", err)
	}
	if !result.NoChanges {
		t.Fatalf("result is not a no-op: %#v", result)
	}
	if publisher.called {
		t.Fatalf("publication ran for an empty change set")
	}
	if !publisher.retireCalled || publisher.retireInput.Branch != request.Branch {
		t.Fatalf("obsolete proposal was not retired: %#v", publisher.retireInput)
	}
	for _, name := range []string{"imgctl-update-summary-control-plane.html", "imgctl-update-summary-control-plane.json"} {
		if _, err := os.Stat(filepath.Join(request.ArtifactDir, name)); err != nil {
			t.Fatalf("no-change bundle did not write %s: %v", name, err)
		}
	}
	report, err := os.ReadFile(filepath.Join(request.ArtifactDir, "imgctl-update-summary-control-plane.json"))
	if err != nil {
		t.Fatalf("failed to read the no-change report: %v", err)
	}
	if !strings.Contains(string(report), `"updates": []`) {
		t.Fatalf("no-change report does not carry an empty array: %s", report)
	}
	if !strings.Contains(string(report), `"updated_components": 0`) {
		t.Fatalf("no-change report counts changes: %s", report)
	}
	if strings.Contains(string(report), "hypershift") {
		t.Fatalf("no-change report reused the previous results file: %s", report)
	}
	page, err := os.ReadFile(filepath.Join(request.ArtifactDir, "imgctl-update-summary-control-plane.html"))
	if err != nil {
		t.Fatalf("failed to read the no-change card: %v", err)
	}
	if strings.Contains(string(page), "hypershift") {
		t.Fatalf("no-change card reused the previous results file: %s", page)
	}
}

// TestRunClosedProposalDoesNotReportUpdates covers a held proposal closed as superseded.
func TestRunClosedProposalDoesNotReportUpdates(t *testing.T) {
	request := testRequest(t)
	git, updater, renderer, publisher := testDeps()
	publisher.outcome = Closed
	publisher.url = "https://github.com/Azure/ARO-HCP/pull/42"

	result, err := Run(context.Background(), request, depsFor(git, updater, renderer, publisher))
	if err != nil {
		t.Fatalf("Run returned an error: %v", err)
	}
	if !result.NoChanges || result.Components != 0 {
		t.Fatalf("a closed proposal was reported as published: %#v", result)
	}
	if result.URL != "" {
		t.Fatalf("a closed proposal was reported as ready: %q", result.URL)
	}
}

// TestRunHeldProposalDoesNotReportUpdates covers a held proposal that may not
// carry the rendered digests.
func TestRunHeldProposalDoesNotReportUpdates(t *testing.T) {
	request := testRequest(t)
	git, updater, renderer, publisher := testDeps()
	publisher.outcome = Held
	publisher.url = "https://github.com/Azure/ARO-HCP/pull/42"

	result, err := Run(context.Background(), request, depsFor(git, updater, renderer, publisher))
	if err != nil {
		t.Fatalf("Run returned an error: %v", err)
	}
	if !result.NoChanges || result.Components != 0 {
		t.Fatalf("a held proposal was reported as published: %#v", result)
	}
	if result.URL != publisher.url {
		t.Fatalf("result URL is %q", result.URL)
	}
	report, err := os.ReadFile(filepath.Join(request.ArtifactDir, "imgctl-update-summary-control-plane.json"))
	if err != nil {
		t.Fatalf("failed to read the held report: %v", err)
	}
	if !strings.Contains(string(report), `"updates": []`) || !strings.Contains(string(report), `"updated_components": 0`) {
		t.Fatalf("held report presents unapplied updates: %s", report)
	}
	if strings.Contains(string(report), "hypershift") {
		t.Fatalf("held report presents an unapplied digest: %s", report)
	}
}

// TestRunRejectsUnexpectedPaths covers the allowlist.
func TestRunRejectsUnexpectedPaths(t *testing.T) {
	request := testRequest(t)
	git, updater, renderer, publisher := testDeps()
	git.changes = []string{"dev-infrastructure/modules/x.bicep"}

	_, err := Run(context.Background(), request, depsFor(git, updater, renderer, publisher))
	if err == nil || !strings.Contains(err.Error(), "unexpected change outside the digest outputs") {
		t.Fatalf("error is %v", err)
	}
	if publisher.called {
		t.Fatalf("publication ran with a rejected path")
	}
}

// TestRunStopsOnUpdaterFailure covers dependency failures.
func TestRunStopsOnUpdaterFailure(t *testing.T) {
	tests := []struct {
		name    string
		arrange func(*fakeGit, *fakeUpdater, *fakeRenderer, *fakePublisher)
		wantErr string
	}{
		{
			name:    "reset fails",
			arrange: func(g *fakeGit, _ *fakeUpdater, _ *fakeRenderer, _ *fakePublisher) { g.resetErr = errors.New("boom") },
			wantErr: "reset the checkout",
		},
		{
			name:    "updater fails",
			arrange: func(_ *fakeGit, u *fakeUpdater, _ *fakeRenderer, _ *fakePublisher) { u.err = errors.New("boom") },
			wantErr: "update the control-plane bundle",
		},
		{
			name:    "render fails",
			arrange: func(_ *fakeGit, _ *fakeUpdater, r *fakeRenderer, _ *fakePublisher) { r.err = errors.New("boom") },
			wantErr: "render the control-plane bundle",
		},
		{
			name:    "publish fails",
			arrange: func(_ *fakeGit, _ *fakeUpdater, _ *fakeRenderer, p *fakePublisher) { p.err = errors.New("boom") },
			wantErr: "publish the control-plane bundle",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := testRequest(t)
			git, updater, renderer, publisher := testDeps()
			test.arrange(git, updater, renderer, publisher)

			_, err := Run(context.Background(), request, depsFor(git, updater, renderer, publisher))
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("error %v does not contain %q", err, test.wantErr)
			}
		})
	}
}

// TestRunRejectsMissingDependencies covers the dependency guard.
func TestRunRejectsMissingDependencies(t *testing.T) {
	request := testRequest(t)
	_, err := Run(context.Background(), request, Dependencies{})
	if err == nil || !strings.Contains(err.Error(), "all release dependencies are required") {
		t.Fatalf("error is %v", err)
	}
}

// TestRunPreparesUpdaterAfterReset covers the editor ordering.
func TestRunPreparesUpdaterAfterReset(t *testing.T) {
	request := testRequest(t)
	git, updater, renderer, publisher := testDeps()
	preparedAfterReset := false
	deps := depsFor(git, updater, renderer, publisher)
	deps.NewUpdater = func(context.Context) (Updater, error) {
		preparedAfterReset = git.resetTo == request.BaseCommit
		return updater, nil
	}

	if _, err := Run(context.Background(), request, deps); err != nil {
		t.Fatalf("Run returned an error: %v", err)
	}
	if !preparedAfterReset {
		t.Fatalf("the updater was prepared before the checkout reset")
	}
}

// TestRunReportsUnchangedBranch covers a branch that already holds the change set.
func TestRunReportsUnchangedBranch(t *testing.T) {
	request := testRequest(t)
	git, updater, renderer, publisher := testDeps()
	publisher.outcome = Unchanged
	publisher.url = "https://github.com/Azure/ARO-HCP/pull/42"

	result, err := Run(context.Background(), request, depsFor(git, updater, renderer, publisher))
	if err != nil {
		t.Fatalf("Run returned an error: %v", err)
	}
	if !result.NoChanges {
		t.Fatalf("an unchanged branch was reported as a change: %#v", result)
	}
	if result.URL != publisher.url {
		t.Fatalf("result URL is %q", result.URL)
	}
	for _, name := range []string{"imgctl-update-summary-control-plane.html", "imgctl-update-summary-control-plane.json"} {
		if _, err := os.Stat(filepath.Join(request.ArtifactDir, name)); err != nil {
			t.Fatalf("unchanged bundle did not write %s: %v", name, err)
		}
	}
}

// TestRunDoesNotRetireOnDryRun covers a dry no-change run.
func TestRunDoesNotRetireOnDryRun(t *testing.T) {
	request := testRequest(t)
	request.DryRun = true
	git, updater, renderer, publisher := testDeps()
	git.changes = nil
	if _, err := Run(context.Background(), request, depsFor(git, updater, renderer, publisher)); err != nil {
		t.Fatalf("Run returned an error: %v", err)
	}
	if publisher.retireCalled {
		t.Fatalf("dry run retired a proposal")
	}
}

// TestRunPropagatesRetirementError covers a failed retirement.
func TestRunPropagatesRetirementError(t *testing.T) {
	request := testRequest(t)
	git, updater, renderer, publisher := testDeps()
	git.changes = nil
	publisher.retireErr = errors.New("retire failed")
	if _, err := Run(context.Background(), request, depsFor(git, updater, renderer, publisher)); err == nil {
		t.Fatalf("retirement error was discarded")
	}
}
