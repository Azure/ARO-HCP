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

package nodepoolegresspubliciphelpers

import (
	"slices"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/utils/ptr"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeploymentstacks/v2"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/azureresourcesapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/azureresourcesapihelpers"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	controllerutil "github.com/Azure/ARO-HCP/internal/controllerutils"
	"github.com/Azure/ARO-HCP/internal/utils"
)

func NodePoolEgressPublicIPsApplicable(cluster *coreapi.Cluster) bool {
	return len(cluster.CustomerProperties.Platform.OutboundType) == 0 || cluster.CustomerProperties.Platform.OutboundType == metadataapi.OutboundTypeLoadBalancer
}

func NodePoolEgressPublicIPsDesiredSpec(cluster *coreapi.Cluster, serviceProviderCluster *coreapi.ServiceProviderCluster, subscription *coreapi.Subscription) (*azureresourcesapi.DeploymentStackDesireSpec, error) {
	clusterServiceID := controllerutils.ClusterServiceIDForCluster(cluster)
	if len(clusterServiceID) == 0 || serviceProviderCluster == nil || subscription == nil || subscription.Properties == nil || len(ptr.Deref(subscription.Properties.TenantId, "")) == 0 {
		return nil, nil
	}
	scope := serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource
	if scope == nil {
		return nil, nil
	}
	canonicalIDs, err := NodePoolEgressPublicIPResourceIDs(scope, clusterServiceID)
	if err != nil {
		return nil, utils.TrackError(err)
	}
	spec, err := NodePoolEgressPublicIPsDeploymentStackSpec(scope, canonicalIDs, cluster.Location, *subscription.Properties.TenantId)
	return &spec, utils.TrackError(err)
}

func NodePoolEgressPublicIPsReserved(cluster *coreapi.Cluster, serviceProviderCluster *coreapi.ServiceProviderCluster) (bool, error) {
	clusterServiceID := controllerutils.ClusterServiceIDForCluster(cluster)
	if len(clusterServiceID) == 0 || serviceProviderCluster == nil || serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource == nil {
		return false, nil
	}
	expectedIDs, err := NodePoolEgressPublicIPResourceIDs(serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource, clusterServiceID)
	if err != nil {
		return false, utils.TrackError(err)
	}
	return !controllerutil.NeedsUpdate(serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs, expectedIDs), nil
}

func NodePoolEgressPublicIPsReady(desiredSpec azureresourcesapi.DeploymentStackDesireSpec, publishedDesire *azureresourcesapi.DeploymentStackDesire, reservedIDs []*azcorearm.ResourceID) (bool, error) {
	current, err := NodePoolEgressPublicIPsCurrentIntent(desiredSpec, publishedDesire)
	if err != nil {
		return false, utils.TrackError(err)
	}
	if !current || NodePoolEgressPublicIPsError(publishedDesire) != nil || !meta.IsStatusConditionTrue(publishedDesire.Status.Conditions, azureresourcesapi.DeploymentStackDesireConditionTypeSuccessfullyApplied) || meta.IsStatusConditionTrue(publishedDesire.Status.Conditions, azureresourcesapi.DeploymentStackDesireConditionTypeDegraded) {
		return false, nil
	}
	if publishedDesire.Status.Stack == nil || publishedDesire.Status.Stack.Properties == nil || len(reservedIDs) != NodePoolEgressPublicIPCount {
		return false, nil
	}
	properties := publishedDesire.Status.Stack.Properties
	if len(properties.Resources) != NodePoolEgressPublicIPCount {
		return false, nil
	}
	if properties.ProvisioningState != nil && *properties.ProvisioningState != armdeploymentstacks.DeploymentStackProvisioningStateSucceeded {
		return false, nil
	}
	managedIDs := make([]*azcorearm.ResourceID, 0, len(properties.Resources))
	for _, resource := range properties.Resources {
		if resource == nil || resource.ID == nil || resource.Status == nil || *resource.Status != armdeploymentstacks.ResourceStatusModeManaged {
			continue
		}
		observedID, err := azcorearm.ParseResourceID(*resource.ID)
		if err != nil {
			continue
		}
		managedIDs = append(managedIDs, observedID)
	}
	for _, resourceID := range reservedIDs {
		// Resource group names allow Unicode; use shared ARM ID equality because
		// lowercasing does not preserve it.
		if !slices.ContainsFunc(managedIDs, func(managedID *azcorearm.ResourceID) bool {
			return controllerutil.ResourceIDsEqual(managedID, resourceID)
		}) {
			return false, nil
		}
	}
	return true, nil
}

