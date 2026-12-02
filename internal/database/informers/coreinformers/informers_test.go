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

package coreinformers

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/watchlist"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/metadataapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/informers/informerutils"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
)

func TestClusterInformerSubscriptionIndex(t *testing.T) {
	db := corecosmosstoragetesting.NewMockResourcesDBClient()
	informer := NewClusterInformer(db.ResourcesGlobalListers().Clusters(), db)
	indexer := informer.GetIndexer()
	lister := corelisters.NewClusterLister(indexer)
	ctx := t.Context()
	list := func(subscription string, expected ...*coreapi.Cluster) {
		t.Helper()
		actual, err := lister.ListForSubscription(ctx, subscription)
		require.NoError(t, err)
		require.ElementsMatch(t, expected, actual)
	}
	list("Sub-A")
	var clusters []*coreapi.Cluster
	for _, path := range []string{"Sub-A/resourceGroups/RG-one", "sub-a/resourceGroups/RG-two", "Sub-B/resourceGroups/RG-one"} {
		id := mustParseResourceID(t, "/subscriptions/"+path+"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster")
		cluster := coreapi.NewDefaultCluster(id, "eastus")
		cluster.ResourceID = id
		require.NoError(t, indexer.Add(cluster))
		clusters = append(clusters, cluster)
	}
	list("SUB-A", clusters[0], clusters[1])
	list("sub-a", clusters[0], clusters[1])
	list("sub-b", clusters[2])
	list("missing")
	group, err := lister.ListForResourceGroup(ctx, "SUB-A", "rg-ONE")
	require.NoError(t, err)
	require.Equal(t, []*coreapi.Cluster{clusters[0]}, group)

	updated := clusters[0].DeepCopy()
	updated.Location = "westus"
	require.NoError(t, indexer.Update(updated))
	list("sUb-A", updated, clusters[1])
	require.NoError(t, indexer.Delete(updated))
	list("sub-a", clusters[1])
	require.NoError(t, indexer.Delete(clusters[1]))
	list("sub-a")
	list("SUB-B", clusters[2])
}

func TestFixtureLoadsReachSyncedInformers(t *testing.T) {
	for _, loader := range []string{"content", "directory"} {
		t.Run(loader, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			db := corecosmosstoragetesting.NewMockResourcesDBClient()
			// Default relist intervals are much longer than this test, so only the feed can deliver these loads.
			clusterInformer := NewClusterInformer(db.ResourcesGlobalListers().Clusters(), db)
			nodePoolInformer := NewNodePoolInformer(db.ResourcesGlobalListers().NodePools(), db)
			var workers sync.WaitGroup
			for _, informer := range []cache.SharedIndexInformer{clusterInformer, nodePoolInformer} {
				workers.Go(func() { informer.Run(ctx.Done()) })
			}
			defer workers.Wait()
			defer cancel()
			require.True(t, cache.WaitForCacheSync(ctx.Done(), clusterInformer.HasSynced, nodePoolInformer.HasSynced))
			clusters := corelisters.NewClusterLister(clusterInformer.GetIndexer())
			nodePools := corelisters.NewNodePoolLister(nodePoolInformer.GetIndexer())
			initial, err := clusters.List(ctx)
			require.NoError(t, err)
			require.Empty(t, initial)
			initialPools, err := nodePools.List(ctx)
			require.NoError(t, err)
			require.Empty(t, initialPools)

			if loader == "content" {
				for _, name := range []string{"cluster.json", "nodepool.json"} {
					content, err := os.ReadFile(filepath.Join("testdata", "fixture-load", name))
					require.NoError(t, err)
					require.NoError(t, db.LoadContent(ctx, content))
				}
			} else {
				require.NoError(t, db.LoadFromDirectory(filepath.Join("testdata", "fixture-load")))
			}
			require.Eventually(t, func() bool {
				clusterList, err := clusters.ListForSubscription(ctx, "SUB-A")
				if err != nil || len(clusterList) != 1 {
					return false
				}
				poolList, err := nodePools.ListForCluster(ctx, "SUB-A", "RG-one", "CLUSTER")
				return err == nil && len(poolList) == 1
			}, 10*time.Second, 20*time.Millisecond, "fixtures loaded after sync must reach actual listers via the change feed")

			for _, name := range []string{"cluster.json", "nodepool.json"} {
				content, err := os.ReadFile(filepath.Join("testdata", "fixture-load", name))
				require.NoError(t, err)
				var doc cosmosstorageutils.TypedDocument
				require.NoError(t, json.Unmarshal(content, &doc))
				stored, ok := db.GetDocument(doc.ID)
				require.True(t, ok)
				require.Equal(t, content, []byte(stored), "loading must preserve the raw fixture, including unknown fields and metadata")
			}
			cluster, err := clusters.Get(ctx, "sub-a", "rg-one", "cluster")
			require.NoError(t, err)
			require.EqualValues(t, "fixture-cluster-etag", cluster.CosmosETag)
			require.EqualValues(t, 7, cluster.InstanceVersion)
			pool, err := nodePools.Get(ctx, "sub-a", "rg-one", "cluster", "pool")
			require.NoError(t, err)
			require.EqualValues(t, "fixture-nodepool-etag", pool.CosmosETag)
			require.EqualValues(t, 9, pool.InstanceVersion)

			updated := cluster.DeepCopy()
			updated.Location = "westus"
			_, err = db.HCPClusters("sub-a", "rg-one").Replace(ctx, updated, nil)
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				items, err := clusters.ListForSubscription(ctx, "SUB-A")
				return err == nil && len(items) == 1 && items[0].Location == "westus"
			}, 10*time.Second, 20*time.Millisecond)
			require.NoError(t, db.HCPClusters("sub-a", "rg-one").Delete(ctx, "cluster"))
			require.Eventually(t, func() bool {
				items, err := clusters.ListForSubscription(ctx, "SUB-A")
				return err == nil && len(items) == 0
			}, 10*time.Second, 20*time.Millisecond)
		})
	}
}

