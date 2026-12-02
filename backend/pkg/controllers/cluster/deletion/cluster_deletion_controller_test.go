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

package deletion

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clocktesting "k8s.io/utils/clock/testing"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/azureresourcesapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/azureresourcesapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/billingcosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/azureresourcescosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/billingcosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
	"github.com/Azure/ARO-HCP/internal/utils"
)

func TestClusterDeletionController_SyncOnce(t *testing.T) {
	fixedClockTime := time.Now().UTC().Truncate(time.Second)

	testKey := controllerutils.HCPClusterKey{
		SubscriptionID:    testSubscriptionID,
		ResourceGroupName: testResourceGroupName,
		HCPClusterName:    testClusterName,
	}

	readyForDeletionCluster := func(t *testing.T) *coreapi.Cluster {
		return newTestCluster(t, func(c *coreapi.Cluster) {
			c.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: fixedClockTime.Add(-time.Hour)}
			c.ServiceProviderProperties.ClusterServiceDeletionTimestamp = &metav1.Time{Time: fixedClockTime.Add(-30 * time.Minute)}
			c.ServiceProviderProperties.ClusterServiceID = nil
		})
	}

	verifyClusterStillExists := func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
		t.Helper()
		_, err := db.HCPClusters(testSubscriptionID, testResourceGroupName).Get(ctx, testClusterName)
		require.NoError(t, err, "expected cluster to still exist in Cosmos")
	}

	verifyClusterDeleted := func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient) {
		t.Helper()
		_, err := db.HCPClusters(testSubscriptionID, testResourceGroupName).Get(ctx, testClusterName)
		assert.True(t, cosmosstorageutils.IsNotFoundError(err), "expected cluster to be deleted from Cosmos")
	}

	testCases := []struct {
		name            string
		existingCluster *coreapi.Cluster
		extraResources  []any
		wantErr         bool
		verifyDB        func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient)
	}{
		{
			name:            "all preconditions met, no children -- cluster is deleted",
			existingCluster: readyForDeletionCluster(t),
			verifyDB:        verifyClusterDeleted,
		},
		{
			name:            "no DeletionTimestamp -- no-op",
			existingCluster: newTestCluster(t, nil),
			verifyDB:        verifyClusterStillExists,
		},
		{
			name: "DeletionTimestamp set but ClusterServiceDeletionTimestamp not -- no-op",
			existingCluster: newTestCluster(t, func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: fixedClockTime.Add(-time.Hour)}
			}),
			verifyDB: verifyClusterStillExists,
		},
		{
			name: "ClusterServiceID still set -- no-op",
			existingCluster: newTestCluster(t, func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: fixedClockTime.Add(-time.Hour)}
				c.ServiceProviderProperties.ClusterServiceDeletionTimestamp = &metav1.Time{Time: fixedClockTime.Add(-30 * time.Minute)}
			}),
			verifyDB: verifyClusterStillExists,
		},
		{
			name:            "cluster still has nodepools -- blocks",
			existingCluster: readyForDeletionCluster(t),
			extraResources:  []any{newTestNodePool(t)},
			verifyDB:        verifyClusterStillExists,
		},
		{
			name:            "cluster still has external auths -- blocks",
			existingCluster: readyForDeletionCluster(t),
			extraResources:  []any{newTestExternalAuth(t)},
			verifyDB:        verifyClusterStillExists,
		},
		{
			name:            "SPC still present as child -- blocks",
			existingCluster: readyForDeletionCluster(t),
			extraResources:  []any{newTestSPC(t)},
			verifyDB:        verifyClusterStillExists,
		},
		{
			name:            "cluster still has credential requests -- blocks",
			existingCluster: readyForDeletionCluster(t),
			extraResources:  []any{newTestCredentialRequest(t, "cred-1")},
			verifyDB:        verifyClusterStillExists,
		},
		{
			name:            "cluster still has credential revocations -- blocks",
			existingCluster: readyForDeletionCluster(t),
			extraResources:  []any{newTestCredentialRevocation(t, "revoke-1")},
			verifyDB:        verifyClusterStillExists,
		},
		{
			name:            "non-controller child resource still exists -- blocks",
			existingCluster: readyForDeletionCluster(t),
			extraResources:  []any{newTestClusterScopedManagementClusterContent(t, "test-mcc")},
			verifyDB:        verifyClusterStillExists,
		},
		{
			name:            "only cluster controller children remain -- deletes cluster",
			existingCluster: readyForDeletionCluster(t),
			extraResources:  []any{newTestClusterController(t, "test-controller")},
			verifyDB:        verifyClusterDeleted,
		},
		{
			name:            "orphaned nodepool controller docs do not block deletion",
			existingCluster: readyForDeletionCluster(t),
			extraResources:  []any{newTestNodePoolController(t, "orphaned-np-controller")},
			verifyDB:        verifyClusterDeleted,
		},
		{
			name:            "orphaned externalauth controller docs do not block deletion",
			existingCluster: readyForDeletionCluster(t),
			extraResources:  []any{newTestExternalAuthController(t, "orphaned-ea-controller")},
			verifyDB:        verifyClusterDeleted,
		},
		{
			name:            "orphaned credential request controller docs do not block deletion",
			existingCluster: readyForDeletionCluster(t),
			extraResources:  []any{newTestCredentialRequestController(t, "orphaned-cred-controller")},
			verifyDB:        verifyClusterDeleted,
		},
		{
			name:            "orphaned credential revocation controller docs do not block deletion",
			existingCluster: readyForDeletionCluster(t),
			extraResources:  []any{newTestCredentialRevocationController(t, "orphaned-rev-controller")},
			verifyDB:        verifyClusterDeleted,
		},
		{
			name: "cluster not found -- no-op",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

			resources := []any{}
			if tc.existingCluster != nil {
				resources = append(resources, tc.existingCluster)
			}
			resources = append(resources, tc.extraResources...)

			mockResourcesDBClient, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, resources)
			require.NoError(t, err)

			mockBillingDBClient := billingcosmosstoragetesting.NewMockBillingDBClient()

			clustersForLister := []*coreapi.Cluster{}
			if tc.existingCluster != nil {
				clustersForLister = append(clustersForLister, tc.existingCluster)
			}

			spcForLister := []*coreapi.ServiceProviderCluster{}
			for _, r := range tc.extraResources {
				if spc, ok := r.(*coreapi.ServiceProviderCluster); ok {
					spcForLister = append(spcForLister, spc)
				}
			}

			syncer := &clusterDeletionController{
				clusterLister:                &corelistertesting.SliceClusterLister{Clusters: clustersForLister},
				serviceProviderClusterLister: &corelistertesting.SliceServiceProviderClusterLister{ServiceProviderClusters: spcForLister},
				resourcesDBClient:            mockResourcesDBClient,
				azureResourcesDBClient:       azureresourcescosmosstoragetesting.NewMockAzureResourcesDBClient(),
				billingDBClient:              mockBillingDBClient,
				passiveClock:                 clocktesting.NewFakePassiveClock(fixedClockTime),
			}

			err = syncer.SyncOnce(ctx, testKey)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			if tc.verifyDB != nil {
				tc.verifyDB(t, ctx, mockResourcesDBClient)
			}
		})
	}
}

