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

package app

import (
	"context"
	"net/http"

	"github.com/Azure/ARO-HCP/backend/pkg/azure/cachedreader"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/alertepisodes"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/controllerconfig"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/operationutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/validationutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/azureresourcesinformers"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/informers/fleetinformers"
	unionkubeapplierinformers "github.com/Azure/ARO-HCP/internal/database/unioninformers/kubeapplier"
)

type ControllerContext = controllerconfig.ControllerContext

func (b *Backend) newControllerContext(ctx context.Context) ControllerContext {
	resources := b.options.StorageFactory.ResourcesStorageClient(BackendInformersStorageName)
	billing := b.options.StorageFactory.BillingStorageClient(BackendInformersStorageName)
	fleet := b.options.StorageFactory.FleetStorageClient(FleetInformersStorageName)
	kubeApplier := b.options.StorageFactory.KubeApplierStorageClients(unionkubeapplierinformers.ControllerName)
	azureResources := b.options.StorageFactory.AzureResourcesStorageClient(BackendInformersStorageName)
	backendInformers := coreinformers.NewBackendInformers(ctx,
		resources.ResourcesGlobalListers(),
		resources,
		billing.BillingGlobalListers(),
	)
	azureResourcesInformers := azureresourcesinformers.NewAzureResourcesInformers(ctx, azureResources.GlobalListers(), azureResources)
	fleetInformers := fleetinformers.NewFleetInformers(ctx, fleet.GlobalListers(), fleet)
	managementClusterInformer, managementClusterLister := fleetInformers.ManagementClusters()
	unionKubeApplierInformersController := unionkubeapplierinformers.NewUnionKubeApplierInformersController(
		managementClusterInformer,
		managementClusterLister,
		unionkubeapplierinformers.NewKubeApplierInformerFactory(kubeApplier, nil),
	)
	unionKubeApplierInformers := unionKubeApplierInformersController.Union()
	virtualMachineResourceSKUsCachedReaderController := cachedreader.NewFPAVirtualMachineResourceSKUsCachedReaderController(
		b.options.FPAClientBuilder,
		b.options.AzureLocation,
	)
	// Without a Kusto cluster there are no alert episodes to read.
	var alertEpisodesCachedReader *alertepisodes.CachedReader
	if clients := b.options.BackendIdentityAzureClients; clients != nil && clients.Kusto != nil {
		alertEpisodesCachedReader = alertepisodes.NewCachedReader(clients.Kusto, b.options.HCPAzureMonitorWorkspaceID, b.clock, b.options.MetricsRegisterer)
	}

	statusWriter := operationutils.StatusWriter{
		Notify:                     operationutils.PostAsyncNotificationFn(http.DefaultClient),
		WriteFailureClassification: b.options.WriteOperationFailureClassification,
	}
	if statusWriter.WriteFailureClassification && b.options.HasRealFPA {
		statusWriter.PermissionEvidence = validationutils.NewControlPlanePermissionEvidence(b.clock)
	}
	return ControllerContext{
		AlertEpisodesCachedReader:         alertEpisodesCachedReader,
		AzureLocation:                     b.options.AzureLocation,
		ServiceTenantID:                   b.options.ServiceTenantID,
		BackendIdentityAzureCachedReaders: b.options.BackendIdentityAzureCachedReaders,
		BackendIdentityAzureClients:       b.options.BackendIdentityAzureClients,
		BackupConfig:                      b.options.BackupConfig,
		CheckAccessV2ClientBuilder:        b.options.CheckAccessV2ClientBuilder,
		CloudEnvironment:                  b.options.CloudEnvironment,
		ClusterScopedIdentitiesConfig:     b.options.ClusterScopedIdentitiesConfig,
		ClustersServiceClient:             b.options.ClustersServiceClient,
		VersionProfileSource:              b.options.VersionProfileSource,
		FPAClientBuilder:                  b.options.FPAClientBuilder,
		FPAMIDataplaneClientBuilder:       b.options.FPAMIDataplaneClientBuilder,
		HasRealFPA:                        b.options.HasRealFPA,
		HardcodedIdentity:                 b.options.HardcodedIdentity,
		MIDataplaneBasedIdentityAccessTokenRetrieverBuilder: b.options.MIDataplaneBasedIdentityAccessTokenRetrieverBuilder,
		MaestroSourceEnvironmentIdentifier:                  b.options.MaestroSourceEnvironmentIdentifier,
		MetricsRegisterer:                                   b.options.MetricsRegisterer,
		SMIClientBuilder:                                    b.options.SMIClientBuilder,
		ClusterOIDCIssuerBaseURL:                            b.options.ClusterOIDCIssuerBaseURL,
		OCPImagesACRHostname:                                b.options.OCPImagesACRHostname,
		InsecureARMPermissionsManagerClientBuilder:          b.options.InsecureARMPermissionsManagerClientBuilder,
		MockFirstPartyApplicationPrincipalID:                b.options.MockFirstPartyApplicationPrincipalID,
		Clock:                                               b.clock,
		OperationStatusWriter:                               statusWriter,
		OrphanedMRGCleanupConfig:                            b.options.OrphanedMRGCleanupConfig,
		BackendInformers:                                    backendInformers,
		FleetInformers:                                      fleetInformers,
		AzureResourcesInformers:                             azureResourcesInformers,
		UnionKubeApplierInformers:                           unionKubeApplierInformers,
		UnionKubeApplierInformersController:                 unionKubeApplierInformersController,
		VirtualMachineResourceSKUsCachedReaderController:    virtualMachineResourceSKUsCachedReaderController,
	}
}
