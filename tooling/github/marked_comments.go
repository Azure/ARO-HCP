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

package github

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	gh "github.com/google/go-github/v69/github"
)

// postCommentMarkerPrefix opens the head-bound markers PostComment writes. Upserted comments never use it.
const postCommentMarkerPrefix = "<!-- aro-hcp-github:"

// convergeRounds bounds how often one call mutates the comments while other writers keep changing them.
// A last, read-only round then verifies the result.
const convergeRounds = 4

// markerPattern accepts one HTML comment line that the caller owns and that names no commit.
var markerPattern = regexp.MustCompile(`^<!-- [A-Za-z0-9._:/-]+ -->$`)

// OutcomeAbsent is the receipt outcome of an UpdateMarkedComment call that found no comment to update.
const OutcomeAbsent = "absent"

// OutcomeSuperseded is the receipt outcome of a call that kept content it found with a newer version.
const OutcomeSuperseded = "superseded"

// MarkedCommentOption configures UpsertMarkedComment and UpdateMarkedComment.
type MarkedCommentOption func(*markedCommentSettings)

// markedCommentSettings holds the optional behavior of one write.
type markedCommentSettings struct {
	version *int64
}

// WithCommentVersion orders concurrent writers of the same marker. The version is stored in the comment, and a
// call does not overwrite content it observes with a newer version; it reports "superseded" instead and keeps
// the newer content. Use a value that only grows, such as the commit time of the pull request head. Calls
// without a version overwrite freely.
//
// GitHub has no conditional write, so a newer write that lands in the one request between the final check and
// the edit can still be overwritten. The newer writer's own verification restores it while it is running;
// otherwise its next call does.
func WithCommentVersion(version int64) MarkedCommentOption {
	return func(settings *markedCommentSettings) { settings.version = &version }
}

// UpsertMarkedComment keeps exactly one comment, written by the acting account, that carries marker.
// It creates the comment, edits it when the body changed, and deletes duplicates the account wrote.
// Use UpdateMarkedComment for a call that must never create the comment.
//
// The contract is deliberately weaker than PostComment: the marker names no commit, the pull request may be
// open, closed or merged, and the head is neither bound nor compared, so a push during the run is tolerated.
// Only comments written by the acting account are ever edited or deleted, and a comment that carries a second
// marker belongs to neither key and is left alone.
//
// GitHub offers no conditional comment write, so the call converges instead of being atomic. The oldest
// matching comment is the survivor: every writer picks the same one, so no cleanup ever deletes it and
// concurrent cleanups cannot remove every comment. The call edits the survivor to hold the winning content
// first and deletes the other comments only once it is right, then re-reads the comments and repeats a
// bounded number of times while other writers change them. A last read-only round verifies the result. A
// comment that does not settle, or a final read without exactly one matching comment, is indeterminate.
// Writers with different bodies and no version compete and the last write wins; give them WithCommentVersion
// to order them.
//
// The receipt outcome reflects only what this call did: "created", "updated", "unchanged", "superseded"
// (newer content was kept) or "indeterminate".
func (c *Client) UpsertMarkedComment(ctx context.Context, number int, marker, body string, options ...MarkedCommentOption) (Receipt, error) {
	return c.writeMarkedComment(ctx, number, marker, body, true, options...)
}

// UpdateMarkedComment edits the comment, written by the acting account, that carries marker. It never
// creates a comment, and it reports OutcomeAbsent when the pull request carries none.
//
// Use it for a comment that reports what an earlier run announced. A pull request whose earlier run wrote
// no comment must not get its first one from the later report.
//
// It holds the contract of UpsertMarkedComment in every other way. It edits the comment when the body
// changed, deletes the duplicates the account wrote, and converges the same way.
//
// The receipt outcome reflects only what this call did: "updated", "unchanged", "superseded" (newer
// content was kept), OutcomeAbsent (no comment to update) or "indeterminate".
func (c *Client) UpdateMarkedComment(ctx context.Context, number int, marker, body string, options ...MarkedCommentOption) (Receipt, error) {
	return c.writeMarkedComment(ctx, number, marker, body, false, options...)
}

// writeMarkedComment drives both exported writes. shouldCreateComment is what separates them.
func (c *Client) writeMarkedComment(ctx context.Context, number int, marker, body string, shouldCreateComment bool, options ...MarkedCommentOption) (Receipt, error) {
	var settings markedCommentSettings
	for _, option := range options {
		option(&settings)
	}
	receipt := Receipt{Number: number, Outcome: "not-applicable"}
	if err := validateMarkedComment(number, marker, body, settings); err != nil {
		return receipt, err
	}
	actor, err := c.Actor(ctx)
	if err != nil {
		return receipt, err
	}
	receipt.Author = actor
	receipt.URL, err = c.markedCommentPullURL(ctx, number)
	if err != nil {
		return receipt, err
	}
	comments, err := c.comments(ctx, number)
	if err != nil {
		return receipt, err
	}
	full := renderMarkedComment(body, marker, settings)

	receipt.Outcome = "unchanged"
	if len(ownedMarkedComments(comments, actor, marker)) == 0 {
		if !shouldCreateComment {
			receipt.Outcome = OutcomeAbsent
			return receipt, nil
		}
		created, _, err := c.writer.Issues.CreateComment(ctx, c.owner, c.repo, number, &gh.IssueComment{Body: &full})
		if err != nil || created == nil || created.GetID() <= 0 {
			receipt.Outcome = "indeterminate"
			return receipt, indeterminate("create comment", err)
		}
		receipt.Outcome = "created"
	}
	if err := c.convergeMarkedComment(ctx, &receipt, actor, marker, full, settings); err != nil {
		receipt.Outcome = "indeterminate"
		return receipt, err
	}
	return receipt, nil
}

