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
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/forge/ghapi"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

type rawUpdateOptions struct {
	root, workDir, slug string
	planFiles           []string
}
type validatedUpdateOptions struct {
	rawUpdateOptions
	plans []discovery.UpdatePlan
}
type completedUpdateOptions struct {
	repo             *repository.Repo
	plans            []discovery.UpdatePlan
	workDir          string
	reader           *githublib.Client
	slug             string
	raw              dependabot.RawAPI
	out, diagnostics io.Writer
}

// Build an offline-capable candidate command with optional read-only PR inventory.
func newUpdateCommand() *cobra.Command {
	var raw rawUpdateOptions
	cmd := &cobra.Command{Use: "update", Short: "Prepare one update in a temporary checkout", Args: cli.NoArgs,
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
	cmd.Flags().StringArrayVar(&raw.planFiles, "plan", nil, "UpdatePlan file (repeat in priority order)")
	cmd.Flags().StringVar(&raw.workDir, "work-dir", "", "existing scratch directory outside the checkout")
	cmd.Flags().StringVar(&raw.slug, "repository", "", "OWNER/REPO to skip already open robot proposals")
	return cmd
}

// Validate checks the input record and paths before opening the repository or reading credentials.
func (r rawUpdateOptions) Validate() (*validatedUpdateOptions, error) {
	if r.root == "" || len(r.planFiles) == 0 || r.workDir == "" {
		return nil, cli.Invalid(errors.New("--repo, --plan and --work-dir are required"))
	}
	if r.slug != "" {
		if err := policy.ValidateRepository(r.slug); err != nil {
			return nil, cli.Invalid(err)
		}
	}
	v := &validatedUpdateOptions{rawUpdateOptions: r, plans: make([]discovery.UpdatePlan, len(r.planFiles))}
	for i, path := range r.planFiles {
		plan := &v.plans[i]
		if err := cli.ReadRecord(path, "UpdatePlan", plan); err != nil {
			return nil, cli.Invalid(fmt.Errorf("read update plan %q: %w", path, err))
		}
		if !repository.IsCommit(plan.BaseSHA) {
			return nil, cli.Invalid(fmt.Errorf("expected a full base SHA in plan %q", path))
		}
		switch plan.Ecosystem {
		case "go", "npm", "docker":
		default:
			return nil, cli.Invalid(fmt.Errorf("unsupported ecosystem %q in plan %q", plan.Ecosystem, path))
		}
	}
	return v, nil
}

// Complete binds the checkout, scratch path and optional proposal reader.
func (v *validatedUpdateOptions) Complete(out, diagnostics io.Writer) (*completedUpdateOptions, error) {
	repo, err := repository.Open(v.root)
	if err != nil {
		return nil, fmt.Errorf("open checkout: %w", err)
	}
	dir, err := filepath.Abs(v.workDir)
	if err != nil {
		return nil, fmt.Errorf("resolve scratch directory: %w", err)
	}
	if rel, err := filepath.Rel(repo.Path, dir); err != nil || filepath.IsLocal(rel) {
		return nil, cli.Invalid(errors.New("--work-dir must be outside the checkout"))
	}
	c := &completedUpdateOptions{repo: repo, plans: v.plans, workDir: dir, out: out, diagnostics: diagnostics}
	if v.slug != "" {
		api := gh.NewClient(&http.Client{Timeout: 2 * time.Minute}).WithAuthToken(os.Getenv("GH_TOKEN"))
		reader, err := ghapi.NewWithClient(v.slug, api)
		if err != nil {
			return nil, fmt.Errorf("configure security evidence reader: %w", err)
		}
		c.slug, c.raw = v.slug, reader.REST
		c.reader, err = githublib.NewClient(v.slug, api)
		if err != nil {
			return nil, fmt.Errorf("configure proposal reader: %w", err)
		}
	}
	return c, nil
}

// Run emits a local publication request, or JSON null when no new proposal is needed.
func (c *completedUpdateOptions) Run(ctx context.Context) error {
	var open []githublib.PullRequest
	if c.reader != nil {
		pulls, err := c.reader.OpenPullRequests(ctx)
		if err != nil {
			return fmt.Errorf("list proposals: %w", err)
		}
		open = pulls
	}
	var failures []error
	var request *dependabot.UpdateRequest
	for _, plan := range c.plans {
		reserved, err := dependabot.SecurityReservations(ctx, c.slug, open, plan.Ecosystem, plan.Updates, c.raw)
		if err != nil {
			return fmt.Errorf("check open security proposals: %w", err)
		}
		dependabot.DeferSecurityOverlaps(plan, reserved, c.diagnostics)
		candidate, err := dependabot.PrepareUpdate(ctx, c.repo, plan, c.workDir, open, c.diagnostics)
		if err != nil {
			failures = append(failures, fmt.Errorf("prepare %s update: %w", plan.Ecosystem, err))
			continue
		}
		if candidate != nil {
			request = candidate
			break
		}
	}
	if request == nil && len(failures) > 0 {
		return errors.Join(failures...)
	}
	if err := cli.WriteJSON(c.out, request); err != nil {
		return fmt.Errorf("write update request: %w", err)
	}
	return nil
}
