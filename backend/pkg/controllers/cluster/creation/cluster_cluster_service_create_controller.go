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

package creation

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/blang/semver/v4"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	arohcpv1alpha1 "github.com/openshift-online/ocm-sdk-go/arohcp/v1alpha1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/azureresourcesapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/coreapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/nodepoolegresspubliciphelpers"
	"github.com/Azure/ARO-HCP/internal/cpoutofband"
	cpoutofbandhelpers "github.com/Azure/ARO-HCP/internal/cpoutofband/helpers"
	"github.com/Azure/ARO-HCP/internal/database/informers/azureresourcesinformers"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/azureresourceslisters"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/database/listers/fleetlisters"
	"github.com/Azure/ARO-HCP/internal/ocm"
	"github.com/Azure/ARO-HCP/internal/utils"
)

type clusterClusterServiceCreateSyncer struct {
	resourcesDBClient            corecosmosstorage.ResourcesDBClient
	clusterLister                corelisters.ClusterLister
	serviceProviderClusterLister corelisters.ServiceProviderClusterLister
	subscriptionLister           corelisters.SubscriptionLister
	managementClusterLister      fleetlisters.ManagementClusterLister
	rolloutLister                fleetlisters.ControlPlaneVersionRolloutLister
	deploymentStackDesireLister  azureresourceslisters.DeploymentStackDesireLister
	clustersServiceClient        ocm.ClusterServiceClientSpec
	// denyAssignmentsEnabled mirrors whether the ClusterDenyAssignment controller runs (i.e. a real
	// FPA is available). When false, cluster creation must not wait for deny assignments to be
	// created, because nothing creates them.
	denyAssignmentsEnabled bool
	// mockFirstPartyApplicationRoleAssignmentsEnabled mirrors whether the MockFPARoleAssignments controller runs (i.e.
	// no real FPA is available). When true, cluster creation must wait for the mock FPA principal to
	// hold Owner over the managed resource group before posting to Cluster Service, because Cluster
	// Service provisions into that managed resource group as the mock FPA and cannot do so without
	// the grant. When false (a real FPA is available), the FPA already holds ambient permissions, so
	// there is no per-cluster grant to wait for and nothing publishes one.
	mockFirstPartyApplicationRoleAssignmentsEnabled bool
}

var _ controllerutils.ClusterSyncer = (*clusterClusterServiceCreateSyncer)(nil)

const ClusterClusterServiceCreateControllerName = "ClusterClusterServiceCreate"

func NewClusterClusterServiceCreateController(
	resourcesDBClient corecosmosstorage.ResourcesDBClient,
	clustersServiceClient ocm.ClusterServiceClientSpec,
	managementClusterLister fleetlisters.ManagementClusterLister,
	rolloutLister fleetlisters.ControlPlaneVersionRolloutLister,
	backendInformers coreinformers.BackendInformers,
	azureResourcesInformers azureresourcesinformers.AzureResourcesInformers,
	denyAssignmentsEnabled bool,
	mockFirstPartyApplicationRoleAssignmentsEnabled bool,
) controllerutils.Controller {
	_, clusterLister := backendInformers.Clusters()
	_, serviceProviderClusterLister := backendInformers.ServiceProviderClusters()
	_, subscriptionLister := backendInformers.Subscriptions()
	syncer := &clusterClusterServiceCreateSyncer{
		resourcesDBClient:            resourcesDBClient,
		clusterLister:                clusterLister,
		serviceProviderClusterLister: serviceProviderClusterLister,
		subscriptionLister:           subscriptionLister,
		managementClusterLister:      managementClusterLister,
		rolloutLister:                rolloutLister,
		clustersServiceClient:        clustersServiceClient,
		denyAssignmentsEnabled:       denyAssignmentsEnabled,
		mockFirstPartyApplicationRoleAssignmentsEnabled: mockFirstPartyApplicationRoleAssignmentsEnabled,
	}

	controller := controllerutils.NewClusterWatchingController(
		ClusterClusterServiceCreateControllerName,
		resourcesDBClient,
		backendInformers,
		nil,
		time.Minute,
		syncer,
	)
	controller.AddInterestingResource(coreapi.ClusterResourceType, "*")
	controller.AddInterestingResource(coreapi.ServiceProviderClusterResourceType, coreapi.ServiceProviderClusterResourceName)
	controller.AddInterestingResource(azcorearm.SubscriptionResourceType, "*")
	controller.AddInterestingResource(fleetapi.ManagementClusterResourceType, fleetapi.ManagementClusterResourceName)

	deploymentStackDesireInformer, deploymentStackDesireLister := azureResourcesInformers.DeploymentStackDesires()
	syncer.deploymentStackDesireLister = deploymentStackDesireLister
	if err := controller.QueueForChildInformers(0, deploymentStackDesireInformer); err != nil {
		panic(err)
	}
	controller.AddInterestingResource(azureresourcesapi.ClusterScopedDeploymentStackDesireResourceType, azureresourcesapi.NodePoolEgressPublicIPsDeploymentStackDesireName)
	if mockFirstPartyApplicationRoleAssignmentsEnabled {
		controller.AddInterestingResource(azureresourcesapi.ClusterScopedDeploymentStackDesireResourceType, azureresourcesapi.MockFPARoleAssignmentsDeploymentStackDesireName)
	}

	return controller
}

