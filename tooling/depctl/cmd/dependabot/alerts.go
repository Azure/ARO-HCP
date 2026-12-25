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
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
)

// Binds the stale-manifest sweep flags before validation.
type rawDismissStaleOptions struct {
	repository string
	token      string
	ref        string
	apply      bool
}

// Holds inputs that passed validation without accessing credentials.
type validatedDismissStaleOptions struct{ rawDismissStaleOptions }

// Holds the alert client and inputs needed to execute the sweep.
type dismissStaleOptions struct {
	client *ghapi.Alerts
	ref    string
	apply  bool
	out    io.Writer
}

// Validate checks repository and ref inputs before resolving authentication.
func (o rawDismissStaleOptions) Validate() (*validatedDismissStaleOptions, error) {
	if o.repository == "" {
		return nil, errors.New("repository is required")
	}
	if err := policy.ValidateRepository(o.repository); err != nil {
		return nil, fmt.Errorf("validate alert repository: %w", err)
	}
	if o.ref == "" {
		return nil, errors.New("ref is required")
	}
	return &validatedDismissStaleOptions{o}, nil
}

// Complete resolves the GitHub credentials and constructs the alert client.
func (o *validatedDismissStaleOptions) Complete(out io.Writer) (*dismissStaleOptions, error) {
	token := o.token
	if token == "" {
		token = tokenFromEnvironment()
	}
	if token == "" {
		return nil, errors.New("a GitHub token is required in GH_TOKEN or GITHUB_TOKEN")
	}
	client, err := ghapi.NewAlerts(o.repository, token)
	if err != nil {
		return nil, fmt.Errorf("create Dependabot alert client: %w", err)
	}
	return &dismissStaleOptions{client: client, ref: o.ref, apply: o.apply, out: out}, nil
}

// Run performs the sweep and prints the affected alert numbers.
func (o *dismissStaleOptions) Run(ctx context.Context) error {
	stale, err := dependabotpolicy.DismissStaleManifestAlerts(ctx, o.client, o.ref, o.apply)
	mode := "would dismiss"
	if o.apply {
		mode = "dismissed"
	}
	for _, number := range stale {
		if _, err := fmt.Fprintf(o.out, "%s alert %d\n", mode, number); err != nil {
			return fmt.Errorf("write stale alert result: %w", err)
		}
	}
	if err != nil {
		return fmt.Errorf("sweep stale Dependabot alerts: %w", err)
	}
	if len(stale) == 0 {
		if _, err := fmt.Fprintln(o.out, "no alert has a missing manifest"); err != nil {
			return fmt.Errorf("write stale alert result: %w", err)
		}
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
	var options rawDismissStaleOptions
	command := &cobra.Command{
		Use:   "dismiss-stale",
		Short: "Dismiss open alerts whose manifest left the branch",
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
	command.Flags().StringVar(&options.repository, "repository", "", "owner/repository to sweep")
	command.Flags().StringVar(&options.token, "token", "", "GitHub token; defaults to GH_TOKEN or GITHUB_TOKEN")
	command.Flags().StringVar(&options.ref, "ref", "main", "branch whose manifests are checked")
	command.Flags().BoolVar(&options.apply, "apply", false, "dismiss the alerts instead of listing them")
	return command
}
