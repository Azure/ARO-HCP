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

package cluster

import (
	"strings"
	"time"

	utilsclock "k8s.io/utils/clock"

	azureclient "github.com/Azure/ARO-HCP/backend/pkg/azure/client"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/alertepisodes"
	clusterautonode "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/autonode"
	clusterazureresources "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/azureresources"
	clusterbackups "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/backups"
	clustercreation "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/creation"
	credentialrequestcreation "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/credentialrequest/creation"
	credentialrequestdeletion "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/credentialrequest/deletion"
	credentialrequestoperations "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/credentialrequest/operations"
	credentialrevocationcreation "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/credentialrevocation/creation"
	credentialrevocationdeletion "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/credentialrevocation/deletion"
	credentialrevocationoperations "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/credentialrevocation/operations"
	clusterdataplaneworkloads "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/dataplaneworkloads"
	clusterdeletion "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/deletion"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/denyassignments"
	clusterdns "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/dns"
	clusterhostedcluster "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/hostedcluster"
	clusteridentity "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/identity"
	clusterk8sresources "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/k8sresources"
	mockfparoleassignments "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/mockfparoleassignments"
	clusteroperations "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/operations"
	clusterplacement "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/placement"
	clusterproperties "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/properties"
	clusterreaddesires "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/readdesires"
	clusterroleassignments "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/roleassignments"
	clusterstatus "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/status"
	clusterupdate "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/update"
	clustervalidation "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/validation"
	clusterversion "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/version"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/version/rollout"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/controllerconfig"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/validationutils"
)

func registerAdminCredentialsDispatchRequestCredentialController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateAdminCredentialsDispatchRequestCredentialController, false),
	}
}

func instantiateAdminCredentialsDispatchRequestCredentialController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	activeOperationInformer, _ := controllerContext.BackendInformers.ActiveOperations()
	_, clusterLister := controllerContext.BackendInformers.Clusters()
	return credentialrequestoperations.NewDispatchRequestCredentialController(
		controllerContext.Clock,
		controllerContext.ResourcesDBClient,
		clusterLister,
		activeOperationInformer,
	), nil
}

func registerAzureClusterVnetIntegrationSubnetSizeValidationController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateAzureClusterVnetIntegrationSubnetSizeValidationController, false),
	}
}

func instantiateAzureClusterVnetIntegrationSubnetSizeValidationController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, serviceProviderClusterLister := controllerContext.BackendInformers.ServiceProviderClusters()

	return clustervalidation.NewClusterValidationController(
		validationutils.NewAzureClusterVnetIntegrationSubnetSizeValidation(controllerContext.SMIClientBuilder),
		controllerContext.ResourcesDBClient,
		serviceProviderClusterLister,
		controllerContext.BackendInformers,
	), nil
}

func registerAdminCredentialsDispatchRevokeCredentialsController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateAdminCredentialsDispatchRevokeCredentialsController, false),
	}
}

func instantiateAdminCredentialsDispatchRevokeCredentialsController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	activeOperationInformer, _ := controllerContext.BackendInformers.ActiveOperations()
	_, clusterLister := controllerContext.BackendInformers.Clusters()
	return credentialrevocationoperations.NewDispatchRevokeCredentialsController(
		controllerContext.Clock,
		controllerContext.ResourcesDBClient,
		clusterLister,
		activeOperationInformer,
	), nil
}

func registerAdminCredentialsOperationRequestCredentialPollController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateAdminCredentialsOperationRequestCredentialPollController, false),
	}
}

func instantiateAdminCredentialsOperationRequestCredentialPollController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	activeOperationInformer, _ := controllerContext.BackendInformers.ActiveOperations()
	return credentialrequestoperations.NewOperationRequestCredentialPollController(
		controllerContext.Clock,
		controllerContext.ResourcesDBClient,
		controllerContext.AsyncOperationNotificationClient,
		activeOperationInformer,
	), nil
}

func registerAdminCredentialsOperationRevokeCredentialsPollController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateAdminCredentialsOperationRevokeCredentialsPollController, false),
	}
}

func instantiateAdminCredentialsOperationRevokeCredentialsPollController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	activeOperationInformer, _ := controllerContext.BackendInformers.ActiveOperations()
	_, clusterLister := controllerContext.BackendInformers.Clusters()
	return credentialrevocationoperations.NewOperationRevokeCredentialsPollController(
		controllerContext.Clock,
		controllerContext.ResourcesDBClient,
		clusterLister,
		controllerContext.AsyncOperationNotificationClient,
		activeOperationInformer,
	), nil
}

func registerAdminCredentialsIssuanceObserverController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateAdminCredentialsIssuanceObserverController, true),
	}
}

func instantiateAdminCredentialsIssuanceObserverController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, unionReadDesireLister := controllerContext.UnionKubeApplierInformers.ReadDesires()
	return credentialrequestcreation.NewIssuanceObserverController(
		controllerContext.Clock,
		controllerContext.ResourcesDBClient,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
		unionReadDesireLister,
	), nil
}

func registerAdminCredentialsDesiresCreatorController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateAdminCredentialsDesiresCreatorController, true),
	}
}

func instantiateAdminCredentialsDesiresCreatorController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return credentialrequestcreation.NewDesiresCreatorController(
		controllerContext.ResourcesDBClient,
		controllerContext.KubeApplierDBClients,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
	), nil
}

func registerAdminCredentialsPostIssuanceCleanupController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateAdminCredentialsPostIssuanceCleanupController, true),
	}
}

func instantiateAdminCredentialsPostIssuanceCleanupController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return credentialrequestdeletion.NewPostIssuanceCleanupController(
		controllerContext.ResourcesDBClient,
		controllerContext.KubeApplierDBClients,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
	), nil
}

func registerAdminCredentialsRevokedGCController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateAdminCredentialsRevokedGCController, false),
	}
}

func instantiateAdminCredentialsRevokedGCController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return credentialrequestdeletion.NewRevokedGCController(
		controllerContext.Clock,
		controllerContext.ResourcesDBClient,
		controllerContext.BackendInformers,
	), nil
}

func registerAdminCredentialsClusterDeletionCleanupController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateAdminCredentialsClusterDeletionCleanupController, true),
	}
}

func instantiateAdminCredentialsClusterDeletionCleanupController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return credentialrequestdeletion.NewClusterDeletionCleanupController(
		controllerContext.ResourcesDBClient,
		controllerContext.KubeApplierDBClients,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
	), nil
}

func registerSystemAdminCredentialRevocationMarkRequestsController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateSystemAdminCredentialRevocationMarkRequestsController, false),
	}
}

func instantiateSystemAdminCredentialRevocationMarkRequestsController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return credentialrevocationcreation.NewRevocationMarkRequestsController(
		controllerContext.Clock,
		controllerContext.ResourcesDBClient,
		controllerContext.BackendInformers,
	), nil
}

func registerSystemAdminCredentialRevocationDesiresController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateSystemAdminCredentialRevocationDesiresController, true),
	}
}

