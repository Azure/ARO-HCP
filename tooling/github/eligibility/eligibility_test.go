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

package eligibility

import (
	"strings"
	"testing"

	"github.com/Azure/ARO-HCP/tooling/github"
)

const (
	testHead  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testTime  = "2026-12-01T10:00:00Z"
	testLater = "2026-12-01T11:00:00Z"
)

// TestActiveHoldsReplaysCommands covers trusted holds, cancellations and errors.
func TestActiveHoldsReplaysCommands(t *testing.T) {
	hold := github.Comment{ID: 1, Author: "reviewer", Body: "/hold", CreatedAt: testTime, UpdatedAt: testTime}
	cancel := func(author string) github.Comment {
		return github.Comment{ID: 2, Author: author, Body: "/unhold", CreatedAt: testLater, UpdatedAt: testLater}
	}
	retry := github.Comment{ID: 3, Author: MergeBot, Body: "/hold\n\nRevision " + testHead + " was retested 3 times: holding\n", CreatedAt: testTime, UpdatedAt: testTime}

	tests := []struct {
		name        string
		comments    []github.Comment
		wantHolds   int
		wantPending bool
		wantErr     bool
	}{
		{name: "human hold", comments: []github.Comment{hold}, wantHolds: 1},
		{name: "author cancels own hold", comments: []github.Comment{hold, cancel("reviewer")}, wantHolds: 0},
		{name: "another human cannot cancel", comments: []github.Comment{hold, cancel("other")}, wantHolds: 1},
		{name: "robot cannot cancel a human hold", comments: []github.Comment{hold, cancel(Robot)}, wantHolds: 1},
		{name: "bot cancels a retry hold", comments: []github.Comment{retry, cancel(MergeBot)}, wantHolds: 0, wantPending: true},
		{name: "retry hold is classified", comments: []github.Comment{retry}, wantHolds: 1},
		{name: "edited retry is unexplained", comments: []github.Comment{{ID: 4, Author: MergeBot, Body: retry.Body, CreatedAt: testTime, UpdatedAt: testLater}}, wantHolds: 1},
		{name: "unknown sha is human", comments: []github.Comment{{ID: 5, Author: MergeBot, Body: strings.ReplaceAll(retry.Body, testHead, strings.Repeat("b", 40)), CreatedAt: testTime, UpdatedAt: testTime}}, wantHolds: 1},
		{name: "duplicate comment is deduplicated", comments: []github.Comment{hold, hold}, wantHolds: 1},
		{name: "conflicting duplicate is rejected", comments: []github.Comment{hold, {ID: 1, Author: "other", Body: "/hold", CreatedAt: testTime, UpdatedAt: testTime}}, wantErr: true},
		{name: "missing identity is rejected", comments: []github.Comment{{Author: "reviewer", Body: "/hold", CreatedAt: testTime, UpdatedAt: testTime}}, wantErr: true},
		{name: "invalid timestamp is rejected", comments: []github.Comment{{ID: 6, Author: "reviewer", Body: "/hold", CreatedAt: "today", UpdatedAt: "today"}}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			holds, pending, err := ActiveHolds(test.comments, map[string]bool{testHead: true})
			if (err != nil) != test.wantErr {
				t.Fatalf("err = %v, wantErr %t", err, test.wantErr)
			}
			if test.wantErr {
				return
			}
			if len(holds) != test.wantHolds || pending != test.wantPending {
				t.Fatalf("holds=%v pending=%t", holds, pending)
			}
		})
	}
}

// TestTrustedHoldLabel covers the latest label transition.
func TestTrustedHoldLabel(t *testing.T) {
	trusted := github.HoldEvent{ID: 1, Event: "labeled", Actor: ProwBot, CreatedAt: testTime}
	tests := []struct {
		name   string
		events []github.HoldEvent
		want   bool
		err    bool
	}{
		{name: "trusted", events: []github.HoldEvent{trusted}, want: true},
		{name: "human", events: []github.HoldEvent{{ID: 2, Event: "labeled", Actor: "reviewer", CreatedAt: testLater}}, want: false},
		{name: "removed", events: []github.HoldEvent{trusted, {ID: 2, Event: "unlabeled", Actor: ProwBot, CreatedAt: testLater}}, want: false},
		{name: "conflict", events: []github.HoldEvent{trusted, {ID: 1, Event: "unlabeled", Actor: ProwBot, CreatedAt: testTime}}, err: true},
		{name: "missing actor", events: []github.HoldEvent{{ID: 1, Event: "labeled", CreatedAt: testTime}}, err: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			trusted, err := TrustedHoldLabel(test.events)
			if (err != nil) != test.err || trusted != test.want {
				t.Fatalf("trusted=%t err=%v", trusted, err)
			}
		})
	}
}

