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
	"fmt"
	"os"
	"strings"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/actions"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/cli"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
)

type rawVerifyPinsOptions struct {
	base string
}

type validatedVerifyPinsOptions struct {
	base string
}

type verifyPinsOptions struct {
	comparison *actions.PinComparison
}

// Builds the offline Actions pin verification command.
func newVerifyPinsCommand() *cobra.Command {
	var options rawVerifyPinsOptions
	command := &cobra.Command{
		Use:   "verify-pins",
		Short: "Check new and changed GitHub Actions pins in the committed checkout",
		Args:  cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			validated, err := options.Validate(cmd.Flags().Changed("base"), os.Getenv("PULL_BASE_SHA"))
			if err != nil {
				return err
			}
			completed, err := validated.Complete(cmd.Context())
			if err != nil {
				return err
			}
			return completed.Run(cmd.Context())
		},
	}
	command.Flags().StringVar(&options.base, "base", "", "compare to this commit or Git revision; defaults to PULL_BASE_SHA in Prow or the merge base with origin/main")
	return command
}

// Validate checks the base selector before any Git command runs.
func (o rawVerifyPinsOptions) Validate(explicit bool, prowBase string) (*validatedVerifyPinsOptions, error) {
	switch {
	case explicit:
		if o.base == "" || strings.HasPrefix(o.base, "-") || strings.ContainsAny(o.base, ":\\") || strings.Contains(o.base, "..") || strings.ContainsFunc(o.base, func(r rune) bool {
			return unicode.IsControl(r) || unicode.IsSpace(r)
		}) {
			return nil, cli.Invalid(fmt.Errorf("--base must be a single Git revision, got %q", o.base))
		}
		return &validatedVerifyPinsOptions{base: o.base}, nil
	case prowBase != "":
		if !repository.IsCommit(prowBase) {
			return nil, cli.Invalid(fmt.Errorf("PULL_BASE_SHA must be a full commit SHA, got %q", prowBase))
		}
	}
	return &validatedVerifyPinsOptions{base: prowBase}, nil
}

// Complete resolves the selected base and committed HEAD from the local checkout.
func (o *validatedVerifyPinsOptions) Complete(ctx context.Context) (*verifyPinsOptions, error) {
	root, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("resolve checkout directory: %w", err)
	}
	comparison, err := actions.ResolvePinComparison(ctx, root, o.base)
	if err != nil {
		return nil, fmt.Errorf("prepare Actions pin verification: %w", err)
	}
	return &verifyPinsOptions{comparison: comparison}, nil
}

// Run rejects new or changed executable references that violate the pin policy.
func (o *verifyPinsOptions) Run(ctx context.Context) error {
	if err := o.comparison.Verify(ctx); err != nil {
		return fmt.Errorf("verify Actions pins:\n%w", err)
	}
	return nil
}
