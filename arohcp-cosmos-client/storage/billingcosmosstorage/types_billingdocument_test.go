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

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
)

const testRecordResourceIDString = "/subscriptions/0F1E2D3C-AAAA-4BBB-8CCC-000000000001/providers/Microsoft.RedHatOpenShift/billingRecords/uid-1"

// Another cluster's resource ID, for documents that hold more than one cluster ID key.
const testOtherClusterResourceIDString = "/subscriptions/0F1E2D3C-AAAA-4BBB-8CCC-000000000001/resourceGroups/customer-rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/other-cluster"

// A stored document from migration stage 1 on also holds "resourceID", the
// billing record's own resource ID. Go matches JSON keys without regard to
// case, so that key must never be read as the cluster's ID.
func TestBillingDocumentNeverReadsRecordIDAsClusterID(t *testing.T) {
	clusterResourceID, err := azcorearm.ParseResourceID(testClusterResourceIDString)
	require.NoError(t, err, "parsing the test cluster resource ID")

	for name, data := range map[string]string{
		"cluster ID first": `{"id":"uid-1","resourceId":"` + testClusterResourceIDString + `","resourceID":"` + testRecordResourceIDString + `"}`,
		"record ID first":  `{"id":"uid-1","resourceID":"` + testRecordResourceIDString + `","resourceId":"` + testClusterResourceIDString + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			var doc billingDocument
			require.NoError(t, json.Unmarshal([]byte(data), &doc), "decoding a document that has both keys")
			require.NotNil(t, doc.ResourceID, "the cluster ID must be read")
			require.Empty(t, cmp.Diff(clusterResourceID.String(), doc.ResourceID.String()), "the cluster ID must come from resourceId, never from resourceID")
		})
	}

	t.Run("the record ID alone is not read as the cluster ID", func(t *testing.T) {
		var doc billingDocument
		require.NoError(t, json.Unmarshal([]byte(`{"id":"uid-1","resourceID":"`+testRecordResourceIDString+`"}`), &doc), "decoding a document with only the record ID")
		require.Nil(t, doc.ResourceID, "the record ID alone must not be read as the cluster ID")
		require.True(t, doc.HasResourceIDKeyValue, "converting the document to a record must refuse it")
	})

	t.Run("the record ID is not written back", func(t *testing.T) {
		var doc billingDocument
		require.NoError(t, json.Unmarshal([]byte(`{"id":"uid-1","resourceId":"`+testClusterResourceIDString+`","resourceID":"`+testRecordResourceIDString+`"}`), &doc), "decoding a document that has both keys")
		encoded, err := json.Marshal(&doc)
		require.NoError(t, err, "encoding the document")
		var keys map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(encoded, &keys), "decoding the encoded document's keys")
		require.Contains(t, keys, "resourceId", "the cluster ID must be written back under resourceId")
		require.NotContains(t, keys, "resourceID", "the record ID must not be written back")
	})
}

// Documents without a "resourceID" key must decode exactly as they did before
// billingDocument had its own UnmarshalJSON.
func TestBillingDocumentDecodesTodaysDocumentsAsBefore(t *testing.T) {
	// plainBillingDocument decodes the way billingDocument did before.
	type plainBillingDocument billingDocument

	const storedDocument = `{
		"id": "uid-1", "ttl": 3600,
		"_rid": "rid", "_self": "self", "_etag": "\"etag\"", "_attachments": "attachments/", "_ts": 1759320000,
		"creationTime": "2026-10-01T12:00:00Z", "deletionTime": "2026-10-03T12:00:00Z", "orphanedSince": "2026-10-02T12:00:00Z",
		"lastBillingTimeOfVMEvent": "2026-10-03T11:00:00Z", "lastBillingTimeOfMngtEvent": "2026-10-03T12:00:00Z",
		"location": "eastus", "tenantId": "tenant", "subscriptionId": "0F1E2D3C-AAAA-4BBB-8CCC-000000000001",
		"resourceId": "` + testClusterResourceIDString + `",
		"managedResourceGroup": "` + testManagedResourceGroup + `"
	}`
	var filled billingDocument
	require.NoError(t, json.Unmarshal([]byte(storedDocument), (*plainBillingDocument)(&filled)), "decoding the test document the old way")

	for _, tc := range []struct {
		name    string
		start   *billingDocument
		data    string
		wantErr bool
	}{
		{name: "a stored document", start: &billingDocument{}, data: storedDocument},
		{name: "a document that omits fields keeps their values", start: &filled, data: `{"location":"westus","deletionTime":null}`},
		{name: "resourceId in other letter case still fills ResourceID", start: &filled, data: `{"RESOURCEID":"` + testOtherClusterResourceIDString + `"}`},
		{name: "of several resourceId keys in any letter case, the last one wins", start: &filled, data: `{"resourceId":"` + testClusterResourceIDString + `","RESOURCEID":"` + testOtherClusterResourceIDString + `"}`},
		{name: "JSON null changes nothing", start: &filled, data: `null`},
		{name: "an invalid cluster ID is an error", start: &billingDocument{}, data: `{"id":"uid-1","resourceId":"not-a-resource-id"}`, wantErr: true},
		{name: "an empty cluster ID is an error", start: &billingDocument{}, data: `{"id":"uid-1","resourceId":""}`, wantErr: true},
		{name: "a field of the wrong type is an error", start: &billingDocument{}, data: `{"id":"uid-1","creationTime":12}`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := tc.start.DeepCopy()
			wantErr := json.Unmarshal([]byte(tc.data), (*plainBillingDocument)(want))

			got := tc.start.DeepCopy()
			gotErr := json.Unmarshal([]byte(tc.data), got)

			if tc.wantErr {
				require.Error(t, wantErr, "the old decoding must fail for this input")
				require.Error(t, gotErr, "the new decoding must fail where the old one did")
				return
			}
			require.NoError(t, wantErr, "the old decoding must succeed for this input")
			require.NoError(t, gotErr, "the new decoding must succeed where the old one did")
			require.Empty(t, cmp.Diff(want, got, cmp.AllowUnexported(azcorearm.ResourceID{}, azcorearm.ResourceType{})), "the new decoding must give the same document as the old one")
		})
	}
}