func mustParseResourceID(t *testing.T, id string) *azcorearm.ResourceID {
	t.Helper()
	rid, err := azcorearm.ParseResourceID(id)
	require.NoError(t, err)
	return rid
}

// newBillingTestCluster returns a cluster with only the UID and resource ID
// that a billing record is built from.
func newBillingTestCluster(clusterUID string, clusterResourceID *azcorearm.ResourceID) *coreapi.Cluster {
	cluster := &coreapi.Cluster{}
	cluster.ID = clusterResourceID
	cluster.ServiceProviderProperties.ClusterUID = clusterUID
	return cluster
}

// objectEventTracker records informer events in a thread-safe way using
// generic runtime.Object values so it works with any informer type.
type objectEventTracker struct {
	mu      sync.Mutex
	added   []runtime.Object
	updated []updateEvent
	deleted []runtime.Object
}

type updateEvent struct {
	oldObj runtime.Object
	newObj runtime.Object
}

func (e *objectEventTracker) onAdd(obj interface{}) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.added = append(e.added, obj.(runtime.Object))
}

func (e *objectEventTracker) onUpdate(oldObj, newObj interface{}) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.updated = append(e.updated, updateEvent{
		oldObj: oldObj.(runtime.Object),
		newObj: newObj.(runtime.Object),
	})
}

func (e *objectEventTracker) onDelete(obj interface{}) {
	if d, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = d.Obj
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.deleted = append(e.deleted, obj.(runtime.Object))
}

func (e *objectEventTracker) getAdded() []runtime.Object {
	e.mu.Lock()
	defer e.mu.Unlock()
	ret := make([]runtime.Object, len(e.added))
	copy(ret, e.added)
	return ret
}

func (e *objectEventTracker) getUpdated() []updateEvent {
	e.mu.Lock()
	defer e.mu.Unlock()
	ret := make([]updateEvent, len(e.updated))
	copy(ret, e.updated)
	return ret
}

func (e *objectEventTracker) getDeleted() []runtime.Object {
	e.mu.Lock()
	defer e.mu.Unlock()
	ret := make([]runtime.Object, len(e.deleted))
	copy(ret, e.deleted)
	return ret
}

type informerTestCase struct {
	name string

	// seedDB populates the mock database with initial items.
	seedDB func(t *testing.T, ctx context.Context, mockResourcesDBClient *corecosmosstoragetesting.MockResourcesDBClient)

	// createInformer creates the SharedIndexInformer under test.
	createInformer func(mockResourcesDBClient *corecosmosstoragetesting.MockResourcesDBClient) cache.SharedIndexInformer

	// expectedInitialAdds is the number of Add events expected from the initial list.
	expectedInitialAdds int

	// mutateDB modifies the database after initial sync. The informer will
	// detect changes on the next relist triggered by the expiring watcher.
	mutateDB func(t *testing.T, ctx context.Context, mockResourcesDBClient *corecosmosstoragetesting.MockResourcesDBClient)

	// verifyMutationEvents checks the events after mutation.
	verifyMutationEvents func(t *testing.T, tracker *objectEventTracker)
}

func TestSharedInformerEvents(t *testing.T) {
	testCases := []informerTestCase{
		subscriptionInformerTestCase(),
		clusterInformerTestCase(),
		nodePoolInformerTestCase(),
		activeOperationInformerTestCase(),
		controllerInformerTestCase(),
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()

			mockResourcesDBClient := corecosmosstoragetesting.NewMockResourcesDBClient()
			tc.seedDB(t, ctx, mockResourcesDBClient)

			informer := tc.createInformer(mockResourcesDBClient)

			tracker := &objectEventTracker{}
			_, err := informer.AddEventHandlerWithResyncPeriod(
				cache.ResourceEventHandlerFuncs{
					AddFunc:    tracker.onAdd,
					UpdateFunc: tracker.onUpdate,
					DeleteFunc: tracker.onDelete,
				},
				4*time.Second)
			require.NoError(t, err)

			go informer.Run(ctx.Done())
			require.True(t, cache.WaitForCacheSync(ctx.Done(), informer.HasSynced), "timed out waiting for cache sync")

			// Verify initial adds.
			require.Eventually(t, func() bool {
				return len(tracker.getAdded()) == tc.expectedInitialAdds
			}, 2*time.Second, 100*time.Millisecond,
				"expected %d add events from initial list, got %d", tc.expectedInitialAdds, len(tracker.getAdded()))
			require.Empty(t, tracker.getUpdated(), "expected no update events after initial list")
			require.Empty(t, tracker.getDeleted(), "expected no delete events after initial list")

			// Mutate the database.
			tc.mutateDB(t, ctx, mockResourcesDBClient)

			// Wait for the watcher to expire and the reflector to relist.
			tc.verifyMutationEvents(t, tracker)
		})
	}
}

