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

package orchestration

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/forge"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
	githublib "github.com/Azure/ARO-HCP/tooling/github"
	"github.com/Azure/ARO-HCP/tooling/github/prow"
)

const maintenanceHead = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const maintenancePrevious = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
const maintenanceTime = "2026-11-05T15:00:00Z"

type actionForge struct {
	*forge.Fake
	snapshots []forge.Snapshot
	reads     int
	failRead  int
	writes    int
	body      string
	writeErr  error
	receipt   int64
}

func (f *actionForge) Snapshot(_ context.Context, _ int, expectedHead string) (forge.Snapshot, error) {
	f.reads++
	if f.failRead == f.reads {
		return forge.Snapshot{}, errors.New("API unavailable")
	}
	snapshot := f.snapshots[min(f.reads-1, len(f.snapshots)-1)]
	if expectedHead != "" && snapshot.Pull.HeadSHA != expectedHead {
		return forge.Snapshot{}, fmt.Errorf("head moved before fake read")
	}
	return snapshot, nil
}
func (f *actionForge) PullRequest(_ context.Context, number int) (forge.PullRequest, error) {
	snapshot := f.snapshots[min(f.reads, len(f.snapshots)-1)]
	if number != snapshot.Pull.Number {
		return forge.PullRequest{}, fmt.Errorf("unknown pull request %d", number)
	}
	// Return the latest snapshot the test staged, not the raw count, so the race assertion sees the moved head.
	return snapshot.Pull, nil
}
func (f *actionForge) PostMaintenanceComment(_ context.Context, _ int, body string) (int64, error) {
	f.writes++
	f.body = body
	return f.receipt, f.writeErr
}

func heldMaintenanceSnapshot() forge.Snapshot {
	pull, snapshot := inventorySnapshot(1, maintenanceHead)
	pull.Title, pull.HeadRef = policy.UpgradeTitle, "upgrade-agentic-workflows-daily"
	pull.Labels = []string{policy.HoldLabel}
	snapshot.Pull = pull
	snapshot.Commits = []string{maintenancePrevious, maintenanceHead}
	snapshot.Comments = []forge.Comment{{ID: 1, Author: policy.MergeBot, Body: "/hold\n\nRevision " + maintenancePrevious + " was retested 3 times: holding\n", CreatedAt: maintenanceTime, UpdatedAt: maintenanceTime}}
	snapshot.HoldEvents = []forge.HoldEvent{{ID: 1, Event: "labeled", Actor: policy.ProwBot, CreatedAt: maintenanceTime}}
	return snapshot
}

