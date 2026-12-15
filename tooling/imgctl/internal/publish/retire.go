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

package publish

import (
	"context"
	"fmt"
	"log/slog"

	githublib "github.com/Azure/ARO-HCP/tooling/github"
	"github.com/Azure/ARO-HCP/tooling/github/gitops"
)

type retirementSource interface {
	OpenPullRequests(context.Context) ([]githublib.PullRequest, error)
	RequestRedundantClose(context.Context, githublib.PullRequest) (githublib.Receipt, error)
	HasRedundantClose(context.Context, int) (bool, error)
}

// Retire requests Prow closure only if the owned proposal adds nothing to the current base.
func Retire(ctx context.Context, input Input, token TokenSource) (bool, error) {
	if input.Base != "main" {
		return false, nil
	}
	if token == nil {
		return false, fmt.Errorf("retiring a proposal requires a token source")
	}
	value, err := token(ctx)
	if err != nil {
		return false, err
	}
	publisher, err := newPublisher(input.HeadRepo, value, input.Actor)
	if err != nil {
		return false, err
	}
	git := gitops.New(input.Repo, "https://github.com/"+input.HeadRepo+".git", gitops.TokenSource(token))
	return retire(ctx, publisher, git, input)
}

// Requests closure for owned proposals whose complete merge introduces no changes.
func retire(ctx context.Context, source retirementSource, git gitOps, input Input) (bool, error) {
	open, err := source.OpenPullRequests(ctx)
	if err != nil {
		return false, fmt.Errorf("list open proposals: %w", err)
	}
	requested := false
	for _, proposal := range open {
		if !ownsRetirement(input, proposal) {
			continue
		}
		pending, err := source.HasRedundantClose(ctx, proposal.Number)
		if err != nil {
			return requested, fmt.Errorf("check pending retirement of proposal %d: %w", proposal.Number, err)
		}
		if pending {
			slog.InfoContext(ctx, "waiting for Prow to close image proposal", "pullRequest", proposal.Number)
			return true, nil
		}
		base, err := git.RemoteTip(ctx, input.Base)
		if err != nil {
			return requested, fmt.Errorf("read retirement base: %w", err)
		}
		if base == "" {
			return requested, fmt.Errorf("cannot find retirement base %s", input.Base)
		}
		for _, sha := range []string{base, proposal.HeadSHA} {
			if err := git.Fetch(ctx, sha); err != nil {
				return requested, fmt.Errorf("fetch retirement revision %s: %w", sha, err)
			}
		}
		unchanged, err := git.SameChanges(ctx, base, proposal.HeadSHA, base, base)
		if err != nil {
			return requested, fmt.Errorf("compare proposal %d with current base: %w", proposal.Number, err)
		}
		if !unchanged {
			slog.InfoContext(ctx, "image proposal still changes the base", "pullRequest", proposal.Number)
			continue
		}
		tip, err := git.RemoteTip(ctx, input.Base)
		if err != nil {
			return requested, fmt.Errorf("recheck retirement base: %w", err)
		}
		if tip != base {
			slog.InfoContext(ctx, "image proposal retirement base moved", "pullRequest", proposal.Number)
			continue
		}
		if _, err := source.RequestRedundantClose(ctx, proposal); err != nil {
			return requested, fmt.Errorf("request retirement of proposal %d: %w", proposal.Number, err)
		}
		slog.InfoContext(ctx, "requested Prow retirement of redundant image proposal", "pullRequest", proposal.Number)
		requested = true
	}
	return requested, nil
}

// Matches an open proposal to the image updater's rolling branch and ownership marker.
func ownsRetirement(input Input, proposal githublib.PullRequest) bool {
	return proposal.State == "open" && !proposal.Merged &&
		proposal.Author == input.Actor && proposal.HeadRepo == input.HeadRepo && proposal.HeadRef == input.Branch &&
		proposal.BaseRepo == input.HeadRepo && proposal.BaseRef == input.Base && hasMarker(proposal.Body, input.Marker)
}
