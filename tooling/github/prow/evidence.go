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

package prow

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	github "github.com/Azure/ARO-HCP/tooling/github"
	"github.com/Azure/ARO-HCP/tooling/github/eligibility"
)

var (
	commandLine = regexp.MustCompile(`(?m)^[ \t]*/[^\r\n]*`)
	prowRun     = regexp.MustCompile(`^https://prow\.ci\.openshift\.org/view/gs/([a-z0-9][a-z0-9._-]{1,61}[a-z0-9])/((?:pr-logs/pull/[A-Za-z0-9][A-Za-z0-9_.-]*/[1-9][0-9]*|logs)/([A-Za-z0-9][A-Za-z0-9_.-]*)/([1-9][0-9]*))/?$`)
)

// Parses complete timestamps and rejects edits to command-bearing metadata.
func unedited(comment github.Comment) error {
	created, err := time.Parse(time.RFC3339, comment.CreatedAt)
	if err != nil {
		return errors.New("comment creation time is unavailable")
	}
	updated, err := time.Parse(time.RFC3339, comment.UpdatedAt)
	if err != nil || !created.Equal(updated) {
		return errors.New("edited or ambiguous command metadata")
	}
	return nil
}

// Orders unique comments before replay, refusing conflicting pagination evidence.
func orderedComments(comments []github.Comment) ([]github.Comment, error) {
	seen := map[int64]github.Comment{}
	ordered := make([]github.Comment, 0, len(comments))
	for _, comment := range comments {
		if comment.ID <= 0 {
			return nil, errors.New("comment identity is missing")
		}
		if prior, ok := seen[comment.ID]; ok {
			if prior != comment {
				return nil, errors.New("conflicting duplicate comment evidence")
			}
			continue
		}
		if _, err := time.Parse(time.RFC3339, comment.CreatedAt); err != nil {
			return nil, errors.New("comment creation time is unavailable")
		}
		seen[comment.ID] = comment
		ordered = append(ordered, comment)
	}
	sort.Slice(ordered, func(i, j int) bool {
		left, _ := time.Parse(time.RFC3339, ordered[i].CreatedAt)
		right, _ := time.Parse(time.RFC3339, ordered[j].CreatedAt)
		if left.Equal(right) {
			return ordered[i].ID < ordered[j].ID
		}
		return left.Before(right)
	})
	return ordered, nil
}

// Verifies that the active retry holds are superseded or that current CI permits cancellation.
func (c *Client) releaseEligible(ctx context.Context, snapshot github.Snapshot, request HoldRequest) (bool, error) {
	active, pending, err := c.retryHolds(snapshot)
	if err != nil || pending {
		return pending, err
	}
	if request.SupersededOnly {
		for _, hold := range active {
			if hold.SHA == snapshot.Pull.HeadSHA {
				return false, errors.New("retry hold names the current head")
			}
		}
		return false, nil
	}
	states, err := c.ci(snapshot, request.RequireAllCIGreen)
	if err != nil {
		return false, err
	}
	for name, state := range states.statuses {
		if err := verifyReleaseSuccess(name, state, request.RequireProwRuns, snapshot.Pull); err != nil {
			return false, err
		}
	}
	for name, state := range states.checks {
		if err := verifyReleaseSuccess(name, state, request.RequireProwRuns, snapshot.Pull); err != nil {
			return false, err
		}
	}
	if verify := request.VerifySupersededRevision; verify != nil {
		for _, hold := range active {
			if hold.SHA == request.ExpectedHead {
				return false, errors.New("retry hold names the current head")
			}
			if err := verify(ctx, hold.SHA); err != nil {
				return false, fmt.Errorf("verify repair of held revision %s: %w", hold.SHA, err)
			}
		}
	}
	return false, nil
}

// Checks for positive current-head evidence and, when requested, an actual presubmit run.
func verifyReleaseSuccess(name string, state ciState, requireRun bool, pull github.PullRequest) error {
	if state.state != "success" {
		return fmt.Errorf("hold release requires positive current-head CI for %s", name)
	}
	if requireRun && strings.HasPrefix(name, "ci/prow/") && matchingPresubmitRun(pull, name, state.url) == nil {
		return fmt.Errorf("hold release requires a passing Prow run for %s", name)
	}
	return nil
}

