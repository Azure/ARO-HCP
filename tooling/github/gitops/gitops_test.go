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

package gitops

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runGit runs one git command in repository for the test.
func runGit(t *testing.T, repository string, args ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", repository}, args...)...)
	out, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newRepository creates a repository with one committed file.
func newRepository(t *testing.T) string {
	t.Helper()
	repository := t.TempDir()
	runGit(t, repository, "init", "--quiet")
	runGit(t, repository, "config", "user.name", "test")
	runGit(t, repository, "config", "user.email", "test@example.com")
	writeFile(t, repository, "a.txt", "one\n")
	runGit(t, repository, "add", "a.txt")
	runGit(t, repository, "commit", "--quiet", "--message", "initial")
	return repository
}

// writeFile writes content to one repository file.
func writeFile(t *testing.T, repository, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repository, name), []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

// TestGitCommitStagesOnlyIntendedPaths covers the staging contract.
func TestGitCommitStagesOnlyIntendedPaths(t *testing.T) {
	repository := newRepository(t)
	base := runGit(t, repository, "rev-parse", "HEAD")
	ops := New(repository, "https://example.invalid/ARO-HCP.git", func(context.Context) (string, error) {
		return "", os.ErrPermission
	})
	writeFile(t, repository, "a.txt", "two\n")
	writeFile(t, repository, "unrelated.txt", "noise\n")

	committed, err := ops.Commit(context.Background(), "chore: update", "bot", "bot@example.com", []string{"a.txt"})
	if err != nil {
		t.Fatalf("commit() error = %v", err)
	}
	if len(committed) != 1 || committed[0] != "a.txt" {
		t.Fatalf("committed = %v, want [a.txt]", committed)
	}
	status := runGit(t, repository, "status", "--porcelain")
	if !strings.Contains(status, "?? unrelated.txt") {
		t.Errorf("unrelated file was touched: %s", status)
	}
	if status = runGit(t, repository, "status", "--porcelain"); strings.Contains(status, "a.txt") {
		t.Errorf("intended file was left unstaged: %s", status)
	}
	files, err := ops.ChangedFiles(context.Background(), base)
	if err != nil {
		t.Fatalf("changedFiles() error = %v", err)
	}
	if len(files) != 1 || files[0] != "a.txt" {
		t.Errorf("changedFiles() = %v, want [a.txt]", files)
	}
}

// TestGitCommitRefusesPreStagedChanges covers the index guard.
func TestGitCommitRefusesPreStagedChanges(t *testing.T) {
	repository := newRepository(t)
	ops := New(repository, "https://example.invalid/ARO-HCP.git", func(context.Context) (string, error) {
		return "", os.ErrPermission
	})
	writeFile(t, repository, "a.txt", "two\n")
	writeFile(t, repository, "staged.txt", "noise\n")
	runGit(t, repository, "add", "staged.txt")

	_, err := ops.Commit(context.Background(), "chore: update", "bot", "bot@example.com", []string{"a.txt"})
	if err == nil || !strings.Contains(err.Error(), "already has staged changes") {
		t.Fatalf("commit() error = %v, want a staged-index refusal", err)
	}
	if status := runGit(t, repository, "status", "--porcelain"); !strings.Contains(status, "A  staged.txt") {
		t.Errorf("the refusal changed the index: %s", status)
	}
}

// TestRemoteTipRequiresOneRecord covers strict ls-remote parsing.
func TestRemoteTipRequiresOneRecord(t *testing.T) {
	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const ref = "refs/heads/main"
	tests := []struct {
		name    string
		output  string
		want    string
		wantErr bool
	}{
		{name: "valid", output: sha + "\t" + ref, want: sha},
		{name: "absent", output: "", want: ""},
		{name: "split lines", output: sha + "\n" + ref, wantErr: true},
		{name: "duplicate records", output: sha + "\t" + ref + "\n" + sha + "\t" + ref, wantErr: true},
		{name: "mismatched ref", output: sha + "\trefs/heads/other", wantErr: true},
		{name: "malformed sha", output: "abc\t" + ref, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			run := func(context.Context, []byte, ...string) (string, error) { return test.output, nil }
			tip, err := RemoteTip(context.Background(), run, "https://example.invalid/ARO-HCP.git", "main")
			if (err != nil) != test.wantErr || tip != test.want {
				t.Fatalf("tip = %q, err = %v", tip, err)
			}
		})
	}
}

