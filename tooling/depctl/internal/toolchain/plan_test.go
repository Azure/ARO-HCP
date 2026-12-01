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
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/testkit"
)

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

func (f plannerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestPlanReadyWithoutDockerOrProw(t *testing.T) {
	ctx := t.Context()
	fixture, err := testkit.CreateFixture(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.Dir, "go.work"), []byte("go 1.26.0\n"), 0600); err != nil {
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
	client := &http.Client{Transport: plannerTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != officialGoReleases {
			return nil, fmt.Errorf("unexpected network request: %s", req.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(
			`[{"version":"go1.26.11","stable":true}]`))}, nil
	})}
	plan := Plan{Repo: Repository, Status: "blocked"}
	if err := populatePlan(ctx, fixture.Dir, client, &plan,
		func(_ context.Context, repo, sha string) error {
			if repo != Repository || sha != base {
				return fmt.Errorf("unexpected default head verification: %s at %s", repo, sha)
			}
			return nil
		},
		func(context.Context, string) ([]Upgrade, error) { return nil, nil },
	); err != nil {
		t.Fatal(err)
	}
	if plan.Status != "ready" || plan.Target != "1.26.11" || plan.BaseSHA != base {
		t.Fatalf("plan = %+v, want ready for Go 1.26.11 at %s", plan, base)
	}
}
