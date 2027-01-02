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
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeploymentstacks/v2"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/azureresourcesapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/azureresourcesapihelpers"
	controllerutil "github.com/Azure/ARO-HCP/internal/controllerutils"
	"github.com/Azure/ARO-HCP/internal/utils"
)

func TestNodePoolEgressPublicIPsIdentityComparison(t *testing.T) {
	cluster := &coreapi.Cluster{}
	cluster.Location = "eastus"
	cluster.ServiceProviderProperties.ClusterServiceID = ptr.To(metadataapi.Must(metadataapi.NewInternalID("/api/aro_hcp/v1alpha1/clusters/cs-cluster")))
	serviceProviderCluster := &coreapi.ServiceProviderCluster{}
	serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource = metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/sub/resourceGroups/mrg"))
	serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs = metadataapi.Must(NodePoolEgressPublicIPResourceIDs(serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource, "cs-cluster"))
	subscription := &coreapi.Subscription{Properties: &coreapi.SubscriptionProperties{TenantId: ptr.To("tenant")}}
	spec, err := NodePoolEgressPublicIPsDesiredSpec(cluster, serviceProviderCluster, subscription)
	require.NoError(t, err)
	require.NotNil(t, spec)
	desire := &azureresourcesapi.DeploymentStackDesire{Spec: *spec}
	hash, err := azureresourcesapihelpers.DeploymentStackDesireSpecHash(desire.Spec)
	require.NoError(t, err)
	desire.Status.ObservedSpecHash = hash
	desire.Status.Conditions = []metav1.Condition{{Type: azureresourcesapi.DeploymentStackDesireConditionTypeSuccessfullyApplied, Status: metav1.ConditionTrue}}
	desire.Status.Stack = &armdeploymentstacks.DeploymentStack{Properties: &armdeploymentstacks.DeploymentStackProperties{}}
	for _, reserved := range serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs {
		desire.Status.Stack.Properties.Resources = append(desire.Status.Stack.Properties.Resources, &armdeploymentstacks.ManagedResourceReference{ID: ptr.To(reserved.String()), Status: ptr.To(armdeploymentstacks.ResourceStatusModeManaged)})
	}
	for _, scenario := range []string{"current", "mixed case", "target case", "different IP name", "wrong subscription", "wrong group", "wrong type", "duplicate", "non-managed duplicate first", "non-managed duplicate last", "nil entry", "nil status", "non-managed", "partial", "missing observed", "empty observed", "invalid observed", "nil reservations", "nil reserved", "invalid reserved", "both invalid", "missing targets", "invalid targets"} {
		t.Run(scenario, func(t *testing.T) {
			observed := desire.DeepCopy()
			expected := *desire.Spec.DeepCopy()
			reserved := serviceProviderCluster.DeepCopy().Status.ReservedNodePoolEgressPublicIPResourceIDs
			switch scenario {
			case "different IP name":
				for _, resource := range observed.Status.Stack.Properties.Resources {
					resource.ID = ptr.To(strings.ReplaceAll(*resource.ID, "cs-cluster", "other-cluster"))
				}
			case "wrong subscription":
				observed.Status.Stack.Properties.Resources[0].ID = ptr.To(strings.Replace(*observed.Status.Stack.Properties.Resources[0].ID, "/subscriptions/sub/", "/subscriptions/other/", 1))
			case "wrong group":
				observed.Status.Stack.Properties.Resources[0].ID = ptr.To(strings.Replace(*observed.Status.Stack.Properties.Resources[0].ID, "/resourceGroups/mrg/", "/resourceGroups/other/", 1))
			case "wrong type":
				observed.Status.Stack.Properties.Resources[0].ID = ptr.To(strings.Replace(*observed.Status.Stack.Properties.Resources[0].ID, "publicIPAddresses", "loadBalancers", 1))
			case "duplicate":
				observed.Status.Stack.Properties.Resources[8] = observed.Status.Stack.Properties.Resources[0]
			case "non-managed duplicate first", "non-managed duplicate last":
				observed.Status.Stack.Properties.Resources[8].ID = observed.Status.Stack.Properties.Resources[0].ID
				index := 0
				if scenario == "non-managed duplicate last" {
					index = 8
				}
				observed.Status.Stack.Properties.Resources[index].Status = ptr.To(armdeploymentstacks.ResourceStatusModeDeleteFailed)
			case "nil entry":
				observed.Status.Stack.Properties.Resources[0] = nil
			case "nil status":
				observed.Status.Stack.Properties.Resources[0].Status = nil
			case "non-managed":
				observed.Status.Stack.Properties.Resources[0].Status = ptr.To(armdeploymentstacks.ResourceStatusModeDeleteFailed)
			case "partial":
				observed.Status.Stack.Properties.Resources = observed.Status.Stack.Properties.Resources[:8]
			case "target case":
				observed.Spec.TargetResourceID = metadataapi.Must(azcorearm.ParseResourceID(strings.ToUpper(expected.TargetResourceID.String())))
				observed.Status.ObservedSpecHash = metadataapi.Must(azureresourcesapihelpers.DeploymentStackDesireSpecHash(observed.Spec))
			case "mixed case":
				for _, resource := range observed.Status.Stack.Properties.Resources {
					resource.ID = ptr.To(strings.ToUpper(*resource.ID))
				}
			case "missing observed":
				observed.Status.Stack.Properties.Resources[0].ID = nil
			case "empty observed":
				observed.Status.Stack.Properties.Resources[0].ID = ptr.To("")
			case "invalid observed":
				observed.Status.Stack.Properties.Resources[0].ID = ptr.To("not-an-arm-id")
			case "nil reserved":
				reserved[0] = nil
			case "nil reservations":
				reserved = nil
			case "invalid reserved":
				reserved[0] = &azcorearm.ResourceID{}
			case "both invalid":
				reserved[0] = &azcorearm.ResourceID{}
				observed.Status.Stack.Properties.Resources[0].ID = ptr.To("")
			case "missing targets":
				observed.Spec.TargetResourceID = nil
			case "invalid targets":
				observed.Spec.TargetResourceID = &azcorearm.ResourceID{}
			}
			if strings.HasSuffix(scenario, "targets") {
				observed.Status.ObservedSpecHash = metadataapi.Must(azureresourcesapihelpers.DeploymentStackDesireSpecHash(observed.Spec))
			}
			before := metadataapi.Must(json.Marshal(observed))
			ready, err := NodePoolEgressPublicIPsReady(expected, observed, reserved)
			require.NoError(t, err)
			require.Equal(t, scenario == "current" || scenario == "mixed case", ready)
			require.Equal(t, before, metadataapi.Must(json.Marshal(observed)), "indexing must not mutate the published desire")
		})
	}
	serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs[0] = &azcorearm.ResourceID{}
	current, err := NodePoolEgressPublicIPsDesiredSpec(cluster, serviceProviderCluster, subscription)
	require.NoError(t, err)
	require.Equal(t, spec, current)
	reserved, err := NodePoolEgressPublicIPsReserved(cluster, serviceProviderCluster)
	require.NoError(t, err)
	require.False(t, reserved)
}