func TestSharedInformerResync(t *testing.T) {
	testCases := []informerTestCase{
		subscriptionInformerTestCase(),
		clusterInformerTestCase(),
		nodePoolInformerTestCase(),
		activeOperationInformerTestCase(),
		controllerInformerTestCase(),
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()

			mockResourcesDBClient := corecosmosstoragetesting.NewMockResourcesDBClient()
			tc.seedDB(t, ctx, mockResourcesDBClient)

			informer := tc.createInformer(mockResourcesDBClient)

			tracker := &objectEventTracker{}
			_, err := informer.AddEventHandlerWithResyncPeriod(
				cache.ResourceEventHandlerFuncs{
					AddFunc:    tracker.onAdd,
					UpdateFunc: tracker.onUpdate,
					DeleteFunc: tracker.onDelete,
				},
				4*time.Second)
			require.NoError(t, err)

			go informer.Run(ctx.Done())
			require.True(t, cache.WaitForCacheSync(ctx.Done(), informer.HasSynced), "timed out waiting for cache sync")

			// Wait for initial adds.
			require.Eventually(t, func() bool {
				return len(tracker.getAdded()) == tc.expectedInitialAdds
			}, 2*time.Second, 100*time.Millisecond,
				"expected %d add events from initial list", tc.expectedInitialAdds)

			// Do NOT mutate the database. Wait for a relist cycle (watch expiry).
			// The informer's Replace (relist) sends Update events when the object
			// is already in the store, even if unchanged, because the store detects
			// that the "resource version" may differ (the mock always returns "0").
			// What we verify here is that onUpdate is called with both old and new objects.
			require.Eventually(t, func() bool {
				return len(tracker.getUpdated()) >= tc.expectedInitialAdds
			}, 10*time.Second, 100*time.Millisecond,
				"expected at least %d update events from resync", tc.expectedInitialAdds)

			// Verify that every update event has non-nil old and new objects.
			for i, evt := range tracker.getUpdated() {
				require.NotNil(t, evt.oldObj, "update event %d has nil oldObj", i)
				require.NotNil(t, evt.newObj, "update event %d has nil newObj", i)
			}
		})
	}
}

// ---- Subscription informer test case ----

func subscriptionInformerTestCase() informerTestCase {
	return informerTestCase{
		name: "subscription",
		seedDB: func(t *testing.T, ctx context.Context, mockResourcesDBClient *corecosmosstoragetesting.MockResourcesDBClient) {
			t.Helper()
			sub1 := &coreapi.Subscription{
				CosmosMetadata: coreapi.CosmosMetadata{
					ResourceID:   mustParseResourceID(t, "/subscriptions/sub-1"),
					PartitionKey: "sub-1",
				},
				State: coreapi.SubscriptionStateRegistered,
			}
			sub2 := &coreapi.Subscription{
				CosmosMetadata: coreapi.CosmosMetadata{
					ResourceID:   mustParseResourceID(t, "/subscriptions/sub-2"),
					PartitionKey: "sub-2",
				},
				State: coreapi.SubscriptionStateRegistered,
			}
			_, err := mockResourcesDBClient.Subscriptions().Create(ctx, sub1, nil)
			require.NoError(t, err)
			_, err = mockResourcesDBClient.Subscriptions().Create(ctx, sub2, nil)
			require.NoError(t, err)
		},
		createInformer: func(mockResourcesDBClient *corecosmosstoragetesting.MockResourcesDBClient) cache.SharedIndexInformer {
			return NewSubscriptionInformerWithRelistDuration(mockResourcesDBClient.ResourcesGlobalListers().Subscriptions(), mockResourcesDBClient, 1*time.Second)
		},
		expectedInitialAdds: 2,
		mutateDB: func(t *testing.T, ctx context.Context, mockResourcesDBClient *corecosmosstoragetesting.MockResourcesDBClient) {
			t.Helper()
			// Update sub-1. Deep-copy the existing document so the Replace
			// carries the existing etag and instance version forward; the
			// crud_helpers PrepareForReplace check rejects fresh-built docs.
			existing, err := mockResourcesDBClient.Subscriptions().Get(ctx, "sub-1")
			require.NoError(t, err)
			sub1Updated := existing.DeepCopy()
			sub1Updated.State = coreapi.SubscriptionStateWarned
			_, err = mockResourcesDBClient.Subscriptions().Replace(ctx, sub1Updated, nil)
			require.NoError(t, err)

			// Add sub-3.
			sub3 := &coreapi.Subscription{
				CosmosMetadata: coreapi.CosmosMetadata{
					ResourceID:   mustParseResourceID(t, "/subscriptions/sub-3"),
					PartitionKey: "sub-3",
				},
				State: coreapi.SubscriptionStateRegistered,
			}
			_, err = mockResourcesDBClient.Subscriptions().Create(ctx, sub3, nil)
			require.NoError(t, err)

			// Delete sub-2.
			err = mockResourcesDBClient.Subscriptions().Delete(ctx, "sub-2")
			require.NoError(t, err)
		},
		verifyMutationEvents: func(t *testing.T, tracker *objectEventTracker) {
			t.Helper()
			// Expect an update for sub-1.
			require.Eventually(t, func() bool {
				for _, evt := range tracker.getUpdated() {
					if sub, ok := evt.newObj.(*coreapi.Subscription); ok {
						if sub.ResourceID.SubscriptionID == "sub-1" && sub.State == coreapi.SubscriptionStateWarned {
							return true
						}
					}
				}
				return false
			}, 5*time.Second, 100*time.Millisecond, "expected update event for sub-1 with state Warned")

			// Expect an add for sub-3.
			require.Eventually(t, func() bool {
				for _, obj := range tracker.getAdded() {
					if sub, ok := obj.(*coreapi.Subscription); ok {
						if sub.ResourceID.SubscriptionID == "sub-3" {
							return true
						}
					}
				}
				return false
			}, 5*time.Second, 100*time.Millisecond, "expected add event for sub-3")

			// Expect a delete for sub-2.
			require.Eventually(t, func() bool {
				for _, obj := range tracker.getDeleted() {
					if sub, ok := obj.(*coreapi.Subscription); ok {
						if sub.ResourceID.SubscriptionID == "sub-2" {
							return true
						}
					}
				}
				return false
			}, 5*time.Second, 100*time.Millisecond, "expected delete event for sub-2")
		},
	}
}

