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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"k8s.io/utils/ptr"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeploymentstacks/v2"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/azureresourcesapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/azureresourcesapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/azureresourcescosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	controllerutil "github.com/Azure/ARO-HCP/internal/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/azureresourcesinformers"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/azureresourceslisters"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const NodePoolEgressPublicIPsControllerName = "NodePoolEgressPublicIPs"

const (
	nodePoolEgressPublicIPCount      = 9
	nodePoolEgressPublicIPAPIVersion = "2024-05-01"
)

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

func (syncer *nodePoolEgressPublicIPsSyncer) needsWork(cluster *coreapi.Cluster) bool {
	if !NodePoolEgressPublicIPsApplicable(cluster) {
		return false
	}
	return len(controllerutils.ClusterServiceIDForCluster(cluster)) > 0 && len(cluster.Location) > 0
}

func (s *nodePoolEgressPublicIPsSyncer) SyncOnce(ctx context.Context, key controllerutils.HCPClusterKey) error {
	cluster, err := s.clusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(err)
	}
	if cluster.ServiceProviderProperties.DeletionTimestamp != nil {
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
	if !s.needsWork(cluster) {
		return nil
	}
	csID := controllerutils.ClusterServiceIDForCluster(cluster)
	serviceProviderCluster, err := s.serviceProviderClusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(err)
	}
	scope := serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource
	if scope == nil {
		return nil
	}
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
	if len(serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs) == 0 {
		replacement := serviceProviderCluster.DeepCopy()
		for index := 0; index < nodePoolEgressPublicIPCount; index++ {
			resourceID, err := azcorearm.ParseResourceID(fmt.Sprintf("%s/providers/Microsoft.Network/publicIPAddresses/%s-%d", scope.String(), csID, index))
			if err != nil {
				return utils.TrackError(err)
			}
			replacement.Status.ReservedNodePoolEgressPublicIPResourceIDs = append(replacement.Status.ReservedNodePoolEgressPublicIPResourceIDs, resourceID)
		}
		spec, err := NodePoolEgressPublicIPsDesiredSpec(cluster, replacement, subscription)
		if err != nil {
			return utils.TrackError(err)
		}
		if spec == nil {
			return nil
		}
		existing, err := s.deploymentStackDesireLister.GetForCluster(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, azureresourcesapi.NodePoolEgressPublicIPsDeploymentStackDesireName)
		if err != nil && !cosmosstorageutils.IsNotFoundError(err) {
			return utils.TrackError(err)
		}
		if err == nil {
			matches, err := nodePoolEgressPublicIPsReservationMatches(*spec, existing, replacement.Status.ReservedNodePoolEgressPublicIPResourceIDs)
			if err != nil {
				return utils.TrackError(err)
			}
			if !matches {
				return utils.TrackError(fmt.Errorf("existing node-pool egress public IP stack intent does not match unreserved resource IDs"))
			}
		}
		serviceProviderCluster, err = s.resourcesDBClient.ServiceProviderClusters(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName).Replace(ctx, replacement, nil)
		if err != nil {
			return utils.TrackError(err)
		}
	}
	spec, err := NodePoolEgressPublicIPsDesiredSpec(cluster, serviceProviderCluster, subscription)
	if err != nil {
		return utils.TrackError(err)
	}
	if spec == nil {
		return nil
	}
	return s.publish(ctx, key, *spec, serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs)
}

