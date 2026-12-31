// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package maintenance

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/cli"
)

// repairItem is one repair_owned_pr safe-output entry.
type repairItem struct {
	Type            string  `json:"type"`
	Number          int     `json:"-"`
	PullRequest     string  `json:"pull_request_number"`
	ExpectedHeadSHA string  `json:"expected_head_sha"`
	ExpectedBaseSHA *string `json:"expected_base_sha"`
	PatchSHA256     string  `json:"patch_sha256"`
}

// repairOutput is the agent safe-output envelope the repair job receives.
type repairOutput struct {
	Items []map[string]any `json:"items"`
}

// repairMaxBytes is the artifact size limit the workflow enforces.
const repairMaxBytes = 2 << 20

var repairNumberPattern = regexp.MustCompile(`^[1-9][0-9]*$`)
var repairSHAPattern = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
var repairDigestPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

// newValidateRepairCommand checks a repair safe-output and its staged patch
// artifact before any git operation runs, replacing the jq and shell
// pre-flight in the repair workflow.
func newValidateRepairCommand() *cobra.Command {
	var output, patch string
	command := &cobra.Command{Use: "validate-repair", Short: "Validate a repair safe-output and patch artifact", Args: cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			item, digest, err := validateRepairOutput(output)
			if err != nil {
				return cli.Invalid(err)
			}
			if err := validateRepairPatch(patch, digest); err != nil {
				return cli.Invalid(err)
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
				Number int    `json:"number"`
				Head   string `json:"head"`
				Base   string `json:"base"`
			}{item.Number, item.ExpectedHeadSHA, item.Base()})
		}}
	command.Flags().StringVar(&output, "output", "", "path to the agent safe-output JSON")
	command.Flags().StringVar(&patch, "patch", "", "path to the staged repair patch")
	_ = command.MarkFlagRequired("output")
	_ = command.MarkFlagRequired("patch")
	return command
}

// validateRepairOutput decodes the envelope, enforces the single-repair shape,
// and rejects a repair paired with a reconciliation for the same PR.
func validateRepairOutput(path string) (repairItem, string, error) {
	var envelope repairOutput
	content, err := os.ReadFile(path)
	if err != nil {
		return repairItem{}, "", fmt.Errorf("read the agent output: %w", err)
	}
	if err := json.Unmarshal(content, &envelope); err != nil {
		return repairItem{}, "", fmt.Errorf("decode the agent output: %w", err)
	}
	var repairs []repairItem
	var reconciles []string
	for _, raw := range envelope.Items {
		kind, _ := raw["type"].(string)
		if kind != "repair_owned_pr" && kind != "reconcile_owned_pr" {
			continue
		}
		encoded, err := json.Marshal(raw)
		if err != nil {
			return repairItem{}, "", fmt.Errorf("decode a %s item: %w", kind, err)
		}
		var item repairItem
		if err := json.Unmarshal(encoded, &item); err != nil {
			return repairItem{}, "", fmt.Errorf("decode a %s item: %w", kind, err)
		}
		if kind == "repair_owned_pr" {
			repairs = append(repairs, item)
		} else {
			reconciles = append(reconciles, item.PullRequest)
		}
	}
	if len(repairs) == 0 {
		return repairItem{}, "", errors.New("no repair requested")
	}
	if len(repairs) > 1 {
		return repairItem{}, "", errors.New("repair requires one valid PR, patch, and no conflicting reconciliation")
	}
	item := repairs[0]
	if !repairNumberPattern.MatchString(item.PullRequest) {
		return repairItem{}, "", fmt.Errorf("repair pull_request_number %q is not a PR number", item.PullRequest)
	}
	if !repairSHAPattern.MatchString(item.ExpectedHeadSHA) {
		return repairItem{}, "", fmt.Errorf("repair expected_head_sha %q is not a commit", item.ExpectedHeadSHA)
	}
	if item.ExpectedBaseSHA != nil && !repairSHAPattern.MatchString(*item.ExpectedBaseSHA) {
		return repairItem{}, "", fmt.Errorf("repair expected_base_sha %q is not a commit", *item.ExpectedBaseSHA)
	}
	if !repairDigestPattern.MatchString(item.PatchSHA256) {
		return repairItem{}, "", fmt.Errorf("repair patch_sha256 %q is not a digest", item.PatchSHA256)
	}
	for _, number := range reconciles {
		if number == item.PullRequest {
			return repairItem{}, "", errors.New("repair requires one valid PR, patch, and no conflicting reconciliation")
		}
	}
	item.Number, err = parseRepairNumber(item.PullRequest)
	if err != nil {
		return repairItem{}, "", err
	}
	return item, item.PatchSHA256, nil
}

// Base returns the expected base SHA, or the empty string for a head repair.
func (r repairItem) Base() string {
	if r.ExpectedBaseSHA == nil {
		return ""
	}
	return *r.ExpectedBaseSHA
}

// validateRepairPatch enforces the artifact rules: regular, nonempty, at most
// repairMaxBytes, matching the declared digest, and text without binary data.
func validateRepairPatch(path, digest string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("read the repair patch: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > repairMaxBytes {
		return errors.New("repair patch must be a nonempty regular file no larger than 2 MiB")
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read the repair patch: %w", err)
	}
	if fmt.Sprintf("%x", sha256.Sum256(content)) != digest {
		return errors.New("repair patch does not match the declared digest")
	}
	if strings.IndexByte(string(content), 0) >= 0 {
		return errors.New("repair patch cannot contain NUL bytes")
	}
	for line := range strings.SplitSeq(string(content), "\n") {
		if strings.HasPrefix(line, "GIT binary patch") {
			return errors.New("repair patch cannot contain Git binary data")
		}
	}
	return nil
}

// parseRepairNumber converts the declared PR number string.
func parseRepairNumber(value string) (int, error) {
	number, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("parse the PR number: %w", err)
	}
	return number, nil
}
