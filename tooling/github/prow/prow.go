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

// Package prow requests bounded Prow maintenance actions from explicit evidence.
// A posted comment is a request, not proof of effect. Remote comment writes are
// non-atomic: these guards and operation keys do not provide compare-and-swap or
// exactly-once execution. Callers must serialize maintenance for each proposal.
package prow

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	github "github.com/Azure/ARO-HCP/tooling/github"
	"github.com/Azure/ARO-HCP/tooling/github/eligibility"
)

// Source supplies complete action evidence, narrow observation reads and guarded
// comment publication. Snapshot includes all comment/history pages; CI includes
// all statuses and the latest checks per name and App, bound to the requested head.
// PostComment authenticates its actor, deduplicates its head-bound operation key,
// and rechecks proposal identity, state, head and comments before writing.
type Source interface {
	PullRequest(context.Context, int) (github.PullRequest, error)
	CI(context.Context, string) (github.CommitCI, error)
	Snapshot(context.Context, int, string) (github.Snapshot, error)
	ProposalHistory(context.Context, int, string) (github.Snapshot, error)
	PostComment(context.Context, int, string, string, string) (github.Receipt, error)
}

// Actors is a caller-trusted roster, never inferred from comment text or bot names.
// Writer is the authenticated Source actor; RetryBots may author retry-exhaustion
// holds, and Controllers may apply the hold label. Writer and RetryBots may cancel
// evidenced retry holds, but never another actor's human or unexplained hold.
// Schedulers are the actors trusted to announce or schedule the second-stage
// pipeline; an empty roster disables pipeline dispatch.
type Actors struct {
	Writer      string
	RetryBots   []string
	Controllers []string
	Schedulers  []string
}

// Config preserves caller-specific required checks and recovery budget namespaces.
// Use distinct namespaces for policies whose one-recovery-per-head budgets differ.
type Config struct {
	Repository      string
	Actors          Actors
	BudgetNamespace string
	RequiredChecks  []string
	// HoldRetryAfter allows a later pass to resend an unapplied stale-hold cancellation.
	// Zero preserves one cancellation request per label event and head.
	HoldRetryAfter time.Duration
	// JobTriggers maps canonical Prow job names to unique trusted /test aliases.
	// Named requests require a mapping; required-set requests do not.
	JobTriggers map[string]string
	// PipelineTrigger is the bare slash command (without leading /) the merge-bot
	// offers for requesting second-stage dispatch. Empty disables dispatch.
	PipelineTrigger string
	// PipelineRequiredChecks names the required checks that must succeed before a
	// pending second-stage dispatch may be requested. Empty requires every
	// required check to be non-failing and at least one to be pending.
	PipelineRequiredChecks []string
}

// Client implements only hold release, pipeline dispatch and diagnosed CI
// recovery; it cannot approve, merge, override policy, publish source, or issue
// arbitrary Prow commands.
type Client struct {
	source Source
	config Config
}

// ErrNotEligible reports a hold the guard refuses to release from evidence.
var ErrNotEligible = errors.New("hold is not eligible for release")

// HoldRequest identifies a held proposal and explains the requested release.
type HoldRequest struct {
	Number       int
	ExpectedHead string
	Reason       string
	// ExpectedProposal binds release to an already validated proposal identity and body.
	ExpectedProposal *github.PullRequest
	// SupersededOnly releases only old bot retry holds, leaving current-head CI to Tide.
	SupersededOnly bool
	// RequireAllCIGreen also blocks on failed or pending non-required CI, except Tide.
	RequireAllCIGreen bool
	// RequireProwRuns rejects synthetic successes for required Prow presubmits.
	RequireProwRuns bool
	// VerifySupersededRevision requires each retry hold to name a different head
	// and verifies that the named revision was superseded by the requested repair.
	VerifySupersededRevision func(ctx context.Context, heldHead string) error
}

// PipelineDispatchRequest identifies the owned proposal whose second-stage
// pipeline the merge-bot announced but never triggered. The fixed comment asks
// Prow to hand off to the agentic gate; it never approves, merges or overrides.
type PipelineDispatchRequest struct {
	Number       int
	ExpectedHead string
	Reason       string
}

