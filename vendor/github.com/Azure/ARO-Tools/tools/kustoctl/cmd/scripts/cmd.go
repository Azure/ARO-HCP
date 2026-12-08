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

package scripts

import "github.com/spf13/cobra"

func NewScriptsCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "scripts",
		Short: "Manage Kusto ARM script registrations",
	}
	opts := DefaultCleanupOptions()
	cleanup := &cobra.Command{
		Use:   "cleanup",
		Short: "Delete explicitly named ARM script registrations",
		Long:  "Deletes only the named ARM script registrations, without undoing their execution or removing database entities.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return opts.Run(cmd.Context())
		},
	}
	flags := cleanup.Flags()
	flags.StringVar(&opts.SubscriptionID, "subscription-id", "", "Subscription containing the Kusto cluster")
	flags.StringVar(&opts.ResourceGroup, "resource-group", "", "Resource group containing the Kusto cluster")
	flags.StringVar(&opts.ClusterName, "cluster", "", "Kusto cluster name")
	flags.StringVar(&opts.DatabaseName, "database", "", "Kusto database name")
	flags.StringArrayVar(&opts.Scripts, "script", nil, "Exact script registration name to delete (repeatable, required)")
	flags.DurationVar(&opts.Timeout, "timeout", opts.Timeout, "Timeout for the entire cleanup operation")
	flags.BoolVar(&opts.Enabled, "enabled", opts.Enabled, "Enable script cleanup")
	flags.BoolVar(&opts.DryRun, "dry-run", false, "Report planned deletions without accessing Azure")
	cmd.AddCommand(cleanup)
	return cmd
}
