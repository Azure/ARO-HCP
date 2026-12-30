// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package dependabot

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/forge/ghapi"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

// PublishUpdate publishes only locally generated Git objects on the exact current main.
// The trusted workflow mints its writer after generation, without taking any agent input.
func (p *NativePublisher) PublishUpdate(ctx context.Context, repo *repository.Repo, request UpdateRequest) (githublib.Receipt, error) {
	var empty githublib.Receipt
	if p.writer == nil {
		return empty, errors.New("publishing dependency updates requires a writer")
	}
	paths, err := request.Validate(ctx, repo)
	if err != nil {
		return empty, fmt.Errorf("validate publication: %w", err)
	}
	origin, err := repo.TopLevel(ctx)
	if err != nil {
		return empty, fmt.Errorf("resolve publication repository: %w", err)
	}
	if origin != p.repository {
		return empty, errors.New("checkout does not match publication repository")
	}
	open, err := p.shared.OpenPullRequests(ctx)
	if err != nil {
		return empty, fmt.Errorf("check open proposals: %w", err)
	}
	match, _ := openUpdate(open, request.Ecosystem, nil, request.Updates)
	if match != 0 {
		if request.Replace == nil || request.Replace.Number != match {
			return p.updateReceipt(ctx, open, match, request)
		}
	}
	reader, err := ghapi.NewWithClient(p.repository, p.api)
	if err != nil {
		return empty, fmt.Errorf("configure security evidence reader: %w", err)
	}
	proposals, err := proposalFiles(ctx, p.repository, open, request.Ecosystem, reader.REST)
	if err != nil {
		return empty, fmt.Errorf("inspect open proposals: %w", err)
	}
	if request.Replace != nil {
		proposals = slices.DeleteFunc(slices.Clone(proposals), func(proposal proposalEvidence) bool {
			return proposal.pull.Number == request.Replace.Number
		})
	}
	covered := coveredProposals(ctx, repo, request.Base, request.Ecosystem, proposals, reader.REST)
	if _, busy := openUpdate(open, request.Ecosystem, covered, request.Updates); busy != 0 {
		return githublib.Receipt{Number: busy, Outcome: "busy"}, nil
	}
	number, err := request.resolvedOverlap(ctx, repo, paths, proposals)
	if err != nil {
		return empty, fmt.Errorf("check publication overlap: %w", err)
	}
	if number != 0 {
		return p.updateReceipt(ctx, open, number, request)
	}
	bot, _, err := p.api.Users.Get(ctx, nativePublicationRobot)
	if err != nil {
		return empty, fmt.Errorf("resolve publication actor: %w", err)
	}
	if bot.GetLogin() != nativePublicationRobot || bot.GetType() != "Bot" || bot.GetID() <= 0 {
		return empty, errors.New("invalid publication actor")
	}
	first := request.Updates[0]
	family := updateFamily(request.Ecosystem, first.Package)
	branch := updateBranchPrefix(request.Ecosystem, family) + request.Base[:12] + "-" + request.Tree[:12]
	if request.Replace != nil {
		branch = request.Replace.Branch
	}
	marker := "<!-- depctl-" + request.Ecosystem + ": " + family + " -->"
	title := "chore(deps): update " + family
	if len(request.Updates) == 1 {
		title = "chore(deps): bump " + first.Package + " to " + first.Target
	}
	var what strings.Builder
	for _, row := range request.Updates {
		fmt.Fprintf(&what, "- `%s` to `%s`\n", row.Package, row.Target)
		for _, number := range row.Alerts {
			fmt.Fprintf(&what, "  - [Dependabot alert %d](https://github.com/%s/security/dependabot/%d)\n", number, p.repository, number)
		}
	}
	body := (githublib.PRDescription{
		What:    strings.TrimSpace(what.String()),
		Why:     "Keep the requested dependencies current across their consumers.",
		Testing: "depctl checked the requested pins against the generated tree. Prow runs the repository checks.",
	}).Markdown() + "\n\n" + marker
	git := repository.PublicationGit{Repo: repo, Remote: "https://github.com/" + p.repository + ".git"}
	old, err := git.RemoteHead(ctx, branch)
	if err != nil {
		return empty, fmt.Errorf("inspect proposal branch: %w", err)
	}
	publication := githublib.PublicationRequest{
		HeadRepository: p.repository, HeadRef: branch,
		BaseRef: "main", ExpectedBase: request.Base, ExpectedFiles: paths,
		Actor: nativePublicationRobot, Marker: marker, Title: title, Body: body,
		ReadyForReview: true, RecordWorkflowRun: true,
	}
	head := ""
	if request.Replace != nil {
		stale := staleReplacement(open, request.Replace, p.repository, marker)
		if stale == nil {
			return empty, errors.New("stale proposal changed before replacement")
		}
		if old != request.Replace.Head {
			return empty, errors.New("stale proposal branch moved before replacement")
		}
		head, err = request.publicationHead(ctx, git, branch, "", title, bot.GetID())
		if err != nil {
			return empty, fmt.Errorf("prepare replacement: %w", err)
		}
		if err := git.Replace(ctx, request.Base, branch, old, head); err != nil {
			return empty, fmt.Errorf("replace stale proposal branch: %w", err)
		}
		publication.ExpectedNumber = stale.Number
		publication.ExpectedTitle = stale.Title
		publication.ExpectedBody = stale.Body
		publication.ReplaceExisting = true
	} else {
		head, err = request.publicationHead(ctx, git, branch, old, title, bot.GetID())
		if err != nil {
			return empty, fmt.Errorf("prepare publication: %w", err)
		}
		if err := git.Push(ctx, request.Base, branch, old, head, old != ""); err != nil {
			return empty, fmt.Errorf("publish branch: %w", err)
		}
	}
	publication.ExpectedHead = head
	receipt, err := p.shared.Publish(ctx, publication)
	if err != nil {
		return receipt, fmt.Errorf("publish proposal: %w", err)
	}
	return receipt, nil
}

