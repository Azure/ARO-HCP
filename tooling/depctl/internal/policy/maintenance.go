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

package policy

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/forge"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/model"
	githublib "github.com/Azure/ARO-HCP/tooling/github"
	"github.com/Azure/ARO-HCP/tooling/github/eligibility"
)

// Maintenance constants preserved from the current githublib.
const (
	Robot     = eligibility.Robot
	MergeBot  = eligibility.MergeBot
	ProwBot   = eligibility.ProwBot
	HoldLabel = eligibility.HoldLabel

	UpgradeTitle    = "chore(gh-aw): [auto] upgrade agentic workflows (AROSLSRE-2267)"
	DependencyTitle = "fix(deps): "
	DependencyLabel = "agentic-dependabot"

	// RecoveryMarker opens the durable per-head retry marker.
	RecoveryMarker = "gh-aw-recompile:recovery:"

	// MinRecoveryEvidence and MaxRecoveryEvidence bound a recovery justification.
	MinRecoveryEvidence = 40
	MaxRecoveryEvidence = 4000
)

// Owned kinds.
const (
	KindUpgrade    = "upgrade"
	KindDependency = "dependency"
	KindTool       = "tool"
)

// Release outcomes for a held proposal.
const (
	ReleaseBlocked    = "blocked"
	ReleaseNotHeld    = "not-held"
	ReleaseCancelPend = "cancel-pending"
	ReleaseEligible   = "eligible"
)

var (
	shaPattern     = regexp.MustCompile(`^[0-9a-f]{40}$`)
	upgradeBranch  = regexp.MustCompile(`^upgrade-agentic-workflows-[A-Za-z0-9_-]+$`)
	anyURL         = regexp.MustCompile(`https://[^\s)<>]+`)
	requiredChecks = []string{"ci/pipeline-gate", "ci/prow/e2e-parallel"}
	failingStates  = map[string]bool{
		"failure": true, "error": true, "timed_out": true, "cancelled": true,
		"action_required": true, "startup_failure": true,
	}
	pendingStates = map[string]bool{
		"pending": true, "queued": true, "in_progress": true, "waiting": true,
	}
)

// OwnedKind classifies a published same-repository robot proposal.
//
// The author alone never confers ownership: head and base repositories, base
// ref and the profile markers all have to agree.
func OwnedKind(pull PullRequest, repository string) (string, error) {
	if pull.Author == "" || pull.HeadRepo == "" || pull.BaseRepo == "" {
		return "", fmt.Errorf("%w: pull request identity is unavailable", forge.ErrEvidenceIncomplete)
	}
	if pull.Author != Robot || pull.HeadRepo != repository || pull.BaseRepo != repository || pull.Base != "main" {
		return "", nil
	}
	labels := map[string]bool{}
	for _, label := range pull.Labels {
		labels[label] = true
	}
	switch {
	case pull.Title == UpgradeTitle && upgradeBranch.MatchString(pull.HeadRef):
		return KindUpgrade, nil
	case strings.HasPrefix(pull.Title, DependencyTitle) && labels[DependencyLabel]:
		return KindDependency, nil
	case strings.HasPrefix(pull.Title, strings.TrimSpace(ToolTitlePrefix)+" bump ") && labels[ToolLabel]:
		return KindTool, nil
	case directDependency(pull):
		return KindDependency, nil
	}
	return "", nil
}

// Match the direct publisher's branch and body marker for the same ecosystem.
func directDependency(pull PullRequest) bool {
	if !strings.HasPrefix(pull.Title, "chore(deps): ") {
		return false
	}
	for _, ecosystem := range []string{"go", "npm", "docker"} {
		if strings.HasPrefix(pull.HeadRef, "depctl-"+ecosystem+"-") && strings.Contains(pull.Body, "<!-- depctl-"+ecosystem+": ") {
			return true
		}
	}
	return false
}

