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

	gh "github.com/google/go-github/v69/github"

	githublib "github.com/Azure/ARO-HCP/tooling/github"
	"github.com/Azure/ARO-HCP/tooling/github/prow"
)

// HoldReleaser requests cancellation of a proven retry-exhaustion hold.
type HoldReleaser interface {
	ReleaseHold(ctx context.Context, request prow.HoldRequest) (prow.Result, error)
}

// HoldCloser authorizes closing a proven retry-exhaustion hold whose content no
// longer matches a fresh render of the base, and records the reason for reviewers.
type HoldCloser interface {
	CloseHold(ctx context.Context, request prow.CloseRequest) (prow.Result, error)
}

// imageUpdaterRequiredChecks are the gates an image digest proposal must pass
// before a merge-bot retry hold can be released.
var imageUpdaterRequiredChecks = []string{"ci/pipeline-gate", "ci/prow/e2e-parallel"}

// newImageUpdaterGuard binds the shared prow guards to the installation token.
func newImageUpdaterGuard(repository, token, actor string) (*prow.Client, error) {
	api := gh.NewClient(&http.Client{Transport: &tokenTransport{token: token}})
	client, err := githublib.NewClient(repository, api)
	if err != nil {
		return nil, fmt.Errorf("build the prow client: %w", err)
	}
	bound, err := client.WithActor(actor)
	if err != nil {
		return nil, fmt.Errorf("bind the prow actor: %w", err)
	}
	releaser, err := prow.New(bound, prow.Config{
		Repository: repository,
		Actors: prow.Actors{
			Writer:      actor,
			RetryBots:   []string{"openshift-merge-bot[bot]"},
			Controllers: []string{"openshift-ci[bot]", "openshift-merge-bot[bot]"},
		},
		BudgetNamespace: "image-updater",
		RequiredChecks:  imageUpdaterRequiredChecks,
	})
	if err != nil {
		return nil, fmt.Errorf("build the image-updater guard: %w", err)
	}
	return releaser, nil
}

// newHoldReleaser binds the shared prow guards to the installation token.
func newHoldReleaser(repository, token, actor string) (HoldReleaser, error) {
	return newImageUpdaterGuard(repository, token, actor)
}

// newHoldCloser binds the shared prow guards to the installation token.
func newHoldCloser(repository, token, actor string) (HoldCloser, error) {
	return newImageUpdaterGuard(repository, token, actor)
}

// closeSupersededHeld asks the shared guard to authorize closing a held proposal
// whose content no longer matches a fresh render of the base, then closes it via
// the publisher so proposal identity is revalidated at the write. The reason
// comment lands before the state change so a failed close still leaves an audit
// trail. Human and unexplained holds are refused by the guard.
func (o *Options) closeSupersededHeld(ctx context.Context, prior *githublib.PullRequest) bool {
	if o.closerFor == nil {
		return false
	}
	closer, err := o.closerFor(ctx)
	if err != nil {
		fmt.Fprintf(o.log, "publish: cannot prepare hold close: %v\n", err)
		return false
	}
	result, err := closer.CloseHold(ctx, prow.CloseRequest{
		Number:       prior.Number,
		ExpectedHead: prior.HeadSHA,
		Reason:       "the held proposal no longer matches a fresh render of the base; its rolling branch must be republished from current main",
	})
	if err != nil {
		if errors.Is(err, prow.ErrNotEligible) {
			fmt.Fprintf(o.log, "publish: %s hold is not closeable: %v\n", o.input.Branch, err)
			return false
		}
		fmt.Fprintf(o.log, "publish: %s hold close failed: %v\n", o.input.Branch, err)
		return false
	}
	switch result.Receipt.Outcome {
	case "not-applicable":
		fmt.Fprintf(o.log, "publish: %s close not applicable: %s\n", o.input.Branch, result.Detail)
		return false
	case "requested", "duplicate":
	default:
		fmt.Fprintf(o.log, "publish: %s hold close not confirmed: %s\n", o.input.Branch, result.Detail)
		return false
	}
	publisher, err := o.publisherFor(ctx)
	if err != nil {
		fmt.Fprintf(o.log, "publish: cannot prepare the close of %s: %v\n", o.input.Branch, err)
		return false
	}
	if err := publisher.ClosePullRequest(ctx, *prior, o.input.Marker); err != nil {
		fmt.Fprintf(o.log, "publish: cannot close %s: %v\n", o.input.Branch, err)
		return false
	}
	fmt.Fprintf(o.log, "publish: closed %s as superseded\n", o.input.Branch)
	return true
}

// releaseHold asks the shared guard to cancel a proven retry-exhaustion hold.
// Human holds and failing required checks are refused by the guard.
func (o *Options) releaseHold(ctx context.Context, prior *githublib.PullRequest) {
	if o.holdsFor == nil {
		return
	}
	releaser, err := o.holdsFor(ctx)
	if err != nil {
		fmt.Fprintf(o.log, "publish: cannot prepare hold release: %v\n", err)
		return
	}
	result, err := releaser.ReleaseHold(ctx, prow.HoldRequest{
		Number:       prior.Number,
		ExpectedHead: prior.HeadSHA,
		Reason:       "required image gates are green and the retry hold targets an exhausted attempt",
	})
	if err != nil {
		if errors.Is(err, prow.ErrNotEligible) {
			fmt.Fprintf(o.log, "publish: %s hold is not releasable: %v\n", o.input.Branch, err)
			return
		}
		fmt.Fprintf(o.log, "publish: %s hold release failed: %v\n", o.input.Branch, err)
		return
	}
	switch result.Receipt.Outcome {
	case "requested", "duplicate":
		fmt.Fprintf(o.log, "publish: requested hold release on %s\n", o.input.Branch)
	default:
		fmt.Fprintf(o.log, "publish: hold release not applicable on %s: %s\n", o.input.Branch, result.Detail)
	}
}
