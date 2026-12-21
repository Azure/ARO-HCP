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

package snapshot

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/spf13/cobra"

	"github.com/Azure/azure-kusto-go/azkustodata"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"

	"github.com/Azure/ARO-HCP/tooling/hcpctl/pkg/common"
	"github.com/Azure/ARO-HCP/tooling/hcpctl/pkg/kusto"
	snapshotpkg "github.com/Azure/ARO-HCP/tooling/hcpctl/pkg/snapshot"
)

// RawFromResourceOptions holds the unvalidated CLI options for from-resource.
type RawFromResourceOptions struct {
	Kusto                    string
	Region                   string
	ViaKusto                 string
	ViaRegion                string
	ServiceDatabase          string
	HCPDatabase              string
	MonitoringEventsDatabase string
	ResourceGroup            string
	Subscription             string
	ClusterResourceID        string
	Seed                     string
	StartTime                string
	EndTime                  string
	OutputDir                string
	QueryTimeout             time.Duration
	Concurrency              int
}

func defaultFromResourceOptions() *RawFromResourceOptions {
	return &RawFromResourceOptions{
		ServiceDatabase:          "ServiceLogs",
		HCPDatabase:              "HostedControlPlaneLogs",
		MonitoringEventsDatabase: "MonitoringEvents",
		Seed:                     string(snapshotpkg.SeedModeIdentity),
		QueryTimeout:             5 * time.Minute,
		OutputDir:                fmt.Sprintf("snapshot-%s", time.Now().Format("20060102-150405")),
	}
}

func bindFromResourceOptions(opts *RawFromResourceOptions, cmd *cobra.Command) error {
	cmd.Flags().StringVar(&opts.Kusto, "kusto", opts.Kusto, "Azure Data Explorer cluster name (required)")
	cmd.Flags().StringVar(&opts.Region, "region", opts.Region, "Azure Data Explorer cluster region (required)")
	cmd.Flags().StringVar(&opts.ViaKusto, "via-kusto", opts.ViaKusto, "Route queries through this reachable ADX cluster instead of connecting to --kusto directly; queries still target --kusto via cross-cluster cluster(). The connecting identity needs viewer rights on --kusto, and the standard databases must exist on this cluster.")
	cmd.Flags().StringVar(&opts.ViaRegion, "via-region", opts.ViaRegion, "Region of --via-kusto (defaults to --region)")
	cmd.Flags().StringVar(&opts.ServiceDatabase, "service-database", opts.ServiceDatabase, "Kusto database for service logs")
	cmd.Flags().StringVar(&opts.HCPDatabase, "hcp-database", opts.HCPDatabase, "Kusto database for hosted control plane logs")
	cmd.Flags().StringVar(&opts.MonitoringEventsDatabase, "monitoring-events-database", opts.MonitoringEventsDatabase, "Kusto database for monitoring events (alerts)")
	cmd.Flags().StringVar(&opts.ResourceGroup, "resource-group", opts.ResourceGroup, "Azure resource group name (required unless --cluster-resource-id is given)")
	cmd.Flags().StringVar(&opts.Subscription, "subscription", opts.Subscription, "Azure subscription ID, narrowing the resource-group cluster lookup in identity seed mode")
	cmd.Flags().StringVar(&opts.ClusterResourceID, "cluster-resource-id", opts.ClusterResourceID, "ARM resource ID of the cluster to snapshot, used instead of --resource-group/--subscription")
	cmd.Flags().StringVar(&opts.Seed, "seed", opts.Seed, "How to seed discovery: 'identity' (resolve the cluster directly; works without ARM traffic, omits request-scoped sections) or 'request' (trace the ARM requests in the resource group)")
	cmd.Flags().StringVar(&opts.StartTime, "start-time", opts.StartTime, "Query start time in RFC3339 format (required)")
	cmd.Flags().StringVar(&opts.EndTime, "end-time", opts.EndTime, "Query end time in RFC3339 format (required)")
	cmd.Flags().StringVar(&opts.OutputDir, "output-dir", opts.OutputDir, "Directory to write snapshot output")
	cmd.Flags().DurationVar(&opts.QueryTimeout, "query-timeout", opts.QueryTimeout, "Timeout for individual Kusto queries")
	cmd.Flags().IntVar(&opts.Concurrency, "concurrency", opts.Concurrency, "Maximum number of concurrent Kusto queries (0 = 4*NumCPU)")

	// --resource-group is not marked required: --cluster-resource-id supplies it
	// instead. validate() enforces that exactly one of the two is given.
	for _, flag := range []string{"kusto", "region", "start-time", "end-time"} {
		if err := cmd.MarkFlagRequired(flag); err != nil {
			return fmt.Errorf("failed to mark %s as required: %w", flag, err)
		}
	}
	cmd.MarkFlagsMutuallyExclusive("cluster-resource-id", "resource-group")
	cmd.MarkFlagsMutuallyExclusive("cluster-resource-id", "subscription")
	return nil
}

