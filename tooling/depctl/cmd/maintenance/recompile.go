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
	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

// rawRecompileTargetOptions binds just the inputs to candidate preparation.
type rawRecompileTargetOptions struct {
	repository                      string
	base                            string
	runID                           int64
	expectPR                        int
	expectPRSet                     bool
	expectHead, expectBase, version string
	selectOnly, publish             bool
}

// validatedRecompileTargetOptions carries selection rules already proven.
type validatedRecompileTargetOptions struct {
	params                          orchestration.RecompileParams
	expectHead, expectBase, version string
	selectOnly, publish             bool
}

// recompileTargetOptions holds the reader the selection consumes.
type recompileTargetOptions struct {
	validatedRecompileTargetOptions
	source    orchestration.ProposalSource
	prepare   recompilePreparation
	publisher *recompilePublisher
	out       io.Writer
}

// newRecompileTargetCommand prepares a compiler or artifact pin upgrade and can publish it.
func newRecompileTargetCommand() *cobra.Command {
	var raw rawRecompileTargetOptions
	command := &cobra.Command{
		Use:   "recompile-prepare",
		Short: "Prepare and optionally publish a validated agentic workflow upgrade",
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
	command.Flags().StringVar(&raw.expectBase, "expect-base", "", "report stale if the publication base has moved from this commit")
	command.Flags().StringVar(&raw.version, "target-version", "", "compiler release; defaults to upstream latest for publication or the installed version for local preparation")
	command.Flags().BoolVar(&raw.selectOnly, "select-only", false, "report the proposal or branch without preparing changes")
	command.Flags().BoolVar(&raw.publish, "publish", false, "install the compiler and publish the verified upgrade as the repository robot")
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
	if o.expectBase != "" && (!o.publish || !repository.IsCommit(o.expectBase)) {
		return nil, cli.Invalid(errors.New("--expect-base requires --publish and a full commit SHA"))
	}
	if o.version != "" && !recompileVersion.MatchString(o.version) {
		return nil, cli.Invalid(errors.New("invalid target compiler release"))
	}
	if o.publish && o.selectOnly {
		return nil, cli.Invalid(errors.New("--publish and --select-only cannot be combined"))
	}
	if o.publish && o.base != "main" {
		return nil, cli.Invalid(errors.New("--publish requires base main"))
	}
	if err := policy.ValidateRepository(o.repository); err != nil {
		return nil, cli.Invalid(err)
	}
	if !validRecompileBase(o.base) {
		return nil, cli.Invalid(errors.New("--base must name a branch"))
	}
	return &validatedRecompileTargetOptions{
		params:     orchestration.RecompileParams{Repository: o.repository, Base: o.base, RunID: o.runID, ExpectPR: o.expectPR},
		expectHead: o.expectHead, expectBase: o.expectBase, version: o.version, selectOnly: o.selectOnly, publish: o.publish,
	}, nil
}

// Complete supplies the trusted binary, GitHub reader and optional publisher.
func (o *validatedRecompileTargetOptions) Complete(out, log io.Writer) (*recompileTargetOptions, error) {
	binary, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("locate the trusted depctl executable: %w", err)
	}
	completed := &recompileTargetOptions{
		validatedRecompileTargetOptions: *o,
		source:                          orchestration.ProposalCLI{Repository: o.params.Repository, Run: orchestration.RunGH},
		prepare:                         recompilePreparation{binary: binary, ciToken: os.Getenv("CI_TOKEN"), log: log}, out: out,
	}
	if o.publish {
		publisher, err := completeRecompilePublisher(o.params)
		if err != nil {
			return nil, err
		}
		completed.publisher = publisher
	}
	return completed, nil
}

// Run selects and prepares the target, publishing only a verified candidate when requested.
func (o *recompileTargetOptions) Run(ctx context.Context) (err error) {
	baseRef := "refs/remotes/origin/" + o.params.Base
	if o.expectBase != "" {
		baseRef = o.expectBase
		defer func() {
			if !errors.Is(err, githublib.ErrIndeterminate) &&
				(errors.Is(err, repository.ErrPublicationBaseMoved) || errors.Is(err, githublib.ErrPublicationBaseMoved)) {
				_, err = fmt.Fprintln(o.out, "stale")
			}
		}()
		if err := o.publisher.checkBase(ctx, o.expectBase); err != nil {
			return err
		}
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
	if o.expectHead != "" {
		if !target.Existing {
			return errors.New("the expected upgrade proposal is no longer open")
		}
		if target.Head != o.expectHead {
			return errors.New("upgrade proposal no longer matches the expected head")
		}
	}
	version := o.version
	if o.publish {
		version, err = o.prepare.bootstrap(ctx, version)
		if err != nil {
			return err
		}
	}
	result, err := o.prepare.run(ctx, o.params.Repository, baseRef, target, version)
	if err != nil {
		return err
	}
	if !result.ready {
		if o.expectBase != "" {
			return o.publisher.checkBase(ctx, o.expectBase)
		}
		return nil
	}
	if o.publish {
		url, err := o.publisher.publish(ctx, target, result.regenerated, baseRef, o.expectBase != "")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(o.out, url)
		return err
	}
	head := "-"
	if target.Existing {
		head = target.Head
	}
	artifact := result.artifact
	if artifact == "" {
		artifact = "-"
	}
	_, err = fmt.Fprintln(o.out, target.Number, target.Branch, head, artifact)
	return err
}
