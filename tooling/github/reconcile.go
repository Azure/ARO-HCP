// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package github

import (
	"context"
	"errors"
	"fmt"

	gh "github.com/google/go-github/v69/github"
)

// reconcileCommands maps reconcile actions to their Prow comment command.
var reconcileCommands = map[string]string{
	"retest": "/retest-required",
	"close":  "/close",
}

// ApplyReconcileAction performs a validated reconcile action on an owned PR:
// update-branch through the conditional REST endpoint, retest and close as
// evidence-bearing Prow comments. The pull must be open and owned at the
// expected head; callers verify identity before this call.
func (c *Client) ApplyReconcileAction(ctx context.Context, number int, expectedHead, action, evidence string) error {
	switch action {
	case "update-branch":
		_, _, err := c.writer.PullRequests.UpdateBranch(ctx, c.owner, c.repo, number, &gh.PullRequestBranchUpdateOptions{ExpectedHeadSHA: &expectedHead})
		if err != nil {
			// GitHub answers 202 when the update is scheduled; go-github
			// reports that as an error, but it is the success path.
			var accepted *gh.AcceptedError
			if errors.As(err, &accepted) {
				return nil
			}
			return fmt.Errorf("update branch for pull %d: %w", number, err)
		}
		return nil
	case "retest", "close":
		if evidence == "" {
			return fmt.Errorf("%s requires an evidence body", action)
		}
		full := evidence + "\n\n" + reconcileCommands[action]
		if _, _, err := c.writer.Issues.CreateComment(ctx, c.owner, c.repo, number, &gh.IssueComment{Body: &full}); err != nil {
			return fmt.Errorf("post %s on pull %d: %w", reconcileCommands[action], number, err)
		}
		return nil
	}
	return fmt.Errorf("unknown reconcile action %q", action)
}
