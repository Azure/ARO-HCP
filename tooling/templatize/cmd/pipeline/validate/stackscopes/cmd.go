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

package stackscopes

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

func NewCommand() (*cobra.Command, error) {
	opts := DefaultStackScopeOptions()
	cmd := &cobra.Command{
		Use:   "stack-scopes",
		Short: "Fail when more than one region or stamp of an environment would deploy the same ARMStack step into the same scope.",
		Long: "For every ARMStack step, render the subscription and resource group for every region and stamp the step executes in, " +
			"honoring executionConstraints, and fail if two executions of the same cloud and environment land in the same resource group. " +
			"Each execution deploys its own deployment stack, so such executions would manage the same resources and, on different commits, delete and recreate each other's resources.",
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := runStackScopes(cmd.Context(), opts); err != nil {
				lines := strings.Split(err.Error(), "\n")
				if len(lines) == 1 {
					return err
				}
				for _, line := range lines[1:] {
					fmt.Println(strings.TrimSpace(line))
				}
				return &summaryError{summary: lines[0], err: err}
			}
			return nil
		},
	}
	if err := BindStackScopeOptions(opts, cmd); err != nil {
		return nil, err
	}
	return cmd, nil
}

func runStackScopes(ctx context.Context, opts *RawStackScopeOptions) error {
	validated, err := opts.Validate()
	if err != nil {
		return err
	}
	completed, err := validated.Complete()
	if err != nil {
		return err
	}
	return completed.ValidateStackScopes(ctx)
}

// summaryError prints only the first line of a multi-line error while keeping the full error for errors.Is/As.
type summaryError struct {
	summary string
	err     error
}

func (e *summaryError) Error() string { return e.summary }
func (e *summaryError) Unwrap() error { return e.err }
