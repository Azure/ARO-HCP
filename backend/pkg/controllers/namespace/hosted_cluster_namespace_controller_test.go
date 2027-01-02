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

package namespace

import (
	"context"
	"fmt"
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
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/metadataapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/kubeappliercosmosstorage"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/clusterresources"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/kubeappliercosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listers/kubeapplierlisters"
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

type namespaceFixture struct {
	hcController *hostedClusterNamespaceController
	cpController *controlPlaneNamespaceController
	clusterCRUD  cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire]
}

type namespaceFixtureConfig struct {
	deleting         bool
	clusterServiceID string
	domainPrefix     string
	envIdentifier    string
}

func newNamespaceFixture(
	t *testing.T,
	ctx context.Context,
	applyDesires []*kubeapplierapi.ApplyDesire,
) *namespaceFixture {
	t.Helper()
	return newConfiguredNamespaceFixture(t, ctx, applyDesires, namespaceFixtureConfig{deleting: true})
}

func newConfiguredNamespaceFixture(
	t *testing.T,
	ctx context.Context,
	applyDesires []*kubeapplierapi.ApplyDesire,
	cfg namespaceFixtureConfig,
) *namespaceFixture {
	t.Helper()

	// Seed the kube-applier database. The listers read this client, so a later Get sees what SyncOnce wrote.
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
	readLister := &kubeapplierlistertesting.DBReadDesireLister{Clients: mockClients, Lister: mcLister}

	// SyncOnce reads this cluster record. DeletionTimestamp and ClusterServiceID choose create or delete.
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
		ServiceProviderProperties: coreapi.ClusterServiceProviderProperties{},
		CustomerProperties: coreapi.ClusterCustomerProperties{
			DNS: coreapi.CustomerDNSProfile{BaseDomainPrefix: cfg.domainPrefix},
		},
	}
	if cfg.deleting {
		deletionTS := metav1.Now()
		cluster.ServiceProviderProperties.DeletionTimestamp = &deletionTS
	}
	if cfg.clusterServiceID != "" {
		cluster.ServiceProviderProperties.ClusterServiceID = metadataapihelpers.Ptr(metadataapi.Must(metadataapi.NewInternalID(cfg.clusterServiceID)))
	}
	// The ServiceProviderCluster only supplies the management cluster that selects the kube-applier client.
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

	deps := namespaceSyncDeps{
		clusterLister:                clusterLister,
		serviceProviderClusterLister: spcLister,
		kubeApplierDBClients:         mockClients,
		applyDesireLister:            applyLister,
		readDesireLister:             readLister,
		envIdentifier:                cfg.envIdentifier,
	}

	return &namespaceFixture{
		hcController: &hostedClusterNamespaceController{namespaceSyncDeps: deps},
		cpController: &controlPlaneNamespaceController{namespaceSyncDeps: deps},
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

// omitHostedClusterApplyDesireLister hides the HostedCluster ApplyDesire from the informer
// while storage still has it.
type omitHostedClusterApplyDesireLister struct {
	kubeapplierlisters.ApplyDesireLister
}

func (l omitHostedClusterApplyDesireLister) ListForCluster(
	ctx context.Context, subscriptionID, resourceGroupName, clusterName string,
) ([]*kubeapplierapi.ApplyDesire, error) {
	desires, err := l.ApplyDesireLister.ListForCluster(ctx, subscriptionID, resourceGroupName, clusterName)
	if err != nil {
		return nil, err
	}
	filtered := make([]*kubeapplierapi.ApplyDesire, 0, len(desires))
	for _, desire := range desires {
		if strings.EqualFold(desire.ResourceID.Name, clusterresources.DesireNameHostedCluster) {
			continue
		}
		filtered = append(filtered, desire)
	}
	return filtered, nil
}

func hideHostedClusterFromLister(fixture *namespaceFixture) {
	stale := omitHostedClusterApplyDesireLister{ApplyDesireLister: fixture.hcController.applyDesireLister}
	fixture.hcController.applyDesireLister = stale
	fixture.cpController.applyDesireLister = stale
}

// hostedClusterGetErrorClient makes the live HostedCluster ApplyDesire Get fail
// with an error that is not NotFound. Other documents still read from the inner client.
type hostedClusterGetErrorClients struct {
	kubeappliercosmosstorage.KubeApplierDBClients
}

func (c hostedClusterGetErrorClients) For(ctx context.Context, id *azcorearm.ResourceID) (kubeappliercosmosstorage.KubeApplierDBClient, error) {
	client, err := c.KubeApplierDBClients.For(ctx, id)
	if err != nil || client == nil {
		return client, err
	}
	return hostedClusterGetErrorClient{KubeApplierDBClient: client}, nil
}

type hostedClusterGetErrorClient struct {
	kubeappliercosmosstorage.KubeApplierDBClient
}

func (c hostedClusterGetErrorClient) ApplyDesiresForCluster(subscriptionID, resourceGroupName, clusterName string) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire], error) {
	crud, err := c.KubeApplierDBClient.ApplyDesiresForCluster(subscriptionID, resourceGroupName, clusterName)
	if err != nil {
		return nil, err
	}
	return hostedClusterGetErrorCRUD{ResourceCRUD: crud}, nil
}

