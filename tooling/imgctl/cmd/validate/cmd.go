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

// Package validate implements the imgctl validate command.
package validate

import (
	"fmt"

	"github.com/spf13/cobra"
)

// NewCommand returns the command that checks the configuration and its
// bundle partition.
func NewCommand() (*cobra.Command, error) {
	opts := DefaultValidateOptions()

	cmd := &cobra.Command{
		Use:   "validate",
		Short: "Validate the configuration and its bundle partition",
		Long: `Validate reads the configuration file, checks the image entries and
requires every component group to belong to exactly one bundle.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runValidate(cmd, opts)
		},
	}

	if err := BindValidateOptions(opts, cmd); err != nil {
		return nil, err
	}

	return cmd, nil
}

// runValidate executes the validate lifecycle: Validate, Complete, then Run.
func runValidate(cmd *cobra.Command, opts *RawValidateOptions) error {
	validated, err := opts.Validate(cmd.Context())
	if err != nil {
		return fmt.Errorf("validate validate options: %w", err)
	}

	completed, err := validated.Complete(cmd.Context())
	if err != nil {
		return fmt.Errorf("prepare validate: %w", err)
	}

	if err := completed.PrintReport(cmd.OutOrStdout()); err != nil {
		return fmt.Errorf("print validation report: %w", err)
	}
	return nil
}