// TestLatestStatusesKeepsTheNewestContextSpelling covers case-insensitive grouping.
func TestLatestStatusesKeepsTheNewestContextSpelling(t *testing.T) {
	latest := LatestStatuses([]github.Status{
		{ID: 1, Context: "CI/Lint", State: "failure", CreatedAt: testTime},
		{ID: 2, Context: "ci/lint", State: "success", CreatedAt: testLater},
	})
	if len(latest) != 1 || latest["ci/lint"].Context != "ci/lint" || latest["ci/lint"].State != "success" {
		t.Fatalf("latest = %+v", latest)
	}
}

// TestFailingChecks covers newest status context and check conclusions.
func TestFailingChecks(t *testing.T) {
	tests := []struct {
		name string
		ci   github.CommitCI
		want []string
	}{
		{name: "newer success supersedes older failure", ci: github.CommitCI{Statuses: []github.Status{{ID: 1, Context: "CI/build", State: "failure", CreatedAt: testTime}, {ID: 2, Context: "ci/build", State: "success", CreatedAt: testLater}}}, want: nil},
		{name: "fractional timestamps compare as instants", ci: github.CommitCI{Statuses: []github.Status{{ID: 1, Context: "CI/build", State: "failure", CreatedAt: "2026-12-01T10:00:00Z"}, {ID: 2, Context: "ci/build", State: "success", CreatedAt: "2026-12-01T10:00:00.1Z"}}}, want: nil},
		{name: "newer pending supersedes older failure", ci: github.CommitCI{Statuses: []github.Status{{ID: 1, Context: "ci/build", State: "failure", CreatedAt: testTime}, {ID: 2, Context: "ci/build", State: "pending", CreatedAt: testLater}}}, want: nil},
		{name: "current failure", ci: github.CommitCI{Statuses: []github.Status{{ID: 1, Context: "CI/build", State: "failure", CreatedAt: testTime}}}, want: []string{"status/CI/build"}},
		{name: "failing conclusions", ci: github.CommitCI{Checks: []github.Check{{Name: "a", Conclusion: "failure"}, {Name: "b", Conclusion: "cancelled"}, {Name: "c", Conclusion: "timed_out"}, {Name: "d", Conclusion: "action_required"}, {Name: "e", Conclusion: "startup_failure"}}}, want: []string{"check/a", "check/b", "check/c", "check/d", "check/e"}},
		{name: "neutral and skipped are healthy", ci: github.CommitCI{Checks: []github.Check{{Name: "a", Conclusion: "neutral"}, {Name: "b", Conclusion: "skipped"}, {Name: "c", Status: "pending"}}}, want: nil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := FailingChecks(test.ci)
			if len(got) != len(test.want) {
				t.Fatalf("FailingChecks() = %v, want %v", got, test.want)
			}
			for index := range got {
				if got[index] != test.want[index] {
					t.Fatalf("FailingChecks() = %v, want %v", got, test.want)
				}
			}
		})
	}
}

// TestHeldLabel covers do-not-merge labels.
func TestHeldLabel(t *testing.T) {
	if !HeldLabel([]string{"area/tooling", "do-not-merge/hold"}) {
		t.Fatal("a hold label was not detected")
	}
	if !HeldLabel([]string{"do-not-merge/work-in-progress"}) {
		t.Fatal("a do-not-merge label was not detected")
	}
	if HeldLabel([]string{"area/tooling"}) {
		t.Fatal("an ordinary label was treated as a hold")
	}
}

// TestActorsConfigureReplayAndProvenance covers a non-default trusted roster.
func TestActorsConfigureReplayAndProvenance(t *testing.T) {
	actors := Actors{Writer: "caller[bot]", RetryBots: []string{"merge[bot]"}, Controllers: []string{"prow[bot]"}}
	retry := github.Comment{ID: 1, Author: "merge[bot]", Body: "/hold\n\nRevision " + testHead + " was retested 3 times: holding\n", CreatedAt: testTime, UpdatedAt: testTime}
	holds, _, err := ActiveHoldsWithActors([]github.Comment{retry}, map[string]bool{testHead: true}, actors)
	if err != nil || len(holds) != 1 || holds[0].Kind != "retry-exhaustion" {
		t.Fatalf("holds=%v err=%v", holds, err)
	}
	trusted, err := TrustedHoldLabelWithActors([]github.HoldEvent{{ID: 1, Event: "labeled", Actor: "prow[bot]", CreatedAt: testTime}}, actors)
	if err != nil || !trusted {
		t.Fatalf("trusted=%t err=%v", trusted, err)
	}
}

