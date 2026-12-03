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

package server

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"
	otelaudit "github.com/microsoft/go-otel-audit/audit"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/spf13/cobra"

	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/set"

	"github.com/Azure/azure-kusto-go/kusto"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/alertprocessingrules/armalertprocessingrules"

	sdk "github.com/openshift-online/ocm-sdk-go"

	"github.com/Azure/ARO-HCP/admin/server/server"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/billingcosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosclient"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosmetrics"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosratelimit"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/fleetcosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/kubeappliercosmosstorage"
	"github.com/Azure/ARO-HCP/internal/audit"
	auditclient "github.com/Azure/ARO-HCP/internal/audit/otelaudit"
	"github.com/Azure/ARO-HCP/internal/azsdk"
	"github.com/Azure/ARO-HCP/internal/certificate"
	"github.com/Azure/ARO-HCP/internal/fpa"
	"github.com/Azure/ARO-HCP/internal/ocm"
	"github.com/Azure/ARO-HCP/internal/utils"
	clientset "github.com/Azure/ARO-HCP/sessiongate/pkg/generated/clientset/versioned"
	sessiongatev1alpha1 "github.com/Azure/ARO-HCP/sessiongate/pkg/generated/clientset/versioned/typed/sessiongate/v1alpha1"
	informers "github.com/Azure/ARO-HCP/sessiongate/pkg/generated/informers/externalversions"
	sessiongatelisterv1alpha1 "github.com/Azure/ARO-HCP/sessiongate/pkg/generated/listers/sessiongate/v1alpha1"
)

func DefaultOptions() *RawOptions {
	return &RawOptions{
		Port:                    8443,
		Mode:                    string(server.ModeReadWrite),
		MetricsPort:             8444,
		AuditLogQueueSize:       2048,
		ClustersServiceURL:      os.Getenv("CLUSTERS_SERVICE_URL"),
		CosmosURL:               os.Getenv("COSMOS_URL"),
		CosmosName:              os.Getenv("COSMOS_NAME"),
		KustoEndpoint:           os.Getenv("KUSTO_ENDPOINT"),
		AprSubscriptionID:       os.Getenv("APR_SUBSCRIPTION_ID"),
		AprResourceGroup:        os.Getenv("APR_RESOURCE_GROUP"),
		AprSvcAmwName:           os.Getenv("APR_SVC_AMW_NAME"),
		AprHcpAmwName:           os.Getenv("APR_HCP_AMW_NAME"),
		FpaCertBundlePath:       os.Getenv("FPA_CERT_BUNDLE_PATH"),
		FpaClientID:             os.Getenv("FPA_CLIENT_ID"),
		AuditConnectSocket:      os.Getenv("AUDIT_CONNECT_SOCKET") == "true",
		AuditServiceTreeID:      os.Getenv("AUDIT_SERVICE_TREE_ID"),
		Kubeconfig:              os.Getenv("KUBECONFIG"),
		SessiongateNamespace:    os.Getenv("SESSIONGATE_NAMESPACE"),
		MinSessionTTL:           getEnvDuration("MIN_SESSION_TTL", 10*time.Minute),
		MaxSessionTTL:           getEnvDuration("MAX_SESSION_TTL", 24*time.Hour),
		AllowedBreakglassGroups: []string{"aro-sre-pso", "aro-sre-csa"},
	}
}

// RawOptions holds input values.
type RawOptions struct {
	Mode                    string
	LogVerbosity            int
	Port                    int
	MetricsPort             int
	Location                string
	ClustersServiceURL      string
	CosmosURL               string
	CosmosName              string
	KustoEndpoint           string
	AprSubscriptionID       string
	AprResourceGroup        string
	AprSvcAmwName           string
	AprHcpAmwName           string
	FpaCertBundlePath       string
	FpaClientID             string
	AuditLogQueueSize       int
	AuditConnectSocket      bool
	AuditServiceTreeID      string
	Kubeconfig              string
	SessiongateNamespace    string
	MinSessionTTL           time.Duration
	MaxSessionTTL           time.Duration
	AllowedBreakglassGroups []string
}

