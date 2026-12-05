// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package toolchain

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gh "github.com/google/go-github/v69/github"

	automation "github.com/Azure/ARO-HCP/tooling/github"
)

// TestRetestBuilderFailures verifies the actual comment and guards against stale evidence.
func TestRetestBuilderFailures(t *testing.T) {
	const target = "1.26.11"
	for _, scenario := range []string{"retry", "head changed", "status changed", "hold added", "superseded", "already retried"} {
		t.Run(scenario, func(t *testing.T) {
			pull := maintenancePull(target)
			pull.Number, pull.Draft, pull.Merged = gh.Ptr(42), gh.Ptr(false), gh.Ptr(false)
			pull.Title = gh.Ptr("Bump Go to " + target)
			pull.Labels = []*gh.Label{{Name: gh.Ptr("approved")}}
			head, base := pull.Head.GetSHA(), pull.Base.GetSHA()
			finished := time.Date(2026, 12, 2, 4, 0, 0, 0, time.UTC)
			failed := gh.Timestamp{Time: finished.Add(-time.Hour)}
			plan := Plan{Repo: Repository, Target: target, BaseSHA: base, Builder: &BuilderEvidence{
				FinishedAt: finished, BuildID: "123", Version: "go" + target,
			}}
			if scenario == "superseded" {
				plan.BaseSHA = strings.Repeat("c", 40)
			}
			bin := t.TempDir()
			workspace := base64.StdEncoding.EncodeToString([]byte("go " + target + "\n"))
			shim := fmt.Sprintf(`#!/bin/sh
case "$6" in
repos/Azure/ARO-HCP) echo '{"default_branch":"main"}';;
repos/Azure/ARO-HCP/commits/main) echo '{"sha":"%s"}';;
repos/Azure/ARO-HCP/contents/go.work?ref=%s) echo '{"type":"file","encoding":"base64","sha":"%s","content":"%s"}';;
*) exit 1;;
esac
`, base, base, head, workspace)
			if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(shim), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin)

			var posted *gh.IssueComment
			var writes int
			var diagnosed bool
			statuses := []*gh.RepoStatus{}
			for i, job := range []string{"verify", "lint", "test-unit"} {
				run := fmt.Sprintf("https://prow.ci.openshift.org/view/gs/test-platform-results-public/pr-logs/pull/Azure_ARO-HCP/42/pull-ci-Azure-ARO-HCP-main-%s/%d", job, i+1)
				statuses = append(statuses, &gh.RepoStatus{ID: gh.Ptr(int64(i + 1)), Context: gh.Ptr("ci/prow/" + job),
					State: gh.Ptr("failure"), TargetURL: &run, CreatedAt: &failed})
			}
			marker := automation.CommentMarker(builderRetestKey, head)
			comment := func(body string) *gh.IssueComment {
				return &gh.IssueComment{ID: gh.Ptr(int64(12)), Body: &body, User: pull.User, CreatedAt: &failed, UpdatedAt: &failed}
			}
			transport := &http.Client{Transport: compilerTestTransport(func(req *http.Request) (*http.Response, error) {
				path := strings.TrimPrefix(req.URL.Path, "/repos/"+Repository)
				var value any
				switch path {
				case "/pulls/42":
					fresh := *pull
					if diagnosed && scenario == "head changed" {
						branch := *pull.Head
						branch.SHA = &base
						fresh.Head = &branch
					}
					if diagnosed && scenario == "hold added" {
						fresh.Labels = []*gh.Label{{Name: gh.Ptr("do-not-merge/hold")}}
					}
					value = &fresh
				case "/pulls/42/commits":
					value = []gh.RepositoryCommit{{SHA: &head}}
				case "/issues/42/events":
					value = []gh.IssueEvent{}
				case "/commits/" + head + "/check-runs":
					value = json.RawMessage(`{"total_count":0,"check_runs":[]}`)
				case "/commits/" + head + "/statuses":
					value = statuses
					if diagnosed && scenario == "status changed" {
						value = statuses[1:]
					}
				case "/issues/42/comments":
					switch {
					case req.Method == http.MethodPost:
						var body gh.IssueComment
						if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
							return nil, err
						}
						writes++
						posted = comment(body.GetBody())
						value = posted
					case posted != nil:
						value = []*gh.IssueComment{posted}
					case diagnosed && scenario == "already retried":
						value = []*gh.IssueComment{comment(marker)}
					default:
						value = []gh.IssueComment{}
					}
				case "/issues/comments/12":
					value = posted
				case "/user":
					value = pull.User
				default:
					if req.URL.Host != "storage.googleapis.com" {
						return nil, fmt.Errorf("unexpected request %s %s", req.Method, req.URL)
					}
					if strings.HasSuffix(path, "/finished.json") {
						value = map[string]any{"result": "FAILURE", "revision": head, "timestamp": failed.Unix()}
						break
					}
					diagnosed = true
					log := "unrelated build failure\n"
					if !strings.Contains(path, "-lint/") {
						log = "go: go.work requires go >= 1.26.11 (running go 1.26.10; GOTOOLCHAIN=local)\n"
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(log))}, nil
				}
				body, err := json.Marshal(value)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body)))}, err
			})}
			client, err := automation.NewClient(Repository, gh.NewClient(transport))
			if err != nil {
				t.Fatal(err)
			}
			proposal := automation.PullRequest{Number: 42, HeadSHA: head}
			outcome, err := retestBuilderFailures(t.Context(), client, transport, proposal, &plan)
			if scenario == "head changed" {
				if !errors.Is(err, automation.ErrConflict) {
					t.Fatalf("changed head returned %v, want conflict", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if scenario == "superseded" && !strings.Contains(outcome, "main already requires Go "+target) {
				t.Fatalf("unexpected superseded outcome %q", outcome)
			}
			if scenario != "retry" {
				if writes != 0 {
					t.Fatal("posted a retry using stale evidence")
				}
				return
			}
			if writes != 1 || !strings.HasPrefix(posted.GetBody(), "/test test-unit verify\n\n") ||
				!strings.HasSuffix(posted.GetBody(), marker) {
				t.Fatalf("writes = %d, comment = %q", writes, posted.GetBody())
			}
			if _, err := retestBuilderFailures(t.Context(), client, transport, proposal, &plan); err != nil || writes != 1 {
				t.Fatalf("repeated retest: writes = %d, error = %v", writes, err)
			}
		})
	}
}

