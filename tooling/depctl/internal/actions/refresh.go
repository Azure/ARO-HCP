// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package actions

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	githublib "github.com/Azure/ARO-HCP/tooling/github"
	"github.com/Azure/ARO-HCP/tooling/github/eligibility"
)

// Refreshes a same-release proposal only when the validated candidate repairs its comment spacing.
func refreshProposal(ctx context.Context, client *githublib.Client, git repository.PublicationGit, repoName, marker, prefix string, record *Record, prior githublib.PullRequest) error {
	record.Proposal = &Proposal{Number: prior.Number, URL: prior.URL(repoName), Head: prior.HeadSHA, Status: "deferred"}
	proposal := record.Proposal
	if !refreshIdentity(prior, repoName, marker, prefix+record.Latest+"-") || !repository.IsCommit(prior.HeadSHA) ||
		!repository.IsCommit(record.Base) || !repository.IsCommit(record.Head) || !isStableTag(record.Latest) {
		proposal.Reason = "open proposal is not an eligible same-release robot PR"
		return nil
	}
	if err := git.Fetch(ctx, prior.HeadRef); err != nil {
		return fmt.Errorf("fetch existing Actions proposal: %w", err)
	}
	base, err := git.Run(ctx, nil, "merge-base", record.Base, prior.HeadSHA)
	if err != nil {
		return fmt.Errorf("find existing Actions proposal base: %w", err)
	}
	// Both diffs must be restricted to the same regular workflow file modifications.
	for _, pair := range [][2]string{{base, prior.HeadSHA}, {record.Base, record.Head}} {
		paths, err := git.Run(ctx, nil, "diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--name-only", "-z", pair[0], pair[1], "--")
		if err != nil {
			return fmt.Errorf("read Actions proposal files: %w", err)
		}
		summary, err := git.Run(ctx, nil, "diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--summary", pair[0], pair[1], "--")
		if err != nil {
			return fmt.Errorf("check Actions proposal file modes: %w", err)
		}
		if summary != "" || !slices.Equal(strings.Split(strings.TrimSuffix(paths, "\x00"), "\x00"), record.Files) {
			proposal.Reason = "open proposal changes a different set of files or file modes"
			return nil
		}
	}
	changed := false
	for _, path := range record.Files {
		if !policy.SafeRepositoryPath(path) || !actionSource(path) || strings.HasSuffix(path, ".md") {
			proposal.Reason = "formatting refresh only supports editable workflow YAML"
			return nil
		}
		old, err := git.Repo.NativeGit(ctx, nil, "", "show", prior.HeadSHA+":"+path)
		if err != nil {
			return fmt.Errorf("read existing workflow %s: %w", path, err)
		}
		candidate, err := git.Repo.NativeGit(ctx, nil, "", "show", record.Head+":"+path)
		if err != nil {
			return fmt.Errorf("read prepared workflow %s: %w", path, err)
		}
		if bytes.Equal(old, candidate) {
			continue
		}
		if normalizeReleaseSpacing(path, string(old), record.Family, record.Latest) != string(candidate) {
			proposal.Reason = "prepared and open proposals differ beyond release-comment spacing"
			return nil
		}
		changed = true
	}
	if !changed {
		proposal.Reason = "open proposal already matches the validated candidate"
		if slices.Contains(prior.Labels, eligibility.HoldLabel) {
			return releaseMatchingProposalHold(ctx, client, repoName, prior, proposal)
		}
		return nil
	}
	actor, err := client.Actor(ctx)
	if err != nil {
		return fmt.Errorf("verify Actions publication actor: %w", err)
	}
	if actor != eligibility.Robot {
		return errors.New("only the repository robot may repair an Actions proposal")
	}
	// Keep both the old proposal and current main in the new commit's history.
	args := []string{"commit-tree", record.Head + "^{tree}", "-p", prior.HeadSHA}
	if base != record.Base {
		args = append(args, "-p", record.Base)
	}
	head, err := git.Run(ctx, nil, append(args, "-m", "fix(actions): normalize release comment spacing")...)
	if err != nil {
		return fmt.Errorf("prepare Actions proposal repair commit: %w", err)
	}
	snapshot, err := client.ProposalHistory(ctx, prior.Number, prior.HeadSHA)
	if err != nil {
		return fmt.Errorf("recheck Actions proposal before refresh: %w", err)
	}
	if !refreshIdentity(snapshot.Pull, repoName, marker, prefix+record.Latest+"-") || snapshot.Pull.HeadRef != prior.HeadRef || snapshot.Pull.Body != prior.Body || snapshot.Pull.Title != prior.Title {
		proposal.Reason = "open proposal identity or review changed before refresh"
		return nil
	}
	allowed, err := repairableHold(snapshot)
	if err != nil {
		return fmt.Errorf("verify Actions proposal hold: %w", err)
	}
	if !allowed {
		proposal.Reason = "open proposal has a human or unexplained hold"
		return nil
	}
	reviewed, err := client.HasHumanReview(ctx, prior.Number)
	if err != nil {
		return fmt.Errorf("check human reviews before refreshing Actions proposal: %w", err)
	}
	if reviewed {
		proposal.Reason = "open proposal has a submitted human review"
		return nil
	}
	if err := git.Push(ctx, record.Base, prior.HeadRef, prior.HeadSHA, head, false); err != nil {
		if errors.Is(err, repository.ErrPublicationBaseMoved) {
			proposal.Reason = "main moved; rebuild against the new base"
			return nil
		}
		if errors.Is(err, githublib.ErrIndeterminate) {
			proposal.Status, proposal.Reason = "indeterminate", ""
		}
		return fmt.Errorf("refresh Actions proposal branch: %w", err)
	}
	observed, err := client.PullRequest(ctx, prior.Number)
	if err != nil || observed.HeadSHA != head || observed.HeadRef != prior.HeadRef || observed.State != "open" || observed.Author != eligibility.Robot || observed.HeadRepo != repoName || observed.BaseRef != "main" {
		proposal.Status, proposal.Reason = "indeterminate", ""
		return fmt.Errorf("verify refreshed Actions proposal: %w", errors.Join(githublib.ErrIndeterminate, err))
	}
	proposal.Status, proposal.Reason, proposal.Head = "refreshed", "", head
	return nil
}

