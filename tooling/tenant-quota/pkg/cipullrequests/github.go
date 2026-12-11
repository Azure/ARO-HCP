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

package cipullrequests

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/go-github/v69/github"
)

// listFromGitHub reads one page of GET /repos/{org}/{repo}/pulls?state=all&sort=updated&direction=desc.
func (c *Controller) listFromGitHub(ctx context.Context, page int) ([]snapshotRow, bool, error) {
	settings := c.config.CIPullRequests
	pulls, response, err := c.github.PullRequests.List(ctx, settings.Repository.Org, settings.Repository.Name, &github.PullRequestListOptions{
		State: "all", Sort: "updated", Direction: "desc", ListOptions: github.ListOptions{Page: page, PerPage: pageSize},
	})
	var primary *github.RateLimitError
	var secondary *github.AbuseRateLimitError
	switch {
	case errors.As(err, &primary) || errors.As(err, &secondary):
		c.requests.WithLabelValues("rate_limited").Inc()
		return nil, false, err
	case err != nil:
		c.requests.WithLabelValues("error").Inc()
		return nil, false, fmt.Errorf("list pull requests page %d: %w", page, err)
	}
	rows := make([]snapshotRow, 0, len(pulls))
	for _, pull := range pulls {
		if pull.GetNumber() <= 0 || pull.GetHead().GetSHA() == "" || (pull.GetState() != "open" && pull.GetState() != "closed") {
			c.requests.WithLabelValues("error").Inc()
			return nil, false, fmt.Errorf("pull request %d on page %d has an unexpected shape (state %q, head %q)", pull.GetNumber(), page, pull.GetState(), pull.GetHead().GetSHA())
		}
		// The list payload has no "merged" field; merged_at is how GitHub's own
		// list reports a merge, and a merged pull request is always closed.
		row := snapshotRow{
			Org: strings.ToLower(settings.Repository.Org), Repo: strings.ToLower(settings.Repository.Name), PRNumber: int64(pull.GetNumber()), State: pull.GetState(),
			BaseRef: pull.GetBase().GetRef(), HeadSHA: pull.GetHead().GetSHA(),
			CreatedAt: timePointer(pull.CreatedAt), UpdatedAt: timePointer(pull.UpdatedAt), ClosedAt: timePointer(pull.ClosedAt), MergedAt: timePointer(pull.MergedAt),
		}
		if row.MergedAt != nil {
			row.State, row.MergeCommitSHA = "closed", pull.GetMergeCommitSHA()
		}
		rows = append(rows, row)
	}
	c.requests.WithLabelValues("ok").Inc()
	return rows, response.NextPage != 0, nil
}

func timePointer(timestamp *github.Timestamp) *time.Time {
	if timestamp == nil {
		return nil
	}
	value := timestamp.Time
	return &value
}
