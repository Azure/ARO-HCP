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
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	github "github.com/Azure/ARO-HCP/tooling/github"
	"github.com/Azure/ARO-HCP/tooling/github/eligibility"
)

// schedulingAnnouncement matches the merge-bot line that selects the second-stage
// jobs and emits the corresponding /test commands for this head.
var schedulingAnnouncement = regexp.MustCompile("(?m)^Scheduling tests matching the `pipeline_run_if_changed` or not excluded by `pipeline_skip_if_only_changed` parameters:\\r?\\n((?:/test [A-Za-z0-9][A-Za-z0-9._-]{0,127}(?:\\r?\\n|$))+)")

// requiredCI classifies required CI evidence without rejecting a pending
// second-stage job the way the hold-release path does.
type requiredCI struct {
	checks  map[string]ciState
	pending []string
	failing []string
	missing []string
}

// classifyRequiredCI reads every required status and the latest check-runs bound
// to this head. Pending check-runs, missing and failing entries are reported, not thrown.
func (c *Client) classifyRequiredCI(snapshot github.Snapshot, latest map[string]github.Status) (requiredCI, error) {
	result := requiredCI{checks: map[string]ciState{}}
	for _, status := range latest {
		if !containsFold(c.config.RequiredChecks, status.Context) {
			continue
		}
		var state string
		switch status.State {
		case "success":
			state = "success"
		case "failure", "error", "timed_out", "cancelled":
			state = "failure"
		case "pending":
			state = "pending"
		default:
			return result, fmt.Errorf("CI %s has unknown state %q", status.Context, status.State)
		}
		if err := mergeRequiredState(result.checks, strings.ToLower(status.Context), state, status.TargetURL); err != nil {
			return result, fmt.Errorf("CI %s: %w", status.Context, err)
		}
	}
	seenChecks := map[int64]github.Check{}
	for _, check := range snapshot.Checks {
		if check.ID <= 0 || check.Name == "" || check.HeadSHA != snapshot.Pull.HeadSHA {
			return result, errors.New("check-run evidence is incomplete or bound to another head")
		}
		if prior, ok := seenChecks[check.ID]; ok {
			if prior != check {
				return result, errors.New("conflicting check-run evidence")
			}
			continue
		}
		seenChecks[check.ID] = check
		if !containsFold(c.config.RequiredChecks, check.Name) {
			continue
		}
		state, err := pendingOrTerminal(check.Status, check.Conclusion)
		if err != nil {
			return result, fmt.Errorf("check %s: %w", check.Name, err)
		}
		if err := mergeRequiredState(result.checks, strings.ToLower(check.Name), state, check.DetailsURL); err != nil {
			return result, fmt.Errorf("check %s: %w", check.Name, err)
		}
	}
	for _, name := range c.config.RequiredChecks {
		state, ok := result.checks[strings.ToLower(name)]
		if !ok {
			result.missing = append(result.missing, name)
			continue
		}
		switch state.state {
		case "pending":
			result.pending = append(result.pending, name)
		case "success":
		default:
			result.failing = append(result.failing, name)
		}
	}
	return result, nil
}

// pendingOrTerminal keeps in-flight checks pending and classifies every known terminal state.
func pendingOrTerminal(status, conclusion string) (string, error) {
	if status == "queued" || status == "in_progress" || status == "pending" || status == "waiting" || status == "requested" {
		if conclusion == "" || conclusion == "stale" {
			return "pending", nil
		}
		return "", fmt.Errorf("check in an in-progress state has conclusion %q", conclusion)
	}
	if status != "completed" {
		return "", fmt.Errorf("check has unknown status %q", status)
	}
	return terminal(conclusion)
}