// TestMergesCleanly covers clean and conflicting branches.
func TestMergesCleanly(t *testing.T) {
	repository := newRepository(t)
	mainBranch := runGit(t, repository, "symbolic-ref", "--short", "HEAD")
	runGit(t, repository, "checkout", "--quiet", "-b", "feature")
	writeFile(t, repository, "b.txt", "feature\n")
	runGit(t, repository, "add", "b.txt")
	runGit(t, repository, "commit", "--quiet", "--message", "feature")
	feature := runGit(t, repository, "rev-parse", "HEAD")
	runGit(t, repository, "checkout", "--quiet", mainBranch)
	writeFile(t, repository, "a.txt", "main\n")
	runGit(t, repository, "add", "a.txt")
	runGit(t, repository, "commit", "--quiet", "--message", "main")
	main := runGit(t, repository, "rev-parse", "HEAD")

	ops := New(repository, "https://example.invalid/ARO-HCP.git", func(context.Context) (string, error) { return "", nil })
	clean, err := ops.MergesCleanly(context.Background(), main, feature)
	if err != nil || !clean {
		t.Fatalf("clean merge = %t, err = %v", clean, err)
	}

	runGit(t, repository, "checkout", "--quiet", "feature")
	writeFile(t, repository, "a.txt", "feature\n")
	runGit(t, repository, "add", "a.txt")
	runGit(t, repository, "commit", "--quiet", "--message", "conflicting feature")
	conflicting := runGit(t, repository, "rev-parse", "HEAD")
	clean, err = ops.MergesCleanly(context.Background(), main, conflicting)
	if err != nil || clean {
		t.Fatalf("conflicting merge = %t, err = %v", clean, err)
	}
}

// TestFetchedTipMergesCleanly covers the shallow fetch followed by a merge check.
func TestFetchedTipMergesCleanly(t *testing.T) {
	remote := newRepository(t)
	mainBranch := runGit(t, remote, "symbolic-ref", "--short", "HEAD")
	runGit(t, remote, "checkout", "--quiet", "-b", "feature")
	writeFile(t, remote, "b.txt", "feature\n")
	runGit(t, remote, "add", "b.txt")
	runGit(t, remote, "commit", "--quiet", "--message", "feature")
	runGit(t, remote, "checkout", "--quiet", mainBranch)
	writeFile(t, remote, "a.txt", "main\n")
	runGit(t, remote, "add", "a.txt")
	runGit(t, remote, "commit", "--quiet", "--message", "main")

	local := t.TempDir()
	command := exec.Command("git", "clone", "--quiet", "--single-branch", "--branch", mainBranch, remote, local)
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("clone: %v: %s", err, out)
	}
	ops := New(local, remote, func(context.Context) (string, error) { return "", nil })
	if err := ops.Fetch(context.Background(), "feature"); err != nil {
		t.Fatalf("Fetch error = %v", err)
	}
	base := runGit(t, local, "rev-parse", "HEAD")
	featureTip := runGit(t, local, "rev-parse", "FETCH_HEAD")
	clean, err := ops.MergesCleanly(context.Background(), base, featureTip)
	if err != nil || !clean {
		t.Fatalf("fetched clean merge = %t, err = %v", clean, err)
	}

	writeFile(t, remote, "c.txt", "advanced\n")
	runGit(t, remote, "add", "c.txt")
	runGit(t, remote, "commit", "--quiet", "--message", "advance main")
	advanced := runGit(t, remote, "rev-parse", "HEAD")
	if err := ops.Fetch(context.Background(), advanced); err != nil {
		t.Fatalf("Fetch advanced base error = %v", err)
	}
	clean, err = ops.MergesCleanly(context.Background(), advanced, featureTip)
	if err != nil || !clean {
		t.Fatalf("advanced base merge = %t, err = %v", clean, err)
	}

	root := runGit(t, remote, "rev-list", "--max-parents=0", mainBranch)
	runGit(t, remote, "checkout", "--quiet", root)
	runGit(t, remote, "checkout", "--quiet", "-b", "conflict")
	writeFile(t, remote, "a.txt", "conflict\n")
	runGit(t, remote, "add", "a.txt")
	runGit(t, remote, "commit", "--quiet", "--message", "conflict")
	if err := ops.Fetch(context.Background(), "conflict"); err != nil {
		t.Fatalf("Fetch conflict error = %v", err)
	}
	clean, err = ops.MergesCleanly(context.Background(), base, "FETCH_HEAD")
	if err != nil || clean {
		t.Fatalf("fetched conflicting merge = %t, err = %v", clean, err)
	}
}