func TestMaintenanceFreshAuthorizationRaces(t *testing.T) {
	cases := []struct {
		name       string
		change     func(*forge.Snapshot)
		wantErr    bool
		wantWrites int
	}{
		{"unchanged", func(*forge.Snapshot) {}, false, 1},
		{"unrelated skipped check", func(s *forge.Snapshot) {
			s.Checks = []forge.Check{{Name: "optional", HeadSHA: maintenanceHead, Status: "completed", Conclusion: "skipped"}}
		}, false, 1},
		{"required E2E skipped", func(s *forge.Snapshot) {
			s.Statuses = s.Statuses[:1]
			s.Checks = []forge.Check{{Name: "ci/prow/e2e-parallel", HeadSHA: maintenanceHead, Status: "completed", Conclusion: "skipped"}}
		}, true, 0},
		{"required pipeline skipped", func(s *forge.Snapshot) {
			s.Statuses = s.Statuses[1:]
			s.Checks = []forge.Check{{Name: "ci/pipeline-gate", HeadSHA: maintenanceHead, Status: "completed", Conclusion: "skipped"}}
		}, true, 0},
		{"head moved", func(s *forge.Snapshot) { s.Pull.HeadSHA = maintenancePrevious }, true, 0},
		{"human hold", func(s *forge.Snapshot) {
			s.Comments = append(s.Comments, forge.Comment{ID: 2, Author: "reviewer", Body: "/hold", CreatedAt: maintenanceTime, UpdatedAt: maintenanceTime})
		}, true, 0},
		{"edited hold", func(s *forge.Snapshot) { s.Comments[0].UpdatedAt = "2026-11-06T15:00:00Z" }, true, 0},
		{"CI pending", func(s *forge.Snapshot) { s.Statuses[0].State = "pending" }, true, 0},
		{"CI failure", func(s *forge.Snapshot) { s.Statuses[0].State = "failure" }, true, 0},
		{"wrong check head", func(s *forge.Snapshot) {
			s.Checks = []forge.Check{{Name: "job", HeadSHA: maintenancePrevious, Status: "completed", Conclusion: "success"}}
		}, true, 0},
		{"human label", func(s *forge.Snapshot) { s.HoldEvents[0].Actor = "reviewer" }, true, 0},
		{"scope changed", func(s *forge.Snapshot) {
			s.Pull.Title = "fix(deps): update"
			s.Pull.Labels = append(s.Pull.Labels, policy.DependencyLabel)
		}, true, 0},
		{"closed", func(s *forge.Snapshot) { s.Pull.State = "closed" }, true, 0},
		{"merged", func(s *forge.Snapshot) { s.Pull.Merged = true }, true, 0},
		{"draft", func(s *forge.Snapshot) { s.Pull.Draft = true }, true, 0},
		{"label removed", func(s *forge.Snapshot) { s.Pull.Labels = []string{} }, false, 0},
		{"cancel arrived", func(s *forge.Snapshot) {
			s.Comments = append(s.Comments, forge.Comment{ID: 2, Author: policy.Robot, Body: "/hold cancel", CreatedAt: maintenanceTime, UpdatedAt: maintenanceTime})
		}, false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			first, second := heldMaintenanceSnapshot(), heldMaintenanceSnapshot()
			tc.change(&second)
			remote := &actionForge{Fake: forge.NewFake(), snapshots: []forge.Snapshot{first, second}, receipt: 9}
			result, id, err := New(Deps{Forge: remote}).ExecuteMaintenance(context.Background(), MaintenanceAction{Mode: "release-hold", Repository: "Azure/ARO-HCP", Number: 1, Head: maintenanceHead, Kind: "upgrade"}, remote)
			if (err != nil) != tc.wantErr || remote.writes != tc.wantWrites {
				t.Fatalf("error=%v writes=%d", err, remote.writes)
			}
			if tc.wantWrites == 1 && (remote.body != "/hold cancel" || result.ReleaseStatus != "cancel-requested" || id != 9 || remote.reads != 2) {
				t.Fatalf("unsafe transition: %+v id=%d remote=%+v", result, id, remote)
			}
		})
	}
}

func TestMaintenanceReadAndMutationFailuresAreNeverRetried(t *testing.T) {
	for _, fail := range []int{1, 2, 3, 4} {
		t.Run(string(rune('0'+fail)), func(t *testing.T) {
			remote := &actionForge{Fake: forge.NewFake(), snapshots: []forge.Snapshot{heldMaintenanceSnapshot()}, receipt: 9}
			if fail <= 2 {
				remote.failRead = fail
			} else if fail == 3 {
				remote.writeErr = errors.New("lost response")
			} else {
				remote.receipt = 0
			}
			_, _, err := New(Deps{Forge: remote}).ExecuteMaintenance(context.Background(), MaintenanceAction{Mode: "release-hold", Repository: "Azure/ARO-HCP", Number: 1, Head: maintenanceHead}, remote)
			if err == nil || remote.writes > 1 || (fail <= 2 && remote.writes != 0) {
				t.Fatalf("err=%v writes=%d", err, remote.writes)
			}
		})
	}
}