func (c *clusterClusterServiceCreateSyncer) needsWork(ctx context.Context, cluster *coreapi.Cluster) bool {
	if cluster.ServiceProviderProperties.DeletionTimestamp != nil ||
		cluster.ServiceProviderProperties.PendingClusterServiceID == nil ||
		(cluster.ServiceProviderProperties.ClusterServiceID != nil &&
			len(cluster.ServiceProviderProperties.ClusterServiceID.String()) > 0) {
		return false
	}

	// Placement gate: creating the Cluster Service cluster needs the scheduler's
	// chosen management cluster (ServiceProviderCluster.Spec.ManagementClusterResourceID)
	// to pin the Cluster Service provision shard. Reading it from the
	// ServiceProviderCluster informer cache here keeps the Cluster Service
	// ListClusters lookup in SyncOnce from running until placement is resolved; the
	// ServiceProviderCluster update the PlacementController makes then re-triggers
	// this cluster.
	serviceProviderCluster, err := c.serviceProviderClusterLister.Get(ctx, cluster.ID.SubscriptionID, cluster.ID.ResourceGroupName, cluster.ID.Name)
	if err != nil {
		// A missing ServiceProviderCluster just means placement is not resolved yet;
		// stay quiet and let the PlacementController's write re-trigger us. Any other
		// cache error is unexpected and would otherwise silently skip creation, so log
		// it while still holding the placement gate.
		if !cosmosstorageutils.IsNotFoundError(err) {
			utils.LoggerFromContext(ctx).Error(err, "failed to get ServiceProviderCluster from cache; treating placement as unresolved")
		}
		return false
	}
	return serviceProviderCluster.Spec.ManagementClusterResourceID != nil
}