// TestShallowTwoCommitProposalConflict covers a proposal whose shallow parent is another proposal commit.
func TestShallowTwoCommitProposalConflict(t *testing.T) {
	remote := newRepository(t)
	mainBranch := runGit(t, remote, "symbolic-ref", "--short", "HEAD")
	runGit(t, remote, "checkout", "--quiet", "-b", "proposal")
	writeFile(t, remote, "a.txt", "proposal\n")
	runGit(t, remote, "add", "a.txt")
	runGit(t, remote, "commit", "--quiet", "--message", "proposal first")
	writeFile(t, remote, "b.txt", "proposal\n")
	runGit(t, remote, "add", "b.txt")
	runGit(t, remote, "commit", "--quiet", "--message", "proposal second")
	runGit(t, remote, "checkout", "--quiet", mainBranch)
	writeFile(t, remote, "a.txt", "main\n")
	runGit(t, remote, "add", "a.txt")
	runGit(t, remote, "commit", "--quiet", "--message", "main")

	local := t.TempDir()
	command := exec.Command("git", "clone", "--quiet", "--single-branch", "--branch", mainBranch, remote, local)
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("clone: %v: %s", err, out)
	}
	ops := New(local, remote, func(context.Context) (string, error) { return "", nil })
	if err := ops.Fetch(context.Background(), "proposal"); err != nil {
		t.Fatalf("Fetch error = %v", err)
	}
	base := runGit(t, local, "rev-parse", "HEAD")
	tip := runGit(t, local, "rev-parse", "FETCH_HEAD")
	clean, err := ops.MergesCleanly(context.Background(), base, tip)
	if err != nil || clean {
		t.Fatalf("two-commit proposal merge = %t, err = %v", clean, err)
	}
}

// TestSameChanges covers comparing what two commits change, from their own bases, when another
// pull request edited the same file after the first commit was cut.
func TestSameChanges(t *testing.T) {
	repository := newRepository(t)
	mainBranch := runGit(t, repository, "symbolic-ref", "--short", "HEAD")
	writeFile(t, repository, "shared.yaml", "a:\n  digest: old\nb:\n  digest: old\nsibling: old\n")
	runGit(t, repository, "add", "shared.yaml")
	runGit(t, repository, "commit", "--quiet", "--message", "shared file")
	runGit(t, repository, "checkout", "--quiet", "-b", "bundle")
	writeFile(t, repository, "shared.yaml", "a:\n  digest: new\nb:\n  digest: old\nsibling: old\n")
	runGit(t, repository, "commit", "--quiet", "--all", "--message", "bundle digest")
	tip := runGit(t, repository, "rev-parse", "HEAD")
	runGit(t, repository, "checkout", "--quiet", mainBranch)
	writeFile(t, repository, "shared.yaml", "a:\n  digest: old\nb:\n  digest: old\nsibling: edited\n")
	runGit(t, repository, "commit", "--quiet", "--all", "--message", "sibling bundle digest")
	base := runGit(t, repository, "rev-parse", "HEAD")

	tests := []struct {
		name    string
		content string
		want    bool
	}{
		{name: "same digest on a base another bundle edited", content: "a:\n  digest: new\nb:\n  digest: old\nsibling: edited\n", want: true},
		{name: "different digest", content: "a:\n  digest: newer\nb:\n  digest: old\nsibling: edited\n", want: false},
		{name: "digest not updated", content: "a:\n  digest: old\nb:\n  digest: old\nsibling: edited\n", want: false},
		{name: "also rewrites the sibling line", content: "a:\n  digest: new\nb:\n  digest: old\nsibling: other\n", want: false},
		{name: "same line change under a different parent", content: "a:\n  digest: old\nb:\n  digest: new\nsibling: edited\n", want: false},
	}
	ops := New(repository, "https://example.invalid/ARO-HCP.git", func(context.Context) (string, error) { return "", nil })
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runGit(t, repository, "checkout", "--quiet", "--detach", base)
			writeFile(t, repository, "shared.yaml", test.content)
			runGit(t, repository, "commit", "--quiet", "--all", "--allow-empty", "--message", "render")
			head := runGit(t, repository, "rev-parse", "HEAD")
			same, err := ops.SameChanges(context.Background(), base, tip, base, head)
			if err != nil || same != test.want {
				t.Fatalf("SameChanges = %t, err = %v, want %t", same, err, test.want)
			}
			if test.name == "same digest on a base another bundle edited" {
				redundant, err := ops.SameChanges(context.Background(), head, tip, head, head)
				if err != nil || !redundant {
					t.Fatalf("proposal already contained in the base: redundant=%t err=%v", redundant, err)
				}
			}
		})
	}
}

