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

package ensure

import "github.com/spf13/cobra"

const longDescription = `Ensure the intended access on the ARO-HCP-managed subscriptions given by --subscriptions.

Per subscription, in this order:

  1. A direct, permanent, unconditioned Owner for each --owner user (the
     fallback when PIM is unavailable). A matching assignment that carries an
     ABAC condition is updated in place to drop the condition.
  2. A direct Reader for each --reader-group.
  3. A PIM-eligible Owner for --group (aro-hcp-owners).

Steps 1 and 2 run first. If either fails or is blocked, the subscription is
skipped before any eligibility change, so a failed run never leaves PIM as the
only way to Owner. A principal that is currently PIM-activated, or holds a
time-bound assignment of the same role, cannot also get a direct Owner (Azure
allows one assignment per principal, role and scope): the subscription is
reported incomplete, its eligibility is left alone even with --renew, and the
run fails. Deactivate the assignment or wait for it to expire, then rerun.

The command is idempotent and never deletes anything, except that --renew makes
PIM replace the group's permanent Owner assignment on the subscription.
--dry-run reports the current state and what would change.

The caller needs Owner (or User Access Administrator) on each subscription, and
must be logged in with the Azure CLI (az login).`

// NewCommand builds the ensure command.
func NewCommand() (*cobra.Command, error) {
	opts := DefaultOptions()
	cmd := &cobra.Command{
		Use:   "ensure",
		Short: "Ensure direct Owner/Reader access and PIM-eligible Owner on subscriptions.",
		Long:  longDescription,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			validated, err := opts.Validate()
			if err != nil {
				return err
			}
			completed, err := validated.Complete(cmd.Context())
			if err != nil {
				return err
			}
			return completed.Run(cmd.Context())
		},
	}
	BindOptions(opts, cmd)
	return cmd, nil
}