// ---- Cluster informer test case ----

func clusterInformerTestCase() informerTestCase {
	const (
		subscriptionID    = "00000000-0000-0000-0000-000000000001"
		resourceGroupName = "test-rg"
	)

	newCluster := func(t *testing.T, name string, state coreapi.ProvisioningState) *coreapi.Cluster {
		t.Helper()
		clusterResourceID := mustParseResourceID(t,
			"/subscriptions/"+subscriptionID+
				"/resourceGroups/"+resourceGroupName+
				"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/"+name)
		internalID, err := metadataapi.NewInternalID("/api/clusters_mgmt/v1/clusters/" + name)
		require.NoError(t, err)
		return &coreapi.Cluster{
			CosmosMetadata: coreapi.CosmosMetadata{
				ResourceID:   clusterResourceID,
				PartitionKey: strings.ToLower(clusterResourceID.SubscriptionID),
			},
			TrackedResource: coreapi.TrackedResource{
				Resource: coreapi.Resource{
					ID:   clusterResourceID,
					Name: name,
					Type: coreapi.ClusterResourceType.String(),
				},
				Location: "eastus",
			},
			ServiceProviderProperties: coreapi.ClusterServiceProviderProperties{
				ProvisioningState: state,
				ClusterServiceID:  &internalID,
			},
		}
	}

	return informerTestCase{
		name: "cluster",
		seedDB: func(t *testing.T, ctx context.Context, mockResourcesDBClient *corecosmosstoragetesting.MockResourcesDBClient) {
			t.Helper()
			clusterCRUD := mockResourcesDBClient.HCPClusters(subscriptionID, resourceGroupName)
			_, err := clusterCRUD.Create(ctx, newCluster(t, "cluster-1", coreapi.ProvisioningStateSucceeded), nil)
			require.NoError(t, err)
			_, err = clusterCRUD.Create(ctx, newCluster(t, "cluster-2", coreapi.ProvisioningStateSucceeded), nil)
			require.NoError(t, err)
		},
		createInformer: func(mockResourcesDBClient *corecosmosstoragetesting.MockResourcesDBClient) cache.SharedIndexInformer {
			return NewClusterInformerWithRelistDuration(mockResourcesDBClient.ResourcesGlobalListers().Clusters(), mockResourcesDBClient, 1*time.Second)
		},
		expectedInitialAdds: 2,
		mutateDB: func(t *testing.T, ctx context.Context, mockResourcesDBClient *corecosmosstoragetesting.MockResourcesDBClient) {
			t.Helper()
			clusterCRUD := mockResourcesDBClient.HCPClusters(subscriptionID, resourceGroupName)

			// Update cluster-1 state. Deep-copy the existing document so the
			// Replace carries the existing etag and instance version forward;
			// the crud_helpers PrepareForReplace check rejects fresh-built docs.
			existing, err := clusterCRUD.Get(ctx, "cluster-1")
			require.NoError(t, err)
			updated := existing.DeepCopy()
			updated.ServiceProviderProperties.ProvisioningState = coreapi.ProvisioningStateDeleting
			_, err = clusterCRUD.Replace(ctx, updated, nil)
			require.NoError(t, err)

			// Add cluster-3.
			_, err = clusterCRUD.Create(ctx, newCluster(t, "cluster-3", coreapi.ProvisioningStateAccepted), nil)
			require.NoError(t, err)

			// Delete cluster-2.
			err = clusterCRUD.Delete(ctx, "cluster-2")
			require.NoError(t, err)
		},
		verifyMutationEvents: func(t *testing.T, tracker *objectEventTracker) {
			t.Helper()
			// Expect an update for cluster-1.
			require.Eventually(t, func() bool {
				for _, evt := range tracker.getUpdated() {
					if c, ok := evt.newObj.(*coreapi.Cluster); ok {
						if c.Name == "cluster-1" && c.ServiceProviderProperties.ProvisioningState == coreapi.ProvisioningStateDeleting {
							return true
						}
					}
				}
				return false
			}, 5*time.Second, 100*time.Millisecond, "expected update event for cluster-1")

			// Expect an add for cluster-3.
			require.Eventually(t, func() bool {
				for _, obj := range tracker.getAdded() {
					if c, ok := obj.(*coreapi.Cluster); ok {
						if c.Name == "cluster-3" {
							return true
						}
					}
				}
				return false
			}, 5*time.Second, 100*time.Millisecond, "expected add event for cluster-3")

			// Expect a delete for cluster-2.
			require.Eventually(t, func() bool {
				for _, obj := range tracker.getDeleted() {
					if c, ok := obj.(*coreapi.Cluster); ok {
						if c.Name == "cluster-2" {
							return true
						}
					}
				}
				return false
			}, 5*time.Second, 100*time.Millisecond, "expected delete event for cluster-2")
		},
	}
}

