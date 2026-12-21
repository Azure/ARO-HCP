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

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/orchestration"
	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

const (
	compilerFixtureRepo   = "Azure/ARO-HCP"
	compilerFixtureBranch = "upgrade-agentic-workflows-42"
	compilerFixtureSHA    = "c35393777e5604a63721d09512263b1383301d4f"
	compilerFixtureLock   = ".github/workflows/fixture.lock.yml"
	compilerFixtureAgent  = ".github/agents/agentic-workflows.agent.md"
)

func TestMain(m *testing.M) {
	if os.Getenv("DEPCTL_COMPILER_FIXTURE") == "1" {
		switch filepath.Base(os.Args[0]) {
		case "gh":
			os.Exit(compilerFixtureGH(os.Args[1:]))
		case "depctl-fixture":
			if len(os.Args) < 3 || !slices.Equal(os.Args[1:3], []string{"actions", "compiler-artifact"}) {
				os.Exit(2)
			}
			os.Exit(0) // A current artifact pin needs no update.
		}
	}
	os.Exit(m.Run())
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
	case slices.Equal(args, []string{"extension", "install", "github/gh-aw", "--pin", "v1.4.8"}):
	case slices.Equal(args, []string{"api", "users/" + orchestration.RecompileActor, "--jq", ".id"}):
		fmt.Println("42")
	case slices.Equal(args, []string{"aw", "upgrade", "--yes"}):
	case slices.Equal(args, []string{"api", "repos/github/gh-aw/commits/v1.4.8", "--jq", ".sha"}):
		fmt.Println(compilerFixtureSHA)
	case slices.Equal(args, []string{"aw", "compile", "--strict"}):
		if advance := os.Getenv("DEPCTL_FIXTURE_ADVANCE"); advance != "" {
			cmd := exec.Command("git", "--git-dir", os.Getenv("DEPCTL_FIXTURE_REMOTE"), "update-ref", "refs/heads/main", advance)
			if out, err := cmd.CombinedOutput(); err != nil {
				fmt.Fprintf(os.Stderr, "advance fixture remote: %v: %s\n", err, out)
				return 1
			}
		}
		if err := os.WriteFile(compilerFixtureLock, []byte(compilerFixtureMetadata("v1.4.8")), 0o600); err != nil {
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

func compilerFixtureRepoInit(t *testing.T, version string) string {
	t.Helper()
	t.Chdir(t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	compilerFixtureGit(t, "init", "--quiet", "--initial-branch=main")
	compilerFixtureGit(t, "config", "user.name", "Fixture")
	compilerFixtureGit(t, "config", "user.email", "fixture@example.invalid")
	compilerFixtureWrite(t, compilerFixtureLock, compilerFixtureMetadata(version))
	compilerFixtureWrite(t, compilerFixtureAgent, "https://"+promptRoot+"refs/heads/main/.github/aw/example.md\n")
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
			p := recompilePreparation{binary: binary, log: io.Discard}
			version, err := p.bootstrap(t.Context(), "")
			if err != nil {
				t.Fatalf("bootstrap compiler: %v", err)
			}
			_, ready, err := p.run(t.Context(), compilerFixtureRepo, "refs/remotes/origin/main", orchestration.RecompileTarget{Branch: compilerFixtureBranch}, version)
			if err != nil || ready != (tc.branch != "main") {
				t.Fatalf("ready=%t, err=%v", ready, err)
			}
			if got := compilerFixtureGit(t, "branch", "--show-current"); got != tc.branch {
				t.Fatalf("checkout branch = %q, want %q", got, tc.branch)
			}
			if !ready {
				return
			}
			if got := compilerFixtureGit(t, "diff", "--name-only", "origin/main", "HEAD"); got != compilerFixtureAgent+"\n"+compilerFixtureLock {
				t.Fatalf("unexpected candidate paths: %s", got)
			}
			if got := compilerFixtureGit(t, "show", "HEAD:"+compilerFixtureAgent); !strings.Contains(got, promptRoot+compilerFixtureSHA+"/") {
				t.Fatalf("candidate did not pin its dispatcher prompt: %s", got)
			}
			if got := compilerFixtureGit(t, "show", "-s", "--format=%an <%ae>", "HEAD"); got != "aro-hcp-robot[bot] <42+aro-hcp-robot[bot]@users.noreply.github.com>" {
				t.Fatalf("candidate author = %q", got)
			}
		})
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
		name                                                         string
		existing, artifactOnly, wrongHead, rename, resume, movedBase bool
	}{
		{name: "opens ready with a run link"},
		{name: "publishes a renamed workflow with a run link", rename: true},
		{name: "compiler refresh keeps existing PR body", existing: true},
		{name: "artifact refresh keeps its hold", existing: true, artifactOnly: true},
		{name: "unverified refreshed head does not release hold", existing: true, wrongHead: true},
		{name: "a pushed branch without a PR resumes publication", resume: true},
		{name: "base moved after pushing but before creating the PR", movedBase: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := compilerFixtureRepoInit(t, "v1.4.7")
			changedFile := compilerFixtureLock
			if tc.rename {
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
			got, err := p.publish(t.Context(), target, tc.artifactOnly, "refs/remotes/origin/main", false)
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
			if tc.existing && !tc.artifactOnly && releaseHead != head || tc.artifactOnly && releaseHead != "" {
				t.Fatalf("unexpected hold release head: %q", releaseHead)
			}
			if tc.resume && !strings.Contains(got, "/pull/7184") {
				t.Fatalf("resumed publication did not reuse proposal 7184: %q", got)
			}
		})
	}
}