// validateMarkedComment rejects inputs that could confuse marker ownership.
func validateMarkedComment(number int, marker, body string, settings markedCommentSettings) error {
	if number <= 0 {
		return fmt.Errorf("invalid pull request number")
	}
	if !markerPattern.MatchString(marker) || strings.HasPrefix(marker, postCommentMarkerPrefix) {
		return fmt.Errorf("invalid comment marker")
	}
	if settings.version != nil && *settings.version < 0 {
		return fmt.Errorf("comment version must not be negative")
	}
	if strings.TrimSpace(body) == "" {
		return fmt.Errorf("comment body is required")
	}
	if strings.Contains(body, postCommentMarkerPrefix) || strings.Contains(body, versionLinePrefix(marker)) {
		return fmt.Errorf("comment body must not contain a marker")
	}
	for _, line := range strings.Split(body, "\n") {
		if markerPattern.MatchString(strings.TrimSpace(line)) {
			return fmt.Errorf("comment body must not contain a marker")
		}
	}
	return nil
}

// markedCommentPullURL confirms number is a pull request of this repository and returns its web URL.
// It reads only the target identity, so a pull request whose source fork is gone still qualifies.
func (c *Client) markedCommentPullURL(ctx context.Context, number int) (string, error) {
	if _, err := c.targetPull(ctx, number); err != nil {
		return "", err
	}
	return fmt.Sprintf("https://github.com/%s/%s/pull/%d", c.owner, c.repo, number), nil
}

// normalizeNewlines turns CRLF into LF. GitHub can store a comment with CRLF line endings after a web edit,
// so marker, version and body comparisons ignore the difference without rewriting the stored body.
func normalizeNewlines(text string) string {
	return strings.ReplaceAll(text, "\r\n", "\n")
}

// sameMarkedBody reports whether two comment bodies are equal apart from CRLF line endings.
func sameMarkedBody(a, b string) bool {
	return normalizeNewlines(a) == normalizeNewlines(b)
}

// carriesMarker reports whether body has marker as one whole line, ignoring CRLF line endings.
func carriesMarker(body, marker string) bool {
	return slices.Contains(strings.Split(normalizeNewlines(body), "\n"), marker)
}

// versionLinePrefix opens the hidden line that carries a comment version for marker.
func versionLinePrefix(marker string) string {
	return strings.TrimSuffix(marker, " -->") + " version="
}

// renderMarkedComment appends the marker, and the version line when one is set, to body.
func renderMarkedComment(body, marker string, settings markedCommentSettings) string {
	full := body + "\n\n" + marker
	if settings.version != nil {
		full += "\n" + versionLinePrefix(marker) + strconv.FormatInt(*settings.version, 10) + " -->"
	}
	return full
}

// storedCommentVersion reads the version a comment carries, if it carries a valid one.
func storedCommentVersion(body, marker string) (int64, bool) {
	prefix := versionLinePrefix(marker)
	for _, line := range strings.Split(normalizeNewlines(body), "\n") {
		if !strings.HasPrefix(line, prefix) || !strings.HasSuffix(line, " -->") {
			continue
		}
		version, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(line, prefix), " -->"), 10, 64)
		return version, err == nil && version >= 0
	}
	return 0, false
}

// carriesOtherMarker reports whether body has a marker line other than marker.
func carriesOtherMarker(body, marker string) bool {
	for _, line := range strings.Split(normalizeNewlines(body), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != marker && markerPattern.MatchString(trimmed) {
			return true
		}
	}
	return false
}

// ownsMarkedComment reports whether the actor wrote the comment and it carries marker and no other marker.
// GitHub logins are case-insensitive.
func ownsMarkedComment(comment *gh.IssueComment, actor, marker string) bool {
	return strings.EqualFold(comment.GetUser().GetLogin(), actor) &&
		carriesMarker(comment.GetBody(), marker) &&
		!carriesOtherMarker(comment.GetBody(), marker)
}

// ownedMarkedComments returns the comments the actor owns for marker, oldest first. A comment that carries
// another marker line belongs to both keys, so it is never returned and never edited or deleted.
func ownedMarkedComments(comments []*gh.IssueComment, actor, marker string) []*gh.IssueComment {
	owned := make([]*gh.IssueComment, 0, 1)
	for _, comment := range comments {
		if ownsMarkedComment(comment, actor, marker) {
			owned = append(owned, comment)
		}
	}
	slices.SortFunc(owned, func(a, b *gh.IssueComment) int { return cmp.Compare(a.GetID(), b.GetID()) })
	return owned
}