// ActiveHolds delegates hold replay to the shared eligibility policy.
func ActiveHolds(comments []forge.Comment, commits map[string]bool) ([]model.ActiveHold, bool, error) {
	converted := make([]githublib.Comment, len(comments))
	for index, comment := range comments {
		converted[index] = githublib.Comment(comment)
	}
	holds, pending, err := eligibility.ActiveHolds(converted, commits)
	if err != nil {
		return nil, false, eligibilityError(err)
	}
	active := make([]model.ActiveHold, len(holds))
	for index, hold := range holds {
		active[index] = model.ActiveHold{CommentID: hold.CommentID, Author: hold.Author, Kind: hold.Kind, SHA: hold.SHA}
	}
	return active, pending, nil
}

// eligibilityError maps shared evidence failures onto the depctl boundary.
func eligibilityError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, eligibility.ErrEvidenceIncomplete) {
		return fmt.Errorf("%w: %v", forge.ErrEvidenceIncomplete, err)
	}
	return err
}

// CIEvidence requires positive non-Tide CI and rejects failing, pending or
// unknown current-head evidence.
// Requires positive non-Tide CI and rejects failing, pending or
// unknown current-head evidence.
func CIEvidence(statuses []forge.Status, checks []forge.Check, expectedHead string) (model.CIEvidence, error) {
	converted := make([]githublib.Status, len(statuses))
	for index, status := range statuses {
		if status.Context == "" {
			return model.CIEvidence{}, fmt.Errorf("%w: status context is missing", forge.ErrEvidenceIncomplete)
		}
		if status.ID <= 0 {
			return model.CIEvidence{}, fmt.Errorf("%w: status identity is missing", forge.ErrEvidenceIncomplete)
		}
		if _, err := parseTime(status.CreatedAt); err != nil {
			return model.CIEvidence{}, err
		}
		converted[index] = githublib.Status{ID: status.ID, Context: status.Context, State: status.State, CreatedAt: status.CreatedAt, TargetURL: status.TargetURL}
	}
	latest := eligibility.LatestStatuses(converted)
	evidence := model.CIEvidence{}
	positive := map[string]bool{}
	for _, status := range latest {
		if strings.EqualFold(status.Context, "tide") {
			continue
		}
		if status.State == "success" {
			// Status contexts are case-insensitive, so required-gate lookups use
			// the normalized key. Check-run names stay exact.
			positive[strings.ToLower(status.Context)] = true
			continue
		}
		evidence.Blocked = append(evidence.Blocked, model.BlockedCheck{
			Name: status.Context, State: status.State, URL: status.TargetURL, Pending: status.State == "pending",
		})
	}
	for _, check := range checks {
		if check.Name == "" {
			return model.CIEvidence{}, fmt.Errorf("%w: check-run name is missing", forge.ErrEvidenceIncomplete)
		}
		if check.HeadSHA != expectedHead {
			return model.CIEvidence{}, fmt.Errorf("%w: check-run %s does not match the expected head", forge.ErrEvidenceIncomplete, check.Name)
		}
		if strings.EqualFold(check.Name, "tide") {
			continue
		}
		switch {
		case check.Status != "completed":
			evidence.Blocked = append(evidence.Blocked, model.BlockedCheck{
				Name: check.Name, State: check.Status, URL: check.DetailsURL, Pending: true,
			})
		case check.Conclusion == "success":
			positive[check.Name] = true
		case check.Conclusion == "neutral" || check.Conclusion == "skipped":
			// Neutral and skipped checks are never positive evidence.
		default:
			evidence.Blocked = append(evidence.Blocked, model.BlockedCheck{
				Name: check.Name, State: check.Conclusion, URL: check.DetailsURL,
			})
		}
	}
	for name := range positive {
		evidence.Positive = append(evidence.Positive, name)
	}
	sort.Strings(evidence.Positive)
	sort.SliceStable(evidence.Blocked, func(left, right int) bool {
		return evidence.Blocked[left].Name < evidence.Blocked[right].Name
	})
	return evidence, nil
}