// pipelineDispatchEligible reports whether this head is waiting on an announced
// second-stage dispatch. It refuses failing, missing, held, unannounced, started
// or already-triggered heads.
func (c *Client) pipelineDispatchEligible(snapshot github.Snapshot) (bool, error) {
	ordered, err := orderedComments(snapshot.Comments)
	if err != nil {
		return false, err
	}
	for _, comment := range ordered {
		if !contains(c.config.Actors.Schedulers, comment.Author) || !schedulingAnnouncement.MatchString(comment.Body) {
			continue
		}
		if err := unedited(comment); err != nil {
			return false, err
		}
	}
	for _, label := range snapshot.Pull.Labels {
		if label == github.HoldLabel {
			return false, errors.New("an active hold blocks pipeline dispatch")
		}
	}
	holds := activeHolds(ordered, snapshot, c.config.Actors)
	for _, hold := range holds {
		if hold.Kind != "" {
			return false, errors.New("an active hold blocks pipeline dispatch")
		}
	}
	latest, err := latestStatuses(snapshot)
	if err != nil {
		return false, fmt.Errorf("incomplete required CI evidence: %w", err)
	}
	states, err := c.classifyRequiredCI(snapshot, latest)
	if err != nil {
		return false, err
	}
	if len(states.failing) > 0 {
		return false, fmt.Errorf("required second-stage check failing: %s", strings.Join(states.failing, ", "))
	}
	if len(states.missing) > 0 {
		return false, fmt.Errorf("required CI missing: %s", strings.Join(states.missing, ", "))
	}
	if len(c.config.PipelineRequiredChecks) > 0 {
		for _, name := range c.config.PipelineRequiredChecks {
			if !requiredSuccess(states, name) {
				return false, fmt.Errorf("pipeline readiness check is not green: %s", name)
			}
		}
	}
	announced, found := hasSchedulingAnnouncement(ordered, c.config.Actors.Schedulers, headTransitionCutoff(snapshot))
	if !found {
		return false, nil
	}
	waiting := pendingAnnouncedRequiredChecks(states.pending, announced)
	if len(waiting) == 0 {
		return false, nil
	}
	for _, announcedJob := range announced {
		if hasRunForAnnouncedJob(snapshot, latest, announcedJob) {
			return false, nil
		}
	}
	return true, nil
}

func mergeRequiredState(states map[string]ciState, key, state, url string) error {
	prior, ok := states[key]
	if !ok {
		states[key] = ciState{state: state, url: url}
		return nil
	}
	if prior.state == state {
		return nil
	}
	if prior.state == "failure" || state == "failure" {
		states[key] = ciState{state: "failure", url: failureOrURL(prior, url)}
		return nil
	}
	if state == "pending" || prior.state == "pending" {
		states[key] = ciState{state: "pending", url: pendingOrURL(prior, url)}
		return nil
	}
	return errors.New("required CI disagrees with commit status")
}

// failureOrURL keeps the failing view's run URL if either view failed, otherwise prefers the non-empty URL.
func failureOrURL(prior ciState, incoming string) string {
	if prior.state == "failure" && prior.url != "" {
		return prior.url
	}
	if incoming != "" {
		return incoming
	}
	return prior.url
}

// pendingOrURL prefers the pending view's run URL if either view is pending, otherwise prefers the non-empty URL.
func pendingOrURL(prior ciState, incoming string) string {
	if prior.state == "pending" && prior.url != "" {
		return prior.url
	}
	if incoming != "" {
		return incoming
	}
	return prior.url
}

// requiredSuccess reports whether one configured readiness check is green.
func requiredSuccess(states requiredCI, name string) bool {
	state, ok := states.checks[strings.ToLower(name)]
	return ok && state.state == "success"
}

// activeHolds replays current-head holds for dispatch protection.
func activeHolds(ordered []github.Comment, snapshot github.Snapshot, actors Actors) []eligibility.ActiveHold {
	commits := make(map[string]bool, len(snapshot.Commits))
	for _, sha := range snapshot.Commits {
		commits[sha] = true
	}
	holds, _, err := eligibility.ActiveHoldsAfterPushes(ordered, commits, eligibility.Actors{
		Writer:      actors.Writer,
		RetryBots:   actors.RetryBots,
		Controllers: actors.Controllers,
		Strict:      true,
	}, snapshot.Pull.HeadSHA, snapshot.HeadPushes)
	if err != nil {
		return []eligibility.ActiveHold{{Kind: "ambiguous"}}
	}
	return holds
}

