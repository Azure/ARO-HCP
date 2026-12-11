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

package controller

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/leaderelection/resourcelock"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"

	ocmsdk "github.com/openshift-online/ocm-sdk-go"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosclient"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosratelimit"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/fleetcosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/kubeappliercosmosstorage"
	"github.com/Azure/ARO-HCP/fleet/pkg/compute"
	"github.com/Azure/ARO-HCP/fleet/pkg/manager"
	"github.com/Azure/ARO-HCP/internal/azsdk"
	"github.com/Azure/ARO-HCP/internal/ocm"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	defaultHealthzListenAddress = ":8080"
	defaultMetricsListenAddress = ":8081"
	defaultLeaderElectionID     = "fleet-controller"
)

type RawControllerOptions struct {
	CosmosURL  string
	CosmosName string

	ClustersServiceURL         string
	ClustersServiceTLSInsecure bool

	CloudEnvironment string
	Region           string

	KubeNamespace        string
	LeaderElectionID     string
	HealthzListenAddress string
	MetricsListenAddress string

	AMWWorkspaceResourceIDs []string
	AMWScalingPollInterval  time.Duration

	AlertSupPollInterval    time.Duration
	AlertSupRetireAfter     time.Duration
	AlertSupScopeAMWs       []string
	AlertSupPromRuleGroupRG string
	AlertSupAprRG           string

	NodePoolProfile string

	AzureRegionAvailabilityZoneCount int
}

func DefaultControllerOptions() *RawControllerOptions {
	return &RawControllerOptions{
		HealthzListenAddress:   defaultHealthzListenAddress,
		MetricsListenAddress:   defaultMetricsListenAddress,
		LeaderElectionID:       defaultLeaderElectionID,
		AMWScalingPollInterval: 30 * time.Minute,
		AlertSupPollInterval:   30 * time.Second,
		AlertSupRetireAfter:    2 * time.Hour,
	}
}

func BindControllerOptions(opts *RawControllerOptions, cmd *cobra.Command) error {
	cmd.Flags().StringVar(&opts.CosmosURL, "cosmos-url", opts.CosmosURL, "CosmosDB endpoint URL")
	cmd.Flags().StringVar(&opts.CosmosName, "cosmos-name", opts.CosmosName, "CosmosDB database name")
	cmd.Flags().StringVar(&opts.CloudEnvironment, "cloud-environment", opts.CloudEnvironment, "Azure cloud environment (AzurePublicCloud, AzureChinaCloud, AzureUSGovernmentCloud)")
	cmd.Flags().StringVar(&opts.Region, "region", opts.Region, "Azure region")
	cmd.Flags().StringVar(&opts.ClustersServiceURL, "clusters-service-url", opts.ClustersServiceURL, "URL of the ClustersService API")
	cmd.Flags().BoolVar(&opts.ClustersServiceTLSInsecure, "clusters-service-tls-insecure", opts.ClustersServiceTLSInsecure, "skip TLS verification for ClustersService")
	cmd.Flags().StringVar(&opts.KubeNamespace, "kube-namespace", opts.KubeNamespace, "Kubernetes namespace for leader election lease")
	cmd.Flags().StringVar(&opts.LeaderElectionID, "leader-election-id", opts.LeaderElectionID, "name of the leader election lease")
	cmd.Flags().StringVar(&opts.HealthzListenAddress, "healthz-listen-address", opts.HealthzListenAddress, "listen address for healthz server")
	cmd.Flags().StringVar(&opts.MetricsListenAddress, "metrics-listen-address", opts.MetricsListenAddress, "listen address for metrics server")
	cmd.Flags().StringArrayVar(&opts.AMWWorkspaceResourceIDs, "amw-workspace-resource-id", opts.AMWWorkspaceResourceIDs, "Azure Monitor Workspace resource ID to manage ingestion limits for. Can be specified multiple times.")
	cmd.Flags().DurationVar(&opts.AMWScalingPollInterval, "amw-scaling-poll-interval", opts.AMWScalingPollInterval, "Interval at which the AMW ingestion limits scaling controller checks utilization and scales limits.")
	cmd.Flags().DurationVar(&opts.AlertSupPollInterval, "alert-suppression-poll-interval", opts.AlertSupPollInterval, "Interval at which the alert suppression controller reconciles desired state into alert suppression rules.")
	cmd.Flags().DurationVar(&opts.AlertSupRetireAfter, "alert-suppression-retire-after", opts.AlertSupRetireAfter, "How long an alert rule must be missing upstream before the alert suppression controller retires its catalog entry and the suppression declared on it.")
	cmd.Flags().StringArrayVar(&opts.AlertSupScopeAMWs, "alert-suppression-scope", opts.AlertSupScopeAMWs, "Alert suppression scope mapping '<scope>=<azure monitor workspace resource ID>' (e.g. hcps=/subscriptions/.../microsoft.monitor/accounts/hcps-eastus). Can be specified multiple times; at least one is required to enable the controller.")
	cmd.Flags().StringVar(&opts.AlertSupPromRuleGroupRG, "alert-suppression-rule-groups-resource-group", opts.AlertSupPromRuleGroupRG, "Regional resource group hosting the Prometheus rule groups (the alert rule catalog source); the controller only reads from it.")
	cmd.Flags().StringVar(&opts.AlertSupAprRG, "alert-suppression-apr-resource-group", opts.AlertSupAprRG, "Dedicated resource group where the controller renders alert processing rules (suppression actual state).")
	cmd.Flags().StringVar(&opts.NodePoolProfile, "nodepool-profile", opts.NodePoolProfile, "Shadow-only node pool tier profile (ci, development, integration, production); empty disables reporting. Never mutates pools.")
	cmd.Flags().IntVar(&opts.AzureRegionAvailabilityZoneCount, "azure-region-availability-zone-count", opts.AzureRegionAvailabilityZoneCount, fmt.Sprintf("Number of availability zones the region offers. Node pool planning fails if this is below %d.", compute.RequiredAvailabilityZones))
	for _, flag := range []string{
		"cloud-environment",
		"region",
		"cosmos-url",
		"cosmos-name",
		"clusters-service-url",
		"kube-namespace",
	} {
		if err := cmd.MarkFlagRequired(flag); err != nil {
			return err
		}
	}

	return nil
}