// TrustedHoldLabel delegates hold-label provenance to the shared eligibility policy.
func TrustedHoldLabel(events []forge.HoldEvent) (bool, error) {
	converted := make([]githublib.HoldEvent, len(events))
	for index, event := range events {
		converted[index] = githublib.HoldEvent(event)
	}
	trusted, err := eligibility.TrustedHoldLabel(converted)
	return trusted, eligibilityError(err)
}

// Assess builds the read-only maintenance decision for one proposal.
func Assess(repository string, number int, expectedHead string, snapshot forge.Snapshot) (model.MaintenanceDecision, error) {
	if number <= 0 {
		return model.MaintenanceDecision{}, errors.New("pull request number must be positive")
	}
	if !shaPattern.MatchString(expectedHead) {
		return model.MaintenanceDecision{}, errors.New("expected head must be a full lowercase commit SHA")
	}
	if len(snapshot.Commits) == 0 {
		return model.MaintenanceDecision{}, fmt.Errorf("%w: commit list is empty", forge.ErrEvidenceIncomplete)
	}
	commits := map[string]bool{}
	for _, sha := range snapshot.Commits {
		if !shaPattern.MatchString(sha) {
			return model.MaintenanceDecision{}, fmt.Errorf("%w: commit revision %q is invalid", forge.ErrEvidenceIncomplete, sha)
		}
		commits[sha] = true
	}
	pull := snapshot.Pull
	if !shaPattern.MatchString(pull.HeadSHA) {
		return model.MaintenanceDecision{}, fmt.Errorf("%w: current head is missing", forge.ErrEvidenceIncomplete)
	}
	kind, err := OwnedKind(toPolicyPull(pull), repository)
	if err != nil {
		return model.MaintenanceDecision{}, err
	}
	held := false
	for _, label := range pull.Labels {
		if label == HoldLabel {
			held = true
		}
	}
	labelTrusted, err := TrustedHoldLabel(snapshot.HoldEvents)
	if err != nil {
		return model.MaintenanceDecision{}, err
	}
	holds, cancellationPending, err := ActiveHolds(snapshot.Comments, commits)
	if err != nil {
		return model.MaintenanceDecision{}, err
	}
	ci, err := CIEvidence(snapshot.Statuses, snapshot.Checks, expectedHead)
	if err != nil {
		return model.MaintenanceDecision{}, err
	}
	decision := model.MaintenanceDecision{
		Repository: repository, PullRequest: number, ExpectedHead: expectedHead,
		Head: pull.HeadSHA, Kind: kind, State: pull.State, Draft: pull.Draft, Merged: pull.Merged,
		Held: held, ActiveHolds: holds, CI: ci,
		RecoveryMarker: fmt.Sprintf("<!-- %s%s -->", RecoveryMarker, pull.HeadSHA),
	}
	var blockers []string
	if pull.Number != number {
		blockers = append(blockers, "pull request number does not match")
	}
	if kind == "" {
		blockers = append(blockers, "pull request is not an owned robot upgrade, dependency, or tool PR")
	}
	if pull.State != "open" || pull.Merged || pull.Draft {
		blockers = append(blockers, "pull request must be open, unmerged, and ready for review")
	}
	if pull.HeadSHA != expectedHead || !commits[pull.HeadSHA] {
		blockers = append(blockers, "current head does not match the expected, evidenced pull request head")
	}
	for _, hold := range holds {
		if hold.Kind != "retry-exhaustion" {
			blockers = append(blockers, "active human or unexplained hold must not be cleared automatically")
			break
		}
	}
	if held && !labelTrusted {
		blockers = append(blockers, "hold label has human, unknown, or inconsistent provenance")
	}
	if held && len(holds) == 0 && !cancellationPending {
		blockers = append(blockers, "hold label has no active evidenced retry-exhaustion command")
	}
	// Hold replay already verifies that every retry-exhaustion SHA is in the PR history.
	// Repair remains bound to the current head even when the hold names a prior commit.
	decision.CanRepairHeldDependency = kind == KindDependency && held && len(holds) > 0 && len(blockers) == 0
	decision.ReleaseBlockers = append([]string{}, blockers...)
	decision.RetryBlockers = append([]string{}, blockers...)
	decision.RefreshBlockers = append([]string{}, blockers...)
	if kind != KindUpgrade {
		decision.RefreshBlockers = append(decision.RefreshBlockers, "compiler refresh requires the owned upgrade PR identity")
	}
	pending := false
	unknown := false
	for _, check := range ci.Blocked {
		if check.Pending || pendingStates[check.State] {
			pending = true
		} else if !failingStates[check.State] {
			unknown = true
		}
	}
	if pending {
		decision.RetryBlockers = append(decision.RetryBlockers, "current-head CI is pending")
	}
	if unknown {
		decision.RetryBlockers = append(decision.RetryBlockers, "current-head CI contains unknown evidence")
	}
	failures := 0
	for _, check := range ci.Blocked {
		if failingStates[check.State] && check.URL != "" {
			failures++
		}
	}
	if failures == 0 {
		decision.RetryBlockers = append(decision.RetryBlockers, "no current-head failing CI URL")
	}
	if markerConsumed(snapshot.Comments, pull.HeadSHA) {
		decision.RetryBlockers = append(decision.RetryBlockers, "single recovery budget for this head is already consumed")
	}
	var status string
	switch {
	case len(decision.ReleaseBlockers) > 0:
		status = ReleaseBlocked
	case !held:
		status = ReleaseNotHeld
	case cancellationPending:
		status = ReleaseCancelPend
	default:
		status = ReleaseEligible
	}
	if held && len(holds) > 0 {
		if len(ci.Blocked) > 0 {
			decision.ReleaseBlockers = append(decision.ReleaseBlockers, "current head has failing, pending, or unknown non-Tide CI")
		}
		if len(ci.Positive) == 0 {
			decision.ReleaseBlockers = append(decision.ReleaseBlockers, "current head has no positive non-Tide CI evidence")
		}
		positive := map[string]bool{}
		for _, name := range ci.Positive {
			positive[name] = true
		}
		for _, required := range requiredChecks {
			if !positive[required] {
				decision.ReleaseBlockers = append(decision.ReleaseBlockers, "required pipeline gate and E2E checks must succeed before automatic hold recovery")
				break
			}
		}
	}
	if len(decision.ReleaseBlockers) > 0 {
		status = ReleaseBlocked
	}
	decision.ReleaseStatus = status
	decision.CanReleaseHold = status == ReleaseEligible
	direct := !held && len(holds) == 0 && kind == KindDependency && directDependency(toPolicyPull(pull)) && !slices.Contains(pull.Labels, "needs-ok-to-test")
	decision.CanRecoverRetry = (direct || (held && len(holds) > 0)) && (!held || !cancellationPending) && len(decision.RetryBlockers) == 0
	decision.CanRefreshUpgrade = len(decision.RefreshBlockers) == 0
	decision.AllowedActions = AllowedActions(decision)
	decision.Action, decision.ActionReason = DecideAction(decision)
	return decision, nil
}

