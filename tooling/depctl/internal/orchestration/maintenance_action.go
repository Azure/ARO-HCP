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
	"slices"
	"sort"
	"strings"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/forge"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/model"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
	"github.com/Azure/ARO-HCP/tooling/github/prow"
)

// MaintenanceCommenter is the sole write capability used by hold maintenance.
type MaintenanceCommenter interface {
	PostMaintenanceComment(context.Context, int, string) (int64, error)
}

// MaintenanceAction binds authorization to an explicit current head and scope.
type MaintenanceAction struct {
	Mode         string
	Repository   string
	Number       int
	Head         string
	Kind         string
	Evidence     string
	PreviousHead string
	Git          GitRunner
}

// ExecuteMaintenance refreshes complete trusted evidence twice before a write.
// All command text is fixed here; caller evidence can never inject commands.
func (e *Engine) ExecuteMaintenance(ctx context.Context, action MaintenanceAction, writer MaintenanceCommenter) (model.MaintenanceDecision, int64, error) {
	var decision model.MaintenanceDecision
	if err := policy.ValidateMaintenanceTarget(action.Repository, action.Number, action.Head); err != nil {
		return decision, 0, err
	}
	kinds, err := policy.MaintenanceKinds(action.Kind)
	if err != nil {
		return decision, 0, err
	}
	reads := 2
	switch action.Mode {
	case "assess", "verify-upgrade":
		reads = 1
	case "release-hold", "recover-retry", "release-regenerated":
	default:
		return decision, 0, errors.New("unsupported maintenance action")
	}
	if e.deps.Forge == nil {
		return decision, 0, ErrNoForge
	}
	body := ""
	releaseWithGuard := false
	for range reads {
		snapshot, err := e.deps.Forge.Snapshot(ctx, action.Number, action.Head)
		if err != nil {
			return decision, 0, err
		}
		previouslyHeld := decision.Held
		decision, err = policy.Assess(action.Repository, action.Number, action.Head, snapshot)
		if err != nil {
			return decision, 0, err
		}
		if action.Kind != "" && !slices.Contains(kinds, decision.Kind) {
			return decision, 0, errors.New("pull request kind does not match requested scope")
		}
		if action.Mode == "assess" {
			return decision, 0, nil
		}
		if action.Mode == "verify-upgrade" {
			if len(decision.RefreshBlockers) > 0 {
				return decision, 0, errors.New(strings.Join(decision.RefreshBlockers, "; "))
			}
			return decision, 0, nil
		}
		if action.Mode == "release-hold" && (!decision.Held || decision.ReleaseStatus == policy.ReleaseCancelPend) {
			// Nothing to do: hold cleared or cancellation in flight.
			return decision, 0, nil
		}
		if action.Mode != "release-hold" && !decision.Held && decision.ReleaseStatus == policy.ReleaseCancelPend {
			// Cancellation in flight.
			return decision, 0, nil
		}
		switch action.Mode {
		case "release-hold":
			if len(decision.ReleaseBlockers) > 0 {
				return decision, 0, errors.New(strings.Join(decision.ReleaseBlockers, "; "))
			}
			if e.deps.HoldReleaser != nil {
				releaseWithGuard = true
				continue
			}
			body = "/hold cancel"
		case "recover-retry":
			if body != "" && previouslyHeld != decision.Held || !decision.Held && !decision.CanRecoverRetry {
				return decision, 0, nil
			}
			if len(decision.RetryBlockers) > 0 {
				return decision, 0, errors.New(strings.Join(decision.RetryBlockers, "; "))
			}
			if err := policy.RecoveryEvidence(action.Evidence, decision); err != nil {
				return decision, 0, err
			}
			if !decision.CanRecoverRetry {
				return decision, 0, nil
			}
			body = decision.RecoveryMarker + "\n" + action.Evidence + "\n\n"
			if decision.Held {
				body += "/hold cancel\n"
			}
			body += "/retest-required"
		case "release-regenerated":
			if len(decision.RefreshBlockers) > 0 {
				return decision, 0, errors.New(strings.Join(decision.RefreshBlockers, "; "))
			}
			if err := policy.ValidateMaintenanceTarget(action.Repository, action.Number, action.PreviousHead); err != nil {
				return decision, 0, err
			}
			for _, hold := range decision.ActiveHolds {
				if hold.SHA == action.Head {
					return decision, 0, errors.New("regeneration must produce a genuinely new head")
				}
			}
			run := action.Git
			if run == nil {
				run = RunGit
			}
			if err := ValidateRegeneration(ctx, action.PreviousHead, action.Head, snapshot.Pull.BaseRef, run); err != nil {
				return decision, 0, err
			}
			body = fmt.Sprintf("Validated compiler regeneration from %s to %s.\n\n/hold cancel", action.PreviousHead, action.Head)
		}
	}
	if releaseWithGuard {
		result, err := e.deps.HoldReleaser.ReleaseHold(ctx, prow.HoldRequest{
			Number:       action.Number,
			ExpectedHead: action.Head,
			Reason:       "maintenance release-hold: required CI is green and the hold is a proven retry hold",
		})
		if err != nil {
			return decision, 0, err
		}
		if result.Receipt.CommentID <= 0 {
			decision.CanReleaseHold = false
			switch {
			case strings.Contains(result.Detail, "already pending"):
				decision.ReleaseStatus = policy.ReleaseCancelPend
			case strings.Contains(result.Detail, "hold label is absent"):
				decision.ReleaseStatus = policy.ReleaseNotHeld
				decision.Held = false
				decision.ActiveHolds = nil
				decision.CanRecoverRetry = false
			default:
				decision.ReleaseStatus = policy.ReleaseBlocked
				decision.ReleaseBlockers = append(decision.ReleaseBlockers, "hold guard: "+result.Detail)
			}
			decision.AllowedActions = policy.AllowedActions(decision)
			decision.Action, decision.ActionReason = policy.DecideAction(decision)
			return decision, 0, nil
		}
		decision.ReleaseStatus = "cancel-requested"
		decision.CanReleaseHold = false
		return decision, result.Receipt.CommentID, nil
	}
	if writer == nil {
		return decision, 0, errors.New("maintenance comment writer is unavailable")
	}
	id, err := writer.PostMaintenanceComment(ctx, action.Number, body)
	if err != nil {
		return decision, 0, err
	}
	if id <= 0 {
		return decision, 0, errors.New("maintenance comment response is incomplete; inspect the PR before retrying")
	}
	if decision.Held {
		decision.ReleaseStatus = "cancel-requested"
	}
	decision.CanRecoverRetry = false
	decision.CanReleaseHold = false
	return decision, id, nil
}

