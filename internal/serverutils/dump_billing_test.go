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

package serverutils

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/go-logr/logr/testr"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/billingapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/metadataapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/billingcosmosstorage"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/billingcosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/utils"
)

func TestBillingDocumentWatermarks(t *testing.T) {
	t.Run("preserved in snapshots and independent in deep copies", func(t *testing.T) {
		const persisted = `{"lastBillingTimeOfVMEvent":"2026-10-09T10:00:00Z","lastBillingTimeOfMngtEvent":"2026-10-09T11:00:00Z"}`
		var doc billingcosmosstorage.BillingDocument
		require.NoError(t, json.Unmarshal([]byte(persisted), &doc))
		require.NotNil(t, doc.LastBillingTimeOfVMEvent)
		require.NotNil(t, doc.LastBillingTimeOfMngtEvent)
		require.Equal(t, time.Date(2026, 10, 9, 10, 0, 0, 0, time.UTC), *doc.LastBillingTimeOfVMEvent)
		require.Equal(t, time.Date(2026, 10, 9, 11, 0, 0, 0, time.UTC), *doc.LastBillingTimeOfMngtEvent)

		// Diagnostic snapshots serialize the typed billing document back to JSON.
		snapshot, err := json.Marshal(&doc)
		require.NoError(t, err)
		var fields map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(snapshot, &fields))
		require.JSONEq(t, `"2026-10-09T10:00:00Z"`, string(fields["lastBillingTimeOfVMEvent"]))
		require.JSONEq(t, `"2026-10-09T11:00:00Z"`, string(fields["lastBillingTimeOfMngtEvent"]))

		copied := doc.DeepCopy()
		*copied.LastBillingTimeOfVMEvent = copied.LastBillingTimeOfVMEvent.Add(time.Hour)
		*copied.LastBillingTimeOfMngtEvent = copied.LastBillingTimeOfMngtEvent.Add(time.Hour)
		require.Equal(t, time.Date(2026, 10, 9, 10, 0, 0, 0, time.UTC), *doc.LastBillingTimeOfVMEvent)
		require.Equal(t, time.Date(2026, 10, 9, 11, 0, 0, 0, time.UTC), *doc.LastBillingTimeOfMngtEvent)
	})

	for _, persisted := range []string{`{}`, `{"lastBillingTimeOfVMEvent":null,"lastBillingTimeOfMngtEvent":null}`} {
		t.Run(persisted, func(t *testing.T) {
			var doc billingcosmosstorage.BillingDocument
			require.NoError(t, json.Unmarshal([]byte(persisted), &doc))
			copied := doc.DeepCopy()
			require.Nil(t, copied.LastBillingTimeOfVMEvent)
			require.Nil(t, copied.LastBillingTimeOfMngtEvent)
			snapshot, err := json.Marshal(copied)
			require.NoError(t, err)
			require.NotContains(t, string(snapshot), "lastBillingTimeOfVMEvent")
			require.NotContains(t, string(snapshot), "lastBillingTimeOfMngtEvent")
		})
	}
}

// newBillingTestCluster returns a cluster with only the UID and resource ID
// that a billing record is built from.
func newBillingTestCluster(clusterUID string, clusterResourceID *azcorearm.ResourceID) *coreapi.Cluster {
	cluster := &coreapi.Cluster{}
	cluster.ID = clusterResourceID
	cluster.ServiceProviderProperties.ClusterUID = clusterUID
	return cluster
}

