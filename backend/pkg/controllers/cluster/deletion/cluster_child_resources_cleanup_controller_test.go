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
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/azureresourcesapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/kubeapplierapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosclient"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosratelimit"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/kubeappliercosmosstorage"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/mismatch"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/backup"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/azureresourcescosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/kubeappliercosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/fleetlistertesting"
	"github.com/Azure/ARO-HCP/internal/utils"
)

func TestClusterChildResourcesCleanupController_SyncOnce(t *testing.T) {
	managementClusterResourceID := metadataapi.Must(azcorearm.ParseResourceID(
		"/providers/microsoft.redhatopenshift/stamps/1/managementclusters/default"))
	unregisteredManagementClusterResourceID := metadataapi.Must(azcorearm.ParseResourceID(
		"/providers/microsoft.redhatopenshift/stamps/1/managementclusters/unregistered"))

	newTestSPCWithManagementCluster := func(mcResourceID *azcorearm.ResourceID) *coreapi.ServiceProviderCluster {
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
			Status: coreapi.ServiceProviderClusterStatus{
				ManagementClusterResourceID: mcResourceID,
			},
		}
	}
	newTestClusterScopedManagementClusterContent := func(name string) *coreapi.ManagementClusterContent {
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
	newTestClusterController := func(name string) *coreapi.Controller {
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

	newTestReadDesire := func(resourceIDString string) *kubeapplierapi.ReadDesire {
		resourceID := metadataapi.Must(azcorearm.ParseResourceID(resourceIDString))
		return &kubeapplierapi.ReadDesire{
			CosmosMetadata: coreapi.CosmosMetadata{
				ResourceID:   resourceID,
				PartitionKey: strings.ToLower(managementClusterResourceID.String()),
			},
			Spec: kubeapplierapi.ReadDesireSpec{
				ManagementCluster: managementClusterResourceID,
			},
		}
	}
	newTestClusterScopedReadDesire := func(name string) *kubeapplierapi.ReadDesire {
		return newTestReadDesire(kubeapplierapihelpers.ToClusterScopedReadDesireResourceIDString(
			testSubscriptionID, testResourceGroupName, testClusterName, name))
	}
	newTestNodePoolScopedReadDesire := func(nodePoolName, name string) *kubeapplierapi.ReadDesire {
		return newTestReadDesire(kubeapplierapihelpers.ToNodePoolScopedReadDesireResourceIDString(
			testSubscriptionID, testResourceGroupName, testClusterName, nodePoolName, name))
	}
	newTestClusterScopedApplyDesire := func(name string) *kubeapplierapi.ApplyDesire {
		resourceID := metadataapi.Must(azcorearm.ParseResourceID(
			kubeapplierapihelpers.ToClusterScopedApplyDesireResourceIDString(
				testSubscriptionID, testResourceGroupName, testClusterName, name)))
		return &kubeapplierapi.ApplyDesire{
			CosmosMetadata: coreapi.CosmosMetadata{
				ResourceID:   resourceID,
				PartitionKey: strings.ToLower(managementClusterResourceID.String()),
			},
			Spec: kubeapplierapi.ApplyDesireSpec{
				ManagementCluster: managementClusterResourceID,
			},
		}
	}
	newTestBackupApplyDesire := func(name string) *kubeapplierapi.ApplyDesire {
		applyDesire := newTestClusterScopedApplyDesire(name)
		applyDesire.Spec.Type = kubeapplierapi.ApplyDesireTypeServerSideApply
		applyDesire.Spec.TargetItem = kubeapplierapi.ResourceReference{
			Group: "velero.io", Version: "v1", Resource: "schedules",
			Namespace: "velero", Name: name,
		}
		return applyDesire
	}
	assertNoClusterScopedKubeApplierResources := func(
		t *testing.T,
		ctx context.Context,
		kubeApplierDBClients *kubeappliercosmosstoragetesting.MockKubeApplierDBClients,
	) {
		t.Helper()
		client, err := kubeApplierDBClients.For(ctx, managementClusterResourceID)
		require.NoError(t, err)
		require.NotNil(t, client)

		clusterResourceID := metadataapi.Must(azcorearm.ParseResourceID(
			"/subscriptions/" + testSubscriptionID +
				"/resourceGroups/" + testResourceGroupName +
				"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + testClusterName))
		untypedCRUD, err := client.UntypedCRUD(*clusterResourceID)
		require.NoError(t, err)
		iter, err := untypedCRUD.List(ctx, nil)
		require.NoError(t, err)
		for _, resource := range iter.Items(ctx) {
			if resource.ResourceID != nil {
				t.Fatalf("expected no cluster-scoped kube-applier resources, found %q", resource.ResourceID)
			}
		}
		require.NoError(t, iter.GetError())
	}
	assertClusterScopedKubeApplierResourceExists := func(
		t *testing.T,
		ctx context.Context,
		kubeApplierDBClients *kubeappliercosmosstoragetesting.MockKubeApplierDBClients,
		resourceIDString string,
	) {
		t.Helper()
		client, err := kubeApplierDBClients.For(ctx, managementClusterResourceID)
		require.NoError(t, err)
		require.NotNil(t, client)
		resourceID := metadataapi.Must(azcorearm.ParseResourceID(resourceIDString))
		untypedCRUD, err := client.UntypedCRUD(*resourceID.Parent)
		require.NoError(t, err)
		iter, err := untypedCRUD.ListRecursive(ctx, nil)
		require.NoError(t, err)
		for _, resource := range iter.Items(ctx) {
			if resource.ResourceID != nil && strings.EqualFold(resource.ResourceID.String(), resourceIDString) {
				require.NoError(t, iter.GetError())
				return
			}
		}
		require.NoError(t, iter.GetError())
		t.Fatalf("expected kube-applier resource %q to still exist", resourceIDString)
	}

	fixedNow := time.Date(2026, 5, 6, 12, 0, 0, 0, time.UTC)
	readyToDeleteClusterOptsFunc := func(c *coreapi.Cluster) {
		c.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-time.Hour)}
		c.ServiceProviderProperties.ClusterServiceDeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-30 * time.Minute)}
		c.ServiceProviderProperties.ClusterServiceID = nil
	}

	testKey := controllerutils.HCPClusterKey{
		SubscriptionID:    testSubscriptionID,
		ResourceGroupName: testResourceGroupName,
		HCPClusterName:    testClusterName,
	}

	testCases := []struct {
		name               string
		existingCluster    *coreapi.Cluster
		childResources     []any
		kubeApplierDesires []any
		clientError        error
		wantErr            bool
		verifyDB           func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, kubeApplierDBClients *kubeappliercosmosstoragetesting.MockKubeApplierDBClients,
		)
	}{
		{
			name:               "retains service-provider records and desires on client resolution error",
			existingCluster:    newTestCluster(t, readyToDeleteClusterOptsFunc),
			childResources:     []any{newTestSPCWithManagementCluster(managementClusterResourceID)},
			kubeApplierDesires: []any{newTestClusterScopedReadDesire("retained-read"), newTestClusterScopedApplyDesire("retained-apply")},
			clientError:        fmt.Errorf("injected kube-applier initialization failure"),
			wantErr:            true,
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, clients *kubeappliercosmosstoragetesting.MockKubeApplierDBClients) {
				_, err := db.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
				require.NoError(t, err)
				assertClusterScopedKubeApplierResourceExists(t, ctx, clients, newTestClusterScopedReadDesire("retained-read").ResourceID.String())
				assertClusterScopedKubeApplierResourceExists(t, ctx, clients, newTestClusterScopedApplyDesire("retained-apply").ResourceID.String())
			},
		},
		{
			name:            "when no DeletionTimestamp is set performs a no-op",
			existingCluster: newTestCluster(t, nil),
			childResources:  []any{newTestClusterScopedManagementClusterContent("untouched-mcc")},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, _ *kubeappliercosmosstoragetesting.MockKubeApplierDBClients) {
				mccCRUD := db.HCPClusters(testSubscriptionID, testResourceGroupName).ManagementClusterContents(testClusterName)
				_, err := mccCRUD.Get(ctx, "untouched-mcc")
				require.NoError(t, err, "expected child resource to still exist")
			},
		},
		{
			name: "when no ClusterServiceDeletionTimestamp is set performs a no-op",
			existingCluster: newTestCluster(t, func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-time.Hour)}
				c.ServiceProviderProperties.ClusterServiceDeletionTimestamp = nil
				c.ServiceProviderProperties.ClusterServiceID = nil
			}),
			childResources: []any{newTestClusterScopedManagementClusterContent("untouched-mcc")},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, _ *kubeappliercosmosstoragetesting.MockKubeApplierDBClients) {
				mccCRUD := db.HCPClusters(testSubscriptionID, testResourceGroupName).ManagementClusterContents(testClusterName)
				_, err := mccCRUD.Get(ctx, "untouched-mcc")
				require.NoError(t, err, "expected child resource to still exist")
			},
		},
		{
			name: "when ClusterServiceID is set performs a no-op",
			existingCluster: newTestCluster(t, func(c *coreapi.Cluster) {
				c.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-time.Hour)}
				c.ServiceProviderProperties.ClusterServiceDeletionTimestamp = &metav1.Time{Time: fixedNow.Add(-30 * time.Minute)}
			}),
			childResources: []any{newTestClusterScopedManagementClusterContent("untouched-mcc")},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, _ *kubeappliercosmosstoragetesting.MockKubeApplierDBClients) {
				mccCRUD := db.HCPClusters(testSubscriptionID, testResourceGroupName).ManagementClusterContents(testClusterName)
				_, err := mccCRUD.Get(ctx, "untouched-mcc")
				require.NoError(t, err, "expected child resource to still exist")
			},
		},
		{
			name:            "when all conditions met and there are no children performs a no-op",
			existingCluster: newTestCluster(t, readyToDeleteClusterOptsFunc),
		},
		{
			name:            "when there is a child resource it deletes it",
			existingCluster: newTestCluster(t, readyToDeleteClusterOptsFunc),
			childResources:  []any{newTestClusterScopedManagementClusterContent("test-mcc")},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, _ *kubeappliercosmosstoragetesting.MockKubeApplierDBClients) {
				mccCRUD := db.HCPClusters(testSubscriptionID, testResourceGroupName).ManagementClusterContents(testClusterName)
				_, err := mccCRUD.Get(ctx, "test-mcc")
				require.True(t, cosmosstorageutils.IsNotFoundError(err), "expected MCC to be deleted")
			},
		},
		{
			name:            "deletion of cluster controllers is skipped",
			existingCluster: newTestCluster(t, readyToDeleteClusterOptsFunc),
			childResources:  []any{newTestClusterController("test-controller")},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, _ *kubeappliercosmosstoragetesting.MockKubeApplierDBClients) {
				cluster := newTestCluster(t, nil)
				untypedCRUD, err := db.UntypedCRUD(*cluster.ID)
				require.NoError(t, err)
				childIterator, err := untypedCRUD.ListRecursive(ctx, nil)
				require.NoError(t, err)

				var controllerCount int
				for _, child := range childIterator.Items(ctx) {
					if strings.EqualFold(child.ResourceType, coreapi.ClusterControllerResourceType.String()) {
						controllerCount++
					}
				}
				require.NoError(t, childIterator.GetError())
				assert.Equal(t, 1, controllerCount, "expected controller child to remain")
			},
		},
		{
			name:            "when there are controller and non-controller children it deletes only non-controller children",
			existingCluster: newTestCluster(t, readyToDeleteClusterOptsFunc),
			childResources:  []any{newTestClusterScopedManagementClusterContent("test-mcc"), newTestClusterController("test-controller")},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, _ *kubeappliercosmosstoragetesting.MockKubeApplierDBClients) {
				cluster := newTestCluster(t, nil)
				untypedCRUD, err := db.UntypedCRUD(*cluster.ID)
				require.NoError(t, err)
				childIterator, err := untypedCRUD.ListRecursive(ctx, nil)
				require.NoError(t, err)

				var remainingCount int
				var controllerCount int
				for _, child := range childIterator.Items(ctx) {
					remainingCount++
					if strings.EqualFold(child.ResourceType, coreapi.ClusterControllerResourceType.String()) {
						controllerCount++
					}
				}
				require.NoError(t, childIterator.GetError())
				assert.Equal(t, 1, remainingCount, "expected only controller child to remain")
				assert.Equal(t, 1, controllerCount, "expected the remaining child to be a controller")
			},
		},
		{
			name: "when the cluster is not found performs a no-op",
		},
		{
			name:            "when there is a child ServiceProviderCluster it deletes it",
			existingCluster: newTestCluster(t, readyToDeleteClusterOptsFunc),
			childResources:  []any{newTestSPC(t)},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, _ *kubeappliercosmosstoragetesting.MockKubeApplierDBClients) {
				spcCRUD := db.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName)
				_, err := spcCRUD.Get(ctx, coreapi.ServiceProviderClusterResourceName)
				require.True(t, cosmosstorageutils.IsNotFoundError(err), "expected SPC to be deleted")
			},
		},
		{
			name:            "when SPC has kube-applier desires it deletes desires then deletes SPC",
			existingCluster: newTestCluster(t, readyToDeleteClusterOptsFunc),
			childResources: []any{
				newTestSPCWithManagementCluster(managementClusterResourceID),
			},
			kubeApplierDesires: []any{newTestClusterScopedReadDesire("readonly-hostedcluster")},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, kubeApplierDBClients *kubeappliercosmosstoragetesting.MockKubeApplierDBClients) {
				spcCRUD := db.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName)
				_, err := spcCRUD.Get(ctx, coreapi.ServiceProviderClusterResourceName)
				require.True(t, cosmosstorageutils.IsNotFoundError(err), "expected SPC to be deleted")

				assertNoClusterScopedKubeApplierResources(t, ctx, kubeApplierDBClients)
			},
		},
		{
			name:            "when cluster has cluster and nodepool scoped kube-applier resources it deletes only cluster scoped ones",
			existingCluster: newTestCluster(t, readyToDeleteClusterOptsFunc),
			childResources: []any{
				newTestSPCWithManagementCluster(managementClusterResourceID),
			},
			kubeApplierDesires: []any{
				newTestClusterScopedReadDesire("readonly-hostedcluster"),
				newTestClusterScopedApplyDesire("apply-example"),
				newTestNodePoolScopedReadDesire("workers", "readonly-nodepool"),
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, kubeApplierDBClients *kubeappliercosmosstoragetesting.MockKubeApplierDBClients) {
				spcCRUD := db.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName)
				_, err := spcCRUD.Get(ctx, coreapi.ServiceProviderClusterResourceName)
				require.True(t, cosmosstorageutils.IsNotFoundError(err), "expected SPC to be deleted")

				assertNoClusterScopedKubeApplierResources(t, ctx, kubeApplierDBClients)
				assertClusterScopedKubeApplierResourceExists(t, ctx, kubeApplierDBClients,
					kubeapplierapihelpers.ToNodePoolScopedReadDesireResourceIDString(
						testSubscriptionID, testResourceGroupName, testClusterName, "workers", "readonly-nodepool"))
			},
		},
		{
			name:            "when SPC has kube-applier desires but no kube-applier client it deletes SPC best-effort",
			existingCluster: newTestCluster(t, readyToDeleteClusterOptsFunc),
			childResources: []any{
				newTestSPCWithManagementCluster(unregisteredManagementClusterResourceID),
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, kubeApplierDBClients *kubeappliercosmosstoragetesting.MockKubeApplierDBClients) {
				spcCRUD := db.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName)
				_, err := spcCRUD.Get(ctx, coreapi.ServiceProviderClusterResourceName)
				require.True(t, cosmosstorageutils.IsNotFoundError(err), "expected SPC to be deleted")

				missingClient, missingErr := kubeApplierDBClients.For(ctx, unregisteredManagementClusterResourceID)
				require.NoError(t, missingErr)
				require.Nil(t, missingClient)
			},
		},
		{
			name:            "orphaned nodepool-subtree resource is skipped",
			existingCluster: newTestCluster(t, readyToDeleteClusterOptsFunc),
			childResources:  []any{newTestNodePoolController(t, "orphaned-np-controller")},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, _ *kubeappliercosmosstoragetesting.MockKubeApplierDBClients) {
				cluster := newTestCluster(t, nil)
				untypedCRUD, err := db.UntypedCRUD(*cluster.ID)
				require.NoError(t, err)
				childIterator, err := untypedCRUD.ListRecursive(ctx, nil)
				require.NoError(t, err)

				var remainingCount int
				for range childIterator.Items(ctx) {
					remainingCount++
				}
				require.NoError(t, childIterator.GetError())
				assert.Equal(t, 1, remainingCount, "expected orphaned nodepool-subtree resource to remain")
			},
		},
		{
			name:            "orphaned externalauth-subtree resource is skipped",
			existingCluster: newTestCluster(t, readyToDeleteClusterOptsFunc),
			childResources:  []any{newTestExternalAuthController(t, "orphaned-ea-controller")},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, _ *kubeappliercosmosstoragetesting.MockKubeApplierDBClients) {
				cluster := newTestCluster(t, nil)
				untypedCRUD, err := db.UntypedCRUD(*cluster.ID)
				require.NoError(t, err)
				childIterator, err := untypedCRUD.ListRecursive(ctx, nil)
				require.NoError(t, err)

				var remainingCount int
				for range childIterator.Items(ctx) {
					remainingCount++
				}
				require.NoError(t, childIterator.GetError())
				assert.Equal(t, 1, remainingCount, "expected orphaned externalauth-subtree resource to remain")
			},
		},
		{
			name:            "orphaned credential-request-subtree resource is skipped",
			existingCluster: newTestCluster(t, readyToDeleteClusterOptsFunc),
			childResources:  []any{newTestCredentialRequestController(t, "orphaned-cred-controller")},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, _ *kubeappliercosmosstoragetesting.MockKubeApplierDBClients) {
				cluster := newTestCluster(t, nil)
				untypedCRUD, err := db.UntypedCRUD(*cluster.ID)
				require.NoError(t, err)
				childIterator, err := untypedCRUD.ListRecursive(ctx, nil)
				require.NoError(t, err)

				var remainingCount int
				for range childIterator.Items(ctx) {
					remainingCount++
				}
				require.NoError(t, childIterator.GetError())
				assert.Equal(t, 1, remainingCount, "expected orphaned credential-request-subtree resource to remain")
			},
		},
		{
			name:            "orphaned credential-revocation-subtree resource is skipped",
			existingCluster: newTestCluster(t, readyToDeleteClusterOptsFunc),
			childResources:  []any{newTestCredentialRevocationController(t, "orphaned-rev-controller")},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, _ *kubeappliercosmosstoragetesting.MockKubeApplierDBClients) {
				cluster := newTestCluster(t, nil)
				untypedCRUD, err := db.UntypedCRUD(*cluster.ID)
				require.NoError(t, err)
				childIterator, err := untypedCRUD.ListRecursive(ctx, nil)
				require.NoError(t, err)

				var remainingCount int
				for range childIterator.Items(ctx) {
					remainingCount++
				}
				require.NoError(t, childIterator.GetError())
				assert.Equal(t, 1, remainingCount, "expected orphaned credential-revocation-subtree resource to remain")
			},
		},
		{
			name:            "deletable MCC is deleted while orphaned nodepool-subtree resource is skipped",
			existingCluster: newTestCluster(t, readyToDeleteClusterOptsFunc),
			childResources:  []any{newTestClusterScopedManagementClusterContent("test-mcc"), newTestNodePoolController(t, "orphaned-np-controller")},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, _ *kubeappliercosmosstoragetesting.MockKubeApplierDBClients) {
				mccCRUD := db.HCPClusters(testSubscriptionID, testResourceGroupName).ManagementClusterContents(testClusterName)
				_, err := mccCRUD.Get(ctx, "test-mcc")
				require.True(t, cosmosstorageutils.IsNotFoundError(err), "expected MCC to be deleted")

				cluster := newTestCluster(t, nil)
				untypedCRUD, err := db.UntypedCRUD(*cluster.ID)
				require.NoError(t, err)
				childIterator, err := untypedCRUD.ListRecursive(ctx, nil)
				require.NoError(t, err)

				var remainingCount int
				for range childIterator.Items(ctx) {
					remainingCount++
				}
				require.NoError(t, childIterator.GetError())
				assert.Equal(t, 1, remainingCount, "expected only orphaned nodepool-subtree resource to remain")
			},
		},
		{
			name:            "blocks when nodepools still exist",
			existingCluster: newTestCluster(t, readyToDeleteClusterOptsFunc),
			childResources:  []any{newTestNodePool(t), newTestClusterScopedManagementClusterContent("untouched-mcc")},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, _ *kubeappliercosmosstoragetesting.MockKubeApplierDBClients) {
				mccCRUD := db.HCPClusters(testSubscriptionID, testResourceGroupName).ManagementClusterContents(testClusterName)
				_, err := mccCRUD.Get(ctx, "untouched-mcc")
				require.NoError(t, err, "expected child resource to still exist")
			},
		},
		{
			name:            "blocks when external auths still exist",
			existingCluster: newTestCluster(t, readyToDeleteClusterOptsFunc),
			childResources:  []any{newTestExternalAuth(t), newTestClusterScopedManagementClusterContent("untouched-mcc")},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, _ *kubeappliercosmosstoragetesting.MockKubeApplierDBClients) {
				mccCRUD := db.HCPClusters(testSubscriptionID, testResourceGroupName).ManagementClusterContents(testClusterName)
				_, err := mccCRUD.Get(ctx, "untouched-mcc")
				require.NoError(t, err, "expected child resource to still exist")
			},
		},
		{
			name:            "blocks when credential requests still exist",
			existingCluster: newTestCluster(t, readyToDeleteClusterOptsFunc),
			childResources:  []any{newTestCredentialRequest(t, "cred-1"), newTestClusterScopedManagementClusterContent("untouched-mcc")},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, _ *kubeappliercosmosstoragetesting.MockKubeApplierDBClients) {
				mccCRUD := db.HCPClusters(testSubscriptionID, testResourceGroupName).ManagementClusterContents(testClusterName)
				_, err := mccCRUD.Get(ctx, "untouched-mcc")
				require.NoError(t, err, "expected child resource to still exist")
			},
		},
		{
			name:            "blocks when credential revocations still exist",
			existingCluster: newTestCluster(t, readyToDeleteClusterOptsFunc),
			childResources:  []any{newTestCredentialRevocation(t, "revoke-1"), newTestClusterScopedManagementClusterContent("untouched-mcc")},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, _ *kubeappliercosmosstoragetesting.MockKubeApplierDBClients) {
				mccCRUD := db.HCPClusters(testSubscriptionID, testResourceGroupName).ManagementClusterContents(testClusterName)
				_, err := mccCRUD.Get(ctx, "untouched-mcc")
				require.NoError(t, err, "expected child resource to still exist")
			},
		},
		{
			name:            "backup *Desires are skipped by the general sweep",
			existingCluster: newTestCluster(t, readyToDeleteClusterOptsFunc),
			childResources: []any{
				newTestSPCWithManagementCluster(managementClusterResourceID),
			},
			kubeApplierDesires: []any{
				newTestBackupApplyDesire(backup.BackupScheduleDesireNamePrefix + "hourly"),
				newTestClusterScopedReadDesire(backup.BackupScheduleDesireNamePrefix + "hourly"),
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, kubeApplierDBClients *kubeappliercosmosstoragetesting.MockKubeApplierDBClients) {
				client, err := kubeApplierDBClients.For(ctx, managementClusterResourceID)
				require.NoError(t, err)
				require.NotNil(t, client)

				applyDesireCRUD, err := client.ApplyDesiresForCluster(testSubscriptionID, testResourceGroupName, testClusterName)
				require.NoError(t, err)
				applyDesire, err := applyDesireCRUD.Get(ctx, backup.BackupScheduleDesireNamePrefix+"hourly")
				require.NoError(t, err, "backup ApplyDesire should still exist (skipped by general sweep)")
				assert.Equal(t, kubeapplierapi.ApplyDesireTypeServerSideApply, applyDesire.Spec.Type, "backup ApplyDesire should not be converted")

				readDesireCRUD, err := client.ReadDesiresForCluster(testSubscriptionID, testResourceGroupName, testClusterName)
				require.NoError(t, err)
				readDesire, err := readDesireCRUD.Get(ctx, backup.BackupScheduleDesireNamePrefix+"hourly")
				require.NoError(t, err)
				assert.NotEmpty(t, readDesire)

				serviceProviderClusterCRUD := db.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName)
				_, err = serviceProviderClusterCRUD.Get(ctx, coreapi.ServiceProviderClusterResourceName)
				require.NoError(t, err, "serviceProviderCluster should still exist (backup ApplyDesire remains)")
			},
		},
		{
			name:            "untagged recovery *Desires are skipped by the general sweep",
			existingCluster: newTestCluster(t, readyToDeleteClusterOptsFunc),
			childResources: []any{
				newTestSPCWithManagementCluster(managementClusterResourceID),
			},
			kubeApplierDesires: []any{
				newTestClusterScopedApplyDesire(backup.RecoveryDesireName(1)),
				newTestClusterScopedReadDesire(backup.RecoveryDesireName(1)),
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, kubeApplierDBClients *kubeappliercosmosstoragetesting.MockKubeApplierDBClients) {
				assertClusterScopedKubeApplierResourceExists(t, ctx, kubeApplierDBClients, newTestClusterScopedApplyDesire(backup.RecoveryDesireName(1)).ResourceID.String())
				assertClusterScopedKubeApplierResourceExists(t, ctx, kubeApplierDBClients, newTestClusterScopedReadDesire(backup.RecoveryDesireName(1)).ResourceID.String())
				serviceProviderClusters := db.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName)
				_, err := serviceProviderClusters.Get(ctx, coreapi.ServiceProviderClusterResourceName)
				require.NoError(t, err, "retain placement until the recovery owner removes its desires")
			},
		},
		{
			name:            "recovery observer without delivery is retained for owner teardown",
			existingCluster: newTestCluster(t, readyToDeleteClusterOptsFunc),
			childResources: []any{
				newTestSPCWithManagementCluster(managementClusterResourceID),
			},
			kubeApplierDesires: []any{
				newTestClusterScopedReadDesire(backup.RecoveryDesireName(1)),
				newTestClusterScopedReadDesire("unowned-observer"),
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, kubeApplierDBClients *kubeappliercosmosstoragetesting.MockKubeApplierDBClients) {
				assertClusterScopedKubeApplierResourceExists(t, ctx, kubeApplierDBClients, newTestClusterScopedReadDesire(backup.RecoveryDesireName(1)).ResourceID.String())
				client, err := kubeApplierDBClients.For(ctx, managementClusterResourceID)
				require.NoError(t, err)
				readDesires, err := client.ReadDesiresForCluster(testSubscriptionID, testResourceGroupName, testClusterName)
				require.NoError(t, err)
				_, err = readDesires.Get(ctx, "unowned-observer")
				require.True(t, cosmosstorageutils.IsNotFoundError(err), "unowned observers must still be swept")
				serviceProviderClusters := db.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName)
				_, err = serviceProviderClusters.Get(ctx, coreapi.ServiceProviderClusterResourceName)
				require.NoError(t, err, "retain placement until the recovery owner removes its observer")
			},
		},
		{
			name:            "non-backup ApplyDesires are still swept normally",
			existingCluster: newTestCluster(t, readyToDeleteClusterOptsFunc),
			childResources: []any{
				newTestSPCWithManagementCluster(managementClusterResourceID),
			},
			kubeApplierDesires: []any{
				newTestClusterScopedApplyDesire("non-backup-desire"),
				newTestClusterScopedReadDesire("non-backup-desire"),
			},
			verifyDB: func(t *testing.T, ctx context.Context, db *corecosmosstoragetesting.MockResourcesDBClient, kubeApplierDBClients *kubeappliercosmosstoragetesting.MockKubeApplierDBClients) {
				assertNoClusterScopedKubeApplierResources(t, ctx, kubeApplierDBClients)

				serviceProviderCRUD := db.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName)
				_, err := serviceProviderCRUD.Get(ctx, coreapi.ServiceProviderClusterResourceName)
				require.True(t, cosmosstorageutils.IsNotFoundError(err), "SPC should be deleted")
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

			resources := []any{}
			if tc.existingCluster != nil {
				resources = append(resources, tc.existingCluster)
			}
			resources = append(resources, tc.childResources...)
			mockResourcesDBClient, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, resources)
			require.NoError(t, err)

			clustersForLister := []*coreapi.Cluster{}
			if tc.existingCluster != nil {
				clustersForLister = append(clustersForLister, tc.existingCluster)
			}

			mockKubeApplierDBClients := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClients()
			mockKubeApplierClient, err := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClientWithResources(ctx, tc.kubeApplierDesires)
			require.NoError(t, err)
			mockKubeApplierDBClients.Register(managementClusterResourceID, mockKubeApplierClient)

			syncer := &clusterChildResourcesCleanupController{
				clusterLister:          &corelistertesting.SliceClusterLister{Clusters: clustersForLister},
				resourcesDBClient:      mockResourcesDBClient,
				azureResourcesDBClient: azureresourcescosmosstoragetesting.NewMockAzureResourcesDBClient(),
				kubeApplierDBClients:   mockKubeApplierDBClients,
			}

			if tc.clientError != nil {
				credential, err := azcosmos.NewKeyCredential("ZmFrZQ==")
				require.NoError(t, err)
				lister := &fleetlistertesting.SliceManagementClusterLister{ManagementClusters: []*fleetapi.ManagementCluster{{
					CosmosMetadata: coreapi.CosmosMetadata{ResourceID: managementClusterResourceID},
					Status:         fleetapi.ManagementClusterStatus{KubeApplierCosmosContainerName: "container"},
				}}}
				syncer.kubeApplierDBClients = kubeappliercosmosstorage.NewKubeApplierDBClients("https://cosmos.test", "test", cosmosclient.Options{KeyCredential: &credential}, func(string, int32) (*cosmosratelimit.TokenBucket, error) {
					return nil, tc.clientError
				}, lister)
			}

			err = syncer.SyncOnce(ctx, testKey)
			if tc.wantErr {
				assert.Error(t, err)
				if tc.clientError != nil {
					assert.ErrorIs(t, err, tc.clientError)
				}
			} else {
				require.NoError(t, err)
			}

			if tc.verifyDB != nil {
				tc.verifyDB(t, ctx, mockResourcesDBClient, mockKubeApplierDBClients)
			}
		})
	}
}