func (c *clusterClusterServiceCreateSyncer) SyncOnce(ctx context.Context, key controllerutils.HCPClusterKey) error {
	logger := utils.LoggerFromContext(ctx)

	// Quick cache lookup first to see if work is needed
	cluster, err := c.clusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(err)
	}

	if !c.needsWork(ctx, cluster) {
		return nil
	}

	// Confirm against the live document to make sure the cluster hasn't been deleted or modified since we last checked
	cluster, err = c.resourcesDBClient.HCPClusters(key.SubscriptionID, key.ResourceGroupName).Get(ctx, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(err)
	}

	if !c.needsWork(ctx, cluster) {
		return nil
	}

	existingServiceProviderCluster, err := c.serviceProviderClusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get ServiceProviderCluster: %w", err))
	}

	ready, err := c.createPreconditionDesiredVersionResolved(ctx, existingServiceProviderCluster)
	if err != nil {
		return utils.TrackError(err)
	}
	if !ready {
		return nil
	}

	ready, err = c.createPreconditionMockFPARoleAssignmentsCreated(ctx, key, existingServiceProviderCluster)
	if err != nil {
		return utils.TrackError(err)
	}
	if !ready {
		return nil
	}

	ready, err = c.createPreconditionDenyAssignmentsCreated(ctx, existingServiceProviderCluster)
	if err != nil {
		return utils.TrackError(err)
	}
	if !ready {
		return nil
	}

	ready, err = c.createPreconditionDataPlaneOIDCFederationCreated(ctx, cluster, existingServiceProviderCluster)
	if err != nil {
		return utils.TrackError(err)
	}
	if !ready {
		return nil
	}

	subscription, err := c.subscriptionLister.Get(ctx, key.SubscriptionID)
	if err != nil {
		return utils.TrackError(err)
	}
	if subscription.Properties == nil || subscription.Properties.TenantId == nil {
		return utils.TrackError(fmt.Errorf("subscription %s has no tenantId", key.SubscriptionID))
	}
	tenantID := *subscription.Properties.TenantId
	mrg := cluster.CustomerProperties.Platform.ManagedResourceGroup

	csCtx, cancel := context.WithTimeout(ctx, controllerutils.CSWriteTimeout)
	defer cancel()

	csCluster, err := ocm.FindClusterByAzureInfo(csCtx, c.clustersServiceClient, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, tenantID, mrg)
	if err != nil {
		return utils.TrackError(err)
	}

	if csCluster == nil {
		// Adoption must remain possible before DNS allocation/backfill. This
		// precondition gates only a new POST, unlike the prerequisites above.
		if !c.createPreconditionDNSAllocated(ctx, cluster) {
			return nil
		}
		ready, err := c.createPreconditionNodePoolEgressPublicIPs(ctx, cluster, existingServiceProviderCluster, subscription)
		if err != nil {
			return utils.TrackError(err)
		}
		if !ready {
			return nil
		}
		csCluster, err = c.createClusterServiceCluster(csCtx, cluster, existingServiceProviderCluster, tenantID)
		if err != nil {
			return utils.TrackError(fmt.Errorf("failed to create cluster in CS: %w", err))
		}
	}

	csInternalID, err := metadataapi.NewInternalID(csCluster.HREF())
	if err != nil {
		return utils.TrackError(err)
	}

	logger.Info("Storing ClusterServiceID on cluster document", "clusterServiceID", csInternalID.String())
	replacement := cluster.DeepCopy()
	replacement.ServiceProviderProperties.PendingClusterServiceID = nil
	replacement.ServiceProviderProperties.ClusterServiceID = &csInternalID
	_, err = c.resourcesDBClient.HCPClusters(key.SubscriptionID, key.ResourceGroupName).Replace(ctx, replacement, nil)
	if cosmosstorageutils.IsPreconditionFailedError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to replace Cluster: %w", err))
	}

	return nil
}

func (c *clusterClusterServiceCreateSyncer) createPreconditionDNSAllocated(ctx context.Context, cluster *coreapi.Cluster) bool {
	if len(cluster.ServiceProviderProperties.DNS.BaseDomain) == 0 || len(cluster.CustomerProperties.DNS.BaseDomainPrefix) == 0 {
		utils.LoggerFromContext(ctx).Info("Waiting for DNS allocation before creating cluster in CS")
		return false
	}
	return true
}

// createPreconditionDesiredVersionResolved reports whether the fleet version
// rollout controllers have written the resolved desired version to the
// ServiceProviderCluster. Returns (false, nil) when this controller should wait
// and retry.
func (c *clusterClusterServiceCreateSyncer) createPreconditionDesiredVersionResolved(ctx context.Context, serviceProviderCluster *coreapi.ServiceProviderCluster) (bool, error) {
	logger := utils.LoggerFromContext(ctx)

	if serviceProviderCluster.Spec.ControlPlaneVersion.DesiredVersion != nil {
		return true, nil
	}
	logger.Info("DesiredVersion not yet set, waiting for the fleet version rollout controllers")
	return false, nil
}

