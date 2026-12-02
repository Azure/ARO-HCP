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
	"net/http"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/billingapi"
)

// BillingRecordPatch is a set of changes to one billing record, named by the
// record fields they change. It writes the same stored fields with the same
// conditions as BillingDocumentPatchOperations, so callers never depend on the
// stored document layout. Cosmos checks one condition per patch: when any
// change requires an active record, the whole patch requires one.
type BillingRecordPatch struct {
	ops BillingDocumentPatchOperations

	// changes repeats each stored change on an in-memory record, for ApplyTo.
	changes []func(*billingapi.BillingRecord)

	// activeOnly mirrors the stored condition: the record must have no deletion time.
	activeOnly bool
}

// SetDeletionTime cuts off billing at deletionTime. The change is rejected if
// the record already has a deletion time.
func (p *BillingRecordPatch) SetDeletionTime(deletionTime time.Time) {
	p.ops.SetDeletionTime(deletionTime)
	p.activeOnly = true
	p.changes = append(p.changes, func(record *billingapi.BillingRecord) {
		cutoff := deletionTime
		record.DeletionTime = &cutoff
	})
}

// SetOrphanedSince records when the record was first seen without a cluster, or
// clears that observation when observedAt is nil. The change is rejected if the
// record already has a deletion time.
func (p *BillingRecordPatch) SetOrphanedSince(observedAt *time.Time) {
	// The Cosmos request reads its value only when it is sent, so give it a copy:
	// a later change to the caller's time must not change what is saved.
	observed := copyTime(observedAt)
	p.ops.SetOrphanedSince(observed)
	p.activeOnly = true
	p.changes = append(p.changes, func(record *billingapi.BillingRecord) {
		record.OrphanedSince = copyTime(observed)
	})
}

// SetManagedResourceGroup sets the record's managed resource group. The change
// is rejected if the record already has a deletion time.
func (p *BillingRecordPatch) SetManagedResourceGroup(resourceGroupID string) {
	p.ops.SetManagedResourceGroup(resourceGroupID)
	p.activeOnly = true
	p.changes = append(p.changes, func(record *billingapi.BillingRecord) {
		record.ManagedResourceGroup = resourceGroupID
	})
}

// SetLastBillingTimeOfVMEvent records how far compute usage has been billed.
// The change also applies to a record that has a deletion time, because the
// HCP Billing service bills usage up to the deletion time after it is set.
func (p *BillingRecordPatch) SetLastBillingTimeOfVMEvent(billedUntil time.Time) {
	p.ops.SetLastBillingTimeOfVMEvent(billedUntil)
	p.changes = append(p.changes, func(record *billingapi.BillingRecord) {
		billed := billedUntil
		record.LastBillingTimeOfVMEvent = &billed
	})
}

// SetLastBillingTimeOfMngtEvent records how far hosting usage has been billed.
// The change also applies to a record that has a deletion time, because the
// HCP Billing service bills usage up to the deletion time after it is set.
func (p *BillingRecordPatch) SetLastBillingTimeOfMngtEvent(billedUntil time.Time) {
	p.ops.SetLastBillingTimeOfMngtEvent(billedUntil)
	p.changes = append(p.changes, func(record *billingapi.BillingRecord) {
		billed := billedUntil
		record.LastBillingTimeOfMngtEvent = &billed
	})
}

// ApplyTo makes the patch's changes to record in memory, the way Cosmos makes
// them to the stored document. Like Cosmos, it returns a 412 Precondition
// Failed error and leaves record unchanged when a change requires an active
// record and record has a deletion time. Like the billing client, which sends
// the patch as JSON, it returns an error and leaves record unchanged when the
// patch cannot be encoded as JSON. Test doubles use it so they follow the same
// rules as the billing client.
func (p *BillingRecordPatch) ApplyTo(record *billingapi.BillingRecord) error {
	if _, err := json.Marshal(p.ops.PatchOperations); err != nil {
		return err
	}
	if p.activeOnly && record.DeletionTime != nil {
		return &azcore.ResponseError{StatusCode: http.StatusPreconditionFailed}
	}
	for _, change := range p.changes {
		change(record)
	}
	return nil
}