// StaleReplacement returns the current open PR only when every identity and
// protection precondition still matches the prepared replacement.
func staleReplacement(open []githublib.PullRequest, replacement *Replacement, repository, marker string) *githublib.PullRequest {
	for i := range open {
		pr := &open[i]
		if pr.Number != replacement.Number {
			continue
		}
		if pr.Author != nativePublicationRobot || pr.HeadRepo != repository || pr.BaseRepo != repository || pr.BaseRef != "main" {
			return nil
		}
		if pr.HeadRef != replacement.Branch || pr.HeadSHA != replacement.Head || pr.BaseSHA != replacement.Base {
			return nil
		}
		for _, label := range pr.Labels {
			if label == policy.HoldLabel || label == "lgtm" {
				return nil
			}
		}
		if !strings.Contains("\n"+pr.Body+"\n", "\n"+marker+"\n") {
			return nil
		}
		return pr
	}
	return nil
}

// Resume a push interrupted before PR creation only for the exact planned commit chain.
func (r UpdateRequest) publicationHead(ctx context.Context, git repository.PublicationGit, branch, old, title string, botID int64) (string, error) {
	if old == "" {
		head, err := commitPublication(ctx, git, r.Metadata, []string{r.Base}, botID, title+"\n")
		if err != nil {
			return "", fmt.Errorf("commit metadata: %w", err)
		}
		if r.Tree == r.Metadata {
			return head, nil
		}
		return commitPublication(ctx, git, r.Tree, []string{head}, botID, "chore(deps): regenerate Go vendor trees\n")
	}
	if err := git.Fetch(ctx, branch); err != nil {
		return "", fmt.Errorf("fetch interrupted proposal: %w", err)
	}
	trees := []string{r.Tree}
	if r.Tree != r.Metadata {
		trees = append(trees, r.Metadata)
	}
	commit := old
	for _, tree := range trees {
		line, err := git.Run(ctx, nil, "show", "-s", "--format=%T %P %ae", commit, "--")
		if err != nil {
			return "", fmt.Errorf("read proposal commit: %w", err)
		}
		fields := strings.Split(line, " ")
		if len(fields) != 3 || fields[0] != tree || fields[2] != publicationEmail(botID) {
			return "", errors.New("existing branch does not match the planned robot commits")
		}
		commit = fields[1]
	}
	if commit != r.Base {
		return "", errors.New("existing branch has a different base")
	}
	return old, nil
}
