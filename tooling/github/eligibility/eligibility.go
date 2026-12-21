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

// Package policy holds the proposal eligibility rules shared by the automation
// CLIs: hold replay, hold-label provenance and failing-check classification.
package eligibility

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Azure/ARO-HCP/tooling/github"
)

// Actors and labels shared by the ARO-HCP automation bots.
const (
	Robot     = "aro-hcp-robot[bot]"
	MergeBot  = "openshift-merge-bot[bot]"
	ProwBot   = "openshift-ci[bot]"
	HoldLabel = "do-not-merge/hold"
)

// Actors is the caller-trusted roster for hold replay.
type Actors struct {
	Writer      string
	RetryBots   []string
	Controllers []string
	// Strict rejects an untrusted cross-author cancellation of a retry hold
	// instead of ignoring it.
	Strict bool
}

// DefaultActors returns the ARO-HCP automation roster.
func DefaultActors() Actors {
	return Actors{Writer: Robot, RetryBots: []string{MergeBot}, Controllers: []string{ProwBot, MergeBot}}
}

// ErrEvidenceIncomplete reports evidence that cannot support a decision.
var ErrEvidenceIncomplete = errors.New("remote evidence is incomplete")

var (
	retryHoldPattern = regexp.MustCompile(`^/hold\s*\n\s*\nRevision ([0-9a-f]{40}) was retested ([1-9][0-9]*) times: holding\s*$`)
	holdCommand      = regexp.MustCompile(`(?im)^/hold(?:[ \t][^\r\n]*)?\r?$`)
	cancelCommand    = regexp.MustCompile(`(?im)^/(?:remove-hold|hold[ \t]+cancel|unhold)(?:[ \t][^\r\n]*)?\r?$`)
)

// ActiveHold is one hold command still in force.
type ActiveHold struct {
	CommentID int64
	Author    string
	Kind      string
	SHA       string
	// Superseded marks a retry hold whose revision the trusted writer has since replaced by force-push.
	Superseded bool
}

// ActiveHolds replays hold and cancel commands in chronological order.
//
// A cancellation clears the author's own holds, and the two trusted bots may
// clear an evidenced merge-bot retry hold. Any other cross-author cancellation
// is ignored, so a bot cannot release a human hold.
func ActiveHolds(comments []github.Comment, commits map[string]bool) ([]ActiveHold, bool, error) {
	return ActiveHoldsWithActors(comments, commits, DefaultActors())
}

// ActiveHoldsWithActors replays hold commands with an explicit trusted roster.
func ActiveHoldsWithActors(comments []github.Comment, commits map[string]bool, actors Actors) ([]ActiveHold, bool, error) {
	return ActiveHoldsAfterPushes(comments, commits, actors, "", nil)
}

