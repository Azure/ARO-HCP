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
	require.NoError(t, err)
	cluster := &coreapi.Cluster{}
	cluster.ID = clusterResourceID
	cluster.ServiceProviderProperties.ClusterUID = name
	record, err := billingapi.NewBillingRecord(cluster)
	require.NoError(t, err)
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
		require.NoError(t, db.BillingRecords(testSubscriptionID).Create(ctx, record))

		got, err := db.BillingRecords(testSubscriptionID).Get(ctx, "uid-1")
		require.NoError(t, err)
		require.Equal(t, "uid-1", got.ExistingCosmosUID)
		require.Equal(t, "sub-1", got.GetPartitionKey())
		require.EqualValues(t, 1, got.InstanceVersion)
		require.NotEmpty(t, got.CosmosETag)
		require.NotZero(t, got.CosmosTimestamp, "like Cosmos, the store sets _ts")
		require.Empty(t, record.CosmosETag, "the caller's record is not changed")
		require.Zero(t, record.CosmosTimestamp, "the caller's record is not changed")

		err = db.BillingRecords(testSubscriptionID).Create(ctx, newTestRecord(t, "uid-1"))
		require.True(t, cosmosstorageutils.IsConflictError(err), "%v", err)
	})

	t.Run("create rejects incomplete records", func(t *testing.T) {
		db := NewMockBillingDBClient()
		require.Error(t, db.BillingRecords(testSubscriptionID).Create(ctx, nil))
		require.Error(t, db.BillingRecords(testSubscriptionID).Create(ctx, &billingapi.BillingRecord{}))
		withoutCluster := newTestRecord(t, "uid-1")
		withoutCluster.ClusterResourceID = nil
		require.Error(t, db.BillingRecords(testSubscriptionID).Create(ctx, withoutCluster))
		require.Empty(t, db.GetBillingRecords())
	})

	t.Run("records are scoped to their subscription", func(t *testing.T) {
		db := NewMockBillingDBClient()
		require.NoError(t, db.BillingRecords(testSubscriptionID).Create(ctx, newTestRecord(t, "uid-1")))

		_, err := db.BillingRecords("SUB-1").Get(ctx, "uid-1")
		require.NoError(t, err, "subscriptions match without regard to case, like the lowercased partition key")
		_, err = db.BillingRecords("other").Get(ctx, "uid-1")
		require.True(t, cosmosstorageutils.IsNotFoundError(err), "%v", err)
		var patch billingcosmosstorage.BillingRecordPatch
		patch.SetDeletionTime(cutoff)
		require.True(t, cosmosstorageutils.IsNotFoundError(db.BillingRecords("other").Patch(ctx, "uid-1", patch)))
		require.True(t, cosmosstorageutils.IsNotFoundError(db.BillingRecords("other").Delete(ctx, "uid-1")))
	})

	t.Run("patch applies the changes, gives a new ETag and _ts, and rejects closed records", func(t *testing.T) {
		db := NewMockBillingDBClient()
		crud := db.BillingRecords(testSubscriptionID)
		require.NoError(t, crud.Create(ctx, newTestRecord(t, "uid-1")))
		// GetBillingRecords returns the stored records, so this backdates the last save.
		db.GetBillingRecords()["uid-1"].CosmosTimestamp = 1
		before, err := crud.Get(ctx, "uid-1")
		require.NoError(t, err)

		var patch billingcosmosstorage.BillingRecordPatch
		patch.SetDeletionTime(cutoff)
		require.NoError(t, crud.Patch(ctx, "uid-1", patch))
		after, err := crud.Get(ctx, "uid-1")
		require.NoError(t, err)
		require.Equal(t, &cutoff, after.DeletionTime)
		require.NotEqual(t, before.CosmosETag, after.CosmosETag)
		require.Greater(t, after.CosmosTimestamp, before.CosmosTimestamp)

		err = crud.Patch(ctx, "uid-1", patch)
		require.True(t, cosmosstorageutils.IsPreconditionFailedError(err), "%v", err)
		unchanged, err := crud.Get(ctx, "uid-1")
		require.NoError(t, err)
		require.Equal(t, after.CosmosETag, unchanged.CosmosETag, "a rejected patch changes nothing")
		require.Equal(t, after.CosmosTimestamp, unchanged.CosmosTimestamp, "a rejected patch changes nothing")

		require.True(t, cosmosstorageutils.IsNotFoundError(crud.Patch(ctx, "missing", patch)))
	})

	t.Run("patch refuses a patch that cannot be encoded and leaves the record unchanged", func(t *testing.T) {
		db := NewMockBillingDBClient()
		crud := db.BillingRecords(testSubscriptionID)
		require.NoError(t, crud.Create(ctx, newTestRecord(t, "uid-1")))
		before, err := crud.Get(ctx, "uid-1")
		require.NoError(t, err)

		var patch billingcosmosstorage.BillingRecordPatch
		patch.SetDeletionTime(time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC))
		require.Error(t, crud.Patch(ctx, "uid-1", patch))
		after, err := crud.Get(ctx, "uid-1")
		require.NoError(t, err)
		require.Equal(t, before, after)
	})

	t.Run("patching the active records of a cluster", func(t *testing.T) {
		db := NewMockBillingDBClient()
		crud := db.BillingRecords(testSubscriptionID)
		active, closed := newTestRecord(t, "active"), newTestRecord(t, "closed")
		earlier := cutoff.Add(-time.Hour)
		closed.DeletionTime = &earlier
		require.NoError(t, crud.Create(ctx, active))
		require.NoError(t, crud.Create(ctx, closed))

		var patch billingcosmosstorage.BillingRecordPatch
		patch.SetDeletionTime(cutoff)
		require.NoError(t, crud.PatchActiveForCluster(ctx, active.ClusterResourceID, patch))
		require.Equal(t, &cutoff, db.GetBillingRecords()["active"].DeletionTime)
		require.Equal(t, &earlier, db.GetBillingRecords()["closed"].DeletionTime, "closed records keep their cutoff")

		err := crud.PatchActiveForCluster(ctx, active.ClusterResourceID, patch)
		require.True(t, cosmosstorageutils.IsNotFoundError(err), "no active records left: %v", err)
	})

	t.Run("lists return copies", func(t *testing.T) {
		db := NewMockBillingDBClient()
		crud := db.BillingRecords(testSubscriptionID)
		require.NoError(t, crud.Create(ctx, newTestRecord(t, "uid-1")))

		active, err := crud.ListActive(ctx)
		require.NoError(t, err)
		require.Len(t, active, 1)
		active[0].Location = "changed"
		iter, err := db.BillingGlobalListers().BillingRecords().List(ctx, nil)
		require.NoError(t, err)
		for name, record := range iter.Items(ctx) {
			require.Equal(t, "uid-1", name)
			record.Location = "changed"
		}
		require.Empty(t, db.GetBillingRecords()["uid-1"].Location)
	})

	t.Run("delete removes the record", func(t *testing.T) {
		db := NewMockBillingDBClient()
		crud := db.BillingRecords(testSubscriptionID)
		require.NoError(t, crud.Create(ctx, newTestRecord(t, "uid-1")))
		require.NoError(t, crud.Delete(ctx, "uid-1"))
		_, err := crud.Get(ctx, "uid-1")
		require.True(t, cosmosstorageutils.IsNotFoundError(err), "%v", err)
		require.True(t, cosmosstorageutils.IsNotFoundError(crud.Delete(ctx, "uid-1")))
	})
}