func (opts *RawOptions) BindOptions(cmd *cobra.Command) error {
	cmd.Flags().StringVar(&opts.Mode, "mode", opts.Mode, "Admin API mode: readwrite or readonly.")
	cmd.Flags().IntVar(&opts.Port, "port", opts.Port, "Port to serve content on.")
	cmd.Flags().IntVar(&opts.MetricsPort, "metrics-port", opts.MetricsPort, "Port to serve metrics on.")
	cmd.Flags().StringVar(&opts.Location, "location", opts.Location, "Location to serve content on.")
	cmd.Flags().StringVar(&opts.ClustersServiceURL, "clusters-service-url", opts.ClustersServiceURL, "URL of the Clusters Service.")
	cmd.Flags().StringVar(&opts.CosmosURL, "cosmos-url", opts.CosmosURL, "URL of the Cosmos DB.")
	cmd.Flags().StringVar(&opts.CosmosName, "cosmos-name", opts.CosmosName, "Name of the Cosmos DB.")
	cmd.Flags().StringVar(&opts.KustoEndpoint, "kusto-endpoint", opts.KustoEndpoint, "Endpoint of the Kusto cluster.")
	cmd.Flags().StringVar(&opts.AprSubscriptionID, "apr-subscription-id", opts.AprSubscriptionID, "Azure subscription ID hosting the Azure Monitor Workspaces that scope alert processing rules.")
	cmd.Flags().StringVar(&opts.AprResourceGroup, "apr-resource-group", opts.AprResourceGroup, "Azure resource group in which to manage alert processing rules.")
	cmd.Flags().StringVar(&opts.AprSvcAmwName, "apr-svc-amw-name", opts.AprSvcAmwName, "Name of the services Azure Monitor Workspace used as a scope for alert processing rules.")
	cmd.Flags().StringVar(&opts.AprHcpAmwName, "apr-hcp-amw-name", opts.AprHcpAmwName, "Name of the HCP Azure Monitor Workspace used as a scope for alert processing rules.")
	cmd.Flags().StringVar(&opts.FpaClientID, "fpa-client-id", opts.FpaClientID, "Client ID of the FPA application.")
	cmd.Flags().StringVar(&opts.FpaCertBundlePath, "fpa-cert-bundle-path", opts.FpaCertBundlePath, "Path to the FPA certificate bundle.")
	cmd.Flags().IntVar(&opts.AuditLogQueueSize, "audit-log-queue-size", opts.AuditLogQueueSize, "Log queue size for audit logging client.")
	cmd.Flags().BoolVar(&opts.AuditConnectSocket, "audit-connect-socket", opts.AuditConnectSocket, "Connect to mdsd audit socket.")
	cmd.Flags().StringVar(&opts.AuditServiceTreeID, "audit-service-tree-id", opts.AuditServiceTreeID, "Service Tree UUID for audit logging; zero UUID is allowed only when forwarding is disabled")
	cmd.Flags().StringVar(&opts.Kubeconfig, "kubeconfig", opts.Kubeconfig, "Path to kubeconfig file.")
	cmd.Flags().StringVar(&opts.SessiongateNamespace, "sessiongate-namespace", opts.SessiongateNamespace, "Namespace for Sessiongate CRs.")
	cmd.Flags().DurationVar(&opts.MinSessionTTL, "min-session-ttl", opts.MinSessionTTL, "Minimum breakglass session TTL.")
	cmd.Flags().DurationVar(&opts.MaxSessionTTL, "max-session-ttl", opts.MaxSessionTTL, "Maximum breakglass session TTL.")
	cmd.Flags().StringSliceVar(&opts.AllowedBreakglassGroups, "allowed-breakglass-groups", opts.AllowedBreakglassGroups, "Allowed breakglass groups.")
	return nil
}