func TestChildCleanupGateResolutionErrors(t *testing.T) {
	mcID := metadataapi.Must(azcorearm.ParseResourceID("/providers/Microsoft.RedHatOpenShift/stamps/1/managementClusters/default"))
	type testCase struct {
		name               string
		managementClusters []*fleetapi.ManagementCluster
		resolutionError    error
		wantAllowed        bool
	}
	testCases := []testCase{
		{
			name:        "confirmed management-cluster absence",
			wantAllowed: true,
		},
		{
			name: "client-resolution failure",
			managementClusters: []*fleetapi.ManagementCluster{{
				CosmosMetadata: coreapi.CosmosMetadata{ResourceID: mcID},
				Status:         fleetapi.ManagementClusterStatus{KubeApplierCosmosContainerName: "container"},
			}},
			resolutionError: fmt.Errorf("budget resolution failed"),
			wantAllowed:     false,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			ctx := t.Context()
			clusterID := metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster"))
			spc := &coreapi.ServiceProviderCluster{
				CosmosMetadata: coreapi.CosmosMetadata{ResourceID: metadataapi.Must(azcorearm.ParseResourceID(clusterID.String() + "/serviceProviderClusters/default")), PartitionKey: "sub"},
				Status:         coreapi.ServiceProviderClusterStatus{ManagementClusterResourceID: mcID},
			}
			resources := []any{spc}

			db, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, resources)
			require.NoError(t, err)
			lister := &fleetlistertesting.SliceManagementClusterLister{ManagementClusters: testCase.managementClusters}
			credential, err := azcosmos.NewKeyCredential("ZmFrZQ==")
			require.NoError(t, err)
			clients := kubeappliercosmosstorage.NewKubeApplierDBClients("https://cosmos.test", "test", cosmosclient.Options{KeyCredential: &credential}, func(string, int32) (*cosmosratelimit.TokenBucket, error) {
				return nil, testCase.resolutionError
			}, lister)

			syncer := &clusterChildResourcesCleanupController{resourcesDBClient: db, kubeApplierDBClients: clients}
			allowed, err := syncer.extraDeleteGateShouldDeleteServiceProviderCluster(ctx, spc.ResourceID)

			require.ErrorIs(t, err, testCase.resolutionError)
			require.Equal(t, testCase.wantAllowed, allowed)
		})
	}
}

