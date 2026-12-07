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

package toolchain

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/testkit"
)

// TestReadWorkspaceVersion verifies workspace directives are read without changing the file.
func TestReadWorkspaceVersion(t *testing.T) {
	for _, test := range []struct {
		name, content, workspace, toolchain string
		wantError                           bool
	}{
		{"patch and toolchain", "go 1.26.7\n\ntoolchain go1.26.10\n", "1.26.7", "go1.26.10", false},
		{"minor only", "go 1.26\n", "1.26", "", false},
		{"malformed", "go not-a-version\n", "", "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "go.work")
			if err := os.WriteFile(path, []byte(test.content), 0600); err != nil {
				t.Fatal(err)
			}
			checkout, err := os.OpenRoot(root)
			if err != nil {
				t.Fatal(err)
			}
			defer checkout.Close()
			got, err := readWorkspaceVersion(checkout)
			if (err != nil) != test.wantError || got.Go != test.workspace || got.Toolchain != test.toolchain {
				t.Fatalf("readWorkspaceVersion = %+v, %v", got, err)
			}
			after, err := os.ReadFile(path)
			if err != nil || string(after) != test.content {
				t.Fatalf("workspace changed during read: %q, %v", after, err)
			}
		})
	}
}

type plannerTransport func(*http.Request) (*http.Response, error)