// RetestRequest binds a diagnosis to a current failure and a distinct comparison
// run of the same canonical Prow job. Job optionally selects that canonical job;
// Config.JobTriggers supplies its /test alias. Otherwise /retest-required is used.
// All forms share one namespace/head budget.
type RetestRequest struct {
	Number        int
	ExpectedHead  string
	Reason        string
	FailureURL    string
	ComparisonURL string
	Job           string
}

// RetryHoldState describes the verified ownership of a held proposal.
type RetryHoldState struct {
	HoldsCurrentHead bool
	Reviewed         bool
}

// Result carries the request receipt and private observation baseline. Keep the
// returned value intact for Observe, or call Retest again to resume from its comment.
type Result struct {
	Receipt  github.Receipt
	Detail   string
	client   *Client
	action   string
	baseline map[string]bool
	targets  map[string]bool
}

var (
	shaPattern        = regexp.MustCompile(`^[0-9a-f]{40}$`)
	repositoryPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	namePattern       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,199}$`)
	actorPattern      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*(?:\[bot\])?$`)
)

// New validates and copies policy inputs without reading authentication or environment.
func New(source Source, config Config) (*Client, error) {
	if source == nil || !repositoryPattern.MatchString(config.Repository) || !namePattern.MatchString(config.BudgetNamespace) {
		return nil, errors.New("source, fully qualified repository and budget namespace are required")
	}
	if !actorPattern.MatchString(config.Actors.Writer) || len(config.Actors.RetryBots) == 0 || len(config.Actors.Controllers) == 0 {
		return nil, errors.New("explicit writer, retry-bot and hold-controller rosters are required")
	}
	if config.PipelineTrigger != "" && len(config.Actors.Schedulers) == 0 {
		return nil, errors.New("a pipeline trigger requires an explicit scheduling-controller roster")
	}
	roster := append(append([]string{config.Actors.Writer}, config.Actors.RetryBots...), config.Actors.Controllers...)
	roster = append(roster, config.Actors.Schedulers...)
	for _, actor := range roster {
		if !actorPattern.MatchString(actor) {
			return nil, errors.New("invalid trusted actor")
		}
	}
	if len(config.RequiredChecks) == 0 {
		return nil, errors.New("caller must supply required CI checks")
	}
	if len(config.PipelineRequiredChecks) > 0 {
		seenReadiness := map[string]bool{}
		for _, name := range config.PipelineRequiredChecks {
			if seenReadiness[name] {
				return nil, errors.New("pipeline readiness checks must be unique")
			}
			seenReadiness[name] = true
		}
		for _, name := range config.PipelineRequiredChecks {
			if strings.TrimSpace(name) != name || name == "" || strings.EqualFold(name, "tide") || !contains(config.RequiredChecks, name) {
				return nil, errors.New("pipeline readiness checks must be nonempty, unique and members of required CI checks")
			}
		}
		config.PipelineRequiredChecks = append([]string(nil), config.PipelineRequiredChecks...)
	}
	if config.PipelineTrigger != "" {
		config.PipelineTrigger = strings.TrimPrefix(config.PipelineTrigger, "/")
		if config.PipelineTrigger != "pipeline required" {
			return nil, errors.New("pipeline trigger must be the fixed pipeline required command")
		}
	}
	seen := map[string]bool{}
	for _, name := range config.RequiredChecks {
		if strings.TrimSpace(name) != name || name == "" || strings.EqualFold(name, "tide") || seen[name] {
			return nil, errors.New("required CI check names must be nonempty, unique and non-Tide")
		}
		seen[name] = true
	}
	triggers := make(map[string]string, len(config.JobTriggers))
	aliases := make(map[string]bool, len(config.JobTriggers))
	for job, alias := range config.JobTriggers {
		if !namePattern.MatchString(job) || !namePattern.MatchString(alias) || aliases[alias] {
			return nil, errors.New("canonical Prow jobs and trigger aliases must be valid names with unique aliases")
		}
		triggers[job] = alias
		aliases[alias] = true
	}
	config.JobTriggers = triggers
	config.RequiredChecks = append([]string(nil), config.RequiredChecks...)
	config.Actors.RetryBots = append([]string(nil), config.Actors.RetryBots...)
	config.Actors.Controllers = append([]string(nil), config.Actors.Controllers...)
	config.Actors.Schedulers = append([]string(nil), config.Actors.Schedulers...)
	return &Client{source: source, config: config}, nil
}