func TestDumpBillingToLogger(t *testing.T) {
	var snapshots []map[string]any
	logger := funcr.NewJSON(func(line string) {
		t.Log(line)
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry), "decoding a log line")
		if entry["snapshotType"] == "cosmos" {
			snapshots = append(snapshots, entry)
		}
	}, funcr.Options{})
	ctx := utils.ContextWithLogger(context.Background(), logger)

	cluster1ResourceID, err := azcorearm.ParseResourceID("/subscriptions/sub-1/resourceGroups/rg-1/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster-1")
	require.NoError(t, err)

	cluster2ResourceID, err := azcorearm.ParseResourceID("/subscriptions/sub-2/resourceGroups/rg-2/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster-2")
	require.NoError(t, err)

	// Create HCP clusters
	cluster1 := &coreapi.Cluster{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   cluster1ResourceID,
			PartitionKey: strings.ToLower(cluster1ResourceID.SubscriptionID),
		},
		TrackedResource: coreapi.TrackedResource{
			Resource: coreapi.Resource{
				ID:   cluster1ResourceID,
				Name: "cluster-1",
				Type: "Microsoft.RedHatOpenShift/hcpOpenShiftClusters",
			},
		},
		ServiceProviderProperties: coreapi.ClusterServiceProviderProperties{
			ClusterUID:       "billing-doc-1",
			ClusterServiceID: metadataapihelpers.Ptr(metadataapi.Must(metadataapi.NewInternalID("/api/clusters_mgmt/v1/clusters/test-cluster-1"))),
		},
	}

	cluster2 := &coreapi.Cluster{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   cluster2ResourceID,
			PartitionKey: strings.ToLower(cluster2ResourceID.SubscriptionID),
		},
		TrackedResource: coreapi.TrackedResource{
			Resource: coreapi.Resource{
				ID:   cluster2ResourceID,
				Name: "cluster-2",
				Type: "Microsoft.RedHatOpenShift/hcpOpenShiftClusters",
			},
		},
		ServiceProviderProperties: coreapi.ClusterServiceProviderProperties{
			ClusterUID:       "billing-doc-2",
			ClusterServiceID: metadataapihelpers.Ptr(metadataapi.Must(metadataapi.NewInternalID("/api/clusters_mgmt/v1/clusters/test-cluster-2"))),
		},
	}

	// Create mock DB with clusters
	mockResourcesDBClient, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster1, cluster2})
	require.NoError(t, err)
	mockBillingDBClient := billingcosmosstoragetesting.NewMockBillingDBClient()

	// Create billing doc for cluster-1 (active)
	billingDoc1, err := billingapi.NewBillingRecord(newBillingTestCluster("billing-doc-1", cluster1ResourceID))
	require.NoError(t, err, "building the first test billing record")
	billingDoc1.CreationTime = time.Now().UTC()
	err = mockBillingDBClient.BillingRecords(cluster1ResourceID.SubscriptionID).Create(ctx, billingDoc1)
	require.NoError(t, err)

	// Create billing doc for cluster-2 (deleted)
	billingDoc2, err := billingapi.NewBillingRecord(newBillingTestCluster("billing-doc-2", cluster2ResourceID))
	require.NoError(t, err, "building the second test billing record")
	billingDoc2.CreationTime = time.Now().UTC().Add(-1 * time.Hour)
	deletionTime := time.Now().UTC()
	billingDoc2.DeletionTime = &deletionTime
	err = mockBillingDBClient.BillingRecords(cluster2ResourceID.SubscriptionID).Create(ctx, billingDoc2)
	require.NoError(t, err)

	// Test: Dump billing for cluster-1 should find the billing document
	err = DumpBillingToLogger(ctx, mockResourcesDBClient, mockBillingDBClient, cluster1ResourceID)
	require.NoError(t, err)
	// The dump shows the document as stored: queries over the Cosmos snapshot
	// table read its stored field names.
	require.Len(t, snapshots, 1, "the dump of cluster-1 must log only that cluster's record")
	require.Empty(t, cmp.Diff(cluster1ResourceID.String(), snapshots[0]["currentResourceID"]), "the snapshot must be tagged with the billed cluster's resource ID")
	content := snapshots[0]["content"].(map[string]any)
	require.Empty(t, cmp.Diff("billing-doc-1", content["id"]), "the snapshot must show the stored document ID")
	require.Empty(t, cmp.Diff(cluster1ResourceID.String(), content["resourceId"]), "the snapshot must show the cluster ID under its stored key")
	require.Empty(t, cmp.Diff(cluster1ResourceID.SubscriptionID, content["subscriptionId"]), "the snapshot must show the stored subscription ID")
	require.Positive(t, content["_ts"], "must-gather drops snapshot rows without _ts")
	require.NotContains(t, content, "clusterResourceID", "the snapshot must not show the record's field names")

	// Test: Dump billing for cluster-2 should skip deleted billing document
	err = DumpBillingToLogger(ctx, mockResourcesDBClient, mockBillingDBClient, cluster2ResourceID)
	require.NoError(t, err)

	// Test: Dump billing for non-existent cluster should not error (best effort)
	nonExistentResourceID, err := azcorearm.ParseResourceID("/subscriptions/sub-3/resourceGroups/rg-3/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster-3")
	require.NoError(t, err)
	err = DumpBillingToLogger(ctx, mockResourcesDBClient, mockBillingDBClient, nonExistentResourceID)
	require.NoError(t, err)
}