// RoundTrip serves planner requests through an injected handler.
func (f plannerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// plannerFixture commits the given go.work and isolates git on PATH, returning the checkout and its base SHA.
func plannerFixture(ctx context.Context, t *testing.T, goWork string) (string, string) {
	t.Helper()
	fixture, err := testkit.CreateFixture(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.Dir, "go.work"), []byte(goWork), 0600); err != nil {
		t.Fatal(err)
	}
	if err := fixture.Commit(ctx, "add Go workspace"); err != nil {
		t.Fatal(err)
	}
	repo, err := repository.Open(fixture.Dir)
	if err != nil {
		t.Fatal(err)
	}
	base, err := repo.Head(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.Symlink(gitPath, filepath.Join(bin, "git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	return fixture.Dir, base
}

// TestPlanBuilderReadiness verifies that only sufficient Prow proof enables work.
func TestPlanBuilderReadiness(t *testing.T) {
	ctx := t.Context()
	dir, base := plannerFixture(ctx, t, "go 1.26.0\n")
	finished := time.Now().Add(-time.Hour).Truncate(time.Second).UTC()
	for _, tt := range []struct {
		name, target, builder, status, blocker              string
		stables                                             []string
		openPR, lookupBuilder, lookupUpgrades, wantEvidence bool
	}{
		{name: "bump to latest when builder current", stables: []string{"1.26.9", "1.26.10", "1.26.11"}, builder: "go1.26.11", target: "1.26.11", status: "ready", lookupBuilder: true, lookupUpgrades: true, wantEvidence: true},
		{name: "bump to highest builder-supported patch", stables: []string{"1.26.9", "1.26.10", "1.26.11"}, builder: "go1.26.10", target: "1.26.10", status: "ready", lookupBuilder: true, lookupUpgrades: true, wantEvidence: true},
		{name: "cap at latest when builder ahead", stables: []string{"1.26.9", "1.26.10", "1.26.11"}, builder: "go1.26.12", target: "1.26.11", status: "blocked", blocker: "PR #42 is already open", openPR: true, lookupBuilder: true, lookupUpgrades: true, wantEvidence: true},
		{name: "nothing to do when builder at current", stables: []string{"1.26.0", "1.26.9", "1.26.10", "1.26.11"}, builder: "go1.26.0", target: "1.26.0", status: "current", lookupBuilder: true, wantEvidence: true},
		{name: "pending builder blocks", stables: []string{"1.26.9", "1.26.10", "1.26.11"}, target: "1.26.11", status: "blocked", blocker: "finished.json is not available yet", lookupBuilder: true},
		{name: "current without readiness lookup", stables: []string{"1.26.0"}, target: "1.26.0", status: "current"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := &http.Client{Transport: plannerTransport(func(req *http.Request) (*http.Response, error) {
				var data string
				switch req.URL.String() {
				case officialGoReleases:
					entries := make([]string, 0, len(tt.stables))
					for _, v := range tt.stables {
						entries = append(entries, fmt.Sprintf(`{"version":"go%s","stable":true}`, v))
					}
					data = "[" + strings.Join(entries, ",") + "]"
				case builderResultsRoot + "latest-build.txt":
					if !tt.lookupBuilder {
						return nil, fmt.Errorf("plan requested Prow evidence unexpectedly")
					}
					data = "12345\n"
				case builderResultsRoot + "12345/finished.json":
					if tt.builder == "" {
						return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
					}
					data = fmt.Sprintf(`{"result":"SUCCESS","passed":true,"timestamp":%d}`, finished.Unix())
				case builderResultsRoot + "12345/artifacts/test/build-log.txt":
					data = builderMarker + tt.builder + "\n"
				default:
					return nil, fmt.Errorf("unexpected network request: %s", req.URL)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(data))}, nil
			})}
			plan := Plan{Repo: Repository, Status: "blocked"}
			err := populatePlan(ctx, dir, client, &plan,
				func(_ context.Context, repo, sha string) error {
					if repo != Repository || sha != base {
						return fmt.Errorf("unexpected default head verification: %s at %s", repo, sha)
					}
					return nil
				},
				func(context.Context, string) ([]Upgrade, error) {
					if !tt.lookupUpgrades {
						return nil, fmt.Errorf("plan requested upgrade backlog unexpectedly")
					}
					if tt.openPR {
						return []Upgrade{{Number: 42}}, nil
					}
					return nil, nil
				},
			)
			if tt.blocker != "" {
				if !errors.Is(err, ErrBlocked) || !strings.Contains(err.Error(), tt.blocker) {
					t.Fatalf("error = %v, want blocked with %q", err, tt.blocker)
				}
			}
			if tt.blocker == "" && err != nil {
				t.Fatal(err)
			}
			if plan.Status != tt.status || plan.Target != tt.target || plan.BaseSHA != base {
				t.Fatalf("plan = %+v, want %s for Go %s at %s", plan, tt.status, tt.target, base)
			}
			if tt.wantEvidence {
				want := BuilderEvidence{Version: tt.builder, BuildID: "12345", FinishedAt: finished}
				if plan.Builder == nil || *plan.Builder != want {
					t.Fatalf("builder evidence = %+v, want %+v", plan.Builder, want)
				}
				return
			}
			if plan.Builder != nil {
				t.Fatalf("builder evidence = %+v, want none", plan.Builder)
			}
		})
	}
}

// TestPlanBlocksToolchainAheadOfBuilder guards against emitting a plan that prepare would reject as a toolchain downgrade.
func TestPlanBlocksToolchainAheadOfBuilder(t *testing.T) {
	ctx := t.Context()
	dir, base := plannerFixture(ctx, t, "go 1.26.0\n\ntoolchain go1.26.11\n")
	finished := time.Now().Add(-time.Hour).Truncate(time.Second).UTC()
	client := &http.Client{Transport: plannerTransport(func(req *http.Request) (*http.Response, error) {
		var data string
		switch req.URL.String() {
		case officialGoReleases:
			data = `[{"version":"go1.26.10","stable":true},{"version":"go1.26.11","stable":true}]`
		case builderResultsRoot + "latest-build.txt":
			data = "12345\n"
		case builderResultsRoot + "12345/finished.json":
			data = fmt.Sprintf(`{"result":"SUCCESS","passed":true,"timestamp":%d}`, finished.Unix())
		case builderResultsRoot + "12345/artifacts/test/build-log.txt":
			data = builderMarker + "go1.26.10\n"
		default:
			return nil, fmt.Errorf("unexpected network request: %s", req.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(data))}, nil
	})}
	plan := Plan{Repo: Repository, Status: "blocked"}
	err := populatePlan(ctx, dir, client, &plan,
		func(context.Context, string, string) error { return nil },
		func(context.Context, string) ([]Upgrade, error) {
			return nil, fmt.Errorf("plan requested upgrade backlog unexpectedly")
		},
	)
	if !errors.Is(err, ErrBlocked) || !strings.Contains(err.Error(), "newer than builder-supported Go 1.26.10") {
		t.Fatalf("error = %v, want blocked on toolchain ahead of builder", err)
	}
	if plan.Status != "blocked" || plan.Target != "1.26.10" || plan.BaseSHA != base {
		t.Fatalf("plan = %+v, want blocked for Go 1.26.10 at %s", plan, base)
	}
}