// AllowedActions enumerates the actions the evidence permits. An empty list is
// a truthful outcome, not a failure to find work.
// Enumerates the actions the evidence permits. An empty list is
// a truthful outcome, not a failure to find work.
func AllowedActions(decision model.MaintenanceDecision) []string {
	var actions []string
	if decision.CanReleaseHold {
		actions = append(actions, "release-hold")
	}
	if decision.CanRecoverRetry {
		actions = append(actions, "recover-retry")
	}
	if decision.CanRefreshUpgrade {
		actions = append(actions, "refresh-upgrade")
	}
	if len(actions) == 0 {
		actions = append(actions, "investigate")
	}
	return actions
}

// DecideAction selects the single read-only action for this run.
//
// Investigation is first class: a failure with no diagnosis resumes evidence
// collection instead of being reported as maintenance completion.
func DecideAction(decision model.MaintenanceDecision) (string, string) {
	if decision.State != "open" || decision.Merged {
		return "none", "pull request is not open"
	}
	if decision.Kind == "" {
		return "none", "pull request is not owned by this profile"
	}
	if decision.CanReleaseHold {
		return "release-hold", "current head has green required CI and only retry-exhaustion holds"
	}
	if decision.Held || len(decision.CI.Blocked) > 0 {
		// Diagnosis comes before any retry: budget eligibility is not a reason
		// to retest, and creating another proposal is not maintenance.
		return "investigate", "hold or failing CI requires diagnosis before any retry or release"
	}
	if decision.CanRecoverRetry {
		return "recover-retry", "one justified retest is permitted for this head"
	}
	if decision.CanRefreshUpgrade {
		return "refresh-upgrade", "compiler refresh evidence is complete"
	}
	return "wait", "no permitted action; evidence is incomplete"
}