func instantiateSystemAdminCredentialRevocationDesiresController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, unionReadDesireLister := controllerContext.UnionKubeApplierInformers.ReadDesires()
	_, unionApplyDesireLister := controllerContext.UnionKubeApplierInformers.ApplyDesires()
	return credentialrevocationcreation.NewRevocationDesiresController(
		controllerContext.ResourcesDBClient,
		controllerContext.KubeApplierDBClients,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
		unionApplyDesireLister,
		unionReadDesireLister,
	), nil
}

func registerSystemAdminCredentialRevocationCompletionController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateSystemAdminCredentialRevocationCompletionController, true),
	}
}

func instantiateSystemAdminCredentialRevocationCompletionController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, unionReadDesireLister := controllerContext.UnionKubeApplierInformers.ReadDesires()
	return credentialrevocationdeletion.NewRevocationCompletionController(
		controllerContext.Clock,
		controllerContext.ResourcesDBClient,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
		unionReadDesireLister,
	), nil
}

func registerSystemAdminCredentialRevocationDeletionController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateSystemAdminCredentialRevocationDeletionController, true),
	}
}

func instantiateSystemAdminCredentialRevocationDeletionController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return credentialrevocationdeletion.NewRevocationDeletionController(
		controllerContext.ResourcesDBClient,
		controllerContext.KubeApplierDBClients,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
	), nil
}

func registerClusterDenyAssignmentController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Enabled:     func(controllerContext controllerconfig.ControllerContext) bool { return controllerContext.HasRealFPA },
		Instantiate: controllerconfig.WithCacheSyncs(instantiateClusterDenyAssignmentController, false),
	}
}

func instantiateClusterDenyAssignmentController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return denyassignments.NewClusterDenyAssignmentController(
		utilsclock.RealClock{},
		controllerContext.ResourcesDBClient,
		controllerContext.FPAClientBuilder,
		controllerContext.BackendInformers,
		controllerContext.ClusterScopedIdentitiesConfig,
	), nil
}

func registerClusterPendingClusterServiceIDAssignController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateClusterPendingClusterServiceIDAssignController, false),
	}
}

func instantiateClusterPendingClusterServiceIDAssignController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return clustercreation.NewClusterPendingClusterServiceIDAssignController(
		controllerContext.ResourcesDBClient,
		controllerContext.BackendInformers,
	), nil
}

func registerClusterClusterServiceCreateController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateClusterClusterServiceCreateController, false),
	}
}

func instantiateClusterClusterServiceCreateController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, managementClusterLister := controllerContext.FleetInformers.ManagementClusters()
	_, rolloutLister := controllerContext.FleetInformers.ControlPlaneVersionRollouts()
	return clustercreation.NewClusterClusterServiceCreateController(
		controllerContext.ResourcesDBClient,
		controllerContext.ClustersServiceClient,
		managementClusterLister,
		rolloutLister,
		controllerContext.BackendInformers,
		controllerContext.AzureResourcesInformers,
		controllerContext.HasRealFPA,
		!controllerContext.HasRealFPA,
	), nil
}

func registerOperationClusterCreateController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateOperationClusterCreateController, true),
	}
}

func instantiateOperationClusterCreateController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	activeOperationInformer, _ := controllerContext.BackendInformers.ActiveOperations()
	_, unionReadDesireLister := controllerContext.UnionKubeApplierInformers.ReadDesires()
	return clusteroperations.NewOperationClusterCreateController(
		controllerContext.Clock,
		controllerContext.ResourcesDBClient,
		controllerContext.ClustersServiceClient,
		controllerContext.AsyncOperationNotificationClient,
		activeOperationInformer,
		controllerContext.BackendInformers,
		unionReadDesireLister,
	), nil
}

func registerOperationClusterUpdateController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateOperationClusterUpdateController, true),
	}
}

func instantiateOperationClusterUpdateController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	activeOperationInformer, _ := controllerContext.BackendInformers.ActiveOperations()
	_, unionReadDesireLister := controllerContext.UnionKubeApplierInformers.ReadDesires()
	return clusteroperations.NewOperationClusterUpdateController(
		controllerContext.Clock,
		controllerContext.ResourcesDBClient,
		controllerContext.ClustersServiceClient,
		unionReadDesireLister,
		controllerContext.AsyncOperationNotificationClient,
		activeOperationInformer,
		controllerContext.BackendInformers,
	), nil
}

func registerOperationClusterDeleteController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateOperationClusterDeleteController, true),
	}
}

func instantiateOperationClusterDeleteController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	activeOperationInformer, _ := controllerContext.BackendInformers.ActiveOperations()
	_, billingLister := controllerContext.BackendInformers.BillingDocs()
	_, unionReadDesireLister := controllerContext.UnionKubeApplierInformers.ReadDesires()
	_, unionApplyDesireLister := controllerContext.UnionKubeApplierInformers.ApplyDesires()
	return clusteroperations.NewOperationClusterDeleteController(
		controllerContext.Clock,
		controllerContext.ResourcesDBClient,
		controllerContext.BillingDBClient,
		controllerContext.KubeApplierDBClients,
		unionReadDesireLister,
		unionApplyDesireLister,
		controllerContext.ClustersServiceClient,
		controllerContext.AsyncOperationNotificationClient,
		activeOperationInformer,
		billingLister,
	), nil
}

func registerAlwaysSuccessClusterValidationController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateAlwaysSuccessClusterValidationController, false),
	}
}

func instantiateAlwaysSuccessClusterValidationController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, serviceProviderClusterLister := controllerContext.BackendInformers.ServiceProviderClusters()
	return clustervalidation.NewNamedClusterValidationController(
		clustervalidation.ClusterValidationAlwaysSuccessValidationControllerName,
		validationutils.NewAlwaysSuccessValidation(),
		controllerContext.ResourcesDBClient,
		serviceProviderClusterLister,
		controllerContext.BackendInformers,
	), nil
}

func registerControlPlaneActiveVersionsController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateControlPlaneActiveVersionsController, true),
	}
}

func instantiateControlPlaneActiveVersionsController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, clusterLister := controllerContext.BackendInformers.Clusters()
	_, serviceProviderClusterLister := controllerContext.BackendInformers.ServiceProviderClusters()
	_, unionReadDesireLister := controllerContext.UnionKubeApplierInformers.ReadDesires()
	return clusterversion.NewControlPlaneActiveVersionController(
		controllerContext.Clock,
		controllerContext.ResourcesDBClient,
		clusterLister,
		serviceProviderClusterLister,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
		unionReadDesireLister,
	), nil
}

func instantiateAcceptControlPlaneMinorVersionController(ctx controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, rolloutLister := ctx.FleetInformers.ControlPlaneVersionRollouts()
	return clusterversion.NewAcceptControlPlaneMinorVersionController(ctx.ResourcesDBClient, ctx.BackendInformers, ctx.UnionKubeApplierInformers, rolloutLister), nil
}

func registerTriggerControlPlaneUpgradeController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateTriggerControlPlaneUpgradeController, true),
	}
}

func instantiateTriggerControlPlaneUpgradeController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return clusterversion.NewTriggerControlPlaneUpgradeController(
		controllerContext.ResourcesDBClient,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
	), nil
}

