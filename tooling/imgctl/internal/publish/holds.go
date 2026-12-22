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
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	gh "github.com/google/go-github/v69/github"

	githublib "github.com/Azure/ARO-HCP/tooling/github"
	"github.com/Azure/ARO-HCP/tooling/github/prow"
)

// holdCanceler requests cancellation through the shared Prow guard.
type holdCanceler interface {
	ReleaseHold(context.Context, prow.HoldRequest) (prow.Result, error)
}

// HoldReleaser reconciles a proven retry-exhaustion hold through Prow.
type HoldReleaser interface {
	holdCanceler
	InspectRetryHold(context.Context, githublib.PullRequest) (prow.RetryHoldState, error)
	HasHumanReview(context.Context, int) (bool, error)
	RequiredCI(context.Context, githublib.PullRequest) (holdCanceler, error)
	RetryProposal(context.Context, githublib.PullRequest) (prow.Result, error)
}

// holdRecovery binds hold provenance and current Prow policy to one proposal source.
type holdRecovery struct {
	*prow.Client
	github *githublib.Client
	config prow.Config
}

// newHoldReleaser binds the shared prow guards to the installation token.
func newHoldReleaser(repository, token, actor string) (HoldReleaser, error) {
	api := gh.NewClient(&http.Client{Transport: &tokenTransport{token: token}})
	client, err := githublib.NewClient(repository, api)
	if err != nil {
		return nil, fmt.Errorf("build the hold-release client: %w", err)
	}
	bound, err := client.WithActor(actor)
	if err != nil {
		return nil, fmt.Errorf("bind the hold-release actor: %w", err)
	}
	config := prow.Config{
		Repository: repository,
		Actors: prow.Actors{
			Writer:      actor,
			RetryBots:   []string{"openshift-merge-bot[bot]"},
			Controllers: []string{"openshift-ci[bot]", "openshift-merge-bot[bot]"},
		},
		BudgetNamespace: "image-updater",
		RequiredChecks:  []string{pipelineGate},
		HoldRetryAfter:  10 * time.Minute,
	}
	releaser, err := prow.New(bound, config)
	if err != nil {
		return nil, fmt.Errorf("build the hold-release guard: %w", err)
	}
	return &holdRecovery{Client: releaser, github: bound, config: config}, nil
}

// HasHumanReview reports submitted reviews before the publisher replaces a head.
func (h *holdRecovery) HasHumanReview(ctx context.Context, number int) (bool, error) {
	return h.github.HasHumanReview(ctx, number)
}

// RequiredCI binds Prow's applicable job contexts to the guarded operations.
func (h *holdRecovery) RequiredCI(ctx context.Context, pull githublib.PullRequest) (holdCanceler, error) {
	files, err := h.github.PullRequestFiles(ctx, pull.Number, pull.HeadSHA)
	if err != nil {
		return nil, err
	}
	checks, err := readRequiredChecks(ctx, pull.BaseRepo, pull.BaseRef, files)
	if err != nil {
		return nil, err
	}
	config := h.config
	config.RequiredChecks = checks
	return prow.New(h.github, config)
}

// recoverHeld clears stale retry holds or recovers the held head through Prow.
func (o *Options) recoverHeld(ctx context.Context, prior *githublib.PullRequest, newCandidate bool) decision {
	keep := decision{skip: true, held: true}
	if o.holdsFor == nil {
		fmt.Fprintf(o.log, "publish: %s is held and no recovery guard is available\n", o.input.Branch)
		return keep
	}
	guard, err := o.holdsFor(ctx)
	if err != nil {
		fmt.Fprintf(o.log, "publish: cannot prepare hold recovery: %v\n", err)
		return keep
	}
	state, err := guard.InspectRetryHold(ctx, *prior)
	if err != nil {
		fmt.Fprintf(o.log, "publish: %s hold recovery deferred: %v\n", o.input.Branch, err)
		return keep
	}
	if newCandidate && !state.Reviewed && !slices.Contains(prior.Labels, "lgtm") {
		reviewed, err := guard.HasHumanReview(ctx, prior.Number)
		if err != nil {
			fmt.Fprintf(o.log, "publish: cannot verify human reviews on %s: %v\n", o.input.Branch, err)
			if state.HoldsCurrentHead {
				return keep
			}
		}
		if err == nil && !reviewed {
			fmt.Fprintf(o.log, "publish: refreshing %s after retry exhaustion\n", o.input.Branch)
			return decision{}
		}
	}
	if !state.HoldsCurrentHead {
		o.releaseHold(ctx, guard, prior, true)
		if !newCandidate {
			// Retry the current head without waiting for Prow to remove the stale label.
			o.retryProposal(ctx, guard, prior)
		}
		return keep
	}
	ci, err := guard.RequiredCI(ctx, *prior)
	if err != nil {
		fmt.Fprintf(o.log, "publish: cannot verify hold-release CI for %s: %v\n", o.input.Branch, err)
	}
	if err == nil && o.releaseHold(ctx, ci, prior, false) {
		return keep
	}
	o.retryProposal(ctx, guard, prior)
	return keep
}

// retryProposal asks Prow for a retest without modifying the proposal head.
func (o *Options) retryProposal(ctx context.Context, guard HoldReleaser, prior *githublib.PullRequest) {
	result, err := guard.RetryProposal(ctx, *prior)
	if err != nil {
		fmt.Fprintf(o.log, "publish: %s retest deferred: %v\n", o.input.Branch, err)
		return
	}
	if result.Receipt.Outcome == "requested" {
		fmt.Fprintf(o.log, "publish: requested required retest on %s at %s\n", o.input.Branch, prior.HeadSHA)
	}
}

// releaseHold reports whether release makes a retry unnecessary on this pass.
func (o *Options) releaseHold(ctx context.Context, releaser holdCanceler, prior *githublib.PullRequest, superseded bool) bool {
	reason := "current required image checks passed after retry exhaustion"
	if superseded {
		reason = "the image publisher replaced the revision that exhausted its Prow retries"
	}
	result, err := releaser.ReleaseHold(ctx, prow.HoldRequest{
		Number:           prior.Number,
		ExpectedHead:     prior.HeadSHA,
		ExpectedProposal: prior,
		SupersededOnly:   superseded,
		RequireProwRuns:  !superseded,
		Reason:           reason,
	})
	if err != nil {
		fmt.Fprintf(o.log, "publish: %s hold was not released: %v\n", o.input.Branch, err)
		return !errors.Is(err, prow.ErrNotEligible)
	}
	switch result.Receipt.Outcome {
	case "requested":
		fmt.Fprintf(o.log, "publish: requested hold release on %s\n", o.input.Branch)
	case "duplicate":
		return false
	default:
		fmt.Fprintf(o.log, "publish: hold release not applicable on %s: %s\n", o.input.Branch, result.Detail)
	}
	return true
}
