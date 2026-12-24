// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package dependabot

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

// PublishGoUpdate publishes only locally generated Git objects on the exact current main.
// The trusted workflow mints its writer after generation, without taking any agent input.
func (p *NativePublisher) PublishGoUpdate(ctx context.Context, repo *repository.Repo, request GoUpdateRequest) (githublib.Receipt, error) {
	var empty githublib.Receipt
	if p.writer == nil {
		return empty, errors.New("publishing Go updates requires a writer")
	}
	paths, err := request.Validate(ctx, repo)
	if err != nil {
		return empty, fmt.Errorf("validate Go publication: %w", err)
	}
	origin, err := repo.TopLevel(ctx)
	if err != nil {
		return empty, fmt.Errorf("resolve Go publication repository: %w", err)
	}
	if origin != p.repository {
		return empty, errors.New("checkout does not match publication repository")
	}
	open, err := p.shared.OpenPullRequests(ctx)
	if err != nil {
		return empty, fmt.Errorf("check open Go proposals: %w", err)
	}
	if number := openGoUpdate(open, request.Updates); number != 0 {
		return githublib.Receipt{Number: number, Outcome: "existing"}, nil
	}
	bot, _, err := p.api.Users.Get(ctx, nativePublicationRobot)
	if err != nil {
		return empty, fmt.Errorf("resolve Go publication actor: %w", err)
	}
	if bot.GetLogin() != nativePublicationRobot || bot.GetType() != "Bot" || bot.GetID() <= 0 {
		return empty, errors.New("invalid Go publication actor")
	}
	first := request.Updates[0]
	family := goFamily(first.Module)
	branch := goBranchPrefix(family) + request.Base[:12] + "-" + request.Tree[:12]
	marker := "<!-- depctl-go: " + family + " -->"
	title := "chore(deps): update " + family
	if len(request.Updates) == 1 {
		title = "chore(deps): bump " + first.Module + " to " + first.Target
	}
	var what strings.Builder
	for _, row := range request.Updates {
		fmt.Fprintf(&what, "- `%s` to `%s`\n", row.Module, row.Target)
	}
	body := (githublib.PRDescription{
		What:    strings.TrimSpace(what.String()),
		Why:     "Keep Go dependencies current across the modules that use them. Go resolves the required companion updates.",
		Testing: "The maintenance job regenerates and verifies both vendor trees. Prow runs the repository checks.",
	}).Markdown() + "\n\n" + marker
	git := repository.PublicationGit{Repo: repo, Remote: "https://github.com/" + p.repository + ".git"}
	head, err := commitPublication(ctx, git, request.Metadata, []string{request.Base}, bot.GetID(), title+"\n")
	if err != nil {
		return empty, fmt.Errorf("commit Go metadata: %w", err)
	}
	if request.Tree != request.Metadata {
		head, err = commitPublication(ctx, git, request.Tree, []string{head}, bot.GetID(), "chore(deps): regenerate Go vendor trees\n")
		if err != nil {
			return empty, fmt.Errorf("commit vendoring: %w", err)
		}
	}
	if err := git.Push(ctx, request.Base, branch, "", head, false); err != nil {
		return empty, fmt.Errorf("publish Go branch: %w", err)
	}
	receipt, err := p.shared.Publish(ctx, githublib.PublicationRequest{
		HeadRepository: p.repository, HeadRef: branch, ExpectedHead: head,
		BaseRef: "main", ExpectedBase: request.Base, ExpectedFiles: paths,
		Actor: nativePublicationRobot, Marker: marker, Title: title, Body: body,
		ReadyForReview: true, RecordWorkflowRun: true,
	})
	if err != nil {
		return receipt, fmt.Errorf("publish Go proposal: %w", err)
	}
	return receipt, nil
}
