// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/cli"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/dependabot"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/forge/ghapi"
	"github.com/Azure/ARO-HCP/tooling/github"
)

// reconcileEvidencePattern rejects slash-command-bearing evidence bodies.
var reconcileEvidencePattern = regexp.MustCompile(`(?m)^[[:space:]]*/`)

// reconcileActions lists the reconciliation actions the agent may request.
var reconcileActions = map[string]bool{
	"update-branch": true,
	"retest":        true,
	"close":         true,
}

// ReconcileItem is one reconcile_owned_pr safe-output entry.
type ReconcileItem struct {
	Type              string `json:"type"`
	PullRequestNumber string `json:"pull_request_number"`
	ExpectedHeadSHA   string `json:"expected_head_sha"`
	Action            string `json:"action"`
	Body              string `json:"body"`
}

// reconcileEnvelope holds the raw agent-output items.
type reconcileEnvelope struct {
	Items []json.RawMessage `json:"items"`
}

// reconcileOutcome reports the per-action results of one reconcile run.
type reconcileOutcome struct {
	Applied int `json:"applied"`
	Skipped int `json:"skipped"`
	Failed  int `json:"failed"`
}

// ValidateReconcileItems confirms each item carries a valid PR number, full
// head SHA, allowed action, and, for retest or close, a valid evidence body.
func ValidateReconcileItems(items []ReconcileItem) error {
	for _, item := range items {
		if !repairNumberPattern.MatchString(item.PullRequestNumber) {
			return fmt.Errorf("invalid pull_request_number %q", item.PullRequestNumber)
		}
		if !repairSHAPattern.MatchString(item.ExpectedHeadSHA) {
			return fmt.Errorf("invalid expected_head_sha for PR %s", item.PullRequestNumber)
		}
		if !reconcileActions[item.Action] {
			return fmt.Errorf("invalid action %q for PR %s", item.Action, item.PullRequestNumber)
		}
		if item.Action != "update-branch" {
			if err := validateReconcileEvidence(item.Body); err != nil {
				return fmt.Errorf("PR %s: %w", item.PullRequestNumber, err)
			}
		}
	}
	return nil
}

// validateReconcileEvidence enforces the evidence body contract.
func validateReconcileEvidence(body string) error {
	if len(body) == 0 {
		return errors.New("evidence body is empty")
	}
	if len(body) > 4096 {
		return errors.New("evidence body exceeds 4096 bytes")
	}
	if strings.ContainsRune(body, '\r') || strings.ContainsRune(body, 0) {
		return errors.New("evidence body contains forbidden characters")
	}
	if reconcileEvidencePattern.MatchString(body) {
		return errors.New("evidence body must not contain slash commands")
	}
	return nil
}

// newReconcileOwnedCommand validates reconcile_owned_pr safe-output items and
// applies them: update-branch through the REST API, retest and close as Prow
// comments after the ownership recheck, honoring the staging environment.
func newReconcileOwnedCommand() *cobra.Command {
	var repository, source string
	command := &cobra.Command{Use: "reconcile-owned", Short: "Validate and apply reconcile_owned_pr safe outputs", Args: cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			items, err := readReconcileItems(source)
			if err != nil {
				return err
			}
			staged := strings.EqualFold(os.Getenv("GH_AW_SAFE_OUTPUTS_STAGED"), "true")
			client, err := verifyPushClient(repository)
			if err != nil {
				return err
			}
			outcome := reconcileOutcome{}
			for _, item := range items {
				applied, skipped, failed, warn := reconcileOne(cmd, client, repository, item, staged)
				outcome.Applied += applied
				outcome.Skipped += skipped
				outcome.Failed += failed
				if warn != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "::warning::%v\n", warn)
				}
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(outcome)
		}}
	command.Flags().StringVar(&repository, "repository", "", "OWNER/REPO")
	command.Flags().StringVar(&source, "agent-output", "", "path to the agent output JSON document")
	_ = command.MarkFlagRequired("repository")
	_ = command.MarkFlagRequired("agent-output")
	return command
}