func TestDeploymentStackDesireExplicitCleanup(t *testing.T) {
	for _, orphaned := range []bool{false, true} {
		t.Run(fmt.Sprintf("orphaned=%t", orphaned), func(t *testing.T) {
			ctx := utils.ContextWithLogger(t.Context(), testr.New(t))
			cluster := newTestCluster(t, func(cluster *coreapi.Cluster) {
				cluster.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: time.Now()}
				cluster.ServiceProviderProperties.ClusterServiceDeletionTimestamp = cluster.ServiceProviderProperties.DeletionTimestamp
				cluster.ServiceProviderProperties.ClusterServiceID = nil
			})
			desire := &azureresourcesapi.DeploymentStackDesire{CosmosMetadata: coreapi.CosmosMetadata{
				ResourceID:   metadataapi.Must(azcorearm.ParseResourceID(cluster.ID.String() + "/" + azureresourcesapi.DeploymentStackDesireResourceTypeName + "/role-assignments")),
				PartitionKey: strings.ToLower(testSubscriptionID),
			}}
			azureResourcesDB, err := azureresourcescosmosstoragetesting.NewMockAzureResourcesDBClientWithResources(ctx, []any{desire})
			require.NoError(t, err)

			resources := []any{}
			if !orphaned {
				resources = append(resources, cluster)
			}
			db, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, resources)
			require.NoError(t, err)
			if orphaned {
				controller := mismatch.NewDeleteOrphanedCosmosResourcesController(nil, db, azureResourcesDB, nil, nil, &fleetlistertesting.SliceManagementClusterLister{})
				require.NoError(t, controller.SyncOnce(ctx, testSubscriptionID))
			} else {
				controller := &clusterChildResourcesCleanupController{
					clusterLister:          &corelistertesting.SliceClusterLister{Clusters: []*coreapi.Cluster{cluster}},
					resourcesDBClient:      db,
					azureResourcesDBClient: azureResourcesDB,
				}
				require.NoError(t, controller.SyncOnce(ctx, controllerutils.HCPClusterKey{
					SubscriptionID: testSubscriptionID, ResourceGroupName: testResourceGroupName, HCPClusterName: testClusterName,
				}))
			}
			desires, err := azureResourcesDB.DeploymentStackDesiresForCluster(testSubscriptionID, testResourceGroupName, testClusterName)
			require.NoError(t, err)
			_, err = desires.Get(ctx, "role-assignments")
			require.True(t, cosmosstorageutils.IsNotFoundError(err), "explicit DeploymentStackDesire cleanup hook must remove the desire from the AzureResources container")
		})
	}
}

