// Copyright 2026 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package dependabot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/cli"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/dependabot"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/forge/ghapi"
)

type rawNativeActionsUpgradeOptions struct {
	repository, root, workDir, compiler, output string
	families, exclude                           []string
	dryRun                                      bool
}

type validatedNativeActionsUpgradeOptions struct {
	repository, root, workDir, compiler, output string
	families, exclude                           []string
	dryRun                                      bool
}

type nativeActionsUpgradeOptions struct {
	config     dependabot.NativeActionsUpgradeOptions
	read       dependabot.NativeReadFunc
	report     actionsUpgradeReport
	outputPath string
	output     io.Writer
}

const actionsUpgradeKind = "actions-upgrade"

type actionsUpgradeReport struct {
	SchemaVersion string                                  `json:"schemaVersion"`
	Kind          string                                  `json:"kind"`
	Repository    string                                  `json:"repository"`
	Base          string                                  `json:"base"`
	Records       []dependabot.NativeActionsUpgradeRecord `json:"records"`
}

// Builds the deterministic Actions pin upgrade command.
func newNativeActionsUpgradeCommand() *cobra.Command {
	var options rawNativeActionsUpgradeOptions
	command := &cobra.Command{
		Use:   "upgrade-actions",
		Short: "Resolve and prepare upgrades to the latest stable Actions pins",
		Args:  cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			validated, err := options.Validate()
			if err != nil {
				return err
			}
			completed := validated.Complete(cmd.OutOrStdout())
			return completed.Run(cmd.Context())
		},
	}
	command.Flags().StringVar(&options.repository, "repository", "", "OWNER/REPO")
	command.Flags().StringVar(&options.root, "repo", ".", "source repository checkout")
	command.Flags().StringVar(&options.workDir, "work-dir", "", "directory for candidate worktrees outside the checkout")
	command.Flags().StringVar(&options.compiler, "compiler", "", "absolute path to the trusted pinned workflow compiler")
	command.Flags().StringSliceVar(&options.families, "family", nil, "OWNER/REPO family; defaults to every editable pin")
	command.Flags().StringSliceVar(&options.exclude, "exclude", nil, "OWNER/REPO family to leave untouched")
	command.Flags().BoolVar(&options.dryRun, "dry-run", false, "report current and latest releases without writing")
	command.Flags().StringVar(&options.output, "output", "", "write the upgrade record here")
	return command
}

// Validate rejects incomplete input before credentials, worktrees or consumers.
func (o rawNativeActionsUpgradeOptions) Validate() (*validatedNativeActionsUpgradeOptions, error) {
	if !nativeRequestRepositoryPattern.MatchString(o.repository) {
		return nil, cli.Invalid(errors.New("--repository OWNER/REPO is required"))
	}
	for _, family := range o.families {
		if !nativeRequestRepositoryPattern.MatchString(family) {
			return nil, cli.Invalid(fmt.Errorf("--family must be OWNER/REPO, got %q", family))
		}
	}
	for _, family := range o.exclude {
		if !nativeRequestRepositoryPattern.MatchString(family) {
			return nil, cli.Invalid(fmt.Errorf("--exclude must be OWNER/REPO, got %q", family))
		}
	}
	root, err := filepath.Abs(o.root)
	if err != nil {
		return nil, cli.Invalid(fmt.Errorf("resolve repository root: %w", err))
	}
	validated := &validatedNativeActionsUpgradeOptions{repository: o.repository, root: root, output: o.output, families: o.families, exclude: o.exclude, dryRun: o.dryRun}
	if o.dryRun {
		return validated, nil
	}
	if o.workDir == "" || o.compiler == "" {
		return nil, cli.Invalid(errors.New("--work-dir and --compiler are required unless --dry-run is set"))
	}
	workDir, err := filepath.Abs(o.workDir)
	if err != nil {
		return nil, cli.Invalid(fmt.Errorf("resolve candidate work directory: %w", err))
	}
	compiler, err := filepath.Abs(o.compiler)
	if err != nil {
		return nil, cli.Invalid(fmt.Errorf("resolve workflow compiler: %w", err))
	}
	info, err := os.Stat(compiler)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return nil, cli.Invalid(errors.New("--compiler must be an executable regular file"))
	}
	validated.workDir, validated.compiler = workDir, compiler
	return validated, nil
}

// Complete builds preparation options and supplies the upstream tag reader.
func (o *validatedNativeActionsUpgradeOptions) Complete(output io.Writer) *nativeActionsUpgradeOptions {
	return &nativeActionsUpgradeOptions{
		config: dependabot.NativeActionsUpgradeOptions{
			Repository: o.repository, Root: o.root, WorkDir: o.workDir,
			Compiler: o.compiler, Families: o.families, Exclude: o.exclude, DryRun: o.dryRun,
		},
		read: ghapi.NativeCLIRead,
		report: actionsUpgradeReport{
			SchemaVersion: "depctl/v1", Kind: actionsUpgradeKind, Repository: o.repository,
		},
		outputPath: o.output,
		output:     output,
	}
}

// Run resolves and prepares upgrades, then writes the candidate report.
func (o *nativeActionsUpgradeOptions) Run(ctx context.Context) error {
	records, err := dependabot.NativeActionsUpgrade(ctx, o.read, o.config)
	if err != nil {
		return err
	}
	o.report.Records, o.report.Base = records, baseOf(records)
	return cli.EmitRecord(o.output, o.outputPath, o.report)
}

// baseOf reports the single base revision of the sweep.
func baseOf(records []dependabot.NativeActionsUpgradeRecord) string {
	for _, record := range records {
		if record.Base != "" {
			return record.Base
		}
	}
	return ""
}
