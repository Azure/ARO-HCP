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
	"strings"

	"github.com/spf13/cobra"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/cli"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/orchestration"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
)

// rawRecompileTargetOptions binds the flags that select one upgrade proposal.
type rawRecompileTargetOptions struct {
	repository string
	base       string
	runID      int64
	expectPR   int
}

// validatedRecompileTargetOptions carries selection rules already proven.
type validatedRecompileTargetOptions struct {
	params orchestration.RecompileParams
}

// recompileTargetOptions holds the reader the selection consumes.
type recompileTargetOptions struct {
	params orchestration.RecompileParams
	source orchestration.ProposalSource
	out    io.Writer
}

// newRecompileTargetCommand reports the upgrade proposal to reuse or the branch to create.
func newRecompileTargetCommand() *cobra.Command {
	var raw rawRecompileTargetOptions
	command := &cobra.Command{
		Use:   "recompile-target",
		Short: "Select the agentic workflow upgrade proposal without mutating anything",
		Args:  cli.NoArgs,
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
	command.Flags().StringVar(&raw.repository, "repository", "", "repository that owns the proposal")
	command.Flags().StringVar(&raw.base, "base", "main", "proposal base branch")
	command.Flags().Int64Var(&raw.runID, "run-id", 0, "workflow run that names a new branch")
	command.Flags().IntVar(&raw.expectPR, "expect-pr", 0, "require this proposal to remain the only target")
	return command
}

// Validate rejects unusable input before any client is built or API read.
func (o rawRecompileTargetOptions) Validate() (*validatedRecompileTargetOptions, error) {
	if err := policy.ValidateRepository(o.repository); err != nil {
		return nil, cli.Invalid(err)
	}
	if o.base == "" || strings.ContainsAny(o.base, " \t/") {
		return nil, cli.Invalid(errors.New("--base must be a branch name without whitespace or slashes"))
	}
	if o.runID <= 0 {
		return nil, cli.Invalid(errors.New("--run-id must be a positive workflow run identifier"))
	}
	if o.expectPR < 0 {
		return nil, cli.Invalid(errors.New("--expect-pr cannot be negative"))
	}
	return &validatedRecompileTargetOptions{params: orchestration.RecompileParams{
		Repository: o.repository, Base: o.base, RunID: o.runID, ExpectPR: o.expectPR,
	}}, nil
}

// Complete builds the read-only proposal source for the validated repository.
func (o *validatedRecompileTargetOptions) Complete(out io.Writer) (*recompileTargetOptions, error) {
	source := orchestration.ProposalCLI{Repository: o.params.Repository, Run: orchestration.RunGH}
	return &recompileTargetOptions{params: o.params, source: source, out: out}, nil
}

// Run prints "number branch head" for a reused proposal, or "0 branch" for a new one.
func (o *recompileTargetOptions) Run(ctx context.Context) error {
	target, err := orchestration.SelectRecompileTarget(ctx, o.source, o.params)
	if err != nil {
		return err
	}
	if !target.Existing {
		_, err := fmt.Fprintf(o.out, "0 %s\n", target.Branch)
		return err
	}
	_, err = fmt.Fprintf(o.out, "%d %s %s\n", target.Number, target.Branch, target.Head)
	return err
}
