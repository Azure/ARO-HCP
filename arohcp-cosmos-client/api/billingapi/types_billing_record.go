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

package billingapi

import (
	"time"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
)

// BillingRecord is the billing state of one HCP cluster instance. Each field
// has one owner: the RP writes the cluster's identity and billing window, the
// HCP Billing service writes the usage watermarks, and Cosmos DB sets
// CosmosTimestamp.
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type BillingRecord struct {
	// CosmosMetadata identifies the billing record, not the cluster it bills.
	// ResourceID has the form that NewBillingRecordResourceID builds, and its
	// name is the record's Cosmos document ID. PartitionKey holds the lowercased
	// subscription ID.
	coreapi.CosmosMetadata `json:"cosmosMetadata"`

	// CosmosTimestamp is the "_ts" of the stored document when the record was
	// read: the time Cosmos DB last saved the document, in Unix seconds. It is
	// zero for a record that was not read from Cosmos. The client never writes
	// it, because Cosmos DB sets "_ts" itself on every save. Snapshot logs
	// include it, because tools that read them order a document's versions by
	// "_ts".
	// Written by: Cosmos DB, on every save
	CosmosTimestamp int64 `json:"-"`

	// ClusterResourceID is the ARM resource ID of the billed cluster.
	// Written by: CreateBillingDoc
	ClusterResourceID *azcorearm.ResourceID `json:"clusterResourceID,omitempty"`

	// TenantID is the tenant of the cluster's subscription.
	// Written by: CreateBillingDoc
	TenantID string `json:"tenantID,omitempty"`

	// Location is the Azure region of the cluster.
	// Written by: CreateBillingDoc
	Location string `json:"location,omitempty"`

	// ManagedResourceGroup is the ARM resource ID of the cluster's managed resource group.
	// Written by: CreateBillingDoc, ReconcileBillingManagedResourceGroup
	ManagedResourceGroup string `json:"managedResourceGroup,omitempty"`

	// CreationTime is when billing for the cluster starts.
	// Written by: CreateBillingDoc
	CreationTime time.Time `json:"creationTime,omitempty"`

	// DeletionTime is the billing cutoff. Nil means the cluster is still billed.
	// It is also exposed as endTime by DELETE operations that captured an
	// explicit link to this record when they were created.
	// Written by: ClusterDeletionController, OrphanedBillingCleanup
	DeletionTime *time.Time `json:"deletionTime,omitempty"`

	// OrphanedSince is when the record was first seen with no cluster referencing
	// it, not the cluster's deletion time. Nil means it is not an orphan candidate.
	// Written by: OrphanedBillingCleanup
	OrphanedSince *time.Time `json:"orphanedSince,omitempty"`

	// LastBillingTimeOfVMEvent is the compute usage watermark. Nil means no
	// compute usage has been billed yet.
	// Written by: HCP Billing service after successful compute usage processing
	LastBillingTimeOfVMEvent *time.Time `json:"lastBillingTimeOfVMEvent,omitempty"`

	// LastBillingTimeOfMngtEvent is the end of the last billed hosting interval.
	// Nil means no hosting usage has been billed yet.
	// Written by: HCP Billing service after successful hosting usage processing
	LastBillingTimeOfMngtEvent *time.Time `json:"lastBillingTimeOfMngtEvent,omitempty"`
}