// ---- NodePool informer test case ----

func nodePoolInformerTestCase() informerTestCase {
	const (
		subscriptionID    = "00000000-0000-0000-0000-000000000002"
		resourceGroupName = "test-rg"
		clusterName       = "parent-cluster"
	)

	newNodePool := func(t *testing.T, name string, replicas int32) *coreapi.NodePool {
		t.Helper()
		npResourceID := mustParseResourceID(t,
			"/subscriptions/"+subscriptionID+
				"/resourceGroups/"+resourceGroupName+
				"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/"+clusterName+
				"/nodePools/"+name)
		internalID := metadataapihelpers.Ptr(metadataapi.Must(metadataapi.NewInternalID("/api/aro_hcp/v1alpha1/clusters/" + clusterName + "/node_pools/" + name)))
		return &coreapi.NodePool{
			CosmosMetadata: coreapi.CosmosMetadata{ResourceID: npResourceID, PartitionKey: strings.ToLower(npResourceID.SubscriptionID)},
			TrackedResource: coreapi.TrackedResource{
				Resource: coreapi.Resource{
					ID:   npResourceID,
					Name: name,
					Type: coreapi.NodePoolResourceType.String(),
				},
				Location: "eastus",
			},
			Properties: coreapi.NodePoolProperties{
				ProvisioningState: coreapi.ProvisioningStateSucceeded,
				Replicas:          replicas,
			},
			ServiceProviderProperties: coreapi.NodePoolServiceProviderProperties{
				ClusterServiceID: internalID,
			},
		}
	}

	return informerTestCase{
		name: "nodePool",
		seedDB: func(t *testing.T, ctx context.Context, mockResourcesDBClient *corecosmosstoragetesting.MockResourcesDBClient) {
			t.Helper()
			// We need a parent cluster first.
			clusterResourceID := mustParseResourceID(t,
				"/subscriptions/"+subscriptionID+
					"/resourceGroups/"+resourceGroupName+
					"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/"+clusterName)
			internalID, err := metadataapi.NewInternalID("/api/clusters_mgmt/v1/clusters/" + clusterName)
			require.NoError(t, err)
			cluster := &coreapi.Cluster{
				CosmosMetadata: coreapi.CosmosMetadata{
					ResourceID:   clusterResourceID,
					PartitionKey: strings.ToLower(clusterResourceID.SubscriptionID),
				},
				TrackedResource: coreapi.TrackedResource{
					Resource: coreapi.Resource{
						ID:   clusterResourceID,
						Name: clusterName,
						Type: coreapi.ClusterResourceType.String(),
					},
					Location: "eastus",
				},
				ServiceProviderProperties: coreapi.ClusterServiceProviderProperties{
					ProvisioningState: coreapi.ProvisioningStateSucceeded,
					ClusterServiceID:  &internalID,
				},
			}
			_, err = mockResourcesDBClient.HCPClusters(subscriptionID, resourceGroupName).Create(ctx, cluster, nil)
			require.NoError(t, err)

			npCRUD := mockResourcesDBClient.HCPClusters(subscriptionID, resourceGroupName).NodePools(clusterName)
			_, err = npCRUD.Create(ctx, newNodePool(t, "np-1", 3), nil)
			require.NoError(t, err)
			_, err = npCRUD.Create(ctx, newNodePool(t, "np-2", 5), nil)
			require.NoError(t, err)
		},
		createInformer: func(mockResourcesDBClient *corecosmosstoragetesting.MockResourcesDBClient) cache.SharedIndexInformer {
			return NewNodePoolInformerWithRelistDuration(mockResourcesDBClient.ResourcesGlobalListers().NodePools(), mockResourcesDBClient, 1*time.Second)
		},
		expectedInitialAdds: 2,
		mutateDB: func(t *testing.T, ctx context.Context, mockResourcesDBClient *corecosmosstoragetesting.MockResourcesDBClient) {
			t.Helper()
			npCRUD := mockResourcesDBClient.HCPClusters(subscriptionID, resourceGroupName).NodePools(clusterName)

			// Update np-1 replica count. Deep-copy the existing document so
			// the Replace carries the existing etag and instance version forward;
			// the crud_helpers PrepareForReplace check rejects fresh-built docs.
			existing, err := npCRUD.Get(ctx, "np-1")
			require.NoError(t, err)
			updated := existing.DeepCopy()
			updated.Properties.Replicas = 10
			_, err = npCRUD.Replace(ctx, updated, nil)
			require.NoError(t, err)

			// Add np-3.
			_, err = npCRUD.Create(ctx, newNodePool(t, "np-3", 2), nil)
			require.NoError(t, err)

			// Delete np-2.
			err = npCRUD.Delete(ctx, "np-2")
			require.NoError(t, err)
		},
		verifyMutationEvents: func(t *testing.T, tracker *objectEventTracker) {
			t.Helper()
			// Expect an update for np-1.
			require.Eventually(t, func() bool {
				for _, evt := range tracker.getUpdated() {
					if np, ok := evt.newObj.(*coreapi.NodePool); ok {
						if np.Name == "np-1" && np.Properties.Replicas == 10 {
							return true
						}
					}
				}
				return false
			}, 5*time.Second, 100*time.Millisecond, "expected update event for np-1 with replicas=10")

			// Expect an add for np-3.
			require.Eventually(t, func() bool {
				for _, obj := range tracker.getAdded() {
					if np, ok := obj.(*coreapi.NodePool); ok {
						if np.Name == "np-3" {
							return true
						}
					}
				}
				return false
			}, 5*time.Second, 100*time.Millisecond, "expected add event for np-3")

			// Expect a delete for np-2.
			require.Eventually(t, func() bool {
				for _, obj := range tracker.getDeleted() {
					if np, ok := obj.(*coreapi.NodePool); ok {
						if np.Name == "np-2" {
							return true
						}
					}
				}
				return false
			}, 5*time.Second, 100*time.Millisecond, "expected delete event for np-2")
		},
	}
}

