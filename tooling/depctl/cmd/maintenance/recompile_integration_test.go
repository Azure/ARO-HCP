// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package maintenance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	gh "github.com/google/go-github/v69/github"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/actions"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/orchestration"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

const (
	compilerFixtureRepo        = "Azure/ARO-HCP"
	compilerFixtureBranch      = "upgrade-agentic-workflows-42"
	compilerFixtureSHA         = "c35393777e5604a63721d09512263b1383301d4f"
	compilerFixtureLock        = ".github/workflows/fixture.lock.yml"
	compilerFixtureAgent       = ".github/agents/agentic-workflows.agent.md"
	compilerFixtureSetupOld    = "1111111111111111111111111111111111111111"
	compilerFixtureSetupNew    = "2222222222222222222222222222222222222222"
	compilerFixtureArtifactOld = "3333333333333333333333333333333333333333"
	compilerFixtureArtifactNew = "4444444444444444444444444444444444444444"
)

func TestMain(m *testing.M) {
	if os.Getenv("DEPCTL_COMPILER_FIXTURE") == "1" {
		switch filepath.Base(os.Args[0]) {
		case "gh":
			os.Exit(compilerFixtureGH(os.Args[1:]))
		case "depctl-fixture":
			if err := compilerFixtureDepctl(os.Args[1:]); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(2)
			}
			os.Exit(0)
		}
	}
	os.Exit(m.Run())
}

func compilerFixtureDepctl(args []string) error {
	if len(args) >= 2 && args[0] == "maintenance" && args[1] == "verify-upgrade" {
		return nil
	}
	if len(args) != 6 || !slices.Equal(args[:2], []string{"actions", "compiler-artifact"}) {
		return fmt.Errorf("unexpected fixture command %v", args)
	}
	switch args[2] {
	case "--ref":
		if os.Getenv("DEPCTL_FIXTURE_ARTIFACT") != "" {
			if err := os.WriteFile(args[5], []byte(compilerFixtureCache("v1.4.8", compilerFixtureSetupNew, compilerFixtureArtifactNew)), 0o600); err != nil {
				return err
			}
			fmt.Println(compilerFixtureArtifactNew)
		}
		return nil
	case "--verify-sha":
		cache, err := os.ReadFile(args[5])
		if err != nil {
			return err
		}
		repo, err := repository.Open(".")
		if err != nil {
			return err
		}
		return actions.VerifyCompilerArtifact(context.Background(), repo, args[3], cache)
	default:
		return fmt.Errorf("unexpected artifact command %v", args)
	}
}