// PipelineDispatch requests the fixed second-stage handoff only when a trusted
// scheduling controller announced eligible jobs, the readiness gate passed, one
// or more required second-stage checks are pending without a failure or hold,
// and no dispatch was already recorded for this head. One fresh snapshot gates
// the request; guarded publication is not compare-and-swap. The trusted request
// comment consumes the durable per-head dispatch budget.
//
// Two maintenance workflows may carry dispatch for overlapping owned PRs, each under
// its own top-level concurrency group. A check-then-create marker cannot rule out a
// cross-workflow race: two callers can both observe the absent marker and both post.
// Callers either serialize maintenance for the repository or accept that the marker
// bounds duplicates to that rare overlap rather than enforcing exactly-one.
func (c *Client) PipelineDispatch(ctx context.Context, request PipelineDispatchRequest) (Result, error) {
	if err := validateRequest(request.Number, request.ExpectedHead, request.Reason); err != nil {
		return Result{}, err
	}
	if c.config.PipelineTrigger == "" {
		return Result{}, errors.New("pipeline dispatch is not configured for this repository")
	}
	snapshot, err := c.snapshot(ctx, request.Number, request.ExpectedHead)
	if err != nil {
		return Result{}, err
	}
	if prior, found, err := c.prior(snapshot, "pipeline", request.ExpectedHead); err != nil || found {
		return prior, err
	}
	pending, err := c.pipelineDispatchEligible(snapshot)
	if err != nil {
		return Result{}, fmt.Errorf("%w: %w", ErrNotEligible, err)
	}
	if !pending {
		return c.noPipelineAction(request.Number, request.ExpectedHead, "no announced second-stage dispatch is pending for this head"), nil
	}
	return c.post(ctx, request.Number, request.ExpectedHead, "pipeline", "/"+c.config.PipelineTrigger+"\n\nReason: "+request.Reason, snapshot, nil)
}

// ReleaseHold requests cancellation of proven bot retry holds. A hold on the
// current head requires green CI; superseded-only release leaves CI to Tide.
func (c *Client) ReleaseHold(ctx context.Context, request HoldRequest) (Result, error) {
	if err := validateRequest(request.Number, request.ExpectedHead, request.Reason); err != nil {
		return Result{}, err
	}
	read := c.snapshot
	if request.SupersededOnly {
		if request.ExpectedProposal == nil || request.ExpectedProposal.Author != c.config.Actors.Writer {
			return Result{}, fmt.Errorf("superseded hold release requires an owned proposal: %w", ErrNotEligible)
		}
		read = c.source.ProposalHistory
	}
	snapshot, err := read(ctx, request.Number, request.ExpectedHead)
	if err != nil {
		return Result{}, err
	}
	if request.SupersededOnly {
		if err := c.validatePull(snapshot.Pull, request.Number, request.ExpectedHead); err != nil {
			return Result{}, err
		}
	}
	if expected := request.ExpectedProposal; expected != nil &&
		(!samePull(*expected, snapshot.Pull) || expected.Body != snapshot.Pull.Body) {
		return Result{}, fmt.Errorf("proposal identity or description changed: %w", ErrNotEligible)
	}
	if !hasHold(snapshot) {
		return c.noAction(request.Number, request.ExpectedHead, "hold label is absent"), nil
	}
	labelID, err := c.holdLabelID(snapshot)
	if err != nil {
		return Result{}, fmt.Errorf("verify hold label: %w: %w", ErrNotEligible, err)
	}
	// A later application of the hold label needs its own release receipt.
	action := fmt.Sprintf("release/%d", labelID)
	replaySnapshot := snapshot
	if request.SupersededOnly && c.config.HoldRetryAfter > 0 {
		replay, last, err := c.staleHoldReplay(snapshot, labelID)
		if err != nil {
			return Result{}, fmt.Errorf("verify previous hold cancellation: %w: %w", ErrNotEligible, err)
		}
		replaySnapshot = replay
		if last.ID != 0 {
			if time.Since(last.Time) < c.config.HoldRetryAfter {
				return c.noAction(request.Number, request.ExpectedHead, "hold cancellation is recent"), nil
			}
			action = fmt.Sprintf("%s/%d", action, last.ID)
		}
	}
	if prior, found, err := c.prior(snapshot, action, request.ExpectedHead); err != nil || found {
		return prior, err
	}
	pending, err := c.releaseEligible(ctx, replaySnapshot, request)
	if err != nil {
		return Result{}, fmt.Errorf("%w: %w", ErrNotEligible, err)
	}
	if pending {
		return c.noAction(request.Number, request.ExpectedHead, "hold cancellation is already pending"), nil
	}
	return c.post(ctx, request.Number, request.ExpectedHead, action, "/hold cancel\n\nReason: "+request.Reason, snapshot, nil)
}

