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
	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

// PublishDraft pushes the prepared candidate and verifies the owned pull request is ready for review.
func PublishDraft(ctx context.Context, root string, plan Plan, readToken, writeToken string) (githublib.Receipt, error) {
	var empty githublib.Receipt
	if readToken == "" || writeToken == "" || readToken == writeToken {
		return empty, fmt.Errorf("draft publication requires distinct read and write tokens")
	}
	head, paths, err := PublicationCandidate(ctx, root, plan)
	if err != nil {
		return empty, err
	}
	base, err := checkPublicationReadiness(ctx, plan)
	if err != nil {
		return empty, err
	}
	transport := &http.Client{Timeout: time.Minute}
	api := gh.NewClient(transport).WithAuthToken(readToken)
	writer := gh.NewClient(transport).WithAuthToken(writeToken)
	client, err := githublib.NewClient(plan.Repo, api)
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
	body := (githublib.PRDescription{
		What:    "Bumps the Go compiler pins to `" + plan.Target + "`.",
		Why:     "Keeps builds and CI on the same Go release.",
		Testing: "depctl verifies the prepared upgrade candidate and its base before publication. Prow checks the bump before merge.",
	}).Markdown() + "\n\n" + marker
	checkedBases := map[string]bool{base: true}
	receipt, err := publishPushedCandidate(ctx, repo, "https://github.com/"+plan.Repo+".git", api, client.Publish, githublib.PublicationRequest{
		HeadRepository: plan.Repo, HeadRef: branch, ExpectedHead: head, BaseRef: "main", ExpectedBase: plan.BaseSHA,
		AllowBaseAdvance: true,
		ValidateCreateBase: func(ctx context.Context, base string) error {
			if checkedBases[base] {
				return nil
			}
			if err := checkPublicationBase(ctx, plan, base); err != nil {
				return err
			}
			checkedBases[base] = true
			return nil
		},
		ReadyForReview: true, RecordWorkflowRun: true,
		Actor: goUpgradeActor, Marker: marker, Title: "fix(toolchain): bump Go to " + plan.Target,
		Body:          body,
		ExpectedFiles: paths,
	})
	if err != nil {
		return receipt, fmt.Errorf("publish and verify Go toolchain PR: %w", err)
	}
	return receipt, nil
}

// PublishPushedCandidate cleans up the candidate branch on publication failure only if it has no PR.
func publishPushedCandidate(ctx context.Context, repo *repository.Repo, remote string, api *gh.Client, publish func(context.Context, githublib.PublicationRequest) (githublib.Receipt, error), request githublib.PublicationRequest) (githublib.Receipt, error) {
	ref := "refs/heads/" + request.HeadRef
	if _, err := repo.NativeGit(ctx, nil, "", "-c", "credential.helper=!gh auth git-credential", "push", "--force-with-lease="+ref+":", remote, request.ExpectedHead+":"+ref); err != nil {
		return githublib.Receipt{}, fmt.Errorf("push verified Go candidate: %w", err)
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
