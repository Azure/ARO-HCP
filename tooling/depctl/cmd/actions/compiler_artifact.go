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
	"os"

	"github.com/spf13/cobra"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/actions"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/cli"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/forge/ghapi"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
)

type rawCompilerArtifactOptions struct{ ref, output, verifySHA, expectedCache string }

type validatedCompilerArtifactOptions struct{ ref, output, verifySHA, expectedCache string }

type compilerArtifactOptions struct {
	validatedCompilerArtifactOptions
	repo   *repository.Repo
	read   actions.ReadFunc
	cache  []byte
	stdout io.Writer
}

// Builds the command used by the daily recompiler to prepare and verify its artifact pin.
func newCompilerArtifactCommand() *cobra.Command {
	var raw rawCompilerArtifactOptions
	command := &cobra.Command{
		Use:   "compiler-artifact",
		Short: "Prepare or verify a compiler-owned download-artifact pin",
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
	command.Flags().StringVar(&raw.ref, "ref", "", "full commit SHA to inspect")
	command.Flags().StringVar(&raw.output, "output", "", "write the prepared compiler cache here if the pin is outdated")
	command.Flags().StringVar(&raw.verifySHA, "verify-sha", "", "verify this SHA in the staged workflow locks")
	command.Flags().StringVar(&raw.expectedCache, "expected-cache", "", "prepared cache to compare with the staged cache in verify mode")
	return command
}

// Validate selects one mode before opening the checkout or reading upstream tags.
func (o rawCompilerArtifactOptions) Validate() (*validatedCompilerArtifactOptions, error) {
	if o.verifySHA != "" {
		if !repository.IsCommit(o.verifySHA) || o.expectedCache == "" || o.ref != "" || o.output != "" {
			return nil, cli.Invalid(errors.New("verification requires --verify-sha with a full commit SHA and --expected-cache, without --ref or --output"))
		}
		return &validatedCompilerArtifactOptions{verifySHA: o.verifySHA, expectedCache: o.expectedCache}, nil
	}
	if !repository.IsCommit(o.ref) || o.output == "" || o.expectedCache != "" {
		return nil, cli.Invalid(errors.New("preparation requires --ref with a full commit SHA and --output, without --expected-cache"))
	}
	return &validatedCompilerArtifactOptions{ref: o.ref, output: o.output}, nil
}

// Complete opens the checkout and loads the prepared cache for verification.
func (o *validatedCompilerArtifactOptions) Complete(stdout io.Writer) (*compilerArtifactOptions, error) {
	repo, err := repository.Open(".")
	if err != nil {
		return nil, fmt.Errorf("open compiler checkout: %w", err)
	}
	completed := &compilerArtifactOptions{validatedCompilerArtifactOptions: *o, repo: repo, read: ghapi.NativeCLIRead, stdout: stdout}
	if o.expectedCache != "" {
		completed.cache, err = os.ReadFile(o.expectedCache)
		if err != nil {
			return nil, fmt.Errorf("read prepared compiler cache: %w", err)
		}
	}
	return completed, nil
}

// Run emits a cache and SHA for an outdated pin, or verifies the staged cache and locks.
func (o *compilerArtifactOptions) Run(ctx context.Context) error {
	if o.verifySHA != "" {
		return actions.VerifyCompilerArtifact(ctx, o.repo, o.verifySHA, o.cache)
	}
	cache, sha, err := actions.PrepareCompilerArtifact(ctx, o.read, o.repo, o.ref)
	if err != nil {
		return err
	}
	if sha == "" {
		return nil
	}
	if err := os.WriteFile(o.output, cache, 0o600); err != nil {
		return fmt.Errorf("write prepared compiler cache: %w", err)
	}
	if _, err := fmt.Fprintln(o.stdout, sha); err != nil {
		return fmt.Errorf("write prepared artifact SHA: %w", err)
	}
	return nil
}
