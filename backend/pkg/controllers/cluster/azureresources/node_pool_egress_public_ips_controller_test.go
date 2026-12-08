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
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeploymentstacks/v2"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/azureresourcesapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/azureresourcesapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/azureresourcescosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/nodepoolegresspubliciphelpers"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/azureresourcescosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/azureresourceslisters"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
	"github.com/Azure/ARO-HCP/internal/utils"
)

type nodePoolEgressDesireLister struct {
	azureresourceslisters.DeploymentStackDesireLister
	desire *azureresourcesapi.DeploymentStackDesire
	err    error
	calls  int
}

func (lister *nodePoolEgressDesireLister) GetForCluster(context.Context, string, string, string, string) (*azureresourcesapi.DeploymentStackDesire, error) {
	lister.calls++
	if lister.err != nil {
		return nil, lister.err
	}
	if lister.desire == nil {
		return nil, cosmosstorageutils.NewNotFoundError()
	}
	return lister.desire, nil
}

type nodePoolEgressFixture struct {
	ctx                    context.Context
	key                    controllerutils.HCPClusterKey
	syncer                 *nodePoolEgressPublicIPsSyncer
	cluster                *coreapi.Cluster
	serviceProviderCluster *coreapi.ServiceProviderCluster
	subscription           *coreapi.Subscription
	lister                 *nodePoolEgressDesireLister
	db                     *azureresourcescosmosstoragetesting.MockAzureResourcesDBClient
}

func newNodePoolEgressFixture(t *testing.T) *nodePoolEgressFixture {
	t.Helper()
	cluster := newTestCluster(false)
	cluster.Location = "eastus"
	cluster.ServiceProviderProperties.ClusterServiceID = ptr.To(metadataapi.Must(metadataapi.NewInternalID("/api/aro_hcp/v1alpha1/clusters/cs-cluster")))
	serviceProviderCluster := newTestServiceProviderCluster(coreapi.AzureReference{AzureResource: testManagedResourceGroupID(t)})
	serviceProviderCluster.Status.ServingCABundle = "unrelated-ca"
	subscription := newTestSubscription(ptr.To(testTenantID))
	lister := &nodePoolEgressDesireLister{}
	db := azureresourcescosmosstoragetesting.NewMockAzureResourcesDBClient()
	resourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(t.Context(), []any{cluster, serviceProviderCluster})
	require.NoError(t, err)
	serviceProviderCluster, err = resourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(t.Context(), coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	return &nodePoolEgressFixture{
		ctx:     utils.ContextWithLogger(context.Background(), testr.New(t)),
		key:     controllerutils.HCPClusterKey{SubscriptionID: testSubscriptionID, ResourceGroupName: testResourceGroupName, HCPClusterName: testClusterName},
		cluster: cluster, serviceProviderCluster: serviceProviderCluster, subscription: subscription, lister: lister, db: db,
		syncer: &nodePoolEgressPublicIPsSyncer{
			resourcesDBClient:            resourcesDB,
			clusterLister:                &corelistertesting.SliceClusterLister{Clusters: []*coreapi.Cluster{cluster}},
			serviceProviderClusterLister: &corelistertesting.SliceServiceProviderClusterLister{ServiceProviderClusters: []*coreapi.ServiceProviderCluster{serviceProviderCluster}},
			subscriptionLister:           &corelistertesting.SliceSubscriptionLister{Subscriptions: []*coreapi.Subscription{subscription}},
			deploymentStackDesireLister:  lister,
			azureResourcesDBClient:       db,
		},
	}
}

func (fixture *nodePoolEgressFixture) refresh(t *testing.T) *azureresourcesapi.DeploymentStackDesire {
	t.Helper()
	crud, err := fixture.db.DeploymentStackDesiresForCluster(fixture.key.SubscriptionID, fixture.key.ResourceGroupName, fixture.key.HCPClusterName)
	require.NoError(t, err)
	desire, err := crud.Get(fixture.ctx, azureresourcesapi.NodePoolEgressPublicIPsDeploymentStackDesireName)
	require.NoError(t, err)
	fixture.lister.desire = desire
	fixture.refreshSPC(t)
	return desire
}

func (fixture *nodePoolEgressFixture) refreshSPC(t *testing.T) {
	t.Helper()
	stored, err := fixture.syncer.resourcesDBClient.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(fixture.ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	fixture.serviceProviderCluster = stored
	fixture.syncer.serviceProviderClusterLister = &corelistertesting.SliceServiceProviderClusterLister{ServiceProviderClusters: []*coreapi.ServiceProviderCluster{stored}}
}

func (fixture *nodePoolEgressFixture) reserve(t *testing.T) {
	t.Helper()
	require.Empty(t, fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs)
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
	require.Empty(t, fixture.db.GetAllDocuments(), "reservation pass must not publish intent")
	fixture.refreshSPC(t)
	require.Len(t, fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs, 9)
}

func TestNodePoolEgressPublicIPsReplacesPermissionsManagerIntent(t *testing.T) {
	fixture := newNodePoolEgressFixture(t)
	fixture.reserve(t)
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
	desire := fixture.refresh(t)
	desire.Spec.Authentication = azureresourcesapi.DeploymentStackDesireAuthentication{Type: azureresourcesapi.DeploymentStackDesireAuthenticationTypeInsecureARMPermissionsManager}
	previousHash, err := azureresourcesapihelpers.DeploymentStackDesireSpecHash(desire.Spec)
	require.NoError(t, err)
	desire.Status.ObservedSpecHash = previousHash
	crud, err := fixture.db.DeploymentStackDesiresForCluster(testSubscriptionID, testResourceGroupName, testClusterName)
	require.NoError(t, err)
	_, err = crud.Replace(fixture.ctx, desire, nil)
	require.NoError(t, err)
	desire = fixture.refresh(t)
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
	updated := fixture.refresh(t)
	require.Equal(t, azureresourcesapi.DeploymentStackDesireAuthenticationTypeFPA, updated.Spec.Authentication.Type)
	require.Equal(t, testTenantID, updated.Spec.Authentication.FirstPartyApplication.TenantID)
	require.Equal(t, desire.Spec.TargetResourceID, updated.Spec.TargetResourceID)
	require.Equal(t, desire.Spec.Stack, updated.Spec.Stack)
	expected, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsDesiredSpec(fixture.cluster, fixture.serviceProviderCluster, fixture.subscription)
	require.NoError(t, err)
	expectedHash, err := azureresourcesapihelpers.DeploymentStackDesireSpecHash(*expected)
	require.NoError(t, err)
	actualHash, err := azureresourcesapihelpers.DeploymentStackDesireSpecHash(updated.Spec)
	require.NoError(t, err)
	require.Equal(t, expectedHash, actualHash)
	require.NotEqual(t, previousHash, actualHash)
	require.Equal(t, previousHash, updated.Status.ObservedSpecHash)
	current, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsCurrentIntent(*expected, updated)
	require.NoError(t, err)
	require.False(t, current)
}

func TestNodePoolEgressPublicIPsCaseOnlyTargetMismatchIsNotReady(t *testing.T) {
	fixture := newNodePoolEgressFixture(t)
	fixture.reserve(t)
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
	desire := fixture.refresh(t)
	desire.Spec.TargetResourceID = metadataapi.Must(azcorearm.ParseResourceID(strings.ToUpper(desire.Spec.TargetResourceID.String())))
	desire.Status.ObservedSpecHash = metadataapi.Must(azureresourcesapihelpers.DeploymentStackDesireSpecHash(desire.Spec))
	desire.Status.Conditions = []metav1.Condition{{Type: azureresourcesapi.DeploymentStackDesireConditionTypeSuccessfullyApplied, Status: metav1.ConditionTrue}}
	desire.Status.Stack = &armdeploymentstacks.DeploymentStack{Properties: &armdeploymentstacks.DeploymentStackProperties{}}
	for _, resourceID := range fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs {
		desire.Status.Stack.Properties.Resources = append(desire.Status.Stack.Properties.Resources, &armdeploymentstacks.ManagedResourceReference{ID: ptr.To(resourceID.String()), Status: ptr.To(armdeploymentstacks.ResourceStatusModeManaged)})
	}
	crud, err := fixture.db.DeploymentStackDesiresForCluster(testSubscriptionID, testResourceGroupName, testClusterName)
	require.NoError(t, err)
	_, err = crud.Replace(fixture.ctx, desire, nil)
	require.NoError(t, err)
	desire = fixture.refresh(t)
	expected := metadataapi.Must(nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsDesiredSpec(fixture.cluster, fixture.serviceProviderCluster, fixture.subscription))
	expectedBefore := metadataapi.Must(json.Marshal(expected))
	require.NotEqual(t, metadataapi.Must(azureresourcesapihelpers.DeploymentStackDesireSpecHash(*expected)), desire.Status.ObservedSpecHash)
	for range 2 {
		require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
		require.Equal(t, desire, fixture.refresh(t), "equivalent target casing must not trigger replacement")
		ready, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsReady(*expected, desire, fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs)
		require.NoError(t, err)
		require.False(t, ready, "case-only raw spec hash mismatch must not be ready")
		require.Equal(t, expectedBefore, metadataapi.Must(json.Marshal(expected)), "hash comparison must not mutate current inputs")
	}
	fixture.cluster.Location = "westus"
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
	updated := fixture.refresh(t)
	require.Equal(t, desire.Spec.TargetResourceID, updated.Spec.TargetResourceID)
	require.Equal(t, desire.Status.ObservedSpecHash, updated.Status.ObservedSpecHash)
	expected = metadataapi.Must(nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsDesiredSpec(fixture.cluster, fixture.serviceProviderCluster, fixture.subscription))
	ready, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsReady(*expected, updated, fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs)
	require.NoError(t, err)
	require.False(t, ready, "the old successful observation cannot satisfy a mutable update")
	updated.Status.ObservedSpecHash = metadataapi.Must(azureresourcesapihelpers.DeploymentStackDesireSpecHash(updated.Spec))
	_, err = crud.Replace(fixture.ctx, updated, nil)
	require.NoError(t, err)
	updated = fixture.refresh(t)
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
	require.Equal(t, updated, fixture.refresh(t))
	ready, err = nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsReady(*expected, updated, fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs)
	require.NoError(t, err)
	require.False(t, ready, "case-only raw spec hash mismatch must not be ready")
}

func TestNodePoolEgressPublicIPsGeneratedTargetCasing(t *testing.T) {
	for _, uppercase := range []bool{false, true} {
		t.Run(fmt.Sprintf("uppercase=%t", uppercase), func(t *testing.T) {
			fixture := newNodePoolEgressFixture(t)
			if uppercase {
				replacement := fixture.serviceProviderCluster.DeepCopy()
				replacement.Status.AzureResources.ManagedResourceGroup.AzureResource = metadataapi.Must(azcorearm.ParseResourceID(strings.ToUpper(replacement.Status.AzureResources.ManagedResourceGroup.AzureResource.String())))
				_, err := fixture.syncer.resourcesDBClient.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Replace(fixture.ctx, replacement, nil)
				require.NoError(t, err)
				fixture.refreshSPC(t)
			}
			fixture.reserve(t)
			require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
			desire := fixture.refresh(t)
			expected := metadataapi.Must(nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsDesiredSpec(fixture.cluster, fixture.serviceProviderCluster, fixture.subscription))
			require.Equal(t, metadataapi.Must(azureresourcesapihelpers.DeploymentStackDesireSpecHash(*expected)), metadataapi.Must(azureresourcesapihelpers.DeploymentStackDesireSpecHash(desire.Spec)))
			desire.Status.ObservedSpecHash = metadataapi.Must(azureresourcesapihelpers.DeploymentStackDesireSpecHash(desire.Spec))
			desire.Status.Conditions = []metav1.Condition{{Type: azureresourcesapi.DeploymentStackDesireConditionTypeSuccessfullyApplied, Status: metav1.ConditionTrue}}
			desire.Status.Stack = &armdeploymentstacks.DeploymentStack{Properties: &armdeploymentstacks.DeploymentStackProperties{}}
			for _, resourceID := range fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs {
				desire.Status.Stack.Properties.Resources = append(desire.Status.Stack.Properties.Resources, &armdeploymentstacks.ManagedResourceReference{ID: ptr.To(resourceID.String()), Status: ptr.To(armdeploymentstacks.ResourceStatusModeManaged)})
			}
			ready, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsReady(*expected, desire, fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs)
			require.NoError(t, err)
			require.True(t, ready)
			before := fixture.db.GetAllDocuments()
			require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
			require.Equal(t, before, fixture.db.GetAllDocuments())
		})
	}
}

func TestNodePoolEgressPublicIPsTemplate(t *testing.T) {
	fixture := newNodePoolEgressFixture(t)
	fixture.reserve(t)
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
	desire := fixture.refresh(t)
	assert.Equal(t, "node-pool-egress-public-ips", desire.ResourceID.Name)
	assert.Equal(t, testManagedResourceGroupID(t).String()+"/providers/Microsoft.Resources/deploymentStacks/node-pool-egress-public-ips", desire.Spec.TargetResourceID.String())
	assert.Equal(t, testSubscriptionID, desire.PartitionKey)
	assert.Equal(t, azureresourcesapi.DeploymentStackDesireActionTypeApply, desire.Spec.Action)
	assert.Equal(t, azureresourcesapi.DeploymentStackDesireAuthenticationTypeFPA, desire.Spec.Authentication.Type)
	require.NotNil(t, desire.Spec.Authentication.FirstPartyApplication)
	assert.Equal(t, testTenantID, desire.Spec.Authentication.FirstPartyApplication.TenantID)
	assert.Equal(t, armdeploymentstacks.UnmanageActionResourceModeDelete, *desire.Spec.Stack.Properties.ActionOnUnmanage.Resources)
	assert.Equal(t, armdeploymentstacks.UnmanageActionResourceGroupModeDetach, *desire.Spec.Stack.Properties.ActionOnUnmanage.ResourceGroups)
	assert.Equal(t, armdeploymentstacks.UnmanageActionManagementGroupModeDetach, *desire.Spec.Stack.Properties.ActionOnUnmanage.ManagementGroups)
	assert.Equal(t, armdeploymentstacks.DenySettingsModeNone, *desire.Spec.Stack.Properties.DenySettings.Mode)
	data, err := json.Marshal(desire.Spec.Stack.Properties.Template)
	require.NoError(t, err)
	var template struct {
		Resources []map[string]any `json:"resources"`
	}
	require.NoError(t, json.Unmarshal(data, &template))
	require.Len(t, template.Resources, 9)
	for index, resource := range template.Resources {
		assert.Equal(t, map[string]any{
			"type":       "Microsoft.Network/publicIPAddresses",
			"apiVersion": "2024-05-01",
			"name":       fmt.Sprintf("cs-cluster-%d", index),
			"location":   "eastus",
			"sku":        map[string]any{"name": "Standard"},
			"properties": map[string]any{"publicIPAddressVersion": "IPv4", "publicIPAllocationMethod": "Static", "idleTimeoutInMinutes": float64(4)},
		}, resource)
	}
	assert.NotContains(t, string(data), "loadBalancers")
	assert.NotContains(t, string(data), "ipConfiguration")
	assert.NotContains(t, string(data), "ipAddress\"")
	assert.Empty(t, desire.Status)
	before := fixture.db.GetAllDocuments()
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
	assert.Equal(t, before, fixture.db.GetAllDocuments(), "unchanged intent must not write")
}

func TestNodePoolEgressPublicIPsNeedsWork(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*coreapi.Cluster)
		want   bool
	}{
		{"legacy outbound", func(cluster *coreapi.Cluster) { cluster.CustomerProperties.Platform.OutboundType = "" }, true},
		{"load balancer", func(cluster *coreapi.Cluster) {
			cluster.CustomerProperties.Platform.OutboundType = metadataapi.OutboundTypeLoadBalancer
		}, true},
		{"UDR", func(cluster *coreapi.Cluster) {
			cluster.CustomerProperties.Platform.OutboundType = metadataapi.OutboundType("UserDefinedRouting")
		}, false},
		{"deleting", func(cluster *coreapi.Cluster) {
			cluster.ServiceProviderProperties.DeletionTimestamp = ptr.To(metav1.Now())
			cluster.ServiceProviderProperties.ClusterServiceID = nil
		}, true},
		{"missing CS ID", func(cluster *coreapi.Cluster) { cluster.ServiceProviderProperties.ClusterServiceID = nil }, false},
		{"empty CS ID", func(cluster *coreapi.Cluster) {
			cluster.ServiceProviderProperties.ClusterServiceID = new(metadataapi.InternalID)
		}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newNodePoolEgressFixture(t)
			test.change(fixture.cluster)
			needsWork := (&nodePoolEgressPublicIPsSyncer{}).needsWork(fixture.cluster, fixture.serviceProviderCluster)
			require.Equal(t, test.want, needsWork)
		})
	}
}

