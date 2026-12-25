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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Azure/ARO-HCP/tooling/component-updater/internal/publish"
	"github.com/Azure/ARO-HCP/tooling/component-updater/internal/release"
)

const (
	testComponent = "istio-mesh-revision"
	testBaseSHA   = "dddddddddddddddddddddddddddddddddddddddd"
)

// validOptions returns release options that pass validation in dry-run mode.
// The checkout is an empty git repository so the top-level rule resolves.
func validOptions(t *testing.T) *RawReleaseOptions {
	t.Helper()
	repo := t.TempDir()
	if output, err := exec.Command("git", "-C", repo, "init", "--quiet").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	opts := DefaultReleaseOptions()
	opts.Component = testComponent
	opts.BaseCommit = testBaseSHA
	opts.Repo = repo
	opts.DryRun = true
	return opts
}

// git runs git in dir and fails the test on error.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	output, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

// writeFiles writes each file, relative to dir, creating its directory.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for path, content := range files {
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// newRepo creates a repository holding files in one commit and returns its
// directory and that commit.
func newRepo(t *testing.T, files map[string]string) (dir, base string) {
	t.Helper()
	dir = t.TempDir()
	git(t, dir, "init", "--quiet", "-b", "main")
	git(t, dir, "config", "user.name", "test")
	git(t, dir, "config", "user.email", "test@example.invalid")
	writeFiles(t, dir, files)
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "--quiet", "--allow-empty", "-m", "base")
	return dir, git(t, dir, "rev-parse", "HEAD")
}

// TestValidateRejectsComponentSelection covers the single-component rule.
func TestValidateRejectsComponentSelection(t *testing.T) {
	for _, component := range []string{"", "  ", "istio-mesh-revision,aks-version"} {
		opts := validOptions(t)
		opts.Component = component
		_, err := opts.Validate(context.Background())
		if err == nil {
			t.Fatalf("Validate() accepted component %q, want an error", component)
		}
		if !strings.Contains(err.Error(), "component") {
			t.Errorf("Validate() error = %v, want the component rule named", err)
		}
	}
}

// TestValidateAllowsDryRunWithoutCredentials covers the dry-run guard.
func TestValidateAllowsDryRunWithoutCredentials(t *testing.T) {
	opts := validOptions(t)
	if _, err := opts.Validate(context.Background()); err != nil {
		t.Fatalf("Validate() error = %v, want a dry run to need no credentials", err)
	}
}

// TestValidateRequiresCredentialsWhenPublishing covers publication credentials.
func TestValidateRequiresCredentialsWhenPublishing(t *testing.T) {
	opts := validOptions(t)
	opts.DryRun = false
	if _, err := opts.Validate(context.Background()); err == nil {
		t.Fatal("Validate() accepted publication without credentials, want an error")
	}

	opts.AppIDPath = filepath.Join(t.TempDir(), "appid")
	if err := os.WriteFile(opts.AppIDPath, []byte("99"), 0o600); err != nil {
		t.Fatalf("write app id: %v", err)
	}
	if _, err := opts.Validate(context.Background()); err == nil {
		t.Fatal("Validate() accepted an App ID without a key, want an error")
	}

	opts = validOptions(t)
	opts.DryRun = false
	opts.TokenPath = filepath.Join(t.TempDir(), "missing-token")
	if _, err := opts.Validate(context.Background()); err == nil {
		t.Fatal("Validate() accepted a missing token file, want an error")
	}
}

