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

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	automation "github.com/Azure/ARO-HCP/tooling/github"
)

// PublishDraft pushes the validated candidate and verifies the resulting owned draft.
func PublishDraft(ctx context.Context, root string, plan Plan, readToken, writeToken string) (automation.Receipt, error) {
	var empty automation.Receipt
	if readToken == "" || writeToken == "" || readToken == writeToken {
		return empty, fmt.Errorf("draft publication requires distinct read and write tokens")
	}
	head, paths, err := PublicationCandidate(ctx, root, plan)
	if err != nil {
		return empty, err
	}
	if err := verifyDefaultHead(ctx, plan.Repo, plan.BaseSHA); err != nil {
		return empty, err
	}
	open, err := openUpgrades(ctx, plan.Repo)
	if err != nil {
		return empty, fmt.Errorf("check for duplicate automated Go drafts: %w", err)
	}
	if len(open) != 0 {
		return empty, blockedf("automated Go upgrade PR #%d is already open", open[0].Number)
	}
	if err := draftNotificationsSafe(ctx); err != nil {
		return empty, err
	}
	transport := &http.Client{Timeout: time.Minute}
	api := gh.NewClient(transport).WithAuthToken(readToken)
	writer := gh.NewClient(transport).WithAuthToken(writeToken)
	client, err := automation.NewClient(plan.Repo, api)
	if err != nil {
		return empty, fmt.Errorf("configure GitHub reader: %w", err)
	}
	client, err = client.WithWriter(writer)
	if err != nil {
		return empty, fmt.Errorf("configure GitHub writer: %w", err)
	}
	client, err = client.WithActor(goUpgradeActor)
	if err != nil {
		return empty, fmt.Errorf("bind draft owner: %w", err)
	}
	branch := goUpgradeBranchPrefix + plan.Target + "-" + head
	repo, err := repository.Open(root)
	if err != nil {
		return empty, fmt.Errorf("open publication checkout: %w", err)
	}
	marker := "<!-- depctl-go-toolchain:" + plan.Target + " -->"
	receipt, err := publishPushedCandidate(ctx, repo, "https://github.com/"+plan.Repo+".git", api, client.Publish, automation.PublicationRequest{
		HeadRepository: plan.Repo, HeadRef: branch, ExpectedHead: head, BaseRef: "main", ExpectedBase: plan.BaseSHA,
		Actor: goUpgradeActor, Marker: marker, Title: "fix(toolchain): bump Go to " + plan.Target,
		Body:          "### What\n\nBumps the Go compiler pins to " + plan.Target + ".\n\n### Testing\n\nThe candidate passes regeneration and repository checks with the target compiler.\n\n" + marker,
		ExpectedFiles: paths,
	})
	if err != nil {
		return receipt, fmt.Errorf("publish and verify draft: %w", err)
	}
	pull, _, err := api.PullRequests.Get(ctx, "Azure", "ARO-HCP", receipt.Number)
	if err != nil {
		return receipt, fmt.Errorf("check draft reviewers: %w: %w", automation.ErrIndeterminate, err)
	}
	if !pull.GetDraft() || len(pull.RequestedTeams) != 0 {
		return receipt, fmt.Errorf("published proposal is not an unassigned draft: %w", automation.ErrIndeterminate)
	}
	for _, reviewer := range pull.RequestedReviewers {
		if reviewer.GetType() != "Bot" {
			return receipt, fmt.Errorf("published draft has a human reviewer request: %w", automation.ErrIndeterminate)
		}
	}
	return receipt, nil
}

// PublishPushedCandidate cleans up the candidate branch on publication failure only if it has no PR.
func publishPushedCandidate(ctx context.Context, repo *repository.Repo, remote string, api *gh.Client, publish func(context.Context, automation.PublicationRequest) (automation.Receipt, error), request automation.PublicationRequest) (automation.Receipt, error) {
	ref := "refs/heads/" + request.HeadRef
	if _, err := repo.NativeGit(ctx, nil, "", "-c", "credential.helper=!gh auth git-credential", "push", "--force-with-lease="+ref+":", remote, request.ExpectedHead+":"+ref); err != nil {
		return automation.Receipt{}, fmt.Errorf("push verified Go candidate: %w", err)
	}
	receipt, err := publish(ctx, request)
	if err == nil || receipt.Number != 0 {
		return receipt, err
	}
	owner, name, _ := strings.Cut(request.HeadRepository, "/")
	pulls, response, readErr := api.PullRequests.List(ctx, owner, name, &gh.PullRequestListOptions{
		State: "all", Head: owner + ":" + request.HeadRef, ListOptions: gh.ListOptions{PerPage: 1},
	})
	if readErr != nil {
		return receipt, errors.Join(err, fmt.Errorf("check candidate branch PRs before cleanup: %w", readErr))
	}
	if pulls == nil || len(pulls) != 0 || response.NextPage != 0 {
		return receipt, err
	}
	// The lease prevents deletion if the branch no longer points at our candidate.
	if _, deleteErr := repo.NativeGit(ctx, nil, "", "-c", "credential.helper=!gh auth git-credential", "push", "--force-with-lease="+ref+":"+request.ExpectedHead, remote, ":"+ref); deleteErr != nil {
		return receipt, errors.Join(err, fmt.Errorf("clean up unpublished candidate branch: %w", deleteErr))
	}
	return receipt, err
}