func TestClusterDeletionHandsBillingIdentityToOperation(t *testing.T) {
	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	now := time.Now().UTC()
	cluster := newTestCluster(t, func(c *coreapi.Cluster) {
		c.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: now.Add(-time.Hour)}
		c.ServiceProviderProperties.ClusterServiceDeletionTimestamp = &metav1.Time{Time: now.Add(-time.Minute)}
		c.ServiceProviderProperties.ClusterServiceID = nil
		c.ServiceProviderProperties.ActiveOperationID = "delete-operation"
		c.ServiceProviderProperties.BillingDocumentCosmosID = "billing-incarnation"
	})
	op := &coreapi.Operation{
		OperationID: metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/" + testSubscriptionID + "/providers/Microsoft.RedHatOpenShift/locations/westus3/hcpOperationStatuses/delete-operation")),
		ExternalID:  cluster.ID, Request: cosmosstorageutils.OperationRequestDelete,
		Status: coreapi.ProvisioningStateDeleting, StartTime: now.Add(-time.Hour),
	}
	op.SetPartitionKey(testSubscriptionID)
	op.SetResourceID(op.ComputeLogicalResourceID())
	resources, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, op})
	require.NoError(t, err)
	billing := billingcosmosstoragetesting.NewMockBillingDBClient()
	doc := billingcosmosstorage.NewBillingDocument("billing-incarnation", cluster.ID)
	doc.CreationTime = now.Add(-2 * time.Hour)
	require.NoError(t, billing.BillingDocs(testSubscriptionID).Create(ctx, doc))
	controller := &clusterDeletionController{
		clusterLister:                &corelistertesting.SliceClusterLister{Clusters: []*coreapi.Cluster{cluster}},
		serviceProviderClusterLister: &corelistertesting.SliceServiceProviderClusterLister{},
		resourcesDBClient:            resources, billingDBClient: billing,
		azureResourcesDBClient: azureresourcescosmosstoragetesting.NewMockAzureResourcesDBClient(),
		passiveClock:           clocktesting.NewFakePassiveClock(now),
	}
	require.NoError(t, controller.SyncOnce(ctx, controllerutils.HCPClusterKey{SubscriptionID: testSubscriptionID, ResourceGroupName: testResourceGroupName, HCPClusterName: testClusterName}))
	_, err = resources.HCPClusters(testSubscriptionID, testResourceGroupName).Get(ctx, testClusterName)
	require.True(t, cosmosstorageutils.IsNotFoundError(err))
	persisted, err := resources.Operations(testSubscriptionID).Get(ctx, "delete-operation")
	require.NoError(t, err)
	require.Equal(t, "billing-incarnation", persisted.ClusterDeletionBillingDocumentID)
	require.Equal(t, coreapi.ProvisioningStateDeleting, persisted.Status)
	unchanged, err := billing.BillingDocs(testSubscriptionID).GetByID(ctx, doc.ID)
	require.NoError(t, err)
	require.Nil(t, unchanged.DeletionTime, "operation completion must select the hosting cutoff")
}