func registerClusterBaseDomainPrefixSyncController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateClusterBaseDomainPrefixSyncController, true),
	}
}

func instantiateClusterBaseDomainPrefixSyncController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return clusterproperties.NewClusterBaseDomainPrefixSyncController(
		controllerContext.ResourcesDBClient,
		controllerContext.ClustersServiceClient,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
	), nil
}

func registerClusterPropertiesSyncController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateClusterPropertiesSyncController, true),
	}
}

func instantiateClusterPropertiesSyncController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, unionReadDesireLister := controllerContext.UnionKubeApplierInformers.ReadDesires()
	return clusterproperties.NewClusterPropertiesSyncController(
		controllerContext.ResourcesDBClient,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
		unionReadDesireLister,
	), nil
}

func registerActualHostedClusterController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateActualHostedClusterController, true),
	}
}

func instantiateActualHostedClusterController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, clusterLister := controllerContext.BackendInformers.Clusters()
	_, unionReadDesireLister := controllerContext.UnionKubeApplierInformers.ReadDesires()
	return clusterhostedcluster.NewActualHostedClusterController(
		controllerContext.ResourcesDBClient,
		clusterLister,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
		unionReadDesireLister,
	), nil
}

func registerClusterIdentitySyncController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateClusterIdentitySyncController, true),
	}
}

func instantiateClusterIdentitySyncController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return clusteridentity.NewClusterIdentitySyncController(
		controllerContext.ResourcesDBClient,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
	), nil
}

func registerClusterDegradedAggregatorController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateClusterDegradedAggregatorController, true),
	}
}

func instantiateClusterDegradedAggregatorController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, clusterLister := controllerContext.BackendInformers.Clusters()
	_, controllerLister := controllerContext.BackendInformers.Controllers()
	return clusterstatus.NewClusterDegradedAggregatorController(
		controllerContext.ResourcesDBClient,
		clusterLister,
		controllerLister,
		controllerContext.BackendInformers,
		controllerContext.AzureResourcesInformers,
		controllerContext.UnionKubeApplierInformers,
		controllerContext.Clock,
	), nil
}

func registerClusterRequirementsValidAggregatorController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateClusterRequirementsValidAggregatorController, false),
	}
}

func instantiateClusterRequirementsValidAggregatorController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, clusterLister := controllerContext.BackendInformers.Clusters()
	_, serviceProviderClusterLister := controllerContext.BackendInformers.ServiceProviderClusters()
	return clusterstatus.NewClusterRequirementsValidAggregatorController(
		controllerContext.ResourcesDBClient,
		clusterLister,
		serviceProviderClusterLister,
		controllerContext.BackendInformers,
	), nil
}

func registerDesiredControlPlaneSizeController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateDesiredControlPlaneSizeController, true),
	}
}

func instantiateDesiredControlPlaneSizeController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return clusterproperties.NewDesiredControlPlaneSizeController(
		controllerContext.ResourcesDBClient,
		controllerContext.ClustersServiceClient,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
	), nil
}

func registerServiceProviderClusterPropertiesSyncController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateServiceProviderClusterPropertiesSyncController, true),
	}
}

func instantiateServiceProviderClusterPropertiesSyncController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, unionReadDesireLister := controllerContext.UnionKubeApplierInformers.ReadDesires()
	return clusterproperties.NewServiceProviderClusterPropertiesSyncController(
		controllerContext.ResourcesDBClient,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
		unionReadDesireLister,
	), nil
}

func registerAzureRPRegistrationValidationController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateAzureRPRegistrationValidationController, false),
	}
}

func instantiateAzureRPRegistrationValidationController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, serviceProviderClusterLister := controllerContext.BackendInformers.ServiceProviderClusters()
	return clustervalidation.NewNamedClusterValidationController(
		clustervalidation.ClusterValidationAzureResourceProvidersRegistrationValidationControllerName,
		validationutils.NewAzureResourceProvidersRegistrationValidation(controllerContext.FPAClientBuilder),
		controllerContext.ResourcesDBClient,
		serviceProviderClusterLister,
		controllerContext.BackendInformers,
	), nil
}

func registerAzureClusterResourceGroupExistenceValidationController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateAzureClusterResourceGroupExistenceValidationController, false),
	}
}

func instantiateAzureClusterResourceGroupExistenceValidationController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, serviceProviderClusterLister := controllerContext.BackendInformers.ServiceProviderClusters()
	return clustervalidation.NewNamedClusterValidationController(
		clustervalidation.ClusterValidationAzureClusterResourceGroupExistenceValidationControllerName,
		validationutils.NewAzureClusterResourceGroupExistenceValidation(controllerContext.FPAClientBuilder),
		controllerContext.ResourcesDBClient,
		serviceProviderClusterLister,
		controllerContext.BackendInformers,
	), nil
}

func registerAzureClusterManagedIdentitiesExistenceValidationController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateAzureClusterManagedIdentitiesExistenceValidationController, false),
	}
}

func instantiateAzureClusterManagedIdentitiesExistenceValidationController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, serviceProviderClusterLister := controllerContext.BackendInformers.ServiceProviderClusters()
	return clustervalidation.NewNamedClusterValidationController(
		clustervalidation.ClusterValidationAzureClusterManagedIdentitiesExistenceValidationControllerName,
		validationutils.NewAzureClusterManagedIdentitiesExistenceValidation(controllerContext.SMIClientBuilder),
		controllerContext.ResourcesDBClient,
		serviceProviderClusterLister,
		controllerContext.BackendInformers,
	), nil
}

func registerControlPlaneIdentitiesPermissionsValidationController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateControlPlaneIdentitiesPermissionsValidationController, false),
	}
}

func instantiateControlPlaneIdentitiesPermissionsValidationController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, serviceProviderClusterLister := controllerContext.BackendInformers.ServiceProviderClusters()
	return clustervalidation.NewNamedClusterValidationController(
		clustervalidation.ClusterValidationControlPlaneIdentitiesPermissionsClusterValidationControllerName,
		validationutils.NewControlPlaneIdentitiesPermissionsClusterValidation(
			controllerContext.SMIClientBuilder,
			controllerContext.ClusterScopedIdentitiesConfig,
			controllerContext.BackendIdentityAzureCachedReaders,
			controllerContext.CheckAccessV2ClientBuilder,
			controllerContext.MIDataplaneBasedIdentityAccessTokenRetrieverBuilder,
			controllerContext.CloudEnvironment.CheckAccessV2Scope(),
		),
		controllerContext.ResourcesDBClient,
		serviceProviderClusterLister,
		controllerContext.BackendInformers,
	), nil
}

func registerDataPlaneIdentitiesPermissionsValidationController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateDataPlaneIdentitiesPermissionsValidationController, false),
	}
}

func instantiateDataPlaneIdentitiesPermissionsValidationController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, serviceProviderClusterLister := controllerContext.BackendInformers.ServiceProviderClusters()
	return clustervalidation.NewNamedClusterValidationController(
		clustervalidation.ClusterValidationDataPlaneIdentitiesPermissionsValidationControllerName,
		validationutils.NewDataPlaneIdentitiesPermissionsValidation(
			controllerContext.SMIClientBuilder,
			controllerContext.ClusterScopedIdentitiesConfig,
			controllerContext.BackendIdentityAzureCachedReaders,
			controllerContext.CheckAccessV2ClientBuilder,
		),
		controllerContext.ResourcesDBClient,
		serviceProviderClusterLister,
		controllerContext.BackendInformers,
	), nil
}

