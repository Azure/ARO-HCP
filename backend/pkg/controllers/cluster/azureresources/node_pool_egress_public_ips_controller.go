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

package azureresources

import (
	"context"
	"fmt"
	"strings"
	"time"

	"k8s.io/utils/ptr"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/azureresourcesapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/azureresourcesapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/azureresourcescosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/nodepoolegresspubliciphelpers"
	controllerutil "github.com/Azure/ARO-HCP/internal/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/azureresourcesinformers"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/azureresourceslisters"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const NodePoolEgressPublicIPsControllerName = "NodePoolEgressPublicIPs"

type nodePoolEgressPublicIPsSyncer struct {
	resourcesDBClient            corecosmosstorage.ResourcesDBClient
	clusterLister                corelisters.ClusterLister
	serviceProviderClusterLister corelisters.ServiceProviderClusterLister
	subscriptionLister           corelisters.SubscriptionLister
	deploymentStackDesireLister  azureresourceslisters.DeploymentStackDesireLister
	azureResourcesDBClient       azureresourcescosmosstorage.AzureResourcesDBClient
}

var _ controllerutils.ClusterSyncer = (*nodePoolEgressPublicIPsSyncer)(nil)

func NewNodePoolEgressPublicIPsController(resourcesDBClient corecosmosstorage.ResourcesDBClient, azureResourcesDBClient azureresourcescosmosstorage.AzureResourcesDBClient, backendInformers coreinformers.BackendInformers, azureResourcesInformers azureresourcesinformers.AzureResourcesInformers) controllerutils.Controller {
	_, clusterLister := backendInformers.Clusters()
	_, serviceProviderClusterLister := backendInformers.ServiceProviderClusters()
	_, subscriptionLister := backendInformers.Subscriptions()
	desireInformer, desireLister := azureResourcesInformers.DeploymentStackDesires()
	syncer := &nodePoolEgressPublicIPsSyncer{
		resourcesDBClient:            resourcesDBClient,
		clusterLister:                clusterLister,
		serviceProviderClusterLister: serviceProviderClusterLister,
		subscriptionLister:           subscriptionLister,
		deploymentStackDesireLister:  desireLister,
		azureResourcesDBClient:       azureResourcesDBClient,
	}
	controller := controllerutils.NewClusterWatchingController(NodePoolEgressPublicIPsControllerName, resourcesDBClient, backendInformers, nil, time.Minute, syncer)
	controller.AddInterestingResource(coreapi.ClusterResourceType, "*")
	controller.AddInterestingResource(coreapi.ServiceProviderClusterResourceType, coreapi.ServiceProviderClusterResourceName)
	if err := controller.QueueForChildInformers(0, desireInformer); err != nil {
		panic(err)
	}
	controller.AddInterestingResource(azureresourcesapi.ClusterScopedDeploymentStackDesireResourceType, azureresourcesapi.NodePoolEgressPublicIPsDeploymentStackDesireName)
	return controller
}

func (syncer *nodePoolEgressPublicIPsSyncer) needsWork(cluster *coreapi.Cluster, serviceProviderCluster *coreapi.ServiceProviderCluster) bool {
	if !nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsApplicable(cluster) {
		return false
	}
	if cluster.ServiceProviderProperties.DeletionTimestamp != nil {
		return true
	}
	return len(controllerutils.ClusterServiceIDForCluster(cluster)) > 0 && serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource != nil
}

func (s *nodePoolEgressPublicIPsSyncer) SyncOnce(ctx context.Context, key controllerutils.HCPClusterKey) error {
	cluster, err := s.clusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(err)
	}
	serviceProviderCluster, err := s.serviceProviderClusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(err)
	}
	if !s.needsWork(cluster, serviceProviderCluster) {
		return nil
	}
	if cluster.ServiceProviderProperties.DeletionTimestamp != nil {
		return s.syncDeletion(ctx, key)
	}
	return s.ensureNodePoolEgressPublicIPs(ctx, key, cluster, serviceProviderCluster)
}