// SnapshotEvidence is the native consumer's shared hold and CI policy result.
type SnapshotEvidence struct {
	ActiveHolds         []model.ActiveHold
	CancellationPending bool
	TrustedHoldLabel    bool
	CI                  model.CIEvidence
}

// EvaluateSnapshotEvidence evaluates the same policy used for remote snapshots.
func EvaluateSnapshotEvidence(snapshot forge.Snapshot, head string) (SnapshotEvidence, error) {
	var result SnapshotEvidence
	if err := policy.ValidateMaintenanceTarget("owner/repo", 1, head); err != nil {
		return result, err
	}
	commits := map[string]bool{}
	for _, sha := range snapshot.Commits {
		if err := policy.ValidateMaintenanceTarget("owner/repo", 1, sha); err != nil {
			return result, err
		}
		commits[sha] = true
	}
	var err error
	result.ActiveHolds, result.CancellationPending, err = policy.ActiveHolds(snapshot.Comments, commits)
	if err != nil {
		return result, err
	}
	result.TrustedHoldLabel, err = policy.TrustedHoldLabel(snapshot.HoldEvents)
	if err != nil {
		return result, err
	}
	result.CI, err = policy.CIEvidence(snapshot.Statuses, snapshot.Checks, head)
	return result, err
}

// PipelineDispatcher is the sole write capability used for fixed second-stage
// dispatch requests. Implementations own the slash-command text.
type PipelineDispatcher interface {
	PipelineDispatch(context.Context, prow.PipelineDispatchRequest) (prow.Result, error)
}