func TestNodePoolEgressPublicIPReservationNeedsUpdate(t *testing.T) {
	scope := metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/sub/resourceGroups/mrg"))
	expected := metadataapi.Must(NodePoolEgressPublicIPResourceIDs(scope, "cs-cluster"))
	for _, scenario := range []string{"independent parse", "round trip", "case variant", "order", "content", "nil entry", "empty ID", "missing", "duplicate"} {
		t.Run(scenario, func(t *testing.T) {
			actual := metadataapi.Must(NodePoolEgressPublicIPResourceIDs(scope, "cs-cluster"))
			switch scenario {
			case "round trip":
				require.NoError(t, json.Unmarshal(metadataapi.Must(json.Marshal(expected)), &actual))
			case "case variant":
				actual[0] = metadataapi.Must(azcorearm.ParseResourceID(strings.ToUpper(expected[0].String())))
			case "order":
				actual[0], actual[1] = actual[1], actual[0]
			case "content":
				actual[0] = metadataapi.Must(azcorearm.ParseResourceID(expected[0].String() + "-old"))
			case "nil entry":
				actual[0] = nil
			case "empty ID":
				actual[0] = &azcorearm.ResourceID{}
			case "missing":
				actual = nil
			case "duplicate":
				actual[0] = actual[1]
			}
			wantUpdate := scenario != "independent parse" && scenario != "round trip" && scenario != "case variant"
			require.NotPanics(t, func() {
				require.Equal(t, wantUpdate, controllerutil.NeedsUpdate(actual, expected))
				require.Equal(t, wantUpdate, controllerutil.NeedsUpdate(expected, actual))
			})
		})
	}
	require.False(t, controllerutil.NeedsUpdate([]*azcorearm.ResourceID{nil}, []*azcorearm.ResourceID{nil}))
}