// TestMaintenanceCancelPendingIsNoOp covers a trusted cancellation already in
// flight: every write mode returns success without posting again.
func TestMaintenanceCancelPendingIsNoOp(t *testing.T) {
	for _, mode := range []string{"release-hold", "release-regenerated", "recover-retry"} {
		for _, variant := range []string{"green CI", "spent retry"} {
			t.Run(mode+"/"+variant, func(t *testing.T) {
				s := heldMaintenanceSnapshot()
				s.Comments = append(s.Comments, forge.Comment{ID: 2, Author: policy.Robot, Body: "/hold cancel", CreatedAt: maintenanceTime, UpdatedAt: maintenanceTime})
				if variant == "spent retry" {
					s.Statuses[0].State = "failure"
					s.Statuses[0].TargetURL = "https://prow.ci.openshift.org/view/gs/test/failure"
					s.Comments = append(s.Comments, forge.Comment{ID: 3, Author: policy.Robot, Body: "<!-- " + policy.RecoveryMarker + maintenanceHead + " -->", CreatedAt: maintenanceTime, UpdatedAt: maintenanceTime})
				}
				remote := &actionForge{Fake: forge.NewFake(), snapshots: []forge.Snapshot{s}, receipt: 9}
				action := MaintenanceAction{Mode: mode, Repository: "Azure/ARO-HCP", Number: 1, Head: maintenanceHead, Kind: "upgrade", Evidence: "transient infrastructure failure"}
				_, id, err := New(Deps{Forge: remote}).ExecuteMaintenance(t.Context(), action, remote)
				if err != nil || id != 0 || remote.writes != 0 {
					t.Fatalf("err=%v id=%d writes=%d", err, id, remote.writes)
				}
			})
		}
	}
}

