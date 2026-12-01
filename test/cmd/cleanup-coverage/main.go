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

// Command cleanup-coverage fails when a managed E2E slot subscription has no
// expired-resource-group cleanup job in the openshift/release periodic config.
package main

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/Azure/ARO-HCP/test/util/cleanupcoverage"
)

func main() {
	if err := newCommand().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// newCommand builds the cleanup-coverage command.
func newCommand() *cobra.Command {
	raw := cleanupcoverage.DefaultOptions()

	cmd := &cobra.Command{
		Use:           "cleanup-coverage",
		Short:         "Verify every managed E2E slot subscription has an expired-resource cleanup job",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer cancel()

			validated, err := raw.Validate()
			if err != nil {
				return err
			}

			completed, err := validated.Complete(ctx)
			if err != nil {
				return err
			}

			return completed.Run(cmd.OutOrStdout())
		},
	}

	cmd.Flags().StringVar(&raw.SlotsPath, "slots", raw.SlotsPath, "Path to the E2E slot catalog")
	cmd.Flags().StringVar(&raw.ReleaseConfig, "release-config", raw.ReleaseConfig, "Path or URL of the openshift/release periodic cleanup configuration")
	cmd.Flags().DurationVar(&raw.Timeout, "timeout", raw.Timeout, "Timeout for fetching the release configuration")

	return cmd
}
