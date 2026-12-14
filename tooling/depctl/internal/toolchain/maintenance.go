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

	automation "github.com/Azure/ARO-HCP/tooling/github"
)

// MaintainUpgrade recovers compiler-blocked CI or updates the branch of the still-needed Go PR.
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
	if plan.Builder == nil {
		return "", blockedf("no promoted Prow builder evidence")
	}
	github, err := automation.NewClient(plan.Repo, reader)
	if err != nil {
		return "", fmt.Errorf("configure Go upgrade reader: %w", err)
	}
	github, err = github.WithWriter(writer)
	if err != nil {
		return "", fmt.Errorf("configure Go upgrade writer: %w", err)
	}
	github, err = github.WithActor(goUpgradeActor)
	if err != nil {
		return "", fmt.Errorf("bind Go upgrade bot identity: %w", err)
	}
	pull, err := github.PullRequest(ctx, plan.OverlappingPRs[0].Number)
	if err != nil {
		return "", fmt.Errorf("read Go upgrade PR: %w", err)
	}
	if outcome, err := retestBuilderFailures(ctx, github, transport, pull, &plan); err != nil || outcome != "" {
		return outcome, err
	}
	return maintainUpgrade(ctx, plan, reader, writer, readGitHubFile)
}

// Checks the live PR and its base pins before requesting a branch update.
func maintainUpgrade(ctx context.Context, plan Plan, reader, writer *gh.Client,
	readFile func(context.Context, string, string, string) (string, error)) (string, error) {
	const owner, repo = "Azure", "ARO-HCP"
	number := plan.OverlappingPRs[0].Number
	pull, _, err := reader.PullRequests.Get(ctx, owner, repo, number)
	if err != nil {
		return "", fmt.Errorf("read Go upgrade PR #%d: %w", number, err)
	}
	target, reason := branchUpdateTarget(pull)
	if target != "" && target != plan.Target {
		return fmt.Sprintf("Go upgrade PR #%d targets Go %s, not planned Go %s; leaving it open and unchanged", number, target, plan.Target), nil
	}
	if reason != "" {
		return reason, nil
	}
	base := pull.GetBase().GetSHA()
	body, err := readFile(ctx, plan.Repo, "go.work", base)
	if err != nil {
		return "", fmt.Errorf("read Go pins for maintenance: %w", err)
	}
	if err := checkPublicationTarget(body, target); err != nil {
		if errors.Is(err, ErrBlocked) {
			return err.Error(), nil
		}
		return "", fmt.Errorf("check maintenance target for Go upgrade PR #%d: %w", number, err)
	}
	fresh, _, err := reader.PullRequests.Get(ctx, owner, repo, number)
	if err != nil {
		return "", fmt.Errorf("recheck Go upgrade PR #%d before branch update: %w", number, err)
	}
	freshTarget, reason := branchUpdateTarget(fresh)
	if reason != "" {
		return reason, nil
	}
	if freshTarget != target || fresh.GetHead().GetRef() != pull.GetHead().GetRef() ||
		fresh.GetHead().GetSHA() != pull.GetHead().GetSHA() || fresh.GetBase().GetSHA() != base {
		return fmt.Sprintf("Go upgrade PR #%d changed during maintenance; leaving its head unchanged", number), nil
	}
	_, _, err = writer.PullRequests.UpdateBranch(ctx, owner, repo, number, &gh.PullRequestBranchUpdateOptions{ExpectedHeadSHA: fresh.Head.SHA})
	var accepted *gh.AcceptedError
	if err != nil && !errors.As(err, &accepted) {
		return "", fmt.Errorf("update Go upgrade PR #%d: %w", number, err)
	}
	return fmt.Sprintf("Requested a branch update for Go upgrade PR #%d", number), nil
}

// Identifies the owned branch target and reports why the live PR cannot be updated.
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
			return target, "Go PR is held or has LGTM; leaving its head unchanged"
		}
	}
	if pull.GetMergeableState() != "behind" || !pull.GetMergeable() {
		return target, "Go PR is not both behind main and mergeable; leaving its head unchanged"
	}
	return target, ""
}