// createPreconditionDenyAssignmentsCreated reports whether the ClusterDenyAssignment
// controller has finished creating all deny assignments.
// Returns (false, nil) when this controller should wait and retry.
func (c *clusterClusterServiceCreateSyncer) createPreconditionDenyAssignmentsCreated(ctx context.Context, serviceProviderCluster *coreapi.ServiceProviderCluster) (bool, error) {
	logger := utils.LoggerFromContext(ctx)

	if !c.denyAssignmentsEnabled {
		// Deny assignments require a real First Party Application (stage/prod). Where the FPA is not
		// available (dev/int, MI mock), the ClusterDenyAssignment controller is disabled, so there is
		// nothing to wait for and creation must not block on it.
		return true, nil
	}

	denyAssignments := serviceProviderCluster.Status.AzureResources.DenyAssignments
	if len(denyAssignments.PendingAzureResources) == 0 &&
		len(denyAssignments.AzureResources) > 0 &&
		denyAssignments.EarliestRecheckTime != nil {
		return true, nil
	}
	pendingTypes := make([]string, 0, len(denyAssignments.PendingAzureResources))
	for _, denyAssignmentReference := range denyAssignments.PendingAzureResources {
		pendingTypes = append(pendingTypes, denyAssignmentReference.DenyAssignmentType)
	}
	logger.Info("Deny assignments not yet created, waiting for ClusterDenyAssignment controller",
		"pendingDenyAssignmentTypes", pendingTypes)
	return false, nil
}

// createPreconditionMockFPARoleAssignmentsCreated reports whether the mock First Party
// Application role assignments over the managed resource group are live in Azure. In
// environments without a real FPA the mock FPA principal must hold these grants (Owner over
// the managed resource group) before Cluster Service can provision into that resource group
// as the mock FPA, so a POST must wait until they are confirmed.
//
// Returns (true, nil) immediately when the MockFPARoleAssignments controller is not running
// (a real FPA is available): the FPA then holds ambient permissions, nothing publishes a
// per-cluster grant, and waiting would block creation forever. This mirrors how
// createPreconditionDenyAssignmentsCreated no-ops when deny assignments are disabled.
//
// Readiness is read from the mock FPA DeploymentStackDesire's observed Azure state via
// coreapihelpers.MockFPARoleAssignmentsConfigured, which gates on the observation being
// current (ObservedSpecHash matches the published spec), the apply having succeeded, and
// every desired assignment being managed. Reading the whole desired set from the status
// map means this scales to more than one role assignment without changes here. An empty
// map (the grant intent has not been recorded yet, the common case for a fresh cluster) is
// reported as not configured, so the POST waits. Returns (false, nil) when this controller
// should wait and retry.
func (c *clusterClusterServiceCreateSyncer) createPreconditionMockFPARoleAssignmentsCreated(ctx context.Context, key controllerutils.HCPClusterKey, serviceProviderCluster *coreapi.ServiceProviderCluster) (bool, error) {
	logger := utils.LoggerFromContext(ctx)

	if !c.mockFirstPartyApplicationRoleAssignmentsEnabled {
		return true, nil
	}

	desire, err := c.deploymentStackDesireLister.GetForCluster(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, azureresourcesapi.MockFPARoleAssignmentsDeploymentStackDesireName)
	if cosmosstorageutils.IsNotFoundError(err) {
		logger.Info("Mock FPA role assignments DeploymentStackDesire not yet published, waiting for MockFPARoleAssignments controller")
		return false, nil
	}
	if err != nil {
		return false, utils.TrackError(fmt.Errorf("failed to get mock FPA role assignments DeploymentStackDesire: %w", err))
	}

	configured, err := coreapihelpers.MockFPARoleAssignmentsConfigured(&serviceProviderCluster.Status, desire)
	if err != nil {
		return false, utils.TrackError(err)
	}
	if !configured {
		logger.Info("Mock FPA role assignments not yet live in Azure, waiting for MockFPARoleAssignments controller")
		return false, nil
	}
	return true, nil
}