// headTransitionCutoff picks the boundary an announcement must follow: the newest force-push to this head if
// one is recorded, else this head's committer time. An announcement older than the head's last transition is
// for a stale revision.
func headTransitionCutoff(snapshot github.Snapshot) time.Time {
	cutoff := snapshot.CommitTime
	for _, push := range snapshot.HeadPushes {
		created, err := time.Parse(time.RFC3339, push.CreatedAt)
		if err != nil || push.SHA != snapshot.Pull.HeadSHA {
			continue
		}
		if created.After(cutoff) {
			cutoff = created
		}
	}
	return cutoff
}

// hasSchedulingAnnouncement binds scheduler output to this head and returns the announced jobs.
func hasSchedulingAnnouncement(ordered []github.Comment, schedulers []string, cutoff time.Time) ([]string, bool) {
	if cutoff.IsZero() {
		return nil, false
	}
	for _, comment := range ordered {
		if !contains(schedulers, comment.Author) {
			continue
		}
		created, err := time.Parse(time.RFC3339, comment.CreatedAt)
		if err != nil || created.Before(cutoff) {
			continue
		}
		matches := schedulingAnnouncement.FindStringSubmatch(comment.Body)
		if matches == nil {
			continue
		}
		var jobs []string
		for _, line := range strings.Split(matches[1], "\n") {
			line = strings.TrimRight(line, "\r")
			job, ok := strings.CutPrefix(line, "/test ")
			if !ok {
				break
			}
			job = strings.TrimSpace(job)
			if job == "" {
				break
			}
			jobs = append(jobs, job)
		}
		if len(jobs) > 0 {
			return jobs, true
		}
	}
	return nil, false
}

// pendingAnnouncedRequiredChecks keeps announced jobs whose required context is pending. The
// announcement names the job; the required context is its ci/prow/<job> form.
func pendingAnnouncedRequiredChecks(pending, announced []string) []string {
	waiting := make([]string, 0, len(announced))
	lowerPending := make(map[string]struct{}, len(pending))
	for _, name := range pending {
		lowerPending[strings.ToLower(name)] = struct{}{}
	}
	for _, job := range announced {
		if _, ok := lowerPending[announcedJobContext(job)]; !ok {
			continue
		}
		waiting = append(waiting, job)
	}
	return waiting
}

// announcedJobContext maps a trusted /test job to its required context name.
func announcedJobContext(job string) string {
	return "ci/prow/" + strings.ToLower(job)
}

// hasRunForAnnouncedJob detects started checks and canonical runs for the proposal's repository and base.
// Status evidence is judged only from the newest status per context: an older run URL that the scheduler
// already superseded with a fresh, URL-less pending placeholder must not block dispatch forever.
func hasRunForAnnouncedJob(snapshot github.Snapshot, latest map[string]github.Status, job string) bool {
	context := announcedJobContext(job)
	jobName := "pull-ci-" + strings.ReplaceAll(snapshot.Pull.BaseRepo, "/", "-") + "-" + strings.ReplaceAll(snapshot.Pull.BaseRef, "/", "-") + "-" + job
	for _, check := range snapshot.Checks {
		if strings.EqualFold(check.Name, context) && (check.Status == "in_progress" || check.Status == "completed") {
			return true
		}
		if match := prowRun.FindStringSubmatch(check.DetailsURL); match != nil && check.ID > 0 && check.HeadSHA == snapshot.Pull.HeadSHA && strings.EqualFold(match[3], jobName) {
			return true
		}
	}
	status, ok := latest[strings.ToLower(context)]
	if !ok {
		return false
	}
	if status.State == "success" {
		return true
	}
	if match := prowRun.FindStringSubmatch(status.TargetURL); match != nil && strings.EqualFold(match[3], jobName) {
		return true
	}
	return false
}
