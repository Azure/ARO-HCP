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

	"github.com/spf13/cobra"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/cli"
	dependabotpolicy "github.com/Azure/ARO-HCP/tooling/depctl/internal/dependabot"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/forge/ghapi"
)

// AlertsOptions carries the stale-manifest sweep inputs.
type AlertsOptions struct {
	Repository string
	Token      string
	Ref        string
	Apply      bool
	Out        io.Writer
}

// DismissStaleOptions returns the dismissal options with the default branch.
func DismissStaleOptions() AlertsOptions {
	return AlertsOptions{Ref: "main", Out: io.Discard}
}

// DismissStalePrepare validates the sweep inputs before any request is made.
func DismissStalePrepare(options *AlertsOptions, cmd *cobra.Command) error {
	if options.Repository == "" {
		return errors.New("repository is required")
	}
	if options.Token == "" {
		options.Token = tokenFromEnvironment()
	}
	if options.Token == "" {
		return errors.New("a GitHub token is required in GH_TOKEN or GITHUB_TOKEN")
	}
	if options.Ref == "" {
		return errors.New("ref is required")
	}
	options.Out = cmd.OutOrStdout()
	return nil
}

// DismissStale runs the sweep and prints the affected alert numbers.
func DismissStale(ctx context.Context, options AlertsOptions) error {
	forge, err := ghapi.NewAlerts(options.Repository, options.Token)
	if err != nil {
		return err
	}
	stale, err := dependabotpolicy.DismissStaleManifestAlerts(ctx, forge, options.Ref, options.Apply)
	for _, number := range stale {
		mode := "would dismiss"
		if options.Apply {
			mode = "dismissed"
		}
		if _, err := fmt.Fprintf(options.Out, "%s alert %d\n", mode, number); err != nil {
			return err
		}
	}
	if err != nil {
		return err
	}
	if len(stale) == 0 {
		_, err := fmt.Fprintln(options.Out, "no alert has a missing manifest")
		return err
	}
	return nil
}

// tokenFromEnvironment returns the first GitHub token the workflow exports.
func tokenFromEnvironment() string {
	for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
		if token := os.Getenv(name); token != "" {
			return token
		}
	}
	return ""
}

// newAlertsCommand builds the `dependabot alerts` subcommands.
func newAlertsCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "alerts",
		Short: "Manage Dependabot alerts",
		Args:  cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
	command.AddCommand(newDismissStaleCommand())
	return command
}

// newDismissStaleCommand builds the stale-manifest dismissal sweep.
func newDismissStaleCommand() *cobra.Command {
	options := DismissStaleOptions()
	command := &cobra.Command{
		Use:   "dismiss-stale",
		Short: "Dismiss open alerts whose manifest left the branch",
		Args:  cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := DismissStalePrepare(&options, cmd); err != nil {
				return err
			}
			return DismissStale(cmd.Context(), options)
		},
	}
	command.Flags().StringVar(&options.Repository, "repository", "", "owner/repository to sweep")
	command.Flags().StringVar(&options.Token, "token", "", "GitHub token; defaults to GH_TOKEN or GITHUB_TOKEN")
	command.Flags().StringVar(&options.Ref, "ref", options.Ref, "branch whose manifests are checked")
	command.Flags().BoolVar(&options.Apply, "apply", false, "dismiss the alerts instead of listing them")
	return command
}
