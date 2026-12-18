// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package actions

import (
	"context"
	"errors"
	"fmt"

	githublib "github.com/Azure/ARO-HCP/tooling/github"
	"github.com/Azure/ARO-HCP/tooling/github/eligibility"
	"github.com/Azure/ARO-HCP/tooling/github/prow"
)

// Releases a proven retry hold on a matching candidate after its own CI passes.
func releaseMatchingProposalHold(ctx context.Context, client *githublib.Client, repoName string, prior githublib.PullRequest, proposal *Proposal, verify func(context.Context, string) error) error {
	guard, err := prow.New(client, prow.Config{
		Repository: repoName,
		Actors: prow.Actors{
			Writer: eligibility.Robot, RetryBots: []string{eligibility.MergeBot},
			Controllers: []string{eligibility.ProwBot, eligibility.MergeBot},
		},
		BudgetNamespace: "actions-upgrade",
		RequiredChecks:  []string{"ci/pipeline-gate", "ci/prow/verify"},
	})
	if err != nil {
		return fmt.Errorf("configure Actions hold release: %w", err)
	}
	result, err := guard.ReleaseHold(ctx, prow.HoldRequest{
		Number:                   prior.Number,
		ExpectedHead:             prior.HeadSHA,
		ExpectedProposal:         &prior,
		RequireAllCIGreen:        true,
		VerifySupersededRevision: verify,
		Reason:                   "The held revision was superseded by the validated Actions formatting repair and current-head CI passed.",
	})
	if errors.Is(err, prow.ErrNotEligible) {
		proposal.Reason = err.Error()
		return nil
	}
	if err != nil {
		return fmt.Errorf("release Actions proposal hold: %w", err)
	}
	if result.Receipt.Outcome == "requested" || result.Receipt.Outcome == "duplicate" {
		proposal.Status, proposal.Reason = "hold_release_requested", ""
	}
	return nil
}