// ---- Active operation informer test case ----

func activeOperationInformerTestCase() informerTestCase {
	const subscriptionID = "00000000-0000-0000-0000-000000000003"

	newOperation := func(t *testing.T, opName string, status coreapi.ProvisioningState) *coreapi.Operation {
		t.Helper()
		operationID := mustParseResourceID(t,
			"/subscriptions/"+subscriptionID+
				"/providers/Microsoft.RedHatOpenShift/locations/eastus/hcpOperationStatuses/"+opName)
		externalID := mustParseResourceID(t,
			"/subscriptions/"+subscriptionID+
				"/resourceGroups/test-rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/test-cluster")
		resourceID := mustParseResourceID(t,
			"/subscriptions/"+subscriptionID+
				"/providers/Microsoft.RedHatOpenShift/hcpOperationStatuses/"+opName)
		now := time.Now().UTC()
		return &coreapi.Operation{
			CosmosMetadata: coreapi.CosmosMetadata{
				ResourceID:   resourceID,
				PartitionKey: strings.ToLower(resourceID.SubscriptionID),
			},
			OperationID:        operationID,
			ExternalID:         externalID,
			Request:            coreapi.OperationRequestCreate,
			Status:             status,
			StartTime:          now,
			LastTransitionTime: now,
		}
	}

	return informerTestCase{
		name: "activeOperation",
		seedDB: func(t *testing.T, ctx context.Context, mockResourcesDBClient *corecosmosstoragetesting.MockResourcesDBClient) {
			t.Helper()
			opCRUD := mockResourcesDBClient.Operations(subscriptionID)
			_, err := opCRUD.Create(ctx, newOperation(t, "op-1", coreapi.ProvisioningStateAccepted), nil)
			require.NoError(t, err)
			_, err = opCRUD.Create(ctx, newOperation(t, "op-2", coreapi.ProvisioningStateProvisioning), nil)
			require.NoError(t, err)
		},
		createInformer: func(mockResourcesDBClient *corecosmosstoragetesting.MockResourcesDBClient) cache.SharedIndexInformer {
			return NewActiveOperationInformerWithRelistDuration(mockResourcesDBClient.ResourcesGlobalListers().ActiveOperations(), mockResourcesDBClient, 1*time.Second)
		},
		expectedInitialAdds: 2,
		mutateDB: func(t *testing.T, ctx context.Context, mockResourcesDBClient *corecosmosstoragetesting.MockResourcesDBClient) {
			t.Helper()
			opCRUD := mockResourcesDBClient.Operations(subscriptionID)

			// Transition op-1 to succeeded (terminal) — the active operations
			// informer should see this as a deletion since it only tracks
			// non-terminal operations. Deep-copy the existing document so the
			// Replace carries the existing etag and instance version forward;
			// the crud_helpers PrepareForReplace check rejects fresh-built docs.
			existing, err := opCRUD.Get(ctx, "op-1")
			require.NoError(t, err)
			updated := existing.DeepCopy()
			updated.Status = coreapi.ProvisioningStateSucceeded
			_, err = opCRUD.Replace(ctx, updated, nil)
			require.NoError(t, err)

			// Add a new active operation op-3.
			_, err = opCRUD.Create(ctx, newOperation(t, "op-3", coreapi.ProvisioningStateAccepted), nil)
			require.NoError(t, err)
		},
		verifyMutationEvents: func(t *testing.T, tracker *objectEventTracker) {
			t.Helper()
			// op-1 transitioned to terminal state, so the active operations
			// lister no longer returns it — expect a delete event.
			require.Eventually(t, func() bool {
				return len(tracker.getDeleted()) >= 1
			}, 5*time.Second, 100*time.Millisecond, "expected delete event for op-1 (now terminal)")

			// Expect an add for op-3.
			require.Eventually(t, func() bool {
				for _, obj := range tracker.getAdded() {
					if op, ok := obj.(*coreapi.Operation); ok {
						if op.OperationID != nil && op.OperationID.Name == "op-3" {
							return true
						}
					}
				}
				return false
			}, 5*time.Second, 100*time.Millisecond, "expected add event for op-3")
		},
	}
}

