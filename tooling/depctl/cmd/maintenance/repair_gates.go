// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/cli"
)

// repairVendorPrefix is the generated vendor tree every repository has by default.
const repairVendorPrefix = "vendor/"

// defaultVendorPrefixes lists the generated vendor trees the gates fall back to.
var defaultVendorPrefixes = []string{repairVendorPrefix}

// repairManifestPattern matches the dependency declarations a repair may change:
// go.mod, go.sum, package.json, package-lock.json, yarn.lock, and pnpm-lock.yaml at any depth, as basenames.
var repairManifestPattern = regexp.MustCompile(`^(?:go\.mod|go\.sum|package\.json|package-lock\.json|yarn\.lock|pnpm-lock\.yaml)$|/(?:go\.mod|go\.sum|package\.json|package-lock\.json|yarn\.lock|pnpm-lock\.yaml)$`)

// repairDeclarationPattern matches the declarations a rebuild must retain: go.mod or package.json.
var repairDeclarationPattern = regexp.MustCompile(`^(?:go\.mod|package\.json)$|/(?:go\.mod|package\.json)$`)

// repairPathPrefixes lists substrings that mark a protected path a repair may never touch.
var repairPathPrefixes = []string{".github/"}

// repairTypeSpecMetadata matches regenerated TypeSpec metadata that requires an api/package.json update.
var repairTypeSpecMetadata = regexp.MustCompile(`^(api/Makefile|test/sdk/[^/]+/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp/testdata/_metadata\.json)$`)

// CheckRepairStaged validates the staged index of an owned-PR repair.
// A base rebuild may only add or remove files inside the generated vendor trees;
// a head-based repair may not create, delete, rename, or change modes at all.
// Every staged path must be a dependency manifest, Go source, vendor content,
// or the TypeSpec metadata that requires an api/package.json update.
func CheckRepairStaged(summary string, changed []string, rebuild bool, vendorPrefixes []string) error {
	if len(vendorPrefixes) == 0 {
		vendorPrefixes = defaultVendorPrefixes
	}
	for _, line := range strings.Split(summary, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if !rebuild {
			return errors.New("repair cannot create, delete, rename, or change modes of files")
		}
		if !repairSummaryAllowed(line, vendorPrefixes) {
			return fmt.Errorf("rebuild may only add or remove files inside the vendor trees: %s", line)
		}
	}
	if len(changed) == 0 {
		return errors.New("repair patch has no changes")
	}
	var manifest bool
	for _, file := range changed {
		if err := checkRepairPath(file, changed, vendorPrefixes); err != nil {
			return err
		}
		if repairDeclarationPattern.MatchString(file) {
			manifest = true
		}
	}
	if rebuild && !manifest {
		return errors.New("rebuilt PR must retain a dependency manifest update")
	}
	return nil
}

// repairSummaryAllowed reports whether one git summary line only adds or removes vendor content.
func repairSummaryAllowed(line string, vendorPrefixes []string) bool {
	for _, prefix := range vendorPrefixes {
		if strings.HasPrefix(line, " create mode 100644 "+prefix) || strings.HasPrefix(line, " delete mode 100644 "+prefix) {
			return true
		}
	}
	return false
}

// checkRepairPath validates one staged file path against the repair allowlist.
// Matching follows the shell gate it replaces: exact basenames for manifests,
// go.work and go.work.sum only at the repository root, and .go by extension.
func checkRepairPath(file string, changed []string, vendorPrefixes []string) error {
	for _, blocked := range repairPathPrefixes {
		if strings.HasPrefix(file, blocked) || strings.Contains(file, "/"+blocked) || strings.HasPrefix(file, blocked[1:]) {
			return fmt.Errorf("protected path: %s", file)
		}
	}
	for _, prefix := range vendorPrefixes {
		if strings.HasPrefix(file, prefix) {
			return nil
		}
	}
	if repairManifestPattern.MatchString(file) || strings.HasSuffix(file, ".go") ||
		file == "go.work" || file == "go.work.sum" {
		return nil
	}
	if repairTypeSpecMetadata.MatchString(file) {
		if !containsPath(changed, "api/package.json") {
			return fmt.Errorf("TypeSpec tooling/generated metadata requires an api/package.json update: %s", file)
		}
		return nil
	}
	return fmt.Errorf("unexpected repair path: %s", file)
}