func TestNodePoolEgressPublicIPsConfirmedScope(t *testing.T) {
	for _, group := range []string{"mrg", "mi", "mİ", "mſ", "mσ", "mς", "mK"} {
		t.Run(group, func(t *testing.T) {
			const prefix = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/"
			scope := metadataapi.Must(azcorearm.ParseResourceID(prefix + group))
			reserved := metadataapi.Must(NodePoolEgressPublicIPResourceIDs(scope, "cs-cluster"))
			observed := metadataapi.Must(NodePoolEgressPublicIPResourceIDs(scope, "cs-cluster"))
			spec := metadataapi.Must(NodePoolEgressPublicIPsDeploymentStackSpec(scope, reserved, "eastus", "tenant"))
			desire := &azureresourcesapi.DeploymentStackDesire{Spec: spec}
			desire.Status.ObservedSpecHash = metadataapi.Must(azureresourcesapihelpers.DeploymentStackDesireSpecHash(spec))
			desire.Status.Conditions = []metav1.Condition{{Type: azureresourcesapi.DeploymentStackDesireConditionTypeSuccessfullyApplied, Status: metav1.ConditionTrue}}
			desire.Status.Stack = &armdeploymentstacks.DeploymentStack{Properties: &armdeploymentstacks.DeploymentStackProperties{}}
			for _, resourceID := range observed {
				desire.Status.Stack.Properties.Resources = append(desire.Status.Stack.Properties.Resources, &armdeploymentstacks.ManagedResourceReference{ID: ptr.To(resourceID.String()), Status: ptr.To(armdeploymentstacks.ResourceStatusModeManaged)})
			}
			ready, err := NodePoolEgressPublicIPsReady(spec, desire, reserved)
			require.NoError(t, err)
			require.True(t, ready)
			for index := range observed {
				desire.Status.Stack.Properties.Resources[index].Status = ptr.To(armdeploymentstacks.ResourceStatusModeDeleteFailed)
				ready, err := NodePoolEgressPublicIPsReady(spec, desire, reserved)
				require.NoError(t, err)
				require.False(t, ready, "every reserved IP must be managed: index %d", index)
				desire.Status.Stack.Properties.Resources[index].Status = ptr.To(armdeploymentstacks.ResourceStatusModeManaged)
			}
		})
	}
}

func TestNodePoolEgressPublicIPsUnicodeIdentity(t *testing.T) {
	for _, scenario := range []struct {
		name, reservedGroup, observedGroup, reservedName, observedName string
		ready                                                          bool
	}{
		{"sigma", "mσ", "mς", "cs-cluster", "cs-cluster", true},
		{"reverse sigma", "mς", "mσ", "cs-cluster", "cs-cluster", true},
		{"distinct dotted I", "mi", "mİ", "cs-cluster", "cs-cluster", false},
		{"reverse distinct dotted I", "mİ", "mi", "cs-cluster", "cs-cluster", false},
		{"exact dotted I", "mİ", "mİ", "cs-cluster", "cs-cluster", true},
		{"exact i", "mi", "mi", "cs-cluster", "cs-cluster", true},
		{"ASCII case", "mrg", "MRG", "cs-cluster", "CS-CLUSTER", true},
		{"different group", "mrg", "other", "cs-cluster", "cs-cluster", false},
		{"name sigma", "mrg", "mrg", "cs-σ", "cs-ς", true},
		{"distinct name", "mrg", "mrg", "cs-i", "cs-İ", false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			const prefix = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/"
			scope := metadataapi.Must(azcorearm.ParseResourceID(prefix + scenario.reservedGroup))
			observedScope := metadataapi.Must(azcorearm.ParseResourceID(prefix + scenario.observedGroup))
			reserved := metadataapi.Must(NodePoolEgressPublicIPResourceIDs(scope, scenario.reservedName))
			observed := metadataapi.Must(NodePoolEgressPublicIPResourceIDs(observedScope, scenario.observedName))
			require.Equal(t, scenario.ready, controllerutil.ResourceIDsEqual(reserved[0], observed[0]))
			spec := metadataapi.Must(NodePoolEgressPublicIPsDeploymentStackSpec(scope, reserved, "eastus", "tenant"))
			desire := &azureresourcesapi.DeploymentStackDesire{Spec: spec}
			desire.Status.ObservedSpecHash = metadataapi.Must(azureresourcesapihelpers.DeploymentStackDesireSpecHash(spec))
			desire.Status.Conditions = []metav1.Condition{{Type: azureresourcesapi.DeploymentStackDesireConditionTypeSuccessfullyApplied, Status: metav1.ConditionTrue}}
			desire.Status.Stack = &armdeploymentstacks.DeploymentStack{Properties: &armdeploymentstacks.DeploymentStackProperties{}}
			for _, resourceID := range observed {
				desire.Status.Stack.Properties.Resources = append(desire.Status.Stack.Properties.Resources, &armdeploymentstacks.ManagedResourceReference{ID: ptr.To(resourceID.String()), Status: ptr.To(armdeploymentstacks.ResourceStatusModeManaged)})
			}
			ready, err := NodePoolEgressPublicIPsReady(spec, desire, reserved)
			require.NoError(t, err)
			require.Equal(t, scenario.ready, ready)
			for _, status := range []*armdeploymentstacks.ResourceStatusMode{nil, ptr.To(armdeploymentstacks.ResourceStatusModeDeleteFailed)} {
				desire.Status.Stack.Properties.Resources[0].Status = status
				ready, err = NodePoolEgressPublicIPsReady(spec, desire, reserved)
				require.NoError(t, err)
				require.False(t, ready)
			}
		})
	}
}

