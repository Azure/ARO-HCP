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
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Azure/ARO-HCP/tooling/component-updater/internal/publish"
	"github.com/Azure/ARO-HCP/tooling/component-updater/internal/updater"
)

const (
	testComponent = "istio-mesh-revision"
	testBaseSHA   = "dddddddddddddddddddddddddddddddddddddddd"
	testBranch    = "bot/component-updater-istio-mesh-revision"
	testMarker    = "<!-- aro-hcp-component-updater-istio-mesh-revision -->"
)

// fakeGit records reset calls and serves fixed changed paths.
type fakeGit struct {
	calls   []string
	changes []string
	err     error
}

// Reset records the revision the checkout was verified against.
func (g *fakeGit) Reset(_ context.Context, revision string) error {
	g.calls = append(g.calls, "reset:"+revision)
	return g.err
}

// Anchor records the base repository, ref and revision it was asked to
// verify.
func (g *fakeGit) Anchor(_ context.Context, repository, ref, revision string) error {
	g.calls = append(g.calls, "anchor:"+repository+"/"+ref+"@"+revision)
	return g.err
}

// ChangedPaths records the call and returns the fixed paths.
func (g *fakeGit) ChangedPaths(context.Context) ([]string, error) {
	g.calls = append(g.calls, "changed")
	return g.changes, g.err
}

// fakeUpdater serves fixed component results.
type fakeUpdater struct {
	calls   []string
	results []updater.ComponentResult
	err     error
}

// Update records the call and returns the fixed results.
func (u *fakeUpdater) Update(context.Context) ([]updater.ComponentResult, error) {
	u.calls = append(u.calls, "update")
	return u.results, u.err
}

// fakeRenderer records render calls.
type fakeRenderer struct{ calls []string }

// Render records the call.
func (r *fakeRenderer) Render(context.Context) error {
	r.calls = append(r.calls, "render")
	return nil
}

// fakePublisher records publication calls and serves a fixed outcome.
type fakePublisher struct {
	calls   []string
	input   publish.Input
	url     string
	outcome Outcome
	err     error
}

// Publish records the input and returns the fixed outcome.
func (p *fakePublisher) Publish(_ context.Context, input publish.Input) (string, string, string, Outcome, error) {
	p.calls = append(p.calls, "publish")
	p.input = input
	return p.url, "", "", p.outcome, p.err
}

// testAllowedPaths mirrors the production defaultAllowedPaths of the release
// command, so the tests pin what a real run accepts and rejects.
const testAllowedPaths = `^(tooling/component-updater/config\.yaml|config/.*|.*zz_fixture_TestHelmTemplate.*)$`

// testRequest returns one component publication request with allowed paths.
func testRequest(artifactDir string) Request {
	return Request{
		Component:     testComponent,
		Repo:          ".",
		Base:          "main",
		BaseCommit:    testBaseSHA,
		HeadRepo:      "Azure/ARO-HCP",
		Branch:        testBranch,
		Title:         "chore: update " + testComponent,
		Marker:        testMarker,
		CommitMessage: "chore: update " + testComponent,
		GitName:       "aro-hcp-robot[bot]",
		GitEmail:      "aro-hcp-robot[bot]@users.noreply.github.com",
		Actor:         "aro-hcp-robot[bot]",
		ArtifactDir:   artifactDir,
		JobURL:        "https://prow.ci.openshift.org/",
		AllowedPaths:  regexp.MustCompile(testAllowedPaths),
	}
}

// testResults returns one successful component result.
func testResults() []updater.ComponentResult {
	return []updater.ComponentResult{{
		Name:    testComponent,
		Current: "asm-1-30",
		Next:    "asm-1-31",
		Updated: true,
	}}
}

// fixedNow returns a fixed clock.
func fixedNow() time.Time { return time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC) }