// MaintenanceDispatchAction binds authorization to an explicit head and scope.
type MaintenanceDispatchAction struct {
	Repository string
	Number     int
	Head       string
	Kind       string
	Reason     string
}

// DispatchResult is the per-target outcome of one pipeline-dispatch pass.
type DispatchResult struct {
	PullRequest int    `json:"pull_request"`
	Head        string `json:"head"`
	Kind        string `json:"kind,omitempty"`
	Outcome     string `json:"outcome"`
	Detail      string `json:"detail,omitempty"`
	CommentID   int64  `json:"comment_id,omitempty"`
}

// ExecutePipelineDispatch refreshes trusted evidence around the guard and, for one owned
// proposal, requests the fixed second-stage handoff when it is pending. A blank
// Number dispatches every open proposal in the requested kind scope at most once
// per head. Ineligible proposals are reported, never forced.
func (e *Engine) ExecutePipelineDispatch(ctx context.Context, action MaintenanceDispatchAction, dispatcher PipelineDispatcher) ([]DispatchResult, error) {
	if err := policy.ValidateMaintenanceTarget(action.Repository, 1, strings.Repeat("0", 40)); err != nil {
		return nil, err
	}
	if action.Number != 0 && action.Head == "" {
		return nil, errors.New("--head is required with --number")
	}
	kinds, err := policy.MaintenanceKinds(action.Kind)
	if err != nil {
		return nil, err
	}
	if dispatcher == nil {
		dispatcher = e.deps.PipelineDispatcher
	}
	if dispatcher == nil {
		return nil, errors.New("pipeline dispatch capability is not available")
	}
	if e.deps.Forge == nil {
		return nil, ErrNoForge
	}
	reason := action.Reason
	if reason == "" {
		reason = "the trusted scheduling controller selected second-stage jobs for this head and no current-head second-stage run started"
	}
	if len(reason) < 20 || len(reason) > 4000 || strings.TrimSpace(reason) != reason || strings.ContainsAny(reason, "\r\n") {
		return nil, errors.New("dispatch reason must be 20-4000 single-line printable characters")
	}
	var targets []struct {
		number int
		head   string
		kind   string
	}
	if action.Number < 0 {
		return nil, errors.New("pull request number must be positive")
	}
	if action.Number == 0 {
		pulls, err := e.deps.Forge.OpenPullRequests(ctx, policy.Robot)
		if err != nil {
			return nil, err
		}
		for _, pull := range pulls {
			kind, err := policy.OwnedKind(policy.PullRequest{
				Number: pull.Number, Author: pull.Author, State: pull.State, Draft: pull.Draft,
				Base: pull.BaseRef, HeadRef: pull.HeadRef, Title: pull.Title, Body: pull.Body,
				Labels: pull.Labels, HeadRepo: pull.HeadRepo, BaseRepo: pull.BaseRepo,
			}, action.Repository)
			if err != nil {
				continue
			}
			if kind == "" || !slices.Contains(kinds, kind) {
				continue
			}
			targets = append(targets, struct {
				number int
				head   string
				kind   string
			}{pull.Number, pull.HeadSHA, kind})
		}
	} else {
		if err := policy.ValidateMaintenanceTarget(action.Repository, action.Number, action.Head); err != nil {
			return nil, err
		}
		targets = []struct {
			number int
			head   string
			kind   string
		}{{action.Number, action.Head, ""}}
	}
	sort.Slice(targets, func(left, right int) bool { return targets[left].number < targets[right].number })
	results := make([]DispatchResult, 0, len(targets))
	var failures []string
	for _, item := range targets {
		result, err := e.dispatchOne(ctx, action.Repository, item.number, item.head, kinds, item.kind, reason, dispatcher)
		results = append(results, result)
		if err != nil {
			failures = append(failures, fmt.Sprintf("#%d: %v", item.number, err))
		}
	}
	if len(failures) > 0 {
		return results, BatchError{Failures: failures}
	}
	return results, nil
}

// BatchError reports that one or more per-target dispatch attempts could not read fresh evidence.
// Every completed target keeps its partial result.
type BatchError struct{ Failures []string }

