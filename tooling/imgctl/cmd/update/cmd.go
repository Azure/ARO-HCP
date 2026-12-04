// Copyright 2025 Microsoft Corporation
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

// Package update implements the imgctl update command.
package update

import (
	"fmt"

	"github.com/spf13/cobra"
)

// NewCommand builds the command that updates image digests or repositories.
func NewCommand() (*cobra.Command, error) {
	opts := DefaultUpdateOptions()

	cmd := &cobra.Command{
		Use:   "update",
		Short: "Update image tags/digests or repository versions",
		Long: `Update reads the configuration file and updates image references in target
configuration files. One of --tags or --repositories must be specified.

With --tags/-t, it fetches the latest image digests from source registries
and updates target files with new digests.

With --repositories/-r, it checks for next-version repositories on Quay
for components that have repoVersionUpgrade configured, and updates the
repository references in both the image-updater config and target files.

Use --dry-run to see what changes would be made without actually updating files.

Use --verbosity (or -v) to control logging verbosity:
  -v 0 or -v 1: Show only human-friendly summary output (default)
  -v 2 or higher: Show detailed debug information`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runUpdate(cmd, opts)
		},
	}

	if err := BindUpdateOptions(opts, cmd); err != nil {
		return nil, err
	}

	return cmd, nil
}

func runUpdate(cmd *cobra.Command, opts *RawUpdateOptions) error {
	opts.out = cmd.OutOrStdout()
	opts.err = cmd.ErrOrStderr()

	validated, err := opts.Validate(cmd.Context())
	if err != nil {
		return fmt.Errorf("validate update options: %w", err)
	}
	completed, err := validated.Complete(cmd.Context())
	if err != nil {
		return fmt.Errorf("prepare update: %w", err)
	}
	if err := completed.Run(cmd.Context()); err != nil {
		return fmt.Errorf("run update: %w", err)
	}
	return nil
}