func TestNodePoolEgressPublicIPsNeedsWorkWithoutConfirmedResourceGroup(t *testing.T) {
	for _, scenario := range []string{"missing SPC", "missing MRG", "pending MRG"} {
		fixture := newNodePoolEgressFixture(t)
		var serviceProviderCluster *coreapi.ServiceProviderCluster
		if scenario != "missing SPC" {
			serviceProviderCluster = &coreapi.ServiceProviderCluster{}
			if scenario == "pending MRG" {
				serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.PendingAzureResource = testManagedResourceGroupID(t)
			}
		}
		syncer := &nodePoolEgressPublicIPsSyncer{}
		if scenario != "missing SPC" {
			require.False(t, syncer.needsWork(fixture.cluster, serviceProviderCluster), scenario)
		}
		fixture.cluster.ServiceProviderProperties.DeletionTimestamp = ptr.To(metav1.Now())
		fixture.cluster.ServiceProviderProperties.ClusterServiceID = nil
		require.True(t, syncer.needsWork(fixture.cluster, serviceProviderCluster), "%s: deletion must not depend on SPC or MRG", scenario)
		fixture.cluster.CustomerProperties.Platform.OutboundType = metadataapi.OutboundType("UserDefinedRouting")
		require.False(t, syncer.needsWork(fixture.cluster, serviceProviderCluster))
	}
}

type nodePoolEgressServiceProviderClusterLister struct {
	corelisters.ServiceProviderClusterLister
	calls int
	err   error
}

func (lister *nodePoolEgressServiceProviderClusterLister) Get(ctx context.Context, subscriptionID, resourceGroupName, clusterName string) (*coreapi.ServiceProviderCluster, error) {
	lister.calls++
	if lister.err != nil {
		return nil, lister.err
	}
	return lister.ServiceProviderClusterLister.Get(ctx, subscriptionID, resourceGroupName, clusterName)
}