func registerContainerRegistryPullCredentialsValidationController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateContainerRegistryPullCredentialsValidationController, false),
	}
}

func instantiateContainerRegistryPullCredentialsValidationController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, serviceProviderClusterLister := controllerContext.BackendInformers.ServiceProviderClusters()
	return clustervalidation.NewNamedClusterValidationController(
		clustervalidation.ClusterValidationContainerRegistryPullCredentialsPermissionValidationControllerName,
		validationutils.NewContainerRegistryPullCredentialsPermissionValidation(controllerContext.SMIClientBuilder, controllerContext.CheckAccessV2ClientBuilder),
		controllerContext.ResourcesDBClient,
		serviceProviderClusterLister,
		controllerContext.BackendInformers,
	), nil
}

func registerCreateClusterScopedReadDesiresController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateCreateClusterScopedReadDesiresController, true),
	}
}

func instantiateCreateClusterScopedReadDesiresController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, activeOperationLister := controllerContext.BackendInformers.ActiveOperations()
	_, serviceProviderClusterLister := controllerContext.BackendInformers.ServiceProviderClusters()
	_, unionReadDesireLister := controllerContext.UnionKubeApplierInformers.ReadDesires()
	return clusterreaddesires.NewCreateClusterScopedReadDesiresController(
		activeOperationLister, controllerContext.ResourcesDBClient, controllerContext.KubeApplierDBClients,
		serviceProviderClusterLister, unionReadDesireLister, controllerContext.UnionKubeApplierInformers,
		controllerContext.BackendInformers, controllerContext.MaestroSourceEnvironmentIdentifier,
	), nil
}

func registerCreateServiceProviderClusterController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateCreateServiceProviderClusterController, false),
	}
}

func instantiateCreateServiceProviderClusterController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, clusterLister := controllerContext.BackendInformers.Clusters()
	_, serviceProviderClusterLister := controllerContext.BackendInformers.ServiceProviderClusters()
	return clustercreation.NewCreateServiceProviderClusterController(
		controllerContext.ResourcesDBClient,
		clusterLister,
		serviceProviderClusterLister,
		controllerContext.BackendInformers,
	), nil
}

func registerOrphanedManagedResourceGroupWatchingController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers: 50,
		Enabled: func(ctx controllerconfig.ControllerContext) bool {
			return ctx.OrphanedMRGCleanupConfig.Enabled()
		},
		Instantiate: controllerconfig.WithCacheSyncs(instantiateOrphanedManagedResourceGroupWatchingController, false),
	}
}

func instantiateOrphanedManagedResourceGroupWatchingController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, subscriptionLister := controllerContext.BackendInformers.Subscriptions()
	_, clusterLister := controllerContext.BackendInformers.Clusters()
	orphanedMRGController := clusterdeletion.NewOrphanedManagedResourceGroupController(
		controllerContext.AzureLocation,
		controllerContext.ResourcesDBClient,
		subscriptionLister,
		clusterLister,
		controllerContext.FPAClientBuilder,
		controllerContext.OrphanedMRGCleanupConfig,
	)
	return controllerutils.NewManagedResourceGroupWatchingController(
		controllerContext.AzureLocation,
		orphanedMRGController,
		controllerContext.FPAClientBuilder,
		controllerContext.BackendInformers,
		24*time.Hour,
	), nil
}

func registerEnsureManagedResourceGroupController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateEnsureManagedResourceGroupController, true),
	}
}

func instantiateEnsureManagedResourceGroupController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, subscriptionLister := controllerContext.BackendInformers.Subscriptions()
	_, serviceProviderClusterLister := controllerContext.BackendInformers.ServiceProviderClusters()
	return clusterazureresources.NewManagedResourceGroupController(
		controllerContext.ResourcesDBClient,
		serviceProviderClusterLister,
		subscriptionLister,
		controllerContext.FPAClientBuilder,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
	), nil
}

func registerClusterDeletionClusterServiceDeleteDispatchController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateClusterDeletionClusterServiceDeleteDispatchController, true),
	}
}

func instantiateClusterDeletionClusterServiceDeleteDispatchController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return clusterdeletion.NewClusterClusterServiceDeleteDispatchController(
		utilsclock.RealClock{},
		controllerContext.ResourcesDBClient,
		controllerContext.ClustersServiceClient,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
	), nil
}

func registerClusterClusterServiceIDClearerController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateClusterClusterServiceIDClearerController, false),
	}
}

func instantiateClusterClusterServiceIDClearerController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return clusterdeletion.NewClusterClusterServiceIDClearerController(
		controllerContext.ResourcesDBClient,
		controllerContext.ClustersServiceClient,
		controllerContext.BackendInformers,
	), nil
}

func registerClusterCredentialDeletionMarkerController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateClusterCredentialDeletionMarkerController, false),
	}
}

func instantiateClusterCredentialDeletionMarkerController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return clusterdeletion.NewClusterCredentialDeletionMarkerController(
		controllerContext.Clock,
		controllerContext.ResourcesDBClient,
		controllerContext.BackendInformers,
	), nil
}

func registerClusterChildResourcesCleanupController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateClusterChildResourcesCleanupController, true),
	}
}

func instantiateClusterChildResourcesCleanupController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return clusterdeletion.NewClusterChildResourcesCleanupController(
		controllerContext.ResourcesDBClient,
		controllerContext.AzureResourcesDBClient,
		controllerContext.KubeApplierDBClients,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
	), nil
}

func registerClusterDeletionController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateClusterDeletionController, true),
	}
}

func instantiateClusterDeletionController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return clusterdeletion.NewClusterDeletionController(
		utilsclock.RealClock{},
		controllerContext.ResourcesDBClient,
		controllerContext.AzureResourcesDBClient,
		controllerContext.BillingDBClient,
		controllerContext.BackendInformers,
		controllerContext.KubeApplierDBClients,
		controllerContext.UnionKubeApplierInformers,
	), nil
}

func registerClusterClusterServiceUpdateDispatchController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateClusterClusterServiceUpdateDispatchController, false),
	}
}

func instantiateClusterClusterServiceUpdateDispatchController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return clusterupdate.NewClusterClusterServiceUpdateDispatchController(
		controllerContext.ResourcesDBClient,
		controllerContext.ClustersServiceClient,
		controllerContext.BackendInformers,
	), nil
}

func registerPlacementSyncController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiatePlacementSyncController, true),
	}
}

func instantiatePlacementSyncController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, managementClusterLister := controllerContext.FleetInformers.ManagementClusters()
	return clusterplacement.NewManagementClusterPlacementSyncController(
		controllerContext.ResourcesDBClient,
		controllerContext.ClustersServiceClient,
		managementClusterLister,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
	), nil
}

func registerPlacementController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiatePlacementController, true),
	}
}