// alertProcessingRuleAMWResourceIDs builds the fully-qualified Azure Monitor
// Workspace resource IDs that scope alert processing rules from the subscription,
// regional resource group, and workspace names. Each ID is round-tripped through
// azcorearm so it is validated and emitted in canonical ARM form, keeping it
// byte-for-byte comparable with the scopes clients supply on PUT.
func alertProcessingRuleAMWResourceIDs(subscriptionID, resourceGroup string, workspaceNames ...string) ([]string, error) {
	ids := make([]string, 0, len(workspaceNames))
	for _, name := range workspaceNames {
		raw := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Monitor/accounts/%s",
			subscriptionID, resourceGroup, name)
		parsed, err := azcorearm.ParseResourceID(raw)
		if err != nil {
			return nil, utils.TrackError(fmt.Errorf("failed to build AMW resource ID for workspace %q: %w", name, err))
		}
		ids = append(ids, parsed.String())
	}
	return ids, nil
}

func getEnvDuration(key string, defaultDuration time.Duration) time.Duration {
	if value := os.Getenv(key); value != "" {
		if duration, err := time.ParseDuration(value); err == nil {
			return duration
		}
	}
	return defaultDuration
}

// validatedOptions is a private wrapper that enforces a call of Validate() before Complete() can be invoked.
type validatedOptions struct {
	*RawOptions
	AuditServiceTreeID uuid.UUID
}

type ValidatedOptions struct {
	// Embed a private pointer that cannot be instantiated outside of this package.
	*validatedOptions
}

// completedOptions is a private wrapper that enforces a call of Complete() before config generation can be invoked.
type completedOptions struct {
	Mode                    server.Mode
	QueryDatabaseClient     *azcosmos.DatabaseClient
	Port                    int
	MetricsPort             int
	Location                string
	ResourcesDBClient       corecosmosstorage.ResourcesDBClient
	BillingDBClient         billingcosmosstorage.BillingDBClient
	FleetDBClient           fleetcosmosstorage.FleetDBClient
	ClusterServiceClient    ocm.ClusterServiceClientSpec
	KustoClient             *kusto.Client
	FpaCredentialRetriever  fpa.FirstPartyApplicationTokenCredentialRetriever
	AuditClient             audit.Client
	SessionClient           sessiongatev1alpha1.SessionInterface
	SessionLister           sessiongatelisterv1alpha1.SessionNamespaceLister
	MinSessionTTL           time.Duration
	MaxSessionTTL           time.Duration
	AllowedBreakglassGroups set.Set[string]
	Registry                *prometheus.Registry
	KubeApplierDBClients    kubeappliercosmosstorage.KubeApplierDBClients

	AprClient         *armalertprocessingrules.Client
	AprResourceGroup  string
	AprAmwResourceIDs []string
}

type Options struct {
	// Embed a private pointer that cannot be instantiated outside of this package.
	*completedOptions
}