func TestNodePoolEgressPublicIPsPrerequisiteReads(t *testing.T) {
	for _, scenario := range []string{"confirmed", "missing cluster", "missing MRG", "pending MRG", "missing SPC", "SPC error", "missing CS ID", "UDR", "deleting", "deleting UDR", "deleting SPC error", "UDR SPC error", "missing CS ID SPC error", "deleting missing SPC", "deleting UDR missing SPC"} {
		t.Run(scenario, func(t *testing.T) {
			fixture := newNodePoolEgressFixture(t)
			indexer := coreinformers.NewServiceProviderClusterInformer(nil, nil).GetIndexer()
			require.NoError(t, indexer.Add(fixture.serviceProviderCluster))
			lister := &nodePoolEgressServiceProviderClusterLister{ServiceProviderClusterLister: corelisters.NewServiceProviderClusterLister(indexer)}
			fixture.syncer.serviceProviderClusterLister = lister
			wantReads := 1
			switch scenario {
			case "missing cluster":
				fixture.syncer.clusterLister = &corelistertesting.SliceClusterLister{}
				wantReads = 0
			case "missing MRG":
				fixture.serviceProviderCluster.Status.AzureResources.ManagedResourceGroup = coreapi.AzureReference{}
			case "pending MRG":
				fixture.serviceProviderCluster.Status.AzureResources.ManagedResourceGroup = coreapi.AzureReference{PendingAzureResource: testManagedResourceGroupID(t)}
			case "missing SPC":
				require.NoError(t, indexer.Delete(fixture.serviceProviderCluster))
			case "missing CS ID", "UDR", "deleting", "deleting UDR", "deleting SPC error", "UDR SPC error", "missing CS ID SPC error", "deleting missing SPC", "deleting UDR missing SPC":
				fixture.cluster.ServiceProviderProperties.ClusterServiceID = nil
				fixture.serviceProviderCluster.Status.AzureResources.ManagedResourceGroup = coreapi.AzureReference{}
				if strings.Contains(scenario, "UDR") {
					fixture.cluster.CustomerProperties.Platform.OutboundType = metadataapi.OutboundType("UserDefinedRouting")
				}
				if strings.HasPrefix(scenario, "deleting") {
					fixture.cluster.ServiceProviderProperties.DeletionTimestamp = ptr.To(metav1.Now())
				}
			}
			if strings.HasSuffix(scenario, "SPC error") {
				lister.err = errors.New("SPC cache unavailable")
			}
			if strings.HasSuffix(scenario, "missing SPC") {
				require.NoError(t, indexer.Delete(fixture.serviceProviderCluster))
			}
			if scenario != "confirmed" {
				fixture.syncer.subscriptionLister = nil
				fixture.syncer.deploymentStackDesireLister = nil
			}
			err := fixture.syncer.SyncOnce(fixture.ctx, fixture.key)
			if strings.HasSuffix(scenario, "SPC error") {
				require.ErrorIs(t, err, lister.err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, wantReads, lister.calls, "reuse the single observed SPC")
			require.Empty(t, fixture.db.GetAllDocuments())
			fixture.refreshSPC(t)
			if scenario == "confirmed" {
				require.Len(t, fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs, 9)
			} else {
				require.Empty(t, fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs)
			}
		})
	}
}

func TestNodePoolEgressPublicIPsPrerequisites(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*nodePoolEgressFixture)
	}{
		{"missing cluster", func(f *nodePoolEgressFixture) { f.syncer.clusterLister = &corelistertesting.SliceClusterLister{} }},
		{"UDR", func(f *nodePoolEgressFixture) {
			f.cluster.CustomerProperties.Platform.OutboundType = metadataapi.OutboundType("UserDefinedRouting")
		}},
		{"missing CS ID", func(f *nodePoolEgressFixture) { f.cluster.ServiceProviderProperties.ClusterServiceID = nil }},
		{"empty CS ID", func(f *nodePoolEgressFixture) {
			f.cluster.ServiceProviderProperties.ClusterServiceID = new(metadataapi.InternalID)
		}},
		{"missing SPC", func(f *nodePoolEgressFixture) {
			f.syncer.serviceProviderClusterLister = &corelistertesting.SliceServiceProviderClusterLister{}
		}},
		{"pending MRG only", func(f *nodePoolEgressFixture) {
			f.serviceProviderCluster.Status.AzureResources.ManagedResourceGroup = coreapi.AzureReference{PendingAzureResource: testManagedResourceGroupID(t)}
		}},
		{"missing subscription", func(f *nodePoolEgressFixture) {
			f.syncer.subscriptionLister = &corelistertesting.SliceSubscriptionLister{}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newNodePoolEgressFixture(t)
			test.change(fixture)
			require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
			assert.Empty(t, fixture.db.GetAllDocuments())
		})
	}
	t.Run("cluster prerequisite becomes available on retry", func(t *testing.T) {
		fixture := newNodePoolEgressFixture(t)
		clusterServiceID := fixture.cluster.ServiceProviderProperties.ClusterServiceID
		fixture.cluster.ServiceProviderProperties.ClusterServiceID = nil
		require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
		require.Empty(t, fixture.db.GetAllDocuments())
		fixture.cluster.ServiceProviderProperties.ClusterServiceID = clusterServiceID
		fixture.reserve(t)
		require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
		fixture.refresh(t)
	})
	t.Run("prerequisite becomes available on retry", func(t *testing.T) {
		fixture := newNodePoolEgressFixture(t)
		fixture.subscription.Properties.TenantId = nil
		require.ErrorContains(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key), "has no tenant ID")
		fixture.subscription.Properties.TenantId = ptr.To(testTenantID)
		fixture.reserve(t)
		require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
		fixture.refresh(t)
	})
	t.Run("confirmed scope is authoritative", func(t *testing.T) {
		fixture := newNodePoolEgressFixture(t)
		fixture.cluster.CustomerProperties.Platform.ManagedResourceGroup = "another-mrg"
		fixture.cluster.Location = "westus2"
		fixture.reserve(t)
		require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
		desire := fixture.refresh(t)
		require.Equal(t, fixture.serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource, desire.Spec.TargetResourceID.Parent)
		require.Len(t, fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs, 9)
		for _, resourceID := range fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs {
			require.Equal(t, fixture.serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource, resourceID.Parent)
		}
		expected, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsDesiredSpec(fixture.cluster, fixture.serviceProviderCluster, fixture.subscription)
		require.NoError(t, err)
		require.NotNil(t, expected)
		matches, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsIntentMatches(*expected, desire)
		require.NoError(t, err)
		require.True(t, matches)
		data, err := json.Marshal(desire.Spec.Stack.Properties.Template)
		require.NoError(t, err)
		var template struct {
			Resources []struct{ Location string } `json:"resources"`
		}
		require.NoError(t, json.Unmarshal(data, &template))
		require.Len(t, template.Resources, 9)
		for _, resource := range template.Resources {
			require.Equal(t, fixture.cluster.Location, resource.Location)
		}
	})
}

func TestNodePoolEgressPublicIPsSharedScopeValidation(t *testing.T) {
	for _, reserved := range []bool{false, true} {
		for _, scenario := range []string{"missing", "group", "subscription"} {
			t.Run(fmt.Sprintf("reserved=%t/%s", reserved, scenario), func(t *testing.T) {
				fixture := newNodePoolEgressFixture(t)
				fixture.reserve(t)
				require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
				fixture.refresh(t)
				changed := fixture.serviceProviderCluster.DeepCopy()
				if !reserved {
					changed.Status.ReservedNodePoolEgressPublicIPResourceIDs = nil
				}
				switch scenario {
				case "missing":
					changed.Status.AzureResources.ManagedResourceGroup.AzureResource = nil
				case "group":
					changed.Status.AzureResources.ManagedResourceGroup.AzureResource = metadataapi.Must(azcorearm.ParseResourceID(testManagedResourceGroupID(t).String() + "-other"))
				case "subscription":
					changed.Status.AzureResources.ManagedResourceGroup.AzureResource = metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/other/resourceGroups/" + testManagedResourceGroupID(t).Name))
				}
				crud := fixture.syncer.resourcesDBClient.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName)
				_, err := crud.Replace(fixture.ctx, changed, nil)
				require.NoError(t, err)
				fixture.refreshSPC(t)
				beforeSPC := fixture.serviceProviderCluster.DeepCopy()
				beforeDesires := fixture.db.GetAllDocuments()
				spec, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsDesiredSpec(fixture.cluster, fixture.serviceProviderCluster, fixture.subscription)
				require.NoError(t, err)
				if scenario == "missing" {
					require.Nil(t, spec)
				} else {
					require.NotNil(t, spec, "desired intent is independent of old reservations")
				}
				ready, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsReserved(fixture.cluster, fixture.serviceProviderCluster)
				require.NoError(t, err)
				require.False(t, ready)
				err = fixture.syncer.SyncOnce(fixture.ctx, fixture.key)
				require.NoError(t, err)
				fixture.refreshSPC(t)
				if scenario == "missing" {
					require.Equal(t, beforeSPC, fixture.serviceProviderCluster, "missing confirmed scope must wait")
				} else {
					expected, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPResourceIDs(fixture.serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource, "cs-cluster")
					require.NoError(t, err)
					require.Equal(t, expected, fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs, "reserve only IDs in the authoritative confirmed scope")
					beforeSPC = fixture.serviceProviderCluster.DeepCopy()
					require.ErrorContains(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key), "target is immutable")
					fixture.refreshSPC(t)
					require.Equal(t, beforeSPC, fixture.serviceProviderCluster)
					spec, err = nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsDesiredSpec(fixture.cluster, fixture.serviceProviderCluster, fixture.subscription)
					require.NoError(t, err)
					require.NotNil(t, spec)
					ready, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsReady(*spec, fixture.lister.desire, expected)
					require.NoError(t, err)
					require.False(t, ready, "reservation cannot make a foreign stack current")
				}
				require.Equal(t, beforeDesires, fixture.db.GetAllDocuments(), "scope mismatch must not publish or replace intent")
			})
		}
	}
}