// matchingPresubmitRun matches the run URL to the pull request and check context.
func matchingPresubmitRun(pull github.PullRequest, name, url string) []string {
	run := prowRun.FindStringSubmatch(url)
	prefix := fmt.Sprintf("pr-logs/pull/%s/%d/", strings.ReplaceAll(pull.BaseRepo, "/", "_"), pull.Number)
	job := "pull-ci-" + strings.ReplaceAll(pull.BaseRepo, "/", "-") + "-" + pull.BaseRef + "-" + strings.TrimPrefix(name, "ci/prow/")
	if run == nil || !strings.HasPrefix(run[2], prefix) || run[3] != job {
		return nil
	}
	return run
}

// Maps the configured Prow actors to strict hold replay rules.
func (c *Client) holdActors() eligibility.Actors {
	return eligibility.Actors{
		Writer:      c.config.Actors.Writer,
		RetryBots:   c.config.Actors.RetryBots,
		Controllers: c.config.Actors.Controllers,
		Strict:      true,
	}
}

// holdLabelID verifies the current hold was applied by a trusted Prow controller.
func (c *Client) holdLabelID(snapshot github.Snapshot) (int64, error) {
	id, err := eligibility.TrustedHoldLabelID(snapshot.HoldEvents, c.holdActors())
	if err != nil {
		return 0, err
	}
	if id == 0 {
		return 0, errors.New("hold label was not applied by a trusted controller")
	}
	return id, nil
}

// holdCancellation identifies the most recent authenticated request for a label application.
type holdCancellation struct {
	ID   int64
	Time time.Time
}

// staleHoldReplay excludes this publisher's unapplied requests for the still-active label.
// Other requests and all hold commands remain in the replay to protect new and human holds.
func (c *Client) staleHoldReplay(snapshot github.Snapshot, labelID int64) (github.Snapshot, holdCancellation, error) {
	key := c.key(fmt.Sprintf("release/%d", labelID))
	prefix := "<!-- aro-hcp-github:" + key
	var filtered []github.Comment
	var last holdCancellation
	for i, comment := range snapshot.Comments {
		before, suffix, found := strings.Cut(comment.Body, prefix)
		if comment.Author != c.config.Actors.Writer || !found || (!strings.HasPrefix(suffix, ":") && !strings.HasPrefix(suffix, "/")) {
			if filtered != nil {
				filtered = append(filtered, comment)
			}
			continue
		}
		retry, headMarker, ok := strings.Cut(suffix, ":")
		head := strings.TrimSuffix(headMarker, " -->")
		commands := commandLine.FindAllString(comment.Body, -1)
		if !ok || !shaPattern.MatchString(head) || !strings.HasSuffix(before, "\n\n") ||
			prefix+suffix != github.CommentMarker(key+retry, head) || strings.Count(comment.Body, "<!-- aro-hcp-github:") != 1 ||
			len(commands) != 1 || commands[0] != "/hold cancel" || comment.ID <= 0 || unedited(comment) != nil {
			return github.Snapshot{}, holdCancellation{}, errors.New("invalid hold cancellation receipt")
		}
		if retry != "" {
			previous, err := strconv.ParseInt(strings.TrimPrefix(retry, "/"), 10, 64)
			if err != nil || previous <= 0 {
				return github.Snapshot{}, holdCancellation{}, errors.New("invalid previous cancellation ID")
			}
		}
		at, err := time.Parse(time.RFC3339, comment.CreatedAt)
		if err != nil {
			return github.Snapshot{}, holdCancellation{}, fmt.Errorf("parse cancellation time: %w", err)
		}
		if last.ID == 0 || at.After(last.Time) || (at.Equal(last.Time) && comment.ID > last.ID) {
			last = holdCancellation{ID: comment.ID, Time: at}
		}
		if filtered == nil {
			filtered = make([]github.Comment, 0, len(snapshot.Comments)-1)
			filtered = append(filtered, snapshot.Comments[:i]...)
		}
	}
	if filtered != nil {
		snapshot.Comments = filtered
	}
	return snapshot, last, nil
}