// TestDirectDependencyRecovery exercises the privileged path without a legacy dependency label.
func TestDirectDependencyRecovery(t *testing.T) {
	const failure = "https://prow.ci.openshift.org/view/gs/test/failure"
	const evidence = "Transient infrastructure failure matched comparison " + failure + " and https://github.com/Azure/ARO-HCP/actions/runs/42"
	for _, ecosystem := range []string{"go", "npm", "docker"} {
		t.Run(ecosystem, func(t *testing.T) {
			s := heldMaintenanceSnapshot()
			s.Pull.Title = "chore(deps): update example"
			s.Pull.HeadRef = "depctl-" + ecosystem + "-example"
			s.Pull.Body = "<!-- depctl-" + ecosystem + ": example -->"
			s.Statuses[0].State, s.Statuses[0].TargetURL = "failure", failure
			action := MaintenanceAction{Mode: "recover-retry", Kind: "non-compiler", Repository: "Azure/ARO-HCP", Number: 1, Head: maintenanceHead, Evidence: evidence}
			unheld := s
			unheld.Pull.Labels = nil
			unheld.Comments = nil
			unheld.HoldEvents = nil
			pending := s
			pending.Comments = append(pending.Comments, forge.Comment{ID: 2, Author: policy.Robot, Body: "/hold cancel", CreatedAt: maintenanceTime, UpdatedAt: maintenanceTime})
			refused := &actionForge{Fake: forge.NewFake(), snapshots: []forge.Snapshot{pending}, receipt: 9}
			if _, pendingID, err := New(Deps{Forge: refused}).ExecuteMaintenance(t.Context(), action, refused); err != nil || pendingID != 0 || refused.body != "" {
				t.Fatalf("cancellation pending must not error or write: id=%d err=%v body=%q", pendingID, err, refused.body)
			}
			completed := unheld
			completed.Comments = pending.Comments
			ok := &actionForge{Fake: forge.NewFake(), snapshots: []forge.Snapshot{completed}, receipt: 9}
			_, completedID, err := New(Deps{Forge: ok}).ExecuteMaintenance(t.Context(), action, ok)
			if err != nil || completedID != 9 || strings.TrimSpace(ok.body) == "" {
				t.Fatalf("completed cancellation must allow retest: id=%d err=%v body=%q", completedID, err, ok.body)
			}
			for _, tc := range []struct {
				name   string
				change func(*forge.Snapshot)
			}{
				{"eligible", nil},
				{"cancellation pending", func(p *forge.Snapshot) { *p = s }},
				{"new unheld commit", func(p *forge.Snapshot) { *p = unheld; p.Comments = s.Comments }},
				{"green", func(p *forge.Snapshot) {
					p.Statuses = append(p.Statuses[:0:0], p.Statuses...)
					p.Statuses[0].State = "success"
				}},
				{"hold added", func(p *forge.Snapshot) { *p = s }},
				{"human hold", func(p *forge.Snapshot) {
					p.Comments = []forge.Comment{{ID: 1, Author: "human", Body: "/hold", CreatedAt: maintenanceTime, UpdatedAt: maintenanceTime}}
				}},
				{"untrusted", func(p *forge.Snapshot) { p.Pull.Labels = []string{"needs-ok-to-test"} }},
				{"missing marker", func(p *forge.Snapshot) { p.Pull.Body = "" }},
				{"pending", func(p *forge.Snapshot) {
					p.Statuses = append(p.Statuses[:0:0], p.Statuses...)
					p.Statuses[0].State = "pending"
				}},
				{"spent", func(p *forge.Snapshot) {
					p.Comments = []forge.Comment{{ID: 2, Author: policy.Robot, Body: "<!-- " + policy.RecoveryMarker + maintenanceHead + " -->", CreatedAt: maintenanceTime, UpdatedAt: maintenanceTime}}
				}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					fresh := unheld
					if tc.change != nil {
						tc.change(&fresh)
					}
					remote := &actionForge{Fake: forge.NewFake(), snapshots: []forge.Snapshot{unheld, fresh}, receipt: 9}
					_, id, err := New(Deps{Forge: remote}).ExecuteMaintenance(t.Context(), action, remote)
					if tc.change != nil {
						if (tc.name == "green" || tc.name == "spent") && (err != nil || id != 0) {
							t.Fatalf("stale retry: id=%d err=%v", id, err)
						}
						if remote.body != "" {
							t.Fatalf("unexpected command %q", remote.body)
						}
						return
					}
					expected := "<!-- " + policy.RecoveryMarker + maintenanceHead + " -->\n" + evidence + "\n\n/retest-required"
					if err != nil || remote.body != expected {
						t.Fatalf("unheld recovery: %v, body=%q", err, remote.body)
					}
				})
			}
			remote := &actionForge{Fake: forge.NewFake(), snapshots: []forge.Snapshot{s}, receipt: 9}
			engine := New(Deps{Forge: remote})
			_, _, directErr := engine.ExecuteMaintenance(t.Context(), action, remote)
			if directErr != nil || !strings.HasSuffix(remote.body, "\n/hold cancel\n/retest-required") {
				t.Fatalf("direct recovery: %v, body=%q", directErr, remote.body)
			}
			s.Comments = append(s.Comments, forge.Comment{ID: 2, Author: policy.Robot, Body: remote.body, CreatedAt: maintenanceTime, UpdatedAt: maintenanceTime})
			decision, err := policy.Assess(action.Repository, 1, maintenanceHead, s)
			if err != nil || decision.CanRecoverRetry || !strings.Contains(strings.Join(decision.RetryBlockers, " "), "consumed") {
				t.Fatalf("expected consumed budget: %v, %v", err, decision.RetryBlockers)
			}
		})
	}
}

