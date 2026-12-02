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
	"testing"

	"github.com/stretchr/testify/require"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
)

const testClusterResourceID = "/subscriptions/sub-1/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/my-cluster"

// newTestCluster returns a cluster with only the resource ID and UID that a
// billing record is built from.
func newTestCluster(t *testing.T, clusterResourceID, clusterUID string) *coreapi.Cluster {
	t.Helper()
	resourceID, err := azcorearm.ParseResourceID(clusterResourceID)
	require.NoError(t, err)
	cluster := &coreapi.Cluster{}
	cluster.ID = resourceID
	cluster.ServiceProviderProperties.ClusterUID = clusterUID
	return cluster
}

func TestNewBillingRecordResourceID(t *testing.T) {
	resourceID, err := NewBillingRecordResourceID(newTestCluster(t, testClusterResourceID, "cluster-uid"))
	require.NoError(t, err)
	require.Equal(t, "/subscriptions/sub-1/providers/Microsoft.RedHatOpenShift/billingRecords/cluster-uid", resourceID.String())
}

func TestNewBillingRecordResourceIDRejectsInvalidClusters(t *testing.T) {
	withoutResourceID := newTestCluster(t, testClusterResourceID, "cluster-uid")
	withoutResourceID.ID = nil
	for _, tc := range []struct {
		name    string
		cluster *coreapi.Cluster
	}{
		{name: "no cluster"},
		{name: "no resource ID", cluster: withoutResourceID},
		{name: "resource ID without a subscription", cluster: newTestCluster(t, "/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/my-cluster", "cluster-uid")},
		{name: "empty UID", cluster: newTestCluster(t, testClusterResourceID, "")},
		{name: "slash in UID", cluster: newTestCluster(t, testClusterResourceID, "cluster/uid")},
		{name: "white space around UID", cluster: newTestCluster(t, testClusterResourceID, " cluster-uid ")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewBillingRecordResourceID(tc.cluster)
			require.Error(t, err)
		})
	}
}

func TestNewBillingRecord(t *testing.T) {
	cluster := newTestCluster(t, "/subscriptions/SUB-1/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/my-cluster", "cluster-uid")

	record, err := NewBillingRecord(cluster)
	require.NoError(t, err)
	require.Equal(t, "/subscriptions/SUB-1/providers/Microsoft.RedHatOpenShift/billingRecords/cluster-uid", record.ResourceID.String())
	require.Same(t, cluster.ID, record.ClusterResourceID)
	require.Equal(t, "sub-1", record.GetPartitionKey())

	_, err = NewBillingRecord(nil)
	require.ErrorContains(t, err, "cluster is nil")
	_, err = NewBillingRecord(newTestCluster(t, testClusterResourceID, ""))
	require.ErrorContains(t, err, "cluster UID is empty")
}

// Informers key billing records by their lowercased name, the Cosmos document
// ID, and use the ETag to tell a changed record from an unchanged relist.
func TestBillingRecordObjectMeta(t *testing.T) {
	resourceID, err := NewBillingRecordResourceID(newTestCluster(t, testClusterResourceID, "Cluster-UID"))
	require.NoError(t, err)
	record := &BillingRecord{}
	record.ResourceID = resourceID
	record.CosmosETag = "etag-1"

	meta := record.GetObjectMeta()
	require.Equal(t, "cluster-uid", meta.GetName())
	require.Equal(t, "etag-1", meta.GetResourceVersion())

	require.Empty(t, (&BillingRecord{}).GetObjectMeta().GetName(), "a record without a resource ID has no key")
}
