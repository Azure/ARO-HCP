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

package prow_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	github "github.com/Azure/ARO-HCP/tooling/github"
	"github.com/Azure/ARO-HCP/tooling/github/prow"
)

const (
	head          = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	otherHead     = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	stamp         = "2026-11-19T12:00:00Z"
	failureURL    = "https://prow.ci.openshift.org/view/gs/test-platform-results/pr-logs/pull/Azure_ARO-HCP/42/e2e/100"
	comparisonURL = "https://prow.ci.openshift.org/view/gs/test-platform-results/logs/e2e/99"
	newRunURL     = "https://prow.ci.openshift.org/view/gs/test-platform-results/pr-logs/pull/Azure_ARO-HCP/42/e2e/101"
	reason        = "Transient infrastructure outage has recovered"
)

type source struct {
	snapshot     github.Snapshot
	reads        int
	pullReads    int
	ciReads      int
	writes       int
	bodies       []string
	keys         []string
	onRead       func(*source)
	onPull       func(*source)
	onCI         func(*source)
	onPost       func(*source)
	readErr      error
	postErr      error
	receiptActor string
}

func (s *source) Snapshot(ctx context.Context, number int, expectedHead string) (github.Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return github.Snapshot{}, err
	}
	s.reads++
	if s.onRead != nil {
		s.onRead(s)
	}
	return s.snapshot, s.readErr
}

func (s *source) ProposalHistory(ctx context.Context, number int, expectedHead string) (github.Snapshot, error) {
	return s.Snapshot(ctx, number, expectedHead)
}

func (s *source) PullRequest(ctx context.Context, number int) (github.PullRequest, error) {
	if err := ctx.Err(); err != nil {
		return github.PullRequest{}, err
	}
	s.pullReads++
	if s.onPull != nil {
		s.onPull(s)
	}
	return s.snapshot.Pull, s.readErr
}

func (s *source) CI(ctx context.Context, expectedHead string) (github.CommitCI, error) {
	if err := ctx.Err(); err != nil {
		return github.CommitCI{}, err
	}
	s.ciReads++
	if s.onCI != nil {
		s.onCI(s)
	}
	return github.CommitCI{Statuses: s.snapshot.Statuses, Checks: s.snapshot.Checks}, s.readErr
}

func (s *source) PostComment(ctx context.Context, number int, expectedHead, key, body string) (github.Receipt, error) {
	if err := ctx.Err(); err != nil {
		return github.Receipt{}, err
	}
	if s.onPost != nil {
		s.onPost(s)
	}
	if s.snapshot.Pull.HeadSHA != expectedHead {
		return github.Receipt{}, errors.New("source rejected changed head before write")
	}
	if s.postErr != nil {
		return github.Receipt{}, s.postErr
	}
	s.writes++
	s.bodies = append(s.bodies, body)
	s.keys = append(s.keys, key)
	actor := s.receiptActor
	if actor == "" {
		actor = "automation[bot]"
	}
	comment := github.Comment{ID: int64(100 + s.writes), Author: actor, Body: body + "\n\n" + github.CommentMarker(key, expectedHead), CreatedAt: stamp, UpdatedAt: stamp}
	s.snapshot.Comments = append(s.snapshot.Comments, comment)
	return github.Receipt{Number: number, URL: fmt.Sprintf("https://github.com/Azure/ARO-HCP/pull/%d#issuecomment-%d", number, comment.ID), Author: actor, CommentID: comment.ID, RequestedHead: expectedHead, ObservedHead: expectedHead, Outcome: "observed"}, nil
}

func config() prow.Config {
	return prow.Config{Repository: "Azure/ARO-HCP", Actors: prow.Actors{Writer: "automation[bot]", RetryBots: []string{"merge[bot]"}, Controllers: []string{"prow[bot]"}}, BudgetNamespace: "dependency", RequiredChecks: []string{"ci/prow/e2e"}, JobTriggers: map[string]string{"e2e": "e2e"}}
}

func fixture() *source {
	return &source{snapshot: github.Snapshot{
		Pull:       github.PullRequest{Number: 42, State: "open", HeadSHA: head, HeadRepo: "Azure/ARO-HCP", BaseRepo: "Azure/ARO-HCP", Labels: []string{"do-not-merge/hold"}},
		Commits:    []string{head},
		Comments:   []github.Comment{{ID: 1, Author: "merge[bot]", Body: "/hold\n\nRevision " + head + " was retested 3 times: holding", CreatedAt: stamp, UpdatedAt: stamp}},
		HoldEvents: []github.HoldEvent{{ID: 1, Event: "labeled", Actor: "prow[bot]", CreatedAt: stamp}},
		Statuses:   []github.Status{{ID: 1, Context: "ci/prow/e2e", State: "success", CreatedAt: stamp, TargetURL: failureURL}},
	}}
}

func client(t *testing.T, s *source) *prow.Client {
	t.Helper()
	c, err := prow.New(s, config())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func holdRequest() prow.HoldRequest {
	return prow.HoldRequest{Number: 42, ExpectedHead: head, Reason: reason}
}

func retestRequest() prow.RetestRequest {
	return prow.RetestRequest{Number: 42, ExpectedHead: head, Reason: reason, FailureURL: failureURL, ComparisonURL: comparisonURL}
}

func failing() *source {
	s := fixture()
	s.snapshot.Statuses[0].State = "failure"
	return s
}

func TestReleaseHoldOwnershipAndProvenance(t *testing.T) {
	cases := []struct {
		name   string
		change func(*source)
	}{
		{"human hold", func(s *source) { s.snapshot.Comments[0].Author = "alice" }},
		{"unknown bot", func(s *source) { s.snapshot.Comments[0].Author = "unknown[bot]" }},
		{"unexplained trusted bot", func(s *source) { s.snapshot.Comments[0].Body = "/hold" }},
		{"edited bot", func(s *source) { s.snapshot.Comments[0].UpdatedAt = "2026-11-19T12:01:00Z" }},
		{"missing command timestamp", func(s *source) { s.snapshot.Comments[0].UpdatedAt = "" }},
		{"unrelated revision hold", func(s *source) {
			s.snapshot.Comments[0].Body = strings.ReplaceAll(s.snapshot.Comments[0].Body, head, otherHead)
		}},
		{"unknown revision", func(s *source) { s.snapshot.Commits = nil }},
		{"unknown label actor", func(s *source) { s.snapshot.HoldEvents[0].Actor = "alice" }},
		{"missing label provenance", func(s *source) { s.snapshot.HoldEvents = nil }},
		{"latest label removed", func(s *source) {
			s.snapshot.HoldEvents = append(s.snapshot.HoldEvents, github.HoldEvent{ID: 2, Event: "unlabeled", Actor: "prow[bot]", CreatedAt: stamp})
		}},
		{"conflicting comment page", func(s *source) {
			duplicate := s.snapshot.Comments[0]
			duplicate.Author = "alice"
			s.snapshot.Comments = append(s.snapshot.Comments, duplicate)
		}},
		{"conflicting label page", func(s *source) {
			duplicate := s.snapshot.HoldEvents[0]
			duplicate.Actor = "alice"
			s.snapshot.HoldEvents = append(s.snapshot.HoldEvents, duplicate)
		}},
		{"ambiguous commands", func(s *source) { s.snapshot.Comments[0].Body += "\n/hold cancel" }},
		{"human plus bot", func(s *source) {
			s.snapshot.Comments = append(s.snapshot.Comments, github.Comment{ID: 2, Author: "alice", Body: "/hold for review", CreatedAt: stamp, UpdatedAt: stamp})
		}},
		{"pending CI", func(s *source) { s.snapshot.Statuses[0].State = "pending" }},
		{"failed CI", func(s *source) { s.snapshot.Statuses[0].State = "failure" }},
		{"missing required CI", func(s *source) { s.snapshot.Statuses = nil }},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			s := fixture()
			test.change(s)
			_, err := client(t, s).ReleaseHold(context.Background(), holdRequest())
			if err == nil || s.writes != 0 {
				t.Fatalf("unsafe hold release: err=%v writes=%d", err, s.writes)
			}
		})
	}
}

func TestReleaseHoldWithValidatedProposal(t *testing.T) {
	for _, tc := range []struct {
		name      string
		change    func(*source)
		allow     bool
		defaultCI bool
	}{
		{name: "Tide pending and optional check skipped", allow: true, change: func(s *source) {
			s.snapshot.Statuses = append(s.snapshot.Statuses, github.Status{ID: 2, Context: "tide", State: "pending", CreatedAt: stamp})
			s.snapshot.Checks = []github.Check{{ID: 1, Name: "optional", HeadSHA: head, Status: "completed", Conclusion: "skipped"}}
		}},
		{name: "optional status failed", change: func(s *source) {
			s.snapshot.Statuses = append(s.snapshot.Statuses, github.Status{ID: 2, Context: "optional", State: "failure", CreatedAt: stamp})
		}},
		{name: "optional check pending", change: func(s *source) {
			s.snapshot.Checks = []github.Check{{ID: 1, Name: "optional", HeadSHA: head, Status: "in_progress"}}
		}},
		{name: "existing callers require only configured checks", allow: true, defaultCI: true, change: func(s *source) {
			s.snapshot.Checks = []github.Check{{ID: 1, Name: "optional", HeadSHA: head, Status: "in_progress"}}
		}},
		{name: "proposal description changed", change: func(s *source) { s.snapshot.Pull.Body = "changed" }},
		{name: "proposal branch changed", change: func(s *source) { s.snapshot.Pull.HeadRef = "other" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fixture()
			proposal := s.snapshot.Pull
			request := holdRequest()
			request.ExpectedProposal = &proposal
			request.RequireAllCIGreen = !tc.defaultCI
			tc.change(s)
			result, err := client(t, s).ReleaseHold(t.Context(), request)
			if !tc.allow {
				if !errors.Is(err, prow.ErrNotEligible) || s.writes != 0 {
					t.Fatalf("expected no hold cancellation, got %v and %d writes", err, s.writes)
				}
				return
			}
			if err != nil || result.Receipt.Outcome != "requested" || s.writes != 1 {
				t.Fatalf("expected one cancellation request, got %+v, %v, %d writes", result, err, s.writes)
			}
		})
	}
}

func TestReleaseRequestIsNotObservation(t *testing.T) {
	for _, revision := range []string{head, otherHead} {
		t.Run(revision, func(t *testing.T) {
			s := fixture()
			if revision != head {
				s.snapshot.Commits = append([]string{revision}, s.snapshot.Commits...)
				s.snapshot.Comments[0].Body = strings.ReplaceAll(s.snapshot.Comments[0].Body, head, revision)
			}
			c := client(t, s)
			result, err := c.ReleaseHold(context.Background(), holdRequest())
			if err != nil || result.Receipt.Outcome != "requested" || s.writes != 1 || !strings.HasPrefix(s.bodies[0], "/hold cancel\n\n") {
				t.Fatalf("request result=%+v err=%v writes=%d", result, err, s.writes)
			}
			s.snapshot.Pull.Labels = nil
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			receipt, err := c.Observe(ctx, result, time.Millisecond)
			if err != nil || receipt.Outcome != "observed" || receipt.CommentID != result.Receipt.CommentID {
				t.Fatalf("observed receipt=%+v err=%v", receipt, err)
			}
		})
	}
}

func TestCancellationReplayPreservesHumanHold(t *testing.T) {
	s := fixture()
	s.snapshot.Comments = append(s.snapshot.Comments,
		github.Comment{ID: 2, Author: "alice", Body: "/hold needs review", CreatedAt: stamp, UpdatedAt: stamp},
		github.Comment{ID: 3, Author: "automation[bot]", Body: "/hold cancel", CreatedAt: stamp, UpdatedAt: stamp})
	if _, err := client(t, s).ReleaseHold(context.Background(), holdRequest()); err == nil || s.writes != 0 {
		t.Fatalf("bot cancellation must not clear human hold: err=%v writes=%d", err, s.writes)
	}
	s.snapshot.Comments = append(s.snapshot.Comments, github.Comment{ID: 4, Author: "alice", Body: "/unhold", CreatedAt: stamp, UpdatedAt: stamp})
	result, err := client(t, s).ReleaseHold(context.Background(), holdRequest())
	if err != nil || result.Receipt.Outcome != "not-applicable" || s.writes != 0 || !strings.Contains(result.Detail, "pending") {
		t.Fatalf("pending cancellation duplicated: result=%+v err=%v writes=%d", result, err, s.writes)
	}
}

