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
	require.NoError(t, err)

	for name, data := range map[string]string{
		"cluster ID first": `{"id":"uid-1","resourceId":"` + testClusterResourceIDString + `","resourceID":"` + testRecordResourceIDString + `"}`,
		"record ID first":  `{"id":"uid-1","resourceID":"` + testRecordResourceIDString + `","resourceId":"` + testClusterResourceIDString + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			var doc BillingDocument
			require.NoError(t, json.Unmarshal([]byte(data), &doc))
			require.NotNil(t, doc.ResourceID)
			require.Equal(t, clusterResourceID.String(), doc.ResourceID.String())
		})
	}

	t.Run("the record ID alone is not read as the cluster ID", func(t *testing.T) {
		var doc BillingDocument
		require.NoError(t, json.Unmarshal([]byte(`{"id":"uid-1","resourceID":"`+testRecordResourceIDString+`"}`), &doc))
		require.Nil(t, doc.ResourceID)
		require.True(t, doc.HasResourceIDKeyValue, "converting the document to a record must refuse it")
	})

	t.Run("the record ID is not written back", func(t *testing.T) {
		var doc BillingDocument
		require.NoError(t, json.Unmarshal([]byte(`{"id":"uid-1","resourceId":"`+testClusterResourceIDString+`","resourceID":"`+testRecordResourceIDString+`"}`), &doc))
		encoded, err := json.Marshal(&doc)
		require.NoError(t, err)
		var keys map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(encoded, &keys))
		require.Contains(t, keys, "resourceId")
		require.NotContains(t, keys, "resourceID")
	})
}

// Documents without a "resourceID" key must decode exactly as they did before
// BillingDocument had its own UnmarshalJSON.
func TestBillingDocumentDecodesTodaysDocumentsAsBefore(t *testing.T) {
	// plainBillingDocument decodes the way BillingDocument did before.
	type plainBillingDocument BillingDocument

	const storedDocument = `{
		"id": "uid-1", "ttl": 3600,
		"_rid": "rid", "_self": "self", "_etag": "\"etag\"", "_attachments": "attachments/", "_ts": 1759320000,
		"creationTime": "2026-10-01T12:00:00Z", "deletionTime": "2026-10-03T12:00:00Z", "orphanedSince": "2026-10-02T12:00:00Z",
		"lastBillingTimeOfVMEvent": "2026-10-03T11:00:00Z", "lastBillingTimeOfMngtEvent": "2026-10-03T12:00:00Z",
		"location": "eastus", "tenantId": "tenant", "subscriptionId": "0F1E2D3C-AAAA-4BBB-8CCC-000000000001",
		"resourceId": "` + testClusterResourceIDString + `",
		"managedResourceGroup": "` + testManagedResourceGroup + `"
	}`
	var filled BillingDocument
	require.NoError(t, json.Unmarshal([]byte(storedDocument), (*plainBillingDocument)(&filled)))

	for _, tc := range []struct {
		name    string
		start   *BillingDocument
		data    string
		wantErr bool
	}{
		{name: "a stored document", start: &BillingDocument{}, data: storedDocument},
		{name: "a document that omits fields keeps their values", start: &filled, data: `{"location":"westus","deletionTime":null}`},
		{name: "resourceId in other letter case still fills ResourceID", start: &filled, data: `{"RESOURCEID":"` + testOtherClusterResourceIDString + `"}`},
		{name: "of several resourceId keys in any letter case, the last one wins", start: &filled, data: `{"resourceId":"` + testClusterResourceIDString + `","RESOURCEID":"` + testOtherClusterResourceIDString + `"}`},
		{name: "JSON null changes nothing", start: &filled, data: `null`},
		{name: "an invalid cluster ID is an error", start: &BillingDocument{}, data: `{"id":"uid-1","resourceId":"not-a-resource-id"}`, wantErr: true},
		{name: "an empty cluster ID is an error", start: &BillingDocument{}, data: `{"id":"uid-1","resourceId":""}`, wantErr: true},
		{name: "a field of the wrong type is an error", start: &BillingDocument{}, data: `{"id":"uid-1","creationTime":12}`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := tc.start.DeepCopy()
			wantErr := json.Unmarshal([]byte(tc.data), (*plainBillingDocument)(want))

			got := tc.start.DeepCopy()
			gotErr := json.Unmarshal([]byte(tc.data), got)

			if tc.wantErr {
				require.Error(t, wantErr)
				require.Error(t, gotErr)
				return
			}
			require.NoError(t, wantErr)
			require.NoError(t, gotErr)
			require.Equal(t, want, got)
		})
	}
}