// RecoveryEvidence validates a diagnosed recovery justification.
func RecoveryEvidence(evidence string, decision model.MaintenanceDecision) error {
	length := len(evidence)
	if length < MinRecoveryEvidence || length > MaxRecoveryEvidence {
		return fmt.Errorf("recovery requires %d-%d characters of diagnosed evidence", MinRecoveryEvidence, MaxRecoveryEvidence)
	}
	if regexp.MustCompile(`(?m)^\s*/`).MatchString(evidence) {
		return errors.New("recovery evidence cannot contain commands")
	}
	if strings.Contains(evidence, RecoveryMarker) {
		return errors.New("recovery evidence cannot contain markers")
	}
	failed := map[string]bool{}
	for _, check := range decision.CI.Blocked {
		if check.URL != "" {
			failed[trimPunctuation(check.URL)] = true
		}
	}
	foundFailure, foundTrusted := false, false
	for _, match := range anyURL.FindAllString(evidence, -1) {
		candidate := trimPunctuation(match)
		if failed[candidate] {
			foundFailure = true
			continue
		}
		if isTrustedEvidenceURL(candidate) {
			foundTrusted = true
		}
	}
	if !foundFailure {
		return errors.New("recovery needs the current failure URL")
	}
	if !foundTrusted {
		return errors.New("recovery needs a trusted comparison run URL")
	}
	return nil
}

// Trims trailing sentence punctuation from a URL.
// trustedEvidenceHosts are the only hosts a recovery justification may cite.
var trustedEvidenceHosts = map[string]bool{
	"prow.ci.openshift.org":                       true,
	"gcsweb-ci.apps.ci.l2s4.p1.openshiftapps.com": true,
	"gcs.ci.openshift.org":                        true,
	"storage.googleapis.com":                      true,
	"github.com":                                  true,
}

// Parses a URL and checks its scheme and host, instead of
// matching a trusted-looking prefix anywhere inside it.
func isTrustedEvidenceURL(value string) bool {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "https" || parsed.User != nil {
		return false
	}
	return trustedEvidenceHosts[parsed.Hostname()]
}

// Trims trailing sentence punctuation from a URL.
func trimPunctuation(value string) string {
	return strings.TrimRight(value, ".;,")
}

// Reports whether the recovery marker already exists for a head.
func markerConsumed(comments []forge.Comment, head string) bool {
	marker := fmt.Sprintf("<!-- %s%s -->", RecoveryMarker, head)
	for _, comment := range comments {
		if comment.Author == Robot && strings.Contains(comment.Body, marker) {
			return true
		}
	}
	return false
}

// Converts a forge view into a policy view.
func toPolicyPull(pull forge.PullRequest) PullRequest {
	return PullRequest{
		Number: pull.Number, Author: pull.Author, State: pull.State, Draft: pull.Draft,
		Base: pull.BaseRef, HeadRef: pull.HeadRef, Title: pull.Title, Body: pull.Body,
		Labels: pull.Labels, HeadRepo: pull.HeadRepo, BaseRepo: pull.BaseRepo,
	}
}

// Parses an RFC3339 evidence timestamp.
func parseTime(value string) (time.Time, error) {
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: evidence timestamp %q is not RFC3339", forge.ErrEvidenceIncomplete, value)
	}
	return parsed.UTC(), nil
}