func TestNodePoolEgressPublicIPsMissingTenant(t *testing.T) {
	for _, change := range []func(*coreapi.Subscription){
		func(subscription *coreapi.Subscription) { subscription.Properties = nil },
		func(subscription *coreapi.Subscription) { subscription.Properties.TenantId = nil },
		func(subscription *coreapi.Subscription) { subscription.Properties.TenantId = ptr.To("") },
	} {
		fixture := newNodePoolEgressFixture(t)
		change(fixture.subscription)
		require.ErrorContains(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key), "has no tenant ID")
		require.Empty(t, fixture.db.GetAllDocuments())
	}
}

func TestNodePoolEgressPublicIPsReservedID(t *testing.T) {
	fixture := newNodePoolEgressFixture(t)
	fixture.cluster.ServiceProviderProperties.PendingClusterServiceID = fixture.cluster.ServiceProviderProperties.ClusterServiceID
	fixture.cluster.ServiceProviderProperties.ClusterServiceID = nil
	needsWork := fixture.syncer.needsWork(fixture.cluster, fixture.serviceProviderCluster)
	require.True(t, needsWork)
	fixture.reserve(t)
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
	desire := fixture.refresh(t)
	for index, reserved := range fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs {
		require.Equal(t, fmt.Sprintf("cs-cluster-%d", index), reserved.Name)
	}
	expected, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsDesiredSpec(fixture.cluster, fixture.serviceProviderCluster, fixture.subscription)
	require.NoError(t, err)
	require.NotNil(t, expected)
	expectedHash, err := azureresourcesapihelpers.DeploymentStackDesireSpecHash(*expected)
	require.NoError(t, err)
	actualHash, err := azureresourcesapihelpers.DeploymentStackDesireSpecHash(desire.Spec)
	require.NoError(t, err)
	require.Equal(t, expectedHash, actualHash)
	fixture.cluster.ServiceProviderProperties.ClusterServiceID = fixture.cluster.ServiceProviderProperties.PendingClusterServiceID
	fixture.cluster.ServiceProviderProperties.PendingClusterServiceID = nil
	before := fixture.db.GetAllDocuments()
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
	require.Equal(t, before, fixture.db.GetAllDocuments(), "confirming the reserved ID must not change intent")
}

func TestNodePoolEgressPublicIPsOldTargetIsImmutable(t *testing.T) {
	fixture := newNodePoolEgressFixture(t)
	fixture.reserve(t)
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
	desire := fixture.refresh(t)
	desire.Spec.TargetResourceID = metadataapi.Must(azcorearm.ParseResourceID(testManagedResourceGroupID(t).String() + "/providers/Microsoft.Resources/deploymentStacks/egress-public-ips"))
	crud, err := fixture.db.DeploymentStackDesiresForCluster(testSubscriptionID, testResourceGroupName, testClusterName)
	require.NoError(t, err)
	_, err = crud.Replace(fixture.ctx, desire, nil)
	require.NoError(t, err)
	fixture.refresh(t)
	before := fixture.db.GetAllDocuments()
	reserved := fixture.serviceProviderCluster.DeepCopy()
	require.ErrorContains(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key), "target is immutable")
	require.Equal(t, before, fixture.db.GetAllDocuments())
	fixture.refreshSPC(t)
	require.Equal(t, reserved, fixture.serviceProviderCluster)
}

func TestNodePoolEgressPublicIPsExistingClusterAndStatus(t *testing.T) {
	fixture := newNodePoolEgressFixture(t)
	fixture.cluster.CustomerProperties.Platform.OutboundType = metadataapi.OutboundTypeLoadBalancer
	fixture.cluster.ServiceProviderProperties.ProvisioningState = coreapi.ProvisioningStateSucceeded
	fixture.reserve(t)
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
	desire := fixture.refresh(t)
	desire.Status = azureresourcesapi.DeploymentStackDesireStatus{
		ObservedSpecHash: "executor-hash",
		ObservedAt:       ptr.To(metav1.NewTime(time.Now())),
		Conditions:       []metav1.Condition{{Type: azureresourcesapi.DeploymentStackDesireConditionTypeSuccessfullyApplied, Status: metav1.ConditionTrue}},
		Stack:            &armdeploymentstacks.DeploymentStack{ID: ptr.To(desire.Spec.TargetResourceID.String())},
	}
	crud, err := fixture.db.DeploymentStackDesiresForCluster(testSubscriptionID, testResourceGroupName, testClusterName)
	require.NoError(t, err)
	_, err = crud.Replace(fixture.ctx, desire, nil)
	require.NoError(t, err)
	previous := fixture.refresh(t).DeepCopy()
	fixture.subscription.Properties.TenantId = ptr.To("updated-tenant")
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
	updated := fixture.refresh(t)
	assert.Equal(t, "updated-tenant", updated.Spec.Authentication.FirstPartyApplication.TenantID)
	assert.Equal(t, previous.Status, updated.Status, "producer must preserve executor-owned status")
	assert.Equal(t, testTenantID, previous.Spec.Authentication.FirstPartyApplication.TenantID, "cached object must not be mutated")
	assert.Equal(t, previous.Spec.TargetResourceID, updated.Spec.TargetResourceID)
}

func TestNodePoolEgressPublicIPsMalformedTargetIsImmutable(t *testing.T) {
	for _, target := range []*azcorearm.ResourceID{nil, {}} {
		fixture := newNodePoolEgressFixture(t)
		fixture.reserve(t)
		require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
		desire := fixture.refresh(t)
		desire.Spec.TargetResourceID = target
		before := fixture.db.GetAllDocuments()
		beforeSPC := fixture.serviceProviderCluster.DeepCopy()
		require.ErrorContains(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key), "target is immutable")
		require.Equal(t, before, fixture.db.GetAllDocuments())
		fixture.refreshSPC(t)
		require.Equal(t, beforeSPC, fixture.serviceProviderCluster)
	}
}

func TestNodePoolEgressPublicIPsConflictsAndTarget(t *testing.T) {
	fixture := newNodePoolEgressFixture(t)
	fixture.reserve(t)
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
	fixture.refreshSPC(t)
	beforeCreateConflict := fixture.db.GetAllDocuments()
	err := fixture.syncer.SyncOnce(fixture.ctx, fixture.key)
	require.NoError(t, err, "stale absent cache must yield on a create conflict")
	require.Equal(t, beforeCreateConflict, fixture.db.GetAllDocuments())
	beforeCreateRetry := fixture.db.GetAllDocuments()
	stale := fixture.refresh(t).DeepCopy()
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
	require.Equal(t, beforeCreateRetry, fixture.db.GetAllDocuments())
	fixture.subscription.Properties.TenantId = ptr.To("tenant-two")
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
	fixture.lister.desire = stale
	beforeConflict := fixture.db.GetAllDocuments()
	err = fixture.syncer.SyncOnce(fixture.ctx, fixture.key)
	require.NoError(t, err, "stale replacement must yield to a later reconciliation")
	require.Equal(t, beforeConflict, fixture.db.GetAllDocuments())
	fixture.refresh(t)
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
	fixture.lister.desire.Spec.TargetResourceID = testManagedResourceGroupID(t)
	before := fixture.db.GetAllDocuments()
	require.ErrorContains(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key), "immutable")
	assert.Equal(t, before, fixture.db.GetAllDocuments())
	fixture.lister.err = errors.New("cache unavailable")
	err = fixture.syncer.SyncOnce(fixture.ctx, fixture.key)
	require.ErrorIs(t, err, fixture.lister.err)
	var tracked *utils.LineTrackingError
	require.ErrorAs(t, err, &tracked)
}

func TestNodePoolEgressPublicIPsDeletion(t *testing.T) {
	for _, scenario := range []struct {
		deleting   bool
		missingSPC bool
	}{
		{deleting: true},
		{deleting: true, missingSPC: true},
		{missingSPC: true},
	} {
		t.Run(fmt.Sprintf("deleting=%t/missingSPC=%t", scenario.deleting, scenario.missingSPC), func(t *testing.T) {
			fixture := newNodePoolEgressFixture(t)
			fixture.reserve(t)
			require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
			fixture.refreshSPC(t)
			reserved := fixture.serviceProviderCluster.DeepCopy()
			if scenario.deleting {
				fixture.cluster.ServiceProviderProperties.DeletionTimestamp = ptr.To(metav1.Now())
				fixture.cluster.ServiceProviderProperties.ClusterServiceID = nil
				needsWork := fixture.syncer.needsWork(fixture.cluster, nil)
				require.True(t, needsWork, "applicable deletion must not wait for a CS ID")
			}
			if scenario.missingSPC {
				fixture.syncer.serviceProviderClusterLister = &corelistertesting.SliceServiceProviderClusterLister{}
			}
			fixture.syncer.subscriptionLister = nil
			fixture.syncer.deploymentStackDesireLister = nil
			before := fixture.db.GetAllDocuments()
			require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
			crud, err := fixture.db.DeploymentStackDesiresForCluster(testSubscriptionID, testResourceGroupName, testClusterName)
			require.NoError(t, err)
			_, err = crud.Get(fixture.ctx, azureresourcesapi.NodePoolEgressPublicIPsDeploymentStackDesireName)
			if scenario.missingSPC {
				require.NoError(t, err, "leave the desire for ordinary child-resource cleanup")
				require.Equal(t, before, fixture.db.GetAllDocuments(), "missing SPC must not cause producer writes")
			} else {
				assert.True(t, cosmosstorageutils.IsNotFoundError(err))
			}
			require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key), "cleanup is idempotent")
			fixture.refreshSPC(t)
			require.Equal(t, reserved, fixture.serviceProviderCluster, "Cosmos desire cleanup must not remove reserved identities")
			assert.NotNil(t, fixture.serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource, "existing MRG cleanup remains responsible for Azure deletion")
		})
	}
}