func (s *nodePoolEgressPublicIPsSyncer) syncDeletion(ctx context.Context, key controllerutils.HCPClusterKey) error {
	crud, err := s.azureResourcesDBClient.DeploymentStackDesiresForCluster(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if err != nil {
		return utils.TrackError(err)
	}
	err = crud.Delete(ctx, azureresourcesapi.NodePoolEgressPublicIPsDeploymentStackDesireName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	return utils.TrackError(err)
}

func (s *nodePoolEgressPublicIPsSyncer) ensureNodePoolEgressPublicIPs(ctx context.Context, key controllerutils.HCPClusterKey, cluster *coreapi.Cluster, serviceProviderCluster *coreapi.ServiceProviderCluster) error {
	clusterServiceID := controllerutils.ClusterServiceIDForCluster(cluster)
	scope := serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource
	subscription, err := s.subscriptionLister.Get(ctx, key.SubscriptionID)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(err)
	}
	if subscription.Properties == nil || len(ptr.Deref(subscription.Properties.TenantId, "")) == 0 {
		return utils.TrackError(fmt.Errorf("subscription %q has no tenant ID", key.SubscriptionID))
	}
	expectedPublicIPResourceIDs, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPResourceIDs(scope, clusterServiceID)
	if err != nil {
		return utils.TrackError(err)
	}
	spec, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsDeploymentStackSpec(scope, expectedPublicIPResourceIDs, cluster.Location, *subscription.Properties.TenantId)
	if err != nil {
		return utils.TrackError(err)
	}
	reservedIDs := serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs
	if controllerutil.NeedsUpdate(reservedIDs, expectedPublicIPResourceIDs) {
		replacement := serviceProviderCluster.DeepCopy()
		replacement.Status.ReservedNodePoolEgressPublicIPResourceIDs = expectedPublicIPResourceIDs
		_, err = s.resourcesDBClient.ServiceProviderClusters(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName).Replace(ctx, replacement, nil)
		if cosmosstorageutils.IsPreconditionFailedError(err) {
			return nil
		}
		return utils.TrackError(err)
	}
	return s.createOrUpdateNodePoolEgressPublicIPStackDesire(ctx, key, spec)
}

func (s *nodePoolEgressPublicIPsSyncer) createOrUpdateNodePoolEgressPublicIPStackDesire(ctx context.Context, key controllerutils.HCPClusterKey, spec azureresourcesapi.DeploymentStackDesireSpec) error {
	existing, err := s.deploymentStackDesireLister.GetForCluster(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, azureresourcesapi.NodePoolEgressPublicIPsDeploymentStackDesireName)
	absent := cosmosstorageutils.IsNotFoundError(err)
	if err != nil && !absent {
		return utils.TrackError(err)
	}
	crud, err := s.azureResourcesDBClient.DeploymentStackDesiresForCluster(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if err != nil {
		return utils.TrackError(err)
	}
	if absent {
		resourceID, err := azureresourcesapihelpers.ToClusterScopedDeploymentStackDesireResourceID(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, azureresourcesapi.NodePoolEgressPublicIPsDeploymentStackDesireName)
		if err != nil {
			return utils.TrackError(err)
		}
		_, err = crud.Create(ctx, &azureresourcesapi.DeploymentStackDesire{
			CosmosMetadata: coreapi.CosmosMetadata{ResourceID: resourceID, PartitionKey: strings.ToLower(key.SubscriptionID)},
			Spec:           spec,
		}, nil)
		if cosmosstorageutils.IsConflictError(err) {
			return nil
		}
		return utils.TrackError(err)
	}
	if !controllerutil.ResourceIDsEqual(existing.Spec.TargetResourceID, spec.TargetResourceID) {
		return utils.TrackError(fmt.Errorf("node-pool egress public IP deployment stack target is immutable"))
	}
	spec.TargetResourceID = existing.Spec.TargetResourceID
	existingHash, err := azureresourcesapihelpers.DeploymentStackDesireSpecHash(existing.Spec)
	if err != nil {
		return utils.TrackError(err)
	}
	desiredHash, err := azureresourcesapihelpers.DeploymentStackDesireSpecHash(spec)
	if err != nil {
		return utils.TrackError(err)
	}
	if existingHash == desiredHash {
		return nil
	}
	replacement := existing.DeepCopy()
	replacement.Spec = spec
	_, err = crud.Replace(ctx, replacement, nil)
	if cosmosstorageutils.IsPreconditionFailedError(err) {
		return nil
	}
	return utils.TrackError(err)
}