// Replays Prow commands to identify the active retry-exhaustion holds.
func (c *Client) retryHolds(snapshot github.Snapshot) ([]eligibility.ActiveHold, bool, error) {
	if !hasHold(snapshot) {
		return nil, false, errors.New("hold label is absent")
	}
	ordered, err := orderedComments(snapshot.Comments)
	if err != nil {
		return nil, false, err
	}
	for _, comment := range ordered {
		if _, ok := eligibility.CommandKind(comment.Body); !ok {
			continue
		}
		holdCommands := 0
		for _, line := range strings.Split(comment.Body, "\n") {
			if _, ok := eligibility.CommandKind(line); ok {
				holdCommands++
			}
		}
		if comment.Author == "" || unedited(comment) != nil || holdCommands != 1 {
			return nil, false, errors.New("hold command metadata is edited, missing or ambiguous")
		}
	}
	commits := make(map[string]bool, len(snapshot.Commits))
	for _, sha := range snapshot.Commits {
		commits[sha] = true
	}
	actors := c.holdActors()
	active, pending, err := eligibility.ActiveHoldsAfterPushes(ordered, commits, actors, snapshot.Pull.HeadSHA, snapshot.HeadPushes)
	if err != nil {
		return nil, false, err
	}
	if len(active) == 0 && pending {
		return nil, true, nil
	}
	if len(active) == 0 {
		return nil, false, errors.New("hold label has no active command provenance")
	}
	for _, hold := range active {
		if hold.Kind != "retry-exhaustion" {
			return nil, false, errors.New("human, unknown or unexplained hold cannot be recovered")
		}
	}
	return active, false, nil
}

// proposalRetryTargets observes failed Prow runs without selecting a job. Prow
// excludes optional jobs when it handles the required-check retry command.
func proposalRetryTargets(snapshot github.Snapshot) (map[string]bool, error) {
	latest, err := latestStatuses(snapshot)
	if err != nil {
		return nil, err
	}
	targets := map[string]bool{}
	for _, status := range latest {
		name := strings.ToLower(status.Context)
		if !strings.HasPrefix(name, "ci/prow/") {
			continue
		}
		// Queued jobs can lack a run URL. Only the pipeline placeholder is idle.
		if status.State == "skipped" || (status.State == "pending" && status.TargetURL == "" &&
			status.Description == "Waiting for pipeline condition to trigger this job") {
			continue
		}
		if err := addHeldRetryTarget(targets, snapshot.Pull, "status", name, status.State, status.TargetURL); err != nil {
			return nil, err
		}
	}
	for _, check := range snapshot.Checks {
		if !strings.HasPrefix(check.Name, "ci/prow/") {
			continue
		}
		if check.Status != "completed" {
			return nil, fmt.Errorf("check %s has not completed: %w", check.Name, ErrNotEligible)
		}
		if check.Conclusion == "skipped" || check.Conclusion == "neutral" {
			continue
		}
		if err := addHeldRetryTarget(targets, snapshot.Pull, "check", check.Name, check.Conclusion, check.DetailsURL); err != nil {
			return nil, err
		}
	}
	return targets, nil
}

// Adds one failed run to the observation baseline without choosing a Prow job.
func addHeldRetryTarget(targets map[string]bool, pull github.PullRequest, kind, name, state, targetURL string) error {
	state, err := terminal(state)
	if err != nil {
		return fmt.Errorf("CI %s is not settled: %w", name, ErrNotEligible)
	}
	if state != "failure" {
		return nil
	}
	if run := matchingPresubmitRun(pull, name, targetURL); run != nil {
		targets[targetKey(kind, name, run[1]+"/"+run[3])] = true
		return nil
	}
	return fmt.Errorf("failed Prow CI %s has no canonical run: %w", name, ErrNotEligible)
}

// ciState retains terminal evidence and its actual current failure URL.
type ciState struct {
	state string
	url   string
}

// Selects current commit statuses without discarding history needed for baselines.
func latestStatuses(snapshot github.Snapshot) (map[string]github.Status, error) {
	latest := map[string]github.Status{}
	seenStatuses := map[int64]github.Status{}
	for _, status := range snapshot.Statuses {
		created, err := time.Parse(time.RFC3339, status.CreatedAt)
		if status.ID <= 0 || status.Context == "" || err != nil {
			return nil, errors.New("incomplete commit-status evidence")
		}
		if prior, ok := seenStatuses[status.ID]; ok && prior != status {
			return nil, errors.New("conflicting commit-status evidence")
		}
		seenStatuses[status.ID] = status
		key := strings.ToLower(status.Context)
		prior, ok := latest[key]
		priorTime, _ := time.Parse(time.RFC3339, prior.CreatedAt)
		if !ok || created.After(priorTime) || (created.Equal(priorTime) && status.ID > prior.ID) {
			latest[key] = status
		}
	}
	return latest, nil
}