func TestNodePoolEgressPublicIPsNonapplicableRouting(t *testing.T) {
	for _, deleting := range []bool{false, true} {
		for _, existing := range []bool{false, true} {
			t.Run(fmt.Sprintf("deleting=%t/existing=%t", deleting, existing), func(t *testing.T) {
				fixture := newNodePoolEgressFixture(t)
				if existing {
					fixture.reserve(t)
					require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
					fixture.refreshSPC(t)
				}
				fixture.cluster.CustomerProperties.Platform.OutboundType = metadataapi.OutboundType("UserDefinedRouting")
				if deleting {
					fixture.cluster.ServiceProviderProperties.DeletionTimestamp = ptr.To(metav1.Now())
				}
				require.False(t, nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsApplicable(fixture.cluster))
				needsWork := fixture.syncer.needsWork(fixture.cluster, fixture.serviceProviderCluster)
				require.False(t, needsWork)
				before := fixture.db.GetAllDocuments()
				beforeSPC := fixture.serviceProviderCluster.DeepCopy()
				fixture.syncer.subscriptionLister = nil
				fixture.syncer.deploymentStackDesireLister = nil
				fixture.syncer.azureResourcesDBClient = nil
				require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
				require.Equal(t, before, fixture.db.GetAllDocuments())
				fixture.refreshSPC(t)
				require.Equal(t, beforeSPC, fixture.serviceProviderCluster)
			})
		}
	}
}

func TestNodePoolEgressPublicIPsActiveRouting(t *testing.T) {
	for _, outbound := range []metadataapi.OutboundType{"", metadataapi.OutboundTypeLoadBalancer} {
		t.Run(string(outbound), func(t *testing.T) {
			fixture := newNodePoolEgressFixture(t)
			fixture.cluster.CustomerProperties.Platform.OutboundType = outbound
			require.True(t, nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsApplicable(fixture.cluster))
			confirmedScope := fixture.serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource
			fixture.serviceProviderCluster.Status.AzureResources.ManagedResourceGroup = coreapi.AzureReference{PendingAzureResource: confirmedScope}
			subscriptionLister := fixture.syncer.subscriptionLister
			fixture.syncer.subscriptionLister = nil
			require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
			require.Empty(t, fixture.db.GetAllDocuments())
			require.Empty(t, fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs)
			fixture.serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource = confirmedScope
			fixture.syncer.subscriptionLister = subscriptionLister
			fixture.reserve(t)
			require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
			desire := fixture.refresh(t)
			require.Len(t, fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs, 9)
			require.Equal(t, azureresourcesapi.DeploymentStackDesireActionTypeApply, desire.Spec.Action)
			before := fixture.db.GetAllDocuments()
			require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
			require.Equal(t, before, fixture.db.GetAllDocuments())
		})
	}
}

type reservationCheckedAzureDB struct {
	azureresourcescosmosstorage.AzureResourcesDBClient
	beforePublish func() error
}

func (db *reservationCheckedAzureDB) DeploymentStackDesiresForCluster(subscriptionID, resourceGroupName, clusterName string) (cosmosstorageutils.ResourceCRUD[azureresourcesapi.DeploymentStackDesire, *azureresourcesapi.DeploymentStackDesire], error) {
	if err := db.beforePublish(); err != nil {
		return nil, err
	}
	return db.AzureResourcesDBClient.DeploymentStackDesiresForCluster(subscriptionID, resourceGroupName, clusterName)
}

type desireReplaceFailingDB struct {
	azureresourcescosmosstorage.AzureResourcesDBClient
	err   error
	calls int
}

func (db *desireReplaceFailingDB) DeploymentStackDesiresForCluster(subscriptionID, resourceGroupName, clusterName string) (cosmosstorageutils.ResourceCRUD[azureresourcesapi.DeploymentStackDesire, *azureresourcesapi.DeploymentStackDesire], error) {
	crud, err := db.AzureResourcesDBClient.DeploymentStackDesiresForCluster(subscriptionID, resourceGroupName, clusterName)
	if err != nil {
		return nil, err
	}
	return &desireReplaceFailingCRUD{ResourceCRUD: crud, db: db}, nil
}

type desireReplaceFailingCRUD struct {
	cosmosstorageutils.ResourceCRUD[azureresourcesapi.DeploymentStackDesire, *azureresourcesapi.DeploymentStackDesire]
	db *desireReplaceFailingDB
}

func (crud *desireReplaceFailingCRUD) Replace(context.Context, *azureresourcesapi.DeploymentStackDesire, *azcosmos.ItemOptions) (*azureresourcesapi.DeploymentStackDesire, error) {
	crud.db.calls++
	return nil, crud.db.err
}

func TestNodePoolEgressPublicIPsDesireReplaceFailure(t *testing.T) {
	for _, failure := range []error{
		errors.New("desire replacement unavailable"),
		&azcore.ResponseError{StatusCode: http.StatusConflict},
		fmt.Errorf("wrapped: %w", &azcore.ResponseError{StatusCode: http.StatusPreconditionFailed}),
	} {
		t.Run(failure.Error(), func(t *testing.T) {
			fixture := newNodePoolEgressFixture(t)
			fixture.reserve(t)
			require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
			fixture.refresh(t)
			before := fixture.db.GetAllDocuments()
			beforeSPC := fixture.serviceProviderCluster.DeepCopy()
			fixture.cluster.Location = "westus2"
			failingDB := &desireReplaceFailingDB{AzureResourcesDBClient: fixture.db, err: failure}
			fixture.syncer.azureResourcesDBClient = failingDB
			err := fixture.syncer.SyncOnce(fixture.ctx, fixture.key)
			if cosmosstorageutils.IsPreconditionFailedError(failure) {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, failure)
			}
			require.Equal(t, 1, failingDB.calls, "do not retry a replacement within reconciliation")
			require.Equal(t, before, fixture.db.GetAllDocuments())
			fixture.refreshSPC(t)
			require.Equal(t, beforeSPC, fixture.serviceProviderCluster)
			fixture.syncer.azureResourcesDBClient = fixture.db
			fixture.refresh(t)
			require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
			expected, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsDesiredSpec(fixture.cluster, fixture.serviceProviderCluster, fixture.subscription)
			require.NoError(t, err)
			matches, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsIntentMatches(*expected, fixture.refresh(t))
			require.NoError(t, err)
			require.True(t, matches)
		})
	}
}

type desireCreateFailingDB struct {
	azureresourcescosmosstorage.AzureResourcesDBClient
	err   error
	calls int
}

func (db *desireCreateFailingDB) DeploymentStackDesiresForCluster(subscriptionID, resourceGroupName, clusterName string) (cosmosstorageutils.ResourceCRUD[azureresourcesapi.DeploymentStackDesire, *azureresourcesapi.DeploymentStackDesire], error) {
	crud, err := db.AzureResourcesDBClient.DeploymentStackDesiresForCluster(subscriptionID, resourceGroupName, clusterName)
	if err != nil {
		return nil, err
	}
	return &desireCreateFailingCRUD{ResourceCRUD: crud, db: db}, nil
}

type desireCreateFailingCRUD struct {
	cosmosstorageutils.ResourceCRUD[azureresourcesapi.DeploymentStackDesire, *azureresourcesapi.DeploymentStackDesire]
	db *desireCreateFailingDB
}

func (crud *desireCreateFailingCRUD) Create(context.Context, *azureresourcesapi.DeploymentStackDesire, *azcosmos.ItemOptions) (*azureresourcesapi.DeploymentStackDesire, error) {
	crud.db.calls++
	return nil, crud.db.err
}

func TestNodePoolEgressPublicIPsDesireCreateFailure(t *testing.T) {
	for _, failure := range []error{
		errors.New("desire creation unavailable"),
		fmt.Errorf("wrapped: %w", &azcore.ResponseError{StatusCode: http.StatusConflict}),
		&azcore.ResponseError{StatusCode: http.StatusPreconditionFailed},
	} {
		t.Run(failure.Error(), func(t *testing.T) {
			fixture := newNodePoolEgressFixture(t)
			fixture.reserve(t)
			before := fixture.db.GetAllDocuments()
			beforeSPC := fixture.serviceProviderCluster.DeepCopy()
			failingDB := &desireCreateFailingDB{AzureResourcesDBClient: fixture.db, err: failure}
			fixture.syncer.azureResourcesDBClient = failingDB
			err := fixture.syncer.SyncOnce(fixture.ctx, fixture.key)
			if cosmosstorageutils.IsConflictError(failure) {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, failure)
			}
			require.Equal(t, 1, failingDB.calls)
			require.Equal(t, before, fixture.db.GetAllDocuments())
			fixture.refreshSPC(t)
			require.Equal(t, beforeSPC, fixture.serviceProviderCluster)
			fixture.syncer.azureResourcesDBClient = fixture.db
			require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
			fixture.refresh(t)
			created := fixture.db.GetAllDocuments()
			require.NotEmpty(t, created)
			require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
			require.Equal(t, created, fixture.db.GetAllDocuments())
		})
	}
}

type reservationFailingDB struct {
	corecosmosstorage.ResourcesDBClient
	err error
}