type validatedControllerOptions struct {
	*RawControllerOptions
	cloudConfiguration cloud.Configuration
	nodePoolProfile    *compute.Profile
	nodePoolZones      []string
	alertSupScopes     map[string]string
}

type ValidatedControllerOptions struct {
	*validatedControllerOptions
}

func (o *RawControllerOptions) Validate(ctx context.Context) (*ValidatedControllerOptions, error) {
	if len(o.CosmosURL) == 0 {
		return nil, fmt.Errorf("--cosmos-url is required")
	}
	if len(o.CosmosName) == 0 {
		return nil, fmt.Errorf("--cosmos-name is required")
	}
	if len(o.Region) == 0 {
		return nil, fmt.Errorf("--region is required")
	}
	if len(o.ClustersServiceURL) == 0 {
		return nil, fmt.Errorf("--clusters-service-url is required")
	}
	if len(o.KubeNamespace) == 0 {
		return nil, fmt.Errorf("--kube-namespace is required")
	}
	if len(o.LeaderElectionID) == 0 {
		return nil, fmt.Errorf("--leader-election-id is required")
	}
	cloudConfig, err := azsdk.CloudConfigurationFromName(o.CloudEnvironment)
	if err != nil {
		return nil, fmt.Errorf("--cloud-environment: %w", err)
	}

	for _, id := range o.AMWWorkspaceResourceIDs {
		if _, err := azcorearm.ParseResourceID(id); err != nil {
			return nil, utils.TrackError(fmt.Errorf("--amw-workspace-resource-id %q is not a valid ARM resource ID: %w", id, err))
		}
	}
	if len(o.AMWWorkspaceResourceIDs) > 0 && o.AMWScalingPollInterval <= 0 {
		return nil, utils.TrackError(fmt.Errorf("--amw-scaling-poll-interval must be positive when AMW workspaces are configured"))
	}

	alertSupScopes, err := parseAlertSupScopes(o.AlertSupScopeAMWs)
	if err != nil {
		return nil, err
	}
	if len(alertSupScopes) > 0 || o.AlertSupPromRuleGroupRG != "" || o.AlertSupAprRG != "" {
		if len(alertSupScopes) == 0 {
			return nil, utils.TrackError(fmt.Errorf("--alert-suppression-scope is required when alert suppression is configured"))
		}
		if o.AlertSupPromRuleGroupRG == "" {
			return nil, utils.TrackError(fmt.Errorf("--alert-suppression-rule-groups-resource-group is required when alert suppression is configured"))
		}
		if o.AlertSupAprRG == "" {
			return nil, utils.TrackError(fmt.Errorf("--alert-suppression-apr-resource-group is required when alert suppression is configured"))
		}
		if o.AlertSupPollInterval <= 0 {
			return nil, utils.TrackError(fmt.Errorf("--alert-suppression-poll-interval must be positive when alert suppression is configured"))
		}
		if o.AlertSupRetireAfter <= 0 {
			return nil, utils.TrackError(fmt.Errorf("--alert-suppression-retire-after must be positive when alert suppression is configured"))
		}
	}

	var nodePoolProfile *compute.Profile
	var nodePoolZones []string
	if len(o.NodePoolProfile) > 0 {
		nodePoolProfile, nodePoolZones, err = resolveNodePoolProfile(o)
		if err != nil {
			return nil, err
		}
	}

	return &ValidatedControllerOptions{
		validatedControllerOptions: &validatedControllerOptions{
			RawControllerOptions: o,
			cloudConfiguration:   cloudConfig,
			nodePoolProfile:      nodePoolProfile,
			nodePoolZones:        nodePoolZones,
			alertSupScopes:       alertSupScopes,
		},
	}, nil
}