func TestIsUnderSkippedSubtree(t *testing.T) {
	skipSubtreeTypes := []azcorearm.ResourceType{
		coreapi.NodePoolResourceType,
		coreapi.ExternalAuthResourceType,
		coreapi.SystemAdminCredentialRequestResourceType,
		coreapi.SystemAdminCredentialRevocationResourceType,
	}

	testCases := []struct {
		name       string
		resourceID string
		want       bool
	}{
		{
			name:       "cluster itself is not under a skipped subtree",
			resourceID: "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster",
			want:       false,
		},
		{
			name:       "service provider cluster is not under a skipped subtree",
			resourceID: "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster/serviceProviderClusters/default",
			want:       false,
		},
		{
			name:       "cluster controller is not under a skipped subtree",
			resourceID: "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster/controllers/SomeController",
			want:       false,
		},
		{
			name:       "nodepool is under a skipped subtree",
			resourceID: "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster/nodePools/np1",
			want:       true,
		},
		{
			name:       "service provider nodepool is a descendant of a skipped subtree",
			resourceID: "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster/nodePools/np1/serviceProviderNodePools/default",
			want:       true,
		},
		{
			name:       "nodepool controller is a descendant of a skipped subtree",
			resourceID: "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster/nodePools/np1/controllers/SomeController",
			want:       true,
		},
		{
			name:       "externalauth is under a skipped subtree",
			resourceID: "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster/externalAuths/auth1",
			want:       true,
		},
		{
			name:       "externalauth controller is a descendant of a skipped subtree",
			resourceID: "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster/externalAuths/auth1/controllers/SomeController",
			want:       true,
		},
		{
			name:       "credential request is under a skipped subtree",
			resourceID: "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster/systemAdminCredentialRequests/cred1",
			want:       true,
		},
		{
			name:       "credential request controller is a descendant of a skipped subtree",
			resourceID: "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster/systemAdminCredentialRequests/cred1/hcpOpenShiftControllers/SomeController",
			want:       true,
		},
		{
			name:       "credential revocation is under a skipped subtree",
			resourceID: "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster/systemAdminCredentialRevocations/rev1",
			want:       true,
		},
		{
			name:       "credential revocation controller is a descendant of a skipped subtree",
			resourceID: "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster/systemAdminCredentialRevocations/rev1/hcpOpenShiftControllers/SomeController",
			want:       true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			resourceID := metadataapi.Must(azcorearm.ParseResourceID(tc.resourceID))
			got := hasSkippedResourceTypePrefix(resourceID, skipSubtreeTypes)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestExtraDeleteGateShouldDeleteServiceProviderClusterOIDCFederation(t *testing.T) {
	const (
		subscriptionID    = "00000000-0000-0000-0000-000000000000"
		resourceGroupName = "test-rg"
		clusterName       = "test-cluster"
	)

	serviceProviderClusterResourceID := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/" + subscriptionID +
			"/resourceGroups/" + resourceGroupName +
			"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + clusterName +
			"/" + coreapi.ServiceProviderClusterResourceTypeName +
			"/" + coreapi.ServiceProviderClusterResourceName,
	))
	identityA := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/" + subscriptionID +
			"/resourceGroups/" + resourceGroupName +
			"/providers/Microsoft.ManagedIdentity/userAssignedIdentities/identity-a"))
	identityB := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/" + subscriptionID +
			"/resourceGroups/" + resourceGroupName +
			"/providers/Microsoft.ManagedIdentity/userAssignedIdentities/identity-b"))
	federatedIdentityCredentialA := metadataapi.Must(azcorearm.ParseResourceID(
		identityA.String() + "/federatedIdentityCredentials/fic-a"))
	federatedIdentityCredentialB := metadataapi.Must(azcorearm.ParseResourceID(
		identityB.String() + "/federatedIdentityCredentials/fic-b"))

	keyA := strings.ToLower(identityA.String())
	keyB := strings.ToLower(identityB.String())

	testCases := []struct {
		name               string
		federation         map[coreapi.DataplaneOIDCFederationAssignmentKey]*coreapi.DataplaneOIDCFederationAssignmentStatus
		expectShouldDelete bool
	}{
		{
			name: "azure resources remaining blocks deletion",
			federation: map[coreapi.DataplaneOIDCFederationAssignmentKey]*coreapi.DataplaneOIDCFederationAssignmentStatus{
				{IdentityResourceID: keyA, OperatorName: "azure-disk-csi-driver-operator"}: {
					AzureResources: []*azcorearm.ResourceID{federatedIdentityCredentialA},
				},
			},
			expectShouldDelete: false,
		},
		{
			name: "pending azure resources remaining blocks deletion",
			federation: map[coreapi.DataplaneOIDCFederationAssignmentKey]*coreapi.DataplaneOIDCFederationAssignmentStatus{
				{IdentityResourceID: keyA, OperatorName: "azure-disk-csi-driver-operator"}: {
					PendingAzureResources: []*azcorearm.ResourceID{federatedIdentityCredentialA},
				},
			},
			expectShouldDelete: false,
		},
		{
			name: "remaining resources on one identity blocks deletion",
			federation: map[coreapi.DataplaneOIDCFederationAssignmentKey]*coreapi.DataplaneOIDCFederationAssignmentStatus{
				{IdentityResourceID: keyB, OperatorName: "azure-disk-csi-driver-operator"}: {
					AzureResources: []*azcorearm.ResourceID{federatedIdentityCredentialB},
				},
			},
			expectShouldDelete: false,
		},
		{
			name: "empty resource slices allow deletion",
			federation: map[coreapi.DataplaneOIDCFederationAssignmentKey]*coreapi.DataplaneOIDCFederationAssignmentStatus{
				{IdentityResourceID: keyA, OperatorName: "azure-disk-csi-driver-operator"}: {
					AzureResources:        []*azcorearm.ResourceID{},
					PendingAzureResources: []*azcorearm.ResourceID{},
				},
			},
			expectShouldDelete: true,
		},
		{
			name:               "deconfigured identities with no remaining resources allow deletion",
			federation:         map[coreapi.DataplaneOIDCFederationAssignmentKey]*coreapi.DataplaneOIDCFederationAssignmentStatus{},
			expectShouldDelete: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

			serviceProviderCluster := &coreapi.ServiceProviderCluster{
				CosmosMetadata: coreapi.CosmosMetadata{
					ResourceID:   serviceProviderClusterResourceID,
					PartitionKey: strings.ToLower(serviceProviderClusterResourceID.SubscriptionID),
				},
			}
			serviceProviderCluster.Status.ManagedIdentitiesWithDataPlaneWorkloadsOIDCFederation = tc.federation

			mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{serviceProviderCluster})
			require.NoError(t, err)

			controller := &clusterChildResourcesCleanupController{
				resourcesDBClient: mockResourcesDB,
			}

			shouldDelete, err := controller.extraDeleteGateShouldDeleteServiceProviderCluster(ctx, serviceProviderClusterResourceID)
			require.NoError(t, err)
			assert.Equal(t, tc.expectShouldDelete, shouldDelete)
		})
	}
}