// ---- Controller informer test case ----

func controllerInformerTestCase() informerTestCase {
	const (
		subscriptionID    = "00000000-0000-0000-0000-000000000004"
		resourceGroupName = "test-rg"
		clusterName       = "parent-cluster"
		nodePoolName      = "test-nodepool"
		externalAuthName  = "test-externalauth"
	)

	newClusterController := func(t *testing.T, name string) *coreapi.Controller {
		t.Helper()
		controllerResourceID := mustParseResourceID(t,
			"/subscriptions/"+subscriptionID+
				"/resourceGroups/"+resourceGroupName+
				"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/"+clusterName+
				"/hcpOpenShiftControllers/"+name)
		return &coreapi.Controller{
			CosmosMetadata: coreapi.CosmosMetadata{
				ResourceID:   controllerResourceID,
				PartitionKey: strings.ToLower(controllerResourceID.SubscriptionID),
			},
		}
	}

	newNodePoolController := func(t *testing.T, name string) *coreapi.Controller {
		t.Helper()
		controllerResourceID := mustParseResourceID(t,
			"/subscriptions/"+subscriptionID+
				"/resourceGroups/"+resourceGroupName+
				"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/"+clusterName+
				"/nodePools/"+nodePoolName+
				"/hcpOpenShiftControllers/"+name)
		return &coreapi.Controller{
			CosmosMetadata: coreapi.CosmosMetadata{
				ResourceID:   controllerResourceID,
				PartitionKey: strings.ToLower(controllerResourceID.SubscriptionID),
			},
		}
	}

	newExternalAuthController := func(t *testing.T, name string) *coreapi.Controller {
		t.Helper()
		controllerResourceID := mustParseResourceID(t,
			"/subscriptions/"+subscriptionID+
				"/resourceGroups/"+resourceGroupName+
				"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/"+clusterName+
				"/externalAuths/"+externalAuthName+
				"/hcpOpenShiftControllers/"+name)
		return &coreapi.Controller{
			CosmosMetadata: coreapi.CosmosMetadata{
				ResourceID:   controllerResourceID,
				PartitionKey: strings.ToLower(controllerResourceID.SubscriptionID),
			},
		}
	}

	return informerTestCase{
		name: "controller",
		seedDB: func(t *testing.T, ctx context.Context, mockResourcesDBClient *corecosmosstoragetesting.MockResourcesDBClient) {
			t.Helper()
			// Create the parent cluster.
			clusterResourceID := mustParseResourceID(t,
				"/subscriptions/"+subscriptionID+
					"/resourceGroups/"+resourceGroupName+
					"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/"+clusterName)
			internalID, err := metadataapi.NewInternalID("/api/clusters_mgmt/v1/clusters/" + clusterName)
			require.NoError(t, err)
			cluster := &coreapi.Cluster{
				CosmosMetadata: coreapi.CosmosMetadata{
					ResourceID:   clusterResourceID,
					PartitionKey: strings.ToLower(clusterResourceID.SubscriptionID),
				},
				TrackedResource: coreapi.TrackedResource{
					Resource: coreapi.Resource{
						ID:   clusterResourceID,
						Name: clusterName,
						Type: coreapi.ClusterResourceType.String(),
					},
					Location: "eastus",
				},
				ServiceProviderProperties: coreapi.ClusterServiceProviderProperties{
					ProvisioningState: coreapi.ProvisioningStateSucceeded,
					ClusterServiceID:  &internalID,
				},
			}
			_, err = mockResourcesDBClient.HCPClusters(subscriptionID, resourceGroupName).Create(ctx, cluster, nil)
			require.NoError(t, err)

			// Create a nodepool under the cluster.
			npResourceID := mustParseResourceID(t,
				"/subscriptions/"+subscriptionID+
					"/resourceGroups/"+resourceGroupName+
					"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/"+clusterName+
					"/nodePools/"+nodePoolName)
			np := &coreapi.NodePool{
				CosmosMetadata: coreapi.CosmosMetadata{ResourceID: npResourceID, PartitionKey: strings.ToLower(npResourceID.SubscriptionID)},
				TrackedResource: coreapi.TrackedResource{
					Resource: coreapi.Resource{
						ID:   npResourceID,
						Name: nodePoolName,
						Type: npResourceID.ResourceType.String(),
					},
				},
			}
			_, err = mockResourcesDBClient.HCPClusters(subscriptionID, resourceGroupName).NodePools(clusterName).Create(ctx, np, nil)
			require.NoError(t, err)

			// Create an externalauth under the cluster.
			eaResourceID := mustParseResourceID(t,
				"/subscriptions/"+subscriptionID+
					"/resourceGroups/"+resourceGroupName+
					"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/"+clusterName+
					"/externalAuths/"+externalAuthName)
			ea := &coreapi.ExternalAuth{
				CosmosMetadata: coreapi.CosmosMetadata{ResourceID: eaResourceID, PartitionKey: strings.ToLower(eaResourceID.SubscriptionID)},
				ProxyResource:  coreapi.NewProxyResource(eaResourceID),
			}
			_, err = mockResourcesDBClient.HCPClusters(subscriptionID, resourceGroupName).ExternalAuth(clusterName).Create(ctx, ea, nil)
			require.NoError(t, err)

			// Create controllers under the cluster, nodepool, and externalauth.
			clusterCtrlCRUD := mockResourcesDBClient.HCPClusters(subscriptionID, resourceGroupName).Controllers(clusterName)
			_, err = clusterCtrlCRUD.Create(ctx, newClusterController(t, "ctrl-cluster-1"), nil)
			require.NoError(t, err)
			_, err = clusterCtrlCRUD.Create(ctx, newClusterController(t, "ctrl-cluster-2"), nil)
			require.NoError(t, err)

			npCtrlCRUD := mockResourcesDBClient.HCPClusters(subscriptionID, resourceGroupName).NodePools(clusterName).Controllers(nodePoolName)
			_, err = npCtrlCRUD.Create(ctx, newNodePoolController(t, "ctrl-np"), nil)
			require.NoError(t, err)

			eaCtrlCRUD := mockResourcesDBClient.HCPClusters(subscriptionID, resourceGroupName).ExternalAuth(clusterName).Controllers(externalAuthName)
			_, err = eaCtrlCRUD.Create(ctx, newExternalAuthController(t, "ctrl-ea"), nil)
			require.NoError(t, err)
		},
		createInformer: func(mockResourcesDBClient *corecosmosstoragetesting.MockResourcesDBClient) cache.SharedIndexInformer {
			return NewControllerInformerWithRelistDuration(mockResourcesDBClient.ResourcesGlobalListers().Controllers(), mockResourcesDBClient, 1*time.Second)
		},
		expectedInitialAdds: 4,
		mutateDB: func(t *testing.T, ctx context.Context, mockResourcesDBClient *corecosmosstoragetesting.MockResourcesDBClient) {
			t.Helper()
			clusterCtrlCRUD := mockResourcesDBClient.HCPClusters(subscriptionID, resourceGroupName).Controllers(clusterName)

			// Add a new cluster controller.
			_, err := clusterCtrlCRUD.Create(ctx, newClusterController(t, "ctrl-cluster-3"), nil)
			require.NoError(t, err)

			// Delete a cluster controller.
			err = clusterCtrlCRUD.Delete(ctx, "ctrl-cluster-2")
			require.NoError(t, err)

			// Delete the nodepool controller.
			npCtrlCRUD := mockResourcesDBClient.HCPClusters(subscriptionID, resourceGroupName).NodePools(clusterName).Controllers(nodePoolName)
			err = npCtrlCRUD.Delete(ctx, "ctrl-np")
			require.NoError(t, err)
		},
		verifyMutationEvents: func(t *testing.T, tracker *objectEventTracker) {
			t.Helper()
			// Expect an add for ctrl-cluster-3.
			require.Eventually(t, func() bool {
				for _, obj := range tracker.getAdded() {
					if c, ok := obj.(*coreapi.Controller); ok {
						if c.ResourceID != nil && c.ResourceID.Name == "ctrl-cluster-3" {
							return true
						}
					}
				}
				return false
			}, 5*time.Second, 100*time.Millisecond, "expected add event for ctrl-cluster-3")

			// Expect a delete for ctrl-cluster-2.
			require.Eventually(t, func() bool {
				for _, obj := range tracker.getDeleted() {
					if c, ok := obj.(*coreapi.Controller); ok {
						if c.ResourceID != nil && c.ResourceID.Name == "ctrl-cluster-2" {
							return true
						}
					}
				}
				return false
			}, 5*time.Second, 100*time.Millisecond, "expected delete event for ctrl-cluster-2")

			// Expect a delete for ctrl-np.
			require.Eventually(t, func() bool {
				for _, obj := range tracker.getDeleted() {
					if c, ok := obj.(*coreapi.Controller); ok {
						if c.ResourceID != nil && c.ResourceID.Name == "ctrl-np" {
							return true
						}
					}
				}
				return false
			}, 5*time.Second, 100*time.Millisecond, "expected delete event for ctrl-np")
		},
	}
}

func TestListWatchWithoutWatchListSemantics(t *testing.T) {
	wrapper := &informerutils.ListWatchWithoutWatchListSemantics{}
	if !watchlist.DoesClientNotSupportWatchListSemantics(wrapper) {
		t.Error("expected DoesClientNotSupportWatchListSemantics to return true for our wrapper")
	}
}
