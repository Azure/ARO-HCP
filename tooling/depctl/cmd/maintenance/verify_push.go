// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	gh "github.com/google/go-github/v69/github"
	"github.com/spf13/cobra"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/cli"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

// verifyPushReadAttempts bounds how often a lagging post-push view is reread.
const verifyPushReadAttempts = 4

// verifyPushInitialDelay is the wait before the first reread when the API lags
// a push; each further read doubles the wait.
const verifyPushInitialDelay = 5 * time.Second

// newVerifyPushCommand confirms the pushed head is visible on the PR, retrying
// the read so GitHub's post-push lag does not fail a successful publication.
func newVerifyPushCommand() *cobra.Command {
	var repository, head string
	var number int
	command := &cobra.Command{Use: "verify-push", Short: "Confirm the pushed head is visible on the pull request", Args: cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := policy.ValidateMaintenanceTarget(repository, number, head); err != nil {
				return cli.Invalid(err)
			}
			client, err := verifyPushClient(repository)
			if err != nil {
				return err
			}
			if err := verifyPushedHead(cmd.Context(), client, number, head); err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
				Number int    `json:"number"`
				Head   string `json:"head"`
			}{number, head})
		}}
	command.Flags().StringVar(&repository, "repository", "", "OWNER/REPO")
	command.Flags().IntVar(&number, "number", 0, "pull request number")
	command.Flags().StringVar(&head, "head", "", "pushed full lowercase head SHA")
	_ = command.MarkFlagRequired("repository")
	_ = command.MarkFlagRequired("number")
	_ = command.MarkFlagRequired("head")
	return command
}

// verifyPushClient builds a read-only client from the ambient GH_TOKEN.
func verifyPushClient(repository string) (*githublib.Client, error) {
	token := strings.TrimSpace(os.Getenv("GH_TOKEN"))
	if token == "" {
		return nil, errors.New("GH_TOKEN is required to verify the pushed head")
	}
	api := gh.NewClient(nil).WithAuthToken(token)
	client, err := githublib.NewClient(repository, api)
	if err != nil {
		return nil, fmt.Errorf("build the verification client: %w", err)
	}
	return client, nil
}

// verifyPushedHead re-reads the PR until the API serves the pushed head.
func verifyPushedHead(ctx context.Context, client *githublib.Client, number int, head string) error {
	return verifyPushedHeadWait(ctx, client, number, head, timerWait)
}

// timerWait waits for the given delay or the context deadline.
func timerWait(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// verifyPushedHeadWait re-reads the PR until the API serves the pushed head,
// waiting between reads with the supplied wait function.
func verifyPushedHeadWait(ctx context.Context, client *githublib.Client, number int, head string, wait func(context.Context, time.Duration) error) error {
	for attempt := 1; ; attempt++ {
		pull, err := client.PullRequest(ctx, number)
		if err != nil {
			return fmt.Errorf("read PR %d: %w", number, err)
		}
		if pull.HeadSHA == head {
			return nil
		}
		if attempt == verifyPushReadAttempts {
			seen := pull.HeadSHA
			if len(seen) >= 9 {
				seen = seen[0:9]
			}
			return fmt.Errorf("pushed head is not visible on PR %d (saw %s): %w", number, seen, githublib.ErrConflict)
		}
		if err := wait(ctx, verifyPushInitialDelay<<(attempt-1)); err != nil {
			return err
		}
	}
}