type hostedClusterGetErrorCRUD struct {
	cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire]
}

func (c hostedClusterGetErrorCRUD) Get(ctx context.Context, name string) (*kubeapplierapi.ApplyDesire, error) {
	if strings.EqualFold(name, clusterresources.DesireNameHostedCluster) {
		return nil, fmt.Errorf("transient cosmos read failure")
	}
	return c.ResourceCRUD.Get(ctx, name)
}

// TestHostedClusterDeleteGate checks the shared delete gate for both namespace controllers.
// A listed HostedCluster ApplyDesire waits. A live NotFound proceeds. A live document
// that the lister missed also waits. A live Get error keeps the gate closed.
func TestHostedClusterDeleteGate(t *testing.T) {
	t.Parallel()

	t.Run("cache hit waits", func(t *testing.T) {
		t.Parallel()
		ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
		fixture := newNamespaceFixture(t, ctx, []*kubeapplierapi.ApplyDesire{
			newOwnedClusterDesire(clusterresources.DesireNameHostedCluster),
			newOwnedClusterDesire(clusterresources.DesireNameHostedClusterNamespace),
			newOwnedClusterDesire(clusterresources.DesireNameControlPlaneNamespace),
		})

		require.NoError(t, fixture.hcController.SyncOnce(ctx, testKey()))
		require.NoError(t, fixture.cpController.SyncOnce(ctx, testKey()))

		for _, name := range []string{clusterresources.DesireNameHostedClusterNamespace, clusterresources.DesireNameControlPlaneNamespace} {
			ns, err := fixture.clusterCRUD.Get(ctx, name)
			require.NoError(t, err)
			assert.Equal(t, kubeapplierapi.ApplyDesireTypeServerSideApply, ns.Spec.Type, name)
		}
	})

	t.Run("live NotFound proceeds", func(t *testing.T) {
		t.Parallel()
		ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
		fixture := newNamespaceFixture(t, ctx, []*kubeapplierapi.ApplyDesire{
			newOwnedClusterDesire(clusterresources.DesireNameHostedClusterNamespace),
			newOwnedClusterDesire(clusterresources.DesireNameControlPlaneNamespace),
		})

		require.NoError(t, fixture.hcController.SyncOnce(ctx, testKey()))
		require.NoError(t, fixture.cpController.SyncOnce(ctx, testKey()))

		for _, name := range []string{clusterresources.DesireNameHostedClusterNamespace, clusterresources.DesireNameControlPlaneNamespace} {
			ns, err := fixture.clusterCRUD.Get(ctx, name)
			require.NoError(t, err)
			assert.Equal(t, kubeapplierapi.ApplyDesireTypeDelete, ns.Spec.Type, name)
		}
	})

	t.Run("live read waits when the lister missed the document", func(t *testing.T) {
		t.Parallel()
		ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
		fixture := newNamespaceFixture(t, ctx, []*kubeapplierapi.ApplyDesire{
			newOwnedClusterDesire(clusterresources.DesireNameHostedCluster),
			newOwnedClusterDesire(clusterresources.DesireNameHostedClusterNamespace),
			newOwnedClusterDesire(clusterresources.DesireNameControlPlaneNamespace),
		})
		hideHostedClusterFromLister(fixture)

		require.NoError(t, fixture.hcController.SyncOnce(ctx, testKey()))
		require.NoError(t, fixture.cpController.SyncOnce(ctx, testKey()))

		_, err := fixture.clusterCRUD.Get(ctx, clusterresources.DesireNameHostedCluster)
		require.NoError(t, err)
		for _, name := range []string{clusterresources.DesireNameHostedClusterNamespace, clusterresources.DesireNameControlPlaneNamespace} {
			ns, err := fixture.clusterCRUD.Get(ctx, name)
			require.NoError(t, err)
			assert.Equal(t, kubeapplierapi.ApplyDesireTypeServerSideApply, ns.Spec.Type, name)
		}
	})

	t.Run("live Get error keeps the gate closed", func(t *testing.T) {
		t.Parallel()
		ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
		fixture := newNamespaceFixture(t, ctx, []*kubeapplierapi.ApplyDesire{
			newOwnedClusterDesire(clusterresources.DesireNameHostedClusterNamespace),
			newOwnedClusterDesire(clusterresources.DesireNameControlPlaneNamespace),
		})
		wrapped := hostedClusterGetErrorClients{KubeApplierDBClients: fixture.hcController.kubeApplierDBClients}
		fixture.hcController.kubeApplierDBClients = wrapped
		fixture.cpController.kubeApplierDBClients = wrapped

		require.Error(t, fixture.hcController.SyncOnce(ctx, testKey()))
		require.Error(t, fixture.cpController.SyncOnce(ctx, testKey()))

		for _, name := range []string{clusterresources.DesireNameHostedClusterNamespace, clusterresources.DesireNameControlPlaneNamespace} {
			ns, err := fixture.clusterCRUD.Get(ctx, name)
			require.NoError(t, err)
			assert.Equal(t, kubeapplierapi.ApplyDesireTypeServerSideApply, ns.Spec.Type, name)
		}
	})
}