// TestRunRequiresDependencies covers the dependency guards.
// TestRunResetsBeforeUpdate covers the ordering: the checkout is verified
// and anchored before the updater is built, so configuration is read after
// the reset restored it.
func TestRunResetsBeforeUpdate(t *testing.T) {
	git := &fakeGit{changes: []string{"config/config.yaml"}}
	updater := &fakeUpdater{results: testResults()}
	var order []string
	deps := Dependencies{
		Git: git,
		NewUpdater: func(context.Context) (Updater, error) {
			order = append(order, "newUpdater")
			return updater, nil
		},
		Renderer:  &fakeRenderer{},
		Publisher: &fakePublisher{url: "https://example.invalid/pr/42", outcome: Published},
		Now:       fixedNow,
	}

	if _, err := Run(context.Background(), testRequest(""), deps); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(git.calls) == 0 || git.calls[0] != "reset:"+testBaseSHA {
		t.Fatalf("first git call = %v, want a reset to the base commit", git.calls)
	}
	if len(order) != 1 || order[0] != "newUpdater" {
		t.Fatalf("updater construction order = %v, want it recorded", order)
	}
	if len(git.calls) < 3 || git.calls[1] != "anchor:Azure/ARO-HCP/main@"+testBaseSHA || git.calls[2] != "changed" {
		t.Errorf("anchor and change listing order = %v, want anchor then changed", git.calls)
	}
}

// TestRunReportsNoChanges covers a run whose update produced no changes.
func TestRunReportsNoChanges(t *testing.T) {
	artifactDir := t.TempDir()
	git := &fakeGit{}
	updater := &fakeUpdater{results: []updater.ComponentResult{{Name: testComponent}}}
	publisher := &fakePublisher{}
	deps := Dependencies{
		Git:        git,
		NewUpdater: func(context.Context) (Updater, error) { return updater, nil },
		Renderer:   &fakeRenderer{},
		Publisher:  publisher,
		Now:        fixedNow,
	}

	result, err := Run(context.Background(), testRequest(artifactDir), deps)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !result.NoChanges {
		t.Error("NoChanges = false, want true")
	}
	if result.URL != "" {
		t.Errorf("URL = %q, want empty", result.URL)
	}
	if len(publisher.calls) != 0 {
		t.Errorf("publisher called %d times, want zero", len(publisher.calls))
	}
	reportPath := filepath.Join(artifactDir, "component-update-report.json")
	data, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("read the report: %v", err)
	}
	var report struct {
		Component string `json:"component"`
		URL       string `json:"url"`
	}
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatalf("decode the report: %v", err)
	}
	if report.Component != testComponent {
		t.Errorf("report component = %q, want %q", report.Component, testComponent)
	}
	if report.URL != "" {
		t.Errorf("report url = %q, want empty", report.URL)
	}
}

// TestRunReportsBlockedComponent covers a discovery that deferred the update
// because a region refuses the candidate: the result carries the blocked
// state and the JSON report says so instead of logging a quiet no-op.
func TestRunReportsBlockedComponent(t *testing.T) {
	const detail = "update deferred: asm-1-31 is not ready in every region"
	artifactDir := t.TempDir()
	git := &fakeGit{}
	updater := &fakeUpdater{results: []updater.ComponentResult{{
		Name:    testComponent,
		Blocked: true,
		Detail:  detail,
	}}}
	publisher := &fakePublisher{}
	deps := Dependencies{
		Git:        git,
		NewUpdater: func(context.Context) (Updater, error) { return updater, nil },
		Renderer:   &fakeRenderer{},
		Publisher:  publisher,
		Now:        fixedNow,
	}

	result, err := Run(context.Background(), testRequest(artifactDir), deps)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !result.NoChanges || !result.Blocked {
		t.Fatalf("Run() = %+v, want a blocked no-change result", result)
	}
	if result.BlockedDetail() != detail {
		t.Fatalf("BlockedDetail() = %q, want %q", result.BlockedDetail(), detail)
	}
	if len(publisher.calls) != 0 {
		t.Errorf("publisher called %d times, want zero", len(publisher.calls))
	}
	data, err := os.ReadFile(filepath.Join(artifactDir, "component-update-report.json"))
	if err != nil {
		t.Fatalf("read the report: %v", err)
	}
	var report struct {
		NoChanges bool `json:"noChanges"`
		Blocked   bool `json:"blocked"`
	}
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatalf("decode the report: %v", err)
	}
	if !report.NoChanges || !report.Blocked {
		t.Errorf("report = %+v, want noChanges and blocked to be true", report)
	}
}