// Checks that a ready, unreviewed proposal carries the exact repo, branch, and marker identity.
func refreshIdentity(pr githublib.PullRequest, repoName, marker, branchPrefix string) bool {
	suffix, ok := strings.CutPrefix(pr.HeadRef, branchPrefix)
	return ok && len(suffix) == 12 && strings.Trim(suffix, "0123456789abcdef") == "" &&
		pr.State == "open" && !pr.Merged && !pr.Draft && pr.Author == eligibility.Robot &&
		pr.BaseRef == "main" && pr.BaseRepo == repoName && pr.HeadRepo == repoName &&
		slices.Contains(strings.Split(pr.Body, "\n"), marker) &&
		!slices.Contains(pr.Labels, "lgtm") && !slices.Contains(pr.Labels, "approved")
}

// Allows repairs through a trusted retry hold while preserving all hold commands and labels.
func repairableHold(snapshot githublib.Snapshot) (bool, error) {
	commits := make(map[string]bool, len(snapshot.Commits))
	for _, sha := range snapshot.Commits {
		commits[sha] = true
	}
	actors := eligibility.DefaultActors()
	actors.Strict = true
	holds, pending, err := eligibility.ActiveHoldsWithActors(snapshot.Comments, commits, actors)
	if err != nil {
		return false, err
	}
	if len(holds) == 0 {
		return !pending && !slices.Contains(snapshot.Pull.Labels, eligibility.HoldLabel), nil
	}
	for _, hold := range holds {
		if hold.Kind != "retry-exhaustion" || hold.SHA != snapshot.Pull.HeadSHA {
			return false, nil
		}
	}
	return eligibility.TrustedHoldLabelWithActors(snapshot.HoldEvents, actors)
}

// Normalizes whitespace immediately before version comments on this family's executable pins.
func normalizeReleaseSpacing(path, text, family, tag string) string {
	lines := strings.Split(text, "\n")
	for _, pin := range actionPinsInText(path, text) {
		if pin.Family != family || !shaPattern.MatchString(pin.Pin) {
			continue
		}
		head, comment, found := strings.Cut(lines[pin.Line], "#")
		if found && strings.TrimSpace(comment) == tag {
			lines[pin.Line] = strings.TrimRight(head, " \t") + " #" + comment
		}
	}
	return strings.Join(lines, "\n")
}