func TestBillingDocumentWatermarks(t *testing.T) {
	t.Run("preserved in snapshots and independent in deep copies", func(t *testing.T) {
		const persisted = `{"lastBillingTimeOfVMEvent":"2026-10-09T10:00:00Z","lastBillingTimeOfMngtEvent":"2026-10-09T11:00:00Z"}`
		var doc billingDocument
		require.NoError(t, json.Unmarshal([]byte(persisted), &doc), "decoding the stored billing times")
		require.NotNil(t, doc.LastBillingTimeOfVMEvent, "the VM billing time must be read")
		require.NotNil(t, doc.LastBillingTimeOfMngtEvent, "the management billing time must be read")
		require.Empty(t, cmp.Diff(time.Date(2026, 10, 9, 10, 0, 0, 0, time.UTC), *doc.LastBillingTimeOfVMEvent), "the VM billing time must be read exactly")
		require.Empty(t, cmp.Diff(time.Date(2026, 10, 9, 11, 0, 0, 0, time.UTC), *doc.LastBillingTimeOfMngtEvent), "the management billing time must be read exactly")

		// Diagnostic snapshots serialize the typed billing document back to JSON.
		snapshot, err := json.Marshal(&doc)
		require.NoError(t, err, "encoding the document for a snapshot")
		var fields map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(snapshot, &fields), "decoding the snapshot's fields")
		requireEqualJSON(t, `"2026-10-09T10:00:00Z"`, string(fields["lastBillingTimeOfVMEvent"]), "the snapshot must keep the VM billing time")
		requireEqualJSON(t, `"2026-10-09T11:00:00Z"`, string(fields["lastBillingTimeOfMngtEvent"]), "the snapshot must keep the management billing time")

		copied := doc.DeepCopy()
		*copied.LastBillingTimeOfVMEvent = copied.LastBillingTimeOfVMEvent.Add(time.Hour)
		*copied.LastBillingTimeOfMngtEvent = copied.LastBillingTimeOfMngtEvent.Add(time.Hour)
		require.Empty(t, cmp.Diff(time.Date(2026, 10, 9, 10, 0, 0, 0, time.UTC), *doc.LastBillingTimeOfVMEvent), "changing the copy must not change the original's VM billing time")
		require.Empty(t, cmp.Diff(time.Date(2026, 10, 9, 11, 0, 0, 0, time.UTC), *doc.LastBillingTimeOfMngtEvent), "changing the copy must not change the original's management billing time")
	})

	for _, persisted := range []string{`{}`, `{"lastBillingTimeOfVMEvent":null,"lastBillingTimeOfMngtEvent":null}`} {
		t.Run(persisted, func(t *testing.T) {
			var doc billingDocument
			require.NoError(t, json.Unmarshal([]byte(persisted), &doc), "decoding a document without billing times")
			copied := doc.DeepCopy()
			require.Nil(t, copied.LastBillingTimeOfVMEvent, "a missing VM billing time must stay nil in a copy")
			require.Nil(t, copied.LastBillingTimeOfMngtEvent, "a missing management billing time must stay nil in a copy")
			snapshot, err := json.Marshal(copied)
			require.NoError(t, err, "encoding the copy")
			require.NotContains(t, string(snapshot), "lastBillingTimeOfVMEvent", "an unset VM billing time must not be written")
			require.NotContains(t, string(snapshot), "lastBillingTimeOfMngtEvent", "an unset management billing time must not be written")
		})
	}
}
