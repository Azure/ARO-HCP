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

package actions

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

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/actions"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/cli"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/forge/ghapi"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
	githublib "github.com/Azure/ARO-HCP/tooling/github"
	"github.com/Azure/ARO-HCP/tooling/github/eligibility"
)

type rawActionsUpgradeOptions struct {
	repository, root, workDir, compiler, input, output string
	families, exclude                                  []string
	dryRun, publish                                    bool
}

type validatedActionsUpgradeOptions struct {
	repository, root, workDir, compiler, input, output string
	families, exclude                                  []string
	dryRun, publish                                    bool
}

type actionsUpgradeOptions struct {
	config     actions.Options
	read       actions.ReadFunc
	publish    func(context.Context, *actions.Record) error
	report     actionsUpgradeReport
	outputPath string
	output     io.Writer
}

const actionsUpgradeKind = "actions-upgrade"

type actionsUpgradeReport struct {
	SchemaVersion string           `json:"schemaVersion"`
	Kind          string           `json:"kind"`
	Repository    string           `json:"repository"`
	Base          string           `json:"base"`
	Records       []actions.Record `json:"records"`
}

// NewCommand registers commands for maintaining GitHub Actions pins.
func NewCommand(group string) (*cobra.Command, error) {
	command := &cobra.Command{
		Use:     "actions",
		Short:   "Maintain GitHub Actions pins",
		GroupID: group,
		Args:    cli.NoArgs,
		RunE:    func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	command.AddCommand(newUpgradeCommand(), newCompilerArtifactCommand(), newVerifyPinsCommand())
	return command, nil
}

// Builds the Actions pin upgrade command.
func newUpgradeCommand() *cobra.Command {
	var options rawActionsUpgradeOptions
	command := &cobra.Command{
		Use:   "upgrade",
		Short: "Resolve, prepare and publish the latest stable Actions pins",
		Args:  cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			validated, err := options.Validate()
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
	command.Flags().StringVar(&options.repository, "repository", "", "OWNER/REPO")
	command.Flags().StringVar(&options.root, "repo", ".", "source repository checkout")
	command.Flags().StringVar(&options.workDir, "work-dir", "", "directory for candidate worktrees outside the checkout")
	command.Flags().StringVar(&options.compiler, "compiler", "", "absolute path to the trusted pinned workflow compiler")
	command.Flags().StringSliceVar(&options.families, "family", nil, "OWNER/REPO family; defaults to every editable pin")
	command.Flags().StringSliceVar(&options.exclude, "exclude", nil, "OWNER/REPO family to leave untouched")
	command.Flags().BoolVar(&options.dryRun, "dry-run", false, "report current and latest releases without writing")
	command.Flags().BoolVar(&options.publish, "publish", false, "publish prepared upgrades without running the compiler")
	command.Flags().StringVar(&options.input, "input", "", "read a trusted preparation report for --publish")
	command.Flags().StringVar(&options.output, "output", "", "write the upgrade record here")
	return command
}

// Validate rejects incomplete input before credentials, worktrees or consumers.
func (o rawActionsUpgradeOptions) Validate() (*validatedActionsUpgradeOptions, error) {
	if err := policy.ValidateRepository(o.repository); err != nil {
		return nil, cli.Invalid(errors.New("--repository OWNER/REPO is required"))
	}
	for _, family := range o.families {
		if err := policy.ValidateRepository(family); err != nil {
			return nil, cli.Invalid(fmt.Errorf("--family must be OWNER/REPO, got %q", family))
		}
	}
	for _, family := range o.exclude {
		if err := policy.ValidateRepository(family); err != nil {
			return nil, cli.Invalid(fmt.Errorf("--exclude must be OWNER/REPO, got %q", family))
		}
	}
	if o.publish {
		if o.dryRun || o.workDir != "" || o.compiler != "" || len(o.families) != 0 || len(o.exclude) != 0 || (o.root != "" && o.root != ".") {
			return nil, cli.Invalid(errors.New("--publish cannot be combined with preparation options"))
		}
		if o.input == "" {
			return nil, cli.Invalid(errors.New("--publish requires --input"))
		}
		return &validatedActionsUpgradeOptions{repository: o.repository, input: o.input, output: o.output, publish: true}, nil
	}
	if o.input != "" {
		return nil, cli.Invalid(errors.New("--input requires --publish"))
	}
	root, err := filepath.Abs(o.root)
	if err != nil {
		return nil, cli.Invalid(fmt.Errorf("resolve repository root: %w", err))
	}
	validated := &validatedActionsUpgradeOptions{repository: o.repository, root: root, output: o.output, families: o.families, exclude: o.exclude, dryRun: o.dryRun}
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

// Complete supplies the official read and, only when publishing, the writer clients.
func (o *validatedActionsUpgradeOptions) Complete(output io.Writer) (*actionsUpgradeOptions, error) {
	completed := &actionsUpgradeOptions{
		config: actions.Options{
			Repository: o.repository, Root: o.root, WorkDir: o.workDir,
			Compiler: o.compiler, Families: o.families, Exclude: o.exclude, DryRun: o.dryRun,
		},
		read:       ghapi.NativeCLIRead,
		outputPath: o.output,
		output:     output,
	}
	if !o.publish {
		completed.report = actionsUpgradeReport{
			SchemaVersion: "depctl/v1", Kind: actionsUpgradeKind, Repository: o.repository,
		}
		return completed, nil
	}
	if err := cli.ReadRecord(o.input, actionsUpgradeKind, &completed.report); err != nil {
		return nil, cli.Invalid(fmt.Errorf("read Actions preparation report: %w", err))
	}
	if completed.report.Repository == "" {
		return nil, cli.Invalid(errors.New("preparation report must name a repository"))
	}
	if completed.report.Repository != o.repository {
		return nil, cli.Invalid(fmt.Errorf("preparation report is for %q, not %q", completed.report.Repository, o.repository))
	}
	token := os.Getenv("GH_TOKEN")
	if token == "" {
		token = os.Getenv("GITHUB_TOKEN")
	}
	if token == "" {
		return nil, errors.New("publishing Actions upgrades requires GH_TOKEN or GITHUB_TOKEN")
	}
	httpClient := &http.Client{Timeout: 2 * time.Minute}
	client := gh.NewClient(httpClient).WithAuthToken(token)
	publisher, err := githublib.NewClient(o.repository, client)
	if err != nil {
		return nil, fmt.Errorf("complete Actions upgrade publisher: %w", err)
	}
	if ciToken := os.Getenv("CI_TOKEN"); ciToken != "" {
		publisher, err = publisher.WithCIReader(gh.NewClient(httpClient).WithAuthToken(ciToken))
		if err != nil {
			return nil, fmt.Errorf("bind Actions publication CI reader: %w", err)
		}
	}
	publisher, err = publisher.WithActor(eligibility.Robot)
	if err != nil {
		return nil, fmt.Errorf("bind Actions publication actor: %w", err)
	}
	completed.publish = func(ctx context.Context, record *actions.Record) error {
		return actions.Publish(ctx, publisher, o.repository, record)
	}
	return completed, nil
}

// Run prepares candidates or publishes a prepared report, never both in one invocation.
func (o *actionsUpgradeOptions) Run(ctx context.Context) error {
	if o.publish != nil {
		publishErr := publishActionsUpgrades(ctx, o.report.Records, o.publish)
		return errors.Join(publishErr, cli.EmitRecord(o.output, o.outputPath, o.report))
	}
	records, err := actions.Upgrade(ctx, o.read, o.config)
	if err != nil {
		return err
	}
	o.report.Records, o.report.Base = records, baseOf(records)
	return cli.EmitRecord(o.output, o.outputPath, o.report)
}

// Publishes in order and records which candidates were not attempted after an error.
func publishActionsUpgrades(ctx context.Context, records []actions.Record, publish func(context.Context, *actions.Record) error) error {
	var publishErr error
	for index := range records {
		record := &records[index]
		if record.Status != "updated" {
			continue
		}
		if publishErr != nil {
			record.Proposal = &actions.Proposal{Status: "not_attempted"}
			continue
		}
		if err := publish(ctx, record); err != nil {
			if record.Proposal == nil {
				record.Proposal = &actions.Proposal{Status: "error"}
			}
			publishErr = fmt.Errorf("publish %s upgrade: %w", record.Family, err)
		}
	}
	return publishErr
}

// baseOf reports the single base revision of the sweep.
func baseOf(records []actions.Record) string {
	for _, record := range records {
		if record.Base != "" {
			return record.Base
		}
	}
	return ""
}
