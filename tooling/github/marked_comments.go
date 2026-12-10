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

// convergeRounds bounds how often one call re-reads the comments while other writers keep changing them.
const convergeRounds = 4

// markerPattern accepts one HTML comment line that the caller owns and that names no commit.
var markerPattern = regexp.MustCompile(`^<!-- [A-Za-z0-9._:/-]+ -->$`)

// UpsertOption configures UpsertMarkedComment.
type UpsertOption func(*upsertSettings)

// upsertSettings holds the optional behavior of one upsert.
type upsertSettings struct {
	version *int64
}

// WithCommentVersion orders concurrent writers of the same marker. The version is stored in the comment, and a
// call does not overwrite a comment it observes with a newer version; it reports "superseded" instead. The
// comment with the highest version is the one that is kept. Use a value that only grows, such as the commit
// time of the pull request head. Calls without a version overwrite freely.
//
// GitHub has no conditional write, so a newer write that lands in the one request between the final check and
// the edit can still be overwritten. The newer writer's own verification restores it while it is running;
// otherwise its next call does.
func WithCommentVersion(version int64) UpsertOption {
	return func(settings *upsertSettings) { settings.version = &version }
}

// UpsertMarkedComment keeps exactly one comment, written by the acting account, that carries marker.
// It creates the comment, edits it when the body changed, and deletes older duplicates the account wrote.
//
// The contract is deliberately weaker than PostComment: the marker names no commit, the pull request may be
// open, closed or merged, and the head is neither bound nor compared, so a push during the run is tolerated.
// Only comments written by the acting account are ever edited or deleted.
//
// GitHub offers no conditional comment write, so the call converges instead of being atomic. It edits the
// newest matching comment first and deletes duplicates only once that comment is right, then re-reads the
// comments and repeats a bounded number of times while other writers change them. A comment that does not
// settle, or a final read without exactly one matching comment, is indeterminate. Writers with different
// bodies and no version compete and the last write wins; give them WithCommentVersion to order them.
//
// The receipt outcome is "created", "updated", "unchanged", "superseded" or "indeterminate".
func (c *Client) UpsertMarkedComment(ctx context.Context, number int, marker, body string, options ...UpsertOption) (Receipt, error) {
	var settings upsertSettings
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
	owned := ownedMarkedComments(comments, actor, marker)
	full := renderMarkedComment(body, marker, settings)

	if len(owned) == 0 {
		created, _, err := c.writer.Issues.CreateComment(ctx, c.owner, c.repo, number, &gh.IssueComment{Body: &full})
		if err != nil || created == nil || created.GetID() <= 0 {
			receipt.Outcome = "indeterminate"
			return receipt, indeterminate("create comment", err)
		}
		receipt.Outcome = "created"
	} else {
		receipt.Outcome = "unchanged"
	}
	if err := c.convergeMarkedComment(ctx, &receipt, actor, marker, full, settings); err != nil {
		receipt.Outcome = "indeterminate"
		return receipt, err
	}
	return receipt, nil
}

// validateMarkedComment rejects inputs that could confuse marker ownership.
func validateMarkedComment(number int, marker, body string, settings upsertSettings) error {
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
	pull, _, err := c.api.PullRequests.Get(ctx, c.owner, c.repo, number)
	if err != nil {
		return "", fmt.Errorf("read pull request %d: %w", number, err)
	}
	if pull == nil || pull.GetNumber() != number || pull.GetBase().GetRepo().GetFullName() != c.owner+"/"+c.repo {
		return "", fmt.Errorf("pull request %d target repository differs: %w", number, ErrEvidenceIncomplete)
	}
	return fmt.Sprintf("https://github.com/%s/%s/pull/%d", c.owner, c.repo, number), nil
}

// versionLinePrefix opens the hidden line that carries a comment version for marker.
func versionLinePrefix(marker string) string {
	return strings.TrimSuffix(marker, " -->") + " version="
}

// renderMarkedComment appends the marker, and the version line when one is set, to body.
func renderMarkedComment(body, marker string, settings upsertSettings) string {
	full := body + "\n\n" + marker
	if settings.version != nil {
		full += "\n" + versionLinePrefix(marker) + strconv.FormatInt(*settings.version, 10) + " -->"
	}
	return full
}

// storedCommentVersion reads the version a comment carries, if it carries a valid one.
func storedCommentVersion(body, marker string) (int64, bool) {
	prefix := versionLinePrefix(marker)
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, prefix) || !strings.HasSuffix(line, " -->") {
			continue
		}
		version, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(line, prefix), " -->"), 10, 64)
		return version, err == nil && version >= 0
	}
	return 0, false
}

