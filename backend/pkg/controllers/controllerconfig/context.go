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

package controllerconfig

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"

	utilsclock "k8s.io/utils/clock"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/azureresourcescosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/billingcosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/fleetcosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/kubeappliercosmosstorage"
	"github.com/Azure/ARO-HCP/backend/pkg/azure/cachedreader"
	azureclient "github.com/Azure/ARO-HCP/backend/pkg/azure/client"
	azureconfig "github.com/Azure/ARO-HCP/backend/pkg/azure/config"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/alertepisodes"
	clusterautonode "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/autonode"
	clusterbackups "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/backups"
	internalazure "github.com/Azure/ARO-HCP/internal/azure"
	"github.com/Azure/ARO-HCP/internal/cincinnati"
	"github.com/Azure/ARO-HCP/internal/controllerregistry"
	"github.com/Azure/ARO-HCP/internal/database/informers/azureresourcesinformers"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/informers/fleetinformers"
	unionkubeapplierinformers "github.com/Azure/ARO-HCP/internal/database/unioninformers/kubeapplier"
	"github.com/Azure/ARO-HCP/internal/ocm"
)

type ControllerContext struct {
	AzureLocation string
	// ServiceTenantID is the Azure AD tenant where the ARO-HCP service's First Party
	// Application (FPA) identity is registered. It is the tenantId used both to
	// retrieve the FPA credential that calls the Managed Identities Data Plane, and
	// as the Secrets Store CSI Driver's authentication tenant when delivering TLS
	// certificates from Key Vault onto a management cluster. It is never a customer's
	// tenant, and permissions granted here are not scoped to any individual
	// customer's HostedCluster or subscription.
	ServiceTenantID                   string
	AzureResourcesDBClient            azureresourcescosmosstorage.AzureResourcesDBClient
	BackendIdentityAzureCachedReaders *cachedreader.BackendIdentityAzureCachedReaders
	BackendIdentityAzureClients       *azureclient.BackendIdentityAzureClients
	BackupConfig                      *clusterbackups.BackupConfig
	BillingDBClient                   billingcosmosstorage.BillingDBClient
	CheckAccessV2ClientBuilder        azureclient.CheckAccessV2ClientBuilder
	CloudEnvironment                  *azureconfig.AzureCloudEnvironment
	ClusterScopedIdentitiesConfig     *internalazure.ClusterScopedIdentitiesConfig
	ClustersServiceClient             ocm.ClusterServiceClientSpec
	VersionProfileSource              cincinnati.VersionProfileSource
	FPAClientBuilder                  azureclient.FirstPartyApplicationClientBuilder
	FPAMIDataplaneClientBuilder       azureclient.FPAMIDataplaneClientBuilder
	FleetDBClient                     fleetcosmosstorage.FleetDBClient
	HasRealFPA                        bool
	HardcodedIdentity                 *azureclient.HardcodedIdentity
	ClusterOIDCIssuerBaseURL          string
	// InsecureARMPermissionsManagerClientBuilder builds Azure clients authenticated as the
	// insecure ARM permissions manager ("ARM Helper") identity. It is nil when the
	// backend runs with a real FPA (HasRealFPA is true).
	InsecureARMPermissionsManagerClientBuilder azureclient.InsecureARMPermissionsManagerClientBuilder
	// MockFirstPartyApplicationPrincipalID is the principal ID of the mock FPA
	// service principal. It is empty when the backend runs with a real FPA
	// (HasRealFPA is true).
	MockFirstPartyApplicationPrincipalID string
	// AutoNodeImageOverrides is a personal-dev-only stopgap; remove it with
	// its config keys and backend root flags once the final Karpenter images
	// are available on the official channel.
	AutoNodeImageOverrides                              clusterautonode.ImageOverrides
	KubeApplierDBClients                                kubeappliercosmosstorage.KubeApplierDBClients
	MIDataplaneBasedIdentityAccessTokenRetrieverBuilder azureclient.MIDataplaneBasedIdentityAccessTokenRetrieverBuilder
	MaestroSourceEnvironmentIdentifier                  string
	MetricsRegisterer                                   prometheus.Registerer
	ResourcesDBClient                                   corecosmosstorage.ResourcesDBClient
	SMIClientBuilder                                    azureclient.ServiceManagedIdentityClientBuilder
	Clock                                               utilsclock.PassiveClock
	AsyncOperationNotificationClient                    *http.Client
	AlertEpisodesCachedReader                           *alertepisodes.CachedReader

	OrphanedMRGCleanupConfig *OrphanedMRGCleanupConfig
	OCPImagesACRHostname     string

	BackendInformers                                 coreinformers.BackendInformers
	FleetInformers                                   fleetinformers.FleetInformers
	AzureResourcesInformers                          azureresourcesinformers.AzureResourcesInformers
	UnionKubeApplierInformers                        *unionkubeapplierinformers.UnionKubeApplierInformers
	UnionKubeApplierInformersController              *unionkubeapplierinformers.UnionKubeApplierInformersController
	VirtualMachineResourceSKUsCachedReaderController *cachedreader.FPAVirtualMachineResourceSKUsCachedReaderController
}

type ControllerRegistration = controllerregistry.Registration[ControllerContext]
type Runnable = controllerregistry.Runnable