// InspectRetryHold verifies a bot retry hold independently of the old head's CI.
func (c *Client) InspectRetryHold(ctx context.Context, expected github.PullRequest) (RetryHoldState, error) {
	snapshot, err := c.source.ProposalHistory(ctx, expected.Number, expected.HeadSHA)
	if err != nil {
		return RetryHoldState{}, fmt.Errorf("read held proposal history: %w", err)
	}
	return c.inspectRetryHold(snapshot, expected)
}

// Checks the proposal and active holds against a single snapshot.
func (c *Client) inspectRetryHold(snapshot github.Snapshot, expected github.PullRequest) (RetryHoldState, error) {
	if !samePull(expected, snapshot.Pull) || expected.Body != snapshot.Pull.Body || snapshot.Pull.Author != c.config.Actors.Writer || c.validatePull(snapshot.Pull, expected.Number, expected.HeadSHA) != nil {
		return RetryHoldState{}, fmt.Errorf("held proposal identity or description changed: %w", ErrNotEligible)
	}
	for _, label := range snapshot.Pull.Labels {
		if label != github.HoldLabel && strings.HasPrefix(label, "do-not-merge/") {
			return RetryHoldState{}, fmt.Errorf("additional merge block %s: %w", label, ErrNotEligible)
		}
	}
	labelID, err := c.holdLabelID(snapshot)
	if err != nil {
		return RetryHoldState{}, fmt.Errorf("verify retry hold label: %w: %w", ErrNotEligible, err)
	}
	if c.config.HoldRetryAfter > 0 {
		replay, last, err := c.staleHoldReplay(snapshot, labelID)
		if err != nil {
			return RetryHoldState{}, fmt.Errorf("verify previous hold cancellation: %w: %w", ErrNotEligible, err)
		}
		if last.ID != 0 {
			// Recheck actual hold provenance before recovering an unapplied cancellation.
			holds, pending, err := c.retryHolds(replay)
			if err != nil {
				return RetryHoldState{}, fmt.Errorf("verify held proposal after cancellation: %w: %w", ErrNotEligible, err)
			}
			if pending {
				return RetryHoldState{}, fmt.Errorf("another hold cancellation is pending: %w", ErrNotEligible)
			}
			if !slices.ContainsFunc(holds, func(hold eligibility.ActiveHold) bool { return hold.SHA == snapshot.Pull.HeadSHA }) {
				snapshot = replay
			}
		}
	}
	holds, pending, err := c.retryHolds(snapshot)
	if err != nil {
		return RetryHoldState{}, fmt.Errorf("verify retry hold: %w: %w", ErrNotEligible, err)
	}
	if pending {
		return RetryHoldState{}, fmt.Errorf("hold cancellation is pending: %w", ErrNotEligible)
	}
	state := RetryHoldState{Reviewed: contains(snapshot.Pull.Labels, "lgtm")}
	for _, hold := range holds {
		state.HoldsCurrentHead = state.HoldsCurrentHead || hold.SHA == expected.HeadSHA
	}
	return state, nil
}

