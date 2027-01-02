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

// Package release implements the component-updater release command.
package release

import (
	"context"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/Azure/ARO-HCP/tooling/component-updater/internal/release"
)

// NewCommand returns the command that publishes one component.
func NewCommand() (*cobra.Command, error) {
	opts := DefaultReleaseOptions()

	cmd := &cobra.Command{
		Use:   "release",
		Short: "Publish one component version bump as its own pull request",
		Long: `Publishes one component version bump as its own pull request.

The command verifies a clean checkout at the base commit, discovers the
next compatible version, writes it and materializes the rendered
configuration, then commits the change set, pushes the rolling component
branch and publishes the owned pull request through the shared
tooling/github publication library. A held proposal is left for a human,
and a dry run stops after the local commit.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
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
	// The deadline covers Complete too: its GitHub preflight is a network call.
	ctx, cancel := context.WithTimeout(cmd.Context(), opts.Timeout)
	defer cancel()
	completed, err := validated.Complete(ctx)
	if err != nil {
		return fmt.Errorf("prepare release: %w", err)
	}
	result, err := completed.Run(ctx)
	if result.URL != "" {
		fmt.Fprintf(cmd.OutOrStdout(), "%s\n", result.URL)
	}
	if err != nil {
		return fmt.Errorf("publish release: %w", err)
	}
	reportOutcome(cmd.OutOrStdout(), cmd.ErrOrStderr(), completed.Request.Component, result)
	return nil
}

// reportOutcome prints what a finished release produced: the dry-run stop, a
// held proposal, a retest budget that needs a human, a blocked discovery or
// the healthy no-change result. A published release prints only its pull
// request URL, which runRelease already wrote. Paused goes to stderr so the
// stdout contract stays parseable.
func reportOutcome(stdout, stderr io.Writer, component string, result release.Result) {
	switch {
	case result.DryRun:
		fmt.Fprintf(stdout, "component %s committed locally without publishing\n", component)
	case result.Held:
		fmt.Fprintf(stdout, "component %s is held, leaving it for a human\n", component)
	case result.NeedsAttention:
		fmt.Fprintf(stdout, "component %s needs attention: %s\n", component, result.URL)
	case result.NoChanges && result.Blocked:
		// The Prow step greps for "is blocked:" to post the deferred state to
		// Slack, so the line is a contract.
		fmt.Fprintf(stdout, "component %s is blocked: %s\n", component, result.BlockedDetail())
	case result.NoChanges:
		fmt.Fprintf(stdout, "component %s has no changes\n", component)
	}
	if result.Paused {
		fmt.Fprintf(stderr, "component %s is paused\n", component)
	}
}