func parseAlertSupScopes(values []string) (map[string]string, error) {
	scopes := make(map[string]string, len(values))
	for _, value := range values {
		scope, amwResourceID, found := strings.Cut(value, "=")
		if !found {
			return nil, utils.TrackError(fmt.Errorf("--alert-suppression-scope %q must be of the form <scope>=<azure monitor workspace resource ID>", value))
		}
		if _, err := fleetapihelpers.ToAlertScopeResourceIDString(scope); err != nil {
			return nil, utils.TrackError(fmt.Errorf("--alert-suppression-scope %q: %w", value, err))
		}
		parsed, err := azcorearm.ParseResourceID(amwResourceID)
		if err != nil {
			return nil, utils.TrackError(fmt.Errorf("--alert-suppression-scope %q: %q is not a valid ARM resource ID: %w", value, amwResourceID, err))
		}
		if !strings.EqualFold(parsed.ResourceType.String(), "microsoft.monitor/accounts") {
			return nil, utils.TrackError(fmt.Errorf("--alert-suppression-scope %q: %q is not an Azure Monitor Workspace resource ID", value, amwResourceID))
		}
		if _, duplicate := scopes[scope]; duplicate {
			return nil, utils.TrackError(fmt.Errorf("--alert-suppression-scope: duplicate scope %q", scope))
		}
		scopes[scope] = parsed.String()
	}
	return scopes, nil
}

type controllerOptions struct {
	kubeApplierDBClients    kubeappliercosmosstorage.KubeApplierDBClients
	fleetDBClient           fleetcosmosstorage.FleetDBClient
	clustersServiceClient   ocm.ClusterServiceClientSpec
	leaderElectionLock      resourcelock.Interface
	region                  string
	healthzListenAddr       string
	metricsListenAddr       string
	amwWorkspaceResourceIDs []string
	amwScalingPollInterval  time.Duration
	azureCredential         azcore.TokenCredential
	azureClientOptions      *policy.ClientOptions
	nodePoolProfile         *compute.Profile
	nodePoolZones           []string
	alertSupPollInterval    time.Duration
	alertSupRetireAfter     time.Duration
	alertSupScopes          map[string]string
	alertSupPromRuleGroupRG string
	alertSupAprRG           string
}

type ControllerOptions struct {
	*controllerOptions
}

