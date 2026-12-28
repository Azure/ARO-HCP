// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package apply

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	gh "github.com/google/go-github/v69/github"
	"github.com/spf13/cobra"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/cli"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/dependabot"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/discovery"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

type rawGoOptions struct{ root, planFile, workDir, slug string }
type validatedGoOptions struct {
	rawGoOptions
	plan discovery.GoUpdatePlan
}
type completedGoOptions struct {
	repo             *repository.Repo
	plan             discovery.GoUpdatePlan
	workDir          string
	reader           *githublib.Client
	out, diagnostics io.Writer
}

// Build an offline-capable candidate command with optional read-only PR inventory.
func newGoCommand() *cobra.Command {
	var raw rawGoOptions
	cmd := &cobra.Command{Use: "go", Short: "Prepare one Go update in a temporary checkout", Args: cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			validated, err := raw.Validate()
			if err != nil {
				return err
			}
			completed, err := validated.Complete(cmd.OutOrStdout(), cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			return completed.Run(cmd.Context())
		},
	}
	cmd.Flags().StringVar(&raw.root, "repo", ".", "checkout at the planned revision")
	cmd.Flags().StringVar(&raw.planFile, "plan", "", "GoUpdatePlan from plan go")
	cmd.Flags().StringVar(&raw.workDir, "work-dir", "", "existing scratch directory outside the checkout")
	cmd.Flags().StringVar(&raw.slug, "repository", "", "OWNER/REPO to skip already open robot proposals")
	return cmd
}

// Validate checks the input record and paths before opening the repository or reading credentials.
func (r rawGoOptions) Validate() (*validatedGoOptions, error) {
	if r.root == "" || r.planFile == "" || r.workDir == "" {
		return nil, cli.Invalid(errors.New("--repo, --plan and --work-dir are required"))
	}
	if r.slug != "" {
		if err := policy.ValidateRepository(r.slug); err != nil {
			return nil, cli.Invalid(err)
		}
	}
	v := &validatedGoOptions{rawGoOptions: r}
	if err := cli.ReadRecord(r.planFile, "GoUpdatePlan", &v.plan); err != nil {
		return nil, cli.Invalid(fmt.Errorf("read Go plan: %w", err))
	}
	if !repository.IsCommit(v.plan.BaseSHA) {
		return nil, cli.Invalid(errors.New("expected a full base SHA in the Go plan"))
	}
	return v, nil
}

// Complete binds the checkout, scratch path and optional proposal reader.
func (v *validatedGoOptions) Complete(out, diagnostics io.Writer) (*completedGoOptions, error) {
	repo, err := repository.Open(v.root)
	if err != nil {
		return nil, fmt.Errorf("open Go checkout: %w", err)
	}
	dir, err := filepath.Abs(v.workDir)
	if err != nil {
		return nil, fmt.Errorf("resolve scratch directory: %w", err)
	}
	if rel, err := filepath.Rel(repo.Path, dir); err != nil || filepath.IsLocal(rel) {
		return nil, cli.Invalid(errors.New("--work-dir must be outside the checkout"))
	}
	c := &completedGoOptions{repo: repo, plan: v.plan, workDir: dir, out: out, diagnostics: diagnostics}
	if v.slug != "" {
		api := gh.NewClient(&http.Client{Timeout: 2 * time.Minute}).WithAuthToken(os.Getenv("GH_TOKEN"))
		c.reader, err = githublib.NewClient(v.slug, api)
		if err != nil {
			return nil, fmt.Errorf("configure Go proposal reader: %w", err)
		}
	}
	return c, nil
}

// Run emits a local publication request, or JSON null when no new proposal is needed.
func (c *completedGoOptions) Run(ctx context.Context) error {
	var open []githublib.PullRequest
	if c.reader != nil {
		pulls, err := c.reader.OpenPullRequests(ctx)
		if err != nil {
			return fmt.Errorf("list Go proposals: %w", err)
		}
		open = pulls
	}
	request, err := dependabot.PrepareGoUpdate(ctx, c.repo, c.plan, c.workDir, open, c.diagnostics)
	if err != nil {
		return fmt.Errorf("prepare Go update: %w", err)
	}
	if err := cli.WriteJSON(c.out, request); err != nil {
		return fmt.Errorf("write Go request: %w", err)
	}
	return nil
}
