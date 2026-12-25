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

package root

import (
	"github.com/spf13/cobra"

	"github.com/Azure/ARO-HCP/tooling/subscription-management/cmd/ensure"
)

// NewCommand builds the root subscription-management command.
func NewCommand() (*cobra.Command, error) {
	cmd := &cobra.Command{
		Use:           "subscription-management",
		Short:         "Manage the configuration of ARO-HCP-managed Azure subscriptions.",
		SilenceErrors: true,
		SilenceUsage:  true,
		Args:          cobra.NoArgs,
		CompletionOptions: cobra.CompletionOptions{
			HiddenDefaultCmd: true,
		},
	}

	ensureCommand, err := ensure.NewCommand()
	if err != nil {
		return nil, err
	}
	cmd.AddCommand(ensureCommand)
	return cmd, nil
}
