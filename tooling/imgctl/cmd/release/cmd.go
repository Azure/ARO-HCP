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

// Package release implements the imgctl release command.
package release

import (
	"fmt"

	"github.com/spf13/cobra"
)

// NewCommand returns the command that publishes one bundle.
func NewCommand() (*cobra.Command, error) {
	opts := DefaultReleaseOptions()

	cmd := &cobra.Command{
		Use:   "release",
		Short: "Publish one bundle of image digest updates as its own pull request",
		Long: `Release resets the checkout to the base commit, resolves only the digests of
the bundle's components, runs the repository render targets, publishes the
change set on the bundle branch and writes the bundle card and JSON report.`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRelease(cmd, opts)
		},
	}

	if err := BindReleaseOptions(opts, cmd); err != nil {
		return nil, err
	}
	return cmd, nil
}

// runRelease executes the release lifecycle: Validate, Complete, then Run.
func runRelease(cmd *cobra.Command, opts *RawReleaseOptions) error {
	opts.out = cmd.OutOrStdout()
	opts.err = cmd.ErrOrStderr()
	validated, err := opts.Validate(cmd.Context())
	if err != nil {
		return fmt.Errorf("validate release options: %w", err)
	}
	completed, err := validated.Complete(cmd.Context())
	if err != nil {
		return fmt.Errorf("prepare release: %w", err)
	}
	result, err := completed.Run(cmd.Context())
	if result.URL != "" {
		fmt.Fprintf(cmd.OutOrStdout(), "%s\n", result.URL)
	}
	if err != nil {
		return fmt.Errorf("publish release: %w", err)
	}
	if result.NoChanges {
		fmt.Fprintf(cmd.OutOrStdout(), "bundle %s has no changes\n", completed.Bundle())
		return nil
	}
	if result.DryRun {
		fmt.Fprintf(cmd.OutOrStdout(), "dry run: committed the %s bundle locally without publishing\n", completed.Bundle())
	}
	return nil
}
