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

package namespacedeletion

import (
	"context"
	"strings"
	"testing"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/kubeapplierapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/clusterresources"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/kubeappliercosmosstoragetesting"
	corelistertesting "github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
	fleetlistertesting "github.com/Azure/ARO-HCP/internal/database/listertesting/fleetlistertesting"
	kubeapplierlistertesting "github.com/Azure/ARO-HCP/internal/database/listertesting/kubeapplierlistertesting"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	testSubscriptionID    = "00000000-0000-0000-0000-000000000000"
	testResourceGroupName = "test-rg"
	testClusterName       = "test-cluster"
)

var testManagementClusterResourceID = metadataapi.Must(azcorearm.ParseResourceID(
	"/providers/microsoft.redhatopenshift/stamps/1/managementclusters/default",
))

func testKey() controllerutils.HCPClusterKey {
	return controllerutils.HCPClusterKey{
		SubscriptionID:    testSubscriptionID,
		ResourceGroupName: testResourceGroupName,
		HCPClusterName:    testClusterName,
	}
}

type namespaceDeletionFixture struct {
	hcController *hostedClusterNamespaceDeletionController
	cpController *controlPlaneNamespaceDeletionController
	clusterCRUD  cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire]
}

func newNamespaceDeletionFixture(
	t *testing.T,
	ctx context.Context,
	applyDesires []*kubeapplierapi.ApplyDesire,
) *namespaceDeletionFixture {
	t.Helper()

	mockKubeApplierClient := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClient()
	mockClients := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClients()
	mockClients.Register(testManagementClusterResourceID, mockKubeApplierClient)

	clusterCRUD, err := mockKubeApplierClient.ApplyDesiresForCluster(testSubscriptionID, testResourceGroupName, testClusterName)
	require.NoError(t, err)
	for _, desire := range applyDesires {
		_, err := clusterCRUD.Create(ctx, desire, nil)
		require.NoError(t, err)
	}

	mcLister := &fleetlistertesting.SliceManagementClusterLister{
		ManagementClusters: []*fleetapi.ManagementCluster{
			{CosmosMetadata: coreapi.CosmosMetadata{ResourceID: testManagementClusterResourceID}},
		},
	}
	applyLister := &kubeapplierlistertesting.DBApplyDesireLister{Clients: mockClients, Lister: mcLister}

	deletionTS := metav1.Now()
	clusterResourceID := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/" + testSubscriptionID +
			"/resourceGroups/" + testResourceGroupName +
			"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + testClusterName,
	))
	cluster := &coreapi.Cluster{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   clusterResourceID,
			PartitionKey: strings.ToLower(clusterResourceID.SubscriptionID),
		},
		TrackedResource: coreapi.TrackedResource{
			Resource: coreapi.Resource{
				ID:   clusterResourceID,
				Name: testClusterName,
				Type: clusterResourceID.ResourceType.String(),
			},
		},
		ServiceProviderProperties: coreapi.ClusterServiceProviderProperties{
			DeletionTimestamp: &deletionTS,
		},
	}
	spcResourceID := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/" + testSubscriptionID +
			"/resourceGroups/" + testResourceGroupName +
			"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + testClusterName +
			"/serviceProviderClusters/" + coreapi.ServiceProviderClusterResourceName,
	))
	spc := &coreapi.ServiceProviderCluster{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   spcResourceID,
			PartitionKey: strings.ToLower(spcResourceID.SubscriptionID),
		},
		Status: coreapi.ServiceProviderClusterStatus{
			ManagementClusterResourceID: testManagementClusterResourceID,
		},
	}
	clusterLister := &corelistertesting.SliceClusterLister{Clusters: []*coreapi.Cluster{cluster}}
	spcLister := &corelistertesting.SliceServiceProviderClusterLister{ServiceProviderClusters: []*coreapi.ServiceProviderCluster{spc}}

	deps := namespaceDeletionSyncDeps{
		clusterLister:                clusterLister,
		serviceProviderClusterLister: spcLister,
		kubeApplierDBClients:         mockClients,
		applyDesireLister:            applyLister,
	}

	return &namespaceDeletionFixture{
		hcController: &hostedClusterNamespaceDeletionController{namespaceDeletionSyncDeps: deps},
		cpController: &controlPlaneNamespaceDeletionController{namespaceDeletionSyncDeps: deps},
		clusterCRUD:  clusterCRUD,
	}
}