// containsPath reports whether the exact path appears in the changed list.
func containsPath(changed []string, path string) bool {
	for _, file := range changed {
		if file == path {
			return true
		}
	}
	return false
}

// StagedRepairDiff runs git in the working tree and returns the staged summary and changed paths.
// The path list is NUL-delimited so filenames with spaces parse as one path each.
func StagedRepairDiff(ctx context.Context, workingDir string) (string, []string, error) {
	summary, err := runRepairGit(ctx, workingDir, "diff", "--cached", "--no-renames", "--summary")
	if err != nil {
		return "", nil, fmt.Errorf("read staged diff summary: %w", err)
	}
	names, err := runRepairGit(ctx, workingDir, "diff", "--cached", "--name-only", "-z")
	if err != nil {
		return "", nil, fmt.Errorf("read staged paths: %w", err)
	}
	var changed []string
	for _, path := range strings.Split(string(names), "\x00") {
		if path != "" {
			changed = append(changed, path)
		}
	}
	return string(summary), changed, nil
}

// StagedRepair reads the staged state from the working tree and validates it.
func StagedRepair(ctx context.Context, workingDir string, rebuild bool, vendorPrefixes []string) error {
	summary, changed, err := StagedRepairDiff(ctx, workingDir)
	if err != nil {
		return err
	}
	return CheckRepairStaged(summary, changed, rebuild, vendorPrefixes)
}

// newCheckRepairCommand validates the staged repair index and reports whether
// vendor verification is required.
func newCheckRepairCommand() *cobra.Command {
	var workingDir string
	var rebuild bool
	var vendorPrefixes []string
	command := &cobra.Command{Use: "check-repair", Short: "Validate the staged owned-PR repair index", Args: cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if workingDir == "" {
				return cli.Invalid(errors.New("--working-dir is required"))
			}
			if err := StagedRepair(cmd.Context(), workingDir, rebuild, vendorPrefixes); err != nil {
				return cli.Invalid(err)
			}
			_, changed, err := StagedRepairDiff(cmd.Context(), workingDir)
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
				VerifyVendor bool `json:"verify_vendor"`
			}{RepairNeedsVendorVerify(changed, vendorPrefixes)})
		}}
	command.Flags().StringVar(&workingDir, "working-dir", "", "repository working directory")
	command.Flags().BoolVar(&rebuild, "rebuild", false, "the repair rebuilds on a base SHA rather than the PR head")
	command.Flags().StringArrayVar(&vendorPrefixes, "vendor-prefix", defaultVendorPrefixes,
		"generated vendor tree prefix; repeat once per tree beyond the default vendor/")
	_ = command.MarkFlagRequired("working-dir")
	return command
}

// runRepairGit executes one git command in the working tree and returns stdout.
func runRepairGit(ctx context.Context, workingDir string, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, "git", args...)
	command.Dir = workingDir
	out, err := command.Output()
	if err != nil {
		var failed *exec.ExitError
		if errors.As(err, &failed) && len(failed.Stderr) != 0 {
			return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(failed.Stderr)))
		}
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return out, nil
}

// RepairNeedsVendorVerify reports whether the staged changes require make verify-vendor.
// Each path is matched independently so the answer cannot depend on file order.
// Only Go dependency files trigger the Go vendor verification.
func RepairNeedsVendorVerify(changed, vendorPrefixes []string) bool {
	for _, file := range changed {
		if repairGoDependencyPattern.MatchString(file) || file == "go.work" || file == "go.work.sum" {
			return true
		}
		for _, prefix := range vendorPrefixes {
			if strings.HasPrefix(file, prefix) {
				return true
			}
		}
	}
	return false
}

// repairGoDependencyPattern matches the Go dependency files whose change requires vendor verification.
var repairGoDependencyPattern = regexp.MustCompile(`^(?:go\.mod|go\.sum)$|/(?:go\.mod|go\.sum)$`)