// Serves local compiler, prompt and proposal fixtures without a real GitHub credential.
func compilerFixtureGH(args []string) int {
	switch {
	case len(args) >= 2 && slices.Equal(args[:2], []string{"pr", "list"}):
		fmt.Println(os.Getenv("DEPCTL_FIXTURE_PRS"))
	case slices.Equal(args, []string{"api", "repos/Azure/ARO-HCP/pulls/7184"}):
		fmt.Println(os.Getenv("DEPCTL_FIXTURE_PR"))
	case slices.Equal(args, []string{"aw", "version"}):
		fmt.Fprintln(os.Stderr, "gh aw version v1.4.8")
	case slices.Equal(args, []string{"api", "repos/github/gh-aw/releases/latest", "--jq", ".tag_name"}):
		fmt.Println("v1.4.8")
	case slices.Equal(args, []string{"api", "repos/github/gh-aw/releases/tags/v1.4.9", "--jq", `select(.prerelease == false and .draft == false) | .tag_name`}):
		// An upstream prerelease is not returned by the stable release filter.
	case slices.Equal(args, []string{"extension", "install", "github/gh-aw", "--pin", "v1.4.8"}):
	case slices.Equal(args, []string{"api", "users/" + orchestration.RecompileActor, "--jq", ".id"}):
		fmt.Println("42")
	case slices.Equal(args, []string{"aw", "upgrade", "--yes"}):
	case slices.Equal(args, []string{"api", "repos/github/gh-aw/commits/v1.4.8", "--jq", ".sha"}):
		fmt.Println(compilerFixtureSHA)
	case slices.Equal(args, []string{"aw", "compile", "--strict"}):
		if os.Getenv("DEPCTL_FIXTURE_NO_COMPILE") != "" {
			fmt.Fprintln(os.Stderr, "compiler should not run for a comment-only repair")
			return 1
		}
		if advance := os.Getenv("DEPCTL_FIXTURE_ADVANCE"); advance != "" {
			cmd := exec.Command("git", "--git-dir", os.Getenv("DEPCTL_FIXTURE_REMOTE"), "update-ref", "refs/heads/main", advance)
			if out, err := cmd.CombinedOutput(); err != nil {
				fmt.Fprintf(os.Stderr, "advance fixture remote: %v: %s\n", err, out)
				return 1
			}
		}
		if err := compileFixtureTokens(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		artifact := compilerFixtureArtifactOld
		if os.Getenv("DEPCTL_FIXTURE_ARTIFACT") != "" {
			artifact = compilerFixtureArtifactNew
		}
		if err := os.WriteFile(compilerCache, []byte(compilerFixtureCache("v1.4.8", compilerFixtureSetupNew, artifact)), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		setup := compilerFixtureSetupNew
		if os.Getenv("DEPCTL_FIXTURE_INVALID_SETUP") != "" {
			setup = compilerFixtureSetupOld
		}
		if err := os.WriteFile(compilerFixtureLock, []byte(compilerFixtureWorkflow("v1.4.8", setup, artifact)), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	default:
		fmt.Fprintln(os.Stderr, "unexpected gh command", args)
		return 2
	}
	return 0
}

func compilerFixtureCLI(t *testing.T) string {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	for _, command := range []string{"gh", "depctl-fixture"} {
		if err := os.Symlink(binary, filepath.Join(bin, command)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("DEPCTL_COMPILER_FIXTURE", "1")
	return filepath.Join(bin, "depctl-fixture")
}

func compilerFixtureMetadata(version string) string {
	return fmt.Sprintf("# gh-aw-metadata: {\"compiler_version\":%q}\n", version)
}

func compilerFixtureWorkflow(version, setup, artifact string) string {
	return compilerFixtureMetadata(version) + fmt.Sprintf("jobs:\n  fixture:\n    steps:\n    - uses: %s@%s # %s\n    - uses: actions/download-artifact@%s\n", compilerSetup, setup, version, artifact)
}

func compilerFixtureCache(version, setup, artifact string) string {
	return fmt.Sprintf(`{"entries":{%q:{"repo":%q,"version":%q,"sha":%q},"actions/download-artifact@v8.0.2":{"repo":"actions/download-artifact","version":"v8.0.2","sha":%q}}}`+"\n", compilerSetup+"@"+version, compilerSetup, version, setup, artifact)
}

func compilerFixtureCopilot(version, setup string) string {
	return fmt.Sprintf("# Preserve this workflow as written.\njobs:\n  copilot-setup-steps:\n    steps:\n    - uses: actions/checkout@%s\n    - name: Install gh-aw\n      uses: %s@%s # %s\n      with:\n        version: %s\n        example: unchanged\n", compilerFixtureSHA, copilotSetupAction, setup, version, version)
}

func compilerFixtureGit(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "git", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func compilerFixtureWrite(t *testing.T, path, value string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
}

// FixtureGlobalConfig creates the fixture's empty global Git configuration
// file and points the environment at it, so the test never inherits a
// developer's personal settings. Tests that cover global configuration write
// their settings into the returned file after calling it.
func fixtureGlobalConfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", path)
	return path
}

func compilerFixtureRepoInit(t *testing.T, version string) string {
	t.Helper()
	t.Chdir(t.TempDir())
	// A CI job exporting its own bot identity must not override the checkout
	// identity that the candidate commit is required to carry. The fixture
	// isolates Git configuration behind an empty test-owned global file and
	// no system file so a developer's personal settings (signing keys,
	// aliases, comment characters, cleanup modes) cannot change what the
	// test runs, even when GIT_CONFIG_GLOBAL is already set in the
	// environment.
	t.Setenv("GIT_AUTHOR_NAME", "github-actions[bot]")
	t.Setenv("GIT_AUTHOR_EMAIL", "github-actions[bot]@users.noreply.github.com")
	t.Setenv("GIT_COMMITTER_NAME", "github-actions[bot]")
	t.Setenv("GIT_COMMITTER_EMAIL", "github-actions[bot]@users.noreply.github.com")
	fixtureGlobalConfig(t)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	compilerFixtureGit(t, "init", "--quiet", "--initial-branch=main")
	compilerFixtureGit(t, "config", "user.name", "Fixture")
	compilerFixtureGit(t, "config", "user.email", "fixture@example.invalid")
	setup := compilerFixtureSetupOld
	if version == "v1.4.8" {
		setup = compilerFixtureSetupNew
	}
	compilerFixtureWrite(t, compilerFixtureLock, compilerFixtureWorkflow(version, setup, compilerFixtureArtifactOld))
	compilerFixtureWrite(t, compilerCache, compilerFixtureCache(version, setup, compilerFixtureArtifactOld))
	compilerFixtureWrite(t, copilotSetupWorkflow, compilerFixtureCopilot(version, setup))
	compilerFixtureWrite(t, compilerFixtureAgent, "https://"+promptRoot+"refs/heads/main/.github/aw/example.md\n")
	compilerFixtureWrite(t, compilerSettings, "{}\n")
	compilerFixtureWrite(t, "Makefile", "yamlfmt verify-yamlfmt:\n\t@true\n")
	compilerFixtureWrite(t, "config/Makefile", "detect-change:\n\t@true\n")
	compilerFixtureGit(t, "add", ".")
	compilerFixtureGit(t, "commit", "-qm", "Compiler fixture")
	base := compilerFixtureGit(t, "rev-parse", "HEAD")
	compilerFixtureGit(t, "update-ref", "refs/remotes/origin/main", base)
	return base
}

func TestRecompileSelectCommand(t *testing.T) {
	compilerFixtureCLI(t)
	const listed = `[{"number":7184,"headRefName":"upgrade-agentic-workflows-42","author":{"login":"app/aro-hcp-robot"}}]`
	const detail = `{"state":"open","title":"` + orchestration.RecompileTitle + `","user":{"login":"aro-hcp-robot[bot]"},"base":{"ref":"release/1.2+hotfix"},"head":{"ref":"upgrade-agentic-workflows-42","repo":{"full_name":"Azure/ARO-HCP"}`
	for _, tc := range []struct{ name, list, pr, flag, want, wantErr string }{
		{name: "reuse without run ID", list: listed, pr: detail + `,"sha":"` + compilerFixtureSHA + `"}}`, want: "7184 " + compilerFixtureBranch + " " + compilerFixtureSHA + "\n"},
		{name: "missing head", list: listed, pr: detail + `}}`, wantErr: "must have a full head SHA"},
		{name: "omitted PR", list: "[]", flag: "--run-id=42", want: "new " + compilerFixtureBranch + "\n"},
		{name: "explicit zero", list: "[]", flag: "--expect-pr=0", wantErr: "positive PR number"},
		{name: "new branch needs run ID", list: "[]", wantErr: "--run-id is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DEPCTL_FIXTURE_PRS", tc.list)
			t.Setenv("DEPCTL_FIXTURE_PR", tc.pr)
			cmd := newRecompileTargetCommand()
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(io.Discard)
			args := []string{"--select-only", "--repository", compilerFixtureRepo, "--base", "release/1.2+hotfix"}
			if tc.flag != "" {
				args = append(args, tc.flag)
			}
			cmd.SetArgs(args)
			err := cmd.ExecuteContext(t.Context())
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || strings.Contains(out.String(), compilerFixtureBranch) {
					t.Fatalf("stdout=%q, error=%v; wanted no target and %q", out.String(), err, tc.wantErr)
				}
				return
			}
			if err != nil || out.String() != tc.want {
				t.Fatalf("stdout=%q, error=%v; wanted %q", out.String(), err, tc.want)
			}
		})
	}
}

func TestRecompilePreparationCommitsOnlyUpgrade(t *testing.T) {
	binary := compilerFixtureCLI(t)
	for _, tc := range []struct{ version, branch string }{{"v1.4.8", "main"}, {"v1.4.7", compilerFixtureBranch}} {
		t.Run(tc.version, func(t *testing.T) {
			compilerFixtureRepoInit(t, tc.version)
			if tc.branch != "main" {
				copilot := compilerFixtureCopilot(tc.version, compilerFixtureSetupOld)
				compilerFixtureWrite(t, copilotSetupWorkflow, strings.Replace(copilot, " # "+tc.version, " # v1.4.6", 1))
				compilerFixtureGit(t, "commit", "-qam", "Stale Copilot release comment")
				compilerFixtureGit(t, "update-ref", "refs/remotes/origin/main", "HEAD")
			}
			var log bytes.Buffer
			p := recompilePreparation{binary: binary, log: &log}
			version, err := p.bootstrap(t.Context(), "")
			if err != nil {
				t.Fatalf("bootstrap compiler: %v", err)
			}
			result, err := p.run(t.Context(), compilerFixtureRepo, "refs/remotes/origin/main", orchestration.RecompileTarget{Branch: compilerFixtureBranch}, version)
			if err != nil || result.ready != (tc.branch != "main") || result.regenerated != result.ready {
				t.Fatalf("result=%+v, err=%v", result, err)
			}
			if got := compilerFixtureGit(t, "branch", "--show-current"); got != tc.branch {
				t.Fatalf("checkout branch = %q, want %q", got, tc.branch)
			}
			if !result.ready {
				if !strings.Contains(log.String(), copilotSetupAction+"@"+compilerFixtureSetupNew+" with version v1.4.8") {
					t.Fatalf("current result didn't identify the verified pair: %s", &log)
				}
				return
			}
			if got := compilerFixtureGit(t, "diff", "--name-only", "origin/main", "HEAD"); got != compilerFixtureAgent+"\n"+compilerCache+"\n"+copilotSetupWorkflow+"\n"+compilerFixtureLock {
				t.Fatalf("unexpected candidate paths: %s", got)
			}
			if got := compilerFixtureGit(t, "show", "HEAD:"+compilerFixtureAgent); !strings.Contains(got, promptRoot+compilerFixtureSHA+"/") {
				t.Fatalf("candidate did not pin its dispatcher prompt: %s", got)
			}
			const identity = "aro-hcp-robot[bot] <42+aro-hcp-robot[bot]@users.noreply.github.com>"
			if got := compilerFixtureGit(t, "show", "-s", "--format=%an <%ae>", "HEAD"); got != identity {
				t.Fatalf("candidate author = %q", got)
			}
			if got := compilerFixtureGit(t, "show", "-s", "--format=%cn <%ce>", "HEAD"); got != identity {
				t.Fatalf("candidate committer = %q", got)
			}
			got, err := os.ReadFile(copilotSetupWorkflow)
			if err != nil || string(got) != compilerFixtureCopilot(version, compilerFixtureSetupNew) {
				t.Fatalf("candidate didn't update only the Copilot pair: %v\n%s", err, got)
			}
			head := compilerFixtureGit(t, "rev-parse", "HEAD")
			log.Reset()
			if result, err := p.run(t.Context(), compilerFixtureRepo, head, orchestration.RecompileTarget{Branch: "unused"}, version); err != nil || result.ready {
				t.Fatalf("second run emitted another candidate: result=%+v, err=%v\n%s", result, err, &log)
			}
		})
	}
}

// Verifies that preparation keeps reading the developer's global Git
// configuration: a candidate identity resolved from it (with no
// checkout-local identity and no bootstrap) must survive the hostile
// runner identity variables, and a url.*.insteadOf rewrite must remain
// active for the fetch of an existing proposal from a local mirror
// that the rewritten remote URL alone can reach.
func TestRecompilePreparationKeepsGlobalGitConfig(t *testing.T) {
	binary := compilerFixtureCLI(t)
	for _, tc := range []struct {
		name     string
		identity string
		setting  func(mirror string) string
		extra    func(t *testing.T, target *orchestration.RecompileTarget, mirror string)
	}{
		{name: "identity from global config", identity: "Global Identity <global@example.invalid>", setting: func(string) string {
			return "[user]\n\tname = Global Identity\n\temail = global@example.invalid\n"
		}, extra: func(t *testing.T, _ *orchestration.RecompileTarget, _ string) {
			// Without a checkout identity the candidate must fall back to
			// the global one instead of failing to resolve an author.
			compilerFixtureGit(t, "config", "--unset", "user.name")
			compilerFixtureGit(t, "config", "--unset", "user.email")
		}},
		{name: "url rewrite from global config", identity: "Fixture <fixture@example.invalid>", setting: func(mirror string) string {
			return "[url \"" + mirror + "\"]\n\tinsteadOf = https://example.invalid/rewrite\n"
		}, extra: func(t *testing.T, target *orchestration.RecompileTarget, mirror string) {
			// The proposal branch lives only in the local mirror; origin
			// points at the unreachable rewritten URL, so the preparation
			// fetch fails unless global configuration stays active. The
			// branch carries the same stale Copilot release comment as main,
			// so the candidate is the comment-only repair.
			t.Setenv("DEPCTL_FIXTURE_NO_COMPILE", "1")
			compilerFixtureGit(t, "init", "--bare", "--quiet", mirror)
			compilerFixtureGit(t, "switch", "-q", "--detach")
			compilerFixtureGit(t, "commit", "--allow-empty", "-qm", "Existing proposal")
			target.Head = compilerFixtureGit(t, "rev-parse", "HEAD")
			compilerFixtureGit(t, "push", "--quiet", mirror, "HEAD:refs/heads/"+target.Branch)
			compilerFixtureGit(t, "switch", "-q", "main")
			compilerFixtureGit(t, "remote", "add", "origin", "https://example.invalid/rewrite")
			target.Existing, target.Number = true, 7184
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mirror := filepath.Join(t.TempDir(), "mirror.git")
			// The fixture's own empty config file becomes this test's global
			// configuration; the per-case settings are written into it.
			compilerFixtureRepoInit(t, "v1.4.8")
			if err := os.WriteFile(os.Getenv("GIT_CONFIG_GLOBAL"), []byte(tc.setting(mirror)), 0o600); err != nil {
				t.Fatal(err)
			}
			copilot := compilerFixtureCopilot("v1.4.8", compilerFixtureSetupNew)
			compilerFixtureWrite(t, copilotSetupWorkflow, strings.Replace(copilot, " # v1.4.8", " # v1.4.6", 1))
			compilerFixtureGit(t, "commit", "-qam", "Stale Copilot release comment")
			compilerFixtureGit(t, "update-ref", "refs/remotes/origin/main", "HEAD")
			var target orchestration.RecompileTarget
			target.Branch = compilerFixtureBranch
			tc.extra(t, &target, mirror)
			var log bytes.Buffer
			p := recompilePreparation{binary: binary, log: &log}
			// No bootstrap: the local preparation path runs with whatever
			// identity the Git configuration files provide.
			result, err := p.run(t.Context(), compilerFixtureRepo, "refs/remotes/origin/main", target, "")
			if err != nil || !result.ready {
				t.Fatalf("result=%+v, err=%v\n%s", result, err, &log)
			}
			if got := compilerFixtureGit(t, "show", "-s", "--format=%an <%ae>", "HEAD"); got != tc.identity {
				t.Fatalf("candidate author = %q", got)
			}
			if got := compilerFixtureGit(t, "show", "-s", "--format=%cn <%ce>", "HEAD"); got != tc.identity {
				t.Fatalf("candidate committer = %q", got)
			}
		})
	}
}

// Generate the injected steps from the fixture compiler's actual mapping.
func compileFixtureTokens() error {
	data, err := os.ReadFile(compilerSettings)
	if err != nil {
		return fmt.Errorf("read settings: %w", err)
	}
	var config struct {
		Pins map[string]string `json:"action_pins"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return fmt.Errorf("decode settings: %w", err)
	}
	pin := config.Pins["actions/create-github-app-token@v3.4.0"]
	if pin == "" {
		return nil
	}
	for _, name := range []string{"dependabot-remediation", "tool-version-updates"} {
		if err := os.WriteFile(".github/workflows/"+name+".lock.yml", []byte(compilerFixtureMetadata("v1.4.8")+"jobs:\n  issue:\n    steps:\n      - uses: "+pin+"\n"), 0644); err != nil {
			return fmt.Errorf("compile %s: %w", name, err)
		}
	}
	return nil
}

// TestRecompileTokenMapping follows a source bump once without a compiler release.
func TestRecompileTokenMapping(t *testing.T) {
	for _, version := range []string{"v1.4.7", "v1.4.8"} {
		t.Run(version, func(t *testing.T) { testTokenMapping(t, version) })
	}
}

// Exercise both a compiler upgrade and a same-version refresh after main advances.
func testTokenMapping(t *testing.T, version string) {
	t.Helper()
	binary := compilerFixtureCLI(t)
	compilerFixtureRepoInit(t, version)
	const action = "actions/create-github-app-token@"
	settings := `{"other":true,"action_pins":{"` + action + `v3.4.0":"` + action + compilerFixtureSetupOld + `"}}`
	compilerFixtureWrite(t, compilerSettings, settings)
	compilerFixtureWrite(t, ".github/workflows/gh-aw-recompile.md", "    uses: "+action+compilerFixtureSetupOld+" # v3.4.0\n")
	compilerFixtureGit(t, "add", ".")
	compilerFixtureGit(t, "commit", "-qm", "Old token pin")
	old := compilerFixtureGit(t, "rev-parse", "HEAD")
	remote := filepath.Join(t.TempDir(), "origin.git")
	compilerFixtureGit(t, "init", "--bare", "--quiet", remote)
	compilerFixtureGit(t, "remote", "add", "origin", remote)
	compilerFixtureGit(t, "push", "--quiet", "origin", "HEAD:refs/heads/refresh")
	compilerFixtureWrite(t, ".github/workflows/gh-aw-recompile.md", "    uses: "+action+compilerFixtureSetupNew+" # v3.5.0\n")
	compilerFixtureGit(t, "add", ".")
	compilerFixtureGit(t, "commit", "-qm", "Update token source")
	p := recompilePreparation{binary: binary, log: io.Discard}
	for _, branch := range []string{"refresh", "repeat"} {
		target := orchestration.RecompileTarget{Branch: branch}
		if branch == "refresh" {
			target.Existing = true
			target.Head = old
			target.Number = 42
		}
		result, err := p.run(t.Context(), compilerFixtureRepo, "HEAD", target, "v1.4.8")
		if err != nil || result.ready != (branch == "refresh") {
			t.Fatalf("%s: %+v, %v", branch, result, err)
		}
		if got := compilerFixtureGit(t, "show", "HEAD:"+compilerSettings); got != strings.Replace(settings, compilerFixtureSetupOld, compilerFixtureSetupNew, 1) {
			t.Fatalf("unexpected token settings: %s", got)
		}
		for _, name := range []string{"dependabot-remediation", "tool-version-updates"} {
			if got := compilerFixtureGit(t, "show", "HEAD:.github/workflows/"+name+".lock.yml"); !strings.Contains(got, "- uses: "+action+compilerFixtureSetupNew) {
				t.Fatalf("stale token in %s: %s", name, got)
			}
		}
	}
}

// TestTokenRefreshScope rejects unrelated edits before committing the refresh.
func TestTokenRefreshScope(t *testing.T) {
	for name, want := range map[string]string{
		"other.yml":        "action refresh changed an unrelated file: .github/workflows/other.yml",
		"fixture.lock.yml": "formatter changed compiler output",
		"aw.json":          "staged token mapping differs from prepared settings",
	} {
		t.Run(name, func(t *testing.T) {
			compilerFixtureRepoInit(t, "v1.4.8")
			compilerFixtureWrite(t, "Makefile", "yamlfmt:\n\t@echo drift >> .github/workflows/"+name+"\n")
			compilerFixtureGit(t, "commit", "-qam", "Formatter fixture")
			head := compilerFixtureGit(t, "rev-parse", "HEAD")
			p := recompilePreparation{log: io.Discard}
			_, err := p.verifyCandidate(t.Context(), recompileCandidate{base: head, ref: head, version: "v1.4.8", tokenSettings: []byte("{}\n")}, orchestration.RecompileTarget{})
			if err == nil || !strings.Contains(err.Error(), want) || compilerFixtureGit(t, "rev-parse", "HEAD") != head {
				t.Fatalf("unexpected token refresh: %v", err)
			}
		})
	}
}

func TestRecompileArtifactLeavesCopilotUnchanged(t *testing.T) {
	binary := compilerFixtureCLI(t)
	t.Setenv("DEPCTL_FIXTURE_ARTIFACT", "1")
	t.Setenv("DEPCTL_FIXTURE_PRS", "[]")
	compilerFixtureRepoInit(t, "v1.4.8")
	copilotWithOldComment := strings.Replace(compilerFixtureCopilot("v1.4.8", compilerFixtureSetupNew), " # v1.4.8", " # v1.4.7", 1)
	compilerFixtureWrite(t, copilotSetupWorkflow, copilotWithOldComment)
	compilerFixtureGit(t, "commit", "-qam", "Outdated Copilot comment")
	base := compilerFixtureGit(t, "rev-parse", "HEAD")
	remote := filepath.Join(t.TempDir(), "origin.git")
	compilerFixtureGit(t, "init", "--bare", "--quiet", remote)
	compilerFixtureGit(t, "remote", "add", "origin", remote)
	compilerFixtureGit(t, "push", "--quiet", "origin", "HEAD:refs/heads/main")
	var out bytes.Buffer
	options := recompileTargetOptions{
		validatedRecompileTargetOptions: validatedRecompileTargetOptions{
			params:  orchestration.RecompileParams{Repository: compilerFixtureRepo, Base: "main", RunID: 42},
			version: "v1.4.8",
		},
		source:  orchestration.ProposalCLI{Repository: compilerFixtureRepo, Run: orchestration.RunGH},
		prepare: recompilePreparation{binary: binary, log: io.Discard}, out: &out,
	}
	if err := options.Run(t.Context()); err != nil || out.String() != "0 "+compilerFixtureBranch+" - "+compilerFixtureArtifactNew+"\n" {
		t.Fatalf("local artifact candidate: %q, %v", &out, err)
	}
	if diff := compilerFixtureGit(t, "diff", "--name-only", base, "HEAD"); diff != compilerCache+"\n"+compilerFixtureLock {
		t.Fatalf("artifact-only candidate changed unexpected files: %s", diff)
	}
	copilot, err := os.ReadFile(copilotSetupWorkflow)
	if err != nil || string(copilot) != copilotWithOldComment {
		t.Fatalf("artifact refresh changed Copilot bytes: %v\n%s", err, copilot)
	}
	if got := compilerFixtureGit(t, "ls-remote", "--heads", "origin"); got != base+"\trefs/heads/main" {
		t.Fatalf("preparation without --publish changed remote refs: %s", got)
	}

	// Use the artifact candidate as the next run's base, as after an artifact PR merges.
	t.Setenv("DEPCTL_FIXTURE_ARTIFACT", "")
	t.Setenv("DEPCTL_FIXTURE_NO_COMPILE", "1")
	head := compilerFixtureGit(t, "rev-parse", "HEAD")
	result, err := options.prepare.run(t.Context(), compilerFixtureRepo, head, orchestration.RecompileTarget{Branch: "repair-copilot-comment"}, "v1.4.8")
	if err != nil || !result.ready || compilerFixtureGit(t, "diff", "--name-only", head, "HEAD") != copilotSetupWorkflow {
		t.Fatalf("next run did not prepare a comment-only repair: result=%+v, err=%v", result, err)
	}
}

func TestRecompileRefusesInconsistentCompilerPins(t *testing.T) {
	binary := compilerFixtureCLI(t)
	for _, tc := range []struct {
		name, start, wantError string
		setup                  func(t *testing.T) string
	}{
		{name: "reused proposal has stale Copilot pair", start: "v1.4.7", wantError: copilotSetupWorkflow + " at ", setup: func(t *testing.T) string {
			remote := filepath.Join(t.TempDir(), "origin.git")
			compilerFixtureGit(t, "init", "--bare", "--quiet", remote)
			compilerFixtureGit(t, "remote", "add", "origin", remote)
			compilerFixtureGit(t, "switch", "-qc", "existing")
			compilerFixtureWrite(t, compilerFixtureLock, compilerFixtureWorkflow("v1.4.8", compilerFixtureSetupNew, compilerFixtureArtifactOld))
			compilerFixtureWrite(t, compilerCache, compilerFixtureCache("v1.4.8", compilerFixtureSetupNew, compilerFixtureArtifactOld))
			compilerFixtureGit(t, "commit", "-qam", "Stale Copilot pair")
			head := compilerFixtureGit(t, "rev-parse", "HEAD")
			compilerFixtureGit(t, "push", "--quiet", "origin", "HEAD:refs/heads/"+compilerFixtureBranch)
			compilerFixtureGit(t, "switch", "-q", "main")
			return head
		}},
		{name: "mixed compiler releases", start: "v1.4.7", wantError: "mixed compiler versions", setup: func(t *testing.T) string {
			compilerFixtureWrite(t, ".github/workflows/other.lock.yml", compilerFixtureWorkflow("v1.4.8", compilerFixtureSetupNew, compilerFixtureArtifactOld))
			compilerFixtureGit(t, "add", ".github/workflows/other.lock.yml")
			compilerFixtureGit(t, "commit", "-qm", "Mixed releases")
			return ""
		}},
		{name: "downgrade", start: "v1.4.9", wantError: "refusing to downgrade"},
		{name: "compiler emits a different setup pin", start: "v1.4.7", wantError: compilerSetup + "@" + compilerFixtureSetupNew, setup: func(t *testing.T) string {
			t.Setenv("DEPCTL_FIXTURE_INVALID_SETUP", "1")
			return ""
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compilerFixtureRepoInit(t, tc.start)
			var target orchestration.RecompileTarget
			target.Branch = compilerFixtureBranch
			if tc.setup != nil {
				target.Head = tc.setup(t)
			}
			if target.Head != "" {
				target.Existing, target.Number = true, 7184
			}
			base := compilerFixtureGit(t, "rev-parse", "HEAD")
			var log, out bytes.Buffer
			p := recompilePreparation{binary: binary, log: &log}
			var err error
			if target.Existing {
				params := orchestration.RecompileParams{Repository: compilerFixtureRepo, Base: "main", RunID: 42}
				t.Setenv("DEPCTL_FIXTURE_PRS", `[{"number":7184,"headRefName":"`+target.Branch+`","author":{"login":"app/aro-hcp-robot"}}]`)
				t.Setenv("DEPCTL_FIXTURE_PR", fmt.Sprintf(`{"state":"open","title":%q,"user":{"login":%q},"base":{"ref":"main"},"head":{"ref":%q,"sha":%q,"repo":{"full_name":%q}}}`, orchestration.RecompileTitle, orchestration.RecompileActor, target.Branch, target.Head, compilerFixtureRepo))
				options := recompileTargetOptions{
					validatedRecompileTargetOptions: validatedRecompileTargetOptions{params: params, publish: true},
					source:                          orchestration.ProposalCLI{Repository: compilerFixtureRepo, Run: orchestration.RunGH},
					prepare:                         p, out: &out,
					publisher: &recompilePublisher{params: params, push: func(context.Context, string, string, string, string, bool) error {
						t.Fatal("invalid proposal reached push")
						return nil
					}},
				}
				err = options.Run(t.Context())
			} else {
				result, prepErr := p.run(t.Context(), compilerFixtureRepo, base, target, "v1.4.8")
				if result.ready {
					t.Fatal("invalid candidate is ready for publication")
				}
				err = prepErr
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantError) || out.Len() != 0 || strings.Contains(log.String(), "are current") {
				t.Fatalf("output=%q, err=%v, log=%s; expected %q without a current result", &out, err, &log, tc.wantError)
			}
			if head := compilerFixtureGit(t, "rev-parse", "HEAD"); head != base {
				t.Fatalf("invalid candidate created a commit: %s", head)
			}
			if target.Existing {
				if got := compilerFixtureGit(t, "ls-remote", "--heads", "origin"); got != target.Head+"\trefs/heads/"+target.Branch {
					t.Fatalf("invalid reused candidate changed the remote: %s", got)
				}
			}
		})
	}
}

func TestRecompileRepairsCopilotReleaseComment(t *testing.T) {
	binary := compilerFixtureCLI(t)
	t.Setenv("DEPCTL_FIXTURE_NO_COMPILE", "1")
	for _, tc := range []struct{ name, comment string }{
		{name: "missing"},
		{name: "mismatched", comment: " # v1.4.7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compilerFixtureRepoInit(t, "v1.4.8")
			copilot := compilerFixtureCopilot("v1.4.8", compilerFixtureSetupNew)
			compilerFixtureWrite(t, copilotSetupWorkflow, strings.Replace(copilot, " # v1.4.8", tc.comment, 1))
			compilerFixtureGit(t, "commit", "-qam", "Invalid Copilot release comment")
			base := compilerFixtureGit(t, "rev-parse", "HEAD")
			var log bytes.Buffer
			p := recompilePreparation{binary: binary, log: &log}
			result, err := p.run(t.Context(), compilerFixtureRepo, base, orchestration.RecompileTarget{Branch: compilerFixtureBranch}, "v1.4.8")
			if err != nil || !result.ready || result.regenerated || result.artifact != "" || strings.Contains(log.String(), "are current") {
				t.Fatalf("comment repair: result=%+v, err=%v, log=%s", result, err, &log)
			}
			if diff := compilerFixtureGit(t, "diff", "--name-only", base, "HEAD"); diff != copilotSetupWorkflow {
				t.Fatalf("comment repair changed unexpected files: %s", diff)
			}
			got, err := os.ReadFile(copilotSetupWorkflow)
			if err != nil || string(got) != copilot {
				t.Fatalf("comment repair changed more than the tag: %v\n%s", err, got)
			}
			log.Reset()
			head := compilerFixtureGit(t, "rev-parse", "HEAD")
			if result, err := p.run(t.Context(), compilerFixtureRepo, head, orchestration.RecompileTarget{Branch: "unused"}, "v1.4.8"); err != nil || result.ready || !strings.Contains(log.String(), "are current") {
				t.Fatalf("repeat repair should be current: result=%+v, err=%v, log=%s", result, err, &log)
			}
		})
	}
}

func TestRecompileRejectsExplicitPrerelease(t *testing.T) {
	compilerFixtureCLI(t)
	p := recompilePreparation{log: io.Discard}
	if _, err := p.bootstrap(t.Context(), "v1.4.9"); err == nil || !strings.Contains(err.Error(), "release v1.4.9 is not stable") {
		t.Fatalf("explicit prerelease must be rejected before installing: %v", err)
	}
}

func TestRecompileExpectedBase(t *testing.T) {
	binary := compilerFixtureCLI(t)
	t.Setenv("DEPCTL_FIXTURE_PRS", "[]")
	for _, tc := range []struct {
		name, version, want, wantError             string
		pinned, advanceEarly, advanceLate, missing bool
	}{
		{name: "remote moved after checkout", version: "v1.4.7", pinned: true, advanceEarly: true, want: "stale\n"},
		{name: "remote moved during compilation", version: "v1.4.7", pinned: true, advanceLate: true, want: "stale\n"},
		{name: "still current", version: "v1.4.8", pinned: true},
		{name: "scheduled or manual without expected base", version: "v1.4.8"},
		{name: "missing remote base fails", version: "v1.4.7", pinned: true, missing: true, wantError: "is missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := compilerFixtureRepoInit(t, tc.version)
			remote := filepath.Join(t.TempDir(), "origin.git")
			compilerFixtureGit(t, "init", "--bare", "--quiet", remote)
			compilerFixtureGit(t, "commit", "--allow-empty", "-qm", "New main")
			advanced := compilerFixtureGit(t, "rev-parse", "HEAD")
			compilerFixtureGit(t, "push", "--quiet", remote, "HEAD:refs/heads/main")
			if !tc.advanceEarly {
				compilerFixtureGit(t, "--git-dir", remote, "update-ref", "refs/heads/main", base)
			}
			compilerFixtureGit(t, "switch", "--quiet", "--detach", base)
			if tc.advanceLate {
				t.Setenv("DEPCTL_FIXTURE_ADVANCE", advanced)
				t.Setenv("DEPCTL_FIXTURE_REMOTE", remote)
			}
			if tc.missing {
				compilerFixtureGit(t, "--git-dir", remote, "update-ref", "-d", "refs/heads/main")
			}
			params := orchestration.RecompileParams{Repository: compilerFixtureRepo, Base: "main", RunID: 42}
			var out bytes.Buffer
			publisher := &recompilePublisher{params: params, remoteHead: func(_ context.Context, branch string) (string, error) {
				line := compilerFixtureGit(t, "ls-remote", remote, "refs/heads/"+branch)
				head, _, _ := strings.Cut(line, "\t")
				return head, nil
			}}
			publisher.push = func(ctx context.Context, base, branch, _, _ string, _ bool) error {
				if err := publisher.checkBase(ctx, base); err != nil {
					return err
				}
				return fmt.Errorf("unexpected push of %s", branch)
			}
			options := recompileTargetOptions{
				validatedRecompileTargetOptions: validatedRecompileTargetOptions{params: params, publish: true},
				source:                          orchestration.ProposalCLI{Repository: compilerFixtureRepo, Run: orchestration.RunGH},
				prepare:                         recompilePreparation{binary: binary, log: io.Discard}, publisher: publisher, out: &out,
			}
			if tc.pinned {
				options.expectBase = base
			}
			err := options.Run(t.Context())
			if tc.wantError == "" && err != nil || tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)) {
				t.Fatalf("recompile result: %v, want error %q", err, tc.wantError)
			}
			if out.String() != tc.want {
				t.Fatalf("result = %q, want %q", out.String(), tc.want)
			}
			if got := compilerFixtureGit(t, "branch", "--show-current"); (tc.advanceLate && got != compilerFixtureBranch) || (!tc.advanceLate && got != "") {
				t.Fatalf("unexpected preparation branch: %q", got)
			}
			if got := compilerFixtureGit(t, "ls-remote", remote, "refs/heads/"+compilerFixtureBranch); got != "" {
				t.Fatalf("unexpected remote proposal: %s", got)
			}
		})
	}
}

func TestRecompilePublication(t *testing.T) {
	for _, tc := range []struct {
		name                                                                      string
		existing, artifactOnly, commentOnly, wrongHead, rename, resume, movedBase bool
	}{
		{name: "opens ready with a run link"},
		{name: "opens a ready PR for a comment repair", commentOnly: true},
		{name: "publishes a renamed workflow with a run link", rename: true},
		{name: "compiler refresh keeps existing PR body", existing: true},
		{name: "artifact refresh keeps its hold", existing: true, artifactOnly: true},
		{name: "comment repair keeps its hold", existing: true, commentOnly: true},
		{name: "unverified refreshed head does not release hold", existing: true, wrongHead: true},
		{name: "a pushed branch without a PR resumes publication", resume: true},
		{name: "base moved after pushing but before creating the PR", movedBase: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := compilerFixtureRepoInit(t, "v1.4.7")
			changedFile := compilerFixtureLock
			if tc.commentOnly {
				changedFile = copilotSetupWorkflow
				compilerFixtureWrite(t, changedFile, compilerFixtureCopilot("v1.4.7", compilerFixtureSetupOld)+"# Fixture comment edit\n")
			} else if tc.rename {
				changedFile = ".github/workflows/renamed.lock.yml"
				compilerFixtureGit(t, "mv", compilerFixtureLock, changedFile)
			} else {
				compilerFixtureWrite(t, compilerFixtureLock, compilerFixtureMetadata("v1.4.8"))
			}
			compilerFixtureGit(t, "commit", "-qam", "Upgrade compiler")
			head := compilerFixtureGit(t, "rev-parse", "HEAD")
			const endpoint = "/repos/Azure/ARO-HCP"
			const oldBody = "Existing compiler proposal.\n\n> Generated by [GitHub Actions workflow run](https://github.com/Azure/ARO-HCP/actions/runs/41)."
			const footer = "> Generated by [GitHub Actions workflow run](https://github.com/Azure/ARO-HCP/actions/runs/42)."
			t.Setenv("GITHUB_ACTIONS", "true")
			t.Setenv("GITHUB_SERVER_URL", "https://github.com")
			t.Setenv("GITHUB_REPOSITORY", compilerFixtureRepo)
			t.Setenv("GITHUB_RUN_ID", "42")
			body := oldBody
			listedAtStart := tc.existing
			created := listedAtStart
			remoteHead := base
			ref := func(name, sha string) *gh.PullRequestBranch {
				return &gh.PullRequestBranch{Ref: gh.Ptr(name), SHA: gh.Ptr(sha), Repo: &gh.Repository{FullName: gh.Ptr(compilerFixtureRepo)}}
			}
			pull := func() map[string]any {
				return map[string]any{"number": 7184, "state": "open", "title": orchestration.RecompileTitle, "body": body,
					"draft": false, "merged": false, "labels": []any{}, "user": map[string]string{"login": orchestration.RecompileActor},
					"head": ref(compilerFixtureBranch, remoteHead), "base": ref("main", base)}
			}
			remoteBranchHead := ""
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var result any
				switch {
				case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, endpoint+"/branches/"):
					sha := head
					switch {
					case strings.HasSuffix(r.URL.Path, "/main"):
						sha = base
						if tc.movedBase {
							sha = head
						}
					case strings.HasSuffix(r.URL.Path, "/"+compilerFixtureBranch) && remoteBranchHead != "":
						sha = remoteBranchHead
					}
					result = &gh.Branch{Commit: &gh.RepositoryCommit{SHA: &sha}}
				case r.Method == http.MethodGet && r.URL.Path == endpoint+"/pulls":
					list := []any{}
					if created {
						list = append(list, pull())
					}
					result = list
				case r.Method == http.MethodPost && r.URL.Path == endpoint+"/pulls" && !tc.existing && !tc.movedBase:
					var req gh.NewPullRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
						w.WriteHeader(400)
						return
					}
					body = req.GetBody()
					if req.GetDraft() || !strings.HasSuffix(body, footer) || !strings.Contains(body, recompileMarker) {
						t.Errorf("publication is not ready with its creation run: %+v", req)
					}
					created = true
					result = pull()
				case r.Method == http.MethodGet && r.URL.Path == endpoint+"/pulls/7184":
					result = pull()
				case r.Method == http.MethodGet && r.URL.Path == endpoint+"/pulls/7184/files":
					result = []*gh.CommitFile{{Filename: gh.Ptr(changedFile)}}
				default:
					t.Errorf("unexpected GitHub request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(404)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if err := json.NewEncoder(w).Encode(result); err != nil {
					t.Error(err)
				}
			}))
			defer srv.Close()
			api := gh.NewClient(srv.Client())
			api.BaseURL, _ = url.Parse(srv.URL + "/")
			client, err := githublib.NewClient(compilerFixtureRepo, api)
			if err != nil {
				t.Fatal(err)
			}
			client, err = client.WithActor(orchestration.RecompileActor)
			if err != nil {
				t.Fatal(err)
			}
			target := orchestration.RecompileTarget{Branch: compilerFixtureBranch, Existing: listedAtStart}
			if listedAtStart {
				target.Number, target.Head = 7184, base
			}
			var releaseHead string
			p := recompilePublisher{params: orchestration.RecompileParams{Repository: compilerFixtureRepo, Base: "main"}, client: client,
				push: func(_ context.Context, wantBase, branch, old, next string, unchanged bool) error {
					expectedOld := target.Head
					if !target.Existing {
						expectedOld = remoteBranchHead
					}
					if wantBase != base || branch != target.Branch || old != expectedOld || next != head || unchanged != (!target.Existing && remoteBranchHead == head) {
						return fmt.Errorf("attempted to push a different branch or candidate")
					}
					remoteBranchHead = head
					if !tc.wrongHead {
						remoteHead = head
					}
					return nil
				},
				remoteHead: func(_ context.Context, branch string) (string, error) {
					if branch != target.Branch {
						return "", fmt.Errorf("unexpected branch %s", branch)
					}
					return remoteBranchHead, nil
				},
				maintain: func(_ context.Context, action orchestration.MaintenanceAction) error {
					if action.Mode == "release-regenerated" {
						if action.PreviousHead != base {
							return fmt.Errorf("wrong held revision: %s", action.PreviousHead)
						}
						releaseHead = action.Head
					}
					return nil
				},
			}
			if tc.resume {
				// The interrupted attempt pushed the branch but never created the PR.
				remoteBranchHead = head
				target.Head = ""
			}
			regenerated := !tc.artifactOnly && !tc.commentOnly
			got, err := p.publish(t.Context(), target, regenerated, "refs/remotes/origin/main", false)
			if tc.movedBase {
				if got != "" || !errors.Is(err, githublib.ErrPublicationBaseMoved) || !errors.Is(err, githublib.ErrConflict) || errors.Is(err, githublib.ErrIndeterminate) {
					t.Fatalf("wanted a proven base conflict before PR creation; got %q, %v", got, err)
				}
				return
			}
			if tc.wrongHead {
				if err == nil || !strings.Contains(err.Error(), "verified branch and head") || releaseHead != "" {
					t.Fatalf("unverified proposal: url=%q, error=%v, release=%q", got, err, releaseHead)
				}
				return
			}
			if err != nil || got != "https://github.com/Azure/ARO-HCP/pull/7184" {
				t.Fatalf("url=%q, error=%v", got, err)
			}
			wantRelease := ""
			if tc.existing && regenerated {
				wantRelease = head
			}
			if releaseHead != wantRelease {
				t.Fatalf("hold release head = %q, want %q", releaseHead, wantRelease)
			}
			if tc.resume && !strings.Contains(got, "/pull/7184") {
				t.Fatalf("resumed publication did not reuse proposal 7184: %q", got)
			}
		})
	}
}