func (o *RawOptions) Validate() (*ValidatedOptions, error) {
	mode := server.Mode(o.Mode)
	if err := mode.Validate(); err != nil {
		return nil, err
	}
	if o.Location == "" {
		return nil, fmt.Errorf("location is required")
	}

	if o.CosmosURL == "" {
		return nil, fmt.Errorf("cosmos-url is required")
	}
	if o.CosmosName == "" {
		return nil, fmt.Errorf("cosmos-name is required")
	}
	if mode == server.ModeReadWrite {
		if o.ClustersServiceURL == "" {
			return nil, fmt.Errorf("clusters-service-url is required")
		}
		if o.SessiongateNamespace == "" {
			return nil, fmt.Errorf("sessiongate-namespace is required")
		}
		if o.MinSessionTTL < 1*time.Minute {
			return nil, fmt.Errorf("min-session-ttl must be at least 1 minute")
		}
		if o.MaxSessionTTL < o.MinSessionTTL {
			return nil, fmt.Errorf("max-session-ttl must be greater than min-session-ttl")
		}
		if o.AprSubscriptionID != "" {
			if o.AprResourceGroup == "" {
				return nil, fmt.Errorf("apr-resource-group is required when alert processing rules are configured")
			}
			if o.AprSvcAmwName == "" {
				return nil, fmt.Errorf("apr-svc-amw-name is required when alert processing rules are configured")
			}
			if o.AprHcpAmwName == "" {
				return nil, fmt.Errorf("apr-hcp-amw-name is required when alert processing rules are configured")
			}
			if _, err := alertProcessingRuleAMWResourceIDs(o.AprSubscriptionID, o.AprResourceGroup, o.AprSvcAmwName, o.AprHcpAmwName); err != nil {
				return nil, err
			}
		}
	}

	serviceTreeID, err := uuid.Parse(o.AuditServiceTreeID)
	if err != nil {
		return nil, fmt.Errorf("audit-service-tree-id must be a UUID: %w", err)
	}
	if o.AuditConnectSocket && serviceTreeID == uuid.Nil {
		return nil, fmt.Errorf("audit-service-tree-id must be nonzero when audit forwarding is enabled")
	}
	return &ValidatedOptions{
		validatedOptions: &validatedOptions{
			RawOptions:         o,
			AuditServiceTreeID: serviceTreeID,
		},
	}, nil
}

