// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package proposal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	gh "github.com/google/go-github/v69/github"
	"github.com/spf13/cobra"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/cli"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/dependabot"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
)

type rawGoOptions struct{ root, requestFile, slug string }
type validatedGoOptions struct {
	root, slug string
	request    dependabot.GoUpdateRequest
}
type completedGoOptions struct {
	repo      *repository.Repo
	request   dependabot.GoUpdateRequest
	publisher *dependabot.NativePublisher
	out       io.Writer
}

// Build the publication step for the trusted Go maintenance job.
func newGoCommand() *cobra.Command {
	var raw rawGoOptions
	cmd := &cobra.Command{Use: "publish-go", Short: "Publish a locally prepared Go dependency update", Args: cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			validated, err := raw.Validate()
			if err != nil {
				return err
			}
			completed, err := validated.Complete(cmd.OutOrStdout())
			if err != nil {
				return err
			}
			return completed.Run(cmd.Context())
		},
	}
	cmd.Flags().StringVar(&raw.root, "repo", ".", "trusted checkout used by apply go")
	cmd.Flags().StringVar(&raw.slug, "repository", "", "OWNER/REPO")
	cmd.Flags().StringVar(&raw.requestFile, "request", "", "trusted GoUpdateRequest from the same job")
	return cmd
}

// Validate checks publication input before loading credentials.
func (r rawGoOptions) Validate() (*validatedGoOptions, error) {
	if err := policy.ValidateRepository(r.slug); err != nil {
		return nil, cli.Invalid(err)
	}
	if r.root == "" || r.requestFile == "" {
		return nil, cli.Invalid(errors.New("--repo and --request are required"))
	}
	v := &validatedGoOptions{root: r.root, slug: r.slug}
	if err := cli.ReadRecord(r.requestFile, "GoUpdateRequest", &v.request); err != nil {
		return nil, cli.Invalid(fmt.Errorf("read Go request: %w", err))
	}
	if err := v.request.CheckInputs(); err != nil {
		return nil, cli.Invalid(err)
	}
	return v, nil
}

// Complete binds the local object database to the repository and its scoped clients.
func (v *validatedGoOptions) Complete(out io.Writer) (*completedGoOptions, error) {
	repo, err := repository.Open(v.root)
	if err != nil {
		return nil, fmt.Errorf("open publication checkout: %w", err)
	}
	reader, writer := os.Getenv("CI_TOKEN"), os.Getenv("GH_TOKEN")
	if reader == "" || writer == "" || reader == writer {
		return nil, errors.New("publishing Go updates requires distinct read and write tokens")
	}
	client := gh.NewClient(&http.Client{Timeout: 2 * time.Minute})
	api := client.WithAuthToken(reader)
	publisher, err := dependabot.NewNativePublisher(v.slug, dependabot.WithNativePublicationClients(api, api, client.WithAuthToken(writer)))
	if err != nil {
		return nil, fmt.Errorf("configure Go publisher: %w", err)
	}
	return &completedGoOptions{repo: repo, request: v.request, publisher: publisher, out: out}, nil
}

// Run publishes at most one proposal and reports its verified receipt.
func (c *completedGoOptions) Run(ctx context.Context) error {
	receipt, err := c.publisher.PublishGoUpdate(ctx, c.repo, c.request)
	if errors.Is(err, repository.ErrPublicationBaseMoved) {
		return cli.WriteJSON(c.out, map[string]string{"status": "deferred", "reason": err.Error()})
	}
	if err != nil {
		return fmt.Errorf("publish Go update: %w", err)
	}
	if err := cli.WriteJSON(c.out, receipt); err != nil {
		return fmt.Errorf("write publication receipt: %w", err)
	}
	return nil
}