// ownedMarkedComments returns the comments the actor wrote that carry marker, oldest first. GitHub logins are
// case-insensitive. A comment that also carries another marker line belongs to both keys, so it is never
// returned and therefore never edited or deleted.
func ownedMarkedComments(comments []*gh.IssueComment, actor, marker string) []*gh.IssueComment {
	owned := make([]*gh.IssueComment, 0, 1)
	for _, comment := range comments {
		if strings.EqualFold(comment.GetUser().GetLogin(), actor) && hasMarker(comment.GetBody(), marker) && !carriesOtherMarker(comment.GetBody(), marker) {
			owned = append(owned, comment)
		}
	}
	slices.SortFunc(owned, func(a, b *gh.IssueComment) int { return cmp.Compare(a.GetID(), b.GetID()) })
	return owned
}

// carriesOtherMarker reports whether body has a marker line other than marker.
func carriesOtherMarker(body, marker string) bool {
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != marker && markerPattern.MatchString(trimmed) {
			return true
		}
	}
	return false
}

// canonicalMarkedComment picks the comment to keep: the highest stored version, then the newest ID. A comment
// without a version ranks below every versioned one, so an older job that creates its comment last never
// displaces newer content. The comments must be sorted by ID.
func canonicalMarkedComment(owned []*gh.IssueComment, marker string) *gh.IssueComment {
	canonical, best := owned[0], int64(-1)
	for _, comment := range owned {
		version, ok := storedCommentVersion(comment.GetBody(), marker)
		if !ok {
			version = -1
		}
		if version >= best {
			canonical, best = comment, version
		}
	}
	return canonical
}

// needsMarkedEdit reports whether the canonical comment must be rewritten: its body differs and it does
// not carry a newer version than the caller's.
func needsMarkedEdit(canonical *gh.IssueComment, full, marker string, settings upsertSettings) bool {
	if canonical.GetBody() == full {
		return false
	}
	if settings.version == nil {
		return true
	}
	stored, ok := storedCommentVersion(canonical.GetBody(), marker)
	return !ok || stored <= *settings.version
}

// convergeMarkedComment drives the comments to one canonical comment with the intended body. Each round
// re-reads the comments, edits the canonical one if needed, and only then deletes the others, so a failed
// edit deletes nothing and the call never leaves zero comments. The last round only reads, so a mutation in
// the final round is verified instead of reported as unsettled.
func (c *Client) convergeMarkedComment(ctx context.Context, receipt *Receipt, actor, marker, full string, settings upsertSettings) error {
	for round := 0; round <= convergeRounds; round++ {
		comments, err := c.comments(ctx, receipt.Number)
		if err != nil {
			return indeterminate("read back comments", err)
		}
		owned := ownedMarkedComments(comments, actor, marker)
		if len(owned) == 0 {
			return indeterminate("verify marked comment", errors.New("no matching comment remains"))
		}
		canonical := canonicalMarkedComment(owned, marker)
		receipt.CommentID = int(canonical.GetID())
		editNeeded := needsMarkedEdit(canonical, full, marker, settings)
		if !editNeeded && len(owned) == 1 {
			if canonical.GetBody() != full {
				receipt.Outcome = "superseded"
			}
			return nil
		}
		if round == convergeRounds {
			break
		}
		if editNeeded {
			if err := c.editMarkedComment(ctx, receipt, canonical, full, marker, settings); err != nil {
				return err
			}
			continue
		}
		duplicates := slices.DeleteFunc(slices.Clone(owned), func(comment *gh.IssueComment) bool { return comment.GetID() == canonical.GetID() })
		if err := c.deleteMarkedDuplicates(ctx, duplicates); err != nil {
			return err
		}
	}
	return indeterminate("converge marked comments", fmt.Errorf("comments still changing after %d rounds", convergeRounds))
}

// editMarkedComment rewrites the canonical comment unless a fresh read shows it no longer needs the edit.
// The re-read right before the write shrinks the window in which a newer writer can be overwritten.
func (c *Client) editMarkedComment(ctx context.Context, receipt *Receipt, canonical *gh.IssueComment, full, marker string, settings upsertSettings) error {
	fresh, _, err := c.api.Issues.GetComment(ctx, c.owner, c.repo, canonical.GetID())
	if err != nil {
		return indeterminate("read comment before update", err)
	}
	if !needsMarkedEdit(fresh, full, marker, settings) {
		return nil
	}
	if _, _, err := c.writer.Issues.EditComment(ctx, c.owner, c.repo, canonical.GetID(), &gh.IssueComment{Body: &full}); err != nil {
		return indeterminate("update comment", err)
	}
	if receipt.Outcome != "created" {
		receipt.Outcome = "updated"
	}
	return nil
}

// deleteMarkedDuplicates deletes the given comments. A comment that is already gone counts as deleted,
// because another writer converging on the same comment may have removed it.
func (c *Client) deleteMarkedDuplicates(ctx context.Context, duplicates []*gh.IssueComment) error {
	for _, duplicate := range duplicates {
		response, err := c.writer.Issues.DeleteComment(ctx, c.owner, c.repo, duplicate.GetID())
		if err != nil && (response == nil || response.StatusCode != http.StatusNotFound) {
			return indeterminate("delete duplicate comment", err)
		}
	}
	return nil
}