// ciStates separates exact check-run entries from case-insensitive statuses.
type ciStates struct {
	checks   map[string]ciState
	statuses map[string]ciState
}

// Classifies required CI and optionally rejects non-green optional checks without counting them as required evidence.
func (c *Client) ci(snapshot github.Snapshot, requireAllCI bool) (ciStates, error) {
	latest, err := latestStatuses(snapshot)
	if err != nil {
		return ciStates{}, err
	}
	result := ciStates{checks: map[string]ciState{}, statuses: map[string]ciState{}}
	for _, status := range latest {
		if !containsFold(c.config.RequiredChecks, status.Context) {
			if requireAllCI && !strings.EqualFold(status.Context, "tide") && status.State != "success" {
				return ciStates{}, fmt.Errorf("status %s is %s", status.Context, status.State)
			}
			continue
		}
		state, err := terminal(status.State)
		if err != nil {
			return ciStates{}, fmt.Errorf("CI %s: %w", status.Context, err)
		}
		result.statuses[strings.ToLower(status.Context)] = ciState{state: state, url: status.TargetURL}
	}
	seenChecks := map[int64]github.Check{}
	for _, check := range snapshot.Checks {
		if check.ID <= 0 || check.Name == "" || check.HeadSHA != snapshot.Pull.HeadSHA {
			return ciStates{}, errors.New("incomplete or old-head check evidence")
		}
		if prior, ok := seenChecks[check.ID]; ok {
			if prior != check {
				return ciStates{}, errors.New("conflicting check-run evidence")
			}
			continue
		}
		seenChecks[check.ID] = check
		if !contains(c.config.RequiredChecks, check.Name) {
			if requireAllCI && !strings.EqualFold(check.Name, "tide") &&
				(check.Status != "completed" || (check.Conclusion != "success" && check.Conclusion != "neutral" && check.Conclusion != "skipped")) {
				return ciStates{}, fmt.Errorf("check %s is not green", check.Name)
			}
			continue
		}
		if check.Status != "completed" {
			return ciStates{}, errors.New("CI is pending or unknown")
		}
		state, err := terminal(check.Conclusion)
		if err != nil {
			return ciStates{}, err
		}
		if prior, ok := result.checks[check.Name]; ok && (prior.state != state || prior.url != check.DetailsURL) {
			return ciStates{}, errors.New("ambiguous CI runs for the same check name")
		}
		result.checks[check.Name] = ciState{state: state, url: check.DetailsURL}
	}
	for _, name := range c.config.RequiredChecks {
		if _, ok := result.checks[name]; ok {
			continue
		}
		if _, ok := result.statuses[strings.ToLower(name)]; !ok {
			return ciStates{}, errors.New("required CI check is missing")
		}
	}
	return result, nil
}

// Classifies only known terminal states; skipped and neutral are not success.
func terminal(state string) (string, error) {
	switch state {
	case "success":
		return "success", nil
	case "failure", "error", "timed_out", "cancelled", "action_required", "startup_failure":
		return "failure", nil
	default:
		return "", errors.New("CI is pending, unknown or not positive")
	}
}