// TestStrictCancellationRejectsUntrustedRetryCancel covers the strict mode.
func TestStrictCancellationRejectsUntrustedRetryCancel(t *testing.T) {
	retry := github.Comment{ID: 1, Author: MergeBot, Body: "/hold\n\nRevision " + testHead + " was retested 3 times: holding\n", CreatedAt: testTime, UpdatedAt: testTime}
	cancel := github.Comment{ID: 2, Author: "other[bot]", Body: "/hold cancel", CreatedAt: testLater, UpdatedAt: testLater}
	comments := []github.Comment{retry, cancel}
	holds, _, err := ActiveHolds(comments, map[string]bool{testHead: true})
	if err != nil || len(holds) != 1 {
		t.Fatalf("non-strict replay holds=%v err=%v", holds, err)
	}
	actors := DefaultActors()
	actors.Strict = true
	if _, _, err := ActiveHoldsWithActors(comments, map[string]bool{testHead: true}, actors); err == nil {
		t.Fatal("strict replay accepted an untrusted cross-author cancellation")
	}
}

// TestCommandKindRejectsNewlineSeparatedCancel covers line-bounded commands.
func TestCommandKindRejectsNewlineSeparatedCancel(t *testing.T) {
	kind, ok := CommandKind("/hold\ncancel")
	if !ok || kind != "hold" {
		t.Fatalf("kind=%q ok=%t, want hold", kind, ok)
	}
	holds, pending, err := ActiveHolds([]github.Comment{{ID: 1, Author: "reviewer", Body: "/hold\ncancel", CreatedAt: testTime, UpdatedAt: testTime}}, nil)
	if err != nil || len(holds) != 1 || pending || holds[0].Kind != "human" {
		t.Fatalf("holds=%v pending=%t err=%v", holds, pending, err)
	}
}

// TestCRLFHoldKeepsBothHolds covers a CRLF human hold next to a retry hold.
func TestCRLFHoldKeepsBothHolds(t *testing.T) {
	kind, ok := CommandKind("/hold\r\nNeeds review")
	if !ok || kind != "hold" {
		t.Fatalf("kind=%q ok=%t", kind, ok)
	}
	comments := []github.Comment{
		{ID: 1, Author: "reviewer", Body: "/hold\r\nNeeds review", CreatedAt: testTime, UpdatedAt: testTime},
		{ID: 2, Author: MergeBot, Body: "/hold\n\nRevision " + testHead + " was retested 3 times: holding\n", CreatedAt: testLater, UpdatedAt: testLater},
	}
	holds, pending, err := ActiveHolds(comments, map[string]bool{testHead: true})
	if err != nil || len(holds) != 2 || pending {
		t.Fatalf("holds=%v pending=%t err=%v", holds, pending, err)
	}
	kinds := map[string]int{}
	for _, hold := range holds {
		kinds[hold.Kind]++
	}
	if kinds["human"] != 1 || kinds["retry-exhaustion"] != 1 {
		t.Fatalf("kinds=%v", kinds)
	}
}

