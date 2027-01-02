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
	"errors"
	"fmt"
	"time"

	gh "github.com/google/go-github/v69/github"
)

// ErrEvidenceIncomplete reports missing or ambiguous remote evidence.
var ErrEvidenceIncomplete = errors.New("remote evidence is incomplete")

// ErrConflict reports a failed remote precondition.
var ErrConflict = errors.New("remote state conflicts with expectation")

// ErrPublicationBaseMoved identifies a base-tip conflict independently of head or ownership conflicts.
var ErrPublicationBaseMoved = fmt.Errorf("publication base moved: %w", ErrConflict)

// ErrIndeterminate reports a write whose result could not be verified; callers must reconcile, not blindly retry.
var ErrIndeterminate = errors.New("remote write result is indeterminate")

// ErrNotFound reports that GitHub holds no such resource.
var ErrNotFound = errors.New("remote resource is absent")

// Indeterminate retains the operation and underlying failure alongside the uncertain-write classification.
func indeterminate(operation string, cause error) error {
	if cause != nil {
		return fmt.Errorf("%s: %w: %w", operation, ErrIndeterminate, cause)
	}
	return fmt.Errorf("%s: %w", operation, ErrIndeterminate)
}

// PullRequest is the identity and review state of one proposal.
type PullRequest struct {
	Number   int      `json:"number"`
	Author   string   `json:"author"`
	State    string   `json:"state"`
	Draft    bool     `json:"draft"`
	Merged   bool     `json:"merged"`
	Title    string   `json:"title"`
	Body     string   `json:"body"`
	Labels   []string `json:"labels"`
	HeadRef  string   `json:"headRef"`
	HeadSHA  string   `json:"headSHA"`
	HeadRepo string   `json:"headRepo"`
	BaseRef  string   `json:"baseRef"`
	BaseSHA  string   `json:"baseSHA"`
	BaseRepo string   `json:"baseRepo"`
}

// PullRequestLifecycle is the state of one pull request, with the time it
// closed. ClosedAt is the zero time while the pull request is open.
type PullRequestLifecycle struct {
	State    string    `json:"state"`
	ClosedAt time.Time `json:"closedAt"`
}

// URL returns the canonical proposal URL.
func (p PullRequest) URL(repository string) string {
	return fmt.Sprintf("https://github.com/%s/pull/%d", repository, p.Number)
}

// Comment is one issue comment.
type Comment struct {
	ID        int64  `json:"id"`
	Author    string `json:"author"`
	Body      string `json:"body"`
	CreatedAt string `json:"createdAt"`
	UpdatedAt string `json:"updatedAt"`
}

// HoldEvent is one hold-label transition.
type HoldEvent struct {
	ID        int64  `json:"id"`
	Event     string `json:"event"`
	Actor     string `json:"actor"`
	CreatedAt string `json:"createdAt"`
}

// HeadPush is one force-push that replaced the pull request head.
type HeadPush struct {
	ID        int64  `json:"id"`
	Actor     string `json:"actor"`
	SHA       string `json:"sha"`
	CreatedAt string `json:"createdAt"`
}

// Status is one commit status.
type Status struct {
	ID          int64  `json:"id"`
	Context     string `json:"context"`
	State       string `json:"state"`
	CreatedAt   string `json:"createdAt"`
	TargetURL   string `json:"targetURL"`
	Description string `json:"description,omitempty"`
}

// Check is one check run.
type Check struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	HeadSHA    string `json:"headSHA"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	DetailsURL string `json:"detailsURL"`
}

// CommitCI is the complete status history and latest check runs for one commit.
type CommitCI struct {
	Statuses []Status `json:"statuses"`
	Checks   []Check  `json:"checks"`
}

// HoldLabel is the hold label shared with Prow hold replay.
const HoldLabel = "do-not-merge/hold"

// Snapshot is a complete, head-bound evidence set.
type Snapshot struct {
	Pull       PullRequest `json:"pull"`
	Commits    []string    `json:"commits"`
	CommitTime time.Time   `json:"commitTime"`
	Comments   []Comment   `json:"comments"`
	HoldEvents []HoldEvent `json:"holdEvents"`
	// HeadPushes are the force-pushes that replaced the head, oldest first as GitHub lists them.
	HeadPushes []HeadPush `json:"headPushes"`
	Statuses   []Status   `json:"statuses"`
	Checks     []Check    `json:"checks"`
	// CommitDetails is the complete ordered SDK evidence underlying Commits.
	CommitDetails []*gh.RepositoryCommit `json:"-"`
}

// Receipt describes verified observations, not authorization to act.
type Receipt struct {
	Number        int
	URL           string
	Author        string
	HeadRepo      string
	Base          string
	HeadSHA       string
	CommentID     int64
	RequestedHead string
	ObservedHead  string
	// ObservedBody is the verified PR body for callers that perform additional read-back checks.
	ObservedBody string `json:"-"`
	Outcome      string
}