func (db *reservationFailingDB) ServiceProviderClusters(subscriptionID, resourceGroupName, clusterName string) cosmosstorageutils.ResourceCRUD[coreapi.ServiceProviderCluster, *coreapi.ServiceProviderCluster] {
	return &reservationFailingCRUD{ResourceCRUD: db.ResourcesDBClient.ServiceProviderClusters(subscriptionID, resourceGroupName, clusterName), err: db.err}
}

type reservationFailingCRUD struct {
	cosmosstorageutils.ResourceCRUD[coreapi.ServiceProviderCluster, *coreapi.ServiceProviderCluster]
	err error
}

func (crud *reservationFailingCRUD) Replace(context.Context, *coreapi.ServiceProviderCluster, *azcosmos.ItemOptions) (*coreapi.ServiceProviderCluster, error) {
	return nil, crud.err
}

func TestNodePoolEgressPublicIPsReservationOrdering(t *testing.T) {
	fixture := newNodePoolEgressFixture(t)
	cached := fixture.serviceProviderCluster
	spcCRUD := fixture.syncer.resourcesDBClient.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName)
	publicationErr := errors.New("publication unavailable")
	publications := 0
	fixture.syncer.azureResourcesDBClient = &reservationCheckedAzureDB{AzureResourcesDBClient: fixture.db, beforePublish: func() error {
		stored, err := spcCRUD.Get(fixture.ctx, coreapi.ServiceProviderClusterResourceName)
		require.NoError(t, err)
		require.Len(t, stored.Status.ReservedNodePoolEgressPublicIPResourceIDs, 9, "reservation must be durable before any desire write")
		publications++
		return publicationErr
	}}
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key), "first pass only reserves IDs")
	require.Zero(t, publications)
	stored, err := spcCRUD.Get(fixture.ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	require.Len(t, stored.Status.ReservedNodePoolEgressPublicIPResourceIDs, 9)
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key), "stale SPC must yield on reservation conflict")
	require.Zero(t, publications)
	unchanged, err := spcCRUD.Get(fixture.ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	require.Equal(t, stored, unchanged)
	fixture.refreshSPC(t)
	require.ErrorIs(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key), publicationErr)
	require.Equal(t, 1, publications)
	require.Empty(t, fixture.db.GetAllDocuments())
	require.Empty(t, cached.Status.ReservedNodePoolEgressPublicIPResourceIDs, "cached SPC must not be mutated")
	fixture.refreshSPC(t)
	reserved := fixture.serviceProviderCluster.DeepCopy()
	require.Equal(t, "unrelated-ca", reserved.Status.ServingCABundle)
	copy := reserved.DeepCopy()
	copy.Status.ReservedNodePoolEgressPublicIPResourceIDs[0].Name = "changed-copy"
	require.Equal(t, "cs-cluster-0", reserved.Status.ReservedNodePoolEgressPublicIPResourceIDs[0].Name)
	publicationErr = nil
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
	desire := fixture.refresh(t)
	before := fixture.db.GetAllDocuments()
	desire.Status.ObservedSpecHash = "executor-only"
	needsWork := fixture.syncer.needsWork(fixture.cluster, fixture.serviceProviderCluster)
	require.True(t, needsWork)
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
	require.Equal(t, before, fixture.db.GetAllDocuments(), "reserved names and unchanged intent must not be rewritten")
	fixture.refreshSPC(t)
	require.Equal(t, reserved, fixture.serviceProviderCluster, "executor status changes must not write SPC")
	fixture.subscription.Properties.TenantId = ptr.To("updated-tenant")
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
	require.Equal(t, "updated-tenant", fixture.refresh(t).Spec.Authentication.FirstPartyApplication.TenantID)
	require.Equal(t, reserved, fixture.serviceProviderCluster)
}

func TestNodePoolEgressPublicIPsReservationWriteFailure(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		t.Run(fmt.Sprintf("conflict=%t", conflict), func(t *testing.T) {
			fixture := newNodePoolEgressFixture(t)
			db := fixture.syncer.resourcesDBClient
			reservationErr := errors.New("reservation unavailable")
			if conflict {
				updated := fixture.serviceProviderCluster.DeepCopy()
				updated.Status.ServingCABundle = "new-ca"
				_, err := db.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Replace(fixture.ctx, updated, nil)
				require.NoError(t, err)
			} else {
				fixture.syncer.resourcesDBClient = &reservationFailingDB{ResourcesDBClient: db, err: reservationErr}
			}
			fixture.syncer.azureResourcesDBClient = &reservationCheckedAzureDB{AzureResourcesDBClient: fixture.db, beforePublish: func() error {
				t.Fatal("failed reservation must not reach publication")
				return nil
			}}
			err := fixture.syncer.SyncOnce(fixture.ctx, fixture.key)
			if conflict {
				require.NoError(t, err)
				require.Empty(t, fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs, "stale cache must not be mutated")
			} else {
				require.ErrorIs(t, err, reservationErr)
			}
			require.Empty(t, fixture.db.GetAllDocuments())
			fixture.syncer.resourcesDBClient = db
			fixture.syncer.azureResourcesDBClient = fixture.db
			fixture.refreshSPC(t)
			require.Empty(t, fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs)
			if conflict {
				require.Equal(t, "new-ca", fixture.serviceProviderCluster.Status.ServingCABundle, "other writer's change must survive the failed reservation")
			}
			fixture.reserve(t)
			require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
			fixture.refresh(t)
			if conflict {
				require.Equal(t, "new-ca", fixture.serviceProviderCluster.Status.ServingCABundle)
			}
		})
	}
}

func TestNodePoolEgressPublicIPsDraftReservationBackfill(t *testing.T) {
	for _, matching := range []bool{true, false} {
		t.Run(fmt.Sprintf("matching=%t", matching), func(t *testing.T) {
			fixture := newNodePoolEgressFixture(t)
			fixture.reserve(t)
			require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
			desire := fixture.refresh(t)
			crud, err := fixture.db.DeploymentStackDesiresForCluster(testSubscriptionID, testResourceGroupName, testClusterName)
			require.NoError(t, err)
			desire.Status.ObservedSpecHash = "executor-status"
			if !matching {
				desire.Spec.Stack.Properties.Template = map[string]any{"changed": true}
			}
			_, err = crud.Replace(fixture.ctx, desire, nil)
			require.NoError(t, err)
			fixture.refresh(t)
			spcCRUD := fixture.syncer.resourcesDBClient.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName)
			unreserved := fixture.serviceProviderCluster.DeepCopy()
			unreserved.Status.ReservedNodePoolEgressPublicIPResourceIDs = nil
			_, err = spcCRUD.Replace(fixture.ctx, unreserved, nil)
			require.NoError(t, err)
			fixture.refreshSPC(t)
			before := fixture.db.GetAllDocuments()
			require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key), "reservation is independent of old stack intent")
			require.Equal(t, before, fixture.db.GetAllDocuments())
			fixture.refreshSPC(t)
			require.Len(t, fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs, 9)
			storedSPC := fixture.serviceProviderCluster.DeepCopy()
			fixture.syncer.azureResourcesDBClient = &reservationCheckedAzureDB{AzureResourcesDBClient: fixture.db, beforePublish: func() error {
				persisted, err := spcCRUD.Get(fixture.ctx, coreapi.ServiceProviderClusterResourceName)
				require.NoError(t, err)
				require.Len(t, persisted.Status.ReservedNodePoolEgressPublicIPResourceIDs, 9)
				return nil
			}}
			require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
			fixture.refreshSPC(t)
			require.Equal(t, storedSPC, fixture.serviceProviderCluster)
			updated := fixture.refresh(t)
			require.Equal(t, desire.Status, updated.Status)
			expected, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsDesiredSpec(fixture.cluster, fixture.serviceProviderCluster, fixture.subscription)
			require.NoError(t, err)
			require.Equal(t, metadataapi.Must(azureresourcesapihelpers.DeploymentStackDesireSpecHash(*expected)), metadataapi.Must(azureresourcesapihelpers.DeploymentStackDesireSpecHash(updated.Spec)))
			if matching {
				require.Equal(t, before, fixture.db.GetAllDocuments())
			}
			beforeRetry := fixture.db.GetAllDocuments()
			require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
			require.Equal(t, beforeRetry, fixture.db.GetAllDocuments())
		})
	}
}

