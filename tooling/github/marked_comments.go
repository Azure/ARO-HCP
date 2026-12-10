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
	"fmt"
	"regexp"
	"slices"
	"strings"

	gh "github.com/google/go-github/v69/github"
)

// postCommentMarkerPrefix opens the head-bound markers PostComment writes. Upserted comments never use it.
const postCommentMarkerPrefix = "<!-- aro-hcp-github:"

// markerPattern accepts one HTML comment line that the caller owns and that names no commit.
var markerPattern = regexp.MustCompile(`^<!-- [A-Za-z0-9._:/-]+ -->$`)

// UpsertMarkedComment keeps exactly one comment, written by the acting account, that carries marker.
// It creates the comment, edits it when the body changed, and deletes older duplicates the account wrote.
//
// The contract is deliberately weaker than PostComment: the marker names no commit, the pull request may be
// open, closed or merged, and the head is neither bound nor compared, so a push during the run is tolerated.
// Only comments written by the acting account are ever edited or deleted.
//
// A failed write or a final read that does not show exactly one matching comment is indeterminate.
// Duplicates left by concurrent runs converge on the next call.
func (c *Client) UpsertMarkedComment(ctx context.Context, number int, marker, body string) (Receipt, error) {
	receipt := Receipt{Number: number, Outcome: "not-applicable"}
	if err := validateMarkedComment(number, marker, body); err != nil {
		return receipt, err
	}
	actor, err := c.Actor(ctx)
	if err != nil {
		return receipt, err
	}
	receipt.Author = actor
	pull, err := c.PullRequest(ctx, number)
	if err != nil {
		return receipt, err
	}
	receipt.URL = pull.URL(c.owner + "/" + c.repo)
	comments, err := c.comments(ctx, number)
	if err != nil {
		return receipt, err
	}
	owned := ownedMarkedComments(comments, actor, marker)
	full := body + "\n\n" + marker

	kept, outcome, err := c.writeMarkedComment(ctx, number, owned, full)
	receipt.Outcome = outcome
	if err != nil {
		return receipt, err
	}
	receipt.CommentID = int(kept.GetID())
	older := owned[:max(len(owned)-1, 0)]
	for _, duplicate := range older {
		if _, err := c.writer.Issues.DeleteComment(ctx, c.owner, c.repo, duplicate.GetID()); err != nil {
			receipt.Outcome = "indeterminate"
			return receipt, indeterminate("delete duplicate comment", err)
		}
	}
	if outcome == "unchanged" && len(older) == 0 {
		return receipt, nil
	}
	if err := c.verifyMarkedComment(ctx, number, actor, marker, kept.GetID(), full); err != nil {
		receipt.Outcome = "indeterminate"
		return receipt, err
	}
	return receipt, nil
}

// validateMarkedComment rejects inputs that could confuse marker ownership.
func validateMarkedComment(number int, marker, body string) error {
	if number <= 0 {
		return fmt.Errorf("invalid pull request number")
	}
	if !markerPattern.MatchString(marker) || strings.HasPrefix(marker, postCommentMarkerPrefix) {
		return fmt.Errorf("invalid comment marker")
	}
	if strings.TrimSpace(body) == "" {
		return fmt.Errorf("comment body is required")
	}
	if hasMarker(body, marker) || strings.Contains(body, postCommentMarkerPrefix) {
		return fmt.Errorf("comment body must not contain a marker")
	}
	return nil
}

// ownedMarkedComments returns the comments the actor wrote that carry marker, oldest first.
func ownedMarkedComments(comments []*gh.IssueComment, actor, marker string) []*gh.IssueComment {
	owned := make([]*gh.IssueComment, 0, 1)
	for _, comment := range comments {
		if comment.GetUser().GetLogin() == actor && hasMarker(comment.GetBody(), marker) {
			owned = append(owned, comment)
		}
	}
	slices.SortFunc(owned, func(a, b *gh.IssueComment) int { return cmp.Compare(a.GetID(), b.GetID()) })
	return owned
}

// writeMarkedComment creates the comment, edits the newest owned one, or leaves it when it already matches.
func (c *Client) writeMarkedComment(ctx context.Context, number int, owned []*gh.IssueComment, full string) (*gh.IssueComment, string, error) {
	if len(owned) == 0 {
		created, _, err := c.writer.Issues.CreateComment(ctx, c.owner, c.repo, number, &gh.IssueComment{Body: &full})
		if err != nil || created == nil || created.GetID() <= 0 {
			return nil, "indeterminate", indeterminate("create comment", err)
		}
		return created, "created", nil
	}
	newest := owned[len(owned)-1]
	if newest.GetBody() == full {
		return newest, "unchanged", nil
	}
	updated, _, err := c.writer.Issues.EditComment(ctx, c.owner, c.repo, newest.GetID(), &gh.IssueComment{Body: &full})
	if err != nil || updated == nil || updated.GetID() != newest.GetID() {
		return nil, "indeterminate", indeterminate("update comment", err)
	}
	return updated, "updated", nil
}

// verifyMarkedComment re-reads the comments and requires exactly the kept comment with the intended body.
func (c *Client) verifyMarkedComment(ctx context.Context, number int, actor, marker string, id int64, full string) error {
	comments, err := c.comments(ctx, number)
	if err != nil {
		return indeterminate("read back comments", err)
	}
	owned := ownedMarkedComments(comments, actor, marker)
	if len(owned) != 1 {
		return indeterminate("verify marked comment", fmt.Errorf("%d matching comments remain, want 1", len(owned)))
	}
	if owned[0].GetID() != id || owned[0].GetBody() != full {
		return indeterminate("verify marked comment", fmt.Errorf("comment %d differs from the written body", owned[0].GetID()))
	}
	return nil
}
