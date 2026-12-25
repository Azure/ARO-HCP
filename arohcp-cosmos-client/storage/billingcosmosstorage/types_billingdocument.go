// Copyright 2025 Microsoft Corporation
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
	"time"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
)

// billingDocument records timestamps of Hosted Control Plane OpenShift cluster
// creation and deletion for the purpose of customer billing.
type billingDocument struct {
	cosmosstorageutils.BaseDocument

	// The cluster creation time represents the time when the cluster was provisioned successfully
	CreationTime time.Time `json:"creationTime,omitempty"`
	// The cluster deletion cutoff, also exposed as endTime by DELETE operations
	// that captured an explicit link to this document when they were created.
	// Written by: ClusterDeletionController, OrphanedBillingCleanup
	DeletionTime *time.Time `json:"deletionTime,omitempty"`
	// OrphanedSince is the first observation of an unreferenced billing record,
	// not the cluster's deletion time. Nil cancels a previous orphan candidacy.
	// Written by: OrphanedBillingCleanup
	OrphanedSince *time.Time `json:"orphanedSince,omitempty"`

	// LastBillingTimeOfVMEvent is the compute event batch-processing watermark.
	// Nil means no watermark has been persisted yet.
	// Written by: HCP Billing service after successful compute usage processing.
	LastBillingTimeOfVMEvent *time.Time `json:"lastBillingTimeOfVMEvent,omitempty"`
	// LastBillingTimeOfMngtEvent is the end of the last successfully billed hosting interval.
	// Nil means no watermark has been persisted yet.
	// Written by: HCP Billing service after successful hosting usage processing.
	LastBillingTimeOfMngtEvent *time.Time `json:"lastBillingTimeOfMngtEvent,omitempty"`

	// The location of the HCP cluster
	Location string `json:"location,omitempty"`
	// The tenant ID of the HCP cluster
	TenantID string `json:"tenantId,omitempty"`
	// The subscription ID of the HCP cluster (also the partition key)
	SubscriptionID string `json:"subscriptionId,omitempty"`
	// The HCP cluster ARM resource ID
	ResourceID *azcorearm.ResourceID `json:"resourceId,omitempty"`
	// The ARM resource ID of the managed resource group of the HCP cluster
	// Written by: CreateBillingDoc, ReconcileBillingManagedResourceGroup
	ManagedResourceGroup string `json:"managedResourceGroup,omitempty"`

	// HasResourceIDKeyValue is set by UnmarshalJSON when the data it decodes has
	// a key that is "resourceId" in any letter case, "resourceID" included: it
	// says whether no cluster ID was read from the data although such a key has
	// a value that is not null. It is never stored.
	HasResourceIDKeyValue bool `json:"-"`
}

// resourceIDKeyValues records whether a stored document has a key that is
// "resourceId" in any letter case, and whether any such key has a value that
// is not null.
type resourceIDKeyValues struct {
	found    bool
	hasValue bool
}

func (v *resourceIDKeyValues) UnmarshalJSON(data []byte) error {
	v.found = true
	if string(data) != "null" {
		v.hasValue = true
	}
	return nil
}