// Error renders every per-target failure in one line.
func (e BatchError) Error() string {
	return "pipeline dispatch failed for " + strings.Join(e.Failures, "; ")
}

// dispatchOne rechecks ownership, scope and head immediately before the guard call.
func (e *Engine) dispatchOne(ctx context.Context, repository string, number int, expectedHead string, kinds []string, knownKind string, reason string, dispatcher PipelineDispatcher) (DispatchResult, error) {
	snapshot, err := e.deps.Forge.Snapshot(ctx, number, expectedHead)
	if err != nil {
		fresh, freshErr := e.deps.Forge.PullRequest(ctx, number)
		if freshErr == nil && fresh.HeadSHA != expectedHead {
			return DispatchResult{PullRequest: number, Head: expectedHead, Outcome: "refused", Detail: "current head changed before the guard read"}, nil
		}
		return DispatchResult{PullRequest: number, Head: expectedHead, Outcome: "indeterminate", Detail: err.Error()}, fmt.Errorf("pull request #%d evidence read failed: %w", number, err)
	}
	decision, err := policy.Assess(repository, number, expectedHead, snapshot)
	if err != nil {
		return DispatchResult{PullRequest: number, Head: expectedHead, Outcome: "indeterminate", Detail: err.Error()}, fmt.Errorf("pull request #%d evidence classification failed: %w", number, err)
	}
	if knownKind != "" && decision.Kind != knownKind {
		return DispatchResult{PullRequest: number, Head: expectedHead, Outcome: "refused", Detail: "pull request ownership changed before the guard read"}, nil
	}
	kind := decision.Kind
	if kind == "" || !slices.Contains(kinds, kind) {
		return DispatchResult{PullRequest: number, Head: expectedHead, Outcome: "refused", Detail: "pull request is not in the requested scope"}, nil
	}
	if decision.State != "open" || decision.Merged || decision.Draft {
		return DispatchResult{PullRequest: number, Head: expectedHead, Kind: kind, Outcome: "refused", Detail: "pull request is not open, ready and unmerged"}, nil
	}
	fresh, err := e.deps.Forge.Snapshot(ctx, number, expectedHead)
	if err != nil {
		current, currentErr := e.deps.Forge.PullRequest(ctx, number)
		if currentErr == nil && current.HeadSHA != expectedHead {
			return DispatchResult{PullRequest: number, Head: expectedHead, Kind: kind, Outcome: "refused", Detail: "current head changed before dispatch"}, nil
		}
		return DispatchResult{PullRequest: number, Head: expectedHead, Kind: kind, Outcome: "indeterminate", Detail: err.Error()}, fmt.Errorf("pull request #%d final evidence read failed: %w", number, err)
	}
	decision, err = policy.Assess(repository, number, expectedHead, fresh)
	if err != nil {
		return DispatchResult{PullRequest: number, Head: expectedHead, Kind: kind, Outcome: "indeterminate", Detail: err.Error()}, fmt.Errorf("pull request #%d final evidence classification failed: %w", number, err)
	}
	freshKind := decision.Kind
	if freshKind != kind || decision.State != "open" || decision.Merged || decision.Draft {
		return DispatchResult{PullRequest: number, Head: expectedHead, Kind: kind, Outcome: "refused", Detail: "pull request ownership, current head or state changed before dispatch"}, nil
	}
	result, err := dispatcher.PipelineDispatch(ctx, prow.PipelineDispatchRequest{Number: number, ExpectedHead: expectedHead, Reason: reason})
	if errors.Is(err, prow.ErrNotEligible) {
		return DispatchResult{PullRequest: number, Head: expectedHead, Kind: kind, Outcome: "refused", Detail: err.Error()}, nil
	}
	if err != nil {
		return DispatchResult{PullRequest: number, Head: expectedHead, Kind: kind, Outcome: "indeterminate", Detail: err.Error()}, fmt.Errorf("pull request #%d dispatch failed: %w", number, err)
	}
	return DispatchResult{PullRequest: number, Head: expectedHead, Kind: kind, Outcome: result.Receipt.Outcome, Detail: result.Detail, CommentID: result.Receipt.CommentID}, nil
}