// TestValidateRejectsBadMarkerAndBase covers the marker the publisher matches
// by exact line, and a base that git would parse as an option.
func TestValidateRejectsBadMarkerAndBase(t *testing.T) {
	for _, tt := range []struct {
		name, marker, base, wantErr string
	}{
		{name: "standalone marker", marker: "<!-- custom -->", base: "main"},
		{name: "not a comment", marker: "custom", base: "main", wantErr: "--marker"},
		{name: "multi-line marker", marker: "<!-- a\nb -->", base: "main", wantErr: "--marker"},
		{name: "two comments", marker: "<!-- a --> <!-- b -->", base: "main", wantErr: "--marker"},
		{name: "empty base", base: "", wantErr: "--base"},
		{name: "option-like base", base: "--upload-pack=x", wantErr: "--base"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts := validOptions(t)
			opts.Marker, opts.Base = tt.marker, tt.base
			_, err := opts.Validate(context.Background())
			if tt.wantErr == "" && err != nil {
				t.Fatalf("Validate() error = %v, want none", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("Validate() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

// TestDefaultAllowedPaths pins the production allow-list the release commits
// against: component outputs pass, anything else aborts before the commit.
func TestDefaultAllowedPaths(t *testing.T) {
	allowed := regexp.MustCompile(defaultAllowedPaths)
	for path, want := range map[string]bool{
		"config/config.yaml":                                    true,
		"config/config-dev-ci.yaml":                             true,
		"config/rendered/dev/dev/westus3.yaml":                  true,
		"istio/testdata/zz_fixture_TestHelmTemplate_istio.yaml": true,
		"tooling/component-updater/config.yaml":                 true,
		"go.sum":                                                false,
		"backend/main.go":                                       false,
		".github/workflows/x.yml":                               false,
	} {
		if got := allowed.MatchString(path); got != want {
			t.Errorf("allowed(%q) = %v, want %v", path, got, want)
		}
	}
}

// TestMapPublicationErrorOrder pins the classification order: held and
// needs-attention errors also wrap the unchanged sentinel, so checking
// unchanged first would report a held proposal as having no changes.
func TestMapPublicationErrorOrder(t *testing.T) {
	for _, tt := range []struct {
		err  error
		want release.Outcome
	}{
		{fmt.Errorf("%w: %w", publish.ErrUnchanged, publish.ErrHeld), release.Held},
		{fmt.Errorf("%w: %w", publish.ErrUnchanged, publish.ErrNeedsAttention), release.NeedsAttention},
		{publish.ErrUnchanged, release.Unchanged},
	} {
		if got, ok := mapPublicationError(tt.err); !ok || got != tt.want {
			t.Errorf("mapPublicationError(%v) = %v, %v; want %v", tt.err, got, ok, tt.want)
		}
	}
	if _, ok := mapPublicationError(errors.New("push failed")); ok {
		t.Error("mapPublicationError mapped an unrelated error, want it left as a failure")
	}
}

// TestGitCommandResetCleansOnlyComponentOutputs covers the checkout reset:
// untracked leftovers under the component outputs are removed and reported,
// and tracked files are left at the base revision.
func TestGitCommandResetCleansOnlyComponentOutputs(t *testing.T) {
	tracked := []string{filepath.Join("config", "config.yaml"), filepath.Join("tooling", "component-updater", "config.yaml")}
	dir, base := newRepo(t, map[string]string{tracked[0]: "base\n", tracked[1]: "base\n"})
	removed := []string{filepath.Join("config", "rendered.yaml"), filepath.Join("deploy", "zz_fixture_TestHelmTemplate_foo.yaml")}
	writeFiles(t, dir, map[string]string{removed[0]: "untracked\n", removed[1]: "untracked\n"})

	var log bytes.Buffer
	if err := (gitCommand{repo: dir, log: &log}).Reset(context.Background(), base); err != nil {
		t.Fatalf("Reset returned an error: %v", err)
	}
	for _, path := range removed {
		if _, err := os.Stat(filepath.Join(dir, path)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("untracked output %s survived the reset: %v", path, err)
		}
		if !strings.Contains(log.String(), filepath.ToSlash(path)) {
			t.Errorf("reset log = %q, want the removed path %s reported", log.String(), path)
		}
	}
	for _, path := range tracked {
		if content, err := os.ReadFile(filepath.Join(dir, path)); err != nil || string(content) != "base\n" {
			t.Errorf("tracked file %s = %q, err %v, want the base revision", path, content, err)
		}
	}
}

// TestGitCommandResetRefusesUntrackedFilesOutsideTheOutputs covers the
// fail-fast rule: an untracked file outside the component outputs is refused
// before discovery, and the error names it.
func TestGitCommandResetRefusesUntrackedFilesOutsideTheOutputs(t *testing.T) {
	dir, base := newRepo(t, map[string]string{filepath.Join("tooling", "component-updater", "config.yaml"): "base\n"})
	writeFiles(t, dir, map[string]string{filepath.Join("tooling", "component-updater", "cmd", "release", "notes.go"): "untracked\n"})

	err := (gitCommand{repo: dir}).Reset(context.Background(), base)
	if err == nil || !strings.Contains(err.Error(), "untracked files outside the component outputs are present") || !strings.Contains(err.Error(), "notes.go") {
		t.Fatalf("Reset() error = %v, want the untracked path named", err)
	}
}

// TestGitCommandResetIgnoresIgnoredUntrackedFiles covers the built-binary
// case: an ignored untracked file never blocks a release.
func TestGitCommandResetIgnoresIgnoredUntrackedFiles(t *testing.T) {
	dir, base := newRepo(t, map[string]string{".gitignore": "tooling/component-updater/component-updater\n", "config.yaml": "base\n"})
	writeFiles(t, dir, map[string]string{filepath.Join("tooling", "component-updater", "component-updater"): "binary\n"})

	if err := (gitCommand{repo: dir}).Reset(context.Background(), base); err != nil {
		t.Fatalf("Reset() refused an ignored untracked file: %v", err)
	}
}

// TestGitCommandResetRefusesModifiedCheckout covers the safety guard: a
// release never discards uncommitted changes to tracked files.
func TestGitCommandResetRefusesModifiedCheckout(t *testing.T) {
	dir, base := newRepo(t, map[string]string{"config.yaml": "base\n"})
	writeFiles(t, dir, map[string]string{"config.yaml": "uncommitted\n"})

	if err := (gitCommand{repo: dir}).Reset(context.Background(), base); err == nil || !strings.Contains(err.Error(), "dirty") {
		t.Fatalf("Reset() error = %v, want the dirty-checkout guard", err)
	}
	if content, err := os.ReadFile(filepath.Join(dir, "config.yaml")); err != nil || string(content) != "uncommitted\n" {
		t.Errorf("tracked file = %q, err %v, want the uncommitted work preserved", content, err)
	}
}

// TestGitCommandResetRefusesMovedHead covers the safety guard: a release
// never rewinds the current branch to an older commit.
func TestGitCommandResetRefusesMovedHead(t *testing.T) {
	dir, first := newRepo(t, map[string]string{"config.yaml": "first\n"})
	writeFiles(t, dir, map[string]string{"config.yaml": "second\n"})
	git(t, dir, "commit", "--quiet", "-am", "second")

	if err := (gitCommand{repo: dir}).Reset(context.Background(), first); err == nil || !strings.Contains(err.Error(), "base commit") {
		t.Fatalf("Reset() error = %v, want the base-commit guard", err)
	}
	if git(t, dir, "rev-parse", "HEAD") == first {
		t.Error("the branch was rewound to the base commit, want it left at HEAD")
	}
}

// TestGitCommandChangedPathsListsUntrackedFilesInNewDirectories covers the
// full path of a file inside a new, untracked directory.
func TestGitCommandChangedPathsListsUntrackedFilesInNewDirectories(t *testing.T) {
	dir, _ := newRepo(t, nil)
	want := filepath.Join("config", "rendered", "new", "env.yaml")
	writeFiles(t, dir, map[string]string{want: "rendered\n"})

	paths, err := (gitCommand{repo: dir}).ChangedPaths(context.Background())
	if err != nil {
		t.Fatalf("ChangedPaths() error = %v", err)
	}
	if !contains(paths, want) {
		t.Errorf("ChangedPaths() = %v, want the full path %q", paths, want)
	}
}

// TestGitCommandChangedPathsResolvesRenames covers rename entries.
func TestGitCommandChangedPathsResolvesRenames(t *testing.T) {
	dir, _ := newRepo(t, map[string]string{"config-old.yaml": "base\n"})
	git(t, dir, "mv", "config-old.yaml", "config-new.yaml")

	paths, err := (gitCommand{repo: dir}).ChangedPaths(context.Background())
	if err != nil {
		t.Fatalf("ChangedPaths() error = %v", err)
	}
	if !contains(paths, "config-new.yaml") || contains(paths, "config-old.yaml") {
		t.Errorf("ChangedPaths() = %v, want the rename destination only", paths)
	}
}

// contains reports whether paths holds want.
func contains(paths []string, want string) bool {
	for _, path := range paths {
		if path == want {
			return true
		}
	}
	return false
}

// TestCompleteRejectsSubdirectoryRepo covers the checkout location rule: the
// release must run from the top level of the repository, or the reset, the
// clean paths and the render target all resolve against the wrong directory.
func TestCompleteRejectsSubdirectoryRepo(t *testing.T) {
	dir, _ := newRepo(t, map[string]string{filepath.Join("tooling", "component-updater", "keep"): ""})
	opts := validOptions(t)
	opts.Repo = filepath.Join(dir, "tooling", "component-updater")
	validated, err := opts.Validate(context.Background())
	if err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	if _, err := validated.Complete(context.Background()); err == nil || !strings.Contains(err.Error(), "top level") {
		t.Fatalf("Complete() error = %v, want the top-level rule named", err)
	}
}

// TestCompleteAcceptsRelativeRepoFromASubdirectory covers a relative --repo
// resolved against the working directory the command runs from.
func TestCompleteAcceptsRelativeRepoFromASubdirectory(t *testing.T) {
	dir, _ := newRepo(t, map[string]string{filepath.Join("tooling", "component-updater", "keep"): ""})
	t.Chdir(filepath.Join(dir, "tooling", "component-updater"))
	opts := validOptions(t)
	opts.Repo = "../.."
	validated, err := opts.Validate(context.Background())
	if err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	if _, err := validated.Complete(context.Background()); err != nil {
		t.Fatalf("Complete() error = %v, want a relative checkout accepted", err)
	}
}

// TestValidateConstrainsTheBranch covers the rolling branch rule: an
// arbitrary branch cannot lease-push toward main.
func TestValidateConstrainsTheBranch(t *testing.T) {
	for _, tt := range []struct {
		name, branch, wantError string
	}{
		{"main", "main", "bot/component-updater-"},
		{"another branch", "release", "bot/component-updater-"},
		{"derived", "bot/component-updater-" + testComponent, ""},
		{"custom bot", "bot/component-updater-custom", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts := validOptions(t)
			opts.Branch = tt.branch
			_, err := opts.Validate(context.Background())
			if tt.wantError == "" {
				if err != nil {
					t.Fatalf("Validate() error = %v, want the branch accepted", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("Validate() error = %v, want %q", err, tt.wantError)
			}
		})
	}
}

// TestValidateRejectsDefaultBranchEqualToBase covers the defaulted branch: it
// must not equal --base even when --branch is omitted.
func TestValidateRejectsDefaultBranchEqualToBase(t *testing.T) {
	opts := validOptions(t)
	opts.Base = "bot/component-updater-" + testComponent
	if _, err := opts.Validate(context.Background()); err == nil || !strings.Contains(err.Error(), "must not equal --base") {
		t.Fatalf("Validate() error = %v, want the default branch refused as the base", err)
	}
}

// TestValidateRejectsForkWithAppCredentials covers the cross-repository
// identity gap: an installation token minted for the base cannot push to a
// fork head.
func TestValidateRejectsForkWithAppCredentials(t *testing.T) {
	opts := validOptions(t)
	opts.DryRun = false
	opts.TokenPath = ""
	opts.AppIDPath = "app-id"
	opts.AppKeyPath = "app-key"
	opts.HeadRepo = "trevorwilliams2025/ARO-HCP"
	opts.BaseRepo = "Azure/ARO-HCP"
	_, err := opts.Validate(context.Background())
	if err == nil || !strings.Contains(err.Error(), "cannot push to the fork head") {
		t.Fatalf("Validate() error = %v, want the fork App-credential refusal", err)
	}
}

// TestGitCommandAnchor covers the base anchoring: a base commit reachable from
// the fetched base branch is accepted, and one that is not is refused before
// any write work.
func TestGitCommandAnchor(t *testing.T) {
	remote, first := newRepo(t, map[string]string{"config.yaml": "one\n"})
	writeFiles(t, remote, map[string]string{"config.yaml": "two\n"})
	git(t, remote, "commit", "--quiet", "-am", "two")
	git(t, remote, "checkout", "--quiet", "--orphan", "unrelated")
	git(t, remote, "commit", "--quiet", "--allow-empty", "-m", "unrelated")
	unrelated := git(t, remote, "rev-parse", "HEAD")
	git(t, remote, "checkout", "--quiet", "main")

	checkout, _ := newRepo(t, nil)
	repo := gitCommand{repo: checkout}
	if err := repo.anchor(context.Background(), remote, "main", first); err != nil {
		t.Fatalf("anchor refused a base commit reachable from main: %v", err)
	}
	if err := repo.anchor(context.Background(), remote, "main", unrelated); err == nil || !strings.Contains(err.Error(), "is not on main") {
		t.Fatalf("anchor error = %v, want the off-branch refusal", err)
	}
}

// TestNewUpdaterValidatesTheComponent pins two checks made before discovery:
// the exact component spelling (the branch and marker derive from it, so a case
// variant would open a second rolling proposal) and that every target lives in
// --repo. The canonical case also prepares without Azure configuration, which
// is initialized lazily.
func TestNewUpdaterValidatesTheComponent(t *testing.T) {
	t.Setenv("AZURE_TOKEN_CREDENTIALS", "")
	config := func(target string) string {
		return "components:\n  istio-mesh-revision:\n    provider: azure-istio\n    paused: true\n    locations: [all]\n    constraintVersionPath: defaults.svc.aks.kubernetesVersion\n    targets:\n    - jsonPath: defaults.svc.istio.versions\n      filePath: " + target + "\n"
	}
	for _, tt := range []struct {
		name, component, target, wantErr string
	}{
		{name: "canonical", component: testComponent, target: "config.yaml"},
		{name: "case variant", component: "ISTIO-MESH-REVISION", target: "config.yaml", wantErr: "case-sensitive"},
		{name: "target outside the repo", component: testComponent, target: "../elsewhere/config.yaml", wantErr: "outside --repo"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts := validOptions(t)
			opts.Component = tt.component
			opts.ConfigPath = filepath.Join(opts.Repo, "component-updater.yaml")
			if err := os.WriteFile(opts.ConfigPath, []byte(config(tt.target)), 0o600); err != nil {
				t.Fatal(err)
			}
			validated, err := opts.Validate(context.Background())
			if err != nil {
				t.Fatalf("Validate() error = %v", err)
			}
			completed, err := validated.Complete(context.Background())
			if err != nil {
				t.Fatalf("Complete() error = %v", err)
			}
			_, err = completed.Deps.NewUpdater(context.Background())
			if tt.wantErr == "" && err != nil {
				t.Fatalf("NewUpdater() error = %v, want none", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("NewUpdater() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}