// TestSameChangesFollowsAFileRenamedOnTheBase covers a rename on the base after the branch was cut:
// the comparison must see the edit at the new name and tell different digests apart.
func TestSameChangesFollowsAFileRenamedOnTheBase(t *testing.T) {
	repository := newRepository(t)
	mainBranch := runGit(t, repository, "symbolic-ref", "--short", "HEAD")
	writeFile(t, repository, "shared.yaml", "a:\n  digest: old\nb:\n  other: value\n")
	runGit(t, repository, "add", "shared.yaml")
	runGit(t, repository, "commit", "--quiet", "--message", "shared file")
	runGit(t, repository, "checkout", "--quiet", "-b", "bundle")
	writeFile(t, repository, "shared.yaml", "a:\n  digest: new\nb:\n  other: value\n")
	runGit(t, repository, "commit", "--quiet", "--all", "--message", "bundle digest")
	tip := runGit(t, repository, "rev-parse", "HEAD")
	runGit(t, repository, "checkout", "--quiet", mainBranch)
	runGit(t, repository, "mv", "shared.yaml", "renamed.yaml")
	runGit(t, repository, "commit", "--quiet", "--message", "rename the shared file")
	base := runGit(t, repository, "rev-parse", "HEAD")

	tests := []struct {
		name    string
		content string
		want    bool
	}{
		{name: "same digest at the new name", content: "a:\n  digest: new\nb:\n  other: value\n", want: true},
		{name: "different digest at the new name", content: "a:\n  digest: other\nb:\n  other: value\n", want: false},
	}
	ops := New(repository, "https://example.invalid/ARO-HCP.git", func(context.Context) (string, error) { return "", nil })
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runGit(t, repository, "checkout", "--quiet", "--detach", base)
			writeFile(t, repository, "renamed.yaml", test.content)
			runGit(t, repository, "commit", "--quiet", "--all", "--message", "render")
			head := runGit(t, repository, "rev-parse", "HEAD")
			same, err := ops.SameChanges(context.Background(), base, tip, base, head)
			if err != nil || same != test.want {
				t.Fatalf("SameChanges = %t, err = %v, want %t", same, err, test.want)
			}
		})
	}
}

// TestSameChangesWhenTheBaseAdvancesAfterThePreparation covers a render prepared on an older base
// than the one it is compared against.
func TestSameChangesWhenTheBaseAdvancesAfterThePreparation(t *testing.T) {
	// The edited lines are separated by unchanged ones: adjacent edits would be a textual conflict.
	content := func(digest, sibling, later string) string {
		return "a:\n  digest: " + digest + "\nspacer: one\nspacer: two\nsibling: " + sibling + "\nspacer: three\nspacer: four\nlater: " + later + "\n"
	}
	repository := newRepository(t)
	mainBranch := runGit(t, repository, "symbolic-ref", "--short", "HEAD")
	writeFile(t, repository, "shared.yaml", content("old", "old", "old"))
	runGit(t, repository, "add", "shared.yaml")
	runGit(t, repository, "commit", "--quiet", "--message", "shared file")
	runGit(t, repository, "checkout", "--quiet", "-b", "bundle")
	writeFile(t, repository, "shared.yaml", content("new", "old", "old"))
	runGit(t, repository, "commit", "--quiet", "--all", "--message", "bundle digest")
	tip := runGit(t, repository, "rev-parse", "HEAD")
	runGit(t, repository, "checkout", "--quiet", mainBranch)
	writeFile(t, repository, "shared.yaml", content("old", "edited", "old"))
	runGit(t, repository, "commit", "--quiet", "--all", "--message", "sibling bundle digest")
	prepared := runGit(t, repository, "rev-parse", "HEAD")
	writeFile(t, repository, "shared.yaml", content("old", "edited", "edited"))
	runGit(t, repository, "commit", "--quiet", "--all", "--message", "another bundle digest after the render was prepared")
	current := runGit(t, repository, "rev-parse", "HEAD")

	runGit(t, repository, "checkout", "--quiet", "--detach", prepared)
	writeFile(t, repository, "shared.yaml", content("new", "edited", "old"))
	runGit(t, repository, "commit", "--quiet", "--all", "--message", "render")
	head := runGit(t, repository, "rev-parse", "HEAD")

	ops := New(repository, "https://example.invalid/ARO-HCP.git", func(context.Context) (string, error) { return "", nil })
	same, err := ops.SameChanges(context.Background(), current, tip, prepared, head)
	if err != nil || !same {
		t.Fatalf("SameChanges = %t, err = %v, want true", same, err)
	}
}
