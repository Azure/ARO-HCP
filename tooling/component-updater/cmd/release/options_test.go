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
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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

// TestValidateRejectsBadBaseCommit covers the base commit shape.
func TestValidateRejectsBadBaseCommit(t *testing.T) {
	for _, sha := range []string{"", "abc", "DDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDD"} {
		opts := validOptions(t)
		opts.BaseCommit = sha
		_, err := opts.Validate(context.Background())
		if err == nil {
			t.Fatalf("Validate() accepted base commit %q, want an error", sha)
		}
		if !strings.Contains(err.Error(), "base-commit") {
			t.Errorf("Validate() error = %v, want the base-commit rule named", err)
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

// TestValidateRejectsBadActor covers the actor login shape.
// TestValidateRejectsBadRepositories covers the owner/name rule for the head
// and base repositories.
func TestValidateRejectsBadRepositories(t *testing.T) {
	for _, tt := range []struct {
		name, head, base, fragment string
	}{
		{"empty head", "", "", "head-repo"},
		{"head without owner", "ARO-HCP", "", "head-repo"},
		{"bad base", "Azure/ARO-HCP", "ARO-HCP", "base-repo"},
		{"base with spaces", "Azure/ARO-HCP", "Azure/A RO-HCP", "base-repo"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts := validOptions(t)
			opts.HeadRepo = tt.head
			opts.BaseRepo = tt.base
			_, err := opts.Validate(context.Background())
			if err == nil {
				t.Fatalf("Validate() accepted head %q base %q, want an error", tt.head, tt.base)
			}
			if !strings.Contains(err.Error(), tt.fragment) {
				t.Errorf("Validate() error = %v, want the %s rule named", err, tt.fragment)
			}
		})
	}
}

// TestValidateAcceptsForkRepositories covers a fork head with an upstream base.
func TestValidateAcceptsForkRepositories(t *testing.T) {
	opts := validOptions(t)
	opts.HeadRepo = "trevorwilliams2025/ARO-HCP"
	opts.BaseRepo = "Azure/ARO-HCP"
	if _, err := opts.Validate(context.Background()); err != nil {
		t.Fatalf("Validate() error = %v, want a fork run accepted", err)
	}
}

// TestCompleteDerivesDefaults covers the derived publication identity.
func TestCompleteDerivesDefaults(t *testing.T) {
	opts := validOptions(t)
	validated, err := opts.Validate(context.Background())
	if err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	completed, err := validated.Complete(context.Background())
	if err != nil {
		t.Fatalf("Complete() error = %v", err)
	}
	request := completed.Request
	if request.Branch != "bot/component-updater-"+testComponent {
		t.Errorf("Branch = %q, want the component branch", request.Branch)
	}
	if request.Title != "chore: update "+testComponent {
		t.Errorf("Title = %q, want the component title", request.Title)
	}
	if request.Marker != "<!-- aro-hcp-component-updater-"+testComponent+" -->" {
		t.Errorf("Marker = %q, want the component marker", request.Marker)
	}
	if request.CommitMessage != "chore: update "+testComponent {
		t.Errorf("CommitMessage = %q, want the component commit message", request.CommitMessage)
	}
	if request.BaseRepo != request.HeadRepo {
		t.Errorf("BaseRepo = %q, want the head repository %q by default", request.BaseRepo, request.HeadRepo)
	}
	if request.AllowedPaths == nil || !request.AllowedPaths.MatchString("config/config.yaml") {
		t.Errorf("AllowedPaths does not accept the configuration, want the component outputs allowed")
	}
	if request.AllowedPaths.MatchString("go.sum") {
		t.Errorf("AllowedPaths accepts go.sum, want it rejected")
	}
}

// TestGitCommandResetCleansOnlyComponentOutputs covers the checkout reset:
// untracked leftovers under the component outputs are removed.
func TestGitCommandResetCleansOnlyComponentOutputs(t *testing.T) {
	directory := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", directory}, args...)...)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	run("init", "--quiet")
	run("config", "user.name", "test")
	run("config", "user.email", "test@example.invalid")
	for _, path := range []string{
		filepath.Join("config", "config.yaml"),
		filepath.Join("tooling", "component-updater", "config.yaml"),
	} {
		if err := os.MkdirAll(filepath.Join(directory, filepath.Dir(path)), 0o755); err != nil {
			t.Fatalf("create directory: %v", err)
		}
		if err := os.WriteFile(filepath.Join(directory, path), []byte("base\n"), 0o644); err != nil {
			t.Fatalf("write file: %v", err)
		}
	}
	run("add", "-A")
	run("commit", "--quiet", "-m", "base")
	command := exec.Command("git", "-C", directory, "rev-parse", "HEAD")
	base, err := command.Output()
	if err != nil {
		t.Fatalf("rev-parse HEAD: %v", err)
	}

	removed := []string{
		filepath.Join(directory, "config", "rendered.yaml"),
		filepath.Join(directory, "deploy", "zz_fixture_TestHelmTemplate_foo.yaml"),
	}
	for _, path := range removed {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("create directory: %v", err)
		}
		if err := os.WriteFile(path, []byte("untracked\n"), 0o644); err != nil {
			t.Fatalf("write file: %v", err)
		}
	}

	if err := (gitCommand{repo: directory}).Reset(context.Background(), strings.TrimSpace(string(base))); err != nil {
		t.Fatalf("Reset returned an error: %v", err)
	}
	for _, path := range removed {
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("untracked output survived the reset: %v", err)
		}
	}
	for _, path := range []string{
		filepath.Join(directory, "config", "config.yaml"),
		filepath.Join(directory, "tooling", "component-updater", "config.yaml"),
	} {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read the tracked file: %v", err)
		}
		if string(content) != "base\n" {
			t.Errorf("tracked file %s content = %q, want the base revision", path, content)
		}
	}
}