// TestActiveHoldsAfterPushes covers a retry hold whose revision the trusted writer replaced by force-push.
func TestActiveHoldsAfterPushes(t *testing.T) {
	const (
		stale    = "cccccccccccccccccccccccccccccccccccccccc"
		holdAt   = "2026-12-01T10:00:00Z"
		beforeAt = "2026-12-01T09:00:00Z"
		pushAt   = "2026-12-01T11:00:00Z"
		laterAt  = "2026-12-01T12:00:00Z"
	)
	retry := github.Comment{ID: 3, Author: MergeBot, Body: "/hold\n\nRevision " + stale + " was retested 3 times: holding\n", CreatedAt: holdAt, UpdatedAt: holdAt}
	editedRetry := retry
	editedRetry.UpdatedAt = laterAt
	cancel := github.Comment{ID: 4, Author: Robot, Body: "/hold cancel", CreatedAt: laterAt, UpdatedAt: laterAt}
	push := func(id int64, actor, sha, at string) github.HeadPush {
		return github.HeadPush{ID: id, Actor: actor, SHA: sha, CreatedAt: at}
	}
	current := map[string]bool{testHead: true}

	tests := []struct {
		name           string
		comments       []github.Comment
		commits        map[string]bool
		head           string
		pushes         []github.HeadPush
		wantKind       string
		wantSuperseded bool
		wantHolds      int
		wantPending    bool
		wantErr        bool
	}{
		{name: "the writer replaced the held revision", comments: []github.Comment{retry}, commits: current, head: testHead,
			pushes: []github.HeadPush{push(1, Robot, testHead, pushAt)}, wantHolds: 1, wantKind: "retry-exhaustion", wantSuperseded: true},
		{name: "the held revision is still in the pull request", comments: []github.Comment{retry}, commits: map[string]bool{testHead: true, stale: true}, head: testHead,
			pushes: []github.HeadPush{push(1, Robot, testHead, pushAt)}, wantHolds: 1, wantKind: "retry-exhaustion"},
		{name: "no force-push is recorded", comments: []github.Comment{retry}, commits: current, head: testHead, wantHolds: 1, wantKind: "unexplained"},
		{name: "someone else force-pushed", comments: []github.Comment{retry}, commits: current, head: testHead,
			pushes: []github.HeadPush{push(1, "alice", testHead, pushAt)}, wantHolds: 1, wantKind: "unexplained"},
		{name: "the force-push predates the hold", comments: []github.Comment{retry}, commits: current, head: testHead,
			pushes: []github.HeadPush{push(1, Robot, testHead, beforeAt)}, wantHolds: 1, wantKind: "unexplained"},
		{name: "someone else force-pushed after the writer", comments: []github.Comment{retry}, commits: current, head: testHead,
			pushes: []github.HeadPush{push(1, Robot, testHead, pushAt), push(2, "alice", testHead, laterAt)}, wantHolds: 1, wantKind: "unexplained"},
		{name: "someone else force-pushed in the same second as the hold", comments: []github.Comment{retry}, commits: current, head: testHead,
			pushes: []github.HeadPush{push(1, "alice", stale, holdAt), push(2, Robot, testHead, pushAt)}, wantHolds: 1, wantKind: "unexplained"},
		{name: "the writer's only force-push is in the same second as the hold", comments: []github.Comment{retry}, commits: current, head: testHead,
			pushes: []github.HeadPush{push(1, Robot, testHead, holdAt)}, wantHolds: 1, wantKind: "unexplained"},
		{name: "a same-second writer push followed by a later writer push", comments: []github.Comment{retry}, commits: current, head: testHead,
			pushes: []github.HeadPush{push(1, Robot, stale, holdAt), push(2, Robot, testHead, pushAt)}, wantHolds: 1, wantKind: "retry-exhaustion", wantSuperseded: true},
		{name: "a force-push by someone else before the hold does not void it", comments: []github.Comment{retry}, commits: current, head: testHead,
			pushes: []github.HeadPush{push(1, "alice", stale, beforeAt), push(2, Robot, testHead, pushAt)}, wantHolds: 1, wantKind: "retry-exhaustion", wantSuperseded: true},
		{name: "the latest force-push is not the current head", comments: []github.Comment{retry}, commits: current, head: testHead,
			pushes: []github.HeadPush{push(1, Robot, strings.Repeat("d", 40), pushAt)}, wantHolds: 1, wantKind: "unexplained"},
		{name: "an edited hold comment is not trusted", comments: []github.Comment{editedRetry}, commits: current, head: testHead,
			pushes: []github.HeadPush{push(1, Robot, testHead, pushAt)}, wantHolds: 1, wantKind: "unexplained"},
		{name: "no head is given", comments: []github.Comment{retry}, commits: current,
			pushes: []github.HeadPush{push(1, Robot, testHead, pushAt)}, wantHolds: 1, wantKind: "unexplained"},
		{name: "a human hold stays a human hold", comments: []github.Comment{{ID: 5, Author: "alice", Body: retry.Body, CreatedAt: holdAt, UpdatedAt: holdAt}}, commits: current, head: testHead,
			pushes: []github.HeadPush{push(1, Robot, testHead, pushAt)}, wantHolds: 1, wantKind: "human"},
		{name: "the writer's cancellation clears a superseded hold", comments: []github.Comment{retry, cancel}, commits: current, head: testHead,
			pushes: []github.HeadPush{push(1, Robot, testHead, pushAt)}, wantPending: true},
		{name: "an invalid force-push time is rejected", comments: []github.Comment{retry}, commits: current, head: testHead,
			pushes: []github.HeadPush{push(1, Robot, testHead, "yesterday")}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			holds, pending, err := ActiveHoldsAfterPushes(test.comments, test.commits, DefaultActors(), test.head, test.pushes)
			if (err != nil) != test.wantErr {
				t.Fatalf("err = %v, wantErr %t", err, test.wantErr)
			}
			if test.wantErr {
				return
			}
			if len(holds) != test.wantHolds || pending != test.wantPending {
				t.Fatalf("holds=%v pending=%t, want %d holds pending=%t", holds, pending, test.wantHolds, test.wantPending)
			}
			if test.wantHolds == 0 {
				return
			}
			if holds[0].Kind != test.wantKind || holds[0].Superseded != test.wantSuperseded {
				t.Fatalf("hold = %+v, want kind %q superseded %t", holds[0], test.wantKind, test.wantSuperseded)
			}
			if test.wantKind == "retry-exhaustion" && holds[0].SHA != stale && !test.commits[holds[0].SHA] {
				t.Fatalf("retry hold lost its revision: %+v", holds[0])
			}
		})
	}
}