func TestClusterDeletionController_NeedsWork(t *testing.T) {
	fixedClockTime := time.Now().UTC().Truncate(time.Second)

	testCases := []struct {
		name    string
		cluster *coreapi.Cluster
		want    bool
	}{
		{
			name:    "no DeletionTimestamp",
			cluster: newTestCluster(t, nil),
			want:    false,
		},
		{
			name: "DeletionTimestamp set but no ClusterServiceDeletionTimestamp",
			cluster: newTestCluster(t, func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: fixedClockTime}
			}),
			want: false,
		},
		{
			name: "both timestamps set but ClusterServiceID not nil",
			cluster: newTestCluster(t, func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: fixedClockTime}
				c.ServiceProviderProperties.ClusterServiceDeletionTimestamp = &metav1.Time{Time: fixedClockTime}
			}),
			want: false,
		},
		{
			name: "all conditions met",
			cluster: newTestCluster(t, func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: fixedClockTime}
				c.ServiceProviderProperties.ClusterServiceDeletionTimestamp = &metav1.Time{Time: fixedClockTime}
				c.ServiceProviderProperties.ClusterServiceID = nil
			}),
			want: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			controller := &clusterDeletionController{}
			assert.Equal(t, tc.want, controller.NeedsWork(tc.cluster))
		})
	}
}