type validatedFromResourceOptions struct {
	kustoEndpoint            *url.URL
	connectEndpoint          *url.URL
	serviceDatabase          string
	hcpDatabase              string
	monitoringEventsDatabase string
	resourceGroup            string
	subscription             string
	clusterResourceID        string
	seedMode                 snapshotpkg.SeedMode
	startTime                time.Time
	endTime                  time.Time
	outputDir                string
	queryTimeout             time.Duration
	concurrency              int
}

// Seed values are interpolated into KQL rather than bound as query parameters,
// so they are constrained to the character sets Azure and ADX allow before they
// reach a query template.
var (
	guidPattern          = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	resourceGroupPattern = regexp.MustCompile(`^[\p{L}\p{Nd}._()-]{1,90}$`)
	resourceIDPattern    = regexp.MustCompile(`^[\p{L}\p{Nd}._()\-/]+$`)
	databaseNamePattern  = regexp.MustCompile(`^[\p{L}\p{Nd} ._-]+$`)
)

// validateResourceGroup checks the Azure resource group naming rules. sourceFlag
// names the flag the value came from, since it may have been parsed out of
// --cluster-resource-id rather than given as --resource-group.
func validateResourceGroup(name, sourceFlag string) error {
	if !resourceGroupPattern.MatchString(name) || strings.HasSuffix(name, ".") {
		return fmt.Errorf("invalid resource group %q from %s: must be 1-90 characters of letters, digits, '.', '_', '(', ')' or '-', and must not end with a period", name, sourceFlag)
	}
	return nil
}

func (o *RawFromResourceOptions) validate() (*validatedFromResourceOptions, error) {
	kustoEndpoint, err := kusto.KustoEndpoint(o.Kusto, o.Region)
	if err != nil {
		return nil, err
	}

	// connectEndpoint is where the Kusto client actually connects. By default it
	// is the query target (--kusto), but --via-kusto lets callers route through a
	// reachable cluster while queries still target --kusto via cross-cluster
	// cluster() references in the query templates.
	connectEndpoint := kustoEndpoint
	if o.ViaKusto != "" {
		viaRegion := o.ViaRegion
		if viaRegion == "" {
			viaRegion = o.Region
		}
		connectEndpoint, err = kusto.KustoEndpoint(o.ViaKusto, viaRegion)
		if err != nil {
			return nil, err
		}
	} else if o.ViaRegion != "" {
		return nil, fmt.Errorf("--via-region requires --via-kusto")
	}

	startTime, err := time.Parse(time.RFC3339, o.StartTime)
	if err != nil {
		return nil, fmt.Errorf("invalid --start-time %q: must be RFC3339 format: %w", o.StartTime, err)
	}
	endTime, err := time.Parse(time.RFC3339, o.EndTime)
	if err != nil {
		return nil, fmt.Errorf("invalid --end-time %q: must be RFC3339 format: %w", o.EndTime, err)
	}
	if !startTime.Before(endTime) {
		return nil, fmt.Errorf("--start-time must be before --end-time")
	}

	seedMode := snapshotpkg.SeedMode(o.Seed)
	switch seedMode {
	case snapshotpkg.SeedModeIdentity, snapshotpkg.SeedModeRequest:
	default:
		return nil, fmt.Errorf("invalid --seed %q: must be %q or %q", o.Seed, snapshotpkg.SeedModeIdentity, snapshotpkg.SeedModeRequest)
	}

	// The cluster can be named directly, or located by resource group (optionally
	// narrowed by subscription). An explicit cluster id carries both, so the two
	// forms are mutually exclusive.
	resourceGroup := o.ResourceGroup
	resourceGroupSource := "--resource-group"
	subscription := strings.ToLower(o.Subscription)
	clusterResourceID := strings.ToLower(o.ClusterResourceID)

	switch {
	case clusterResourceID != "":
		if !resourceIDPattern.MatchString(clusterResourceID) {
			return nil, fmt.Errorf("invalid --cluster-resource-id %q: contains characters that are not valid in an ARM resource ID", o.ClusterResourceID)
		}
		parsed, err := common.ValidateAzureResourceID(clusterResourceID)
		if err != nil {
			return nil, fmt.Errorf("invalid --cluster-resource-id %q: %w", o.ClusterResourceID, err)
		}
		if parsed.ResourceGroupName == "" {
			return nil, fmt.Errorf("invalid --cluster-resource-id %q: must name a cluster inside a resource group", o.ClusterResourceID)
		}
		resourceGroup = parsed.ResourceGroupName
		clusterResourceID = strings.ToLower(parsed.String())
		resourceGroupSource = "--cluster-resource-id"
		subscription = strings.ToLower(parsed.SubscriptionID)
	case resourceGroup == "":
		return nil, fmt.Errorf("one of --resource-group or --cluster-resource-id is required")
	case subscription != "" && !guidPattern.MatchString(subscription):
		return nil, fmt.Errorf("invalid --subscription %q: must be a GUID", o.Subscription)
	}

	if err := validateResourceGroup(resourceGroup, resourceGroupSource); err != nil {
		return nil, err
	}

	for flag, database := range map[string]string{
		"--service-database":           o.ServiceDatabase,
		"--hcp-database":               o.HCPDatabase,
		"--monitoring-events-database": o.MonitoringEventsDatabase,
	} {
		if !databaseNamePattern.MatchString(database) {
			return nil, fmt.Errorf("invalid %s %q: must be a valid Kusto database name", flag, database)
		}
	}

	if o.Concurrency < 0 {
		return nil, fmt.Errorf("invalid --concurrency %d: must not be negative (0 selects the default)", o.Concurrency)
	}

	return &validatedFromResourceOptions{
		kustoEndpoint:            kustoEndpoint,
		connectEndpoint:          connectEndpoint,
		serviceDatabase:          o.ServiceDatabase,
		hcpDatabase:              o.HCPDatabase,
		monitoringEventsDatabase: o.MonitoringEventsDatabase,
		resourceGroup:            resourceGroup,
		subscription:             subscription,
		clusterResourceID:        clusterResourceID,
		seedMode:                 seedMode,
		startTime:                startTime,
		endTime:                  endTime,
		outputDir:                o.OutputDir,
		queryTimeout:             o.QueryTimeout,
		concurrency:              o.Concurrency,
	}, nil
}