func TestNodePoolEgressPublicIPResourceIDsUnique(t *testing.T) {
	for _, scopePath := range []string{"/subscriptions/sub/resourceGroups/mrg", "/SUBSCRIPTIONS/SUB/RESOURCEGROUPS/MRG"} {
		for _, clusterServiceID := range []string{"cs-cluster", "cs-cluster-0", "CS-CLUSTER", "cſ-cluſter", "kK"} {
			t.Run(scopePath+"/"+clusterServiceID, func(t *testing.T) {
				scope := metadataapi.Must(azcorearm.ParseResourceID(scopePath))
				resourceIDs, err := NodePoolEgressPublicIPResourceIDs(scope, clusterServiceID)
				require.NoError(t, err)
				require.Len(t, resourceIDs, 9)
				var persistedIDs []*azcorearm.ResourceID
				require.NoError(t, json.Unmarshal(metadataapi.Must(json.Marshal(resourceIDs)), &persistedIDs))
				for index, resourceID := range persistedIDs {
					require.Equal(t, fmt.Sprintf("%s-%d", clusterServiceID, index), resourceID.Name)
					require.True(t, controllerutil.ResourceIDsEqual(scope, resourceID.Parent))
					require.True(t, controllerutil.ResourceIDsEqual(resourceIDs[index], resourceID))
					for _, previousID := range persistedIDs[:index] {
						require.False(t, controllerutil.ResourceIDsEqual(previousID, resourceID), "canonical IPs must be unique under the ARM equality contract")
					}
				}
				spec, err := NodePoolEgressPublicIPsDeploymentStackSpec(scope, resourceIDs, "eastus", "tenant")
				require.NoError(t, err)
				resources := spec.Stack.Properties.Template.(map[string]any)["resources"].([]map[string]any)
				require.Len(t, resources, 9)
				for index, resource := range resources {
					require.Equal(t, resourceIDs[index].Name, resource["name"])
				}
			})
		}
	}
}