func NodePoolEgressPublicIPsCurrentIntent(desiredSpec azureresourcesapi.DeploymentStackDesireSpec, publishedDesire *azureresourcesapi.DeploymentStackDesire) (bool, error) {
	matches, err := NodePoolEgressPublicIPsIntentMatches(desiredSpec, publishedDesire)
	if err != nil || !matches {
		return false, utils.TrackError(err)
	}
	hash, err := azureresourcesapihelpers.DeploymentStackDesireSpecHash(publishedDesire.Spec)
	return err == nil && publishedDesire.Status.ObservedSpecHash == hash, utils.TrackError(err)
}

func NodePoolEgressPublicIPsIntentMatches(desiredSpec azureresourcesapi.DeploymentStackDesireSpec, publishedDesire *azureresourcesapi.DeploymentStackDesire) (bool, error) {
	if publishedDesire == nil {
		return false, nil
	}
	expectedHash, err := azureresourcesapihelpers.DeploymentStackDesireSpecHash(desiredSpec)
	if err != nil {
		return false, utils.TrackError(err)
	}
	actualHash, err := azureresourcesapihelpers.DeploymentStackDesireSpecHash(publishedDesire.Spec)
	if err != nil {
		return false, utils.TrackError(err)
	}
	return expectedHash == actualHash, nil
}

func NodePoolEgressPublicIPsError(desire *azureresourcesapi.DeploymentStackDesire) *coreapi.CloudErrorBody {
	if failure := NodePoolEgressPublicIPsFailedResourcesError(desire); failure != nil {
		return failure
	}
	if desire.Status.Stack != nil && desire.Status.Stack.Properties != nil {
		if detail := stackCloudError(desire.Status.Stack.Properties.Error); detail != nil {
			return detail
		}
	}
	if desire.Status.Error != nil {
		return &coreapi.CloudErrorBody{Code: ptr.Deref(desire.Status.Error.Code, ""), Message: "Azure rejected the node-pool egress public IP deployment stack request"}
	}
	return nil
}

func NodePoolEgressPublicIPsFailedResourcesError(desire *azureresourcesapi.DeploymentStackDesire) *coreapi.CloudErrorBody {
	if desire == nil || desire.Status.Stack == nil || desire.Status.Stack.Properties == nil {
		return nil
	}
	properties := desire.Status.Stack.Properties
	var failedResources []coreapi.CloudErrorBody
	for _, resource := range properties.FailedResources {
		if resource == nil {
			continue
		}
		failure := coreapi.CloudErrorBody{
			Code: "DeploymentStackDeploymentFailed", Message: "Node-pool egress public IP stack resource failed",
			Target: ptr.Deref(resource.ID, ""),
		}
		if detail := stackCloudError(resource.Error); detail != nil {
			failure.Details = append(failure.Details, *detail)
		}
		failedResources = append(failedResources, failure)
	}
	if len(failedResources) == 0 {
		return nil
	}
	failure := stackCloudError(properties.Error)
	if failure == nil {
		failure = &coreapi.CloudErrorBody{}
	}
	if len(failure.Code) == 0 {
		failure.Code = "DeploymentStackDeploymentFailed"
	}
	if len(failure.Message) == 0 {
		failure.Message = "Node-pool egress public IP stack contains failed resources"
	}
	failure.Details = append(failure.Details, failedResources...)
	return failure
}

func stackCloudError(detail *armdeploymentstacks.ErrorDetail) *coreapi.CloudErrorBody {
	if detail == nil {
		return nil
	}
	result := &coreapi.CloudErrorBody{Code: ptr.Deref(detail.Code, ""), Message: ptr.Deref(detail.Message, ""), Target: ptr.Deref(detail.Target, "")}
	for _, child := range detail.Details {
		if converted := stackCloudError(child); converted != nil {
			result.Details = append(result.Details, *converted)
		}
	}
	return result
}