func instantiatePlacementController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, managementClusterLister := controllerContext.FleetInformers.ManagementClusters()
	_, managementClusterSchedulingLister := controllerContext.FleetInformers.ManagementClusterSchedulings()
	return clusterplacement.NewPlacementController(
		controllerContext.ResourcesDBClient,
		controllerContext.FleetDBClient,
		managementClusterLister,
		managementClusterSchedulingLister,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
	), nil
}

func registerPendingCleanupController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     5,
		Instantiate: controllerconfig.WithCacheSyncs(instantiatePendingCleanupController, false),
	}
}

func instantiatePendingCleanupController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, clusterLister := controllerContext.BackendInformers.Clusters()
	_, serviceProviderClusterLister := controllerContext.BackendInformers.ServiceProviderClusters()
	return clusterplacement.NewPendingCleanupController(
		controllerContext.FleetDBClient,
		serviceProviderClusterLister,
		clusterLister,
		controllerContext.FleetInformers,
	), nil
}

func registerIngressCertificateController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateIngressCertificateController, true),
	}
}

func registerKubeAPIServerServingCertificateController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateKubeAPIServerServingCertificateController, true),
	}
}

func registerKubeAPIServerTLSCertificateController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateKubeAPIServerTLSCertificateController, false),
	}
}

func instantiateKubeAPIServerTLSCertificateController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, managementClusterLister := controllerContext.FleetInformers.ManagementClusters()
	return clusterazureresources.NewKubeAPIServerTLSCertificateController(controllerContext.ResourcesDBClient, controllerContext.BackendInformers,
		managementClusterLister, controllerContext.BackendIdentityAzureClients), nil
}

func registerIngressTLSCertificateController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateIngressTLSCertificateController, false),
	}
}

func instantiateIngressTLSCertificateController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, managementClusterLister := controllerContext.FleetInformers.ManagementClusters()
	return clusterazureresources.NewIngressTLSCertificateController(controllerContext.ResourcesDBClient, controllerContext.BackendInformers,
		managementClusterLister, controllerContext.BackendIdentityAzureClients), nil
}

func instantiateIngressCertificateController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, managementClusterLister := controllerContext.FleetInformers.ManagementClusters()
	return clusterk8sresources.NewIngressCertificateController(
		controllerContext.ResourcesDBClient,
		controllerContext.KubeApplierDBClients,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
		managementClusterLister,
		controllerContext.ServiceTenantID,
		string(controllerContext.CloudEnvironment.Name()),
	), nil
}

func instantiateKubeAPIServerServingCertificateController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, managementClusterLister := controllerContext.FleetInformers.ManagementClusters()
	return clusterk8sresources.NewKubeAPIServerServingCertificateController(
		controllerContext.ResourcesDBClient,
		controllerContext.KubeApplierDBClients,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
		managementClusterLister,
		controllerContext.ServiceTenantID,
		string(controllerContext.CloudEnvironment.Name()),
	), nil
}

func registerBackupScheduleController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateBackupScheduleController, true),
	}
}

func instantiateBackupScheduleController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return clusterbackups.NewBackupScheduleController(
		controllerContext.ResourcesDBClient,
		controllerContext.KubeApplierDBClients,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
		controllerContext.MaestroSourceEnvironmentIdentifier,
		controllerContext.BackupConfig,
	), nil
}

func registerFetchMSIIdentitiesInfoController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateFetchMSIIdentitiesInfoController, false),
	}
}

func instantiateFetchMSIIdentitiesInfoController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return clusteridentity.NewFetchMSIIdentitiesInfoController(
		controllerContext.Clock,
		controllerContext.ResourcesDBClient,
		controllerContext.BackendInformers,
		controllerContext.FPAMIDataplaneClientBuilder,
	), nil
}

func registerFetchDataPlaneOperatorsManagedIdentitiesInfoController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateFetchDataPlaneOperatorsManagedIdentitiesInfoController, false),
	}
}

func instantiateFetchDataPlaneOperatorsManagedIdentitiesInfoController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return clusteridentity.NewFetchDataPlaneOperatorsManagedIdentitiesInfoController(
		controllerContext.Clock,
		controllerContext.ResourcesDBClient,
		controllerContext.BackendInformers,
		controllerContext.SMIClientBuilder,
	), nil
}

func registerFetchManagedIdentitiesInfoController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateFetchManagedIdentitiesInfoController, false),
	}
}

func instantiateFetchManagedIdentitiesInfoController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	var fetchManagedIdentitiesInfoDataplaneBuilder azureclient.FPAMIDataplaneClientBuilder
	// We only pass a non-nil FPAMIDataplaneClientBuilder to the controller when HardcodedIdentity is nil, which should occur we're
	// running in an ARO-HCP environment where the Managed Identities Data Plane service is available.
	if controllerContext.HardcodedIdentity == nil {
		fetchManagedIdentitiesInfoDataplaneBuilder = controllerContext.FPAMIDataplaneClientBuilder
	}
	fetchManagedIdentitiesInfoController := clusteridentity.NewFetchManagedIdentitiesInfoController(
		controllerContext.Clock,
		controllerContext.ResourcesDBClient,
		controllerContext.BackendInformers,
		controllerContext.HardcodedIdentity,
		fetchManagedIdentitiesInfoDataplaneBuilder,
		controllerContext.SMIClientBuilder,
	)

	return fetchManagedIdentitiesInfoController, nil
}

func registerDataPlaneWorkloadsOIDCFederationIntentController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateDataPlaneWorkloadsOIDCFederationIntentController, true),
	}
}

func instantiateDataPlaneWorkloadsOIDCFederationIntentController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return clusterdataplaneworkloads.NewDataPlaneWorkloadIdentityOIDCFederationIntentController(
		controllerContext.Clock,
		controllerContext.ResourcesDBClient,
		controllerContext.BackendInformers,
	), nil
}

func registerDataPlaneWorkloadsOIDCFederationController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateDataPlaneWorkloadsOIDCFederationController, true),
	}
}

func instantiateDataPlaneWorkloadsOIDCFederationController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return clusterdataplaneworkloads.NewDataPlaneWorkloadIdentityOIDCFederationController(
		controllerContext.Clock,
		controllerContext.ResourcesDBClient,
		controllerContext.BackendInformers,
		controllerContext.SMIClientBuilder,
		controllerContext.FPAMIDataplaneClientBuilder,
		controllerContext.ClusterScopedIdentitiesConfig,
		controllerContext.ClusterOIDCIssuerBaseURL,
	), nil
}

func registerIdentityRoleAssignmentsController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateIdentityRoleAssignmentsController, true),
	}
}

func instantiateIdentityRoleAssignmentsController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, subscriptionLister := controllerContext.BackendInformers.Subscriptions()
	_, serviceProviderClusterLister := controllerContext.BackendInformers.ServiceProviderClusters()
	return clusterroleassignments.NewRoleAssignmentsController(
		controllerContext.Clock,
		controllerContext.ResourcesDBClient,
		serviceProviderClusterLister,
		subscriptionLister,
		controllerContext.FPAClientBuilder,
		controllerContext.ClusterScopedIdentitiesConfig,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
	), nil
}