// ActiveHoldsAfterPushes replays hold commands like ActiveHoldsWithActors and also classifies as a retry hold one
// whose revision is no longer a commit in the pull request, when the trusted writer replaced the head by
// force-push after the hold. Every force-push after the hold must be the writer's, and the latest must have
// produced head. Without a head or any pushes it behaves exactly like ActiveHoldsWithActors.
func ActiveHoldsAfterPushes(comments []github.Comment, commits map[string]bool, actors Actors, head string, pushes []github.HeadPush) ([]ActiveHold, bool, error) {
	seen := map[int64]github.Comment{}
	ordered := make([]github.Comment, 0, len(comments))
	for _, comment := range comments {
		if comment.ID <= 0 {
			return nil, false, fmt.Errorf("%w: comment identity is missing", ErrEvidenceIncomplete)
		}
		if existing, duplicate := seen[comment.ID]; duplicate {
			if existing != comment {
				return nil, false, errors.New("conflicting duplicate comment evidence")
			}
			continue
		}
		seen[comment.ID] = comment
		ordered = append(ordered, comment)
	}
	sort.SliceStable(ordered, func(left, right int) bool {
		leftTime, err := parseTime(ordered[left].CreatedAt)
		if err != nil {
			return false
		}
		rightTime, err := parseTime(ordered[right].CreatedAt)
		if err != nil {
			return true
		}
		if leftTime.Equal(rightTime) {
			return ordered[left].ID < ordered[right].ID
		}
		return leftTime.Before(rightTime)
	})
	var active []ActiveHold
	cancellationPending := false
	for _, comment := range ordered {
		if _, err := parseTime(comment.CreatedAt); err != nil {
			return nil, false, err
		}
		command, ok := CommandKind(comment.Body)
		if !ok {
			continue
		}
		if comment.Author == "" {
			return nil, false, fmt.Errorf("%w: hold command author is unavailable", ErrEvidenceIncomplete)
		}
		edited, err := isEdited(comment)
		if err != nil {
			return nil, false, err
		}
		retry := retryHoldPattern.FindStringSubmatch(comment.Body)
		trustedRetry := containsActor(actors.RetryBots, comment.Author) && !edited && command == "hold" && retry != nil
		knownRetry := trustedRetry && commits[retry[1]]
		superseded := false
		if trustedRetry && !knownRetry {
			var err error
			if superseded, err = supersededByWriter(comment, head, pushes, actors.Writer); err != nil {
				return nil, false, err
			}
		}
		if command == "cancel" && !edited {
			remaining := make([]ActiveHold, 0, len(active))
			for _, hold := range active {
				own := hold.Author == comment.Author
				botRetry := (comment.Author == actors.Writer || containsActor(actors.RetryBots, comment.Author)) && hold.Kind == "retry-exhaustion"
				if own || botRetry {
					cancellationPending = cancellationPending || botRetry
					continue
				}
				if actors.Strict && hold.Kind == "retry-exhaustion" {
					return nil, false, errors.New("untrusted cross-author cancellation may already be pending")
				}
				remaining = append(remaining, hold)
			}
			active = remaining
			continue
		}
		kind := "human"
		switch {
		case knownRetry || superseded:
			kind = "retry-exhaustion"
		case comment.Author == actors.Writer || containsActor(actors.RetryBots, comment.Author) || edited:
			kind = "unexplained"
		}
		hold := ActiveHold{CommentID: comment.ID, Author: comment.Author, Kind: kind, Superseded: superseded}
		if knownRetry || superseded {
			hold.SHA = retry[1]
		}
		active = append(active, hold)
	}
	return active, cancellationPending && len(active) == 0, nil
}

// supersededByWriter reports whether the trusted writer replaced the head by force-push after the hold comment.
// A force-push by anyone else at or after the hold voids it, and the latest force-push must have produced head.
// GitHub timestamps have one-second precision, so a push in the same second as the hold cannot be shown to come
// after it: by anyone else it voids the hold, and by the writer it is not evidence of supersession.
func supersededByWriter(hold github.Comment, head string, pushes []github.HeadPush, writer string) (bool, error) {
	if head == "" || writer == "" || len(pushes) == 0 {
		return false, nil
	}
	held, err := parseTime(hold.CreatedAt)
	if err != nil {
		return false, err
	}
	var latest github.HeadPush
	var latestTime time.Time
	found := false
	for _, push := range pushes {
		created, err := parseTime(push.CreatedAt)
		if err != nil {
			return false, err
		}
		if created.Before(held) {
			continue
		}
		if !containsActor([]string{writer}, push.Actor) {
			return false, nil
		}
		if !created.After(held) {
			continue
		}
		if !found || created.After(latestTime) || (created.Equal(latestTime) && push.ID > latest.ID) {
			latest, latestTime, found = push, created, true
		}
	}
	return found && latest.SHA == head, nil
}

// CommandKind reports whether a comment is a hold or cancel command.
func CommandKind(body string) (string, bool) {
	switch {
	case cancelCommand.MatchString(body):
		return "cancel", true
	case holdCommand.MatchString(body):
		return "hold", true
	default:
		return "", false
	}
}

// TrustedHoldLabel reports whether the current hold label was set by a trusted
// Prow controller, using the latest label event.
func TrustedHoldLabel(events []github.HoldEvent) (bool, error) {
	return TrustedHoldLabelWithActors(events, DefaultActors())
}