func (syncer *clusterClusterServiceCreateSyncer) createPreconditionNodePoolEgressPublicIPs(ctx context.Context, cluster *coreapi.Cluster, serviceProviderCluster *coreapi.ServiceProviderCluster, subscription *coreapi.Subscription) (bool, error) {
	if !nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsApplicable(cluster) {
		return true, nil
	}
	spec, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsDesiredSpec(cluster, serviceProviderCluster, subscription)
	if err != nil || spec == nil {
		return false, err
	}
	reserved, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsReserved(cluster, serviceProviderCluster)
	if err != nil || !reserved {
		return false, err
	}
	desire, err := syncer.deploymentStackDesireLister.GetForCluster(ctx, cluster.ID.SubscriptionID, cluster.ID.ResourceGroupName, cluster.ID.Name, azureresourcesapi.NodePoolEgressPublicIPsDeploymentStackDesireName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return false, nil
	}
	if err != nil {
		return false, utils.TrackError(err)
	}
	return nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsReady(*spec, desire, serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs)
}

func (c *clusterClusterServiceCreateSyncer) createClusterServiceCluster(ctx context.Context, cluster *coreapi.Cluster, serviceProviderCluster *coreapi.ServiceProviderCluster, tenantID string) (*arohcpv1alpha1.Cluster, error) {
	logger := utils.LoggerFromContext(ctx)

	provisionShardID, err := c.provisionShardID(ctx, serviceProviderCluster)
	if err != nil {
		return nil, utils.TrackError(err)
	}

	// A cluster pinned to an out-of-band version is created in Cluster Service
	// at a recognized substitute version: the version it would run without the
	// pin — the channel's best exact version, or for a nightly cluster the exact
	// nightly build set on it — and the one whose out-of-band payload the
	// cluster resources controller serves.
	// createPreconditionOutOfBandCSVersionResolved guarantees it is resolved by
	// now.
	var desiredVersionExcludingOutOfBand *semver.Version
	if cpoutofband.IsOutOfBandControlPlaneVersion(serviceProviderCluster.Spec.ControlPlaneVersion.DesiredVersion.String()) {
		substitute, substituteErr := cpoutofbandhelpers.RecognizedVersionForOutOfBandPin(ctx, c.rolloutLister, cluster, *serviceProviderCluster.Spec.ControlPlaneVersion.DesiredVersion)
		if substituteErr != nil {
			return nil, utils.TrackError(substituteErr)
		}
		desiredVersionExcludingOutOfBand = substitute
		logger.Info("Desired version excluding out-of-band", "desiredVersionExcludingOutOfBand", desiredVersionExcludingOutOfBand)
	}

	csClusterBuilder, err := ocm.BuildCSCluster(cluster.ID, tenantID, cluster, nil, nil, serviceProviderCluster, desiredVersionExcludingOutOfBand)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to build CS cluster: %w", err))
	}
	// Pin the CS provision shard for the scheduler-selected management cluster via
	// the SDK builder method.
	csClusterBuilder.ProvisionShardID(provisionShardID)
	clusterServiceUID := cluster.ServiceProviderProperties.PendingClusterServiceID.ClusterID()

	versionSentForCSVersionCalculation := serviceProviderCluster.Spec.ControlPlaneVersion.DesiredVersion.String()
	if desiredVersionExcludingOutOfBand != nil {
		// Cluster Service is created at the recognized substitute version, not
		// at the pin version.
		versionSentForCSVersionCalculation = desiredVersionExcludingOutOfBand.String()
	}
	logger.Info("Creating cluster in Cluster Service", "versionSentForCSVersionCalculation", versionSentForCSVersionCalculation)
	result, err := c.clustersServiceClient.PostCluster(ctx, csClusterBuilder)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("PostCluster failed: %w", err))
	}

	if result.ID() != clusterServiceUID {
		return nil, fmt.Errorf("cluster-service did not use our ID: %q versus %q", result.ID(), clusterServiceUID)
	}

	return result, nil
}

