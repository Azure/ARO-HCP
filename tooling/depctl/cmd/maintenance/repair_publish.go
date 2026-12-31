// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/cli"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

// repairRobotLogin is the app login that authors agentic dependency PRs.
const repairRobotLogin = "aro-hcp-robot[bot]"

// repairTitlePrefix is the title prefix every owned dependency PR carries.
const repairTitlePrefix = "fix(deps): "

// repairOwnedLabel marks a PR owned by the agentic remediation workflow.
const repairOwnedLabel = "agentic-dependabot"

// repairHoldLabel marks a PR held by a maintainer.
const repairHoldLabel = "do-not-merge/hold"

// newVerifyOwnedCommand reads a pull request and confirms it is an owned
// robot dependency PR whose head matches the expected SHA, replacing the
// duplicated jq identity checks in the repair workflow.
func newVerifyOwnedCommand() *cobra.Command {
	var repository, head string
	var number int
	command := &cobra.Command{Use: "verify-owned", Short: "Confirm a pull request is an owned dependency PR at the expected head", Args: cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := policy.ValidateMaintenanceTarget(repository, number, head); err != nil {
				return cli.Invalid(err)
			}
			client, err := verifyPushClient(repository)
			if err != nil {
				return err
			}
			pr, err := client.PullRequest(cmd.Context(), number)
			if err != nil {
				return fmt.Errorf("read pull request %d: %w", number, err)
			}
			if err := verifyOwnedPull(pr, repository, head); err != nil {
				return cli.Invalid(err)
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(pr)
		}}
	command.Flags().StringVar(&repository, "repository", "", "OWNER/REPO")
	command.Flags().IntVar(&number, "number", 0, "pull request number")
	command.Flags().StringVar(&head, "head", "", "expected full lowercase head SHA")
	_ = command.MarkFlagRequired("repository")
	_ = command.MarkFlagRequired("number")
	_ = command.MarkFlagRequired("head")
	return command
}

// verifyOwnedPull confirms the pull request is an owned dependency PR at the expected head.
func verifyOwnedPull(pr githublib.PullRequest, repository, head string) error {
	if pr.State != "open" {
		return fmt.Errorf("pull request %d is not open", pr.Number)
	}
	if pr.Author != repairRobotLogin {
		return fmt.Errorf("pull request %d is not authored by %s", pr.Number, repairRobotLogin)
	}
	if pr.HeadRepo != repository {
		return fmt.Errorf("pull request %d head repository is %s, want %s", pr.Number, pr.HeadRepo, repository)
	}
	if pr.BaseRef != "main" {
		return fmt.Errorf("pull request %d base branch is %s, want main", pr.Number, pr.BaseRef)
	}
	if !strings.HasPrefix(pr.Title, repairTitlePrefix) {
		return fmt.Errorf("pull request %d title %q lacks the %q prefix", pr.Number, pr.Title, repairTitlePrefix)
	}
	var owned bool
	for _, label := range pr.Labels {
		if label == repairOwnedLabel {
			owned = true
		}
	}
	if !owned {
		return fmt.Errorf("pull request %d lacks the %s label", pr.Number, repairOwnedLabel)
	}
	if pr.HeadSHA != head {
		return fmt.Errorf("pull request %d head is %s, want %s", pr.Number, pr.HeadSHA, head)
	}
	return nil
}

// newStagedRepairCommand re-reads the pull request after the patch validates
// and confirms the repair may still be pushed: identity, head, hold policy.
func newStagedRepairCommand() *cobra.Command {
	var repository, head, base string
	var number int
	command := &cobra.Command{Use: "verify-staged", Short: "Confirm a staged repair may be committed and pushed", Args: cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := policy.ValidateMaintenanceTarget(repository, number, head); err != nil {
				return cli.Invalid(err)
			}
			client, err := verifyPushClient(repository)
			if err != nil {
				return err
			}
			pr, err := client.PullRequest(cmd.Context(), number)
			if err != nil {
				return fmt.Errorf("read pull request %d: %w", number, err)
			}
			if err := verifyOwnedPull(pr, repository, head); err != nil {
				return cli.Invalid(fmt.Errorf("pull request changed before repair could be pushed: %w", err))
			}
			if held := hasLabel(pr.Labels, repairHoldLabel); held && base != "" {
				return cli.Invalid(errors.New("pull request is held; a base rebuild would discard hold provenance"))
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
				Number  int    `json:"number"`
				Head    string `json:"head"`
				HeadRef string `json:"head_ref"`
				Held    bool   `json:"held"`
			}{pr.Number, pr.HeadSHA, pr.HeadRef, hasLabel(pr.Labels, repairHoldLabel)})
		}}
	command.Flags().StringVar(&repository, "repository", "", "OWNER/REPO")
	command.Flags().IntVar(&number, "number", 0, "pull request number")
	command.Flags().StringVar(&head, "head", "", "expected full lowercase head SHA")
	command.Flags().StringVar(&base, "base", "", "rebuild base SHA, empty for a head repair")
	_ = command.MarkFlagRequired("repository")
	_ = command.MarkFlagRequired("number")
	_ = command.MarkFlagRequired("head")
	return command
}