// markedTarget is the content the surviving comment must hold.
type markedTarget struct {
	body      string
	version   int64
	versioned bool
}

// newerThan reports whether comment carries a version newer than the target's.
func (t markedTarget) newerThan(comment *gh.IssueComment, marker string) bool {
	stored, ok := storedCommentVersion(comment.GetBody(), marker)
	return t.versioned && ok && stored > t.version
}

// winningMarkedTarget picks the content to keep: the caller's body, unless a comment carries a newer version,
// in which case that comment's content wins. Among equal newer versions the oldest comment is taken.
func winningMarkedTarget(owned []*gh.IssueComment, full, marker string, settings markedCommentSettings) markedTarget {
	target := markedTarget{body: full}
	if settings.version == nil {
		return target
	}
	target.version, target.versioned = *settings.version, true
	best := target.version
	for _, comment := range owned {
		stored, ok := storedCommentVersion(comment.GetBody(), marker)
		if !ok || stored <= best {
			continue
		}
		best = stored
		target = markedTarget{body: comment.GetBody(), version: stored, versioned: true}
	}
	return target
}

// convergeMarkedComment drives the comments to one survivor, the oldest one, that holds the winning content.
// Each round re-reads the comments, edits the survivor if needed, and only then deletes the others, so a
// failed edit deletes nothing. The last round only reads, so a mutation in the final mutation round is
// verified instead of reported as unsettled.
func (c *Client) convergeMarkedComment(ctx context.Context, receipt *Receipt, actor, marker, full string, settings markedCommentSettings) error {
	for round := 0; round <= convergeRounds; round++ {
		comments, err := c.comments(ctx, receipt.Number)
		if err != nil {
			return indeterminate("read back comments", err)
		}
		owned := ownedMarkedComments(comments, actor, marker)
		if len(owned) == 0 {
			return indeterminate("verify marked comment", errors.New("no matching comment remains"))
		}
		survivor := owned[0]
		target := winningMarkedTarget(owned, full, marker, settings)
		receipt.CommentID = survivor.GetID()
		editNeeded := !sameMarkedBody(survivor.GetBody(), target.body)
		if !editNeeded && len(owned) == 1 {
			if !sameMarkedBody(target.body, full) {
				receipt.Outcome = OutcomeSuperseded
			}
			return nil
		}
		if round == convergeRounds {
			break
		}
		if editNeeded {
			if err := c.editMarkedComment(ctx, receipt, survivor, target, actor, marker); err != nil {
				return err
			}
			continue
		}
		if err := c.deleteMarkedDuplicates(ctx, owned[1:], actor, marker); err != nil {
			return err
		}
	}
	return indeterminate("converge marked comments", fmt.Errorf("comments still changing after %d rounds", convergeRounds))
}

// editMarkedComment rewrites the survivor with the target content unless a fresh read shows it should be
// left alone: another writer removed the marker or took the comment, a newer version arrived, or it already
// matches. The re-read right before the write shrinks the window in which a writer can be overwritten.
func (c *Client) editMarkedComment(ctx context.Context, receipt *Receipt, survivor *gh.IssueComment, target markedTarget, actor, marker string) error {
	fresh, _, err := c.api.Issues.GetComment(ctx, c.owner, c.repo, survivor.GetID())
	if err != nil {
		return indeterminate("read comment before update", err)
	}
	if !ownsMarkedComment(fresh, actor, marker) || target.newerThan(fresh, marker) || sameMarkedBody(fresh.GetBody(), target.body) {
		return nil
	}
	if _, _, err := c.writer.Issues.EditComment(ctx, c.owner, c.repo, survivor.GetID(), &gh.IssueComment{Body: &target.body}); err != nil {
		return indeterminate("update comment", err)
	}
	if receipt.Outcome != "created" {
		receipt.Outcome = "updated"
	}
	return nil
}

// deleteMarkedDuplicates deletes the given comments after re-reading each one. A comment that is already gone
// counts as deleted, because another writer converging on the same survivor may have removed it. A comment that
// is no longer owned, or whose body changed since it was listed, is left for the next round to re-evaluate.
// The re-read narrows but cannot close the window before the delete, because GitHub has no conditional delete.
func (c *Client) deleteMarkedDuplicates(ctx context.Context, duplicates []*gh.IssueComment, actor, marker string) error {
	for _, duplicate := range duplicates {
		fresh, response, err := c.api.Issues.GetComment(ctx, c.owner, c.repo, duplicate.GetID())
		if response != nil && response.StatusCode == http.StatusNotFound {
			continue
		}
		if err != nil {
			return indeterminate("read duplicate comment before delete", err)
		}
		if !ownsMarkedComment(fresh, actor, marker) || !sameMarkedBody(fresh.GetBody(), duplicate.GetBody()) {
			continue
		}
		response, err = c.writer.Issues.DeleteComment(ctx, c.owner, c.repo, duplicate.GetID())
		if err != nil && (response == nil || response.StatusCode != http.StatusNotFound) {
			return indeterminate("delete duplicate comment", err)
		}
	}
	return nil
}
