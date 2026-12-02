// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package toolchain

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	gh "github.com/google/go-github/v69/github"
)

// MaintainUpgrade requests a branch update only for the existing owned, still-needed Go PR.
func MaintainUpgrade(ctx context.Context, plan Plan, readToken, writeToken string) (string, error) {
	if readToken == "" || writeToken == "" || readToken == writeToken {
		return "", fmt.Errorf("maintenance requires distinct read and write tokens")
	}
	if plan.Repo != Repository || len(plan.OverlappingPRs) != 1 || plan.OverlappingPRs[0].Number <= 0 {
		return "", fmt.Errorf("maintenance requires one planned Go upgrade PR")
	}
	transport := &http.Client{Timeout: time.Minute}
	reader := gh.NewClient(transport).WithAuthToken(readToken)
	writer := gh.NewClient(transport).WithAuthToken(writeToken)
	const owner, repo = "Azure", "ARO-HCP"
	number := plan.OverlappingPRs[0].Number
	pull, _, err := reader.PullRequests.Get(ctx, owner, repo, number)
	if err != nil {
		return "", fmt.Errorf("read Go upgrade PR #%d: %w", number, err)
	}
	target, reason := branchUpdateTarget(pull)
	if reason != "" {
		return reason, nil
	}
	base := pull.GetBase().GetSHA()
	body, err := readGitHubFile(ctx, plan.Repo, "go.work", base)
	if err != nil {
		return "", fmt.Errorf("read Go pins for maintenance: %w", err)
	}
	if err := checkPublicationTarget(body, target); err != nil {
		if errors.Is(err, ErrBlocked) {
			return err.Error(), nil
		}
		return "", err
	}
	_, _, err = writer.PullRequests.UpdateBranch(ctx, owner, repo, number, &gh.PullRequestBranchUpdateOptions{ExpectedHeadSHA: pull.Head.SHA})
	var accepted *gh.AcceptedError
	if err != nil && !errors.As(err, &accepted) {
		return "", fmt.Errorf("update Go upgrade PR #%d: %w", number, err)
	}
	return fmt.Sprintf("Requested a branch update for Go upgrade PR #%d", number), nil
}

// Checks the live PR identity, hold state, and GitHub mergeability before using the branch target.
func branchUpdateTarget(pull *gh.PullRequest) (string, string) {
	if pull.GetState() != "open" || pull.GetDraft() || pull.GetUser().GetLogin() != goUpgradeActor ||
		pull.GetHead().GetRepo().GetFullName() != Repository || pull.GetBase().GetRepo().GetFullName() != Repository || pull.GetBase().GetRef() != "main" ||
		!publicationSHA.MatchString(pull.GetHead().GetSHA()) || !publicationSHA.MatchString(pull.GetBase().GetSHA()) {
		return "", "No open, ready, owned Go PR to update"
	}
	name, found := strings.CutPrefix(pull.GetHead().GetRef(), goUpgradeBranchPrefix)
	target, original, split := strings.Cut(name, "-")
	if !found || !split || !patchVersion.MatchString("go"+target) || !publicationSHA.MatchString(original) ||
		!strings.Contains("\n"+pull.GetBody()+"\n", "\n<!-- depctl-go-toolchain:"+target+" -->\n") {
		return "", "Go PR ownership marker or branch does not match"
	}
	for _, label := range pull.Labels {
		switch label.GetName() {
		case "do-not-merge/hold", "lgtm":
			return "", "Go PR is held or has LGTM; leaving its head unchanged"
		}
	}
	if pull.GetMergeableState() != "behind" || !pull.GetMergeable() {
		return "", "Go PR is not both behind main and mergeable; leaving its head unchanged"
	}
	return target, ""
}