func TestReleaseAlreadyAbsentAndDeduplicated(t *testing.T) {
	s := fixture()
	c := client(t, s)
	first, err := c.ReleaseHold(context.Background(), holdRequest())
	if err != nil {
		t.Fatal(err)
	}
	second, err := c.ReleaseHold(context.Background(), holdRequest())
	if err != nil || second.Receipt.Outcome != "duplicate" || second.Receipt.CommentID != first.Receipt.CommentID || s.writes != 1 {
		t.Fatalf("release duplicate result=%+v err=%v writes=%d", second, err, s.writes)
	}
	s = fixture()
	s.snapshot.Pull.Labels = nil
	result, err := client(t, s).ReleaseHold(context.Background(), holdRequest())
	if err != nil || result.Receipt.Outcome != "not-applicable" || s.writes != 0 {
		t.Fatalf("absent hold result=%+v err=%v", result, err)
	}
}

func TestRetestEvidenceAndCI(t *testing.T) {
	cases := []struct {
		name   string
		change func(*source, *prow.RetestRequest)
	}{
		{"success not failure", func(s *source, r *prow.RetestRequest) { s.snapshot.Statuses[0].State = "success" }},
		{"pending required", func(s *source, r *prow.RetestRequest) { s.snapshot.Statuses[0].State = "pending" }},
		{"pending required check", func(s *source, r *prow.RetestRequest) {
			s.snapshot.Statuses = nil
			s.snapshot.Checks = []github.Check{{ID: 2, Name: "ci/prow/e2e", HeadSHA: head, Status: "queued"}}
		}},
		{"neutral required check", func(s *source, r *prow.RetestRequest) {
			s.snapshot.Statuses = nil
			s.snapshot.Checks = []github.Check{{ID: 2, Name: "ci/prow/e2e", HeadSHA: head, Status: "completed", Conclusion: "neutral"}}
		}},
		{"skipped required check", func(s *source, r *prow.RetestRequest) {
			s.snapshot.Statuses = nil
			s.snapshot.Checks = []github.Check{{ID: 2, Name: "ci/prow/e2e", HeadSHA: head, Status: "completed", Conclusion: "skipped"}}
		}},
		{"missing required", func(s *source, r *prow.RetestRequest) { s.snapshot.Statuses[0].Context = "other" }},
		{"missing status id", func(s *source, r *prow.RetestRequest) { s.snapshot.Statuses[0].ID = 0 }},
		{"bad status timestamp", func(s *source, r *prow.RetestRequest) { s.snapshot.Statuses[0].CreatedAt = "yesterday" }},
		{"wrong failure", func(s *source, r *prow.RetestRequest) { r.FailureURL = newRunURL }},
		{"comparison same run", func(s *source, r *prow.RetestRequest) { r.ComparisonURL = failureURL }},
		{"comparison wrong job", func(s *source, r *prow.RetestRequest) {
			r.ComparisonURL = strings.Replace(comparisonURL, "/e2e/", "/unit/", 1)
		}},
		{"comparison untrusted host", func(s *source, r *prow.RetestRequest) {
			r.ComparisonURL = strings.Replace(comparisonURL, "prow.ci.openshift.org", "prow.ci.openshift.org.evil.test", 1)
		}},
		{"comparison URL query", func(s *source, r *prow.RetestRequest) { r.ComparisonURL += "?token=ignored" }},
		{"named job injection", func(s *source, r *prow.RetestRequest) { r.Job = "e2e\n/approve" }},
		{"named wrong job", func(s *source, r *prow.RetestRequest) { r.Job = "unit" }},
		{"old check head", func(s *source, r *prow.RetestRequest) {
			s.snapshot.Checks = []github.Check{{ID: 2, Name: "other", HeadSHA: otherHead, Status: "completed", Conclusion: "success"}}
		}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			s, request := failing(), retestRequest()
			test.change(s, &request)
			_, err := client(t, s).Retest(context.Background(), request)
			if err == nil || s.writes != 0 {
				t.Fatalf("unsafe recovery err=%v writes=%d", err, s.writes)
			}
		})
	}
}

// heldRetryFixture supplies a run URL for the exact required presubmit.
func heldRetryFixture() *source {
	s := failing()
	s.snapshot.Pull.Author = config().Actors.Writer
	s.snapshot.Pull.BaseRef = "main"
	s.snapshot.Statuses[0].TargetURL = strings.Replace(failureURL, "/e2e/", "/pull-ci-Azure-ARO-HCP-main-e2e/", 1)
	return s
}

// TestRenewedHoldOnSameHead verifies that a fresh hold can retry and release.
func TestRenewedHoldOnSameHead(t *testing.T) {
	s := heldRetryFixture()
	status := &s.snapshot.Statuses[0]
	status.State = "success"
	ctx := context.Background()
	c := client(t, s)
	first, err := c.ReleaseHold(ctx, holdRequest())
	if err != nil || first.Receipt.Outcome != "requested" {
		t.Fatalf("initial release = %+v, %v", first, err)
	}
	newHold := s.snapshot.Comments[0]
	newHold.ID = 200
	s.snapshot.Comments = append(s.snapshot.Comments, newHold)
	s.snapshot.HoldEvents = append(s.snapshot.HoldEvents,
		github.HoldEvent{ID: 2, Event: "unlabeled", Actor: "prow[bot]", CreatedAt: stamp},
		github.HoldEvent{ID: 3, Event: "labeled", Actor: "prow[bot]", CreatedAt: stamp})
	status.State = "failure"
	if _, err := c.ReleaseHold(ctx, holdRequest()); !errors.Is(err, prow.ErrNotEligible) {
		t.Fatalf("release on new red hold: %v", err)
	}
	retry, err := c.RetryProposal(ctx, s.snapshot.Pull)
	if err != nil || retry.Receipt.Outcome != "requested" {
		t.Fatalf("retry on new hold = %+v, %v", retry, err)
	}
	status.State = "success"
	status.TargetURL = strings.Replace(newRunURL, "/e2e/", "/pull-ci-Azure-ARO-HCP-main-e2e/", 1)
	released, err := c.ReleaseHold(ctx, holdRequest())
	if err != nil || released.Receipt.Outcome != "requested" || s.writes != 3 || s.keys[0] == s.keys[2] || !strings.HasPrefix(s.bodies[2], "/hold cancel\n") {
		t.Fatalf("release on renewed green hold = %+v, %v; comments=%q keys=%v", released, err, s.bodies, s.keys)
	}
}

// TestRetryRequiresMatchingRun verifies a mismatched URL does not trigger a retry.
func TestRetryRequiresMatchingRun(t *testing.T) {
	for _, test := range []struct{ name, from, to string }{
		{"different job", "main-e2e/", "main-optional/"},
		{"different pull", "/42/", "/43/"},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := heldRetryFixture()
			status := &s.snapshot.Statuses[0]
			url := status.TargetURL
			status.TargetURL = strings.Replace(url, test.from, test.to, 1)
			c := client(t, s)
			if _, err := c.RetryProposal(context.Background(), s.snapshot.Pull); !errors.Is(err, prow.ErrNotEligible) || s.writes != 0 {
				t.Fatalf("mismatched run retry: %v, comments=%q", err, s.bodies)
			}
			status.TargetURL = url
			result, err := c.RetryProposal(context.Background(), s.snapshot.Pull)
			if err != nil || result.Receipt.Outcome != "requested" || s.writes != 1 {
				t.Fatalf("corrected run retry = %+v, %v; comments=%q", result, err, s.bodies)
			}
		})
	}
}

// TestRetryProposalLifecycle covers queued and running CI and repeated retries
// on the same head, for both held and unheld proposals.
func TestRetryProposalLifecycle(t *testing.T) {
	for _, test := range []struct {
		name string
		held bool
	}{{name: "retry exhaustion hold", held: true}, {name: "unheld"}} {
		t.Run(test.name, func(t *testing.T) {
			s := heldRetryFixture()
			if !test.held {
				s.snapshot.Pull.Labels = nil
			}
			expected := s.snapshot.Pull
			ctx := t.Context()
			settled := s.snapshot.Statuses
			s.snapshot.Statuses = append(settled, github.Status{
				ID: 2, Context: "ci/prow/test-unit", State: "pending", CreatedAt: stamp, Description: expected.HeadSHA,
			})
			if _, err := client(t, s).RetryProposal(ctx, expected); !errors.Is(err, prow.ErrNotEligible) || s.writes != 0 {
				t.Fatalf("retry during queued run: %v; comments = %q", err, s.bodies)
			}
			s.snapshot.Statuses = settled
			first, err := client(t, s).RetryProposal(ctx, expected)
			if err != nil || first.Receipt.Outcome != "requested" || s.writes != 1 || !strings.HasPrefix(s.bodies[0], "/retest-required\n") {
				t.Fatalf("first retry = %+v, %v; comments = %q", first, err, s.bodies)
			}
			status := &s.snapshot.Statuses[0]
			status.TargetURL = strings.Replace(newRunURL, "/e2e/", "/pull-ci-Azure-ARO-HCP-main-e2e/", 1)
			status.State = "pending"
			if _, err := client(t, s).RetryProposal(ctx, expected); !errors.Is(err, prow.ErrNotEligible) || s.writes != 1 {
				t.Fatalf("retry during active run: %v; comments = %q", err, s.bodies)
			}
			status.State = "failure"
			second, err := client(t, s).RetryProposal(ctx, expected)
			if err != nil || second.Receipt.Outcome != "requested" || s.writes != 2 || s.keys[0] == s.keys[1] || second.Receipt.RequestedHead != first.Receipt.RequestedHead {
				t.Fatalf("later retry = %+v, %v; comments = %q", second, err, s.bodies)
			}
			status.State = "success"
			result, err := client(t, s).RetryProposal(ctx, expected)
			if err != nil || result.Receipt.Outcome != "not-applicable" || s.writes != 2 {
				t.Fatalf("green head retry = %+v, %v; comments = %q", result, err, s.bodies)
			}
		})
	}
}

// TestRetryHeldRefusesUnsafeEvidence checks that protected proposals do not emit commands.
func TestRetryHeldRefusesUnsafeEvidence(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*source)
	}{
		{name: "human hold", change: func(s *source) { s.snapshot.Comments[0].Author = "maintainer" }},
		{name: "additional human merge block", change: func(s *source) {
			s.snapshot.Pull.Labels = append(s.snapshot.Pull.Labels, "do-not-merge/work-in-progress")
		}},
		{name: "untrusted label actor", change: func(s *source) { s.snapshot.HoldEvents[0].Actor = "someone" }},
		{name: "same repo but unowned", change: func(s *source) { s.snapshot.Pull.Author = "someone" }},
		{name: "missing run identity", change: func(s *source) { s.snapshot.Statuses[0].TargetURL = "" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := heldRetryFixture()
			test.change(s)
			_, err := client(t, s).RetryProposal(context.Background(), s.snapshot.Pull)
			if !errors.Is(err, prow.ErrNotEligible) || s.writes != 0 {
				t.Fatalf("retry err = %v, comments = %q", err, s.bodies)
			}
		})
	}
}

// TestHeldRecoveryRequiredChecks verifies a gated placeholder permits recovery but not unholding.
func TestHeldRecoveryRequiredChecks(t *testing.T) {
	const downstream = "ci/prow/downstream"
	for _, test := range []struct {
		name            string
		status          *github.Status
		optionalFailure bool
		wantRetest      bool
	}{
		{name: "Prow decides whether to retry an optional failure", optionalFailure: true, wantRetest: true},
		{name: "non-running pipeline placeholder", status: &github.Status{State: "pending", Description: "Waiting for pipeline condition to trigger this job"}, wantRetest: true},
		{name: "active required run", status: &github.Status{State: "pending", TargetURL: newRunURL}},
		{name: "required result missing", wantRetest: true},
		{name: "skipped downstream job is not an active run", status: &github.Status{State: "skipped"}, wantRetest: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := heldRetryFixture()
			cfg := config()
			cfg.RequiredChecks = append(cfg.RequiredChecks, downstream)
			if test.optionalFailure {
				s.snapshot.Statuses[0].State = "success"
				url := strings.Replace(s.snapshot.Statuses[0].TargetURL, "main-e2e/", "main-optional/", 1)
				s.snapshot.Statuses = append(s.snapshot.Statuses, github.Status{ID: 3, Context: "ci/prow/optional", State: "failure", CreatedAt: stamp, TargetURL: url})
			}
			if test.status != nil {
				status := *test.status
				status.ID, status.Context, status.CreatedAt = 2, downstream, stamp
				s.snapshot.Statuses = append(s.snapshot.Statuses, status)
			}
			c, err := prow.New(s, cfg)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.ReleaseHold(context.Background(), holdRequest()); !errors.Is(err, prow.ErrNotEligible) || s.writes != 0 {
				t.Fatalf("release on incomplete CI: %v, comments=%q", err, s.bodies)
			}
			_, err = c.RetryProposal(context.Background(), s.snapshot.Pull)
			if test.wantRetest && (err != nil || s.writes != 1 || !strings.HasPrefix(s.bodies[0], "/retest-required\n")) ||
				!test.wantRetest && (!errors.Is(err, prow.ErrNotEligible) || s.writes != 0) {
				t.Fatalf("retry: %v, comments=%q", err, s.bodies)
			}
		})
	}
}