// TestHostedClusterNamespace checks the hosted-cluster delete path: it waits for the
// HostedCluster ApplyDesire, then flips, purges, and drops the paired ReadDesire.
func TestHostedClusterNamespace(t *testing.T) {
	t.Parallel()

	t.Run("stays server-side apply while the HostedCluster desire exists", func(t *testing.T) {
		t.Parallel()
		ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

		fixture := newNamespaceFixture(t, ctx, []*kubeapplierapi.ApplyDesire{
			newOwnedClusterDesire(clusterresources.DesireNameHostedCluster),
			newOwnedClusterDesire(clusterresources.DesireNameHostedClusterNamespace),
		})

		require.NoError(t, fixture.hcController.SyncOnce(ctx, testKey()))

		// The HostedCluster desire is still present, so the namespace delete does not start.
		ns, err := fixture.clusterCRUD.Get(ctx, clusterresources.DesireNameHostedClusterNamespace)
		require.NoError(t, err)
		assert.Equal(t, kubeapplierapi.ApplyDesireTypeServerSideApply, ns.Spec.Type)
	})

	t.Run("flips to Delete while a PodNetworkInstance desire still exists", func(t *testing.T) {
		t.Parallel()
		ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

		fixture := newNamespaceFixture(t, ctx, []*kubeapplierapi.ApplyDesire{
			newOwnedClusterDesire(clusterresources.DesireNamePodNetworkInstance),
			newOwnedClusterDesire(clusterresources.DesireNameHostedClusterNamespace),
		})

		require.NoError(t, fixture.hcController.SyncOnce(ctx, testKey()))

		// Only the HostedCluster ApplyDesire blocks this delete.
		ns, err := fixture.clusterCRUD.Get(ctx, clusterresources.DesireNameHostedClusterNamespace)
		require.NoError(t, err)
		assert.Equal(t, kubeapplierapi.ApplyDesireTypeDelete, ns.Spec.Type)
	})

	t.Run("flip to Delete clears the server-side apply payload", func(t *testing.T) {
		t.Parallel()
		ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

		hostedClusterNamespace := newOwnedClusterDesire(clusterresources.DesireNameHostedClusterNamespace)
		hostedClusterNamespace.Spec.ServerSideApply = &kubeapplierapi.ServerSideApplyConfig{}

		fixture := newNamespaceFixture(t, ctx, []*kubeapplierapi.ApplyDesire{hostedClusterNamespace})

		require.NoError(t, fixture.hcController.SyncOnce(ctx, testKey()))

		// The HostedCluster gate is open, so the first pass flips the desire to Delete and clears the SSA body.
		ns, err := fixture.clusterCRUD.Get(ctx, clusterresources.DesireNameHostedClusterNamespace)
		require.NoError(t, err)
		assert.Equal(t, kubeapplierapi.ApplyDesireTypeDelete, ns.Spec.Type)
		assert.Nil(t, ns.Spec.ServerSideApply)
	})

	t.Run("second pass purges the namespace document after SuccessfullyDeleted", func(t *testing.T) {
		t.Parallel()
		ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

		fixture := newNamespaceFixture(t, ctx, []*kubeapplierapi.ApplyDesire{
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

		// SuccessfullyDeleted is the signal EnsureApplyDesireRemoved waits for before it purges the document.
		require.NoError(t, fixture.hcController.SyncOnce(ctx, testKey()))
		_, err = fixture.clusterCRUD.Get(ctx, clusterresources.DesireNameHostedClusterNamespace)
		assert.True(t, cosmosstorageutils.IsNotFoundError(err))
	})

	t.Run("second pass deletes the paired ReadDesire", func(t *testing.T) {
		t.Parallel()
		ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

		name := clusterresources.DesireNameHostedClusterNamespace
		fixture := newNamespaceFixture(t, ctx, []*kubeapplierapi.ApplyDesire{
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

	t.Run("deletes a leftover ReadDesire when the ApplyDesire is already gone", func(t *testing.T) {
		t.Parallel()
		ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

		name := clusterresources.DesireNameHostedClusterNamespace
		fixture := newNamespaceFixture(t, ctx, nil)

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
		assert.True(t, cosmosstorageutils.IsNotFoundError(err))
	})
}

// TestHostedClusterNamespaceStaleThenFreshClusterRecord checks that a cluster record
// with no ClusterServiceID writes nothing, and the same record writes the desire once the id is set.
func TestHostedClusterNamespaceStaleThenFreshClusterRecord(t *testing.T) {
	t.Parallel()
	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

	fixture := newConfiguredNamespaceFixture(t, ctx, nil, namespaceFixtureConfig{envIdentifier: "int"})
	// The lister holds this pointer, so the next step changes the record the following SyncOnce reads.
	cluster := fixture.hcController.clusterLister.(*corelistertesting.SliceClusterLister).Clusters[0]

	steps := []struct {
		name             string
		clusterServiceID string
		wantDesire       bool
	}{
		{name: "stale record has no ClusterServiceID"},
		{name: "fresh record has ClusterServiceID", clusterServiceID: "/api/clusters_mgmt/v1/clusters/abc123", wantDesire: true},
	}
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			if step.clusterServiceID == "" {
				cluster.ServiceProviderProperties.ClusterServiceID = nil
			} else {
				cluster.ServiceProviderProperties.ClusterServiceID = metadataapihelpers.Ptr(metadataapi.Must(metadataapi.NewInternalID(step.clusterServiceID)))
			}

			require.NoError(t, fixture.hcController.SyncOnce(ctx, testKey()))

			got, err := fixture.clusterCRUD.Get(ctx, clusterresources.DesireNameHostedClusterNamespace)
			if !step.wantDesire {
				assert.True(t, cosmosstorageutils.IsNotFoundError(err))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, kubeapplierapi.ApplyDesireTypeServerSideApply, got.Spec.Type)
			assert.Equal(t, HostedClusterNamespaceControllerName, got.Tags[kubeapplierapi.TagControllerName])
		})
	}
}

// TestHostedClusterNamespaceCreateAndAdopt checks that a live reconcile adopts an existing
// namespace ApplyDesire in place and retags it to the hosted-cluster namespace controller.
func TestHostedClusterNamespaceCreateAndAdopt(t *testing.T) {
	t.Parallel()
	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

	existing := newOwnedClusterDesire(clusterresources.DesireNameHostedClusterNamespace)
	fixture := newConfiguredNamespaceFixture(t, ctx, []*kubeapplierapi.ApplyDesire{existing}, namespaceFixtureConfig{
		clusterServiceID: "/api/clusters_mgmt/v1/clusters/abc123",
		domainPrefix:     "j7h3t4w0",
		envIdentifier:    "int",
	})

	require.NoError(t, fixture.hcController.SyncOnce(ctx, testKey()))

	// A live cluster adopts the existing desire in place and retags it to this controller.
	hc, err := fixture.clusterCRUD.Get(ctx, clusterresources.DesireNameHostedClusterNamespace)
	require.NoError(t, err)
	assert.Equal(t, kubeapplierapi.ApplyDesireTypeServerSideApply, hc.Spec.Type)
	assert.Equal(t, HostedClusterNamespaceControllerName, hc.Tags[kubeapplierapi.TagControllerName])
	assert.Equal(t, controllerutils.HostedClusterNamespace("int", "abc123"), hc.Spec.TargetItem.Name)
}

// TestBuildNamespaceDesiresUsesClusterServiceObjectOrder checks that the marshaled Namespace
// puts metadata.name before labels, lowercases the cluster name, and omits legal-entity-id.
func TestBuildNamespaceDesiresUsesClusterServiceObjectOrder(t *testing.T) {
	t.Parallel()
	apply, _, err := buildNamespaceDesires(
		testKey(), testManagementClusterResourceID, HostedClusterNamespaceControllerName,
		clusterresources.DesireNameHostedClusterNamespace, "int", "abc123", "", "MyCluster",
	)
	require.NoError(t, err)
	raw := string(apply.Spec.ServerSideApply.KubeContent.Raw)
	assert.Less(t, strings.Index(raw, `"metadata":{"name"`), strings.Index(raw, `"labels"`))
	assert.Contains(t, raw, `"api.openshift.com/name":"mycluster"`)
	assert.NotContains(t, raw, "legal-entity-id")
}