func TestCompilerRetestTargets(t *testing.T) {
	head := strings.Repeat("a", 40)
	const runURL = "https://prow.ci.openshift.org/view/gs/test-platform-results-public/pr-logs/pull/Azure_ARO-HCP/42/pull-ci-Azure-ARO-HCP-main-verify/123"
	finished := time.Date(2026, 12, 2, 4, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		modify func(*automation.Snapshot)
		want   int
	}{
		{name: "owned current-head failure", want: 1},
		{name: "untriggered e2e does not block", modify: func(s *automation.Snapshot) {
			s.Statuses = append(s.Statuses, automation.Status{ID: 2, Context: "ci/prow/e2e-parallel", State: "pending"})
		}, want: 1},
		{name: "builder retry already used", modify: func(s *automation.Snapshot) {
			s.Comments = []automation.Comment{{Author: goUpgradeActor, Body: automation.CommentMarker(builderRetestKey, head)}}
		}},
		{name: "held", modify: func(s *automation.Snapshot) { s.Pull.Labels = []string{"do-not-merge/hold"} }},
		{name: "pending rerun replaces failure", modify: func(s *automation.Snapshot) {
			s.Statuses = append(s.Statuses, automation.Status{ID: 2, Context: "ci/prow/verify", State: "pending", TargetURL: runURL})
		}},
		{name: "wrong PR artifact", modify: func(s *automation.Snapshot) { s.Statuses[0].TargetURL = strings.Replace(runURL, "/42/", "/43/", 1) }},
		{name: "builder already observed when test failed", modify: func(s *automation.Snapshot) { s.Statuses[0].CreatedAt = finished.Format(time.RFC3339) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := automation.Snapshot{Pull: automation.PullRequest{
				Number: 42, State: "open", Author: goUpgradeActor, HeadSHA: head, HeadRef: goUpgradeBranchPrefix + "1.26.11-" + head,
				HeadRepo: Repository, BaseRepo: Repository, BaseRef: "main", Body: "<!-- depctl-go-toolchain:1.26.11 -->",
			}, Statuses: []automation.Status{{ID: 1, Context: "ci/prow/verify", State: "failure", TargetURL: runURL, CreatedAt: finished.Add(-time.Hour).Format(time.RFC3339)}}}
			if tc.modify != nil {
				tc.modify(&snapshot)
			}
			if got := compilerRetestTargets(snapshot, "1.26.11", BuilderEvidence{FinishedAt: finished}); len(got) != tc.want {
				t.Fatalf("got %v, want %d retry targets", got, tc.want)
			}
		})
	}
}

func TestCompilerFailureRequiresExactVersionAndHead(t *testing.T) {
	const head = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	finished := time.Date(2026, 12, 2, 4, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, result, revision, line string
		want                         bool
	}{
		{name: "compiler mismatch", result: "FAILURE", revision: head, line: "go: ../../go.work requires go >= 1.26.11 (running go 1.26.10; GOTOOLCHAIN=local)", want: true},
		{name: "different patch", result: "FAILURE", revision: head, line: "go: go.work requires go >= 1.26.10 (running go 1.26.9; GOTOOLCHAIN=local)"},
		{name: "other failure", result: "FAILURE", revision: head, line: "go: compilation failed"},
		{name: "aborted", result: "ABORTED", revision: head},
		{name: "stale head", result: "FAILURE", revision: strings.Repeat("b", 40)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: compilerTestTransport(func(req *http.Request) (*http.Response, error) {
				var content string
				switch req.URL.Path {
				case "/example/finished.json":
					content = fmt.Sprintf(`{"result":%q,"revision":%q,"timestamp":%d}`, tc.result, tc.revision, finished.Add(-time.Hour).Unix())
				case "/example/build-log.txt":
					content = tc.line + "\n"
				default:
					return nil, fmt.Errorf("unexpected artifact: %s", req.URL)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(content))}, nil
			})}
			got, err := compilerFailure(t.Context(), client, "example", head, "1.26.11", BuilderEvidence{FinishedAt: finished})
			if err != nil || got != tc.want {
				t.Fatalf("compiler failure = %t, %v; want %t", got, err, tc.want)
			}
		})
	}
}

type compilerTestTransport func(*http.Request) (*http.Response, error)

func (f compilerTestTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