func TestMaintenanceRetryBudgetAndFixedCommands(t *testing.T) {
	failure := "https://prow.ci.openshift.org/view/gs/test/failure"
	evidence := "Transient infrastructure failure matched comparison " + failure + " and https://github.com/Azure/ARO-HCP/actions/runs/42"
	for _, mode := range []string{"recover-retry", "verify-upgrade", "assess"} {
		s := heldMaintenanceSnapshot()
		s.Statuses[0].State = "failure"
		s.Statuses[0].TargetURL = failure
		remote := &actionForge{Fake: forge.NewFake(), snapshots: []forge.Snapshot{s}, receipt: 9}
		_, _, err := New(Deps{Forge: remote}).ExecuteMaintenance(context.Background(), MaintenanceAction{Mode: mode, Repository: "Azure/ARO-HCP", Number: 1, Head: maintenanceHead, Evidence: evidence}, remote)
		if err != nil {
			t.Fatal(err)
		}
		if mode != "recover-retry" {
			if remote.writes != 0 {
				t.Fatal("read-only action wrote")
			}
			continue
		}
		expected := "<!-- " + policy.RecoveryMarker + maintenanceHead + " -->\n" + evidence + "\n\n/hold cancel\n/retest-required"
		if remote.body != expected {
			t.Fatalf("body=%q", remote.body)
		}
	}
	for _, mutation := range []string{"budget", "pending", "unknown", "no URL", "human", "missing comparison", "command", "marker", "short"} {
		t.Run(mutation, func(t *testing.T) {
			first, second := heldMaintenanceSnapshot(), heldMaintenanceSnapshot()
			for _, s := range []*forge.Snapshot{&first, &second} {
				s.Statuses[0].State = "failure"
				s.Statuses[0].TargetURL = failure
			}
			text := evidence
			switch mutation {
			case "budget":
				second.Comments = append(second.Comments, forge.Comment{ID: 2, Author: policy.Robot, Body: "<!-- " + policy.RecoveryMarker + maintenanceHead + " -->", CreatedAt: maintenanceTime})
			case "pending":
				second.Statuses[0].State = "pending"
			case "unknown":
				second.Statuses[0].State = "mystery"
			case "no URL":
				second.Statuses[0].TargetURL = ""
			case "human":
				second.Comments[0].Author = "human"
			case "missing comparison":
				text = "Transient failure identified at " + failure
			case "command":
				text += "\n /retest"
			case "marker":
				text += policy.RecoveryMarker
			case "short":
				text = "short"
			}
			remote := &actionForge{Fake: forge.NewFake(), snapshots: []forge.Snapshot{first, second}, receipt: 9}
			_, _, err := New(Deps{Forge: remote}).ExecuteMaintenance(context.Background(), MaintenanceAction{Mode: "recover-retry", Repository: "Azure/ARO-HCP", Number: 1, Head: maintenanceHead, Evidence: text}, remote)
			if err == nil || remote.writes != 0 {
				t.Fatalf("err=%v writes=%d", err, remote.writes)
			}
		})
	}
}

func TestMaintenanceInvalidTargetsNeverRead(t *testing.T) {
	for _, change := range []func(*MaintenanceAction){func(a *MaintenanceAction) { a.Repository = "../repo" }, func(a *MaintenanceAction) { a.Number = 0 }, func(a *MaintenanceAction) { a.Head = "short" }, func(a *MaintenanceAction) { a.Kind = "images" }, func(a *MaintenanceAction) { a.Mode = "shell" }} {
		remote := &actionForge{Fake: forge.NewFake()}
		a := MaintenanceAction{Mode: "assess", Repository: "Azure/ARO-HCP", Number: 1, Head: maintenanceHead}
		change(&a)
		if _, _, err := New(Deps{Forge: remote}).ExecuteMaintenance(context.Background(), a, remote); err == nil || remote.reads != 0 {
			t.Fatalf("action=%+v reads=%d err=%v", a, remote.reads, err)
		}
	}
}

func TestScopedInventoryFiltersBeforeSnapshot(t *testing.T) {
	fake := forge.NewFake()
	pull, snapshot := inventorySnapshot(1, maintenanceHead)
	fake.Seed(pull, snapshot)
	fake.FailOn("snapshot")
	result, err := New(Deps{Forge: fake}).MaintenanceInventory(context.Background(), "Azure/ARO-HCP", "upgrade")
	if err != nil || len(result) != 0 {
		t.Fatalf("result=%v err=%v", result, err)
	}
}

func TestScopedInventoryRechecksSnapshotKind(t *testing.T) {
	fake := forge.NewFake()
	pull, snapshot := inventorySnapshot(1, maintenanceHead)
	fake.Seed(pull, snapshot)
	snapshot.Pull.Title = policy.UpgradeTitle
	snapshot.Pull.HeadRef = "upgrade-agentic-workflows-daily"
	remote := &actionForge{Fake: fake, snapshots: []forge.Snapshot{snapshot}}
	if _, err := New(Deps{Forge: remote}).MaintenanceInventory(context.Background(), "Azure/ARO-HCP", "non-compiler"); err == nil {
		t.Fatal("scope race accepted")
	}
}

