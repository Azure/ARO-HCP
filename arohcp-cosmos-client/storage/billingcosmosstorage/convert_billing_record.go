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
	"errors"
	"fmt"
	"strings"
	"time"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/billingapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
)

// storedRecordResourceID returns the resource ID of the billing record stored
// as the document with the given "subscriptionId" and "id". It uses the stored
// values exactly, because writes address the document by them. For a document
// that ARO-HCP created, they are its cluster's subscription and UID, so this is
// the ID that billingapi.NewBillingRecordResourceID gave the record. It refuses
// values that a resource ID cannot hold exactly, such as one that starts or ends
// with white space, which the resource ID parser would trim.
func storedRecordResourceID(subscriptionID, documentID string) (*azcorearm.ResourceID, error) {
	if len(subscriptionID) == 0 {
		return nil, errors.New("billing record subscription ID is empty")
	}
	if len(documentID) == 0 {
		return nil, errors.New("billing record name is empty")
	}
	if strings.Contains(subscriptionID, "/") || strings.Contains(documentID, "/") {
		return nil, fmt.Errorf("billing record subscription ID %q and name %q must not contain '/'", subscriptionID, documentID)
	}
	resourceID, err := azcorearm.ParseResourceID(fmt.Sprintf("/subscriptions/%s/providers/%s/%s/%s",
		subscriptionID, coreapi.ProviderNamespace, billingapi.BillingRecordResourceTypeName, documentID))
	if err != nil {
		return nil, err
	}
	// The parser trims white space from each part; Cosmos DB keeps it.
	if resourceID.SubscriptionID != subscriptionID || resourceID.Name != documentID {
		return nil, fmt.Errorf("billing record subscription ID %q and name %q must not start or end with white space", subscriptionID, documentID)
	}
	return resourceID, nil
}

// billingDocumentToRecord converts a stored billing document into the billing
// record that controllers work with. The current flat layout stores no instance
// version, so reads report version 1, as CosmosGenericToInternal does for legacy
// documents.
func billingDocumentToRecord(doc *BillingDocument) (*billingapi.BillingRecord, error) {
	if doc == nil {
		return nil, errors.New("billing document is nil")
	}

	resourceID, err := storedRecordResourceID(doc.SubscriptionID, doc.ID)
	if err != nil {
		return nil, fmt.Errorf("billing document %q: %w", doc.ID, err)
	}

	// Billing's reader before this client kept the last string value under any
	// "resourceId" key in any letter case, "resourceID" included, as the cluster
	// ID, and a later null did not clear it. This client never reads the cluster
	// ID from "resourceID", and a null under any other spelling clears it. So a
	// document that has a value under such a key but no cluster ID is refused,
	// instead of becoming a record without a cluster ID.
	if doc.ResourceID == nil && doc.HasResourceIDKeyValue {
		return nil, fmt.Errorf("billing document %q: a \"resourceId\" key in some letter case has a value, but no cluster resource ID was read from it", doc.ID)
	}

	record := &billingapi.BillingRecord{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:        resourceID,
			ExistingCosmosUID: doc.ID,
			CosmosETag:        doc.CosmosETag,
			InstanceVersion:   1,
		},
		CosmosTimestamp:            int64(doc.CosmosTimestamp),
		ClusterResourceID:          coreapi.DeepCopyResourceID(doc.ResourceID),
		TenantID:                   doc.TenantID,
		Location:                   doc.Location,
		ManagedResourceGroup:       doc.ManagedResourceGroup,
		CreationTime:               doc.CreationTime,
		DeletionTime:               copyTime(doc.DeletionTime),
		OrphanedSince:              copyTime(doc.OrphanedSince),
		LastBillingTimeOfVMEvent:   copyTime(doc.LastBillingTimeOfVMEvent),
		LastBillingTimeOfMngtEvent: copyTime(doc.LastBillingTimeOfMngtEvent),
	}
	record.SetPartitionKey(doc.SubscriptionID)

	return record, nil
}

// billingRecordToDocument converts a billing record into the stored document
// layout. The document ID and subscription come from the record's resource ID,
// so a record converted from a document writes back to that same document.
func billingRecordToDocument(record *billingapi.BillingRecord) (*BillingDocument, error) {
	if record == nil {
		return nil, errors.New("billing record is nil")
	}

	resourceID := record.GetResourceID()
	if resourceID == nil {
		return nil, errors.New("billing record has no resource ID")
	}

	return &BillingDocument{
		BaseDocument: cosmosstorageutils.BaseDocument{
			ID:         resourceID.Name,
			CosmosETag: record.CosmosETag,
		},
		CreationTime:               record.CreationTime,
		DeletionTime:               copyTime(record.DeletionTime),
		OrphanedSince:              copyTime(record.OrphanedSince),
		LastBillingTimeOfVMEvent:   copyTime(record.LastBillingTimeOfVMEvent),
		LastBillingTimeOfMngtEvent: copyTime(record.LastBillingTimeOfMngtEvent),
		Location:                   record.Location,
		TenantID:                   record.TenantID,
		SubscriptionID:             resourceID.SubscriptionID,
		ResourceID:                 coreapi.DeepCopyResourceID(record.ClusterResourceID),
		ManagedResourceGroup:       record.ManagedResourceGroup,
	}, nil
}

// BillingRecordSnapshot returns the Cosmos document that record is stored as,
// for Cosmos snapshot logs, which show documents in their stored shape. It
// includes the ETag and "_ts", the time Cosmos DB last saved the document when
// the record was read, because tools that read snapshot logs order a document's
// versions by "_ts". The other Cosmos system properties, and a "ttl" set on the
// stored document, are not part of a record, so they are not included. Callers
// must not depend on the layout of the result: it follows the stored layout,
// which the billing migration changes.
func BillingRecordSnapshot(record *billingapi.BillingRecord) (any, error) {
	if record == nil {
		return nil, errors.New("billing record is nil")
	}
	doc, err := billingRecordToDocument(record)
	if err != nil {
		return nil, err
	}
	// billingRecordToDocument leaves "_ts" out, because the client never writes it.
	doc.CosmosTimestamp = int(record.CosmosTimestamp)
	return doc, nil
}

func copyTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	copied := *t
	return &copied
}