// provisionShardID resolves the Cluster Service provision shard ID for the
// management cluster the scheduler pinned on
// ServiceProviderCluster.Spec.ManagementClusterResourceID. The caller sets it on
// the CS cluster via ClusterBuilder.ProvisionShardID so the new CS cluster is
// created on the correct provision shard.
func (c *clusterClusterServiceCreateSyncer) provisionShardID(ctx context.Context, serviceProviderCluster *coreapi.ServiceProviderCluster) (string, error) {
	managementClusterResourceID := serviceProviderCluster.Spec.ManagementClusterResourceID
	if managementClusterResourceID == nil {
		return "", utils.TrackError(fmt.Errorf("ServiceProviderCluster has no Spec.ManagementClusterResourceID; placement is not resolved"))
	}
	// A management cluster is a singleton within a stamp, so its resource ID is
	// .../stamps/<stampIdentifier>/managementClusters/default and the lister is
	// keyed by the stamp identifier (the parent segment's name).
	if managementClusterResourceID.Parent == nil {
		return "", utils.TrackError(fmt.Errorf("management cluster resource ID %q has no parent stamp", managementClusterResourceID.String()))
	}
	stampIdentifier := managementClusterResourceID.Parent.Name

	managementCluster, err := c.managementClusterLister.Get(ctx, stampIdentifier)
	if cosmosstorageutils.IsNotFoundError(err) {
		return "", utils.TrackError(fmt.Errorf("management cluster %q not found", managementClusterResourceID.String()))
	}
	if err != nil {
		return "", utils.TrackError(fmt.Errorf("failed to get management cluster %q: %w", managementClusterResourceID.String(), err))
	}

	if managementCluster.Status.ClusterServiceProvisionShardID == nil {
		return "", utils.TrackError(fmt.Errorf("management cluster %q has no ClusterServiceProvisionShardID", managementClusterResourceID.String()))
	}

	return managementCluster.Status.ClusterServiceProvisionShardID.ID(), nil
}

// createPreconditionDataPlaneOIDCFederationCreated reports whether the
// DataPlaneOIDCFederation controller has ensured OIDC federation for every
// data-plane operator identity the cluster currently requires. Each operator
// is checked individually against
// ServiceProviderCluster.Status.ManagedIdentitiesWithDataPlaneWorkloadsOIDCFederation
// rather than inspecting whichever assignments already exist there: an
// operator whose identity metadata has not resolved yet has no entry in that
// map at all, so a check that only iterated the map would report readiness
// before every required operator was even considered. Every operator is
// checked, even after the first miss, so the logged message names every
// operator still pending rather than only the first one found.
// Returns (false, nil) when this controller should wait and retry.
func (c *clusterClusterServiceCreateSyncer) createPreconditionDataPlaneOIDCFederationCreated(ctx context.Context, cluster *coreapi.Cluster, serviceProviderCluster *coreapi.ServiceProviderCluster) (bool, error) {
	logger := utils.LoggerFromContext(ctx)

	dataPlaneOIDCFederation := serviceProviderCluster.Status.ManagedIdentitiesWithDataPlaneWorkloadsOIDCFederation
	var pending []string
	for operatorName, resourceID := range cluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.DataPlaneOperators {
		key := coreapi.DataplaneOIDCFederationAssignmentKey{IdentityResourceID: strings.ToLower(resourceID.String()), OperatorName: operatorName}
		status := dataPlaneOIDCFederation[key]
		if status == nil || !coreapihelpers.IsDataplaneOIDCFederationAssignmentTargetIdentityEnsured(status) {
			pending = append(pending, fmt.Sprintf("%s: %s", operatorName, resourceID))
		}
	}
	if len(pending) == 0 {
		return true, nil
	}
	slices.Sort(pending)
	logger.Info("Data-plane OIDC federation not yet ensured, waiting for DataPlaneOIDCFederation controller",
		"pendingDataPlaneOIDCFederation", pending)
	return false, nil
}