func nodePoolEgressPublicIPsReservationMatches(spec azureresourcesapi.DeploymentStackDesireSpec, existing *azureresourcesapi.DeploymentStackDesire, reservedIDs []*azcorearm.ResourceID) (bool, error) {
	if existing == nil || spec.TargetResourceID == nil || spec.TargetResourceID.Parent == nil || !controllerutil.ResourceIDsEqual(spec.TargetResourceID, existing.Spec.TargetResourceID) {
		return false, nil
	}
	if existing.Spec.Action != azureresourcesapi.DeploymentStackDesireActionTypeApply || existing.Spec.Stack == nil || existing.Spec.Stack.Properties == nil || existing.Spec.Stack.Properties.TemplateLink != nil {
		return false, nil
	}
	if scope := existing.Spec.Stack.Properties.DeploymentScope; scope != nil {
		deploymentScope, err := azcorearm.ParseResourceID(*scope)
		if err != nil || !controllerutil.ResourceIDsEqual(deploymentScope, spec.TargetResourceID.Parent) {
			return false, nil
		}
	}
	data, err := json.Marshal(existing.Spec.Stack.Properties.Template)
	if err != nil {
		return false, utils.TrackError(err)
	}
	var template struct {
		Schema         json.RawMessage `json:"$schema"`
		ContentVersion json.RawMessage `json:"contentVersion"`
		Metadata       json.RawMessage `json:"metadata"`
		Resources      []struct {
			Type       string          `json:"type"`
			Name       string          `json:"name"`
			APIVersion json.RawMessage `json:"apiVersion"`
			Location   json.RawMessage `json:"location"`
			SKU        json.RawMessage `json:"sku"`
			Properties json.RawMessage `json:"properties"`
			Tags       json.RawMessage `json:"tags"`
		} `json:"resources"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&template); err != nil {
		return false, nil
	}
	if len(template.Resources) != nodePoolEgressPublicIPCount || len(reservedIDs) != nodePoolEgressPublicIPCount {
		return false, nil
	}
	matched := make([]bool, len(reservedIDs))
	for _, resource := range template.Resources {
		resourceID, err := azcorearm.ParseResourceID(spec.TargetResourceID.Parent.String() + "/providers/" + resource.Type + "/" + resource.Name)
		if err != nil {
			return false, nil
		}
		found := false
		for index, reservedID := range reservedIDs {
			if !matched[index] && controllerutil.ResourceIDsEqual(resourceID, reservedID) {
				matched[index] = true
				found = true
				break
			}
		}
		if !found {
			return false, nil
		}
	}
	return true, nil
}

func nodePoolEgressPublicIPsDeploymentStackSpec(scope *azcorearm.ResourceID, reservedIDs []*azcorearm.ResourceID, location, tenantID string) (azureresourcesapi.DeploymentStackDesireSpec, error) {
	if len(reservedIDs) != nodePoolEgressPublicIPCount {
		return azureresourcesapi.DeploymentStackDesireSpec{}, utils.TrackError(fmt.Errorf("expected %d reserved node-pool egress public IP resource IDs", nodePoolEgressPublicIPCount))
	}
	target, err := azcorearm.ParseResourceID(scope.String() + "/providers/Microsoft.Resources/deploymentStacks/" + azureresourcesapi.NodePoolEgressPublicIPsDeploymentStackDesireName)
	if err != nil {
		return azureresourcesapi.DeploymentStackDesireSpec{}, utils.TrackError(err)
	}
	resources := make([]map[string]any, 0, nodePoolEgressPublicIPCount)
	for index, resourceID := range reservedIDs {
		if resourceID == nil || resourceID.Parent == nil || !controllerutil.ResourceIDsEqual(resourceID.Parent, scope) || !strings.EqualFold(resourceID.ResourceType.String(), "Microsoft.Network/publicIPAddresses") || len(resourceID.Name) == 0 {
			return azureresourcesapi.DeploymentStackDesireSpec{}, utils.TrackError(fmt.Errorf("invalid or duplicate reserved node-pool egress public IP resource ID"))
		}
		for _, previousID := range reservedIDs[:index] {
			if controllerutil.ResourceIDsEqual(resourceID, previousID) {
				return azureresourcesapi.DeploymentStackDesireSpec{}, utils.TrackError(fmt.Errorf("invalid or duplicate reserved node-pool egress public IP resource ID"))
			}
		}
		resources = append(resources, map[string]any{
			"type":       "Microsoft.Network/publicIPAddresses",
			"apiVersion": nodePoolEgressPublicIPAPIVersion,
			"name":       resourceID.Name,
			"location":   location,
			"sku":        map[string]any{"name": "Standard"},
			"properties": map[string]any{
				"publicIPAddressVersion":   "IPv4",
				"publicIPAllocationMethod": "Static",
				"idleTimeoutInMinutes":     4,
			},
		})
	}
	return azureresourcesapi.DeploymentStackDesireSpec{
		TargetResourceID: target,
		Authentication: azureresourcesapi.DeploymentStackDesireAuthentication{
			Type:                  azureresourcesapi.DeploymentStackDesireAuthenticationTypeFPA,
			FirstPartyApplication: &azureresourcesapi.DeploymentStackDesireAuthenticationFirstPartyApplication{TenantID: tenantID},
		},
		Action: azureresourcesapi.DeploymentStackDesireActionTypeApply,
		Stack: &armdeploymentstacks.DeploymentStack{
			Properties: &armdeploymentstacks.DeploymentStackProperties{
				Template: map[string]any{
					"$schema":        "https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#",
					"contentVersion": "1.0.0.0",
					"resources":      resources,
				},
				ActionOnUnmanage: &armdeploymentstacks.ActionOnUnmanage{
					Resources:        ptr.To(armdeploymentstacks.UnmanageActionResourceModeDetach),
					ResourceGroups:   ptr.To(armdeploymentstacks.UnmanageActionResourceGroupModeDetach),
					ManagementGroups: ptr.To(armdeploymentstacks.UnmanageActionManagementGroupModeDetach),
				},
				DenySettings: &armdeploymentstacks.DenySettings{Mode: ptr.To(armdeploymentstacks.DenySettingsModeNone)},
			},
		},
	}, nil
}

func (s *nodePoolEgressPublicIPsSyncer) publish(ctx context.Context, key controllerutils.HCPClusterKey, spec azureresourcesapi.DeploymentStackDesireSpec, reservedIDs []*azcorearm.ResourceID) error {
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
		return utils.TrackError(err)
	}
	if existing.Spec.TargetResourceID == nil || !controllerutil.ResourceIDsEqual(existing.Spec.TargetResourceID, spec.TargetResourceID) {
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
	matches, err := nodePoolEgressPublicIPsReservationMatches(spec, existing, reservedIDs)
	if err != nil {
		return utils.TrackError(err)
	}
	if !matches {
		return utils.TrackError(fmt.Errorf("existing node-pool egress public IP stack intent does not match reserved resource IDs"))
	}
	replacement := existing.DeepCopy()
	replacement.Spec = spec
	_, err = crud.Replace(ctx, replacement, nil)
	return utils.TrackError(err)
}
