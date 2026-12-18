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

package maintenance

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/cli"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/orchestration"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
)

// rawRecompileTargetOptions binds just the inputs to candidate preparation.
type rawRecompileTargetOptions struct {
	repository             string
	base                   string
	runID                  int64
	expectPR               int
	expectPRSet            bool
	expectHead, version    string
	selectOnly, repairOnly bool
}

// validatedRecompileTargetOptions carries selection rules already proven.
type validatedRecompileTargetOptions struct {
	params                 orchestration.RecompileParams
	expectHead, version    string
	selectOnly, repairOnly bool
}

// recompileTargetOptions holds the reader the selection consumes.
type recompileTargetOptions struct {
	validatedRecompileTargetOptions
	source  orchestration.ProposalSource
	prepare recompilePreparation
	out     io.Writer
}

// newRecompileTargetCommand prepares a compiler or Actions pin upgrade without publishing it.
func newRecompileTargetCommand() *cobra.Command {
	var raw rawRecompileTargetOptions
	command := &cobra.Command{
		Use:   "recompile-prepare",
		Short: "Prepare a validated agentic workflow upgrade without publishing it",
		Args:  cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			raw.expectPRSet = cmd.Flags().Changed("expect-pr")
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
	command.Flags().StringVar(&raw.repository, "repository", "", "repository that owns the proposal")
	command.Flags().StringVar(&raw.base, "base", "main", "proposal base branch")
	command.Flags().Int64Var(&raw.runID, "run-id", 0, "workflow run that names a new branch")
	command.Flags().IntVar(&raw.expectPR, "expect-pr", 0, "require this proposal to remain the only target")
	command.Flags().StringVar(&raw.expectHead, "expect-head", "", "require the existing proposal to be at this full commit SHA")
	command.Flags().StringVar(&raw.version, "target-version", "", "installed compiler release; defaults to gh aw version")
	command.Flags().BoolVar(&raw.selectOnly, "select-only", false, "report the proposal or branch without preparing changes")
	command.Flags().BoolVar(&raw.repairOnly, "repair-only", false, "pin generated dispatcher prompt references without preparing an upgrade")
	return command
}

// Checks Git's branch-name rules for a literal branch, without resolving checkout aliases.
func validRecompileBase(name string) bool {
	if name == "HEAD" || strings.HasPrefix(name, "-") || strings.HasSuffix(name, ".") ||
		strings.Contains(name, "..") || strings.Contains(name, "@{") || strings.ContainsAny(name, "~^:?*[\\") ||
		strings.IndexFunc(name, func(r rune) bool { return r <= ' ' || r == 0x7f }) >= 0 {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

// Validate rejects unusable input before any client is built or API read.
func (o rawRecompileTargetOptions) Validate() (*validatedRecompileTargetOptions, error) {
	if o.expectPRSet && o.expectPR <= 0 {
		return nil, cli.Invalid(errors.New("--expect-pr must be a positive PR number when supplied"))
	}
	if o.runID < 0 {
		return nil, cli.Invalid(errors.New("--run-id cannot be negative"))
	}
	if o.expectHead != "" && !repository.IsCommit(o.expectHead) {
		return nil, cli.Invalid(errors.New("--expect-head must be a full commit SHA"))
	}
	if o.version != "" && !recompileVersion.MatchString(o.version) {
		return nil, cli.Invalid(errors.New("invalid target compiler release"))
	}
	if o.repairOnly && o.selectOnly {
		return nil, cli.Invalid(errors.New("--repair-only and --select-only cannot be combined"))
	}
	if !o.repairOnly {
		if err := policy.ValidateRepository(o.repository); err != nil {
			return nil, cli.Invalid(err)
		}
		if !validRecompileBase(o.base) {
			return nil, cli.Invalid(errors.New("--base must name a branch"))
		}
	}
	return &validatedRecompileTargetOptions{
		params:     orchestration.RecompileParams{Repository: o.repository, Base: o.base, RunID: o.runID, ExpectPR: o.expectPR},
		expectHead: o.expectHead, version: o.version, selectOnly: o.selectOnly, repairOnly: o.repairOnly,
	}, nil
}

// Complete supplies the trusted binary, GitHub reader, and local command runner.
func (o *validatedRecompileTargetOptions) Complete(out, log io.Writer) (*recompileTargetOptions, error) {
	binary, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("locate the trusted depctl executable: %w", err)
	}
	return &recompileTargetOptions{
		validatedRecompileTargetOptions: *o,
		source:                          orchestration.ProposalCLI{Repository: o.params.Repository, Run: orchestration.RunGH},
		prepare:                         recompilePreparation{binary: binary, ciToken: os.Getenv("CI_TOKEN"), log: log}, out: out,
	}, nil
}

// Run selects the target and prepares it. An empty result means there is nothing to publish.
func (o *recompileTargetOptions) Run(ctx context.Context) error {
	if o.repairOnly {
		return o.prepare.repairAgent(ctx)
	}
	target, err := orchestration.SelectRecompileTarget(ctx, o.source, o.params)
	if err != nil {
		return err
	}
	if o.selectOnly {
		if target.Existing {
			_, err := fmt.Fprintln(o.out, target.Number, target.Branch, target.Head)
			return err
		}
		_, err := fmt.Fprintln(o.out, "new", target.Branch)
		return err
	}
	if target.Existing && o.expectHead != "" {
		target.Head = o.expectHead
	}
	artifact, ready, err := o.prepare.run(ctx, o.params, target, o.version)
	if err != nil || !ready {
		return err
	}
	head := "-"
	if target.Existing {
		head = target.Head
	}
	if artifact == "" {
		artifact = "-"
	}
	_, err = fmt.Fprintln(o.out, target.Number, target.Branch, head, artifact)
	return err
}