func TestUnknownMarkerAuthorDoesNotConsumeBudget(t *testing.T) {
	s := heldMaintenanceSnapshot()
	s.Statuses[0].State = "failure"
	s.Statuses[0].TargetURL = "https://prow.ci.openshift.org/failure"
	s.Comments = append(s.Comments, forge.Comment{ID: 2, Author: "human", Body: "<!-- " + policy.RecoveryMarker + maintenanceHead + " -->", CreatedAt: maintenanceTime})
	d, err := policy.Assess("Azure/ARO-HCP", 1, maintenanceHead, s)
	if err != nil || !d.CanRecoverRetry {
		t.Fatalf("err=%v blockers=%v", err, d.RetryBlockers)
	}
	if strings.Contains(strings.Join(d.RetryBlockers, " "), "consumed") {
		t.Fatal("untrusted budget marker accepted")
	}
}

// fakeHoldReleaser records guarded release requests.
type fakeHoldReleaser struct {
	requests  []prow.HoldRequest
	err       error
	commentID int64
	detail    string
}

// ReleaseHold records the request and returns the configured receipt.
func (f *fakeHoldReleaser) ReleaseHold(_ context.Context, request prow.HoldRequest) (prow.Result, error) {
	f.requests = append(f.requests, request)
	if f.err != nil {
		return prow.Result{}, f.err
	}
	return prow.Result{Receipt: githublib.Receipt{CommentID: f.commentID}, Detail: f.detail}, nil
}

// TestMaintenanceReleaseUsesSharedGuard covers the delegated release action.
func TestMaintenanceReleaseUsesSharedGuard(t *testing.T) {
	remote := &actionForge{Fake: forge.NewFake(), snapshots: []forge.Snapshot{heldMaintenanceSnapshot()}, receipt: 9}
	releaser := &fakeHoldReleaser{commentID: 11}
	result, id, err := New(Deps{Forge: remote, HoldReleaser: releaser}).ExecuteMaintenance(context.Background(), MaintenanceAction{Mode: "release-hold", Repository: "Azure/ARO-HCP", Number: 1, Head: maintenanceHead, Kind: "upgrade"}, remote)
	if err != nil || remote.writes != 0 || len(releaser.requests) != 1 {
		t.Fatalf("err=%v writes=%d requests=%d", err, remote.writes, len(releaser.requests))
	}
	if id != 11 || result.ReleaseStatus != "cancel-requested" || result.CanReleaseHold || remote.reads != 2 {
		t.Fatalf("unsafe transition: %+v id=%d remote=%+v", result, id, remote)
	}
	if releaser.requests[0].Number != 1 || releaser.requests[0].ExpectedHead != maintenanceHead {
		t.Fatalf("request = %+v", releaser.requests[0])
	}
}

// TestMaintenanceReleaseNoActionDoesNotClaimCancellation covers a vanished hold.
func TestMaintenanceReleaseNoActionReportsGuardDisposition(t *testing.T) {
	tests := []struct {
		detail   string
		want     string
		wantHeld bool
	}{
		{detail: "hold label is absent", want: policy.ReleaseNotHeld, wantHeld: false},
		{detail: "hold cancellation is already pending", want: policy.ReleaseCancelPend, wantHeld: true},
	}
	for _, test := range tests {
		remote := &actionForge{Fake: forge.NewFake(), snapshots: []forge.Snapshot{heldMaintenanceSnapshot()}}
		releaser := &fakeHoldReleaser{detail: test.detail}
		result, id, err := New(Deps{Forge: remote, HoldReleaser: releaser}).ExecuteMaintenance(context.Background(), MaintenanceAction{Mode: "release-hold", Repository: "Azure/ARO-HCP", Number: 1, Head: maintenanceHead, Kind: "upgrade"}, remote)
		if err != nil || id != 0 || result.CanReleaseHold || result.ReleaseStatus != test.want || result.Held != test.wantHeld {
			t.Fatalf("detail=%q result=%+v id=%d err=%v", test.detail, result, id, err)
		}
		if !test.wantHeld && len(result.ActiveHolds) != 0 {
			t.Fatalf("absent hold left active holds: %+v", result.ActiveHolds)
		}
	}
}

