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

package billingcosmosstorage

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/billingapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
)

const testClusterResourceIDString = "/subscriptions/0F1E2D3C-AAAA-4BBB-8CCC-000000000001/resourceGroups/customer-rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/my-cluster"

// Converting a stored document to a record and back must reproduce the stored
// JSON exactly, so moving controllers onto BillingRecord cannot change data.
func TestBillingDocumentRecordRoundTripPreservesStoredJSON(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stored string
	}{
		{
			name: "active cluster without watermarks",
			stored: `{
				"id": "cluster-uid-1",
				"_etag": "\"etag-1\"",
				"creationTime": "2026-10-01T12:00:00Z",
				"location": "eastus",
				"tenantId": "tenant-1",
				"subscriptionId": "0F1E2D3C-AAAA-4BBB-8CCC-000000000001",
				"resourceId": "` + testClusterResourceIDString + `",
				"managedResourceGroup": "/subscriptions/0F1E2D3C-AAAA-4BBB-8CCC-000000000001/resourceGroups/managed-rg"
			}`,
		},
		{
			name: "deleted orphan with both watermarks",
			stored: `{
				"id": "cluster-uid-2",
				"_etag": "\"etag-2\"",
				"creationTime": "2026-10-01T12:00:00Z",
				"deletionTime": "2026-10-03T12:00:00Z",
				"orphanedSince": "2026-10-02T12:00:00Z",
				"lastBillingTimeOfVMEvent": "2026-10-03T11:00:00Z",
				"lastBillingTimeOfMngtEvent": "2026-10-03T12:00:00Z",
				"location": "westeurope",
				"tenantId": "tenant-2",
				"subscriptionId": "0F1E2D3C-AAAA-4BBB-8CCC-000000000001",
				"resourceId": "` + testClusterResourceIDString + `",
				"managedResourceGroup": "/subscriptions/0F1E2D3C-AAAA-4BBB-8CCC-000000000001/resourceGroups/managed-rg"
			}`,
		},
		{
			name: "missing cluster resource ID",
			stored: `{
				"id": "cluster-uid-3",
				"creationTime": "2026-10-01T12:00:00Z",
				"location": "eastus",
				"subscriptionId": "sub-3"
			}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var doc billingDocument
			require.NoError(t, json.Unmarshal([]byte(tc.stored), &doc))

			record, err := billingDocumentToRecord(&doc)
			require.NoError(t, err)
			roundTripped, err := billingRecordToDocument(record)
			require.NoError(t, err)

			got, err := json.Marshal(roundTripped)
			require.NoError(t, err)
			require.JSONEq(t, tc.stored, string(got))
		})
	}
}

func TestBillingDocumentToRecordMapsIdentity(t *testing.T) {
	clusterResourceID, err := azcorearm.ParseResourceID(testClusterResourceIDString)
	require.NoError(t, err)
	deletionTime := time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)

	doc := newBillingDocument("cluster-uid", clusterResourceID)
	doc.CosmosETag = azcore.ETag("etag")
	doc.DeletionTime = &deletionTime
	doc.CosmosTimestamp = 1788199837

	record, err := billingDocumentToRecord(doc)
	require.NoError(t, err)

	require.Equal(t, "/subscriptions/0F1E2D3C-AAAA-4BBB-8CCC-000000000001/providers/Microsoft.RedHatOpenShift/billingRecords/cluster-uid", record.ResourceID.String())
	require.Equal(t, "0f1e2d3c-aaaa-4bbb-8ccc-000000000001", record.PartitionKey, "partition key must be the lowercased subscription ID")
	require.Equal(t, "cluster-uid", record.ExistingCosmosUID)
	require.Equal(t, azcore.ETag("etag"), record.CosmosETag)
	require.Equal(t, int64(1), record.InstanceVersion)
	require.Equal(t, int64(1788199837), record.CosmosTimestamp, "record must keep the time Cosmos last saved the document")
	require.Equal(t, testClusterResourceIDString, record.ClusterResourceID.String())
	require.NotSame(t, doc.ResourceID, record.ClusterResourceID, "record must not share the document's resource ID")

	*record.DeletionTime = deletionTime.Add(time.Hour)
	require.Equal(t, deletionTime, *doc.DeletionTime, "changing the record must not change the document")
}

func TestBillingDocumentToRecordRequiresDocumentIdentity(t *testing.T) {
	for _, tc := range []struct {
		name string
		doc  *billingDocument
	}{
		{name: "missing ID", doc: &billingDocument{SubscriptionID: "sub"}},
		{name: "missing subscription", doc: &billingDocument{BaseDocument: cosmosstorageutils.BaseDocument{ID: "cluster-uid"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := billingDocumentToRecord(tc.doc)
			require.Error(t, err)
		})
	}
}

func TestBillingRecordToDocumentRequiresAResourceID(t *testing.T) {
	_, err := billingRecordToDocument(&billingapi.BillingRecord{})
	require.Error(t, err, "a record without a resource ID cannot be stored")
}

// Azure resource IDs ignore letter case, so a billing record ID in other letter
// case is still accepted.
func TestBillingRecordToDocumentIgnoresLetterCase(t *testing.T) {
	resourceID, err := azcorearm.ParseResourceID("/SUBSCRIPTIONS/0F1E2D3C-AAAA-4BBB-8CCC-000000000001/PROVIDERS/MICROSOFT.REDHATOPENSHIFT/BILLINGRECORDS/uid-1")
	require.NoError(t, err)
	record := &billingapi.BillingRecord{}
	record.ResourceID = resourceID
	doc, err := billingRecordToDocument(record)
	require.NoError(t, err)
	require.Equal(t, "uid-1", doc.ID)
	require.Equal(t, "0F1E2D3C-AAAA-4BBB-8CCC-000000000001", doc.SubscriptionID)
}

func TestBillingRecordToDocumentLeavesOutCosmosTimestamp(t *testing.T) {
	resourceID, err := storedRecordResourceID("0F1E2D3C-AAAA-4BBB-8CCC-000000000001", "cluster-uid")
	require.NoError(t, err)
	record := &billingapi.BillingRecord{CosmosTimestamp: 1788199837}
	record.ResourceID = resourceID

	doc, err := billingRecordToDocument(record)
	require.NoError(t, err)
	stored, err := json.Marshal(doc)
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(stored, &fields))
	require.NotContains(t, fields, "_ts", "Cosmos DB sets _ts itself when it saves a document")
}

func TestBillingConversionsRejectNil(t *testing.T) {
	_, err := billingDocumentToRecord(nil)
	require.ErrorContains(t, err, "billing document is nil")

	_, err = billingRecordToDocument(nil)
	require.ErrorContains(t, err, "billing record is nil")
}

// A stored document's record ID comes from its own "subscriptionId" and "id".
// For a document that ARO-HCP created, they are its cluster's subscription and
// UID, so the record reads back with the ID it was created with.
func TestStoredRecordResourceID(t *testing.T) {
	clusterResourceID, err := azcorearm.ParseResourceID("/subscriptions/sub-1/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/my-cluster")
	require.NoError(t, err)
	cluster := &coreapi.Cluster{}
	cluster.ID = clusterResourceID
	cluster.ServiceProviderProperties.ClusterUID = "cluster-uid"
	created, err := billingapi.NewBillingRecordResourceID(cluster)
	require.NoError(t, err)

	stored, err := storedRecordResourceID("sub-1", "cluster-uid")
	require.NoError(t, err)
	require.Equal(t, created.String(), stored.String())
}

func TestStoredRecordResourceIDRejectsInvalidKeys(t *testing.T) {
	for _, tc := range []struct {
		name           string
		subscriptionID string
		documentID     string
	}{
		{name: "empty subscription", documentID: "cluster-uid"},
		{name: "empty document ID", subscriptionID: "sub-1"},
		{name: "slash in subscription", subscriptionID: "sub/1", documentID: "cluster-uid"},
		{name: "slash in document ID", subscriptionID: "sub-1", documentID: "cluster/uid"},
		// Cosmos DB keeps the white space that the resource ID parser trims.
		{name: "leading space in subscription", subscriptionID: " sub-1", documentID: "cluster-uid"},
		{name: "trailing space in subscription", subscriptionID: "sub-1 ", documentID: "cluster-uid"},
		{name: "leading space in document ID", subscriptionID: "sub-1", documentID: " cluster-uid"},
		{name: "trailing tab in document ID", subscriptionID: "sub-1", documentID: "cluster-uid\t"},
		{name: "document ID of only white space", subscriptionID: "sub-1", documentID: "  "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := storedRecordResourceID(tc.subscriptionID, tc.documentID)
			require.Error(t, err)
		})
	}
}

// Snapshot logs must keep showing billing documents as stored, because
// queries over the Cosmos snapshot table read their stored field names. That
// includes "_ts": must-gather drops snapshot rows without it.
func TestBillingRecordSnapshotIsTheStoredDocument(t *testing.T) {
	stored := testBillingDocument(t, "uid-1")
	stored.DeletionTime = ptrTime(time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC))
	require.NotZero(t, stored.CosmosTimestamp, "the stored document must have a _ts for this test")
	record, err := billingDocumentToRecord(stored)
	require.NoError(t, err)

	snapshot, err := BillingRecordSnapshot(record)
	require.NoError(t, err)
	want, err := json.Marshal(stored)
	require.NoError(t, err)
	got, err := json.Marshal(snapshot)
	require.NoError(t, err)
	require.JSONEq(t, string(want), string(got))

	_, err = BillingRecordSnapshot(nil)
	require.ErrorContains(t, err, "billing record is nil")
	_, err = BillingRecordSnapshot(&billingapi.BillingRecord{})
	require.ErrorContains(t, err, "billing record has no resource ID")
}

func ptrTime(t time.Time) *time.Time {
	return &t
}
