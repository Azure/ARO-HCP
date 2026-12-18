// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package actions

import (
	"context"
	"errors"
	"fmt"
	"strings"

	githublib "github.com/Azure/ARO-HCP/tooling/github"
	"github.com/Azure/ARO-HCP/tooling/github/eligibility"
	"github.com/Azure/ARO-HCP/tooling/github/prow"
)

// Releases a proven retry hold on a matching candidate after its own CI passes.
func releaseMatchingProposalHold(ctx context.Context, client *githublib.Client, repoName string, prior githublib.PullRequest, proposal *Proposal) error {
	guard, err := prow.New(matchingProposalSource{Client: client, expected: prior}, prow.Config{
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
		Number: prior.Number, ExpectedHead: prior.HeadSHA,
		Reason: "The open Actions upgrade matches the validated candidate and current-head CI passed.",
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

// matchingProposalSource requires the same proposal and no failing or pending CI
// beyond Tide. The Prow guard checks required jobs and hold provenance.
type matchingProposalSource struct {
	*githublib.Client
	expected githublib.PullRequest
}

// Snapshot checks the candidate identity and CI in the guard's own evidence read.
func (s matchingProposalSource) Snapshot(ctx context.Context, number int, head string) (githublib.Snapshot, error) {
	snapshot, err := s.Client.Snapshot(ctx, number, head)
	if err != nil {
		return githublib.Snapshot{}, fmt.Errorf("read matching Actions proposal evidence: %w", err)
	}
	p, want := snapshot.Pull, s.expected
	if p.HeadRef != want.HeadRef || p.Author != want.Author || p.Body != want.Body || p.BaseRef != want.BaseRef {
		return githublib.Snapshot{}, fmt.Errorf("proposal identity changed: %w", prow.ErrNotEligible)
	}
	for _, status := range eligibility.LatestStatuses(snapshot.Statuses) {
		if !strings.EqualFold(status.Context, "tide") && status.State != "success" {
			return githublib.Snapshot{}, fmt.Errorf("status %s is %s: %w", status.Context, status.State, prow.ErrNotEligible)
		}
	}
	for _, check := range snapshot.Checks {
		if strings.EqualFold(check.Name, "tide") {
			continue
		}
		if check.Status != "completed" || (check.Conclusion != "success" && check.Conclusion != "neutral" && check.Conclusion != "skipped") {
			return githublib.Snapshot{}, fmt.Errorf("check %s is not green: %w", check.Name, prow.ErrNotEligible)
		}
	}
	return snapshot, nil
}