func registerMockFPARoleAssignmentIntentController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Enabled:     func(controllerContext controllerconfig.ControllerContext) bool { return !controllerContext.HasRealFPA },
		Instantiate: controllerconfig.WithCacheSyncs(instantiateMockFPARoleAssignmentsIntentController, false),
	}
}

func instantiateMockFPARoleAssignmentsIntentController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return mockfparoleassignments.NewMockFPARoleAssignmentsIntentController(
		controllerContext.Clock,
		controllerContext.ResourcesDBClient,
		controllerContext.BackendInformers,
		controllerContext.AzureResourcesInformers,
		controllerContext.MockFirstPartyApplicationPrincipalID,
		mockfparoleassignments.OwnerRoleDefinitionResourceID,
	), nil
}

func registerMockFPARoleAssignmentsController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Enabled:     func(controllerContext controllerconfig.ControllerContext) bool { return !controllerContext.HasRealFPA },
		Instantiate: controllerconfig.WithCacheSyncs(instantiateMockFPARoleAssignmentsController, true),
	}
}

func instantiateMockFPARoleAssignmentsController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return mockfparoleassignments.NewMockFPARoleAssignmentsController(
		controllerContext.ResourcesDBClient,
		controllerContext.AzureResourcesDBClient,
		controllerContext.BackendInformers,
		controllerContext.AzureResourcesInformers,
	), nil
}

func registerAutoNodeEnablerController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateAutoNodeEnablerController, true),
	}
}

func instantiateAutoNodeEnablerController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return clusterautonode.NewAutoNodeEnablerController(
		controllerContext.ResourcesDBClient,
		controllerContext.KubeApplierDBClients,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
		controllerContext.MaestroSourceEnvironmentIdentifier,
		controllerContext.AutoNodeImageOverrides,
	), nil
}

func registerAutoNodeStatusController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateAutoNodeStatusController, true),
	}
}

func instantiateAutoNodeStatusController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, serviceProviderClusterLister := controllerContext.BackendInformers.ServiceProviderClusters()
	_, unionReadDesireLister := controllerContext.UnionKubeApplierInformers.ReadDesires()
	return clusterautonode.NewAutoNodeStatusController(
		controllerContext.ResourcesDBClient,
		serviceProviderClusterLister,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
		unionReadDesireLister,
	), nil
}

func registerKeyRotationBackupController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateKeyRotationBackupController, true),
	}
}

func instantiateKeyRotationBackupController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return clusterbackups.NewKeyRotationBackupController(
		controllerContext.ResourcesDBClient,
		controllerContext.KubeApplierDBClients,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
		controllerContext.BackupConfig,
	), nil
}

func registerBestVersionSelectionController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateBestVersionSelectionController, false),
	}
}

func instantiateBestVersionSelectionController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return rollout.NewBestVersionSelectionController(
		controllerContext.FleetDBClient,
		controllerContext.FleetInformers,
		rollout.NewCincinnatiBestVersionSelector(),
		rollout.NewDefaultRolloutConfig(),
	), nil
}

func registerStatusCollectorController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateStatusCollectorController, false),
	}
}

func instantiateStatusCollectorController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return rollout.NewStatusCollectorController(
		controllerContext.FleetDBClient,
		controllerContext.FleetInformers,
		controllerContext.BackendInformers,
		controllerContext.Clock,
		rollout.NewDefaultRolloutConfig(),
	), nil
}

func registerInitialNormalClusterDesiredVersionController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateInitialNormalClusterDesiredVersionController, false),
	}
}

func instantiateInitialNormalClusterDesiredVersionController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, controlPlaneVersionRolloutLister := controllerContext.FleetInformers.ControlPlaneVersionRollouts()
	return rollout.NewInitialNormalClusterDesiredVersionController(
		controllerContext.Clock, controllerContext.ResourcesDBClient, controllerContext.BackendInformers, controlPlaneVersionRolloutLister,
	), nil
}

func registerMinorUpgradeNormalClusterDesiredVersionController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateMinorUpgradeNormalClusterDesiredVersionController, false),
	}
}

func instantiateMinorUpgradeNormalClusterDesiredVersionController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, controlPlaneVersionRolloutLister := controllerContext.FleetInformers.ControlPlaneVersionRollouts()
	return rollout.NewMinorUpgradeNormalClusterDesiredVersionController(
		controllerContext.Clock, controllerContext.ResourcesDBClient, controllerContext.BackendInformers, controlPlaneVersionRolloutLister,
	), nil
}

func registerZStreamProgressiveDesiredVersionRolloutController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateZStreamProgressiveDesiredVersionRolloutController, false),
	}
}

func instantiateZStreamProgressiveDesiredVersionRolloutController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return rollout.NewZStreamProgressiveDesiredVersionRolloutController(
		controllerContext.Clock,
		controllerContext.ResourcesDBClient,
		controllerContext.FleetDBClient,
		controllerContext.FleetInformers,
		controllerContext.BackendInformers,
		nil, // default random cluster selector
		rollout.NewDefaultRolloutConfig(),
	), nil
}

func registerForcedClusterDesiredVersionController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateForcedClusterDesiredVersionController, true),
	}
}

func instantiateForcedClusterDesiredVersionController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, controlPlaneVersionRolloutLister := controllerContext.FleetInformers.ControlPlaneVersionRollouts()
	return rollout.NewForcedClusterDesiredVersionController(
		controllerContext.Clock,
		controllerContext.ResourcesDBClient,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
		controlPlaneVersionRolloutLister,
	), nil
}

func registerControlPlaneVersionRolloutSeedingController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateControlPlaneVersionRolloutSeedingController, false),
	}
}

func instantiateControlPlaneVersionRolloutSeedingController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return rollout.NewControlPlaneVersionRolloutSeedingController(
		controllerContext.ResourcesDBClient,
		controllerContext.FleetDBClient,
		controllerContext.BackendInformers,
		controllerContext.FleetInformers,
	), nil
}

func registerControlPlaneVersionCincinnatiSeedingController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     1,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateControlPlaneVersionCincinnatiSeedingController, false),
	}
}

func instantiateControlPlaneVersionCincinnatiSeedingController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return rollout.NewControlPlaneVersionCincinnatiSeedingController(
		controllerContext.FleetDBClient, controllerContext.FleetInformers,
		controllerContext.VersionProfileSource,
	), nil
}

func registerControlPlaneVersionRolloutRetirementController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     1,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateControlPlaneVersionRolloutRetirementController, false),
	}
}

func instantiateControlPlaneVersionRolloutRetirementController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return rollout.NewControlPlaneVersionRolloutRetirementController(
		controllerContext.FleetDBClient, controllerContext.FleetInformers,
	), nil
}

func registerHostedClusterReleaseImagesManagementController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{Workers: 20, Instantiate: controllerconfig.WithCacheSyncs(instantiateHostedClusterReleaseImagesManagementController, true)}
}

func instantiateHostedClusterReleaseImagesManagementController(ctx controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return clusterhostedcluster.NewHostedClusterReleaseImagesManagementController(ctx.ResourcesDBClient, ctx.BackendInformers, ctx.FleetInformers, ctx.UnionKubeApplierInformers, ctx.OCPImagesACRHostname), nil
}