// hasLabel reports whether the label list contains the exact label.
func hasLabel(labels []string, label string) bool {
	for _, candidate := range labels {
		if candidate == label {
			return true
		}
	}
	return false
}

// repairCommitIdentity configures git to author repair commits as the robot.
const repairCommitName = "aro-hcp-robot[bot]"
const repairCommitEmail = "aro-hcp-robot[bot]@users.noreply.github.com"

// newPublishRepairCommand commits the validated index as one or two commits
// and force-pushes the result with a lease on the expected head, replacing
// the commit-split and push tail of the repair workflow.
func newPublishRepairCommand() *cobra.Command {
	var workingDir, branch, head, remote string
	command := &cobra.Command{Use: "publish-repair", Short: "Commit the validated repair index and push it with a lease", Args: cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if workingDir == "" || branch == "" || head == "" || remote == "" {
				return cli.Invalid(errors.New("working-dir, branch, head, and remote are required"))
			}
			if err := commitRepairIndex(cmd.Context(), workingDir); err != nil {
				return err
			}
			return pushRepairHead(cmd.Context(), workingDir, remote, branch, head)
		}}
	command.Flags().StringVar(&workingDir, "working-dir", "", "repository working directory")
	command.Flags().StringVar(&branch, "branch", "", "pull request head branch")
	command.Flags().StringVar(&head, "head", "", "expected current full lowercase head SHA")
	command.Flags().StringVar(&remote, "remote", "", "git remote to push to")
	_ = command.MarkFlagRequired("working-dir")
	_ = command.MarkFlagRequired("branch")
	_ = command.MarkFlagRequired("head")
	_ = command.MarkFlagRequired("remote")
	return command
}

// commitRepairIndex commits the staged index as up to two commits: the
// dependency changes first, the generated vendor trees last. The final tree
// must match the validated index or the commit sequence is rejected.
func commitRepairIndex(ctx context.Context, workingDir string) error {
	validated, err := runRepairGit(ctx, workingDir, "write-tree")
	if err != nil {
		return fmt.Errorf("read the validated tree: %w", err)
	}
	if _, err := runRepairGit(ctx, workingDir, "config", "user.name", repairCommitName); err != nil {
		return fmt.Errorf("set commit identity: %w", err)
	}
	if _, err := runRepairGit(ctx, workingDir, "config", "user.email", repairCommitEmail); err != nil {
		return fmt.Errorf("set commit identity: %w", err)
	}
	if _, err := runRepairGit(ctx, workingDir, "reset", "-q"); err != nil {
		return fmt.Errorf("unstage the validated index: %w", err)
	}
	if _, err := runRepairGit(ctx, workingDir, "add", "-A", "--",
		":(exclude)vendor", ":(exclude)image-sync/oc-mirror/acrauth/vendor"); err != nil {
		return fmt.Errorf("stage the dependency changes: %w", err)
	}
	if _, err := runRepairGit(ctx, workingDir, "diff", "--cached", "--quiet"); err == nil {
		// nothing staged outside vendor; fall through to the vendor commit
		_ = err
	} else if _, err := runRepairGit(ctx, workingDir, "commit", "-m", "fix(deps): repair agentic dependency PR"); err != nil {
		return fmt.Errorf("commit the dependency changes: %w", err)
	}
	if _, err := runRepairGit(ctx, workingDir, "add", "-A"); err != nil {
		return fmt.Errorf("stage the vendor trees: %w", err)
	}
	if _, err := runRepairGit(ctx, workingDir, "diff", "--cached", "--quiet"); err == nil {
		_ = err
	} else if _, err := runRepairGit(ctx, workingDir, "commit", "-m", "chore(deps): regenerate vendor trees"); err != nil {
		return fmt.Errorf("commit the vendor trees: %w", err)
	}
	final, err := runRepairGit(ctx, workingDir, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return fmt.Errorf("read the committed tree: %w", err)
	}
	if strings.TrimSpace(string(final)) != strings.TrimSpace(string(validated)) {
		return fmt.Errorf("committed tree differs from the validated patch")
	}
	return nil
}

// pushRepairHead force-pushes the repaired head with a lease on the expected head.
func pushRepairHead(ctx context.Context, workingDir, remote, branch, head string) error {
	lease := fmt.Sprintf("--force-with-lease=refs/heads/%s:%s", branch, head)
	push := exec.CommandContext(ctx, "git", "push", lease, remote, "HEAD:refs/heads/"+branch)
	push.Dir = workingDir
	push.Stdout = os.Stdout
	push.Stderr = os.Stderr
	if err := push.Run(); err != nil {
		return fmt.Errorf("push the repaired head: %w", err)
	}
	return nil
}