func newOwnedClusterDesire(name string) *kubeapplierapi.ApplyDesire {
	resourceIDStr := kubeapplierapihelpers.ToClusterScopedApplyDesireResourceIDString(
		testSubscriptionID, testResourceGroupName, testClusterName, name,
	)
	return &kubeapplierapi.ApplyDesire{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   metadataapi.Must(azcorearm.ParseResourceID(resourceIDStr)),
			PartitionKey: strings.ToLower(testManagementClusterResourceID.String()),
		},
		Spec: kubeapplierapi.ApplyDesireSpec{
			Type:              kubeapplierapi.ApplyDesireTypeServerSideApply,
			ManagementCluster: testManagementClusterResourceID,
		},
		Tags: map[string]string{kubeapplierapi.TagControllerName: clusterresources.ClusterResourcesControllerName},
	}
}

func TestNamespaceDeletionWaitsForHostedClusterApplyDesire(t *testing.T) {
	t.Parallel()
	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

	fixture := newNamespaceDeletionFixture(t, ctx, []*kubeapplierapi.ApplyDesire{
		newOwnedClusterDesire(clusterresources.DesireNameHostedCluster),
		newOwnedClusterDesire(clusterresources.DesireNameHostedClusterNamespace),
	})

	err := fixture.hcController.SyncOnce(ctx, testKey())
	require.NoError(t, err)

	ns, err := fixture.clusterCRUD.Get(ctx, clusterresources.DesireNameHostedClusterNamespace)
	require.NoError(t, err)
	assert.Equal(t, kubeapplierapi.ApplyDesireTypeServerSideApply, ns.Spec.Type)
}