func (o *ValidatedOptions) Complete(ctx context.Context) (*Options, error) {
	registry := prometheus.NewRegistry()
	registry.MustRegister(collectors.NewGoCollector())
	registry.MustRegister(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	if err := cosmosmetrics.RegisterMetrics(registry); err != nil {
		return nil, fmt.Errorf("failed to register Cosmos DB metrics: %w", err)
	}

	if err := cosmosratelimit.RegisterMetrics(registry); err != nil {
		return nil, fmt.Errorf("failed to register Cosmos DB rate limiter metrics: %w", err)
	}

	if server.Mode(o.Mode) == server.ModeReadOnly {
		clientOpts := azsdk.NewClientOptions(azsdk.ComponentAdmin)
		clientOpts.Cloud = cloud.AzurePublic
		queryClient, err := cosmosclient.NewCosmosDatabaseClient(o.CosmosURL, o.CosmosName,
			cosmosclient.Options{ClientOptions: clientOpts}, cosmosratelimit.NewUnlimitedTokenBucket("admin-readonly"))
		if err != nil {
			return nil, fmt.Errorf("failed to create the query database client: %w", err)
		}
		logger := utils.LoggerFromContext(ctx)
		auditClient, err := auditclient.NewOtelAuditClient(ctx, o.AuditConnectSocket, o.AuditServiceTreeID,
			registry, otelaudit.WithLogger(slog.New(logr.ToSlogHandler(logger))), otelaudit.WithQueueSize(o.AuditLogQueueSize))
		if err != nil {
			return nil, fmt.Errorf("failed to create audit client: %w", err)
		}
		return &Options{completedOptions: &completedOptions{
			Mode: server.ModeReadOnly, Port: o.Port, MetricsPort: o.MetricsPort, Location: o.Location,
			QueryDatabaseClient: queryClient, AuditClient: auditClient, Registry: registry,
		}}, nil
	}

	// Create CS client
	csConnection, err := sdk.NewUnauthenticatedConnectionBuilder().
		URL(o.ClustersServiceURL).
		Insecure(true).
		MetricsSubsystem("adminapi_clusters_service_client").
		MetricsRegisterer(registry).
		Build()
	if err != nil {
		return nil, fmt.Errorf("failed to create Clusters Service client: %w", err)
	}
	csClient := ocm.NewClusterServiceClient(csConnection)

	// Create Cosmos async database and data-plane clients (Resources, Billing; Locks are frontend-only).
	clientOpts := azsdk.NewClientOptions(azsdk.ComponentAdmin)
	// FIXME Cloud should be determined by other means.
	clientOpts.Cloud = cloud.AzurePublic
	storageOptions := cosmosclient.Options{ClientOptions: clientOpts}
	bucket := cosmosratelimit.NewUnlimitedTokenBucket("admin")
	resourcesDBClient, err := corecosmosstorage.NewResourcesDBClient(o.CosmosURL, o.CosmosName, storageOptions, bucket)
	if err != nil {
		return nil, fmt.Errorf("failed to create the resources DB client: %w", err)
	}
	billingDBClient, err := billingcosmosstorage.NewBillingDBClient(o.CosmosURL, o.CosmosName, storageOptions, bucket)
	if err != nil {
		return nil, fmt.Errorf("failed to create the billing database client: %w", err)
	}
	fleetDBClient, err := fleetcosmosstorage.NewFleetDBClient(o.CosmosURL, o.CosmosName, storageOptions, bucket)
	if err != nil {
		return nil, fmt.Errorf("failed to create the fleet database client: %w", err)
	}

	// Create Kusto client
	var kustoClient *kusto.Client
	if o.KustoEndpoint != "" {
		kustoConnectionStringBuilder := kusto.NewConnectionStringBuilder(o.KustoEndpoint).WithDefaultAzureCredential()
		client, err := kusto.New(kustoConnectionStringBuilder)
		if err != nil {
			return nil, fmt.Errorf("failed to create the Kusto client: %w", err)
		}
		kustoClient = client
	}

	// Create FPA TokenCredentials with watching and caching
	certReader, err := certificate.NewWatchingAzureIdentityFileReader(ctx, o.FpaCertBundlePath)
	if err != nil {
		return nil, fmt.Errorf("failed to create certificate reader: %w", err)
	}
	err = certReader.Run(ctx, 30*time.Minute)
	if err != nil {
		return nil, fmt.Errorf("failed to run certificate reader: %w", err)
	}
	fpaCredentialRetriever, err := fpa.NewFirstPartyApplicationTokenCredentialRetriever(o.FpaClientID, certReader, azsdk.NewClientOptions(azsdk.ComponentAdmin))
	if err != nil {
		return nil, fmt.Errorf("failed to create the FPA token credentials: %w", err)
	}

	// Create audit log client.
	logger := utils.LoggerFromContext(ctx)
	slogLogger := slog.New(logr.ToSlogHandler(logger))
	auditClient, err := auditclient.NewOtelAuditClient(
		ctx,
		o.AuditConnectSocket,
		o.AuditServiceTreeID,
		registry,
		otelaudit.WithLogger(slogLogger),
		otelaudit.WithQueueSize(o.AuditLogQueueSize),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create audit client: %w", err)
	}

	// Sessiongate client and informer
	kubeConfig, err := o.buildKubeConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to build kubeconfig: %w", err)
	}
	sessiongateClientset, err := clientset.NewForConfig(kubeConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create sessiongate clientset: %w", err)
	}
	sessiongateInformers := informers.NewSharedInformerFactoryWithOptions(
		sessiongateClientset,
		time.Second*300,
		informers.WithNamespace(o.SessiongateNamespace),
	)
	sessionLister := sessiongateInformers.Sessiongate().V1alpha1().Sessions().Lister().Sessions(o.SessiongateNamespace)
	sessiongateInformers.Start(ctx.Done())
	sessiongateInformers.WaitForCacheSync(ctx.Done())

	sessionClient := sessiongateClientset.SessiongateV1alpha1().Sessions(o.SessiongateNamespace)

	mcLister := kubeappliercosmosstorage.NewDBBackedManagementClusterLister(fleetDBClient)
	kubeApplierDBClients := kubeappliercosmosstorage.NewKubeApplierDBClients(o.CosmosURL, o.CosmosName, storageOptions, func(string, int32) (*cosmosratelimit.TokenBucket, error) { return bucket, nil }, mcLister)

	// Create the alert processing rules client when the feature is configured.
	var alertProcessingRulesClient *armalertprocessingrules.Client
	var aprAmwResourceIDs []string
	if o.AprSubscriptionID != "" {
		aprAmwResourceIDs, err = alertProcessingRuleAMWResourceIDs(o.AprSubscriptionID, o.AprResourceGroup, o.AprSvcAmwName, o.AprHcpAmwName)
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
		alertProcessingRulesClient, err = armalertprocessingrules.NewClient(
			o.AprSubscriptionID,
			azureCredential,
			&azcorearm.ClientOptions{ClientOptions: clientOpts},
		)
		if err != nil {
			return nil, fmt.Errorf("failed to create the alert processing rules client: %w", err)
		}
	}

	return &Options{
		completedOptions: &completedOptions{
			Mode:                    server.ModeReadWrite,
			Port:                    o.Port,
			MetricsPort:             o.MetricsPort,
			Location:                o.Location,
			ResourcesDBClient:       resourcesDBClient,
			BillingDBClient:         billingDBClient,
			FleetDBClient:           fleetDBClient,
			ClusterServiceClient:    csClient,
			KustoClient:             kustoClient,
			FpaCredentialRetriever:  fpaCredentialRetriever,
			AuditClient:             auditClient,
			SessionClient:           sessionClient,
			SessionLister:           sessionLister,
			MinSessionTTL:           o.MinSessionTTL,
			MaxSessionTTL:           o.MaxSessionTTL,
			AllowedBreakglassGroups: set.New[string](o.AllowedBreakglassGroups...),
			Registry:                registry,
			KubeApplierDBClients:    kubeApplierDBClients,
			AprClient:               alertProcessingRulesClient,
			AprResourceGroup:        o.AprResourceGroup,
			AprAmwResourceIDs:       aprAmwResourceIDs,
		},
	}, nil
}