func newTestNodePool(t *testing.T) *coreapi.NodePool {
	t.Helper()
	resourceID := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/" + testSubscriptionID +
			"/resourceGroups/" + testResourceGroupName +
			"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + testClusterName +
			"/nodePools/test-nodepool"))
	return &coreapi.NodePool{
		TrackedResource: coreapi.TrackedResource{
			Resource: coreapi.Resource{
				ID:   resourceID,
				Name: "test-nodepool",
				Type: coreapi.NodePoolResourceType.String(),
			},
			Location: "eastus",
		},
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   resourceID,
			PartitionKey: strings.ToLower(resourceID.SubscriptionID),
		},
		Properties: coreapi.NodePoolProperties{
			Platform: coreapi.NodePoolPlatformProfile{
				OSDisk: coreapi.OSDiskProfile{
					DiskStorageAccountType: metadataapi.DiskStorageAccountTypePremium_LRS,
					DiskType:               metadataapi.OsDiskTypeManaged,
				},
			},
		},
	}
}

func newTestExternalAuth(t *testing.T) *coreapi.ExternalAuth {
	t.Helper()
	resourceID := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/" + testSubscriptionID +
			"/resourceGroups/" + testResourceGroupName +
			"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + testClusterName +
			"/externalAuths/test-auth"))
	return &coreapi.ExternalAuth{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   resourceID,
			PartitionKey: strings.ToLower(resourceID.SubscriptionID),
		},
		ProxyResource: coreapi.ProxyResource{
			Resource: coreapi.Resource{
				ID:   resourceID,
				Name: "test-auth",
				Type: coreapi.ExternalAuthResourceType.String(),
			},
		},
	}
}

func newTestSPC(t *testing.T) *coreapi.ServiceProviderCluster {
	t.Helper()
	spcResourceID := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/" + testSubscriptionID +
			"/resourceGroups/" + testResourceGroupName +
			"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + testClusterName +
			"/serviceProviderClusters/default"))
	return &coreapi.ServiceProviderCluster{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   spcResourceID,
			PartitionKey: strings.ToLower(spcResourceID.SubscriptionID),
		},
	}
}

func newTestClusterScopedManagementClusterContent(t *testing.T, name string) *coreapi.ManagementClusterContent {
	t.Helper()
	resourceID := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/" + testSubscriptionID +
			"/resourceGroups/" + testResourceGroupName +
			"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + testClusterName +
			"/managementClusterContents/" + name))
	return &coreapi.ManagementClusterContent{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   resourceID,
			PartitionKey: strings.ToLower(resourceID.SubscriptionID),
		},
	}
}

func newTestClusterController(t *testing.T, name string) *coreapi.Controller {
	t.Helper()
	resourceID := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/" + testSubscriptionID +
			"/resourceGroups/" + testResourceGroupName +
			"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + testClusterName +
			"/hcpOpenShiftControllers/" + name))
	return &coreapi.Controller{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   resourceID,
			PartitionKey: strings.ToLower(resourceID.SubscriptionID),
		},
		ExternalID: metadataapi.Must(azcorearm.ParseResourceID(
			"/subscriptions/" + testSubscriptionID +
				"/resourceGroups/" + testResourceGroupName +
				"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + testClusterName)),
		Status: coreapi.ControllerStatus{
			Conditions: []metav1.Condition{},
		},
	}
}

func newTestNodePoolController(t *testing.T, name string) *coreapi.Controller {
	t.Helper()
	resourceID := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/" + testSubscriptionID +
			"/resourceGroups/" + testResourceGroupName +
			"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + testClusterName +
			"/nodePools/test-nodepool" +
			"/hcpOpenShiftControllers/" + name))
	return &coreapi.Controller{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   resourceID,
			PartitionKey: strings.ToLower(resourceID.SubscriptionID),
		},
		Status: coreapi.ControllerStatus{
			Conditions: []metav1.Condition{},
		},
	}
}