func registerDNSClaimCleanupController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{Workers: 1, Instantiate: controllerconfig.WithCacheSyncs(instantiateDNSClaimCleanupController, false)}
}

func instantiateDNSClaimCleanupController(ctx controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return clusterdns.NewCleanupController(ctx.ResourcesDBClient, ctx.FleetDBClient, ctx.FleetInformers, ctx.BackendInformers, ctx.Clock), nil
}

func registerDNSAllocationController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{Workers: 20, Instantiate: controllerconfig.WithCacheSyncs(instantiateDNSAllocationController, false)}
}
func instantiateDNSAllocationController(ctx controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return clusterdns.NewDNSAllocationController(ctx.ResourcesDBClient, ctx.FleetDBClient, ctx.BackendInformers, ctx.FleetInformers, ctx.ClustersServiceClient, ctx.Clock), nil
}
func registerDNSBackfillController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{Workers: 20, Instantiate: controllerconfig.WithCacheSyncs(instantiateDNSBackfillController, true)}
}
func instantiateDNSBackfillController(ctx controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return clusterdns.NewBackfillController(ctx.ResourcesDBClient, ctx.FleetDBClient, ctx.BackendInformers, ctx.FleetInformers, ctx.UnionKubeApplierInformers, ctx.Clock), nil
}

func registerHCPAlertEpisodesCachedReader() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers: 1,
		Instantiate: func(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
			return controllerContext.AlertEpisodesCachedReader, nil
		},
		Enabled: func(controllerContext controllerconfig.ControllerContext) bool {
			return controllerContext.AlertEpisodesCachedReader != nil
		},
	}
}