func TestNodePoolEgressPublicIPsDesiredSpecIgnoresReservations(t *testing.T) {
	cluster := &coreapi.Cluster{}
	cluster.Location = "eastus"
	cluster.ServiceProviderProperties.ClusterServiceID = ptr.To(metadataapi.Must(metadataapi.NewInternalID("/api/aro_hcp/v1alpha1/clusters/cs-cluster")))
	serviceProviderCluster := &coreapi.ServiceProviderCluster{}
	serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource = metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/sub/resourceGroups/mrg"))
	canonical := metadataapi.Must(NodePoolEgressPublicIPResourceIDs(serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource, "cs-cluster"))
	subscription := &coreapi.Subscription{Properties: &coreapi.SubscriptionProperties{TenantId: ptr.To("tenant")}}
	expected := metadataapi.Must(NodePoolEgressPublicIPsDeploymentStackSpec(serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource, canonical, cluster.Location, "tenant"))
	for _, scenario := range []string{"missing", "old count", "nil ID", "invalid ID", "foreign ID", "duplicate", "reordered", "case variant", "current"} {
		t.Run(scenario, func(t *testing.T) {
			serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs = append([]*azcorearm.ResourceID(nil), canonical...)
			switch scenario {
			case "missing":
				serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs = nil
			case "duplicate":
				serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs[1] = canonical[0]
			case "old count":
				serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs = canonical[:8]
			case "nil ID":
				serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs[0] = nil
			case "invalid ID":
				serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs[0] = &azcorearm.ResourceID{}
			case "foreign ID":
				serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs[0] = metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/other/resourceGroups/other/providers/Microsoft.Network/publicIPAddresses/other"))
			case "reordered":
				serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs[0], serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs[1] = serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs[1], serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs[0]
			case "case variant":
				serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs[0] = metadataapi.Must(azcorearm.ParseResourceID(strings.ToUpper(canonical[0].String())))
			}
			before := serviceProviderCluster.DeepCopy()
			spec, err := NodePoolEgressPublicIPsDesiredSpec(cluster, serviceProviderCluster, subscription)
			require.NoError(t, err)
			require.Equal(t, &expected, spec)
			require.NotNil(t, spec.TargetResourceID)
			require.Equal(t, before, serviceProviderCluster)
			reserved, err := NodePoolEgressPublicIPsReserved(cluster, serviceProviderCluster)
			require.NoError(t, err)
			require.Equal(t, scenario == "current" || scenario == "case variant", reserved, "reservation readiness is separate from desired intent")
		})
	}
}

func TestNodePoolEgressPublicIPsMalformedIntent(t *testing.T) {
	scope := metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/sub/resourceGroups/mrg"))
	ids := metadataapi.Must(NodePoolEgressPublicIPResourceIDs(scope, "cs-cluster"))
	spec := metadataapi.Must(NodePoolEgressPublicIPsDeploymentStackSpec(scope, ids, "eastus", "tenant"))
	matches, err := NodePoolEgressPublicIPsIntentMatches(spec, nil)
	require.NoError(t, err)
	require.False(t, matches, "a missing desire is not a malformed persisted record")
	for _, target := range []*azcorearm.ResourceID{nil, {}} {
		for _, malformedDesired := range []bool{false, true} {
			expected := *spec.DeepCopy()
			actual := &azureresourcesapi.DeploymentStackDesire{Spec: *spec.DeepCopy()}
			if malformedDesired {
				expected.TargetResourceID = target
			} else {
				actual.Spec.TargetResourceID = target
			}
			matches, err := NodePoolEgressPublicIPsIntentMatches(expected, actual)
			require.NoError(t, err)
			require.False(t, matches)
		}
	}
	for _, invalidDesired := range []bool{false, true} {
		expected := *spec.DeepCopy()
		actual := &azureresourcesapi.DeploymentStackDesire{Spec: *spec.DeepCopy()}
		if invalidDesired {
			expected.Stack.Properties.Template = make(chan int)
		} else {
			actual.Spec.Stack.Properties.Template = make(chan int)
		}
		matches, err := NodePoolEgressPublicIPsIntentMatches(expected, actual)
		require.Error(t, err, "hash serialization errors must propagate")
		var tracked *utils.LineTrackingError
		require.ErrorAs(t, err, &tracked)
		require.False(t, matches)
	}
}

func TestNodePoolEgressPublicIPsPersistedTarget(t *testing.T) {
	scope := metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/sub/resourceGroups/mrg"))
	ids := metadataapi.Must(NodePoolEgressPublicIPResourceIDs(scope, "cs-cluster"))
	desiredSpec := metadataapi.Must(NodePoolEgressPublicIPsDeploymentStackSpec(scope, ids, "eastus", "tenant"))
	for _, data := range []string{`{}`, `{"targetResourceID":null}`} {
		var spec azureresourcesapi.DeploymentStackDesireSpec
		require.NoError(t, json.Unmarshal([]byte(data), &spec))
		require.Nil(t, spec.TargetResourceID)
		matches, err := NodePoolEgressPublicIPsIntentMatches(desiredSpec, &azureresourcesapi.DeploymentStackDesire{Spec: spec})
		require.NoError(t, err)
		require.False(t, matches)
	}
	var spec azureresourcesapi.DeploymentStackDesireSpec
	require.Error(t, json.Unmarshal([]byte(`{"targetResourceID":"not-an-arm-id"}`), &spec))
}