func newTestExternalAuthController(t *testing.T, name string) *coreapi.Controller {
	t.Helper()
	resourceID := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/" + testSubscriptionID +
			"/resourceGroups/" + testResourceGroupName +
			"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + testClusterName +
			"/externalAuths/test-auth" +
			"/hcpOpenShiftControllers/" + name))
	return &coreapi.Controller{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   resourceID,
			PartitionKey: strings.ToLower(resourceID.SubscriptionID),
		},
		Status: coreapi.ControllerStatus{
			Conditions: []metav1.Condition{},
		},
	}
}

func newTestCredentialRequestController(t *testing.T, name string) *coreapi.Controller {
	t.Helper()
	resourceID := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/" + testSubscriptionID +
			"/resourceGroups/" + testResourceGroupName +
			"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + testClusterName +
			"/systemAdminCredentialRequests/test-cred" +
			"/hcpOpenShiftControllers/" + name))
	return &coreapi.Controller{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   resourceID,
			PartitionKey: strings.ToLower(resourceID.SubscriptionID),
		},
		Status: coreapi.ControllerStatus{
			Conditions: []metav1.Condition{},
		},
	}
}

func newTestCredentialRevocationController(t *testing.T, name string) *coreapi.Controller {
	t.Helper()
	resourceID := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/" + testSubscriptionID +
			"/resourceGroups/" + testResourceGroupName +
			"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + testClusterName +
			"/systemAdminCredentialRevocations/test-revoke" +
			"/hcpOpenShiftControllers/" + name))
	return &coreapi.Controller{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   resourceID,
			PartitionKey: strings.ToLower(resourceID.SubscriptionID),
		},
		Status: coreapi.ControllerStatus{
			Conditions: []metav1.Condition{},
		},
	}
}

func TestDeletePreconditionCosmosChildAzureResourcesDeleted(t *testing.T) {
	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

	key := controllerutils.HCPClusterKey{
		SubscriptionID:    testSubscriptionID,
		ResourceGroupName: testResourceGroupName,
		HCPClusterName:    testClusterName,
	}

	cluster := newTestCluster(t, nil)
	resourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster})
	require.NoError(t, err)

	// An arbitrary desire name: the precondition gates on any document in the container,
	// not on a specific well-known desire.
	const someDesireName = "some-deployment-stack-desire"

	clusterScopedDesire := func(t *testing.T) *azureresourcesapi.DeploymentStackDesire {
		t.Helper()
		desireID := metadataapi.Must(azureresourcesapihelpers.ToClusterScopedDeploymentStackDesireResourceID(
			testSubscriptionID, testResourceGroupName, testClusterName, someDesireName))
		return &azureresourcesapi.DeploymentStackDesire{
			CosmosMetadata: coreapi.CosmosMetadata{
				ResourceID:   desireID,
				PartitionKey: strings.ToLower(testSubscriptionID),
			},
		}
	}

	t.Run("no documents in container, precondition met", func(t *testing.T) {
		c := &clusterDeletionController{
			resourcesDBClient:      resourcesDB,
			azureResourcesDBClient: azureresourcescosmosstoragetesting.NewMockAzureResourcesDBClient(),
		}
		met, err := c.deletePreconditionCosmosChildAzureResourcesDeleted(ctx, key)
		require.NoError(t, err)
		assert.True(t, met, "expected precondition to be met when the container holds no documents")
	})

	t.Run("cluster-scoped DeploymentStackDesire present, precondition not met", func(t *testing.T) {
		azureDB, err := azureresourcescosmosstoragetesting.NewMockAzureResourcesDBClientWithResources(ctx, []any{clusterScopedDesire(t)})
		require.NoError(t, err)
		c := &clusterDeletionController{
			resourcesDBClient:      resourcesDB,
			azureResourcesDBClient: azureDB,
		}
		met, err := c.deletePreconditionCosmosChildAzureResourcesDeleted(ctx, key)
		require.NoError(t, err)
		assert.False(t, met, "expected precondition to block while a cluster-scoped DeploymentStackDesire remains")
	})
}