func (o *ValidatedOptions) buildKubeConfig() (*rest.Config, error) {
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	if o.Kubeconfig != "" {
		loadingRules.ExplicitPath = o.Kubeconfig
	}
	kubeConfig := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, &clientcmd.ConfigOverrides{})
	config, err := kubeConfig.ClientConfig()
	if err == nil {
		return config, nil
	}

	config, err = rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to create in-cluster kubeconfig: %w", err)
	}

	return config, nil
}

func (opts *Options) Run(ctx context.Context) error {
	logger := utils.LoggerFromContext(ctx)

	// Create listeners
	listener, err := net.Listen("tcp", net.JoinHostPort("", fmt.Sprintf("%d", opts.Port)))
	if err != nil {
		return fmt.Errorf("failed to create listener: %w", err)
	}

	metricsListener, err := net.Listen("tcp", net.JoinHostPort("", fmt.Sprintf("%d", opts.MetricsPort)))
	if err != nil {
		return fmt.Errorf("failed to create metrics listener: %w", err)
	}

	// Create AdminAPI
	adminAPI := server.NewAdminAPI(
		logger,
		opts.Location,
		listener,
		metricsListener,
		opts.ResourcesDBClient,
		opts.BillingDBClient,
		opts.FleetDBClient,
		opts.ClusterServiceClient,
		opts.KustoClient,
		opts.FpaCredentialRetriever,
		opts.AuditClient,
		opts.SessionClient,
		opts.SessionLister,
		opts.MinSessionTTL,
		opts.MaxSessionTTL,
		opts.AllowedBreakglassGroups,
		opts.Registry,
		opts.Registry,
		opts.KubeApplierDBClients,
		opts.AprClient,
		opts.AprResourceGroup,
		opts.AprAmwResourceIDs,
		opts.Mode,
		opts.QueryDatabaseClient,
	)

	runErrCh := make(chan error, 1)
	go func() {
		defer utilruntime.HandleCrash()
		runErrCh <- adminAPI.Run(ctx)
		logger.Info("admin api exited")
	}()

	<-ctx.Done()
	logger.Info("context closed")

	logger.Info("waiting for run to finish")
	runErr := <-runErrCh
	return runErr
}