// Validates diagnosis links and retains exact current context, bucket and job targets.
func (c *Client) retestEligible(snapshot github.Snapshot, request RetestRequest) (map[string]bool, error) {
	states, err := c.ci(snapshot, false)
	if err != nil {
		return nil, err
	}
	failure := prowRun.FindStringSubmatch(request.FailureURL)
	comparison := prowRun.FindStringSubmatch(request.ComparisonURL)
	if failure == nil || comparison == nil || failure[1] != comparison[1] || failure[3] != comparison[3] || failure[4] == comparison[4] {
		return nil, errors.New("failure and comparison must be distinct canonical Prow runs of the same bucket and job")
	}
	if request.Job != "" && request.Job != failure[3] {
		return nil, errors.New("named job must match the diagnosed failure")
	}
	targets := map[string]bool{}
	matched := false
	for _, name := range c.config.RequiredChecks {
		candidates := []struct {
			state      ciState
			targetName string
			kind       string
		}{}
		if state, ok := states.checks[name]; ok {
			candidates = append(candidates, struct {
				state      ciState
				targetName string
				kind       string
			}{state: state, targetName: name, kind: "check"})
		}
		if state, ok := states.statuses[strings.ToLower(name)]; ok {
			candidates = append(candidates, struct {
				state      ciState
				targetName string
				kind       string
			}{state: state, targetName: strings.ToLower(name), kind: "status"})
		}
		for _, candidate := range candidates {
			if candidate.state.state != "failure" || request.Job != "" && candidate.state.url != request.FailureURL {
				continue
			}
			if run := prowRun.FindStringSubmatch(candidate.state.url); run != nil {
				targets[targetKey(candidate.kind, candidate.targetName, run[1]+"/"+run[3])] = true
			}
			if candidate.state.url == request.FailureURL {
				matched = true
			}
		}
	}
	if !matched {
		return nil, errors.New("failure URL must identify a current failing required check")
	}
	return targets, nil
}

// runIdentity binds an evidence name to a canonical Prow job/run identity.
type runIdentity struct {
	name     string
	identity string
	job      string
	status   bool
}

// Collects canonical run identities without treating a new status ID as a run.
func runs(snapshot github.Snapshot) []runIdentity {
	var result []runIdentity
	for _, status := range snapshot.Statuses {
		if match := prowRun.FindStringSubmatch(status.TargetURL); match != nil && status.ID > 0 {
			result = append(result, runIdentity{name: strings.ToLower(status.Context), identity: match[1] + "/" + match[2], job: match[1] + "/" + match[3], status: true})
		}
	}
	for _, check := range snapshot.Checks {
		if match := prowRun.FindStringSubmatch(check.DetailsURL); match != nil && check.ID > 0 && check.HeadSHA == snapshot.Pull.HeadSHA {
			result = append(result, runIdentity{name: check.Name, identity: match[1] + "/" + match[2], job: match[1] + "/" + match[3]})
		}
	}
	return result
}

// targetKey binds a kind, context and job into one observation target.
func targetKey(kind, name, job string) string {
	return kind + ":" + name + "\x00" + job
}

// splitTargetKey accepts only recognized kind prefixes; other labels are legacy.
func splitTargetKey(key string) (kind, name, job string) {
	label, job, _ := strings.Cut(key, "\x00")
	switch {
	case strings.HasPrefix(label, "status:"):
		return "status", strings.TrimPrefix(label, "status:"), job
	case strings.HasPrefix(label, "check:"):
		return "check", strings.TrimPrefix(label, "check:"), job
	case strings.HasPrefix(label, "legacy:"):
		return "legacy", strings.TrimPrefix(label, "legacy:"), job
	default:
		return "", label, job
	}
}

// targetMatchesRun preserves exact check names and case-insensitive statuses.
func targetMatchesRun(targets map[string]bool, run runIdentity) bool {
	kind := "check"
	if run.status {
		kind = "status"
	}
	if targets[targetKey(kind, run.name, run.job)] {
		return true
	}
	if targets["legacy:"+run.name+"\x00"+run.job] {
		return true
	}
	legacy := run.name + "\x00" + run.job
	if targets[legacy] && !run.status {
		if targetKind, _, _ := splitTargetKey(legacy); targetKind == "" {
			return true
		}
	}
	if !run.status {
		return false
	}
	for target := range targets {
		targetKind, context, job := splitTargetKey(target)
		if job != run.job {
			continue
		}
		if (targetKind == "" || targetKind == "status" || targetKind == "legacy") && strings.EqualFold(context, run.name) {
			return true
		}
	}
	return false
}

// Reconstructs only the originally diagnosed context, bucket and job from trusted
// comment metadata and exact run history. Missing historical context stays unobservable.
func (c *Client) priorTargets(snapshot github.Snapshot, body, job string) (map[string]bool, error) {
	failureURL := ""
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "Failure: ") {
			if failureURL != "" {
				return nil, errors.New("ambiguous prior failure metadata")
			}
			failureURL = strings.TrimPrefix(line, "Failure: ")
		}
	}
	failure := prowRun.FindStringSubmatch(failureURL)
	if failure == nil || (job != "" && failure[3] != job) {
		return nil, errors.New("prior recovery lacks a matching canonical failure URL")
	}
	targets := map[string]bool{}
	for _, run := range runs(snapshot) {
		if run.identity != failure[1]+"/"+failure[2] {
			continue
		}
		matched := contains(c.config.RequiredChecks, run.name)
		if run.status {
			matched = containsFold(c.config.RequiredChecks, run.name)
		}
		if matched {
			kind := "check"
			if run.status {
				kind = "status"
			}
			targets[targetKey(kind, run.name, run.job)] = true
		}
	}
	return targets, nil
}

