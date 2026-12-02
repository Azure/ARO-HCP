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

package billingcosmosstoragetesting

import (
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/billingapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/billingcosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
)

const testSubscriptionID = "sub-1"

func newTestRecord(t *testing.T, name string) *billingapi.BillingRecord {
	t.Helper()
	clusterResourceID, err := azcorearm.ParseResourceID("/subscriptions/" + testSubscriptionID + "/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster")
	require.NoError(t, err, "parsing the test cluster resource ID")
	cluster := &coreapi.Cluster{}
	cluster.ID = clusterResourceID
	cluster.ServiceProviderProperties.ClusterUID = name
	record, err := billingapi.NewBillingRecord(cluster)
	require.NoError(t, err, "building the test billing record")
	record.CreationTime = time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	return record
}

// The mock stores records the way the billing client reads them back from
// Cosmos and follows the client's rules for writes.
func TestMockBillingDBClient(t *testing.T) {
	ctx := t.Context()
	cutoff := time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)

	t.Run("create stores a copy with the metadata of a read", func(t *testing.T) {
		db := NewMockBillingDBClient()
		record := newTestRecord(t, "uid-1")
		require.NoError(t, db.BillingRecords(testSubscriptionID).Create(ctx, record), "creating the record")

		got, err := db.BillingRecords(testSubscriptionID).Get(ctx, "uid-1")
		require.NoError(t, err, "reading the record back")
		require.Empty(t, cmp.Diff("uid-1", got.ExistingCosmosUID), "the stored record must remember its document ID, as a read does")
		require.Empty(t, cmp.Diff("sub-1", got.GetPartitionKey()), "the stored record must have the lowercased subscription as its partition key")
		require.Empty(t, cmp.Diff(int64(1), got.InstanceVersion), "a new record must be at instance version 1")
		require.NotEmpty(t, got.CosmosETag, "like Cosmos, the store must give the record an ETag")
		require.NotZero(t, got.CosmosTimestamp, "like Cosmos, the store sets _ts")
		require.Empty(t, record.CosmosETag, "the caller's record is not changed")
		require.Zero(t, record.CosmosTimestamp, "the caller's record is not changed")

		err = db.BillingRecords(testSubscriptionID).Create(ctx, newTestRecord(t, "uid-1"))
		require.True(t, cosmosstorageutils.IsConflictError(err), "creating a second record with the same name must conflict, got %v", err)
	})

	t.Run("create rejects incomplete records", func(t *testing.T) {
		db := NewMockBillingDBClient()
		require.Error(t, db.BillingRecords(testSubscriptionID).Create(ctx, nil), "a nil record must be refused")
		require.Error(t, db.BillingRecords(testSubscriptionID).Create(ctx, &billingapi.BillingRecord{}), "a record without a resource ID must be refused")
		withoutCluster := newTestRecord(t, "uid-1")
		withoutCluster.ClusterResourceID = nil
		require.Error(t, db.BillingRecords(testSubscriptionID).Create(ctx, withoutCluster), "a record without a cluster resource ID must be refused")
		require.Empty(t, db.GetBillingRecords(), "refused records must not be stored")
	})

	t.Run("records are scoped to their subscription", func(t *testing.T) {
		db := NewMockBillingDBClient()
		require.NoError(t, db.BillingRecords(testSubscriptionID).Create(ctx, newTestRecord(t, "uid-1")), "creating the record")

		_, err := db.BillingRecords("SUB-1").Get(ctx, "uid-1")
		require.NoError(t, err, "subscriptions match without regard to case, like the lowercased partition key")
		_, err = db.BillingRecords("other").Get(ctx, "uid-1")
		require.True(t, cosmosstorageutils.IsNotFoundError(err), "another subscription must not find the record, got %v", err)
		var patch billingcosmosstorage.BillingRecordPatch
		patch.SetDeletionTime(cutoff)
		require.True(t, cosmosstorageutils.IsNotFoundError(db.BillingRecords("other").Patch(ctx, "uid-1", patch)), "another subscription must not patch the record")
		require.True(t, cosmosstorageutils.IsNotFoundError(db.BillingRecords("other").Delete(ctx, "uid-1")), "another subscription must not delete the record")
	})

	t.Run("patch applies the changes, gives a new ETag and _ts, and rejects closed records", func(t *testing.T) {
		db := NewMockBillingDBClient()
		crud := db.BillingRecords(testSubscriptionID)
		require.NoError(t, crud.Create(ctx, newTestRecord(t, "uid-1")), "creating the record")
		// GetBillingRecords returns the stored records, so this backdates the last save.
		db.GetBillingRecords()["uid-1"].CosmosTimestamp = 1
		before, err := crud.Get(ctx, "uid-1")
		require.NoError(t, err, "reading the record before the patch")

		var patch billingcosmosstorage.BillingRecordPatch
		patch.SetDeletionTime(cutoff)
		require.NoError(t, crud.Patch(ctx, "uid-1", patch), "patching the record")
		after, err := crud.Get(ctx, "uid-1")
		require.NoError(t, err, "reading the record after the patch")
		require.Empty(t, cmp.Diff(&cutoff, after.DeletionTime), "the patch must set the deletion time")
		require.NotEqual(t, before.CosmosETag, after.CosmosETag, "a patch must give the record a new ETag")
		require.Greater(t, after.CosmosTimestamp, before.CosmosTimestamp, "a patch must give the record a newer _ts")

		err = crud.Patch(ctx, "uid-1", patch)
		require.True(t, cosmosstorageutils.IsPreconditionFailedError(err), "patching a closed record must fail with 412, got %v", err)
		unchanged, err := crud.Get(ctx, "uid-1")
		require.NoError(t, err, "reading the record after the refused patch")
		require.Empty(t, cmp.Diff(after.CosmosETag, unchanged.CosmosETag), "a rejected patch changes nothing")
		require.Empty(t, cmp.Diff(after.CosmosTimestamp, unchanged.CosmosTimestamp), "a rejected patch changes nothing")

		require.True(t, cosmosstorageutils.IsNotFoundError(crud.Patch(ctx, "missing", patch)), "patching a missing record must be not found")
	})

	t.Run("patch refuses a patch that cannot be encoded and leaves the record unchanged", func(t *testing.T) {
		db := NewMockBillingDBClient()
		crud := db.BillingRecords(testSubscriptionID)
		require.NoError(t, crud.Create(ctx, newTestRecord(t, "uid-1")), "creating the record")
		before, err := crud.Get(ctx, "uid-1")
		require.NoError(t, err, "reading the record before the patch")

		var patch billingcosmosstorage.BillingRecordPatch
		patch.SetDeletionTime(time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC))
		require.Error(t, crud.Patch(ctx, "uid-1", patch), "a patch that cannot be encoded must be refused")
		after, err := crud.Get(ctx, "uid-1")
		require.NoError(t, err, "reading the record after the refused patch")
		require.Empty(t, cmp.Diff(before, after, cmp.AllowUnexported(azcorearm.ResourceID{}, azcorearm.ResourceType{})), "a refused patch must leave the record unchanged")
	})

	t.Run("patching the active records of a cluster", func(t *testing.T) {
		db := NewMockBillingDBClient()
		crud := db.BillingRecords(testSubscriptionID)
		active, closed := newTestRecord(t, "active"), newTestRecord(t, "closed")
		earlier := cutoff.Add(-time.Hour)
		closed.DeletionTime = &earlier
		require.NoError(t, crud.Create(ctx, active), "creating the active record")
		require.NoError(t, crud.Create(ctx, closed), "creating the closed record")

		var patch billingcosmosstorage.BillingRecordPatch
		patch.SetDeletionTime(cutoff)
		require.NoError(t, crud.PatchActiveForCluster(ctx, active.ClusterResourceID, patch), "patching the cluster's active records")
		require.Empty(t, cmp.Diff(&cutoff, db.GetBillingRecords()["active"].DeletionTime), "the cluster's active record must get the cutoff")
		require.Empty(t, cmp.Diff(&earlier, db.GetBillingRecords()["closed"].DeletionTime), "closed records keep their cutoff")

		err := crud.PatchActiveForCluster(ctx, active.ClusterResourceID, patch)
		require.True(t, cosmosstorageutils.IsNotFoundError(err), "no active records left: %v", err)
	})

	t.Run("lists return copies", func(t *testing.T) {
		db := NewMockBillingDBClient()
		crud := db.BillingRecords(testSubscriptionID)
		require.NoError(t, crud.Create(ctx, newTestRecord(t, "uid-1")), "creating the record")

		active, err := crud.ListActive(ctx)
		require.NoError(t, err, "listing the active records")
		require.Len(t, active, 1, "the one active record must be listed")
		active[0].Location = "changed"
		iter, err := db.BillingGlobalListers().BillingRecords().List(ctx, nil)
		require.NoError(t, err, "starting the global listing")
		for name, record := range iter.Items(ctx) {
			require.Empty(t, cmp.Diff("uid-1", name), "the global listing must return the stored record")
			record.Location = "changed"
		}
		require.Empty(t, db.GetBillingRecords()["uid-1"].Location, "changing listed records must not change the stored ones")
	})

	t.Run("delete removes the record", func(t *testing.T) {
		db := NewMockBillingDBClient()
		crud := db.BillingRecords(testSubscriptionID)
		require.NoError(t, crud.Create(ctx, newTestRecord(t, "uid-1")), "creating the record")
		require.NoError(t, crud.Delete(ctx, "uid-1"), "deleting the record")
		_, err := crud.Get(ctx, "uid-1")
		require.True(t, cosmosstorageutils.IsNotFoundError(err), "a deleted record must be not found, got %v", err)
		require.True(t, cosmosstorageutils.IsNotFoundError(crud.Delete(ctx, "uid-1")), "deleting a missing record must be not found")
	})
}