func (o *ValidatedControllerOptions) Complete(ctx context.Context) (*ControllerOptions, error) {
	clientOpts := azsdk.NewClientOptions(azsdk.ComponentFleet)
	clientOpts.Cloud = o.cloudConfiguration

	storageOptions := cosmosclient.Options{ClientOptions: clientOpts}
	bucket := cosmosratelimit.NewUnlimitedTokenBucket("fleet")
	fleetDBClient, err := fleetcosmosstorage.NewFleetDBClient(o.CosmosURL, o.CosmosName, storageOptions, bucket)
	if err != nil {
		return nil, err
	}

	clustersServiceClient, err := newClustersServiceClient(o.ClustersServiceURL, o.ClustersServiceTLSInsecure)
	if err != nil {
		return nil, err
	}

	kubeconfig, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to get in-cluster kubeconfig: %w", err)
	}

	hostname, err := os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("failed to get hostname: %w", err)
	}

	leaderElectionLock, err := manager.NewLeaderElectionLock(hostname, kubeconfig, o.KubeNamespace, o.LeaderElectionID)
	if err != nil {
		return nil, err
	}

	azureCredential, err := azidentity.NewDefaultAzureCredential(&azidentity.DefaultAzureCredentialOptions{
		ClientOptions:                clientOpts,
		RequireAzureTokenCredentials: true,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create Azure credential: %w", err)
	}
	azureClientOptions := &policy.ClientOptions{
		Cloud: clientOpts.Cloud,
	}

	kubeApplierDBClients := kubeappliercosmosstorage.NewKubeApplierDBClients(
		o.CosmosURL, o.CosmosName, storageOptions, func(string, int32) (*cosmosratelimit.TokenBucket, error) { return bucket, nil },
		kubeappliercosmosstorage.NewDBBackedManagementClusterLister(fleetDBClient),
	)

	return &ControllerOptions{
		controllerOptions: &controllerOptions{
			kubeApplierDBClients:    kubeApplierDBClients,
			fleetDBClient:           fleetDBClient,
			clustersServiceClient:   clustersServiceClient,
			leaderElectionLock:      leaderElectionLock,
			region:                  o.Region,
			healthzListenAddr:       o.HealthzListenAddress,
			metricsListenAddr:       o.MetricsListenAddress,
			amwWorkspaceResourceIDs: o.AMWWorkspaceResourceIDs,
			amwScalingPollInterval:  o.AMWScalingPollInterval,
			azureCredential:         azureCredential,
			azureClientOptions:      azureClientOptions,
			nodePoolProfile:         o.nodePoolProfile,
			nodePoolZones:           o.nodePoolZones,
			alertSupPollInterval:    o.AlertSupPollInterval,
			alertSupRetireAfter:     o.AlertSupRetireAfter,
			alertSupScopes:          o.alertSupScopes,
			alertSupPromRuleGroupRG: o.AlertSupPromRuleGroupRG,
			alertSupAprRG:           o.AlertSupAprRG,
		},
	}, nil
}

func resolveNodePoolProfile(o *RawControllerOptions) (*compute.Profile, []string, error) {
	profile, ok := compute.LookupProfile(o.NodePoolProfile)
	if !ok {
		return nil, nil, fmt.Errorf("--nodepool-profile %q is not a valid profile (valid: %s)",
			o.NodePoolProfile, strings.Join(compute.ValidProfileNames(), ", "))
	}
	if err := compute.ValidateProfile(profile); err != nil {
		return nil, nil, fmt.Errorf("--nodepool-profile %q is invalid: %w", o.NodePoolProfile, err)
	}
	zones, err := compute.ResolvePlanningZones(o.AzureRegionAvailabilityZoneCount)
	if err != nil {
		return nil, nil, fmt.Errorf("--azure-region-availability-zone-count: %w", err)
	}
	return &profile, zones, nil
}

func (o *ControllerOptions) Run(ctx context.Context) error {
	mgr := &manager.Manager{
		KubeApplierDBClients:    o.kubeApplierDBClients,
		FleetDBClient:           o.fleetDBClient,
		ClustersServiceClient:   o.clustersServiceClient,
		LeaderElectionLock:      o.leaderElectionLock,
		Region:                  o.region,
		HealthzListenAddr:       o.healthzListenAddr,
		MetricsListenAddr:       o.metricsListenAddr,
		AMWWorkspaceResourceIDs: o.amwWorkspaceResourceIDs,
		AMWScalingPollInterval:  o.amwScalingPollInterval,
		AzureCredential:         o.azureCredential,
		AzureClientOptions:      o.azureClientOptions,
		NodePoolProfile:         o.nodePoolProfile,
		NodePoolZones:           o.nodePoolZones,
		AlertSupPollInterval:    o.alertSupPollInterval,
		AlertSupRetireAfter:     o.alertSupRetireAfter,
		AlertSupScopes:          o.alertSupScopes,
		AlertSupPromRuleGroupRG: o.alertSupPromRuleGroupRG,
		AlertSupAprRG:           o.alertSupAprRG,
	}
	return mgr.Run(ctx)
}

func newClustersServiceClient(url string, tlsInsecure bool) (ocm.ClusterServiceClientSpec, error) {
	conn, err := ocmsdk.NewUnauthenticatedConnectionBuilder().
		TransportWrapper(func(r http.RoundTripper) http.RoundTripper {
			return otelhttp.NewTransport(r)
		}).
		URL(url).
		Insecure(tlsInsecure).
		Build()
	if err != nil {
		return nil, fmt.Errorf("failed to create OCM connection: %w", err)
	}
	return ocm.NewClusterServiceClient(conn), nil
}