// Finds an existing budget operation, resolving named trigger aliases only through
// trusted configuration. Edited or malformed metadata never permits another write.
func (c *Client) prior(snapshot github.Snapshot, action, head string) (Result, bool, error) {
	ordered, err := orderedComments(snapshot.Comments)
	if err != nil {
		return Result{}, false, err
	}
	prefix := "<!-- aro-hcp-github:" + c.key(action) + ":"
	marker := github.CommentMarker(c.key(action), head)
	kind, _, _ := strings.Cut(action, "/")
	var found *github.Comment
	for _, comment := range ordered {
		if comment.Author != c.config.Actors.Writer || !strings.Contains(comment.Body, prefix) {
			continue
		}
		if err := unedited(comment); err != nil {
			return Result{}, false, err
		}
		markerAt := strings.Index(comment.Body, prefix)
		markerText := comment.Body[markerAt:]
		markerHead := strings.TrimSuffix(strings.TrimPrefix(markerText, prefix), " -->")
		if !shaPattern.MatchString(markerHead) || markerText != github.CommentMarker(c.key(action), markerHead) || strings.Count(comment.Body, "<!-- aro-hcp-github:") != 1 || !strings.HasSuffix(comment.Body, "\n\n"+markerText) {
			return Result{}, false, errors.New("ambiguous operation marker")
		}
		if markerText != marker {
			continue
		}
		commands := commandLine.FindAllString(comment.Body, -1)
		valid := len(commands) == 1 && ((kind == "release" && commands[0] == "/hold cancel") || (action == "retest" && (commands[0] == "/retest-required" || strings.HasPrefix(commands[0], "/test ") && namePattern.MatchString(strings.TrimPrefix(commands[0], "/test ")))) || (action == "pipeline" && c.config.PipelineTrigger != "" && commands[0] == "/"+c.config.PipelineTrigger))
		if !valid || !strings.HasSuffix(comment.Body, "\n\n"+marker) || found != nil {
			return Result{}, false, errors.New("ambiguous or duplicate operation metadata")
		}
		copy := comment
		found = &copy
	}
	if found == nil {
		return Result{}, false, nil
	}
	result := c.duplicate(snapshot, *found, action, head)
	result.baseline = map[string]bool{}
	result.targets = map[string]bool{}
	if action == "retest" {
		command := commandLine.FindAllString(found.Body, -1)[0]
		job := ""
		if command != "/retest-required" {
			alias := strings.TrimPrefix(command, "/test ")
			for canonical, configured := range c.config.JobTriggers {
				if configured == alias {
					if job != "" {
						return Result{}, false, errors.New("ambiguous prior Prow trigger alias")
					}
					job = canonical
				}
			}
			if job == "" {
				return Result{}, false, errors.New("unknown prior Prow trigger alias")
			}
		}
		metadata, present, err := decodeRecoveryMetadata(found.Body, marker, head, job)
		if err != nil {
			return Result{}, false, err
		}
		if present {
			result.targets, result.baseline = metadata.observation()
		} else {
			// Legacy comments still consume the budget. Without an original
			// baseline, runs already visible now cannot prove execution.
			result.targets, err = c.priorTargets(snapshot, found.Body, job)
			if err != nil {
				return Result{}, false, err
			}
			jobs := map[string]bool{}
			for target := range result.targets {
				_, job, _ := strings.Cut(target, "\x00")
				jobs[job] = true
			}
			for _, run := range runs(snapshot) {
				if jobs[run.job] {
					result.baseline[run.identity] = true
				}
			}
		}
	}
	return result, true, nil
}

// containsFold reports whether roster contains value case-insensitively.
func containsFold(roster []string, value string) bool {
	for _, entry := range roster {
		if strings.EqualFold(entry, value) {
			return true
		}
	}
	return false
}