// readReconcileItems loads the agent output document, extracts the
// reconcile_owned_pr items, validates each, deduplicates by PR number, and
// rejects a PR that also has a repair item in the same document. The items
// field must be an array; a missing or null field is invalid input.
func readReconcileItems(source string) ([]ReconcileItem, error) {
	document, err := os.Open(source)
	if err != nil {
		return nil, fmt.Errorf("read agent output: %w", err)
	}
	defer document.Close()
	raw, err := io.ReadAll(document)
	if err != nil {
		return nil, fmt.Errorf("read agent output: %w", err)
	}
	var envelope reconcileEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, cli.Invalid(fmt.Errorf("not a valid agent output envelope: %w", err))
	}
	if envelope.Items == nil || !json.Valid(raw) || !strings.Contains(string(raw), `"items"`) {
		return nil, cli.Invalid(errors.New("agent output envelope requires an items array"))
	}
	var items []ReconcileItem
	for _, rawItem := range envelope.Items {
		if !strings.Contains(string(rawItem), `"reconcile_owned_pr"`) {
			continue
		}
		var item ReconcileItem
		if err := json.Unmarshal(rawItem, &item); err != nil {
			return nil, cli.Invalid(fmt.Errorf("not a valid reconcile item: %w", err))
		}
		if item.Type != "reconcile_owned_pr" {
			continue
		}
		if err := validateNoRepairConflict(raw, item.PullRequestNumber); err != nil {
			return nil, cli.Invalid(err)
		}
		items = append(items, item)
	}
	seen := map[string]bool{}
	var unique []ReconcileItem
	for _, item := range items {
		if seen[item.PullRequestNumber] {
			continue
		}
		seen[item.PullRequestNumber] = true
		unique = append(unique, item)
	}
	return unique, nil
}

// validateNoRepairConflict rejects a reconcile item whose PR also has a
// repair_owned_pr item in the same envelope.
func validateNoRepairConflict(raw []byte, number string) error {
	var envelope struct {
		Items []struct {
			Type              string `json:"type"`
			PullRequestNumber string `json:"pull_request_number"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return fmt.Errorf("not a valid agent output envelope: %w", err)
	}
	for _, item := range envelope.Items {
		if item.Type == "repair_owned_pr" && item.PullRequestNumber == number {
			return fmt.Errorf("PR %s has both reconcile and repair items", number)
		}
	}
	return nil
}

// reconcileOne applies one validated item and reports the outcome counters.
// A warning is per-item; the run only fails through the failed counter.
func reconcileOne(cmd *cobra.Command, client *github.Client, repository string, item ReconcileItem, staged bool) (applied, skipped, failed int, warn error) {
	ctx := cmd.Context()
	if err := ValidateReconcileItems([]ReconcileItem{item}); err != nil {
		return 0, 0, 1, fmt.Errorf("PR %s skipped: %v", item.PullRequestNumber, err)
	}
	number, _ := strconv.Atoi(item.PullRequestNumber)
	pr, err := client.PullRequest(ctx, number)
	if err != nil {
		return 0, 0, 1, fmt.Errorf("PR %s skipped: failed to fetch: %w", item.PullRequestNumber, err)
	}
	if err := verifyOwnedPull(pr, repository, item.ExpectedHeadSHA); err != nil {
		if pr.State != "open" {
			fmt.Fprintf(cmd.ErrOrStderr(), "PR %s is already %s; skipping\n", item.PullRequestNumber, pr.State)
			return 0, 1, 0, nil
		}
		return 0, 0, 1, fmt.Errorf("PR %s is not an owned PR at the expected head; skipping", item.PullRequestNumber)
	}
	if item.Action == "retest" {
		if err := guardReconcileRetest(ctx, repository, pr.Number, item); err != nil {
			return 0, 0, 1, fmt.Errorf("PR %s skipped: retest guard refused: %w", item.PullRequestNumber, err)
		}
	}
	if staged {
		fmt.Fprintf(cmd.ErrOrStderr(), "Staged %s for verified PR %s\n", item.Action, item.PullRequestNumber)
		return 1, 0, 0, nil
	}
	if err := client.ApplyReconcileAction(ctx, pr.Number, item.ExpectedHeadSHA, item.Action, item.Body); err != nil {
		return 0, 0, 1, fmt.Errorf("PR %s %s failed; continuing: %w", item.PullRequestNumber, item.Action, err)
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "Applied %s for PR %s\n", item.Action, item.PullRequestNumber)
	return 1, 0, 0, nil
}

// guardReconcileRetest runs the retest eligibility guard so staging and apply
// make the same retest decision the guarded depctl retest command makes.
func guardReconcileRetest(ctx context.Context, repository string, number int, item ReconcileItem) error {
	token := strings.TrimSpace(os.Getenv("CI_TOKEN"))
	if token == "" {
		token = strings.TrimSpace(os.Getenv("GH_TOKEN"))
	}
	if token == "" {
		return errors.New("CI_TOKEN or GH_TOKEN is required to guard a retest")
	}
	reader, err := ghapi.NewWithToken(repository, token)
	if err != nil {
		return fmt.Errorf("build the retest evidence reader: %w", err)
	}
	return dependabot.GuardRetest(ctx, repository, number, item.ExpectedHeadSHA, item.Body, reader.REST, time.Now().UTC())
}
