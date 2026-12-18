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

package cleanpermissions

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/spf13/cobra"

	"github.com/Azure/ARO-Tools/tools/cmdutils"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/kusto/armkusto/v2"
)

type RawOptions struct {
	SubscriptionID string
	Cloud          string
	Execute        bool
	IncludeTypes   []string
	EmailDomain    string
	TenantID       string
	TenantName     string
	Timeout        time.Duration
}

type validatedOptions struct {
	*RawOptions
	cloudOptions *cmdutils.ValidatedOptions
}

type ValidatedOptions struct {
	*validatedOptions
}

type completedOptions struct {
	RawOptions
	clients *armkusto.ClientFactory
	logger  logr.Logger
}

type CompletedOptions struct {
	*completedOptions
}

const (
	ameEmailDomain = "ame.gbl"
	ameTenantID    = "33e01921-4d64-4f8c-a055-5bdaffd5e33d"
	ameTenantName  = "MS Azure Cloud"
)

func DefaultOptions() *RawOptions {
	return &RawOptions{
		Cloud:        string(cmdutils.RolloutCloudPublic),
		IncludeTypes: []string{"User"},
		Timeout:      10 * time.Minute,
	}
}

func BindOptions(opts *RawOptions, cmd *cobra.Command) error {
	flags := cmd.Flags()
	flags.StringVar(&opts.SubscriptionID, "subscription-id", opts.SubscriptionID, "Subscription to sweep (required; never inferred from the current account)")
	flags.StringVar(&opts.Cloud, "cloud", opts.Cloud, "Azure cloud: public, dev, ff, or mc")
	flags.BoolVar(&opts.Execute, "execute", opts.Execute, "Apply removals instead of only reporting matches")
	flags.StringSliceVar(&opts.IncludeTypes, "include-types", opts.IncludeTypes, "Principal types to target: User, Group, App (comma-separated or repeated)")
	flags.StringVar(&opts.EmailDomain, "email-domain", opts.EmailDomain, "Match this email domain; disables the AME preset when supplied")
	flags.StringVar(&opts.TenantID, "tenant-id", opts.TenantID, "Match this tenant ID or FQN suffix; disables the AME preset when supplied")
	flags.StringVar(&opts.TenantName, "tenant-name", opts.TenantName, "Match this tenant display name; disables the AME preset when supplied")
	flags.DurationVar(&opts.Timeout, "timeout", opts.Timeout, "Timeout for the entire sweep, including discovery")
	return nil
}

var (
	tenantIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	domainPattern   = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)+$`)
)

func validSegment(value string) bool {
	return strings.TrimSpace(value) != "" && value != "." && value != ".." && !strings.ContainsAny(value, "/\\?#%*")
}

// Validate checks input without creating credentials or clients.
func (o *RawOptions) Validate() (*ValidatedOptions, error) {
	if !validSegment(o.SubscriptionID) {
		return nil, fmt.Errorf("--subscription-id must be a nonempty subscription ID")
	}
	if o.EmailDomain != "" && !domainPattern.MatchString(o.EmailDomain) {
		return nil, fmt.Errorf("--email-domain must be a domain name without @ or wildcards")
	}
	if o.TenantID != "" && !tenantIDPattern.MatchString(o.TenantID) {
		return nil, fmt.Errorf("--tenant-id must be a UUID")
	}
	if o.TenantName != "" && strings.TrimSpace(o.TenantName) == "" {
		return nil, fmt.Errorf("--tenant-name must not be empty")
	}
	if len(o.IncludeTypes) == 0 {
		return nil, fmt.Errorf("--include-types must include at least one of User, Group, App")
	}
	seen := map[string]bool{}
	for _, principalType := range o.IncludeTypes {
		if !slices.Contains([]string{"User", "Group", "App"}, principalType) || seen[principalType] {
			return nil, fmt.Errorf("invalid or duplicate principal type %q; expected User, Group, App", principalType)
		}
		seen[principalType] = true
	}
	if o.Timeout <= 0 {
		return nil, fmt.Errorf("--timeout must be positive")
	}
	validated, err := (&cmdutils.RawOptions{Cloud: o.Cloud}).Validate()
	if err != nil {
		return nil, err
	}
	emailDomain, tenantID, tenantName := o.EmailDomain, o.TenantID, o.TenantName
	if emailDomain == "" && tenantID == "" && tenantName == "" {
		emailDomain, tenantID, tenantName = ameEmailDomain, ameTenantID, ameTenantName
	}
	return &ValidatedOptions{
		validatedOptions: &validatedOptions{
			RawOptions: &RawOptions{
				SubscriptionID: o.SubscriptionID,
				Cloud:          o.Cloud,
				Execute:        o.Execute,
				IncludeTypes:   slices.Clone(o.IncludeTypes),
				EmailDomain:    emailDomain,
				TenantID:       tenantID,
				TenantName:     tenantName,
				Timeout:        o.Timeout,
			},
			cloudOptions: validated,
		},
	}, nil
}

func (o *CompletedOptions) matches(principalType, email, tenantID, tenantName, fqn string) bool {
	if !slices.Contains(o.IncludeTypes, principalType) {
		return false
	}
	return (o.EmailDomain != "" && strings.HasSuffix(strings.ToLower(email), "@"+strings.ToLower(o.EmailDomain))) ||
		(o.TenantName != "" && strings.EqualFold(tenantName, o.TenantName)) ||
		(o.TenantID != "" && (strings.EqualFold(tenantID, o.TenantID) ||
			strings.HasSuffix(strings.ToLower(fqn), ";"+strings.ToLower(o.TenantID))))
}

// Complete requires a nonzero logger in ctx.
func (o *ValidatedOptions) Complete(ctx context.Context) (*CompletedOptions, error) {
	logger, err := logr.FromContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("get logger: %w", err)
	}
	if logger.GetSink() == nil {
		return nil, fmt.Errorf("logger is required")
	}
	cloudOptions, err := o.cloudOptions.Complete()
	if err != nil {
		return nil, fmt.Errorf("complete cloud options: %w", err)
	}
	credential, err := cmdutils.GetAzureTokenCredentialsForCloud(cloudOptions.Configuration)
	if err != nil {
		return nil, fmt.Errorf("create Azure credential: %w", err)
	}
	clients, err := armkusto.NewClientFactory(o.SubscriptionID, credential, &arm.ClientOptions{
		ClientOptions: azcore.ClientOptions{Cloud: cloudOptions.Configuration},
	})
	if err != nil {
		return nil, fmt.Errorf("create Kusto clients: %w", err)
	}
	return &CompletedOptions{
		completedOptions: &completedOptions{
			RawOptions: *o.RawOptions,
			clients:    clients,
			logger:     logger,
		},
	}, nil
}

func (o *RawOptions) Run(ctx context.Context) error {
	validated, err := o.Validate()
	if err != nil {
		return fmt.Errorf("validation failed: %w", err)
	}
	completed, err := validated.Complete(ctx)
	if err != nil {
		return fmt.Errorf("completion failed: %w", err)
	}
	return completed.execute(ctx)
}