// TestReleaseHeldImageRequiresRun rejects synthetic success for an applicable job.
func TestReleaseHeldImageRequiresRun(t *testing.T) {
	s := fixture()
	s.snapshot.Pull.BaseRef = "main"
	request := holdRequest()
	request.RequireProwRuns = true
	c := client(t, s)
	s.snapshot.Statuses[0].TargetURL = ""
	if _, err := c.ReleaseHold(context.Background(), request); !errors.Is(err, prow.ErrNotEligible) || s.writes != 0 {
		t.Fatalf("release on synthetic success: %v, comments = %q", err, s.bodies)
	}
	s.snapshot.Statuses[0].TargetURL = "https://prow.ci.openshift.org/view/gs/test-platform-results/pr-logs/pull/Azure_ARO-HCP/42/pull-ci-Azure-ARO-HCP-main-e2e/101"
	result, err := c.ReleaseHold(context.Background(), request)
	if err != nil || result.Receipt.Outcome != "requested" || s.writes != 1 || !strings.HasPrefix(s.bodies[0], "/hold cancel\n") {
		t.Fatalf("release on passing run: %+v, %v, comments = %q", result, err, s.bodies)
	}
}

func TestRecoveryBudgetAndNamespaces(t *testing.T) {
	s := failing()
	c := client(t, s)
	first, err := c.Retest(context.Background(), retestRequest())
	if err != nil || first.Receipt.Outcome != "requested" || !strings.HasPrefix(s.bodies[0], "/retest-required\n\nReason: "+reason+"\nFailure: "+failureURL+"\nComparison: "+comparisonURL+"\n\n<!-- aro-hcp-prow-recovery:") {
		t.Fatalf("recovery result=%+v err=%v", first, err)
	}
	request := retestRequest()
	request.Job = "e2e"
	request.Reason = "A different diagnosis must not buy another recovery"
	second, err := c.Retest(context.Background(), request)
	if err != nil || second.Receipt.Outcome != "duplicate" || second.Receipt.CommentID != first.Receipt.CommentID || s.writes != 1 {
		t.Fatalf("named job bypassed budget: result=%+v err=%v writes=%d", second, err, s.writes)
	}
	cfg := config()
	cfg.BudgetNamespace = "workflow"
	other, err := prow.New(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	third, err := other.Retest(context.Background(), request)
	if err != nil || third.Receipt.Outcome != "requested" || s.writes != 2 || !strings.HasPrefix(s.bodies[1], "/test e2e\n") || s.keys[0] == s.keys[1] {
		t.Fatalf("independent profile budget lost: result=%+v err=%v writes=%d", third, err, s.writes)
	}
}

func TestEditedAndAmbiguousRecoveryMetadataFailClosed(t *testing.T) {
	for _, change := range []func(*github.Comment){
		func(comment *github.Comment) { comment.UpdatedAt = "2026-11-19T12:01:00Z" },
		func(comment *github.Comment) {
			comment.Body = "/approve\n\n" + github.CommentMarker("prow/dependency/retest", head)
		},
		func(comment *github.Comment) {
			comment.Body += "\n" + github.CommentMarker("prow/dependency/retest", head)
		},
	} {
		s := failing()
		c := client(t, s)
		if _, err := c.Retest(context.Background(), retestRequest()); err != nil {
			t.Fatal(err)
		}
		change(&s.snapshot.Comments[len(s.snapshot.Comments)-1])
		if _, err := c.Retest(context.Background(), retestRequest()); err == nil || s.writes != 1 {
			t.Fatalf("ambiguous prior recovery reused budget: err=%v writes=%d", err, s.writes)
		}
	}
}

func TestObservationNeedsNewSameJobRunNotNewStatusID(t *testing.T) {
	s := failing()
	c := client(t, s)
	result, err := c.Retest(context.Background(), retestRequest())
	if err != nil {
		t.Fatal(err)
	}
	poll := 0
	s.onCI = func(s *source) {
		poll++
		s.snapshot.Statuses[0].ID++
		switch poll {
		case 1:
			// A new status identity alone is not a new Prow run.
		case 2:
			s.snapshot.Statuses[0].TargetURL = strings.Replace(newRunURL, "/e2e/", "/unit/", 1)
		default:
			s.snapshot.Statuses[0].TargetURL = newRunURL
			s.snapshot.Statuses[0].State = "pending"
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	receipt, err := c.Observe(ctx, result, time.Millisecond)
	if err != nil || receipt.Outcome != "observed" || poll < 3 || s.writes != 1 {
		t.Fatalf("new-run observation receipt=%+v err=%v writes=%d", receipt, err, s.writes)
	}
}

func TestObservationTimeoutIsIndeterminate(t *testing.T) {
	s := failing()
	c := client(t, s)
	result, err := c.Retest(context.Background(), retestRequest())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Observe(context.Background(), result, time.Millisecond); err == nil {
		t.Fatal("unbounded observation accepted")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	receipt, err := c.Observe(ctx, result, time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) || receipt.Outcome != "indeterminate" || s.writes != 1 {
		t.Fatalf("timeout must not claim effect: receipt=%+v err=%v", receipt, err)
	}
}

func TestFreshReleaseEvidenceAndPublicationHeadGuard(t *testing.T) {
	for _, race := range []string{"initial head", "pending CI", "human hold", "root prewrite head"} {
		t.Run(race, func(t *testing.T) {
			s := fixture()
			s.onRead = func(s *source) {
				switch race {
				case "initial head":
					s.snapshot.Pull.HeadSHA = otherHead
				case "pending CI":
					s.snapshot.Statuses[0].State = "pending"
				case "human hold":
					s.snapshot.Comments = append(s.snapshot.Comments, github.Comment{ID: 2, Author: "alice", Body: "/hold", CreatedAt: stamp, UpdatedAt: stamp})
				}
			}
			if race == "root prewrite head" {
				s.onPost = func(s *source) { s.snapshot.Pull.HeadSHA = otherHead }
			}
			if _, err := client(t, s).ReleaseHold(context.Background(), holdRequest()); err == nil || s.writes != 0 {
				t.Fatalf("raced release posted: err=%v writes=%d", err, s.writes)
			}
		})
	}
}

func TestObservationHeadRaceAndReadFailure(t *testing.T) {
	for _, change := range []func(*source){
		func(s *source) { s.snapshot.Pull.HeadSHA = otherHead },
		func(s *source) { s.readErr = errors.New("remote read failed") },
	} {
		s := failing()
		c := client(t, s)
		result, err := c.Retest(context.Background(), retestRequest())
		if err != nil {
			t.Fatal(err)
		}
		change(s)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		receipt, err := c.Observe(ctx, result, time.Millisecond)
		cancel()
		if err == nil || receipt.Outcome != "indeterminate" || s.writes != 1 {
			t.Fatalf("failed observation claimed effect: receipt=%+v err=%v", receipt, err)
		}
	}
}

func TestReasonAndRequestValidation(t *testing.T) {
	for _, invalid := range []string{"short", "/approve is never a recovery reason", "Valid explanation\n/hold cancel", "Please ask @admin about the network", "Recovered <!-- marker --> now", strings.Repeat("x", 4001)} {
		s := failing()
		request := retestRequest()
		request.Reason = invalid
		if _, err := client(t, s).Retest(context.Background(), request); err == nil || s.reads != 0 || s.writes != 0 {
			t.Fatalf("unsafe reason accepted: %q err=%v", invalid, err)
		}
	}
	for _, invalid := range []prow.HoldRequest{{Number: 0, ExpectedHead: head, Reason: reason}, {Number: 42, ExpectedHead: "abc123", Reason: reason}} {
		s := fixture()
		if _, err := client(t, s).ReleaseHold(context.Background(), invalid); err == nil || s.reads != 0 {
			t.Fatalf("invalid request accepted: %+v err=%v", invalid, err)
		}
	}
}

func TestConfigurationRequiresExplicitPolicy(t *testing.T) {
	for _, change := range []func(*prow.Config){
		func(c *prow.Config) { c.Repository = "ARO-HCP" },
		func(c *prow.Config) { c.Actors.Writer = "" },
		func(c *prow.Config) { c.Actors.RetryBots = nil },
		func(c *prow.Config) { c.Actors.Controllers = nil },
		func(c *prow.Config) { c.BudgetNamespace = "" },
		func(c *prow.Config) { c.RequiredChecks = nil },
		func(c *prow.Config) { c.RequiredChecks = []string{"tide"} },
		func(c *prow.Config) { c.RequiredChecks = []string{"ci", "ci"} },
		func(c *prow.Config) { c.JobTriggers = map[string]string{"bad/job": "alias"} },
		func(c *prow.Config) { c.JobTriggers = map[string]string{"e2e": "/test e2e"} },
		func(c *prow.Config) { c.JobTriggers = map[string]string{"e2e": ""} },
		func(c *prow.Config) { c.JobTriggers = map[string]string{"e2e": "same", "unit": "same"} },
	} {
		cfg := config()
		change(&cfg)
		if _, err := prow.New(fixture(), cfg); err == nil {
			t.Fatalf("invalid config accepted: %+v", cfg)
		}
	}
}

func TestLatestStatusAndCheckRunEvidence(t *testing.T) {
	s := failing()
	s.snapshot.Statuses = append(s.snapshot.Statuses,
		github.Status{ID: 2, Context: "ci/prow/e2e", State: "success", CreatedAt: stamp, TargetURL: newRunURL},
		github.Status{ID: 3, Context: "tide", State: "pending", CreatedAt: stamp})
	if _, err := client(t, s).ReleaseHold(context.Background(), holdRequest()); err != nil {
		t.Fatal(err)
	}
	s = failing()
	s.snapshot.Checks = []github.Check{{ID: 10, Name: "ci/prow/e2e", HeadSHA: head, Status: "completed", Conclusion: "failure", DetailsURL: failureURL}}
	s.snapshot.Statuses = nil
	if _, err := client(t, s).Retest(context.Background(), retestRequest()); err != nil {
		t.Fatal(err)
	}
}

func TestContextAndSourceFailuresPropagate(t *testing.T) {
	s := failing()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client(t, s).Retest(ctx, retestRequest()); !errors.Is(err, context.Canceled) || s.writes != 0 || s.reads != 0 {
		t.Fatalf("cancelled request performed IO: err=%v reads=%d writes=%d", err, s.reads, s.writes)
	}
	s = failing()
	s.postErr = errors.New("ambiguous remote publication failure")
	if _, err := client(t, s).Retest(context.Background(), retestRequest()); !errors.Is(err, s.postErr) {
		t.Fatalf("publication error lost: %v", err)
	}
}

func TestRecoveryBudgetResetsOnlyForNewHead(t *testing.T) {
	s := failing()
	c := client(t, s)
	if _, err := c.Retest(context.Background(), retestRequest()); err != nil {
		t.Fatal(err)
	}
	s.snapshot.Pull.HeadSHA = otherHead
	s.snapshot.Commits = append(s.snapshot.Commits, otherHead)
	stale := retestRequest()
	if _, err := c.Retest(context.Background(), stale); err == nil || s.writes != 1 {
		t.Fatalf("stale head recovered: err=%v writes=%d", err, s.writes)
	}
	current := retestRequest()
	current.ExpectedHead = otherHead
	result, err := c.Retest(context.Background(), current)
	if err != nil || result.Receipt.Outcome != "requested" || s.writes != 2 {
		t.Fatalf("new head did not receive its own budget: result=%+v err=%v writes=%d", result, err, s.writes)
	}
}

func TestFreshRetestEvidenceAndPublicationHeadGuard(t *testing.T) {
	for _, state := range []string{"changed head", "pending", "root prewrite head"} {
		t.Run(state, func(t *testing.T) {
			s := failing()
			s.onRead = func(s *source) {
				switch state {
				case "changed head":
					s.snapshot.Pull.HeadSHA = otherHead
				case "pending":
					s.snapshot.Statuses[0].State = "pending"
				}
			}
			if state == "root prewrite head" {
				s.onPost = func(s *source) { s.snapshot.Pull.HeadSHA = otherHead }
			}
			if _, err := client(t, s).Retest(context.Background(), retestRequest()); err == nil || s.writes != 0 {
				t.Fatalf("raced recovery posted: err=%v writes=%d", err, s.writes)
			}
		})
	}
}

func TestMalformedTrustedMarkerCannotResetBudget(t *testing.T) {
	s := failing()
	s.snapshot.Comments = append(s.snapshot.Comments, github.Comment{
		ID: 10, Author: "automation[bot]", CreatedAt: stamp, UpdatedAt: stamp,
		Body: "/retest-required\n\n<!-- aro-hcp-github:prow/dependency/retest:truncated -->",
	})
	if _, err := client(t, s).Retest(context.Background(), retestRequest()); err == nil || s.writes != 0 {
		t.Fatalf("malformed trusted metadata allowed recovery: err=%v writes=%d", err, s.writes)
	}
}

func TestUntrustedMarkerDoesNotConsumeTrustedBudget(t *testing.T) {
	s := failing()
	s.snapshot.Comments = append(s.snapshot.Comments, github.Comment{
		ID: 10, Author: "outsider", CreatedAt: stamp, UpdatedAt: stamp,
		Body: "/retest-required\n\n" + github.CommentMarker("prow/dependency/retest", head),
	})
	result, err := client(t, s).Retest(context.Background(), retestRequest())
	if err != nil || result.Receipt.Outcome != "requested" || s.writes != 1 {
		t.Fatalf("untrusted actor controlled budget: result=%+v err=%v", result, err)
	}
}

func TestIdenticalPaginationDuplicatesAreHarmless(t *testing.T) {
	s := fixture()
	s.snapshot.Comments = append(s.snapshot.Comments, s.snapshot.Comments[0])
	s.snapshot.HoldEvents = append(s.snapshot.HoldEvents, s.snapshot.HoldEvents[0])
	s.snapshot.Statuses = append(s.snapshot.Statuses, s.snapshot.Statuses[0])
	result, err := client(t, s).ReleaseHold(context.Background(), holdRequest())
	if err != nil || result.Receipt.Outcome != "requested" || s.writes != 1 {
		t.Fatalf("identical pages changed decision: result=%+v err=%v", result, err)
	}
}

func TestHoldCommentAloneNeverProvesRelease(t *testing.T) {
	s := fixture()
	c := client(t, s)
	result, err := c.ReleaseHold(context.Background(), holdRequest())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	receipt, err := c.Observe(ctx, result, time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) || receipt.Outcome != "indeterminate" {
		t.Fatalf("comment acknowledged as actual release: receipt=%+v err=%v", receipt, err)
	}
}

func TestReceiptActorMismatchIsIndeterminate(t *testing.T) {
	s := failing()
	s.receiptActor = "unexpected[bot]"
	result, err := client(t, s).Retest(context.Background(), retestRequest())
	if err == nil || result.Receipt.Outcome != "indeterminate" {
		t.Fatalf("unexpected writer accepted: result=%+v err=%v", result, err)
	}
}

func TestPublicationErrorPreservesIndeterminateRequest(t *testing.T) {
	s := failing()
	s.postErr = errors.New("connection lost after remote request")
	result, err := client(t, s).Retest(context.Background(), retestRequest())
	if !errors.Is(err, s.postErr) || result.Receipt.Outcome != "indeterminate" || result.Receipt.Number != 42 || result.Receipt.RequestedHead != head {
		t.Fatalf("uncertain publication identity lost: result=%+v err=%v", result, err)
	}
}

func TestUnknownCrossAuthorCancellationDoesNotTriggerDuplicate(t *testing.T) {
	s := fixture()
	s.snapshot.Comments = append(s.snapshot.Comments, github.Comment{
		ID: 2, Author: "unknown", Body: "/hold cancel", CreatedAt: stamp, UpdatedAt: stamp,
	})
	if _, err := client(t, s).ReleaseHold(context.Background(), holdRequest()); err == nil || s.writes != 0 {
		t.Fatalf("unknown pending cancellation triggered another: err=%v writes=%d", err, s.writes)
	}
}

func TestNamedCanonicalJobUsesTrustedTriggerAlias(t *testing.T) {
	const job = "pull-ci-Azure-ARO-HCP-main-api-validation"
	s := failing()
	request := retestRequest()
	request.Job = job
	request.FailureURL = strings.ReplaceAll(failureURL, "/e2e/", "/"+job+"/")
	request.ComparisonURL = strings.ReplaceAll(comparisonURL, "/e2e/", "/"+job+"/")
	s.snapshot.Statuses[0].Context = "ci/prow/api-validation"
	s.snapshot.Statuses[0].TargetURL = request.FailureURL
	cfg := config()
	cfg.RequiredChecks = []string{"ci/prow/api-validation"}
	cfg.JobTriggers = map[string]string{job: "api-validation"}
	c, err := prow.New(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.JobTriggers[job] = "mutated-after-construction"
	result, err := c.Retest(context.Background(), request)
	if err != nil || result.Receipt.Outcome != "requested" || s.writes != 1 {
		t.Fatalf("canonical job request result=%+v err=%v writes=%d", result, err, s.writes)
	}
	trigger := regexp.MustCompile(`(?m)^/test( | .* )api-validation,?($|\s.*)`)
	if !trigger.MatchString(s.bodies[0]) || !strings.HasPrefix(s.bodies[0], "/test api-validation\n") {
		t.Fatalf("command does not match configured Prow trigger: %q", s.bodies[0])
	}
	resumedClient := clientWithConfig(t, s, configForJob(job))
	resumed, err := resumedClient.Retest(context.Background(), request)
	if err != nil || resumed.Receipt.Outcome != "duplicate" || s.writes != 1 {
		t.Fatalf("alias could not resume canonical job: result=%+v err=%v", resumed, err)
	}
	s.snapshot.Statuses[0].TargetURL = strings.ReplaceAll(newRunURL, "/e2e/", "/"+job+"/")
	s.snapshot.Statuses[0].State = "pending"
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	receipt, err := resumedClient.Observe(ctx, resumed, time.Millisecond)
	if err != nil || receipt.Outcome != "observed" {
		t.Fatalf("resumed alias did not target canonical job: receipt=%+v err=%v", receipt, err)
	}
}

func configForJob(job string) prow.Config {
	cfg := config()
	cfg.RequiredChecks = []string{"ci/prow/api-validation"}
	cfg.JobTriggers = map[string]string{job: "api-validation"}
	return cfg
}

func clientWithConfig(t *testing.T, s *source, cfg prow.Config) *prow.Client {
	t.Helper()
	c, err := prow.New(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestNamedRetestRequiresMappingBeforeIO(t *testing.T) {
	for _, triggers := range []map[string]string{nil, {"other": "e2e"}} {
		s := failing()
		cfg := config()
		cfg.JobTriggers = triggers
		request := retestRequest()
		request.Job = "e2e"
		_, err := clientWithConfig(t, s, cfg).Retest(context.Background(), request)
		if err == nil || s.reads != 0 || s.writes != 0 {
			t.Fatalf("missing mapping performed IO: err=%v reads=%d writes=%d", err, s.reads, s.writes)
		}
	}
}

func TestPriorNamedTriggerMustRemainTrusted(t *testing.T) {
	for _, triggers := range []map[string]string{nil, {"e2e": "different-alias"}} {
		s := failing()
		request := retestRequest()
		request.Job = "e2e"
		if _, err := client(t, s).Retest(context.Background(), request); err != nil {
			t.Fatal(err)
		}
		cfg := config()
		cfg.JobTriggers = triggers
		// A required-set retry must not bypass an unknown prior named alias.
		_, err := clientWithConfig(t, s, cfg).Retest(context.Background(), retestRequest())
		if err == nil || s.writes != 1 {
			t.Fatalf("unknown prior alias accepted: err=%v writes=%d", err, s.writes)
		}
	}
}

func TestObservationTargetsExcludeHistoricalJobs(t *testing.T) {
	for _, named := range []bool{false, true} {
		for _, mode := range []string{"posted", "duplicate", "resumed", "duplicate-after-job-change", "resumed-after-job-change"} {
			for _, observedJob := range []string{"e2e", "old-job"} {
				t.Run(fmt.Sprintf("named=%t/%s/new=%s", named, mode, observedJob), func(t *testing.T) {
					s := failing()
					s.snapshot.Statuses = append(s.snapshot.Statuses, github.Status{
						ID: 2, Context: "ci/prow/e2e", State: "failure", CreatedAt: "2026-11-19T11:00:00Z",
						TargetURL: strings.ReplaceAll(strings.ReplaceAll(failureURL, "/e2e/", "/old-job/"), "/100", "/80"),
					})
					request := retestRequest()
					if named {
						request.Job = "e2e"
					}
					c := client(t, s)
					result, err := c.Retest(context.Background(), request)
					if err != nil {
						t.Fatal(err)
					}
					if strings.HasSuffix(mode, "-after-job-change") {
						s.snapshot.Statuses = append(s.snapshot.Statuses, github.Status{
							ID: 3, Context: "ci/prow/e2e", State: "pending", CreatedAt: "2026-11-19T12:01:00Z",
							TargetURL: strings.ReplaceAll(strings.ReplaceAll(failureURL, "/e2e/", "/old-job/"), "/100", "/81"),
						})
					}
					if mode != "posted" {
						if strings.HasPrefix(mode, "resumed") {
							c = client(t, s)
						}
						result, err = c.Retest(context.Background(), request)
						if err != nil || result.Receipt.Outcome != "duplicate" {
							t.Fatalf("duplicate result=%+v err=%v", result, err)
						}
					}
					s.snapshot.Statuses = append(s.snapshot.Statuses, github.Status{
						ID: 4, Context: "ci/prow/e2e", State: "pending", CreatedAt: "2026-11-19T12:02:00Z",
						TargetURL: strings.ReplaceAll(newRunURL, "/e2e/", "/"+observedJob+"/"),
					})
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
					defer cancel()
					receipt, err := c.Observe(ctx, result, time.Millisecond)
					if observedJob == "e2e" {
						if err != nil || receipt.Outcome != "observed" {
							t.Fatalf("new targeted run not observed: receipt=%+v err=%v", receipt, err)
						}
					} else if !errors.Is(err, context.DeadlineExceeded) || receipt.Outcome != "indeterminate" {
						t.Fatalf("historical job falsely proved execution: receipt=%+v err=%v", receipt, err)
					}
					if s.writes != 1 {
						t.Fatalf("observation or duplicate posted again: writes=%d", s.writes)
					}
				})
			}
		}
	}
}

func TestOptionalCIDoesNotBlockRequiredRecoveryOrRelease(t *testing.T) {
	for _, state := range []string{"neutral", "skipped", "failure", "pending", "unknown"} {
		for _, action := range []string{"release", "retest"} {
			t.Run(action+"/"+state, func(t *testing.T) {
				s := fixture()
				if action == "retest" {
					s = failing()
				}
				s.snapshot.Statuses = append(s.snapshot.Statuses, github.Status{ID: 30, Context: "optional", State: state, CreatedAt: stamp})
				s.snapshot.Checks = []github.Check{{ID: 31, Name: "CodeQL", HeadSHA: head, Status: "completed", Conclusion: state}}
				if state == "pending" {
					s.snapshot.Checks[0].Status = "queued"
				}
				c := client(t, s)
				var result prow.Result
				var err error
				if action == "retest" {
					result, err = c.Retest(context.Background(), retestRequest())
				} else {
					result, err = c.ReleaseHold(context.Background(), holdRequest())
				}
				if err != nil || s.writes != 1 || result.Receipt.Outcome != "requested" {
					t.Fatalf("optional CI blocked valid required-check action: result=%+v err=%v writes=%d", result, err, s.writes)
				}
			})
		}
	}
}

func TestResumedObservationUsesOriginalDurableBaseline(t *testing.T) {
	for _, mode := range []string{"new", "preexisting", "preexisting-other-context"} {
		t.Run(mode, func(t *testing.T) {
			s := failing()
			preexisting := mode != "new"
			if preexisting {
				name := "ci/prow/e2e"
				if mode == "preexisting-other-context" {
					name = "previous-context"
				}
				s.snapshot.Statuses = append(s.snapshot.Statuses, github.Status{
					ID: 2, Context: name, State: "pending", CreatedAt: "2026-11-19T11:00:00Z", TargetURL: newRunURL,
				})
			}
			if _, err := client(t, s).Retest(context.Background(), retestRequest()); err != nil {
				t.Fatal(err)
			}
			// The requested run is already present before this process restarts.
			s.snapshot.Statuses = append(s.snapshot.Statuses, github.Status{
				ID: 3, Context: "ci/prow/e2e", State: "pending", CreatedAt: "2026-11-19T12:01:00Z", TargetURL: newRunURL,
			})
			restarted := &source{snapshot: s.snapshot}
			c := client(t, restarted)
			result, err := c.Retest(context.Background(), retestRequest())
			if err != nil || result.Receipt.Outcome != "duplicate" {
				t.Fatalf("resume result=%+v err=%v", result, err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
			defer cancel()
			receipt, err := c.Observe(ctx, result, time.Millisecond)
			if preexisting {
				if !errors.Is(err, context.DeadlineExceeded) || receipt.Outcome != "indeterminate" {
					t.Fatalf("preexisting pending run proved execution: receipt=%+v err=%v", receipt, err)
				}
			} else if err != nil || receipt.Outcome != "observed" {
				t.Fatalf("already-started requested run lost after restart: receipt=%+v err=%v", receipt, err)
			}
			if restarted.writes != 0 {
				t.Fatalf("resuming a consumed budget posted %d requests", restarted.writes)
			}
		})
	}
}

func TestResumedRequiredSetPreservesAllOriginalTargets(t *testing.T) {
	s := failing()
	unitFailure := strings.ReplaceAll(failureURL, "/e2e/", "/unit/")
	s.snapshot.Statuses = append(s.snapshot.Statuses, github.Status{
		ID: 2, Context: "ci/prow/unit", State: "failure", CreatedAt: stamp, TargetURL: unitFailure,
	})
	cfg := config()
	cfg.RequiredChecks = append(cfg.RequiredChecks, "ci/prow/unit")
	if _, err := clientWithConfig(t, s, cfg).Retest(context.Background(), retestRequest()); err != nil {
		t.Fatal(err)
	}
	s.snapshot.Statuses = append(s.snapshot.Statuses, github.Status{
		ID: 3, Context: "ci/prow/unit", State: "pending", CreatedAt: "2026-11-19T12:01:00Z",
		TargetURL: strings.ReplaceAll(newRunURL, "/e2e/", "/unit/"),
	})
	restarted := &source{snapshot: s.snapshot}
	c := clientWithConfig(t, restarted, cfg)
	result, err := c.Retest(context.Background(), retestRequest())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	receipt, err := c.Observe(ctx, result, time.Millisecond)
	if err != nil || receipt.Outcome != "observed" || restarted.writes != 0 {
		t.Fatalf("original required-set target lost: receipt=%+v err=%v writes=%d", receipt, err, restarted.writes)
	}
}

func TestObservationUsesOnlyNarrowReads(t *testing.T) {
	for _, action := range []string{"release", "retest"} {
		t.Run(action, func(t *testing.T) {
			s := failing()
			if action == "release" {
				s = fixture()
			}
			c := client(t, s)
			var result prow.Result
			var err error
			if action == "release" {
				result, err = c.ReleaseHold(context.Background(), holdRequest())
				s.snapshot.Pull.Labels = nil
			} else {
				result, err = c.Retest(context.Background(), retestRequest())
				s.snapshot.Statuses[0].TargetURL = newRunURL
			}
			if err != nil {
				t.Fatal(err)
			}
			s.onRead = func(*source) { t.Fatal("observation fetched a full snapshot") }
			if action == "release" {
				s.onCI = func(*source) { t.Fatal("hold observation fetched CI") }
			}
			// These malformed heavy resources must never be read during polling.
			s.snapshot.Comments = []github.Comment{{ID: -1}}
			s.snapshot.Commits = nil
			s.snapshot.HoldEvents = nil
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			receipt, err := c.Observe(ctx, result, time.Millisecond)
			if err != nil || receipt.Outcome != "observed" || s.pullReads == 0 {
				t.Fatalf("narrow observation receipt=%+v err=%v", receipt, err)
			}
			if action == "retest" && (s.ciReads == 0 || s.pullReads < 2) {
				t.Fatal("retest observation omitted CI or final proposal revalidation")
			}
		})
	}
}

func TestRetestObservationRevalidatesProposalAfterCI(t *testing.T) {
	for _, change := range []struct {
		name string
		edit func(*source)
	}{
		{"head", func(s *source) { s.snapshot.Pull.HeadSHA = otherHead }},
		{"state", func(s *source) { s.snapshot.Pull.State = "closed" }},
		{"merged", func(s *source) { s.snapshot.Pull.Merged = true }},
		{"draft", func(s *source) { s.snapshot.Pull.Draft = true }},
		{"author", func(s *source) { s.snapshot.Pull.Author = "another-author" }},
		{"base", func(s *source) { s.snapshot.Pull.BaseRef = "another-base" }},
		{"head ref", func(s *source) { s.snapshot.Pull.HeadRef = "another-ref" }},
		{"check head", func(s *source) {
			s.snapshot.Checks = []github.Check{{ID: 2, Name: "ci/prow/e2e", HeadSHA: otherHead, DetailsURL: newRunURL}}
		}},
		{"CI read failure", func(s *source) { s.readErr = errors.New("CI read failed") }},
	} {
		t.Run(change.name, func(t *testing.T) {
			s := failing()
			c := client(t, s)
			result, err := c.Retest(context.Background(), retestRequest())
			if err != nil {
				t.Fatal(err)
			}
			s.snapshot.Statuses[0].TargetURL = newRunURL
			s.onCI = change.edit
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			receipt, err := c.Observe(ctx, result, time.Millisecond)
			if err == nil || receipt.Outcome != "indeterminate" {
				t.Fatalf("raced proposal proved execution: receipt=%+v err=%v", receipt, err)
			}
		})
	}
}

func rewriteRecoveryMetadata(t *testing.T, body string, rewrite func(string) string) string {
	t.Helper()
	const prefix = "<!-- aro-hcp-prow-recovery:"
	start := strings.Index(body, prefix)
	if start < 0 {
		t.Fatal("missing recovery metadata")
	}
	start += len(prefix)
	end := strings.Index(body[start:], " -->") + start
	payload, err := base64.RawURLEncoding.DecodeString(body[start:end])
	if err != nil || !json.Valid(payload) {
		t.Fatalf("invalid original metadata: %s, %v", payload, err)
	}
	return body[:start] + base64.RawURLEncoding.EncodeToString([]byte(rewrite(string(payload)))) + body[end:]
}

func TestMalformedDurableRecoveryMetadataCannotBuyAnotherAttempt(t *testing.T) {
	for _, change := range []struct {
		name string
		edit func(*testing.T, string) string
	}{
		{"bad encoding", func(_ *testing.T, body string) string {
			return strings.Replace(body, "<!-- aro-hcp-prow-recovery:", "<!-- aro-hcp-prow-recovery:!", 1)
		}},
		{"duplicate payload", func(_ *testing.T, body string) string {
			return "<!-- aro-hcp-prow-recovery:duplicate -->\n\n" + body
		}},
		{"missing delimiter", func(_ *testing.T, body string) string {
			return strings.Replace(body, "<!-- aro-hcp-prow-recovery:", "<!-- aro-hcp-prow-recovery", 1)
		}},
		{"wrong head", func(t *testing.T, body string) string {
			return rewriteRecoveryMetadata(t, body, func(payload string) string { return strings.Replace(payload, head, otherHead, 1) })
		}},
		{"unknown version", func(t *testing.T, body string) string {
			return rewriteRecoveryMetadata(t, body, func(payload string) string { return strings.Replace(payload, `"v":2`, `"v":3`, 1) })
		}},
		{"duplicate JSON field", func(t *testing.T, body string) string {
			return rewriteRecoveryMetadata(t, body, func(payload string) string { return strings.Replace(payload, `"v":2`, `"v":2,"v":2`, 1) })
		}},
		{"unknown JSON field", func(t *testing.T, body string) string {
			return rewriteRecoveryMetadata(t, body, func(payload string) string { return strings.Replace(payload, `"v":2`, `"unknown":true,"v":2`, 1) })
		}},
		{"missing baseline", func(t *testing.T, body string) string {
			return rewriteRecoveryMetadata(t, body, func(payload string) string {
				return regexp.MustCompile(`"s":\[[^]]*\]`).ReplaceAllString(payload, `"s":[]`)
			})
		}},
		{"wrong baseline job", func(t *testing.T, body string) string {
			return rewriteRecoveryMetadata(t, body, func(payload string) string { return strings.Replace(payload, "/e2e/100", "/other-job/100", 1) })
		}},
	} {
		t.Run(change.name, func(t *testing.T) {
			s := failing()
			if _, err := client(t, s).Retest(context.Background(), retestRequest()); err != nil {
				t.Fatal(err)
			}
			comment := &s.snapshot.Comments[len(s.snapshot.Comments)-1]
			comment.Body = change.edit(t, comment.Body)
			restarted := &source{snapshot: s.snapshot}
			if _, err := client(t, restarted).Retest(context.Background(), retestRequest()); err == nil || restarted.writes != 0 {
				t.Fatalf("malformed metadata bought another attempt: err=%v writes=%d", err, restarted.writes)
			}
		})
	}
}

func TestRecoveryMetadataExcludesUnrelatedHistoryAndBoundsPublication(t *testing.T) {
	plain := failing()
	if _, err := client(t, plain).Retest(context.Background(), retestRequest()); err != nil {
		t.Fatal(err)
	}
	unrelated := failing()
	for i := range 1000 {
		unrelated.snapshot.Statuses = append(unrelated.snapshot.Statuses, github.Status{
			ID: int64(10 + i), Context: fmt.Sprintf("optional-%d", i), State: "pending", CreatedAt: stamp,
			TargetURL: strings.ReplaceAll(newRunURL, "/e2e/", "/other-job/"),
		})
	}
	if _, err := client(t, unrelated).Retest(context.Background(), retestRequest()); err != nil {
		t.Fatal(err)
	}
	if unrelated.bodies[0] != plain.bodies[0] {
		t.Fatal("unrelated history expanded the durable baseline")
	}
	oversized := failing()
	for i := range 1200 {
		oversized.snapshot.Statuses = append(oversized.snapshot.Statuses, github.Status{
			ID: int64(10 + i), Context: "ci/prow/e2e", State: "failure", CreatedAt: "2026-11-19T11:00:00Z",
			TargetURL: strings.TrimSuffix(failureURL, "/100") + fmt.Sprintf("/%d", 1000+i),
		})
	}
	if _, err := client(t, oversized).Retest(context.Background(), retestRequest()); err == nil || oversized.writes != 0 {
		t.Fatalf("oversized request reached publication: err=%v writes=%d", err, oversized.writes)
	}
}

func TestLegacyRecoveryConsumesBudgetWithoutInventingOriginalBaseline(t *testing.T) {
	s := failing()
	body := "/retest-required\n\nReason: " + reason + "\nFailure: " + failureURL + "\nComparison: " + comparisonURL
	s.snapshot.Comments = append(s.snapshot.Comments, github.Comment{
		ID: 101, Author: "automation[bot]", Body: body + "\n\n" + github.CommentMarker("prow/dependency/retest", head),
		CreatedAt: stamp, UpdatedAt: stamp,
	})
	s.snapshot.Statuses = append(s.snapshot.Statuses, github.Status{
		ID: 2, Context: "ci/prow/e2e", State: "pending", CreatedAt: "2026-11-19T12:01:00Z", TargetURL: newRunURL,
	})
	c := client(t, s)
	result, err := c.Retest(context.Background(), retestRequest())
	if err != nil || result.Receipt.Outcome != "duplicate" || s.writes != 0 {
		t.Fatalf("legacy budget was reset: result=%+v err=%v writes=%d", result, err, s.writes)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	receipt, err := c.Observe(ctx, result, time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) || receipt.Outcome != "indeterminate" {
		t.Fatalf("legacy history invented an original baseline: receipt=%+v err=%v", receipt, err)
	}
}

func TestResumedObservationRequiresExactOriginalTargetTuple(t *testing.T) {
	for _, wrong := range []string{"context", "bucket", "job"} {
		t.Run(wrong, func(t *testing.T) {
			s := failing()
			if _, err := client(t, s).Retest(context.Background(), retestRequest()); err != nil {
				t.Fatal(err)
			}
			next := github.Status{ID: 2, Context: "ci/prow/e2e", State: "pending", CreatedAt: "2026-11-19T12:01:00Z", TargetURL: newRunURL}
			switch wrong {
			case "context":
				next.Context = "optional-context"
			case "bucket":
				next.TargetURL = strings.ReplaceAll(newRunURL, "/test-platform-results/", "/other-results/")
			case "job":
				next.TargetURL = strings.ReplaceAll(newRunURL, "/e2e/", "/other-job/")
			}
			s.snapshot.Statuses = append(s.snapshot.Statuses, next)
			restarted := &source{snapshot: s.snapshot}
			c := client(t, restarted)
			result, err := c.Retest(context.Background(), retestRequest())
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
			defer cancel()
			receipt, err := c.Observe(ctx, result, time.Millisecond)
			if !errors.Is(err, context.DeadlineExceeded) || receipt.Outcome != "indeterminate" || restarted.writes != 0 {
				t.Fatalf("wrong tuple proved execution: receipt=%+v err=%v writes=%d", receipt, err, restarted.writes)
			}
		})
	}
}

func TestUntrustedRecoveryPayloadCannotSupplyObservationBaseline(t *testing.T) {
	s := failing()
	if _, err := client(t, s).Retest(context.Background(), retestRequest()); err != nil {
		t.Fatal(err)
	}
	// A copied payload is not durable protocol history from our writer.
	s.snapshot.Comments[len(s.snapshot.Comments)-1].Author = "alice"
	s.snapshot.Statuses = append(s.snapshot.Statuses, github.Status{
		ID: 2, Context: "ci/prow/e2e", State: "failure", CreatedAt: "2026-11-19T11:00:00Z", TargetURL: newRunURL,
	})
	restarted := &source{snapshot: s.snapshot}
	c := client(t, restarted)
	result, err := c.Retest(context.Background(), retestRequest())
	if err != nil || result.Receipt.Outcome != "requested" || restarted.writes != 1 {
		t.Fatalf("untrusted payload controlled the writer's budget: result=%+v err=%v writes=%d", result, err, restarted.writes)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	receipt, err := c.Observe(ctx, result, time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) || receipt.Outcome != "indeterminate" {
		t.Fatalf("untrusted original baseline proved execution: receipt=%+v err=%v", receipt, err)
	}
}

// TestReleaseHoldMatchesRequiredStatusCaseInsensitively covers mixed-case contexts.
func TestReleaseHoldMatchesRequiredStatusCaseInsensitively(t *testing.T) {
	const later = "2026-11-19T13:00:00Z"
	for _, contexts := range [][2]string{{"CI/PROW/E2E", "ci/prow/e2e"}, {"ci/prow/e2e", "CI/PROW/E2E"}} {
		s := fixture()
		s.snapshot.Statuses = []github.Status{
			{ID: 1, Context: contexts[0], State: "failure", CreatedAt: stamp},
			{ID: 2, Context: contexts[1], State: "success", CreatedAt: later},
		}
		c := client(t, s)
		if _, err := c.ReleaseHold(context.Background(), holdRequest()); err != nil {
			t.Fatalf("ReleaseHold() error = %v", err)
		}
		if s.writes != 1 {
			t.Fatalf("writes = %d", s.writes)
		}
	}
}

// TestCaseDistinctCheckRequirementsAreNotDoubleSatisfied covers ambiguous configurations.
func TestCaseDistinctCheckRequirementsAreNotDoubleSatisfied(t *testing.T) {
	s := fixture()
	s.snapshot.Statuses = nil
	s.snapshot.Checks = []github.Check{{ID: 1, Name: "ci/prow/e2e", HeadSHA: head, Status: "completed", Conclusion: "success", DetailsURL: newRunURL}}
	cfg := config()
	cfg.RequiredChecks = []string{"CI/PROW/E2E", "ci/prow/e2e"}
	c := clientWithConfig(t, s, cfg)
	if _, err := c.ReleaseHold(context.Background(), holdRequest()); err == nil || s.writes != 0 {
		t.Fatalf("err=%v writes=%d", err, s.writes)
	}
}

// TestCollidingStatusAndCheckDoNotMaskFailure covers case-colliding required evidence.
func TestCollidingStatusAndCheckDoNotMaskFailure(t *testing.T) {
	s := fixture()
	s.snapshot.Statuses = []github.Status{{ID: 1, Context: "CI/PROW/E2E", State: "failure", CreatedAt: stamp}}
	s.snapshot.Checks = []github.Check{{ID: 2, Name: "ci/prow/e2e", HeadSHA: head, Status: "completed", Conclusion: "success", DetailsURL: newRunURL}}
	cfg := config()
	cfg.RequiredChecks = []string{"CI/PROW/E2E", "ci/prow/e2e"}
	c := clientWithConfig(t, s, cfg)
	if _, err := c.ReleaseHold(context.Background(), holdRequest()); err == nil || s.writes != 0 {
		t.Fatalf("err=%v writes=%d", err, s.writes)
	}
}

// TestRetestMatchesCollidingFailingStatus covers retest with passing check and failing status.
func TestRetestMatchesCollidingFailingStatus(t *testing.T) {
	s := fixture()
	s.snapshot.Statuses = []github.Status{{ID: 1, Context: "CI/PROW/E2E", State: "failure", CreatedAt: stamp, TargetURL: failureURL}}
	s.snapshot.Checks = []github.Check{{ID: 2, Name: "ci/prow/e2e", HeadSHA: head, Status: "completed", Conclusion: "success", DetailsURL: newRunURL}}
	cfg := config()
	cfg.RequiredChecks = []string{"ci/prow/e2e"}
	c := clientWithConfig(t, s, cfg)
	result, err := c.Retest(context.Background(), retestRequest())
	if err != nil || s.writes != 1 || result.Receipt.Outcome != "requested" {
		t.Fatalf("result=%+v err=%v writes=%d", result, err, s.writes)
	}
}

// TestReleaseAfterRecoveryComment covers a multi-command recovery cancel.
func TestReleaseAfterRecoveryComment(t *testing.T) {
	s := fixture()
	s.snapshot.Comments = []github.Comment{
		{ID: 1, Author: "automation[bot]", Body: "/hold cancel\n/retest-required\n\nReason: recovered", CreatedAt: "2026-11-19T11:00:00Z", UpdatedAt: "2026-11-19T11:00:00Z"},
		{ID: 2, Author: "merge[bot]", Body: "/hold\n\nRevision " + head + " was retested 3 times: holding", CreatedAt: stamp, UpdatedAt: stamp},
	}
	c := client(t, s)
	if _, err := c.ReleaseHold(context.Background(), holdRequest()); err != nil || s.writes != 1 {
		t.Fatalf("err=%v writes=%d", err, s.writes)
	}
}

// supersededHold is a held pull request whose retry hold names a revision the writer later replaced by force-push.
func supersededHold() *source {
	s := fixture()
	s.snapshot.Comments[0].Body = strings.ReplaceAll(s.snapshot.Comments[0].Body, head, otherHead)
	s.snapshot.HeadPushes = []github.HeadPush{{ID: 7, Actor: "automation[bot]", SHA: head, CreatedAt: "2026-11-19T13:00:00Z"}}
	return s
}

// TestReleaseHoldAfterWriterForcePush releases a retry hold whose revision the writer replaced, once.
func TestReleaseHoldAfterWriterForcePush(t *testing.T) {
	s := supersededHold()
	c := client(t, s)
	result, err := c.ReleaseHold(context.Background(), holdRequest())
	if err != nil || result.Receipt.Outcome != "requested" || s.writes != 1 || !strings.HasPrefix(s.bodies[0], "/hold cancel\n\n") {
		t.Fatalf("release result=%+v err=%v writes=%d", result, err, s.writes)
	}
	second, err := c.ReleaseHold(context.Background(), holdRequest())
	if err != nil || second.Receipt.Outcome != "duplicate" || s.writes != 1 {
		t.Fatalf("repeated release result=%+v err=%v writes=%d", second, err, s.writes)
	}
}

// TestStaleHoldCancellationRetries verifies that an unapplied command can be retried
// while the original bot hold remains, without clearing another actor's hold.
func TestStaleHoldCancellationRetries(t *testing.T) {
	for _, test := range []struct {
		name        string
		change      func(*source)
		wantOutcome string
		wantReject  bool
	}{
		{name: "existing stale hold", wantOutcome: "requested"},
		{name: "request is recent", change: func(s *source) {
			comment := &s.snapshot.Comments[1]
			comment.CreatedAt = time.Now().UTC().Format(time.RFC3339)
			comment.UpdatedAt = comment.CreatedAt
		}, wantOutcome: "not-applicable"},
		{name: "label removed", change: func(s *source) { s.snapshot.Pull.Labels = nil }, wantOutcome: "not-applicable"},
		{name: "new human hold", change: func(s *source) {
			s.snapshot.Comments = append(s.snapshot.Comments, github.Comment{ID: 300, Author: "alice", Body: "/hold", CreatedAt: stamp, UpdatedAt: stamp})
		}, wantReject: true},
		{name: "new retry hold for current head", change: func(s *source) {
			later := "2026-11-20T12:00:00Z"
			comment := fixture().snapshot.Comments[0]
			comment.ID, comment.CreatedAt, comment.UpdatedAt = 300, later, later
			s.snapshot.Comments = append(s.snapshot.Comments, comment)
			s.snapshot.HoldEvents = append(s.snapshot.HoldEvents, github.HoldEvent{ID: 2, Event: "labeled", Actor: "prow[bot]", CreatedAt: later})
		}, wantReject: true},
		{name: "edited cancellation", change: func(s *source) {
			s.snapshot.Comments[1].UpdatedAt = "2026-11-20T12:00:00Z"
		}, wantReject: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := supersededHold()
			s.snapshot.Pull.Author = config().Actors.Writer
			s.snapshot.Statuses = nil
			request := holdRequest()
			request.SupersededOnly = true
			expected := s.snapshot.Pull
			request.ExpectedProposal = &expected
			policy := config()
			policy.HoldRetryAfter = 10 * time.Minute
			c, err := prow.New(s, policy)
			if err != nil {
				t.Fatal(err)
			}
			first, err := c.ReleaseHold(t.Context(), request)
			if err != nil || first.Receipt.Outcome != "requested" || s.writes != 1 {
				t.Fatalf("first request: %+v, %v; comments %v", first, err, s.bodies)
			}
			if test.change != nil {
				test.change(s)
			}
			next, err := c.ReleaseHold(t.Context(), request)
			if test.wantReject {
				if !errors.Is(err, prow.ErrNotEligible) || s.writes != 1 {
					t.Fatalf("rejected retry: %+v, %v; comments %v", next, err, s.bodies)
				}
				return
			}
			if err != nil || next.Receipt.Outcome != test.wantOutcome {
				t.Fatalf("retry: %+v, %v, want %s", next, err, test.wantOutcome)
			}
			if test.wantOutcome != "requested" {
				if s.writes != 1 {
					t.Fatalf("unexpected retry: %v", s.bodies)
				}
				return
			}
			if s.writes != 2 || s.keys[0] == s.keys[1] || !strings.HasPrefix(s.bodies[1], "/hold cancel\n") {
				t.Fatalf("retry commands=%q keys=%q", s.bodies, s.keys)
			}
			state, err := c.InspectRetryHold(t.Context(), expected)
			if err != nil || state.HoldsCurrentHead {
				t.Fatalf("still stale after retry: %+v, %v", state, err)
			}
			s.snapshot.Pull.Labels = nil
			result, err := c.ReleaseHold(t.Context(), request)
			if err != nil || result.Receipt.Outcome != "not-applicable" || s.writes != 2 {
				t.Fatalf("after label removal: %+v, %v; comments %q", result, err, s.bodies)
			}
		})
	}
}

// TestRetryAfterStaleHoldCancellation checks fresh CI and hold evidence after posting cancellation.
func TestRetryAfterStaleHoldCancellation(t *testing.T) {
	for _, test := range []struct {
		name    string
		change  func(*source)
		outcome string
	}{
		{name: "failed CI while Prow still shows the stale label", outcome: "requested"},
		{name: "failed CI after removing the label", change: func(s *source) {
			s.snapshot.Pull.Labels = nil
		}, outcome: "requested"},
		{name: "CI already green", change: func(s *source) {
			s.snapshot.Statuses[0].State = "success"
		}, outcome: "not-applicable"},
		{name: "job queued after cancellation", change: func(s *source) {
			s.snapshot.Statuses = append(s.snapshot.Statuses, github.Status{
				ID: 2, Context: "ci/prow/test-unit", State: "pending", CreatedAt: stamp, Description: head,
			})
		}},
		{name: "human hold added after cancellation", change: func(s *source) {
			s.snapshot.Comments = append(s.snapshot.Comments, github.Comment{
				ID: 300, Author: "alice", Body: "/hold", CreatedAt: stamp, UpdatedAt: stamp,
			})
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := supersededHold()
			policy := config()
			policy.HoldRetryAfter = 10 * time.Minute
			retry := heldRetryFixture().snapshot
			s.snapshot.Pull.Author = retry.Pull.Author
			s.snapshot.Pull.BaseRef = retry.Pull.BaseRef
			s.snapshot.Statuses = retry.Statuses
			c, err := prow.New(s, policy)
			if err != nil {
				t.Fatal(err)
			}
			expected := s.snapshot.Pull
			request := holdRequest()
			request.SupersededOnly = true
			request.ExpectedProposal = &expected
			release, err := c.ReleaseHold(t.Context(), request)
			if err != nil || release.Receipt.Outcome != "requested" || s.writes != 1 || !strings.HasPrefix(s.bodies[0], "/hold cancel\n") {
				t.Fatalf("release = %+v, %v; comments = %q", release, err, s.bodies)
			}
			if test.change != nil {
				test.change(s)
			}
			result, err := c.RetryProposal(t.Context(), expected)
			if test.outcome == "" {
				if !errors.Is(err, prow.ErrNotEligible) || s.writes != 1 {
					t.Fatalf("ineligible retry = %+v, %v; comments = %q", result, err, s.bodies)
				}
				return
			}
			if err != nil || result.Receipt.Outcome != test.outcome {
				t.Fatalf("retry = %+v, %v; want %q", result, err, test.outcome)
			}
			if test.outcome == "requested" {
				if s.writes != 2 || !strings.HasPrefix(s.bodies[1], "/retest-required\n") || result.Receipt.RequestedHead != expected.HeadSHA {
					t.Fatalf("same-head retry = %+v; comments = %q", result, s.bodies)
				}
				return
			}
			if s.writes != 1 {
				t.Fatalf("unexpected retry command: %q", s.bodies)
			}
		})
	}
}

// TestReleaseOnlySupersededHold verifies a replacement can cancel only stale bot holds without CI.
func TestReleaseOnlySupersededHold(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*source)
	}{
		{name: "superseded retry hold"},
		{name: "current head also held", change: func(s *source) {
			s.snapshot.Comments = append(s.snapshot.Comments, fixture().snapshot.Comments[0])
			s.snapshot.Comments[1].ID = 2
		}},
		{name: "human hold also present", change: func(s *source) {
			s.snapshot.Comments = append(s.snapshot.Comments, github.Comment{ID: 2, Author: "alice", Body: "/hold", CreatedAt: stamp, UpdatedAt: stamp})
		}},
		{name: "replacement head unverified", change: func(s *source) { s.snapshot.HeadPushes = nil }},
		{name: "proposal is not bot-owned", change: func(s *source) { s.snapshot.Pull.Author = "alice" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := supersededHold()
			s.snapshot.Pull.Author = config().Actors.Writer
			s.snapshot.Statuses = nil
			if test.change != nil {
				test.change(s)
			}
			request := holdRequest()
			request.ExpectedProposal = &s.snapshot.Pull
			request.SupersededOnly = true
			result, err := client(t, s).ReleaseHold(t.Context(), request)
			if test.change == nil {
				if err != nil || result.Receipt.Outcome != "requested" || s.writes != 1 || !strings.HasPrefix(s.bodies[0], "/hold cancel\n") {
					t.Fatalf("release result=%+v err=%v writes=%d", result, err, s.writes)
				}
				return
			}
			if !errors.Is(err, prow.ErrNotEligible) || s.writes != 0 {
				t.Fatalf("unsafe release: err=%v writes=%d", err, s.writes)
			}
		})
	}
}

// TestReleaseHoldRefusesUnprovenSupersession keeps every other republished hold in place.
func TestReleaseHoldRefusesUnprovenSupersession(t *testing.T) {
	cases := []struct {
		name   string
		change func(*source)
	}{
		{"force-push by another actor", func(s *source) { s.snapshot.HeadPushes[0].Actor = "alice" }},
		{"force-push before the hold", func(s *source) { s.snapshot.HeadPushes[0].CreatedAt = "2026-11-19T11:00:00Z" }},
		{"only the writer's force-push is in the same second as the hold", func(s *source) { s.snapshot.HeadPushes[0].CreatedAt = stamp }},
		{"another actor force-pushed in the same second as the hold", func(s *source) {
			s.snapshot.HeadPushes = append([]github.HeadPush{{ID: 6, Actor: "alice", SHA: otherHead, CreatedAt: stamp}}, s.snapshot.HeadPushes...)
		}},
		{"another actor force-pushed afterwards", func(s *source) {
			s.snapshot.HeadPushes = append(s.snapshot.HeadPushes, github.HeadPush{ID: 8, Actor: "alice", SHA: head, CreatedAt: "2026-11-19T14:00:00Z"})
		}},
		{"latest force-push is not the head", func(s *source) { s.snapshot.HeadPushes[0].SHA = otherHead }},
		{"no force-push recorded", func(s *source) { s.snapshot.HeadPushes = nil }},
		{"invalid force-push time", func(s *source) { s.snapshot.HeadPushes[0].CreatedAt = "yesterday" }},
		{"edited hold comment", func(s *source) { s.snapshot.Comments[0].UpdatedAt = "2026-11-19T12:01:00Z" }},
		{"human hold", func(s *source) { s.snapshot.Comments[0].Author = "alice" }},
		{"hold label from an untrusted actor", func(s *source) { s.snapshot.HoldEvents[0].Actor = "alice" }},
		{"failing required check", func(s *source) { s.snapshot.Statuses[0].State = "failure" }},
		{"pending required check", func(s *source) { s.snapshot.Statuses[0].State = "pending" }},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			s := supersededHold()
			test.change(s)
			_, err := client(t, s).ReleaseHold(context.Background(), holdRequest())
			if err == nil || s.writes != 0 {
				t.Fatalf("unsafe release of a republished hold: err=%v writes=%d", err, s.writes)
			}
		})
	}
}

func pipelineConfig() prow.Config {
	cfg := config()
	cfg.BudgetNamespace = "dependency-maintenance"
	cfg.JobTriggers = nil
	cfg.RequiredChecks = []string{"ci/pipeline-gate", "ci/prow/e2e-parallel", "ci/prow/e2e-parallel-inplace-upgrade"}
	cfg.PipelineRequiredChecks = []string{"ci/pipeline-gate"}
	cfg.PipelineTrigger = "pipeline required"
	cfg.Actors.Schedulers = []string{"merge[bot]"}
	return cfg
}

func pipelineFixture() *source {
	s := &source{snapshot: github.Snapshot{
		Pull:    github.PullRequest{Number: 42, State: "open", HeadSHA: head, HeadRepo: "Azure/ARO-HCP", BaseRepo: "Azure/ARO-HCP", BaseRef: "main", Labels: []string{"agentic-dependabot"}},
		Commits: []string{head},
		Comments: []github.Comment{
			{ID: 1, Author: "merge[bot]", Body: "Scheduling tests matching the `pipeline_run_if_changed` or not excluded by `pipeline_skip_if_only_changed` parameters:\n/test e2e-parallel\n/test e2e-parallel-inplace-upgrade\n", CreatedAt: stamp, UpdatedAt: stamp},
		},
		Statuses: []github.Status{
			{ID: 1, Context: "ci/pipeline-gate", State: "success", CreatedAt: "2026-11-19T10:00:00Z", TargetURL: ""},
			{ID: 2, Context: "ci/prow/e2e-parallel", State: "pending", CreatedAt: "2026-11-19T10:00:00Z", TargetURL: ""},
			{ID: 3, Context: "ci/prow/e2e-parallel-inplace-upgrade", State: "pending", CreatedAt: "2026-11-19T10:00:00Z", TargetURL: ""},
		},
		CommitTime: time.Date(2026, 11, 19, 10, 30, 0, 0, time.UTC),
	}}
	return s
}

func pipelineClient(t *testing.T, s *source) *prow.Client {
	t.Helper()
	client, err := prow.New(s, pipelineConfig())
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func pipelineRequestFn() prow.PipelineDispatchRequest {
	return prow.PipelineDispatchRequest{Number: 42, ExpectedHead: head, Reason: "Trusted scheduler selected second-stage jobs and no run started for this head"}
}

func TestPipelineDispatchPostsFixedHandoff(t *testing.T) {
	s := pipelineFixture()
	result, err := pipelineClient(t, s).PipelineDispatch(context.Background(), pipelineRequestFn())
	if err != nil {
		t.Fatal(err)
	}
	if result.Receipt.Outcome != "requested" || s.writes != 1 {
		t.Fatalf("unexpected dispatch result=%+v writes=%d", result, s.writes)
	}
	if !strings.HasPrefix(s.bodies[0], "/pipeline required\n\nReason: ") {
		t.Fatalf("dispatch body=%q", s.bodies[0])
	}
	if s.keys[0] != "prow/dependency-maintenance/pipeline" {
		t.Fatalf("dispatch operation key=%q", s.keys[0])
	}
}

func TestPipelineDispatchRejectsOtherCommands(t *testing.T) {
	for _, trigger := range []string{"approve", "lgtm", "override ci", "test e2e-parallel", "pipeline required\n/approve"} {
		t.Run(trigger, func(t *testing.T) {
			cfg := pipelineConfig()
			cfg.PipelineTrigger = trigger
			if _, err := prow.New(pipelineFixture(), cfg); err == nil {
				t.Fatalf("unsafe pipeline trigger %q was accepted", trigger)
			}
		})
	}
}

func TestPipelineDispatchIgnoresEditedSchedulerStatus(t *testing.T) {
	s := pipelineFixture()
	s.snapshot.Comments = append(s.snapshot.Comments, github.Comment{
		ID: 2, Author: "merge[bot]", Body: "Unrelated historical CI status",
		CreatedAt: "2026-11-18T12:00:00Z", UpdatedAt: stamp,
	})
	result, err := pipelineClient(t, s).PipelineDispatch(context.Background(), pipelineRequestFn())
	if err != nil || result.Receipt.Outcome != "requested" || s.writes != 1 {
		t.Fatalf("result=%+v err=%v writes=%d", result, err, s.writes)
	}
}

func TestPipelineDispatchAuthorizesCheckRunEvidence(t *testing.T) {
	ready := github.Check{ID: 1, Name: "ci/pipeline-gate", HeadSHA: head, Status: "completed", Conclusion: "success"}
	tests := []struct {
		name       string
		change     func(*source)
		wantErr    bool
		wantWrites int
	}{
		{name: "check-run-only evidence", change: func(s *source) {
			s.snapshot.Statuses = nil
			s.snapshot.Checks = []github.Check{
				ready,
				{ID: 2, Name: "ci/prow/e2e-parallel", HeadSHA: head, Status: "queued"},
				{ID: 3, Name: "ci/prow/e2e-parallel-inplace-upgrade", HeadSHA: head, Status: "queued"},
			}
		}, wantWrites: 1},
		{name: "pending readiness check", change: func(s *source) {
			s.snapshot.Checks = []github.Check{ready}
			s.snapshot.Checks[0].Status, s.snapshot.Checks[0].Conclusion = "queued", ""
		}, wantErr: true},
		{name: "check failure overrides status success", change: func(s *source) {
			s.snapshot.Checks = []github.Check{ready}
			s.snapshot.Checks[0].Conclusion = "failure"
		}, wantErr: true},
		{name: "status failure overrides check success", change: func(s *source) {
			s.snapshot.Checks = []github.Check{ready}
			s.snapshot.Statuses[0].State = "failure"
		}, wantErr: true},
		{name: "missing required check-runs", change: func(s *source) {
			s.snapshot.Statuses = nil
			s.snapshot.Checks = []github.Check{ready}
		}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := pipelineFixture()
			test.change(s)
			result, err := pipelineClient(t, s).PipelineDispatch(context.Background(), pipelineRequestFn())
			if (err != nil) != test.wantErr || s.writes != test.wantWrites {
				t.Fatalf("result=%+v err=%v writes=%d", result, err, s.writes)
			}
			if test.wantWrites == 1 && result.Receipt.Outcome != "requested" {
				t.Fatalf("eligible checks did not request dispatch: %+v", result)
			}
		})
	}
}

func TestPipelineDispatchRefusesWithoutPendingAnnouncedJobs(t *testing.T) {
	cases := []struct {
		name   string
		change func(*source)
	}{
		{"second-stage already green", func(s *source) {
			s.snapshot.Statuses[1].State = "success"
			s.snapshot.Statuses[2].State = "success"
		}},
		{"one announced job succeeded while another awaits dispatch", func(s *source) {
			s.snapshot.Statuses[1].State = "success"
			s.snapshot.Statuses[1].TargetURL = "https://prow.ci.openshift.org/view/gs/test-platform-results-public/pr-logs/pull/Azure_ARO-HCP/42/pull-ci-Azure-ARO-HCP-main-e2e-parallel/2131409804252418048"
		}},
		{"second-stage failing", func(s *source) {
			s.snapshot.Statuses[1].State = "failure"
			s.snapshot.Statuses[1].TargetURL = failureURL
		}},
		{"readiness gate pending", func(s *source) { s.snapshot.Statuses[0].State = "pending" }},
		{"readiness gate failing", func(s *source) { s.snapshot.Statuses[0].State = "failure" }},
		{"second-stage missing", func(s *source) { s.snapshot.Statuses = s.snapshot.Statuses[:1] }},
		{"readiness gate missing", func(s *source) { s.snapshot.Statuses = s.snapshot.Statuses[1:] }},
		{"scheduling announcement missing", func(s *source) { s.snapshot.Comments = nil }},
		{"announcement from untrusted author", func(s *source) { s.snapshot.Comments[0].Author = "alice" }},
		{"edited announcement", func(s *source) { s.snapshot.Comments[0].UpdatedAt = "2026-11-19T12:01:00Z" }},
		{"active human hold", func(s *source) {
			s.snapshot.Comments = append(s.snapshot.Comments, github.Comment{ID: 2, Author: "alice", Body: "/hold for review", CreatedAt: stamp, UpdatedAt: stamp})
		}},
		{"active retry-exhaustion hold", func(s *source) {
			s.snapshot.Comments = append(s.snapshot.Comments, github.Comment{ID: 2, Author: "merge[bot]", Body: "/hold\n\nRevision " + head + " was retested 3 times: holding", CreatedAt: stamp, UpdatedAt: stamp})
		}},
		{"head moved", func(s *source) { s.snapshot.Pull.HeadSHA = otherHead }},
		{"announcement precedes the head transition", func(s *source) {
			s.snapshot.HeadPushes = []github.HeadPush{{ID: 7, Actor: "orig-author[bot]", SHA: head, CreatedAt: "2026-11-19T12:30:00Z"}}
		}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			s := pipelineFixture()
			test.change(s)
			result, err := pipelineClient(t, s).PipelineDispatch(context.Background(), pipelineRequestFn())
			switch test.name {
			case "second-stage failing", "readiness gate pending", "readiness gate failing", "readiness gate missing", "second-stage missing", "edited announcement", "active human hold", "active retry-exhaustion hold", "head moved":
				if err == nil || s.writes != 0 {
					t.Fatalf("err=%v writes=%d", err, s.writes)
				}
				return
			case "announcement precedes the head transition":
				// A stale revision's announcement must not be considered, which is silent ineligibility, not an error.
				if err != nil || s.writes != 0 {
					t.Fatalf("err=%v writes=%d", err, s.writes)
				}
				return
			}
			if err != nil {
				t.Fatalf("err=%v", err)
			}
			if result.Receipt.Outcome == "requested" || s.writes != 0 {
				t.Fatalf("unexpected dispatch result=%+v writes=%d", result, s.writes)
			}
		})
	}
}

func TestPipelineDispatchRefusesStartedAnnouncedJob(t *testing.T) {
	tests := []struct {
		name        string
		repository  string
		base        string
		status      string
		checkStatus string
		runURL      string
	}{
		{name: "canonical status", repository: "Azure/ARO-HCP", base: "main",
			runURL: "https://prow.ci.openshift.org/view/gs/test-platform-results-public/pr-logs/pull/Azure_ARO-HCP/42/pull-ci-Azure-ARO-HCP-main-e2e-parallel/2131409804252418048"},
		{name: "other repository", repository: "openshift/release", base: "main",
			runURL: "https://prow.ci.openshift.org/view/gs/test-platform-results-public/pr-logs/pull/openshift_release/42/pull-ci-openshift-release-main-e2e-parallel/2131409804252418048"},
		{name: "other base", repository: "Azure/ARO-HCP", base: "release-1.0",
			runURL: "https://prow.ci.openshift.org/view/gs/test-platform-results-public/pr-logs/pull/Azure_ARO-HCP/42/pull-ci-Azure-ARO-HCP-release-1.0-e2e-parallel/2131409804252418048"},
		{name: "in progress without URL", repository: "Azure/ARO-HCP", base: "main", checkStatus: "in_progress"},
		{name: "in progress with noncanonical URL", repository: "Azure/ARO-HCP", base: "main", checkStatus: "in_progress", runURL: "https://ci.example/runs/123"},
		{name: "completed without URL", repository: "Azure/ARO-HCP", base: "main", checkStatus: "completed"},
		{name: "successful status without URL", repository: "Azure/ARO-HCP", base: "main", status: "success"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := pipelineFixture()
			s.snapshot.Pull.HeadRepo, s.snapshot.Pull.BaseRepo = test.repository, test.repository
			s.snapshot.Pull.BaseRef = test.base
			s.snapshot.Statuses[1].TargetURL = test.runURL
			if test.status != "" {
				s.snapshot.Statuses[1].State = test.status
			}
			if test.checkStatus != "" {
				s.snapshot.Statuses[1].TargetURL = ""
				check := github.Check{ID: 1, Name: "ci/prow/e2e-parallel", HeadSHA: head, Status: test.checkStatus, DetailsURL: test.runURL}
				if test.checkStatus == "completed" {
					check.Conclusion = "success"
				}
				s.snapshot.Checks = []github.Check{check}
			}
			cfg := pipelineConfig()
			cfg.Repository = test.repository
			c, err := prow.New(s, cfg)
			if err != nil {
				t.Fatal(err)
			}
			result, err := c.PipelineDispatch(context.Background(), pipelineRequestFn())
			if err != nil || result.Receipt.Outcome == "requested" || s.writes != 0 {
				t.Fatalf("started job was dispatched again: result=%+v err=%v writes=%d", result, err, s.writes)
			}
		})
	}
}

// TestPipelineDispatchRefusesCanonicalRunUnderAnotherContext keeps current run evidence when the
// announced context is a URL-less placeholder but another context links to the announced job.
func TestPipelineDispatchRefusesCanonicalRunUnderAnotherContext(t *testing.T) {
	s := pipelineFixture()
	s.snapshot.Statuses = append(s.snapshot.Statuses, github.Status{
		ID: 4, Context: "ci/prow/legacy-e2e-parallel", State: "pending", CreatedAt: stamp,
		TargetURL: "https://prow.ci.openshift.org/view/gs/test-platform-results-public/pr-logs/pull/Azure_ARO-HCP/42/pull-ci-Azure-ARO-HCP-main-e2e-parallel/2131409804252418048",
	})
	result, err := pipelineClient(t, s).PipelineDispatch(context.Background(), pipelineRequestFn())
	if err != nil || result.Receipt.Outcome == "requested" || s.writes != 0 {
		t.Fatalf("canonical run under another context was ignored: result=%+v err=%v writes=%d", result, err, s.writes)
	}
}

// TestPipelineDispatchIgnoresSupersededRunUnderAnotherContext covers the companion case where the
// alternate context itself supersedes its canonical run URL with a URL-less pending placeholder.
func TestPipelineDispatchIgnoresSupersededRunUnderAnotherContext(t *testing.T) {
	s := pipelineFixture()
	s.snapshot.Statuses = append(s.snapshot.Statuses,
		github.Status{ID: 4, Context: "ci/prow/legacy-e2e-parallel", State: "pending", CreatedAt: "2026-11-19T11:00:00Z",
			TargetURL: "https://prow.ci.openshift.org/view/gs/test-platform-results-public/pr-logs/pull/Azure_ARO-HCP/42/pull-ci-Azure-ARO-HCP-main-e2e-parallel/2131409804252418048"},
		github.Status{ID: 5, Context: "ci/prow/legacy-e2e-parallel", State: "pending", CreatedAt: stamp},
	)
	result, err := pipelineClient(t, s).PipelineDispatch(context.Background(), pipelineRequestFn())
	if err != nil || result.Receipt.Outcome != "requested" || s.writes != 1 {
		t.Fatalf("superseded alternate-context run blocked dispatch: result=%+v err=%v writes=%d", result, err, s.writes)
	}
}

// TestPipelineDispatchUsesLatestStatusPerContext covers a started run that the scheduler later reset to
// a URL-less pending placeholder, as happens when a run ends without posting a terminal status.
func TestPipelineDispatchUsesLatestStatusPerContext(t *testing.T) {
	s := pipelineFixture()
	s.snapshot.Statuses = append(s.snapshot.Statuses,
		github.Status{ID: 4, Context: "ci/prow/e2e-parallel", State: "pending", CreatedAt: "2026-11-19T11:00:00Z",
			TargetURL: "https://prow.ci.openshift.org/view/gs/test-platform-results-public/pr-logs/pull/Azure_ARO-HCP/42/pull-ci-Azure-ARO-HCP-main-e2e-parallel/2131409804252418048"},
		github.Status{ID: 5, Context: "ci/prow/e2e-parallel-inplace-upgrade", State: "pending", CreatedAt: "2026-11-19T11:00:00Z",
			TargetURL: "https://prow.ci.openshift.org/view/gs/test-platform-results-public/pr-logs/pull/Azure_ARO-HCP/42/pull-ci-Azure-ARO-HCP-main-e2e-parallel-inplace-upgrade/2131409804252418049"},
		github.Status{ID: 6, Context: "ci/prow/e2e-parallel", State: "pending", CreatedAt: stamp},
		github.Status{ID: 7, Context: "ci/prow/e2e-parallel-inplace-upgrade", State: "pending", CreatedAt: stamp},
	)
	result, err := pipelineClient(t, s).PipelineDispatch(context.Background(), pipelineRequestFn())
	if err != nil || result.Receipt.Outcome != "requested" || s.writes != 1 {
		t.Fatalf("superseded run evidence blocked dispatch: result=%+v err=%v writes=%d", result, err, s.writes)
	}
}

func TestPipelineDispatchAndPriorShareBudget(t *testing.T) {
	s := pipelineFixture()
	c := pipelineClient(t, s)
	first, err := c.PipelineDispatch(context.Background(), pipelineRequestFn())
	if err != nil || first.Receipt.Outcome != "requested" {
		t.Fatalf("first dispatch result=%+v err=%v", first, err)
	}
	s.snapshot.Statuses = []github.Status{
		{ID: 1, Context: "ci/pipeline-gate", State: "success", CreatedAt: stamp},
		{ID: 2, Context: "ci/prow/e2e-parallel", State: "pending", CreatedAt: stamp},
	}
	second, err := c.PipelineDispatch(context.Background(), pipelineRequestFn())
	if err != nil {
		t.Fatal(err)
	}
	if second.Receipt.Outcome != "duplicate" || s.writes != 1 {
		t.Fatalf("duplicate dispatch result=%+v writes=%d", second, s.writes)
	}
}
