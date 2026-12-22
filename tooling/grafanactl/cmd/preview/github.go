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

package preview

import (
	"context"
	"errors"
	"fmt"
	"os"

	gh "github.com/google/go-github/v69/github"

	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

// This file holds the GitHub operations needed for the grafanactl cleanup commands.

// pullRequestState is the state a pull request is in.
type pullRequestState string

const (
	stateOpen    pullRequestState = "open"
	stateClosed  pullRequestState = "closed"  // a pull request that is closed or merged.
	stateMissing pullRequestState = "missing" // a pull request for a private repo or when GitHub answers with HTTP 404.
)

// pullRequestReader reports the state of a pull request.
type pullRequestReader interface {
	getPullRequestState(ctx context.Context, number int) (pullRequestState, error)
}

// commentOutcome is what one write to the preview comment did.
type commentOutcome string

const (
	commentWritten    commentOutcome = "written"    // the comment now holds the body of the write.
	commentAbsent     commentOutcome = "absent"     // the pull request carries no preview comment.
	commentSuperseded commentOutcome = "superseded" // a newer run holds the comment, and its content stands.
)

// commentUpdater replaces the body of the preview comment, and reports what the
// write did. The version orders this write against the writes of a preview
// creation that overlaps it.
type commentUpdater interface {
	updateMarkedComment(ctx context.Context, number int, marker, body string, version int64) (commentOutcome, error)
}

// cleanupClient is the GitHub client for the cleanup commands.
type cleanupClient struct {
	client *githublib.Client
}

// getPullRequestState reports whether a pull request is open, closed or merged,
// or no longer there.
func (c cleanupClient) getPullRequestState(ctx context.Context, number int) (pullRequestState, error) {
	state, err := c.client.PullRequestState(ctx, number)
	if errors.Is(err, githublib.ErrNotFound) {
		return stateMissing, nil
	}
	if err != nil {
		// The shared client already names the pull request in the error.
		return "", err
	}

	switch pullRequestState(state) {
	case stateOpen, stateClosed:
		return pullRequestState(state), nil
	default:
		return "", fmt.Errorf("pull request %d reports the unexpected state %q", number, state)
	}
}

// updateMarkedComment updates the body of the preview comment, and reports what
// the write did. This function only updates a comment; it never adds one.
//
// The version carries the start of this run, so a preview creation that is
// still running writes an older version and cannot put its links back.
func (c cleanupClient) updateMarkedComment(ctx context.Context, number int, marker, body string, version int64) (commentOutcome, error) {
	receipt, err := c.client.UpdateMarkedComment(ctx, number, marker, body, githublib.WithCommentVersion(version))
	if err != nil {
		return "", err
	}

	switch receipt.Outcome {
	case githublib.OutcomeAbsent:
		return commentAbsent, nil
	case githublib.OutcomeSuperseded:
		return commentSuperseded, nil
	default:
		return commentWritten, nil
	}
}

// buildCleanupClientFromEnvironment builds the GitHub access the cleanup
// commands use. An empty actor is for a command that only reads: the actor
// names the account whose comments the client may edit and delete.
//
// The token is required here, which the preview creation does not do. Creation
// reports its links in the job log when no token is set, and leaves the comment
// out.
func buildCleanupClientFromEnvironment(repoOwner, repoName, actor string) (cleanupClient, error) {
	token := os.Getenv(githubTokenVariable)
	if token == "" {
		return cleanupClient{}, fmt.Errorf("%s must be set", githubTokenVariable)
	}

	client, err := githublib.NewClient(repoOwner+"/"+repoName, gh.NewClient(nil).WithAuthToken(token))
	if err != nil {
		return cleanupClient{}, fmt.Errorf("failed to create GitHub client: %w", err)
	}
	if actor == "" {
		return cleanupClient{client: client}, nil
	}

	// The client edits and deletes only the comments of the bound account, and
	// it cannot ask GitHub which account an App installation token belongs to.
	bound, err := client.WithActor(actor)
	if err != nil {
		return cleanupClient{}, fmt.Errorf("failed to bind the GitHub actor: %w", err)
	}
	return cleanupClient{client: bound}, nil
}