// TestRunRejectsUnexpectedPaths covers a change outside the allowed pattern,
// including one that appears beside accepted Helm fixture outputs.
func TestRunRejectsUnexpectedPaths(t *testing.T) {
	for _, name := range []string{"go.sum", "backend/main.go"} {
		t.Run(name, func(t *testing.T) {
			git := &fakeGit{changes: []string{
				"config/config.yaml",
				"kube-applier/deploy/zz_fixture_TestHelmTemplate_kube_applier.yaml",
				name,
			}}
			updater := &fakeUpdater{results: testResults()}
			publisher := &fakePublisher{}
			deps := Dependencies{
				Git:        git,
				NewUpdater: func(context.Context) (Updater, error) { return updater, nil },
				Renderer:   &fakeRenderer{},
				Publisher:  publisher,
				Now:        fixedNow,
			}

			_, err := Run(context.Background(), testRequest(""), deps)
			if err == nil {
				t.Fatal("Run() succeeded with an unexpected path, want an error")
			}
			if !strings.Contains(err.Error(), "unexpected change outside the component outputs") {
				t.Errorf("Run() error = %v, want the unexpected-path rejection", err)
			}
			if !strings.Contains(err.Error(), name) {
				t.Errorf("Run() error = %v, want it to name the unexpected path %q", err, name)
			}
			if len(publisher.calls) != 0 {
				t.Errorf("publisher called %d times, want zero", len(publisher.calls))
			}
		})
	}
}

// TestRunAcceptsTheProductionOutputs covers the production allowed pattern
// accepting the updater configuration, the rendered configuration and a Helm
// fixture.
func TestRunAcceptsTheProductionOutputs(t *testing.T) {
	git := &fakeGit{changes: []string{
		"tooling/component-updater/config.yaml",
		"config/rendered/dev/ci00/centralus.yaml",
		"kube-applier/deploy/zz_fixture_TestHelmTemplate_kube_applier.yaml",
	}}
	updater := &fakeUpdater{results: testResults()}
	publisher := &fakePublisher{}
	deps := Dependencies{
		Git:        git,
		NewUpdater: func(context.Context) (Updater, error) { return updater, nil },
		Renderer:   &fakeRenderer{},
		Publisher:  publisher,
		Now:        fixedNow,
	}

	_, err := Run(context.Background(), testRequest(""), deps)
	if err != nil {
		t.Fatalf("Run() error = %v, want the production outputs accepted", err)
	}
	if len(publisher.calls) != 1 {
		t.Fatalf("publisher called %d times, want one", len(publisher.calls))
	}
	if !reflect.DeepEqual(publisher.input.Paths, git.changes) {
		t.Errorf("published paths = %v, want the complete change set %v", publisher.input.Paths, git.changes)
	}
}

// TestRunPublishesAndReports covers the happy path.
func TestRunPublishesAndReports(t *testing.T) {
	artifactDir := t.TempDir()
	git := &fakeGit{changes: []string{"config/config.yaml"}}
	updater := &fakeUpdater{results: testResults()}
	publisher := &fakePublisher{url: "https://example.invalid/pr/42", outcome: Published}
	deps := Dependencies{
		Git:        git,
		NewUpdater: func(context.Context) (Updater, error) { return updater, nil },
		Renderer:   &fakeRenderer{},
		Publisher:  publisher,
		Now:        fixedNow,
	}

	result, err := Run(context.Background(), testRequest(artifactDir), deps)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.URL != "https://example.invalid/pr/42" {
		t.Errorf("URL = %q, want the published pull request", result.URL)
	}
	if result.NoChanges {
		t.Error("NoChanges = true, want false")
	}
	if len(publisher.calls) != 1 {
		t.Fatalf("publisher called %d times, want one", len(publisher.calls))
	}
	input := publisher.input
	if input.Branch != testBranch || input.Title != "chore: update "+testComponent || input.Marker != testMarker {
		t.Errorf("publication identity = %q / %q / %q", input.Branch, input.Title, input.Marker)
	}
	if len(input.Paths) != 1 || input.Paths[0] != "config/config.yaml" {
		t.Errorf("publication paths = %v, want the changed config", input.Paths)
	}
	if !strings.Contains(string(input.Body), testComponent) {
		t.Errorf("publication body lacks the component table: %q", input.Body)
	}
	if !strings.Contains(string(input.Body), "asm-1-31") {
		t.Errorf("publication body lacks the discovered version: %q", input.Body)
	}
	reportPath := filepath.Join(artifactDir, "component-update-report.json")
	data, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("read the report: %v", err)
	}
	if !strings.Contains(string(data), "https://example.invalid/pr/42") {
		t.Errorf("report lacks the published URL: %s", data)
	}
}

