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
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/billingapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
)

const activeBillingRecordCondition = "FROM c WHERE NOT IS_DEFINED(c.deletionTime) OR IS_NULL(c.deletionTime)"

var (
	testCutoff          = time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)
	testObservedAt      = time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	testVMBilledUntil   = time.Date(2026, 10, 3, 11, 0, 0, 0, time.UTC)
	testMngtBilledUntil = time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)
)

// The patch that the HCP Billing service sends today to save how far it has
// billed: both billing times, with no condition.
const billingTimesPatchJSON = `{"operations":[` +
	`{"op":"set","path":"/lastBillingTimeOfVMEvent","value":"2026-10-03T11:00:00Z"},` +
	`{"op":"set","path":"/lastBillingTimeOfMngtEvent","value":"2026-10-03T12:00:00Z"}]}`

const testManagedResourceGroup = "/subscriptions/0F1E2D3C-AAAA-4BBB-8CCC-000000000001/resourceGroups/managed-rg"

func activeTestRecord(t *testing.T) *billingapi.BillingRecord {
	t.Helper()
	record, err := billingDocumentToRecord(testBillingDocument(t, "uid-1"))
	require.NoError(t, err, "converting the test document to a record")
	return record
}

// Each change must write exactly what the document patch helpers write today,
// so moving callers onto BillingRecordPatch cannot change stored data.
func TestBillingRecordPatchWritesTodaysStoredChanges(t *testing.T) {
	for _, tc := range []struct {
		name  string
		patch func(*BillingRecordPatch)
		today func() billingDocumentPatchOperations
		want  string
	}{
		{
			name:  "SetDeletionTime",
			patch: func(p *BillingRecordPatch) { p.SetDeletionTime(testCutoff) },
			today: func() billingDocumentPatchOperations {
				var ops billingDocumentPatchOperations
				ops.SetDeletionTime(testCutoff)
				return ops
			},
			want: `{"condition":"` + activeBillingRecordCondition + `","operations":[{"op":"set","path":"/deletionTime","value":"2026-10-03T12:00:00Z"}]}`,
		},
		{
			name:  "SetOrphanedSince",
			patch: func(p *BillingRecordPatch) { p.SetOrphanedSince(&testObservedAt) },
			today: func() billingDocumentPatchOperations {
				var ops billingDocumentPatchOperations
				ops.SetOrphanedSince(&testObservedAt)
				return ops
			},
			want: `{"condition":"` + activeBillingRecordCondition + `","operations":[{"op":"set","path":"/orphanedSince","value":"2026-10-02T12:00:00Z"}]}`,
		},
		{
			name:  "SetOrphanedSince to clear it",
			patch: func(p *BillingRecordPatch) { p.SetOrphanedSince(nil) },
			today: func() billingDocumentPatchOperations {
				var ops billingDocumentPatchOperations
				ops.SetOrphanedSince(nil)
				return ops
			},
			want: `{"condition":"` + activeBillingRecordCondition + `","operations":[{"op":"set","path":"/orphanedSince","value":null}]}`,
		},
		{
			name:  "SetManagedResourceGroup",
			patch: func(p *BillingRecordPatch) { p.SetManagedResourceGroup(testManagedResourceGroup) },
			today: func() billingDocumentPatchOperations {
				var ops billingDocumentPatchOperations
				ops.SetManagedResourceGroup(testManagedResourceGroup)
				return ops
			},
			want: `{"condition":"` + activeBillingRecordCondition + `","operations":[{"op":"set","path":"/managedResourceGroup","value":"` + testManagedResourceGroup + `"}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var patch BillingRecordPatch
			tc.patch(&patch)
			got, err := json.Marshal(patch.ops)
			require.NoError(t, err, "encoding the record patch")
			requireEqualJSON(t, tc.want, string(got), "the record patch must write exactly today's stored change")

			today, err := json.Marshal(tc.today())
			require.NoError(t, err, "encoding the existing helper's patch")
			requireEqualJSON(t, tc.want, string(today), "the existing helper must keep writing the same change")
		})
	}
}

func TestBillingRecordPatchApplyTo(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start func(*billingapi.BillingRecord)
		patch func(*BillingRecordPatch)
		want  func(*billingapi.BillingRecord)
	}{
		{
			name:  "SetDeletionTime",
			patch: func(p *BillingRecordPatch) { p.SetDeletionTime(testCutoff) },
			want:  func(r *billingapi.BillingRecord) { r.DeletionTime = &testCutoff },
		},
		{
			name:  "SetOrphanedSince",
			patch: func(p *BillingRecordPatch) { p.SetOrphanedSince(&testObservedAt) },
			want:  func(r *billingapi.BillingRecord) { r.OrphanedSince = &testObservedAt },
		},
		{
			name:  "SetOrphanedSince to clear it",
			start: func(r *billingapi.BillingRecord) { r.OrphanedSince = &testObservedAt },
			patch: func(p *BillingRecordPatch) { p.SetOrphanedSince(nil) },
			want:  func(r *billingapi.BillingRecord) { r.OrphanedSince = nil },
		},
		{
			name:  "SetManagedResourceGroup",
			patch: func(p *BillingRecordPatch) { p.SetManagedResourceGroup(testManagedResourceGroup) },
			want:  func(r *billingapi.BillingRecord) { r.ManagedResourceGroup = testManagedResourceGroup },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("changes an active record", func(t *testing.T) {
				record := activeTestRecord(t)
				if tc.start != nil {
					tc.start(record)
				}
				want := record.DeepCopy()
				tc.want(want)
				var patch BillingRecordPatch
				tc.patch(&patch)

				require.NoError(t, patch.ApplyTo(record), "applying the patch to an active record")
				require.Empty(t, cmp.Diff(want, record, cmp.AllowUnexported(azcorearm.ResourceID{}, azcorearm.ResourceType{})), "the patch must change only its field")
			})

			t.Run("rejects a record with a deletion time and leaves it unchanged", func(t *testing.T) {
				record := activeTestRecord(t)
				if tc.start != nil {
					tc.start(record)
				}
				closedAt := testCutoff.Add(-time.Hour)
				record.DeletionTime = &closedAt
				before := record.DeepCopy()
				var patch BillingRecordPatch
				tc.patch(&patch)

				err := patch.ApplyTo(record)
				require.True(t, cosmosstorageutils.IsPreconditionFailedError(err), "want 412 Precondition Failed like Cosmos, got %v", err)
				require.Empty(t, cmp.Diff(before, record, cmp.AllowUnexported(azcorearm.ResourceID{}, azcorearm.ResourceType{})), "a refused patch must leave the record unchanged")
			})
		})
	}
}

func TestBillingRecordPatchApplyToDoesNotShareTimes(t *testing.T) {
	observedAt := testObservedAt
	var patch BillingRecordPatch
	patch.SetOrphanedSince(&observedAt)
	patch.SetDeletionTime(testCutoff)
	patch.SetLastBillingTimeOfVMEvent(testVMBilledUntil)
	patch.SetLastBillingTimeOfMngtEvent(testMngtBilledUntil)
	first, second := activeTestRecord(t), activeTestRecord(t)
	require.NoError(t, patch.ApplyTo(first), "applying the patch to the first record")
	require.NoError(t, patch.ApplyTo(second), "applying the patch to the second record")

	observedAt = observedAt.Add(time.Hour)
	*first.OrphanedSince = first.OrphanedSince.Add(time.Minute)
	*first.DeletionTime = first.DeletionTime.Add(time.Minute)
	*first.LastBillingTimeOfVMEvent = first.LastBillingTimeOfVMEvent.Add(time.Minute)
	*first.LastBillingTimeOfMngtEvent = first.LastBillingTimeOfMngtEvent.Add(time.Minute)

	require.Empty(t, cmp.Diff(testObservedAt, *second.OrphanedSince), "the second record must not share the first record's orphaned-since time")
	require.Empty(t, cmp.Diff(testCutoff, *second.DeletionTime), "the second record must not share the first record's deletion time")
	require.Empty(t, cmp.Diff(testVMBilledUntil, *second.LastBillingTimeOfVMEvent), "the second record must not share the first record's VM billing time")
	require.Empty(t, cmp.Diff(testMngtBilledUntil, *second.LastBillingTimeOfMngtEvent), "the second record must not share the first record's management billing time")
}

// A patch's Cosmos request and its in-memory change must keep the time the
// caller gave, even if the caller changes that time before the patch is sent.
func TestBillingRecordPatchKeepsTheTimeItWasGiven(t *testing.T) {
	observedAt := testObservedAt
	var patch BillingRecordPatch
	patch.SetOrphanedSince(&observedAt)
	observedAt = observedAt.Add(time.Hour)

	got, err := json.Marshal(patch.ops)
	require.NoError(t, err, "encoding the patch")
	requireEqualJSON(t, `{"condition":"`+activeBillingRecordCondition+`","operations":[`+
		`{"op":"set","path":"/orphanedSince","value":"2026-10-02T12:00:00Z"}]}`, string(got), "the patch must send the time it was given, not the changed one")
	record := activeTestRecord(t)
	require.NoError(t, patch.ApplyTo(record), "applying the patch")
	require.Empty(t, cmp.Diff(testObservedAt, *record.OrphanedSince), "the record must get the time the patch was given, not the changed one")
}

// Saving the billing times must write exactly the patch that the HCP Billing
// service writes today (UpdateBillingTimeStampFor in its database package).
func TestBillingRecordPatchWritesBillingsBillingTimes(t *testing.T) {
	// Built the way the HCP Billing service builds it: set operations with
	// time pointers and no condition.
	vm, mngt := testVMBilledUntil, testMngtBilledUntil
	var billingToday azcosmos.PatchOperations
	billingToday.AppendSet("/lastBillingTimeOfVMEvent", &vm)
	billingToday.AppendSet("/lastBillingTimeOfMngtEvent", &mngt)
	today, err := json.Marshal(billingToday)
	require.NoError(t, err, "encoding the HCP Billing service's patch")
	requireEqualJSON(t, billingTimesPatchJSON, string(today), "the expected patch must be what the HCP Billing service sends today")

	var patch BillingRecordPatch
	patch.SetLastBillingTimeOfVMEvent(testVMBilledUntil)
	patch.SetLastBillingTimeOfMngtEvent(testMngtBilledUntil)
	got, err := json.Marshal(patch.ops)
	require.NoError(t, err, "encoding the record patch")
	requireEqualJSON(t, billingTimesPatchJSON, string(got), "the record patch must save the billing times exactly as the HCP Billing service does today")
}

// The billing times are saved even after a record gets a deletion time,
// because the HCP Billing service bills usage up to the deletion time.
func TestBillingRecordPatchApplyToBillingTimes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		deleted bool
	}{
		{name: "changes an active record"},
		{name: "changes a record with a deletion time", deleted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := activeTestRecord(t)
			if tc.deleted {
				deletedAt := testCutoff
				record.DeletionTime = &deletedAt
			}
			want := record.DeepCopy()
			want.LastBillingTimeOfVMEvent = &testVMBilledUntil
			want.LastBillingTimeOfMngtEvent = &testMngtBilledUntil
			var patch BillingRecordPatch
			patch.SetLastBillingTimeOfVMEvent(testVMBilledUntil)
			patch.SetLastBillingTimeOfMngtEvent(testMngtBilledUntil)

			require.NoError(t, patch.ApplyTo(record), "applying the billing times")
			require.Empty(t, cmp.Diff(want, record, cmp.AllowUnexported(azcorearm.ResourceID{}, azcorearm.ResourceType{})), "only the billing times must change")
		})
	}
}

// Cosmos checks one condition per patch. A billing time sent in the same patch
// as a change that requires an active record is rejected together with it.
func TestBillingRecordPatchConditionCoversWholePatch(t *testing.T) {
	var patch BillingRecordPatch
	patch.SetDeletionTime(testCutoff)
	patch.SetLastBillingTimeOfVMEvent(testVMBilledUntil)

	got, err := json.Marshal(patch.ops)
	require.NoError(t, err, "encoding the patch")
	requireEqualJSON(t, `{"condition":"`+activeBillingRecordCondition+`","operations":[`+
		`{"op":"set","path":"/deletionTime","value":"2026-10-03T12:00:00Z"},`+
		`{"op":"set","path":"/lastBillingTimeOfVMEvent","value":"2026-10-03T11:00:00Z"}]}`, string(got), "the billing time must be sent in the same patch, under the active-record condition")

	record := activeTestRecord(t)
	closedAt := testCutoff.Add(-time.Hour)
	record.DeletionTime = &closedAt
	before := record.DeepCopy()

	err = patch.ApplyTo(record)
	require.True(t, cosmosstorageutils.IsPreconditionFailedError(err), "want 412 Precondition Failed like Cosmos, got %v", err)
	require.Empty(t, cmp.Diff(before, record, cmp.AllowUnexported(azcorearm.ResourceID{}, azcorearm.ResourceType{})), "a refused patch must leave the record unchanged")
}

func TestEmptyBillingRecordPatchChangesNothing(t *testing.T) {
	record := activeTestRecord(t)
	record.DeletionTime = &testCutoff
	before := record.DeepCopy()

	var patch BillingRecordPatch
	require.NoError(t, patch.ApplyTo(record), "applying an empty patch")
	require.Empty(t, cmp.Diff(before, record, cmp.AllowUnexported(azcorearm.ResourceID{}, azcorearm.ResourceType{})), "an empty patch must leave the record unchanged")
}

// The billing client sends a patch as JSON, so it fails before sending a patch
// that cannot be encoded. ApplyTo must refuse that patch too, and leave the
// record unchanged, so test doubles do not store what Cosmos never receives.
func TestBillingRecordPatchApplyToRefusesAPatchThatCannotBeEncoded(t *testing.T) {
	record := activeTestRecord(t)
	before := record.DeepCopy()

	var patch BillingRecordPatch
	patch.SetDeletionTime(time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC))
	require.ErrorContains(t, patch.ApplyTo(record), "year outside of range", "a patch that cannot be encoded must be refused")
	require.Empty(t, cmp.Diff(before, record, cmp.AllowUnexported(azcorearm.ResourceID{}, azcorearm.ResourceType{})), "a refused patch must leave the record unchanged")
}