// RetryProposal asks Prow to retry an owned, unchanged proposal. A scheduled
// publisher calls this at most once per pass; there is no per-head retry budget.
func (c *Client) RetryProposal(ctx context.Context, expected github.PullRequest) (Result, error) {
	const reason = "Retry failed required checks on the unchanged image proposal."
	if err := validateRequest(expected.Number, expected.HeadSHA, reason); err != nil {
		return Result{}, err
	}
	snapshot, err := c.snapshot(ctx, expected.Number, expected.HeadSHA)
	if err != nil {
		return Result{}, err
	}
	if !samePull(expected, snapshot.Pull) || expected.Body != snapshot.Pull.Body || snapshot.Pull.Author != c.config.Actors.Writer {
		return Result{}, fmt.Errorf("retry requires the same owned proposal: %w", ErrNotEligible)
	}
	for _, label := range snapshot.Pull.Labels {
		if strings.HasPrefix(label, "do-not-merge/") && label != github.HoldLabel {
			return Result{}, fmt.Errorf("additional merge block %s: %w", label, ErrNotEligible)
		}
	}
	if hasHold(snapshot) {
		if _, err := c.inspectRetryHold(snapshot, expected); err != nil {
			return Result{}, err
		}
	}
	targets, err := proposalRetryTargets(snapshot)
	if err != nil {
		return Result{}, err
	}
	if len(targets) == 0 {
		return c.noAction(expected.Number, expected.HeadSHA, "no failed current-head Prow runs"), nil
	}
	action := fmt.Sprintf("retest/%d", time.Now().UnixNano())
	return c.post(ctx, expected.Number, expected.HeadSHA, action, "/retest-required\n\nReason: "+reason, snapshot, targets)
}

// Retest requests one diagnosed recovery per namespace and head, never while any
// required CI is pending or unknown. Named-job and required-set recovery
// consume the same budget. One fresh snapshot gates the request; guarded publication
// is not compare-and-swap. The trusted request comment preserves its original baseline.
// Failed publication is not evidence that no write occurred.
func (c *Client) Retest(ctx context.Context, request RetestRequest) (Result, error) {
	if err := validateRequest(request.Number, request.ExpectedHead, request.Reason); err != nil {
		return Result{}, err
	}
	if request.Job != "" && (!namePattern.MatchString(request.Job) || c.config.JobTriggers[request.Job] == "") {
		return Result{}, errors.New("named Prow job requires a trusted trigger mapping")
	}
	snapshot, err := c.snapshot(ctx, request.Number, request.ExpectedHead)
	if err != nil {
		return Result{}, err
	}
	if prior, found, err := c.prior(snapshot, "retest", request.ExpectedHead); err != nil || found {
		return prior, err
	}
	targets, err := c.retestEligible(snapshot, request)
	if err != nil {
		return Result{}, err
	}
	command := "/retest-required"
	if request.Job != "" {
		command = "/test " + c.config.JobTriggers[request.Job]
	}
	body := command + "\n\nReason: " + request.Reason + "\nFailure: " + request.FailureURL + "\nComparison: " + request.ComparisonURL
	return c.post(ctx, request.Number, request.ExpectedHead, "retest", body, snapshot, targets)
}