// TestGitCommandResetRefusesUntrackedFilesOutsideTheOutputs covers the
// fail-fast rule: an untracked file outside the component outputs is refused
// before discovery, and the error names it.
func TestGitCommandResetRefusesUntrackedFilesOutsideTheOutputs(t *testing.T) {
	directory := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", directory}, args...)...)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	run("init", "--quiet")
	run("config", "user.name", "test")
	run("config", "user.email", "test@example.invalid")
	if err := os.MkdirAll(filepath.Join(directory, "tooling", "component-updater", "cmd", "release"), 0o755); err != nil {
		t.Fatalf("create directory: %v", err)
	}
	tracked := filepath.Join(directory, "tooling", "component-updater", "config.yaml")
	if err := os.WriteFile(tracked, []byte("base\n"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	run("add", "-A")
	run("commit", "--quiet", "-m", "base")
	command := exec.Command("git", "-C", directory, "rev-parse", "HEAD")
	base, err := command.Output()
	if err != nil {
		t.Fatalf("rev-parse HEAD: %v", err)
	}
	stray := filepath.Join(directory, "tooling", "component-updater", "cmd", "release", "notes.go")
	if err := os.WriteFile(stray, []byte("untracked\n"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}

	err = (gitCommand{repo: directory}).Reset(context.Background(), strings.TrimSpace(string(base)))
	if err == nil {
		t.Fatal("Reset() accepted an untracked file outside the component outputs, want a refusal")
	}
	if !strings.Contains(err.Error(), "untracked files outside the component outputs are present") || !strings.Contains(err.Error(), "notes.go") {
		t.Fatalf("Reset() error = %v, want the untracked path named", err)
	}
}

// TestGitCommandResetIgnoresIgnoredUntrackedFiles covers the built-binary
// case: an ignored untracked file never blocks a release.
func TestGitCommandResetIgnoresIgnoredUntrackedFiles(t *testing.T) {
	directory := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", directory}, args...)...)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	run("init", "--quiet")
	run("config", "user.name", "test")
	run("config", "user.email", "test@example.invalid")
	if err := os.WriteFile(filepath.Join(directory, ".gitignore"), []byte("tooling/component-updater/component-updater\n"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	tracked := filepath.Join(directory, "config.yaml")
	if err := os.WriteFile(tracked, []byte("base\n"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	run("add", "-A")
	run("commit", "--quiet", "-m", "base")
	command := exec.Command("git", "-C", directory, "rev-parse", "HEAD")
	base, err := command.Output()
	if err != nil {
		t.Fatalf("rev-parse HEAD: %v", err)
	}
	binary := filepath.Join(directory, "tooling", "component-updater", "component-updater")
	if err := os.MkdirAll(filepath.Dir(binary), 0o755); err != nil {
		t.Fatalf("create directory: %v", err)
	}
	if err := os.WriteFile(binary, []byte("binary\n"), 0o755); err != nil {
		t.Fatalf("write file: %v", err)
	}

	if err := (gitCommand{repo: directory}).Reset(context.Background(), strings.TrimSpace(string(base))); err != nil {
		t.Fatalf("Reset() refused an ignored untracked file: %v", err)
	}
}

// TestValidateRejectsBadTimeout covers the discovery timeout.
// TestGitCommandResetRefusesModifiedCheckout covers the safety guard: a
// release never discards uncommitted changes to tracked files.
func TestGitCommandResetRefusesModifiedCheckout(t *testing.T) {
	directory := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", directory}, args...)...)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	run("init", "--quiet")
	run("config", "user.name", "test")
	run("config", "user.email", "test@example.invalid")
	if err := os.WriteFile(filepath.Join(directory, "config.yaml"), []byte("base\n"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	run("add", "-A")
	run("commit", "--quiet", "-m", "base")
	command := exec.Command("git", "-C", directory, "rev-parse", "HEAD")
	base, err := command.Output()
	if err != nil {
		t.Fatalf("rev-parse HEAD: %v", err)
	}

	if err := os.WriteFile(filepath.Join(directory, "config.yaml"), []byte("uncommitted\n"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := (gitCommand{repo: directory}).Reset(context.Background(), strings.TrimSpace(string(base))); err == nil {
		t.Fatal("Reset() succeeded on a modified checkout, want an error")
	} else if !strings.Contains(err.Error(), "dirty") {
		t.Errorf("Reset() error = %v, want the dirty-checkout guard", err)
	}
	content, err := os.ReadFile(filepath.Join(directory, "config.yaml"))
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	if string(content) != "uncommitted\n" {
		t.Errorf("tracked file content = %q, want the uncommitted work preserved", content)
	}
}

// TestGitCommandChangedPathsListsUntrackedFilesInNewDirectories covers the
// full path of a file inside a new, untracked directory.
func TestGitCommandChangedPathsListsUntrackedFilesInNewDirectories(t *testing.T) {
	directory := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", directory}, args...)...)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	run("init", "--quiet")
	run("config", "user.name", "test")
	run("config", "user.email", "test@example.invalid")
	if err := os.MkdirAll(filepath.Join(directory, "config", "rendered", "new"), 0o755); err != nil {
		t.Fatalf("create directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(directory, "config", "rendered", "new", "env.yaml"), []byte("rendered\n"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}

	paths, err := (gitCommand{repo: directory}).ChangedPaths(context.Background())
	if err != nil {
		t.Fatalf("ChangedPaths() error = %v", err)
	}
	want := filepath.Join("config", "rendered", "new", "env.yaml")
	found := false
	for _, path := range paths {
		if path == want {
			found = true
		}
	}
	if !found {
		t.Errorf("ChangedPaths() = %v, want the full path %q", paths, want)
	}
}

// TestGitCommandChangedPathsResolvesRenames covers rename entries.
func TestGitCommandChangedPathsResolvesRenames(t *testing.T) {
	directory := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", directory}, args...)...)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	run("init", "--quiet")
	run("config", "user.name", "test")
	run("config", "user.email", "test@example.invalid")
	if err := os.WriteFile(filepath.Join(directory, "config-old.yaml"), []byte("base\n"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	run("add", "-A")
	run("commit", "--quiet", "-m", "base")
	run("mv", "config-old.yaml", "config-new.yaml")

	paths, err := (gitCommand{repo: directory}).ChangedPaths(context.Background())
	if err != nil {
		t.Fatalf("ChangedPaths() error = %v", err)
	}
	found := false
	for _, path := range paths {
		if path == "config-new.yaml" {
			found = true
		}
		if path == "config-old.yaml" {
			t.Errorf("ChangedPaths() reports the rename source %q, want the destination", path)
		}
	}
	if !found {
		t.Errorf("ChangedPaths() = %v, want the rename destination", paths)
	}
}

// TestGitCommandResetRefusesMovedHead covers the safety guard: a release
// never rewinds the current branch to an older commit.
func TestGitCommandResetRefusesMovedHead(t *testing.T) {
	directory := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", directory}, args...)...)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	run("init", "--quiet")
	run("config", "user.name", "test")
	run("config", "user.email", "test@example.invalid")
	if err := os.WriteFile(filepath.Join(directory, "config.yaml"), []byte("first\n"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	run("add", "-A")
	run("commit", "--quiet", "-m", "first")
	command := exec.Command("git", "-C", directory, "rev-parse", "HEAD")
	first, err := command.Output()
	if err != nil {
		t.Fatalf("rev-parse HEAD: %v", err)
	}
	if err := os.WriteFile(filepath.Join(directory, "config.yaml"), []byte("second\n"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	run("add", "-A")
	run("commit", "--quiet", "-m", "second")

	if err := (gitCommand{repo: directory}).Reset(context.Background(), strings.TrimSpace(string(first))); err == nil {
		t.Fatal("Reset() succeeded at a commit below HEAD, want an error")
	} else if !strings.Contains(err.Error(), "base commit") {
		t.Errorf("Reset() error = %v, want the base-commit guard", err)
	}
	command = exec.Command("git", "-C", directory, "rev-parse", "HEAD")
	head, err := command.Output()
	if err != nil {
		t.Fatalf("rev-parse HEAD: %v", err)
	}
	if strings.TrimSpace(string(head)) == strings.TrimSpace(string(first)) {
		t.Error("the branch was rewound to the base commit, want it left at HEAD")
	}
}

// TestCompleteRejectsSubdirectoryRepo covers the checkout location rule: the
// release must run from the top level of the repository, or the reset, the
// clean paths and the render target all resolve against the wrong directory.
func TestCompleteRejectsSubdirectoryRepo(t *testing.T) {
	directory := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", directory}, args...)...)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	run("init", "--quiet")
	if err := os.MkdirAll(filepath.Join(directory, "tooling", "component-updater"), 0o755); err != nil {
		t.Fatalf("create directory: %v", err)
	}

	opts := validOptions(t)
	opts.Repo = filepath.Join(directory, "tooling", "component-updater")
	opts.DryRun = true
	validated, err := opts.Validate(context.Background())
	if err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	if _, err := validated.Complete(context.Background()); err == nil {
		t.Fatal("Complete() accepted a subdirectory checkout, want an error")
	} else if !strings.Contains(err.Error(), "top level") {
		t.Errorf("Complete() error = %v, want the top-level rule named", err)
	}
}

// TestCompleteAcceptsRelativeRepoFromASubdirectory covers a relative --repo
// resolved against the working directory the command runs from.
func TestCompleteAcceptsRelativeRepoFromASubdirectory(t *testing.T) {
	directory := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", directory}, args...)...)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	run("init", "--quiet")
	if err := os.MkdirAll(filepath.Join(directory, "tooling", "component-updater"), 0o755); err != nil {
		t.Fatalf("create directory: %v", err)
	}

	t.Chdir(filepath.Join(directory, "tooling", "component-updater"))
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

// TestCompleteCreatesTheArtifactDirectory covers the artifact contract: the
// directory exists before any work runs.
func TestCompleteCreatesTheArtifactDirectory(t *testing.T) {
	opts := validOptions(t)
	opts.ArtifactDir = filepath.Join(t.TempDir(), "artifacts", "component")
	validated, err := opts.Validate(context.Background())
	if err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	if _, err := validated.Complete(context.Background()); err != nil {
		t.Fatalf("Complete() error = %v", err)
	}
	if info, err := os.Stat(opts.ArtifactDir); err != nil || !info.IsDir() {
		t.Fatalf("artifact directory was not created: %v", err)
	}
}

// TestGitCommandAnchor covers the base anchoring: a base commit on the
// fetched base branch is accepted, and one that is not is refused before
// any write work.
func TestGitCommandAnchor(t *testing.T) {
	remote := t.TempDir()
	run := func(dir string, args ...string) string {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
		return strings.TrimSpace(command.String())
	}
	run(remote, "init", "--quiet", "-b", "main")
	run(remote, "config", "user.name", "test")
	run(remote, "config", "user.email", "test@example.invalid")
	if err := os.WriteFile(filepath.Join(remote, "config.yaml"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(remote, "add", "-A")
	run(remote, "commit", "--quiet", "-m", "one")
	first := strings.TrimSpace(gitOutput(t, remote, "rev-parse", "HEAD"))
	if err := os.WriteFile(filepath.Join(remote, "config.yaml"), []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(remote, "commit", "--quiet", "-am", "two")
	run(remote, "checkout", "--quiet", "--orphan", "unrelated")
	run(remote, "commit", "--quiet", "--allow-empty", "-m", "unrelated")
	unrelated := strings.TrimSpace(gitOutput(t, remote, "rev-parse", "HEAD"))
	run(remote, "checkout", "--quiet", "main")

	checkout := t.TempDir()
	run(checkout, "init", "--quiet")
	git := gitCommand{repo: checkout}
	if err := git.anchor(context.Background(), remote, "main", first); err != nil {
		t.Fatalf("anchor accepted the base commit on main: %v", err)
	}
	err := git.anchor(context.Background(), remote, "main", unrelated)
	if err == nil || !strings.Contains(err.Error(), "is not on main") {
		t.Fatalf("anchor error = %v, want the off-branch refusal", err)
	}
}

// gitOutput runs git and returns its stdout.
func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", dir}, args...)...)
	output, err := command.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return string(output)
}

// TestNewUpdaterRequiresCanonicalComponent pins the exact-spelling rule: the
// branch and marker derive from --component, so a case variant must not reach
// the publisher as a second rolling proposal. The canonical spelling also
// prepares without Azure configuration, which is initialized lazily.
func TestNewUpdaterRequiresCanonicalComponent(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	config := "components:\n  istio-mesh-revision:\n    provider: azure-istio\n    paused: true\n    locations: [all]\n    constraintVersionPath: defaults.svc.aks.kubernetesVersion\n    targets:\n    - jsonPath: defaults.svc.istio.versions\n      filePath: config.yaml\n"
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AZURE_TOKEN_CREDENTIALS", "")
	for _, tt := range []struct {
		component string
		wantErr   bool
	}{
		{component: testComponent},
		{component: "ISTIO-MESH-REVISION", wantErr: true},
	} {
		t.Run(tt.component, func(t *testing.T) {
			opts := validOptions(t)
			opts.Component = tt.component
			opts.ConfigPath = configPath
			validated, err := opts.Validate(context.Background())
			if err != nil {
				t.Fatalf("Validate() error = %v", err)
			}
			completed, err := validated.Complete(context.Background())
			if err != nil {
				t.Fatalf("Complete() error = %v", err)
			}
			_, err = completed.Deps.NewUpdater(context.Background())
			if tt.wantErr != (err != nil) {
				t.Fatalf("NewUpdater() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr && !strings.Contains(err.Error(), "case-sensitive") {
				t.Errorf("NewUpdater() error = %v, want the case-sensitivity named", err)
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