type stubDispatcher struct {
	results  []prow.Result
	err      error
	requests []prow.PipelineDispatchRequest
}

func (d *stubDispatcher) PipelineDispatch(_ context.Context, request prow.PipelineDispatchRequest) (prow.Result, error) {
	d.requests = append(d.requests, request)
	if d.err != nil {
		return prow.Result{}, d.err
	}
	if len(d.results) == 0 {
		return prow.Result{Receipt: githublib.Receipt{Number: request.Number, RequestedHead: request.ExpectedHead, ObservedHead: request.ExpectedHead, Author: "automation[bot]", CommentID: 9, Outcome: "requested"}}, nil
	}
	result := d.results[0]
	d.results = d.results[1:]
	return result, nil
}

func pendingDependencySnapshot() forge.Snapshot {
	pull, snapshot := inventorySnapshot(8529, maintenanceHead)
	pull.Title, pull.Labels = "fix(deps): glob to 14.0.9", []string{policy.DependencyLabel}
	snapshot.Pull = pull
	snapshot.Commits = []string{maintenanceHead}
	snapshot.Comments = []forge.Comment{{ID: 1, Author: policy.MergeBot, Body: "Scheduling tests matching the `pipeline_run_if_changed` or not excluded by `pipeline_skip_if_only_changed` parameters:\n/test e2e-parallel\n", CreatedAt: maintenanceTime, UpdatedAt: maintenanceTime}}
	snapshot.Statuses = []forge.Status{
		{ID: 1, Context: "ci/pipeline-gate", State: "success", CreatedAt: maintenanceTime},
		{ID: 2, Context: "ci/prow/e2e-parallel", State: "pending", CreatedAt: maintenanceTime},
		{ID: 3, Context: "ci/prow/e2e-parallel-inplace-upgrade", State: "pending", CreatedAt: maintenanceTime},
	}
	return snapshot
}

func TestPipelineDispatchOwnedScopeAndFreshReads(t *testing.T) {
	first, second := pendingDependencySnapshot(), pendingDependencySnapshot()
	remote := &actionForge{Fake: forge.NewFake(), snapshots: []forge.Snapshot{first, second}}
	dispatcher := &stubDispatcher{}
	results, err := New(Deps{Forge: remote}).ExecutePipelineDispatch(context.Background(), MaintenanceDispatchAction{Repository: "Azure/ARO-HCP", Kind: "dependency", Number: 8529, Head: maintenanceHead}, dispatcher)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Outcome != "requested" || len(dispatcher.requests) != 1 {
		t.Fatalf("results=%+v requests=%+v", results, dispatcher.requests)
	}
	if dispatcher.requests[0].ExpectedHead != maintenanceHead || dispatcher.requests[0].Number != 8529 {
		t.Fatalf("request=%+v", dispatcher.requests[0])
	}
	if remote.reads != 2 {
		t.Fatalf("dispatch read count=%d", remote.reads)
	}
}