// Observe polls until the hold label disappears or a targeted job has a new
// current-head Prow run identity, never treating comment creation as execution.
// A caller deadline and positive interval are mandatory. On cancellation, read
// failure or a head change the returned receipt is indeterminate, not observed.
func (c *Client) Observe(ctx context.Context, result Result, interval time.Duration) (github.Receipt, error) {
	receipt := result.Receipt
	if result.client != c || (result.action != "release" && result.action != "retest") || interval <= 0 {
		return receipt, errors.New("observation requires an intact result and positive interval")
	}
	if _, bounded := ctx.Deadline(); !bounded {
		return receipt, errors.New("observation requires a context deadline")
	}
	if receipt.Outcome == "not-applicable" {
		return receipt, nil
	}
	for {
		pull, err := c.pull(ctx, receipt.Number, receipt.RequestedHead)
		if err != nil {
			receipt.Outcome = "indeterminate"
			return receipt, err
		}
		receipt.ObservedHead = pull.HeadSHA
		observed := result.action == "release" && !hasHold(github.Snapshot{Pull: pull})
		if result.action == "retest" {
			ci, err := c.source.CI(ctx, receipt.RequestedHead)
			if err != nil {
				receipt.Outcome = "indeterminate"
				return receipt, err
			}
			snapshot := github.Snapshot{Pull: pull, Statuses: ci.Statuses, Checks: ci.Checks}
			if err := validateChecks(snapshot); err != nil {
				receipt.Outcome = "indeterminate"
				return receipt, err
			}
			for _, run := range runs(snapshot) {
				if targetMatchesRun(result.targets, run) && !result.baseline[run.identity] {
					observed = true
				}
			}
			// Revalidate identity after CI even when no new run was found.
			final, err := c.pull(ctx, receipt.Number, receipt.RequestedHead)
			if err != nil || !samePull(pull, final) {
				receipt.Outcome = "indeterminate"
				if err == nil {
					err = errors.New("proposal identity changed during CI observation")
				}
				return receipt, err
			}
		}
		if observed {
			receipt.Outcome = "observed"
			return receipt, nil
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			receipt.Outcome = "indeterminate"
			return receipt, ctx.Err()
		case <-timer.C:
		}
	}
}

// Validates a complete head identity and a single-line, inert diagnosis.
func validateRequest(number int, head, reason string) error {
	if number <= 0 || !shaPattern.MatchString(head) {
		return errors.New("positive pull request number and full lowercase head SHA are required")
	}
	if len(reason) < 20 || len(reason) > 4000 || strings.TrimSpace(reason) != reason || strings.ContainsAny(reason, "\r\n@<>") || strings.HasPrefix(reason, "/") {
		return errors.New("reason must be 20-4000 characters without commands, markers, mentions or line breaks; provide URLs separately")
	}
	return nil
}

// Reads and independently checks the source's head and proposal identity contract.
func (c *Client) snapshot(ctx context.Context, number int, head string) (github.Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return github.Snapshot{}, err
	}
	snapshot, err := c.source.Snapshot(ctx, number, head)
	if err != nil {
		return github.Snapshot{}, err
	}
	pull := snapshot.Pull
	if err := c.validatePull(pull, number, head); err != nil {
		return github.Snapshot{}, err
	}
	if err := validateChecks(snapshot); err != nil {
		return github.Snapshot{}, err
	}
	return snapshot, nil
}

// Reads only proposal state and validates its current maintenance identity.
func (c *Client) pull(ctx context.Context, number int, head string) (github.PullRequest, error) {
	if err := ctx.Err(); err != nil {
		return github.PullRequest{}, err
	}
	pull, err := c.source.PullRequest(ctx, number)
	if err != nil {
		return github.PullRequest{}, err
	}
	return pull, c.validatePull(pull, number, head)
}

// Validates the open, non-draft same-repository proposal and requested head.
func (c *Client) validatePull(pull github.PullRequest, number int, head string) error {
	if pull.Number != number || pull.HeadSHA != head || pull.State != "open" || pull.Merged || pull.Draft || pull.BaseRepo != c.config.Repository || pull.HeadRepo != c.config.Repository {
		return errors.New("proposal identity, current head or open non-draft same-repository state changed")
	}
	return nil
}

