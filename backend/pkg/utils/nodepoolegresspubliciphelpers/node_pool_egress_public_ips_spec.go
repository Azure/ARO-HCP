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
	"fmt"
	"strings"

	"k8s.io/utils/ptr"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeploymentstacks/v2"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/azureresourcesapi"
	controllerutil "github.com/Azure/ARO-HCP/internal/controllerutils"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	NodePoolEgressPublicIPCount      = 9
	nodePoolEgressPublicIPAPIVersion = "2024-05-01"
)

func NodePoolEgressPublicIPResourceIDs(scope *azcorearm.ResourceID, clusterServiceID string) ([]*azcorearm.ResourceID, error) {
	resourceIDs := make([]*azcorearm.ResourceID, 0, NodePoolEgressPublicIPCount)
	for index := 0; index < NodePoolEgressPublicIPCount; index++ {
		resourceID, err := azcorearm.ParseResourceID(fmt.Sprintf("%s/providers/Microsoft.Network/publicIPAddresses/%s-%d", scope.String(), clusterServiceID, index))
		if err != nil {
			return nil, utils.TrackError(err)
		}
		resourceIDs = append(resourceIDs, resourceID)
	}
	return resourceIDs, nil
}

func NodePoolEgressPublicIPsDeploymentStackSpec(scope *azcorearm.ResourceID, reservedIDs []*azcorearm.ResourceID, location, tenantID string) (azureresourcesapi.DeploymentStackDesireSpec, error) {
	if len(reservedIDs) != NodePoolEgressPublicIPCount {
		return azureresourcesapi.DeploymentStackDesireSpec{}, utils.TrackError(fmt.Errorf("expected %d reserved node-pool egress public IP resource IDs", NodePoolEgressPublicIPCount))
	}
	target, err := azcorearm.ParseResourceID(scope.String() + "/providers/Microsoft.Resources/deploymentStacks/" + azureresourcesapi.NodePoolEgressPublicIPsDeploymentStackDesireName)
	if err != nil {
		return azureresourcesapi.DeploymentStackDesireSpec{}, utils.TrackError(err)
	}
	resources := make([]map[string]any, 0, NodePoolEgressPublicIPCount)
	for _, resourceID := range reservedIDs {
		if resourceID == nil || resourceID.Parent == nil || !controllerutil.ResourceIDsEqual(resourceID.Parent, scope) || !strings.EqualFold(resourceID.ResourceType.String(), "Microsoft.Network/publicIPAddresses") || len(resourceID.Name) == 0 {
			return azureresourcesapi.DeploymentStackDesireSpec{}, utils.TrackError(fmt.Errorf("invalid reserved node-pool egress public IP resource ID"))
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
				// This dedicated stack's resources are owned by this producer by contract,
				// not by a runtime ownership guarantee. Delete retires omitted IPs;
				// cluster teardown only removes the Cosmos desire.
				ActionOnUnmanage: &armdeploymentstacks.ActionOnUnmanage{
					Resources:        ptr.To(armdeploymentstacks.UnmanageActionResourceModeDelete),
					ResourceGroups:   ptr.To(armdeploymentstacks.UnmanageActionResourceGroupModeDetach),
					ManagementGroups: ptr.To(armdeploymentstacks.UnmanageActionManagementGroupModeDetach),
				},
				DenySettings: &armdeploymentstacks.DenySettings{Mode: ptr.To(armdeploymentstacks.DenySettingsModeNone)},
			},
		},
	}, nil
}