type completedFromResourceOptions struct {
	*validatedFromResourceOptions
	kustoClient *azkustodata.Client
}

func (o *validatedFromResourceOptions) complete() (*completedFromResourceOptions, error) {
	cred, err := azidentity.NewDefaultAzureCredential(&azidentity.DefaultAzureCredentialOptions{
		AdditionallyAllowedTenants:   []string{"*"},
		RequireAzureTokenCredentials: true,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create Azure credential: %w", err)
	}
	kcsb := azkustodata.NewConnectionStringBuilder(o.connectEndpoint.String())
	kcsb = kcsb.WithTokenCredential(cred)
	client, err := azkustodata.New(kcsb)
	if err != nil {
		return nil, fmt.Errorf("failed to create Kusto client: %w", err)
	}
	return &completedFromResourceOptions{
		validatedFromResourceOptions: o,
		kustoClient:                  client,
	}, nil
}

func (o *completedFromResourceOptions) run(ctx context.Context) error {
	logger := logr.FromContextOrDiscard(ctx)
	defer func() {
		if err := o.kustoClient.Close(); err != nil {
			logger.Error(err, "Failed to close Kusto client")
		}
	}()

	gatherer := snapshotpkg.NewGatherer(o.kustoClient)
	input := snapshotpkg.GatherInput{
		ClusterURI:               o.kustoEndpoint.String(),
		ServiceDatabase:          o.serviceDatabase,
		HCPDatabase:              o.hcpDatabase,
		MonitoringEventsDatabase: o.monitoringEventsDatabase,
		ResourceGroup:            o.resourceGroup,
		SeedMode:                 o.seedMode,
		SeedClusterResourceID:    o.clusterResourceID,
		SeedSubscriptionID:       o.subscription,
		TimeWindow: snapshotpkg.TimeWindow{
			Start: o.startTime,
			End:   o.endTime,
		},
		QueryTimeout: o.queryTimeout,
		Concurrency:  o.concurrency,
	}

	manifest, _, err := gatherer.Gather(ctx, input, o.outputDir)
	if err != nil {
		return err
	}

	logger.Info("Snapshot complete",
		"outputDir", o.outputDir,
		"phases", len(manifest.Phases),
	)

	return nil
}

func newFromResourceCommand() (*cobra.Command, error) {
	opts := defaultFromResourceOptions()
	cmd := &cobra.Command{
		Use:   "from-resource",
		Short: "Gather a diagnostic snapshot starting from a cluster or resource group and time window",
		Long: `Gather a structured diagnostic snapshot for a single HCP cluster.

Name the cluster either with --cluster-resource-id, or with --resource-group
(optionally narrowed by --subscription, which is only needed when the same
resource group name exists in more than one subscription).

--seed selects how discovery is bootstrapped:

  identity (default)  Resolve the cluster from Cosmos resource snapshots and
                      gather its state directly. This works for an idle cluster
                      that saw no ARM control-plane traffic in the window, but
                      the snapshot is not request-anchored, so the frontend
                      request list and the per-request traces are omitted.

  request             Query all ARM requests in the resource group during the
                      window and trace each mutating request through the full
                      system stack. Produces the request-scoped sections, but
                      returns nothing for a cluster with no ARM traffic in the
                      window.`,
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			validated, err := opts.validate()
			if err != nil {
				return err
			}
			completed, err := validated.complete()
			if err != nil {
				return err
			}
			return completed.run(cmd.Context())
		},
	}
	if err := bindFromResourceOptions(opts, cmd); err != nil {
		return nil, err
	}
	return cmd, nil
}