// TrustedHoldLabelWithActors reports a trusted controller label with an explicit roster.
func TrustedHoldLabelWithActors(events []github.HoldEvent, actors Actors) (bool, error) {
	id, err := TrustedHoldLabelID(events, actors)
	return id != 0, err
}

// TrustedHoldLabelID returns the latest trusted application of the hold label.
func TrustedHoldLabelID(events []github.HoldEvent, actors Actors) (int64, error) {
	if len(events) == 0 {
		return 0, nil
	}
	type recorded struct {
		event github.HoldEvent
		time  time.Time
	}
	var entries []recorded
	seen := map[int64]github.HoldEvent{}
	for _, event := range events {
		if previous, ok := seen[event.ID]; ok && previous != event {
			return 0, errors.New("conflicting hold label history")
		}
		seen[event.ID] = event
		if event.ID <= 0 || (event.Event != "labeled" && event.Event != "unlabeled") || event.Actor == "" {
			return 0, fmt.Errorf("%w: hold label provenance is missing", ErrEvidenceIncomplete)
		}
		created, err := parseTime(event.CreatedAt)
		if err != nil {
			return 0, err
		}
		entries = append(entries, recorded{event: event, time: created})
	}
	sort.SliceStable(entries, func(left, right int) bool {
		if entries[left].time.Equal(entries[right].time) {
			return entries[left].event.ID < entries[right].event.ID
		}
		return entries[left].time.Before(entries[right].time)
	})
	last := entries[len(entries)-1].event
	if last.Event != "labeled" || !containsActor(actors.Controllers, last.Actor) {
		return 0, nil
	}
	return last.ID, nil
}

// LatestStatuses returns the newest status per context. Contexts are
// case-insensitive, as GitHub defines them, and the newest spelling is kept.
func LatestStatuses(statuses []github.Status) map[string]github.Status {
	type recorded struct {
		status github.Status
		at     time.Time
	}
	latest := make(map[string]recorded, len(statuses))
	for _, status := range statuses {
		at, err := time.Parse(time.RFC3339Nano, status.CreatedAt)
		if err != nil {
			at = time.Time{}
		}
		key := strings.ToLower(status.Context)
		current, seen := latest[key]
		if !seen || at.After(current.at) || (at.Equal(current.at) && status.ID > current.status.ID) {
			latest[key] = recorded{status: status, at: at}
		}
	}
	result := make(map[string]github.Status, len(latest))
	for key, entry := range latest {
		result[key] = entry.status
	}
	return result
}

// FailingChecks lists checks and statuses that need a retest, using the newest
// status per context because the API returns the complete history.
func FailingChecks(ci github.CommitCI) []string {
	var failed []string
	for _, status := range LatestStatuses(ci.Statuses) {
		if status.State == "failure" || status.State == "error" {
			failed = append(failed, "status/"+status.Context)
		}
	}
	for _, check := range ci.Checks {
		switch check.Conclusion {
		case "failure", "cancelled", "timed_out", "action_required", "startup_failure":
			failed = append(failed, "check/"+check.Name)
		}
	}
	return failed
}

// HeldLabel reports whether any do-not-merge label protects a proposal.
func HeldLabel(labels []string) bool {
	for _, label := range labels {
		if strings.HasPrefix(label, "do-not-merge/") {
			return true
		}
	}
	return false
}

// parseTime parses an RFC3339 evidence timestamp.
func parseTime(value string) (time.Time, error) {
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: evidence timestamp %q is not RFC3339", ErrEvidenceIncomplete, value)
	}
	return parsed.UTC(), nil
}

// isEdited reports whether a comment was edited after creation.
func isEdited(comment github.Comment) (bool, error) {
	created, err := parseTime(comment.CreatedAt)
	if err != nil {
		return false, err
	}
	updated, err := parseTime(comment.UpdatedAt)
	if err != nil {
		return false, err
	}
	return !created.Equal(updated), nil
}

// containsActor reports whether value is in the trusted roster.
func containsActor(roster []string, value string) bool {
	for _, actor := range roster {
		if actor == value {
			return true
		}
	}
	return false
}