// Compares stable proposal identity across the CI read, excluding mutable content.
func samePull(before, after github.PullRequest) bool {
	return before.Number == after.Number && before.Author == after.Author &&
		before.HeadSHA == after.HeadSHA && before.HeadRef == after.HeadRef && before.HeadRepo == after.HeadRepo &&
		before.BaseRef == after.BaseRef && before.BaseRepo == after.BaseRepo &&
		before.State == after.State && before.Merged == after.Merged && before.Draft == after.Draft
}

// Rejects check evidence that is not bound to the requested current head.
func validateChecks(snapshot github.Snapshot) error {
	for _, check := range snapshot.Checks {
		if check.HeadSHA != snapshot.Pull.HeadSHA {
			return errors.New("check evidence is for a different head")
		}
	}
	return nil
}

// Posts a fixed operation with durable exact-target observation metadata.
func (c *Client) post(ctx context.Context, number int, head, action, body string, snapshot github.Snapshot, targets map[string]bool) (Result, error) {
	kind, _, _ := strings.Cut(action, "/")
	result := Result{client: c, action: kind}
	if kind == "retest" {
		metadata := newRecoveryMetadata(head, snapshot, targets)
		encoded, err := encodeRecoveryMetadata(metadata)
		if err != nil {
			return Result{}, err
		}
		body += "\n\n" + recoveryPrefix + encoded + " -->"
		result.targets, result.baseline = metadata.observation()
	}
	// GitHub's character limit is conservatively enforced in bytes, including
	// the one root operation marker that PostComment appends.
	if len(body)+len("\n\n")+len(github.CommentMarker(c.key(action), head)) > maxCommentBytes {
		return Result{}, errors.New("request comment exceeds GitHub's size limit")
	}
	receipt, err := c.source.PostComment(ctx, number, head, c.key(action), body)
	result.Receipt = receipt
	if err != nil {
		result.Receipt.Number = number
		result.Receipt.RequestedHead = head
		result.Receipt.Outcome = "indeterminate"
		return result, err
	}
	if receipt.Number != number || receipt.RequestedHead != head || receipt.ObservedHead != head || receipt.Author != c.config.Actors.Writer || receipt.CommentID <= 0 || (receipt.Outcome != "observed" && receipt.Outcome != "duplicate") {
		result.Receipt.Outcome = "indeterminate"
		return result, errors.New("comment receipt does not match the configured writer and requested head")
	}
	if result.Receipt.Outcome == "observed" {
		result.Receipt.Outcome = "requested"
	}
	return result, nil
}

// Builds a namespace-scoped key; the root marker separately binds it to the head.
func (c *Client) key(action string) string {
	return "prow/" + c.config.BudgetNamespace + "/" + action
}

// Records an inapplicable request without claiming that a remote action happened.
func (c *Client) noAction(number int, head, detail string) Result {
	return Result{Receipt: github.Receipt{Number: number, RequestedHead: head, ObservedHead: head, Outcome: "not-applicable"}, Detail: detail, client: c, action: "release"}
}

// noPipelineAction records an inapplicable dispatch without claiming a remote action.
func (c *Client) noPipelineAction(number int, head, detail string) Result {
	result := c.noAction(number, head, detail)
	result.action = "pipeline"
	return result
}

// Reports whether the complete label set includes Prow's hold label.
func hasHold(snapshot github.Snapshot) bool {
	for _, label := range snapshot.Pull.Labels {
		if label == "do-not-merge/hold" {
			return true
		}
	}
	return false
}

// Tests exact trusted actor membership without guessing account privileges.
func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

// Builds a receipt for an existing authenticated operation without posting again.
func (c *Client) duplicate(snapshot github.Snapshot, comment github.Comment, action, head string) Result {
	kind, _, _ := strings.Cut(action, "/")
	return Result{Receipt: github.Receipt{Number: snapshot.Pull.Number, URL: fmt.Sprintf("https://github.com/%s/pull/%d#issuecomment-%d", c.config.Repository, snapshot.Pull.Number, comment.ID), Author: comment.Author, CommentID: comment.ID, RequestedHead: head, ObservedHead: head, Outcome: "duplicate"}, client: c, action: kind}
}
