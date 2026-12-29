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

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"

	"github.com/Azure/ARO-HCP/tooling/subscription-management/pkg/access"
	"github.com/Azure/ARO-HCP/tooling/subscription-management/pkg/pim"
)

const (
	defaultReason = "ARO-28101: PIM-eligible Owner for aro-hcp-owners"
	// defaultDuration is the maximum of the Expiration_Admin_Eligibility policy.
	defaultDuration = "P365D"

	// ownersGroupID is aro-hcp-owners, the group that gets the PIM-eligible Owner.
	ownersGroupID = "30cac221-bded-4c8f-8746-c2ae1ea4777d"
)

// Default principals, as name=objectID. The Owners are the Service Lifecycle
// principal engineers, whose direct Owner is the fallback when PIM is unavailable.
var (
	defaultOwners = []string{
		"rvazquez=9ff7a250-d897-41ee-982e-dc4ec28c4920",
		"rgarciaa=1daf5200-78ea-454d-84a1-a15f98876f5d",
		"mmazur=772a02e3-1df6-48dd-86ab-dfe98438ab1e",
	}
	defaultReaderGroups = []string{
		"aro-hcp-engineering-App Developer=6b6d3adf-8476-4727-9812-20ffdef2b85c",
	}
)

// RawOptions contains the command flags before validation.
type RawOptions struct {
	Subscriptions string
	Owners        []string
	ReaderGroups  []string
	GroupID       string
	Duration      string
	Reason        string
	Renew         bool
	DryRun        bool
}

// ValidatedOptions contains normalized inputs.
type ValidatedOptions struct {
	subscriptions []Subscription
	grants        []access.Grant
	groupID       string
	duration      string
	reason        string
	renew         bool
	dryRun        bool
}

// Options contains completed runtime dependencies.
type Options struct {
	*ValidatedOptions
	newClients clientFactory
}

// DefaultOptions returns the default options.
func DefaultOptions() *RawOptions {
	return &RawOptions{
		Owners:       defaultOwners,
		ReaderGroups: defaultReaderGroups,
		GroupID:      ownersGroupID,
		Duration:     defaultDuration,
		Reason:       defaultReason,
	}
}

// BindOptions binds command-line flags to raw options.
func BindOptions(opts *RawOptions, cmd *cobra.Command) {
	flags := cmd.Flags()
	flags.StringVar(&opts.Subscriptions, "subscriptions", opts.Subscriptions, "Subscriptions to process as 'id=name,id=name' (required). The caller derives the list from its configuration.")
	flags.StringArrayVar(&opts.Owners, "owner", opts.Owners, "User that gets a direct, permanent Owner, as name=objectID (repeatable; replaces the defaults).")
	flags.StringArrayVar(&opts.ReaderGroups, "reader-group", opts.ReaderGroups, "Group that gets a direct Reader, as name=objectID (repeatable; replaces the defaults).")
	flags.StringVar(&opts.GroupID, "group", opts.GroupID, "Object ID of the group that gets the PIM-eligible Owner.")
	flags.StringVar(&opts.Duration, "duration", opts.Duration, "Eligibility window, an ISO 8601 duration; the policy maximum is P365D.")
	flags.StringVar(&opts.Reason, "reason", opts.Reason, "Justification recorded on the eligibility request.")
	flags.BoolVar(&opts.Renew, "renew", opts.Renew, "Give the group's eligibility a fresh window even if it is already eligible. PIM then removes the group's permanent Owner on that subscription.")
	flags.BoolVar(&opts.DryRun, "dry-run", opts.DryRun, "Report the current state and the changes that would be made, without making any. Exits non-zero when changes are pending.")
}

// Validate checks the flags and resolves the subscription list.
func (o *RawOptions) Validate() (*ValidatedOptions, error) {
	if err := pim.ValidateDuration(o.Duration); err != nil {
		return nil, fmt.Errorf("--duration: %w", err)
	}
	if _, err := uuid.Parse(o.GroupID); err != nil {
		return nil, fmt.Errorf("--group must be an object ID: %w", err)
	}

	var grants []access.Grant
	for _, owner := range o.Owners {
		grant, err := parsePrincipal(owner, "Owner", access.PrincipalUser, access.OwnerRoleID)
		if err != nil {
			return nil, fmt.Errorf("--owner: %w", err)
		}
		grants = append(grants, grant)
	}
	for _, group := range o.ReaderGroups {
		grant, err := parsePrincipal(group, "Reader", access.PrincipalGroup, access.ReaderRoleID)
		if err != nil {
			return nil, fmt.Errorf("--reader-group: %w", err)
		}
		grants = append(grants, grant)
	}
	if len(grants) == 0 {
		return nil, fmt.Errorf("at least one --owner or --reader-group is required: the direct access is what makes the PIM change safe")
	}

	subscriptions, err := parseSubscriptions(o.Subscriptions)
	if err != nil {
		return nil, fmt.Errorf("--subscriptions: %w", err)
	}
	if len(subscriptions) == 0 {
		return nil, fmt.Errorf("--subscriptions is required and lists no subscriptions")
	}

	return &ValidatedOptions{
		subscriptions: subscriptions,
		grants:        grants,
		groupID:       o.GroupID,
		duration:      o.Duration,
		reason:        o.Reason,
		renew:         o.Renew,
		dryRun:        o.DryRun,
	}, nil
}

func parsePrincipal(value, prefix, principalType, roleID string) (access.Grant, error) {
	name, id, ok := strings.Cut(value, "=")
	name, id = strings.TrimSpace(name), strings.TrimSpace(id)
	if !ok || name == "" {
		return access.Grant{}, fmt.Errorf("invalid %q: want name=objectID", value)
	}
	if _, err := uuid.Parse(id); err != nil {
		return access.Grant{}, fmt.Errorf("invalid %q: object ID is not a UUID", value)
	}
	return access.Grant{Label: prefix + ":" + name, PrincipalID: id, PrincipalType: principalType, RoleID: roleID}, nil
}

// Complete creates the Azure clients from the Azure CLI login.
func (o *ValidatedOptions) Complete(_ context.Context) (*Options, error) {
	credential, err := azidentity.NewAzureCLICredential(nil)
	if err != nil {
		return nil, fmt.Errorf("create Azure CLI credential: %w", err)
	}
	return &Options{ValidatedOptions: o, newClients: func(subscriptionID string) (access.Client, pim.Client, error) {
		accessClient, err := access.NewARMClient(subscriptionID, credential, armClientOptions())
		if err != nil {
			return nil, nil, err
		}
		pimClient, err := pim.NewARMClient(credential, armClientOptions())
		if err != nil {
			return nil, nil, err
		}
		return accessClient, pimClient, nil
	}}, nil
}