func TestPipelineDispatchBulkFiltersScopeAndContinuesAfterFailure(t *testing.T) {
	remote := forge.NewFake()
	first, second := pendingDependencySnapshot(), pendingDependencySnapshot()
	first.Pull.Number, second.Pull.Number = 1, 2
	remote.Seed(second.Pull, second)
	remote.Seed(first.Pull, first)
	tool, toolSnapshot := inventorySnapshot(3, maintenanceHead)
	remote.Seed(tool, toolSnapshot)
	human := pendingDependencySnapshot()
	human.Pull.Number, human.Pull.Author = 4, "human"
	remote.Seed(human.Pull, human)
	unrelated := pendingDependencySnapshot()
	unrelated.Pull.Number, unrelated.Pull.Title, unrelated.Pull.Labels = 5, "Automated - Update component image digests", []string{"image-updater"}
	remote.Seed(unrelated.Pull, unrelated)
	remote.FailOn("snapshot")
	dispatcher := &stubDispatcher{}

	results, err := New(Deps{Forge: remote}).ExecutePipelineDispatch(context.Background(), MaintenanceDispatchAction{
		Repository: "Azure/ARO-HCP", Kind: "dependency",
	}, dispatcher)
	var batch BatchError
	if !errors.As(err, &batch) || len(batch.Failures) != 1 || !strings.Contains(batch.Failures[0], "#1:") {
		t.Fatalf("batch error = %v, failures=%v", err, batch.Failures)
	}
	if len(results) != 2 || results[0].PullRequest != 1 || results[0].Outcome != "indeterminate" ||
		results[1].PullRequest != 2 || results[1].Outcome != "requested" || results[1].CommentID != 9 {
		t.Fatalf("partial results = %+v", results)
	}
	if len(dispatcher.requests) != 1 || dispatcher.requests[0].Number != 2 || dispatcher.requests[0].ExpectedHead != maintenanceHead {
		t.Fatalf("dispatch requests = %+v", dispatcher.requests)
	}
}

func TestPipelineDispatchRefusesOtherHeadBeforeWrite(t *testing.T) {
	moved := pendingDependencySnapshot()
	moved.Pull.HeadSHA = maintenancePrevious
	moved.Commits = []string{maintenancePrevious}
	tests := []struct {
		name      string
		snapshots []forge.Snapshot
		failRead  int
		wantErr   bool
	}{
		{name: "head moves before first read", snapshots: []forge.Snapshot{moved}},
		{name: "head moves before final read", snapshots: []forge.Snapshot{pendingDependencySnapshot(), moved}},
		{name: "first read API failure", snapshots: []forge.Snapshot{pendingDependencySnapshot()}, failRead: 1, wantErr: true},
		{name: "final read API failure", snapshots: []forge.Snapshot{pendingDependencySnapshot()}, failRead: 2, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			remote := &actionForge{Fake: forge.NewFake(), snapshots: test.snapshots, failRead: test.failRead}
			dispatcher := &stubDispatcher{}
			results, err := New(Deps{Forge: remote}).ExecutePipelineDispatch(context.Background(), MaintenanceDispatchAction{Repository: "Azure/ARO-HCP", Kind: "dependency", Number: 8529, Head: maintenanceHead}, dispatcher)
			outcome := "refused"
			if test.wantErr {
				outcome = "indeterminate"
			}
			if (err != nil) != test.wantErr || len(results) != 1 || results[0].Outcome != outcome || len(dispatcher.requests) != 0 {
				t.Fatalf("results=%+v err=%v requests=%+v", results, err, dispatcher.requests)
			}
		})
	}
}

func TestPipelineDispatchSeparatesRefusalFromOperationalFailure(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		outcome string
	}{
		{name: "hold or readiness refusal", err: fmt.Errorf("active hold: %w", prow.ErrNotEligible), outcome: "refused"},
		{name: "publication failure", err: errors.New("comment publication failed"), outcome: "indeterminate"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			remote := &actionForge{Fake: forge.NewFake(), snapshots: []forge.Snapshot{pendingDependencySnapshot(), pendingDependencySnapshot()}}
			dispatcher := &stubDispatcher{err: test.err}
			results, err := New(Deps{Forge: remote}).ExecutePipelineDispatch(context.Background(), MaintenanceDispatchAction{Repository: "Azure/ARO-HCP", Kind: "dependency", Number: 8529, Head: maintenanceHead}, dispatcher)
			if len(results) != 1 || results[0].Outcome != test.outcome {
				t.Fatalf("results=%+v err=%v", results, err)
			}
			if (err != nil) != (test.outcome == "indeterminate") {
				t.Fatalf("unexpected batch error: %v", err)
			}
		})
	}
}
