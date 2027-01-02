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
	"errors"
	"fmt"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
)

const BillingRecordResourceTypeName = "billingRecords"

var BillingRecordResourceType = azcorearm.NewResourceType(coreapi.ProviderNamespace, BillingRecordResourceTypeName)

// NewBillingRecordResourceID returns the resource ID of the billing record for
// cluster. The record is in the cluster's subscription and is named by the
// cluster's UID, which is also the "id" of its billing document. For example,
// a cluster created as
//
//	/subscriptions/0f1e2d3c-aaaa-4bbb-8ccc-000000000001/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/my-cluster
//
// that gets the UID 1d8b5c62-0000-4000-8000-000000000001 has the billing record
//
//	/subscriptions/0f1e2d3c-aaaa-4bbb-8ccc-000000000001/providers/Microsoft.RedHatOpenShift/billingRecords/1d8b5c62-0000-4000-8000-000000000001
//
// stored as the document with "id" 1d8b5c62-0000-4000-8000-000000000001. If
// that cluster is deleted and a cluster is created again with the same
// resource ID, the new cluster gets a new UID, for example
// 2e9c6d73-0000-4000-8000-000000000002, and so a second billing record:
//
//	/subscriptions/0f1e2d3c-aaaa-4bbb-8ccc-000000000001/providers/Microsoft.RedHatOpenShift/billingRecords/2e9c6d73-0000-4000-8000-000000000002
//
// Both documents hold the same cluster resource ID in "resourceId". The first
// record gets a deletion time when its cluster is deleted, and stays until the
// HCP Billing service has billed the cluster up to that time and deletes it.
func NewBillingRecordResourceID(cluster *coreapi.Cluster) (*azcorearm.ResourceID, error) {
	if cluster == nil {
		return nil, errors.New("billing record cluster is nil")
	}
	if cluster.ID == nil {
		return nil, errors.New("billing record cluster resource ID is nil")
	}
	if len(cluster.ID.SubscriptionID) == 0 {
		return nil, errors.New("billing record cluster resource ID has no subscription")
	}
	clusterUID := cluster.ServiceProviderProperties.ClusterUID
	if len(clusterUID) == 0 {
		return nil, errors.New("billing record cluster UID is empty")
	}
	resourceID, err := azcorearm.ParseResourceID(fmt.Sprintf("/subscriptions/%s/providers/%s/%s/%s",
		cluster.ID.SubscriptionID, coreapi.ProviderNamespace, BillingRecordResourceTypeName, clusterUID))
	if err != nil {
		return nil, err
	}
	// The parser splits a UID at "/" and trims white space from it.
	if resourceID.Name != clusterUID {
		return nil, fmt.Errorf("billing record cluster UID %q must not contain '/' or start or end with white space", clusterUID)
	}
	return resourceID, nil
}

// NewBillingRecord returns a new billing record for cluster, with the resource
// ID that NewBillingRecordResourceID gives it. The caller sets the billing
// fields before creating the record.
func NewBillingRecord(cluster *coreapi.Cluster) (*BillingRecord, error) {
	resourceID, err := NewBillingRecordResourceID(cluster)
	if err != nil {
		return nil, err
	}
	record := &BillingRecord{
		CosmosMetadata:    coreapi.CosmosMetadata{ResourceID: resourceID},
		ClusterResourceID: cluster.ID,
	}
	record.SetPartitionKey(cluster.ID.SubscriptionID)
	return record, nil
}