func TestNodePoolEgressPublicIPsMutableIntentBackfill(t *testing.T) {
	fixture := newNodePoolEgressFixture(t)
	fixture.reserve(t)
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
	desire := fixture.refresh(t)
	reserved := fixture.serviceProviderCluster.DeepCopy().Status.ReservedNodePoolEgressPublicIPResourceIDs
	data, err := json.Marshal(desire.Spec.Stack.Properties.Template)
	require.NoError(t, err)
	var template map[string]any
	require.NoError(t, json.Unmarshal(data, &template))
	template["contentVersion"] = "0.9.0.0"
	for _, resource := range template["resources"].([]any) {
		resource.(map[string]any)["apiVersion"] = "2023-11-01"
		resource.(map[string]any)["properties"].(map[string]any)["idleTimeoutInMinutes"] = 8
	}
	desire.Spec.Stack.Properties.Template = template
	desire.Status.ObservedSpecHash = metadataapi.Must(azureresourcesapihelpers.DeploymentStackDesireSpecHash(desire.Spec))
	desire.Status.Conditions = []metav1.Condition{{Type: azureresourcesapi.DeploymentStackDesireConditionTypeSuccessfullyApplied, Status: metav1.ConditionTrue}}
	desire.Status.Stack = &armdeploymentstacks.DeploymentStack{Properties: &armdeploymentstacks.DeploymentStackProperties{}}
	for _, resourceID := range reserved {
		desire.Status.Stack.Properties.Resources = append(desire.Status.Stack.Properties.Resources, &armdeploymentstacks.ManagedResourceReference{ID: ptr.To(resourceID.String()), Status: ptr.To(armdeploymentstacks.ResourceStatusModeManaged)})
	}
	crud, err := fixture.db.DeploymentStackDesiresForCluster(testSubscriptionID, testResourceGroupName, testClusterName)
	require.NoError(t, err)
	_, err = crud.Replace(fixture.ctx, desire, nil)
	require.NoError(t, err)
	desire = fixture.refresh(t)
	spcCRUD := fixture.syncer.resourcesDBClient.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName)
	unreserved := fixture.serviceProviderCluster.DeepCopy()
	unreserved.Status.ReservedNodePoolEgressPublicIPResourceIDs = nil
	_, err = spcCRUD.Replace(fixture.ctx, unreserved, nil)
	require.NoError(t, err)
	fixture.refreshSPC(t)
	publicationErr := errors.New("publication unavailable")
	fixture.syncer.azureResourcesDBClient = &reservationCheckedAzureDB{AzureResourcesDBClient: fixture.db, beforePublish: func() error {
		stored, err := spcCRUD.Get(fixture.ctx, coreapi.ServiceProviderClusterResourceName)
		require.NoError(t, err)
		require.Equal(t, reserved, stored.Status.ReservedNodePoolEgressPublicIPResourceIDs)
		return publicationErr
	}}
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key), "rollback recovery only reserves IDs")
	before := fixture.db.GetAllDocuments()
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key), "stale recovery must not update intent")
	require.Equal(t, before, fixture.db.GetAllDocuments())
	require.Equal(t, desire, fixture.refresh(t), "reservation pass must not change existing intent")
	require.ErrorIs(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key), publicationErr)
	require.Equal(t, desire, fixture.refresh(t), "failed publication must not change intent")
	expected, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsDesiredSpec(fixture.cluster, fixture.serviceProviderCluster, fixture.subscription)
	require.NoError(t, err)
	ready, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsReady(*expected, desire, reserved)
	require.NoError(t, err)
	require.False(t, ready, "old success cannot satisfy the current expected spec")
	var concurrentDesire *azureresourcesapi.DeploymentStackDesire
	fixture.syncer.azureResourcesDBClient = &reservationCheckedAzureDB{AzureResourcesDBClient: fixture.db, beforePublish: func() error {
		concurrent := desire.DeepCopy()
		concurrent.Spec.ReconcileInterval.Duration = time.Minute
		concurrent.Status.Conditions[0].Message = "executor update"
		var err error
		concurrentDesire, err = crud.Replace(fixture.ctx, concurrent, nil)
		require.NoError(t, err)
		return nil
	}}
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key), "stale desire replacement must yield without retrying")
	require.Equal(t, concurrentDesire, fixture.refresh(t), "other writer's spec and status must survive")
	require.Equal(t, reserved, fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs)
	fixture.syncer.azureResourcesDBClient = fixture.db
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
	updated := fixture.refresh(t)
	require.Equal(t, metadataapi.Must(azureresourcesapihelpers.DeploymentStackDesireSpecHash(*expected)), metadataapi.Must(azureresourcesapihelpers.DeploymentStackDesireSpecHash(updated.Spec)))
	require.Equal(t, concurrentDesire.Status, updated.Status)
	ready, err = nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsReady(*expected, updated, reserved)
	require.NoError(t, err)
	require.False(t, ready, "old observation cannot satisfy the updated spec")
	before = fixture.db.GetAllDocuments()
	storedSPC := fixture.serviceProviderCluster.DeepCopy()
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
	require.Equal(t, before, fixture.db.GetAllDocuments())
	fixture.refreshSPC(t)
	require.Equal(t, storedSPC, fixture.serviceProviderCluster, "retry must not rewrite reservations")
}

func TestNodePoolEgressPublicIPsInitialReservationRefresh(t *testing.T) {
	fixture := newNodePoolEgressFixture(t)
	fixture.reserve(t)
	canonical := fixture.serviceProviderCluster.DeepCopy().Status.ReservedNodePoolEgressPublicIPResourceIDs
	replacement := fixture.serviceProviderCluster.DeepCopy()
	replacement.Status.ReservedNodePoolEgressPublicIPResourceIDs[0] = metadataapi.Must(azcorearm.ParseResourceID(canonical[0].String() + "-old"))
	_, err := fixture.syncer.resourcesDBClient.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Replace(fixture.ctx, replacement, nil)
	require.NoError(t, err)
	fixture.refreshSPC(t)
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
	require.Empty(t, fixture.db.GetAllDocuments(), "even a refreshed initial reservation precedes publication")
	fixture.refreshSPC(t)
	require.Equal(t, canonical, fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs)
	require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
	desire := fixture.refresh(t)
	require.Equal(t, armdeploymentstacks.UnmanageActionResourceModeDelete, *desire.Spec.Stack.Properties.ActionOnUnmanage.Resources)
}

func TestNodePoolEgressPublicIPsRetiredSet(t *testing.T) {
	for _, oldCount := range []int{8, 9, 10} {
		for _, populated := range []bool{false, true} {
			t.Run(fmt.Sprintf("oldCount=%d/populated=%t", oldCount, populated), func(t *testing.T) {
				fixture := newNodePoolEgressFixture(t)
				fixture.reserve(t)
				require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
				desire := fixture.refresh(t)
				canonical := fixture.serviceProviderCluster.DeepCopy().Status.ReservedNodePoolEgressPublicIPResourceIDs
				legacy := make([]*azcorearm.ResourceID, 0, oldCount)
				data, err := json.Marshal(desire.Spec.Stack.Properties.Template)
				require.NoError(t, err)
				var template map[string]any
				require.NoError(t, json.Unmarshal(data, &template))
				resources := make([]any, 0, oldCount)
				for index := 0; index < oldCount; index++ {
					resource := maps.Clone(template["resources"].([]any)[0].(map[string]any))
					name := fmt.Sprintf("retired-%d", index)
					resource["name"] = name
					resources = append(resources, resource)
					legacy = append(legacy, metadataapi.Must(azcorearm.ParseResourceID(testManagedResourceGroupID(t).String()+"/providers/Microsoft.Network/publicIPAddresses/"+name)))
				}
				template["resources"] = resources
				desire.Spec.Stack.Properties.Template = template
				desire.Spec.Stack.Properties.ActionOnUnmanage.Resources = ptr.To(armdeploymentstacks.UnmanageActionResourceModeDetach)
				desire.Status.ObservedSpecHash = metadataapi.Must(azureresourcesapihelpers.DeploymentStackDesireSpecHash(desire.Spec))
				desire.Status.Stack = &armdeploymentstacks.DeploymentStack{Properties: &armdeploymentstacks.DeploymentStackProperties{}}
				for _, resourceID := range legacy {
					desire.Status.Stack.Properties.Resources = append(desire.Status.Stack.Properties.Resources, &armdeploymentstacks.ManagedResourceReference{ID: ptr.To(resourceID.String()), Status: ptr.To(armdeploymentstacks.ResourceStatusModeManaged)})
				}
				desire.Status.Conditions = []metav1.Condition{{Type: azureresourcesapi.DeploymentStackDesireConditionTypeSuccessfullyApplied, Status: metav1.ConditionTrue}}
				crud, err := fixture.db.DeploymentStackDesiresForCluster(testSubscriptionID, testResourceGroupName, testClusterName)
				require.NoError(t, err)
				_, err = crud.Replace(fixture.ctx, desire, nil)
				require.NoError(t, err)
				spcCRUD := fixture.syncer.resourcesDBClient.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName)
				replacement := fixture.serviceProviderCluster.DeepCopy()
				replacement.Status.ReservedNodePoolEgressPublicIPResourceIDs = nil
				if populated {
					replacement.Status.ReservedNodePoolEgressPublicIPResourceIDs = legacy
				}
				_, err = spcCRUD.Replace(fixture.ctx, replacement, nil)
				require.NoError(t, err)
				oldDesire := fixture.refresh(t)
				oldSPC := fixture.serviceProviderCluster.DeepCopy()
				otherWriter := fixture.serviceProviderCluster.DeepCopy()
				otherWriter.Status.ServingCABundle = "concurrent-ca"
				_, err = spcCRUD.Replace(fixture.ctx, otherWriter, nil)
				require.NoError(t, err)
				beforeCalls := fixture.lister.calls
				require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key), "stale SPC conflict must yield")
				require.Equal(t, beforeCalls, fixture.lister.calls, "reservation pass must not look up a desire")
				require.Equal(t, oldDesire, fixture.refresh(t))
				require.Equal(t, "concurrent-ca", fixture.serviceProviderCluster.Status.ServingCABundle)
				require.Equal(t, oldSPC.Status.ReservedNodePoolEgressPublicIPResourceIDs, fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs)
				beforeCalls = fixture.lister.calls
				require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key), "persist canonical IDs before changing existing intent")
				require.Equal(t, beforeCalls, fixture.lister.calls)
				require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key), "stale reservation must not publish")
				require.Equal(t, oldDesire, fixture.refresh(t), "SPC advances even while old IPs remain managed")
				require.Equal(t, canonical, fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs)
				require.Equal(t, "concurrent-ca", fixture.serviceProviderCluster.Status.ServingCABundle)
				reservedSPC := fixture.serviceProviderCluster.DeepCopy()
				expected, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsDesiredSpec(fixture.cluster, fixture.serviceProviderCluster, fixture.subscription)
				require.NoError(t, err)
				require.NotNil(t, expected)
				ready, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsReady(*expected, oldDesire, canonical)
				require.NoError(t, err)
				require.False(t, ready, "fresh SPC cannot make old stack success current")
				failingDB := &desireReplaceFailingDB{AzureResourcesDBClient: fixture.db, err: &azcore.ResponseError{StatusCode: http.StatusPreconditionFailed}}
				fixture.syncer.azureResourcesDBClient = failingDB
				beforeCalls = fixture.lister.calls
				require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
				require.Equal(t, beforeCalls+1, fixture.lister.calls, "one observed desire per sync")
				require.Equal(t, 1, failingDB.calls)
				require.Equal(t, oldDesire, fixture.refresh(t))
				require.Equal(t, reservedSPC, fixture.serviceProviderCluster)
				fixture.syncer.azureResourcesDBClient = fixture.db
				require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
				fixture.refreshSPC(t)
				require.Equal(t, reservedSPC, fixture.serviceProviderCluster, "desire update must not also refresh SPC")
				require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key), "stale desire conflict must yield")
				updated := fixture.refresh(t)
				require.Equal(t, armdeploymentstacks.UnmanageActionResourceModeDelete, *updated.Spec.Stack.Properties.ActionOnUnmanage.Resources)
				require.Equal(t, oldDesire.Status, updated.Status, "must not manufacture fresh success")
				ready, err = nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsReady(*expected, updated, canonical)
				require.NoError(t, err)
				require.False(t, ready)
				updated.Status.ObservedSpecHash = metadataapi.Must(azureresourcesapihelpers.DeploymentStackDesireSpecHash(updated.Spec))
				ready, err = nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsReady(*expected, updated, canonical)
				require.NoError(t, err)
				require.False(t, ready, "old managed IDs cannot prove completion even with a current hash")
				before := fixture.db.GetAllDocuments()
				beforeSPC := fixture.serviceProviderCluster.DeepCopy()
				fixture.refresh(t)
				require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
				require.Equal(t, before, fixture.db.GetAllDocuments())
				fixture.refreshSPC(t)
				require.Equal(t, beforeSPC, fixture.serviceProviderCluster)
			})
		}
	}
}

