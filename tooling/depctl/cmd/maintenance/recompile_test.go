// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package maintenance

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/orchestration"
)

// Rejects publication against any base the maintenance policy cannot verify.
func TestRecompilePublishBaseValidation(t *testing.T) {
	raw := rawRecompileTargetOptions{repository: "Azure/ARO-HCP", base: "release/1.2+hotfix", publish: true}
	validated, err := raw.Validate()
	if err == nil || !strings.Contains(err.Error(), "--publish requires base main") {
		t.Fatalf("expected publication to require base main, got %+v, %v", validated, err)
	}
}

func TestRecompileExpectedBaseValidation(t *testing.T) {
	for _, tc := range []struct {
		name, base     string
		publish, valid bool
	}{
		{name: "full revision for publication", base: compilerFixtureSHA, publish: true, valid: true},
		{name: "abbreviated revision", base: compilerFixtureSHA[:8], publish: true},
		{name: "without publication", base: compilerFixtureSHA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := rawRecompileTargetOptions{repository: compilerFixtureRepo, base: "main", publish: tc.publish, expectBase: tc.base}
			_, err := raw.Validate()
			if tc.valid && err != nil || !tc.valid && (err == nil || !strings.Contains(err.Error(), "--expect-base")) {
				t.Fatalf("expected base validation: %v", err)
			}
		})
	}
}

// Rejects an expectation that no longer matches any open proposal.
func TestRecompileExpectHeadRequiresExistingProposal(t *testing.T) {
	compilerFixtureCLI(t)
	t.Setenv("DEPCTL_FIXTURE_PRS", "[]")
	t.Setenv("GH_TOKEN", "fixture-token")
	t.Setenv("CI_TOKEN", "fixture-token")
	compilerFixtureRepoInit(t, "v1.4.8")
	cmd := newRecompileTargetCommand()
	var out bytes.Buffer
	cmd.SetOut(io.Discard)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--publish", "--expect-head", compilerFixtureSHA, "--repository", compilerFixtureRepo, "--base", "main", "--run-id", "42"})
	if err := cmd.ExecuteContext(t.Context()); err == nil || !strings.Contains(out.String(), "the expected upgrade proposal is no longer open") {
		t.Fatalf("expected a missing-proposal error, got %q, %v", out.String(), err)
	}
}

func TestRecompileBaseValidation(t *testing.T) {
	for _, tc := range []struct {
		branch string
		valid  bool
	}{
		{branch: "main", valid: true},
		{branch: "release/stable", valid: true},
		{branch: "release/1.2+hotfix", valid: true},
		{branch: "release/π", valid: true},
		{branch: ""},
		{branch: "HEAD"},
		{branch: "-release"},
		{branch: "release//stable"},
		{branch: "release/.hidden"},
		{branch: "release/foo.lock/hotfix"},
		{branch: "release/hotfix."},
		{branch: "release/1..2"},
		{branch: "release/topic@{1}"},
		{branch: "release/topic:other"},
		{branch: "release/topic\t"},
		{branch: "release/topic\x7f"},
	} {
		t.Run(tc.branch, func(t *testing.T) {
			raw := rawRecompileTargetOptions{repository: "Azure/ARO-HCP", base: tc.branch}
			validated, err := raw.Validate()
			if !tc.valid {
				if err == nil || !strings.Contains(err.Error(), "--base must name a branch") {
					t.Fatalf("expected a base branch error, got %v", err)
				}
				return
			}
			if err != nil || validated.params.Base != tc.branch {
				t.Fatalf("expected base %q unchanged, got %+v, %v", tc.branch, validated, err)
			}
		})
	}
}

func TestRecompileReuseRejectsStagedReadmeBeforeCompilerLookup(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.Symlink(gitPath, filepath.Join(bin, "git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin) // Git is available; the compiler is not.
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Chdir(t.TempDir())
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "git", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return string(out)
	}
	git("init", "--quiet", "--initial-branch=main")
	if err := os.WriteFile("README.md", []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "README.md")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.com", "commit", "--quiet", "-m", "Base")
	if err := os.WriteFile("README.md", []byte("staged user edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "README.md")

	prepare := recompilePreparation{log: io.Discard}
	target := orchestration.RecompileTarget{Existing: true, Branch: "upgrade-agentic-workflows-1", Head: strings.TrimSpace(git("rev-parse", "HEAD")), Number: 1}
	if _, _, err := prepare.run(t.Context(), compilerFixtureRepo, "refs/remotes/origin/main", target, ""); err == nil || !strings.Contains(err.Error(), "check staged files before reusing proposal: upgrade changed files outside .github") {
		t.Fatalf("expected an early scope error, got %v", err)
	}
	if got := git("symbolic-ref", "--short", "HEAD"); got != "main\n" {
		t.Fatalf("preparation switched branches: %q", got)
	}
	if got := git("show", ":README.md"); got != "staged user edit\n" {
		t.Fatalf("preparation changed the staged README: %q", got)
	}
}