// UnmarshalJSON decodes a stored billing document. Go matches JSON keys to
// struct fields without regard to case, so a "resourceID" key (the billing
// record's own resource ID, which documents get from migration stage 1 on)
// would otherwise be decoded into ResourceID, the cluster's "resourceId".
// Declaring "resourceID" as a separate key means that exact key is never read
// as the cluster's ID. Everything else decodes as before, including keys that
// differ from "resourceId" only in letter case, such as "resourceid": they
// still fill ResourceID, and when a document has several, the last one wins.
func (doc *billingDocument) UnmarshalJSON(data []byte) error {
	// plainBillingDocument has the fields of billingDocument but not this
	// method, so decoding into it does not call UnmarshalJSON again.
	type plainBillingDocument billingDocument
	decoded := struct {
		*plainBillingDocument
		// RecordResourceID takes the record's resource ID, which stage 0 does not use.
		RecordResourceID json.RawMessage `json:"resourceID"`
	}{plainBillingDocument: (*plainBillingDocument)(doc)}
	// Every key that is "resourceId" in any letter case decodes into the only
	// field of keys, so keys sees each of them. When the data has such a key,
	// the cluster ID comes from the data alone, so decoding into a document
	// that already has one gives the same result as decoding into a new one.
	var keys struct {
		ResourceID resourceIDKeyValues `json:"resourceId"`
	}
	if err := json.Unmarshal(data, &keys); err != nil {
		return err
	}
	if keys.ResourceID.found {
		doc.ResourceID = nil
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	if keys.ResourceID.found {
		doc.HasResourceIDKeyValue = doc.ResourceID == nil && keys.ResourceID.hasValue
	}
	return nil
}

func newBillingDocument(id string, resourceID *azcorearm.ResourceID) *billingDocument {
	return &billingDocument{
		BaseDocument: cosmosstorageutils.BaseDocument{
			ID: id,
		},
		SubscriptionID: resourceID.SubscriptionID,
		ResourceID:     resourceID,
	}
}

// billingDocumentPatchOperations represents a patch request for a billingDocument.
type billingDocumentPatchOperations struct {
	azcosmos.PatchOperations
}

// SetDeletionTime appends a set operation for the DeletionTime field.
func (p *billingDocumentPatchOperations) SetDeletionTime(deletionTime time.Time) {
	p.AppendSet("/deletionTime", deletionTime)
	// Check at write time: a stale read must not overwrite an existing cutoff.
	p.SetCondition("FROM c WHERE NOT IS_DEFINED(c.deletionTime) OR IS_NULL(c.deletionTime)")
}

// SetOrphanedSince records or clears candidacy without changing the billing cutoff.
func (p *billingDocumentPatchOperations) SetOrphanedSince(observedAt *time.Time) {
	p.AppendSet("/orphanedSince", observedAt)
	p.SetCondition("FROM c WHERE NOT IS_DEFINED(c.deletionTime) OR IS_NULL(c.deletionTime)")
}

// SetManagedResourceGroup appends a set operation for the ManagedResourceGroup
// field that only applies while the record is active.
func (p *billingDocumentPatchOperations) SetManagedResourceGroup(resourceGroupID string) {
	p.AppendSet("/managedResourceGroup", resourceGroupID)
	p.SetCondition("FROM c WHERE NOT IS_DEFINED(c.deletionTime) OR IS_NULL(c.deletionTime)")
}

// SetLastBillingTimeOfVMEvent appends a set operation for the
// LastBillingTimeOfVMEvent field. It adds no condition: the HCP Billing service
// keeps billing usage up to the deletion time after a record gets one.
func (p *billingDocumentPatchOperations) SetLastBillingTimeOfVMEvent(billedUntil time.Time) {
	p.AppendSet("/lastBillingTimeOfVMEvent", billedUntil)
}

// SetLastBillingTimeOfMngtEvent appends a set operation for the
// LastBillingTimeOfMngtEvent field. It adds no condition: the HCP Billing
// service keeps billing usage up to the deletion time after a record gets one.
func (p *billingDocumentPatchOperations) SetLastBillingTimeOfMngtEvent(billedUntil time.Time) {
	p.AppendSet("/lastBillingTimeOfMngtEvent", billedUntil)
}

// DeepCopy creates a deep copy of the billingDocument.
func (in *billingDocument) DeepCopy() *billingDocument {
	if in == nil {
		return nil
	}
	out := new(billingDocument)
	*out = *in

	if in.DeletionTime != nil {
		out.DeletionTime = new(time.Time)
		*out.DeletionTime = *in.DeletionTime
	}

	if in.LastBillingTimeOfVMEvent != nil {
		out.LastBillingTimeOfVMEvent = new(time.Time)
		*out.LastBillingTimeOfVMEvent = *in.LastBillingTimeOfVMEvent
	}
	if in.OrphanedSince != nil {
		out.OrphanedSince = new(time.Time)
		*out.OrphanedSince = *in.OrphanedSince
	}

	if in.LastBillingTimeOfMngtEvent != nil {
		out.LastBillingTimeOfMngtEvent = new(time.Time)
		*out.LastBillingTimeOfMngtEvent = *in.LastBillingTimeOfMngtEvent
	}

	if in.ResourceID != nil {
		out.ResourceID = new(azcorearm.ResourceID)
		*out.ResourceID = *in.ResourceID
	}

	return out
}