// TestRunMapsHeldToNoChanges covers a held proposal.
func TestRunMapsHeldToNoChanges(t *testing.T) {
	git := &fakeGit{changes: []string{"config/config.yaml"}}
	updater := &fakeUpdater{results: testResults()}
	publisher := &fakePublisher{url: "https://example.invalid/pr/42", outcome: Held}
	deps := Dependencies{
		Git:        git,
		NewUpdater: func(context.Context) (Updater, error) { return updater, nil },
		Renderer:   &fakeRenderer{},
		Publisher:  publisher,
		Now:        fixedNow,
	}

	result, err := Run(context.Background(), testRequest(""), deps)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !result.NoChanges {
		t.Error("NoChanges = false, want true for a held proposal")
	}
	if !result.Held {
		t.Error("Held = false, want true for a held proposal")
	}
	if result.URL != "https://example.invalid/pr/42" {
		t.Errorf("URL = %q, want the held proposal", result.URL)
	}
}

// TestRunMapsUnchangedToNoChanges covers an unchanged proposal.
func TestRunMapsUnchangedToNoChanges(t *testing.T) {
	git := &fakeGit{changes: []string{"config/config.yaml"}}
	updater := &fakeUpdater{results: testResults()}
	publisher := &fakePublisher{url: "https://example.invalid/pr/42", outcome: Unchanged}
	deps := Dependencies{
		Git:        git,
		NewUpdater: func(context.Context) (Updater, error) { return updater, nil },
		Renderer:   &fakeRenderer{},
		Publisher:  publisher,
		Now:        fixedNow,
	}

	result, err := Run(context.Background(), testRequest(""), deps)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !result.NoChanges {
		t.Error("NoChanges = false, want true for an unchanged proposal")
	}
	if result.Held {
		t.Error("Held = true, want false for an unchanged proposal")
	}
	if result.URL != "https://example.invalid/pr/42" {
		t.Errorf("URL = %q, want the unchanged proposal", result.URL)
	}
}

// TestRunWrapsUpdaterError covers an updater failure.
func TestRunWrapsUpdaterError(t *testing.T) {
	git := &fakeGit{}
	failure := errors.New("discovery failed")
	updater := &fakeUpdater{err: failure}
	deps := Dependencies{
		Git:        git,
		NewUpdater: func(context.Context) (Updater, error) { return updater, nil },
		Renderer:   &fakeRenderer{},
		Publisher:  &fakePublisher{},
		Now:        fixedNow,
	}

	_, err := Run(context.Background(), testRequest(""), deps)
	if err == nil {
		t.Fatal("Run() succeeded with a failing updater, want an error")
	}
	if !errors.Is(err, failure) {
		t.Errorf("Run() error = %v, want the updater failure wrapped", err)
	}
	if !strings.Contains(err.Error(), testComponent) {
		t.Errorf("Run() error = %v, want the component named", err)
	}
}

// TestRunSkipsRenderAndPublishWithoutAnUpdate covers the drift gate: a
// paused, blocked or no-update result renders nothing and publishes nothing.
func TestRunSkipsRenderAndPublishWithoutAnUpdate(t *testing.T) {
	for _, tt := range []struct {
		name   string
		result updater.ComponentResult
		assert func(t *testing.T, result Result)
	}{
		{
			name:   "paused",
			result: updater.ComponentResult{Name: testComponent, Paused: true, Detail: "automatic updates paused in component-updater configuration"},
			assert: func(t *testing.T, result Result) {
				if !result.Paused || !result.NoChanges {
					t.Fatalf("result = %+v, want a paused no-change", result)
				}
			},
		},
		{
			name:   "blocked",
			result: updater.ComponentResult{Name: testComponent, Blocked: true, Detail: "update deferred: asm-1-31 is not ready in every region (uksouth: upgrade path not advertised)"},
			assert: func(t *testing.T, result Result) {
				if !result.Blocked || !result.NoChanges {
					t.Fatalf("result = %+v, want a blocked no-change", result)
				}
			},
		},
		{
			name:   "no eligible update",
			result: updater.ComponentResult{Name: testComponent, Current: "asm-1-30", Detail: "no newer revision discovered"},
			assert: func(t *testing.T, result Result) {
				if result.Blocked || result.Paused || !result.NoChanges {
					t.Fatalf("result = %+v, want a healthy no-change", result)
				}
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			git := &fakeGit{}
			updater := &fakeUpdater{results: []updater.ComponentResult{tt.result}}
			renderer := &fakeRenderer{}
			publisher := &fakePublisher{}
			deps := Dependencies{
				Git:        git,
				NewUpdater: func(context.Context) (Updater, error) { return updater, nil },
				Renderer:   renderer,
				Publisher:  publisher,
				Now:        fixedNow,
			}
			result, err := Run(context.Background(), testRequest(""), deps)
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			t.Helper()
			tt.assert(t, result)
			if len(renderer.calls) != 0 {
				t.Errorf("renderer called %d times, want zero", len(renderer.calls))
			}
			if len(publisher.calls) != 0 {
				t.Errorf("publisher called %d times, want zero", len(publisher.calls))
			}
		})
	}
}