func Register(registry map[string]controllerconfig.ControllerRegistration) {
	registry[strings.ToLower(clusterhostedcluster.HostedClusterReleaseImagesManagementControllerName)] = registerHostedClusterReleaseImagesManagementController()
	registry[strings.ToLower(clusterdns.DNSAllocationControllerName)] = registerDNSAllocationController()
	registry[strings.ToLower(clusterdns.BackfillControllerName)] = registerDNSBackfillController()
	registry[strings.ToLower(clusterdns.CleanupControllerName)] = registerDNSClaimCleanupController()
	registry[strings.ToLower(rollout.BestVersionSelectionControllerName)] = registerBestVersionSelectionController()
	registry[strings.ToLower(rollout.StatusCollectorControllerName)] = registerStatusCollectorController()
	registry[strings.ToLower(rollout.InitialNormalClusterDesiredVersionControllerName)] = registerInitialNormalClusterDesiredVersionController()
	registry[strings.ToLower(rollout.MinorUpgradeNormalClusterDesiredVersionControllerName)] = registerMinorUpgradeNormalClusterDesiredVersionController()
	registry[strings.ToLower(rollout.ZStreamProgressiveDesiredVersionRolloutControllerName)] = registerZStreamProgressiveDesiredVersionRolloutController()
	registry[strings.ToLower(rollout.ForcedClusterDesiredVersionControllerName)] = registerForcedClusterDesiredVersionController()
	registry[strings.ToLower(rollout.RolloutSeedingControllerName)] = registerControlPlaneVersionRolloutSeedingController()
	registry[strings.ToLower(rollout.CincinnatiSeedingControllerName)] = registerControlPlaneVersionCincinnatiSeedingController()
	registry[strings.ToLower(rollout.RolloutRetirementControllerName)] = registerControlPlaneVersionRolloutRetirementController()
	registry[strings.ToLower(credentialrequestoperations.SystemAdminCredentialDispatchRequestCredentialControllerName)] = registerAdminCredentialsDispatchRequestCredentialController()
	registry[strings.ToLower(credentialrevocationoperations.SystemAdminCredentialDispatchRevokeCredentialsControllerName)] = registerAdminCredentialsDispatchRevokeCredentialsController()
	registry[strings.ToLower(credentialrequestoperations.SystemAdminCredentialOperationRequestCredentialPollControllerName)] = registerAdminCredentialsOperationRequestCredentialPollController()
	registry[strings.ToLower(credentialrevocationoperations.SystemAdminCredentialOperationRevokeCredentialsPollControllerName)] = registerAdminCredentialsOperationRevokeCredentialsPollController()
	registry[strings.ToLower(credentialrequestcreation.SystemAdminCredentialIssuanceObserverControllerName)] = registerAdminCredentialsIssuanceObserverController()
	registry[strings.ToLower(credentialrequestcreation.DesiresCreatorControllerName)] = registerAdminCredentialsDesiresCreatorController()
	registry[strings.ToLower(credentialrequestdeletion.SystemAdminCredentialPostIssuanceCleanupControllerName)] = registerAdminCredentialsPostIssuanceCleanupController()
	registry[strings.ToLower(credentialrequestdeletion.SystemAdminCredentialRevokedGCControllerName)] = registerAdminCredentialsRevokedGCController()
	registry[strings.ToLower(credentialrequestdeletion.SystemAdminCredentialClusterDeletionCleanupControllerName)] = registerAdminCredentialsClusterDeletionCleanupController()
	registry[strings.ToLower(credentialrevocationcreation.SystemAdminCredentialRevocationMarkRequestsControllerName)] = registerSystemAdminCredentialRevocationMarkRequestsController()
	registry[strings.ToLower(credentialrevocationcreation.RevocationDesiresControllerName)] = registerSystemAdminCredentialRevocationDesiresController()
	registry[strings.ToLower(credentialrevocationdeletion.SystemAdminCredentialRevocationCompletionControllerName)] = registerSystemAdminCredentialRevocationCompletionController()
	registry[strings.ToLower(credentialrevocationdeletion.SystemAdminCredentialRevocationDeletionControllerName)] = registerSystemAdminCredentialRevocationDeletionController()
	registry[strings.ToLower(denyassignments.ClusterDenyAssignmentControllerName)] = registerClusterDenyAssignmentController()
	registry[strings.ToLower(clustercreation.ClusterPendingClusterServiceIDAssignControllerName)] = registerClusterPendingClusterServiceIDAssignController()
	registry[strings.ToLower(clustercreation.ClusterClusterServiceCreateControllerName)] = registerClusterClusterServiceCreateController()
	registry[strings.ToLower(clusteroperations.OperationClusterCreateControllerName)] = registerOperationClusterCreateController()
	registry[strings.ToLower(clusteroperations.OperationClusterUpdateControllerName)] = registerOperationClusterUpdateController()
	registry[strings.ToLower(clusteroperations.OperationClusterDeleteControllerName)] = registerOperationClusterDeleteController()
	registry[strings.ToLower(clustervalidation.ClusterValidationAlwaysSuccessValidationControllerName)] = registerAlwaysSuccessClusterValidationController()
	registry[strings.ToLower(clusterversion.ControlPlaneActiveVersionsControllerName)] = registerControlPlaneActiveVersionsController()

	registry[strings.ToLower(clusterversion.TriggerControlPlaneUpgradeControllerName)] = registerTriggerControlPlaneUpgradeController()
	registry[strings.ToLower(clusterversion.AcceptControlPlaneMinorVersionControllerName)] = controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateAcceptControlPlaneMinorVersionController, true),
	}
	registry[strings.ToLower(clusterproperties.ClusterBaseDomainPrefixSyncControllerName)] = registerClusterBaseDomainPrefixSyncController()
	registry[strings.ToLower(clusterproperties.ClusterPropertiesSyncControllerName)] = registerClusterPropertiesSyncController()
	registry[strings.ToLower(clusterhostedcluster.ActualHostedClusterControllerName)] = registerActualHostedClusterController()
	registry[strings.ToLower(clusteridentity.ClusterIdentitySyncControllerName)] = registerClusterIdentitySyncController()
	registry[strings.ToLower(clusterstatus.ClusterDegradedAggregatorControllerName)] = registerClusterDegradedAggregatorController()
	registry[strings.ToLower(clusterstatus.ClusterRequirementsValidAggregatorControllerName)] = registerClusterRequirementsValidAggregatorController()
	registry[strings.ToLower(clusterproperties.DesiredControlPlaneSizeControllerName)] = registerDesiredControlPlaneSizeController()
	registry[strings.ToLower(clusterproperties.ServiceProviderClusterPropertiesSyncControllerName)] = registerServiceProviderClusterPropertiesSyncController()
	registry[strings.ToLower(clustervalidation.ClusterValidationAzureResourceProvidersRegistrationValidationControllerName)] = registerAzureRPRegistrationValidationController()
	registry[strings.ToLower(clustervalidation.ClusterValidationAzureClusterResourceGroupExistenceValidationControllerName)] = registerAzureClusterResourceGroupExistenceValidationController()
	registry[strings.ToLower(clustervalidation.ClusterValidationAzureClusterManagedIdentitiesExistenceValidationControllerName)] = registerAzureClusterManagedIdentitiesExistenceValidationController()
	registry[strings.ToLower(clustervalidation.ClusterValidationControlPlaneIdentitiesPermissionsClusterValidationControllerName)] = registerControlPlaneIdentitiesPermissionsValidationController()
	registry[strings.ToLower(clustervalidation.ClusterValidationDataPlaneIdentitiesPermissionsValidationControllerName)] = registerDataPlaneIdentitiesPermissionsValidationController()
	registry[strings.ToLower(clustervalidation.ClusterValidationContainerRegistryPullCredentialsPermissionValidationControllerName)] = registerContainerRegistryPullCredentialsValidationController()
	registry[strings.ToLower(clustervalidation.ClusterValidationAzureClusterVnetIntegrationSubnetSizeValidationControllerName)] = registerAzureClusterVnetIntegrationSubnetSizeValidationController()
	registry[strings.ToLower(clusterreaddesires.CreateClusterScopedReadDesiresControllerName)] = registerCreateClusterScopedReadDesiresController()
	registry[strings.ToLower(clustercreation.CreateServiceProviderClusterControllerName)] = registerCreateServiceProviderClusterController()
	registry[strings.ToLower(controllerutils.ManagedResourceGroupWatchingControllerName)] = registerOrphanedManagedResourceGroupWatchingController()
	registry[strings.ToLower(clusterazureresources.ManagedResourceGroupControllerName)] = registerEnsureManagedResourceGroupController()
	registry[strings.ToLower(clusterdeletion.ClusterClusterServiceDeleteDispatchControllerName)] = registerClusterDeletionClusterServiceDeleteDispatchController()
	registry[strings.ToLower(clusterdeletion.ClusterDeletionClusterServiceIDClearerControllerName)] = registerClusterClusterServiceIDClearerController()
	registry[strings.ToLower(clusterdeletion.ClusterCredentialDeletionMarkerControllerControllerName)] = registerClusterCredentialDeletionMarkerController()
	registry[strings.ToLower(clusterdeletion.ClusterChildResourcesCleanupControllerControllerName)] = registerClusterChildResourcesCleanupController()
	registry[strings.ToLower(clusterdeletion.ClusterDeletionControllerControllerName)] = registerClusterDeletionController()
	registry[strings.ToLower(clusterupdate.ClusterClusterServiceUpdateDispatchControllerName)] = registerClusterClusterServiceUpdateDispatchController()
	registry[strings.ToLower(clusterplacement.ManagementClusterPlacementSyncControllerName)] = registerPlacementSyncController()
	registry[strings.ToLower(clusterplacement.PlacementControllerName)] = registerPlacementController()
	registry[strings.ToLower(clusterplacement.PendingCleanupControllerName)] = registerPendingCleanupController()
	registry[strings.ToLower(clusterbackups.BackupScheduleControllerName)] = registerBackupScheduleController()
	registry[strings.ToLower(clusterk8sresources.IngressCertificateControllerName)] = registerIngressCertificateController()
	registry[strings.ToLower(clusterk8sresources.KubeAPIServerServingCertificateControllerName)] = registerKubeAPIServerServingCertificateController()
	registry[strings.ToLower(clusterazureresources.KubeAPIServerTLSCertificateControllerName)] = registerKubeAPIServerTLSCertificateController()
	registry[strings.ToLower(clusterazureresources.IngressTLSCertificateControllerName)] = registerIngressTLSCertificateController()
	registry[strings.ToLower(clusteridentity.FetchMSIIdentitiesInfoControllerName)] = registerFetchMSIIdentitiesInfoController()
	registry[strings.ToLower(clusteridentity.FetchDataPlaneOperatorsManagedIdentitiesInfoControllerName)] = registerFetchDataPlaneOperatorsManagedIdentitiesInfoController()
	registry[strings.ToLower(clusteridentity.FetchManagedIdentitiesInfoControllerName)] = registerFetchManagedIdentitiesInfoController()
	registry[strings.ToLower(clusterdataplaneworkloads.DataPlaneWorkloadIdentityOIDCFederationIntentControllerName)] = registerDataPlaneWorkloadsOIDCFederationIntentController()
	registry[strings.ToLower(clusterdataplaneworkloads.DataPlaneWorkloadIdentityOIDCFederationControllerName)] = registerDataPlaneWorkloadsOIDCFederationController()
	registry[strings.ToLower(clusterroleassignments.RoleAssignmentsControllerName)] = registerIdentityRoleAssignmentsController()
	registry[strings.ToLower(mockfparoleassignments.MockFPARoleAssignmentsIntentControllerName)] = registerMockFPARoleAssignmentIntentController()
	registry[strings.ToLower(mockfparoleassignments.MockFPARoleAssignmentsControllerName)] = registerMockFPARoleAssignmentsController()
	registry[strings.ToLower(clusterbackups.KeyRotationBackupControllerName)] = registerKeyRotationBackupController()
	registry[strings.ToLower(alertepisodes.HCPAlertEpisodesCachedReaderControllerName)] = registerHCPAlertEpisodesCachedReader()
	registry[strings.ToLower(clusterautonode.AutoNodeEnablerControllerName)] = registerAutoNodeEnablerController()
	registry[strings.ToLower(clusterautonode.AutoNodeStatusControllerName)] = registerAutoNodeStatusController()
}