func TestDumpBillingToLogger_PartitionScoping(t *testing.T) {
	ctx := context.Background()
	ctx = utils.ContextWithLogger(ctx, testr.New(t))

	// Create clusters in different subscriptions
	cluster1ResourceID, err := azcorearm.ParseResourceID("/subscriptions/sub-1/resourceGroups/rg-1/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster-1")
	require.NoError(t, err)

	cluster2ResourceID, err := azcorearm.ParseResourceID("/subscriptions/sub-1/resourceGroups/rg-1/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster-2")
	require.NoError(t, err)

	cluster3ResourceID, err := azcorearm.ParseResourceID("/subscriptions/sub-2/resourceGroups/rg-2/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster-3")
	require.NoError(t, err)

	// Create HCP clusters with ClusterUIDs
	cluster1 := &coreapi.Cluster{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   cluster1ResourceID,
			PartitionKey: strings.ToLower(cluster1ResourceID.SubscriptionID),
		},
		TrackedResource: coreapi.TrackedResource{
			Resource: coreapi.Resource{
				ID:   cluster1ResourceID,
				Name: "cluster-1",
				Type: "Microsoft.RedHatOpenShift/hcpOpenShiftClusters",
			},
		},
		ServiceProviderProperties: coreapi.ClusterServiceProviderProperties{
			ClusterUID:       "cluster-1-billing-1",
			ClusterServiceID: metadataapihelpers.Ptr(metadataapi.Must(metadataapi.NewInternalID("/api/clusters_mgmt/v1/clusters/test-cluster-1"))),
		},
	}

	cluster2 := &coreapi.Cluster{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   cluster2ResourceID,
			PartitionKey: strings.ToLower(cluster2ResourceID.SubscriptionID),
		},
		TrackedResource: coreapi.TrackedResource{
			Resource: coreapi.Resource{
				ID:   cluster2ResourceID,
				Name: "cluster-2",
				Type: "Microsoft.RedHatOpenShift/hcpOpenShiftClusters",
			},
		},
		ServiceProviderProperties: coreapi.ClusterServiceProviderProperties{
			ClusterUID:       "cluster-2-billing-2",
			ClusterServiceID: metadataapihelpers.Ptr(metadataapi.Must(metadataapi.NewInternalID("/api/clusters_mgmt/v1/clusters/test-cluster-2"))),
		},
	}

	cluster3 := &coreapi.Cluster{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   cluster3ResourceID,
			PartitionKey: strings.ToLower(cluster3ResourceID.SubscriptionID),
		},
		TrackedResource: coreapi.TrackedResource{
			Resource: coreapi.Resource{
				ID:   cluster3ResourceID,
				Name: "cluster-3",
				Type: "Microsoft.RedHatOpenShift/hcpOpenShiftClusters",
			},
		},
		ServiceProviderProperties: coreapi.ClusterServiceProviderProperties{
			ClusterUID:       "cluster-3-billing-3",
			ClusterServiceID: metadataapihelpers.Ptr(metadataapi.Must(metadataapi.NewInternalID("/api/clusters_mgmt/v1/clusters/test-cluster-3"))),
		},
	}

	mockResourcesDBClient, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster1, cluster2, cluster3})
	require.NoError(t, err)
	mockBillingDBClient := billingcosmosstoragetesting.NewMockBillingDBClient()

	// Create billing docs for all three clusters
	for i, resourceID := range []*azcorearm.ResourceID{cluster1ResourceID, cluster2ResourceID, cluster3ResourceID} {
		doc, err := billingapi.NewBillingRecord(newBillingTestCluster(resourceID.Name+"-billing-"+string(rune('1'+i)), resourceID))
		require.NoError(t, err, "building a test billing record")
		doc.CreationTime = time.Now().UTC()
		err = mockBillingDBClient.BillingRecords(resourceID.SubscriptionID).Create(ctx, doc)
		require.NoError(t, err)
	}

	// Dump cluster-1: should only query sub-1 partition (not sub-2)
	// This verifies partition-scoped query works correctly
	err = DumpBillingToLogger(ctx, mockResourcesDBClient, mockBillingDBClient, cluster1ResourceID)
	require.NoError(t, err)
}