// TestRunFailsClosedOnRenderDriftWithoutUpdate covers the paused-months
// trap: a dirty tree with no update must not become a bump pull request.
func TestRunFailsClosedOnRenderDriftWithoutUpdate(t *testing.T) {
	git := &fakeGit{changes: []string{"config/rendered/dev/ci00/centralus.yaml"}}
	updater := &fakeUpdater{results: []updater.ComponentResult{{Name: testComponent}}}
	publisher := &fakePublisher{}
	deps := Dependencies{
		Git:        git,
		NewUpdater: func(context.Context) (Updater, error) { return updater, nil },
		Renderer:   &fakeRenderer{},
		Publisher:  publisher,
		Now:        fixedNow,
	}
	_, err := Run(context.Background(), testRequest(""), deps)
	if err == nil || !strings.Contains(err.Error(), "no component was updated but the tree changed") {
		t.Fatalf("Run() error = %v, want the render-drift refusal", err)
	}
	if len(publisher.calls) != 0 {
		t.Errorf("publisher called %d times, want zero", len(publisher.calls))
	}
}

// TestRunReportsNeedsAttention covers a retest budget exhausted on a red head.
func TestRunReportsNeedsAttention(t *testing.T) {
	artifactDir := t.TempDir()
	git := &fakeGit{changes: []string{"config/config.yaml"}}
	updater := &fakeUpdater{results: testResults()}
	publisher := &fakePublisher{url: "https://example.invalid/pr/42", outcome: NeedsAttention}
	deps := Dependencies{
		Git:        git,
		NewUpdater: func(context.Context) (Updater, error) { return updater, nil },
		Renderer:   &fakeRenderer{},
		Publisher:  publisher,
		Now:        fixedNow,
	}
	result, err := Run(context.Background(), testRequest(artifactDir), deps)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !result.NeedsAttention || result.URL != "https://example.invalid/pr/42" {
		t.Fatalf("result = %+v, want the proposal flagged for a human", result)
	}
	data, err := os.ReadFile(filepath.Join(artifactDir, "component-update-report.json"))
	if err != nil {
		t.Fatalf("read the report: %v", err)
	}
	var report struct {
		NoChanges      bool   `json:"noChanges"`
		NeedsAttention bool   `json:"needsAttention"`
		URL            string `json:"url"`
	}
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatalf("decode the report: %v", err)
	}
	if !report.NoChanges || !report.NeedsAttention || report.URL != "https://example.invalid/pr/42" {
		t.Errorf("report = %+v, want the needs-attention state", report)
	}
}

// TestRunReportsAnErrorOnFailure covers the best-effort report: an error
// after discovery still leaves a self-describing artifact.
func TestRunReportsAnErrorOnFailure(t *testing.T) {
	artifactDir := t.TempDir()
	git := &fakeGit{changes: []string{"config/config.yaml"}}
	results := testResults()
	results[0].Blocked = true
	updater := &fakeUpdater{results: results}
	deps := Dependencies{
		Git:        git,
		NewUpdater: func(context.Context) (Updater, error) { return updater, nil },
		Renderer:   &fakeRenderer{},
		Publisher:  &fakePublisher{err: errors.New("publish exploded")},
		Now:        fixedNow,
	}
	_, err := Run(context.Background(), testRequest(artifactDir), deps)
	if err == nil {
		t.Fatal("Run() succeeded with a failing publisher, want an error")
	}
	data, readErr := os.ReadFile(filepath.Join(artifactDir, "component-update-report.json"))
	if readErr != nil {
		t.Fatalf("read the report: %v", readErr)
	}
	var report struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatalf("decode the report: %v", err)
	}
	if report.Error == "" {
		t.Fatalf("report error is empty: %s", data)
	}
}