func TestNodePoolEgressPublicIPsRepairsInvalidReservations(t *testing.T) {
	for _, invalid := range []string{"count", "nil", "duplicate", "case-variant duplicate", "scope", "type"} {
		t.Run(invalid, func(t *testing.T) {
			fixture := newNodePoolEgressFixture(t)
			fixture.reserve(t)
			require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
			fixture.refresh(t)
			expected := fixture.serviceProviderCluster.DeepCopy().Status.ReservedNodePoolEgressPublicIPResourceIDs
			changed := fixture.serviceProviderCluster.DeepCopy()
			switch invalid {
			case "count":
				changed.Status.ReservedNodePoolEgressPublicIPResourceIDs = changed.Status.ReservedNodePoolEgressPublicIPResourceIDs[:8]
			case "nil":
				changed.Status.ReservedNodePoolEgressPublicIPResourceIDs[0] = nil
			case "duplicate":
				changed.Status.ReservedNodePoolEgressPublicIPResourceIDs[0] = changed.Status.ReservedNodePoolEgressPublicIPResourceIDs[1]
			case "case-variant duplicate":
				changed.Status.ReservedNodePoolEgressPublicIPResourceIDs[0] = metadataapi.Must(azcorearm.ParseResourceID(strings.ToUpper(changed.Status.ReservedNodePoolEgressPublicIPResourceIDs[1].String())))
			case "scope":
				changed.Status.ReservedNodePoolEgressPublicIPResourceIDs[0] = metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/other/resourceGroups/other/providers/Microsoft.Network/publicIPAddresses/other"))
			case "type":
				changed.Status.ReservedNodePoolEgressPublicIPResourceIDs[0] = metadataapi.Must(azcorearm.ParseResourceID(testManagedResourceGroupID(t).String() + "/providers/Microsoft.Network/loadBalancers/other"))
			}
			spcCRUD := fixture.syncer.resourcesDBClient.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName)
			_, err := spcCRUD.Replace(fixture.ctx, changed, nil)
			require.NoError(t, err)
			fixture.refreshSPC(t)
			beforeDesires := fixture.db.GetAllDocuments()
			spec, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsDesiredSpec(fixture.cluster, fixture.serviceProviderCluster, fixture.subscription)
			require.NoError(t, err)
			require.NotNil(t, spec)
			reserved, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsReserved(fixture.cluster, fixture.serviceProviderCluster)
			require.NoError(t, err)
			require.False(t, reserved, "malformed reservations must block both readiness consumers")
			require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
			fixture.refreshSPC(t)
			require.Equal(t, expected, fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs)
			require.Equal(t, "unrelated-ca", fixture.serviceProviderCluster.Status.ServingCABundle)
			require.Equal(t, beforeDesires, fixture.db.GetAllDocuments())
			repaired := fixture.serviceProviderCluster.DeepCopy()
			require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
			fixture.refreshSPC(t)
			require.Equal(t, repaired, fixture.serviceProviderCluster, "fresh retry must not rewrite the reservation")
			require.Equal(t, beforeDesires, fixture.db.GetAllDocuments())
		})
	}
}

func TestNodePoolEgressPublicIPsRepairsMalformedReservationBeforePublication(t *testing.T) {
	for _, malformed := range []*azcorearm.ResourceID{nil, {}} {
		fixture := newNodePoolEgressFixture(t)
		fixture.reserve(t)
		expected := fixture.serviceProviderCluster.DeepCopy().Status.ReservedNodePoolEgressPublicIPResourceIDs
		fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs[0] = malformed
		reserved, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsReserved(fixture.cluster, fixture.serviceProviderCluster)
		require.NoError(t, err)
		require.False(t, reserved)
		require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
		require.Empty(t, fixture.db.GetAllDocuments(), "repair must not publish in the same pass")
		fixture.refreshSPC(t)
		require.Equal(t, expected, fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs)
		require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
		desire := fixture.refresh(t)
		expectedSpec, err := nodepoolegresspubliciphelpers.NodePoolEgressPublicIPsDesiredSpec(fixture.cluster, fixture.serviceProviderCluster, fixture.subscription)
		require.NoError(t, err)
		require.NotNil(t, expectedSpec)
		require.Equal(t, metadataapi.Must(azureresourcesapihelpers.DeploymentStackDesireSpecHash(*expectedSpec)), metadataapi.Must(azureresourcesapihelpers.DeploymentStackDesireSpecHash(desire.Spec)), "only expected IDs select Azure resources")
	}
}

func TestNodePoolEgressPublicIPsCanonicalReservation(t *testing.T) {
	for _, scenario := range []string{"round trip", "reordered", "case variant", "nil ID"} {
		t.Run(scenario, func(t *testing.T) {
			fixture := newNodePoolEgressFixture(t)
			fixture.reserve(t)
			require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
			fixture.refresh(t)
			expected := fixture.serviceProviderCluster.DeepCopy().Status.ReservedNodePoolEgressPublicIPResourceIDs
			changed := fixture.serviceProviderCluster.DeepCopy()
			switch scenario {
			case "reordered":
				changed.Status.ReservedNodePoolEgressPublicIPResourceIDs[0], changed.Status.ReservedNodePoolEgressPublicIPResourceIDs[1] = changed.Status.ReservedNodePoolEgressPublicIPResourceIDs[1], changed.Status.ReservedNodePoolEgressPublicIPResourceIDs[0]
			case "case variant":
				changed.Status.ReservedNodePoolEgressPublicIPResourceIDs[0] = metadataapi.Must(azcorearm.ParseResourceID(strings.ToUpper(expected[0].String())))
			case "nil ID":
				changed.Status.ReservedNodePoolEgressPublicIPResourceIDs[0] = nil
			}
			data, err := json.Marshal(changed)
			require.NoError(t, err)
			var roundTrip coreapi.ServiceProviderCluster
			require.NoError(t, json.Unmarshal(data, &roundTrip))
			spcCRUD := fixture.syncer.resourcesDBClient.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName)
			_, err = spcCRUD.Replace(fixture.ctx, &roundTrip, nil)
			require.NoError(t, err)
			fixture.refreshSPC(t)
			cached := fixture.serviceProviderCluster.DeepCopy()
			beforeDesires := fixture.db.GetAllDocuments()
			require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
			require.Equal(t, cached, fixture.serviceProviderCluster, "cached input must not be mutated")
			fixture.refreshSPC(t)
			require.Equal(t, beforeDesires, fixture.db.GetAllDocuments(), "canonicalizing SPC must not write a desire")
			if scenario == "round trip" || scenario == "case variant" {
				require.Equal(t, cached, fixture.serviceProviderCluster, "a canonical persisted reservation must not be rewritten")
			} else {
				require.Equal(t, expected, fixture.serviceProviderCluster.Status.ReservedNodePoolEgressPublicIPResourceIDs)
				require.NotEqual(t, cached.CosmosETag, fixture.serviceProviderCluster.CosmosETag)
			}
			for pass := 0; pass < 2; pass++ {
				beforeSPC := fixture.serviceProviderCluster.DeepCopy()
				require.NoError(t, fixture.syncer.SyncOnce(fixture.ctx, fixture.key))
				fixture.refreshSPC(t)
				require.Equal(t, beforeSPC, fixture.serviceProviderCluster, "subsequent canonical passes must not rewrite SPC")
				require.Equal(t, beforeDesires, fixture.db.GetAllDocuments())
			}
		})
	}
}