func TestNamespaceDeletionControllersRunIndependentlyAfterGate(t *testing.T) {
	t.Parallel()

	t.Run("both namespaces stay server-side apply while the HostedCluster desire exists", func(t *testing.T) {
		t.Parallel()
		ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

		fixture := newNamespaceDeletionFixture(t, ctx, []*kubeapplierapi.ApplyDesire{
			newOwnedClusterDesire(clusterresources.DesireNameHostedCluster),
			newOwnedClusterDesire(clusterresources.DesireNameHostedClusterNamespace),
			newOwnedClusterDesire(clusterresources.DesireNameControlPlaneNamespace),
		})

		require.NoError(t, fixture.hcController.SyncOnce(ctx, testKey()))
		require.NoError(t, fixture.cpController.SyncOnce(ctx, testKey()))

		for _, name := range []string{clusterresources.DesireNameHostedClusterNamespace, clusterresources.DesireNameControlPlaneNamespace} {
			ns, err := fixture.clusterCRUD.Get(ctx, name)
			require.NoError(t, err)
			assert.Equal(t, kubeapplierapi.ApplyDesireTypeServerSideApply, ns.Spec.Type)
		}
	})

	t.Run("flip to Delete clears the server-side apply payload", func(t *testing.T) {
		t.Parallel()
		ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

		hostedClusterNamespace := newOwnedClusterDesire(clusterresources.DesireNameHostedClusterNamespace)
		hostedClusterNamespace.Spec.ServerSideApply = &kubeapplierapi.ServerSideApplyConfig{}
		controlPlaneNamespace := newOwnedClusterDesire(clusterresources.DesireNameControlPlaneNamespace)
		controlPlaneNamespace.Spec.ServerSideApply = &kubeapplierapi.ServerSideApplyConfig{}

		fixture := newNamespaceDeletionFixture(t, ctx, []*kubeapplierapi.ApplyDesire{
			hostedClusterNamespace,
			controlPlaneNamespace,
		})

		require.NoError(t, fixture.hcController.SyncOnce(ctx, testKey()))
		require.NoError(t, fixture.cpController.SyncOnce(ctx, testKey()))

		for _, name := range []string{clusterresources.DesireNameHostedClusterNamespace, clusterresources.DesireNameControlPlaneNamespace} {
			ns, err := fixture.clusterCRUD.Get(ctx, name)
			require.NoError(t, err)
			assert.Equal(t, kubeapplierapi.ApplyDesireTypeDelete, ns.Spec.Type)
			assert.Nil(t, ns.Spec.ServerSideApply)
		}
	})

	t.Run("second pass purges the namespace document after SuccessfullyDeleted", func(t *testing.T) {
		t.Parallel()
		ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

		fixture := newNamespaceDeletionFixture(t, ctx, []*kubeapplierapi.ApplyDesire{
			newOwnedClusterDesire(clusterresources.DesireNameHostedClusterNamespace),
		})

		require.NoError(t, fixture.hcController.SyncOnce(ctx, testKey()))
		ns, err := fixture.clusterCRUD.Get(ctx, clusterresources.DesireNameHostedClusterNamespace)
		require.NoError(t, err)

		ns.Status.Conditions = []metav1.Condition{{
			Type:   kubeapplierapi.ConditionTypeSuccessfullyDeleted,
			Status: metav1.ConditionTrue,
		}}
		_, err = fixture.clusterCRUD.Replace(ctx, ns, nil)
		require.NoError(t, err)

		require.NoError(t, fixture.hcController.SyncOnce(ctx, testKey()))
		_, err = fixture.clusterCRUD.Get(ctx, clusterresources.DesireNameHostedClusterNamespace)
		assert.True(t, cosmosstorageutils.IsNotFoundError(err))
	})

	t.Run("second pass deletes the paired ReadDesire", func(t *testing.T) {
		t.Parallel()
		ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

		name := clusterresources.DesireNameHostedClusterNamespace
		fixture := newNamespaceDeletionFixture(t, ctx, []*kubeapplierapi.ApplyDesire{
			newOwnedClusterDesire(name),
		})

		client, err := fixture.hcController.kubeApplierDBClients.For(ctx, testManagementClusterResourceID)
		require.NoError(t, err)
		readCRUD, err := client.ReadDesiresForCluster(testSubscriptionID, testResourceGroupName, testClusterName)
		require.NoError(t, err)
		_, err = readCRUD.Create(ctx, &kubeapplierapi.ReadDesire{
			CosmosMetadata: coreapi.CosmosMetadata{
				ResourceID: metadataapi.Must(azcorearm.ParseResourceID(
					kubeapplierapihelpers.ToClusterScopedReadDesireResourceIDString(
						testSubscriptionID, testResourceGroupName, testClusterName, name,
					),
				)),
				PartitionKey: strings.ToLower(testManagementClusterResourceID.String()),
			},
			Spec: kubeapplierapi.ReadDesireSpec{ManagementCluster: testManagementClusterResourceID},
		}, nil)
		require.NoError(t, err)

		require.NoError(t, fixture.hcController.SyncOnce(ctx, testKey()))
		_, err = readCRUD.Get(ctx, name)
		require.NoError(t, err)

		ns, err := fixture.clusterCRUD.Get(ctx, name)
		require.NoError(t, err)
		ns.Status.Conditions = []metav1.Condition{{
			Type:   kubeapplierapi.ConditionTypeSuccessfullyDeleted,
			Status: metav1.ConditionTrue,
		}}
		_, err = fixture.clusterCRUD.Replace(ctx, ns, nil)
		require.NoError(t, err)

		require.NoError(t, fixture.hcController.SyncOnce(ctx, testKey()))
		_, err = readCRUD.Get(ctx, name)
		assert.True(t, cosmosstorageutils.IsNotFoundError(err))
	})
}
