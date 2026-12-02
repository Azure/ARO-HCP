// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package toolchain

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	automation "github.com/Azure/ARO-HCP/tooling/github"
)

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
