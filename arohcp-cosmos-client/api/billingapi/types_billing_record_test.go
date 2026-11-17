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

	"github.com/google/go-cmp/cmp"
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
	require.NoError(t, err, "parsing the test cluster resource ID")
	cluster := &coreapi.Cluster{}
	cluster.ID = resourceID
	cluster.ServiceProviderProperties.ClusterUID = clusterUID
	return cluster
}

func TestNewBillingRecordResourceID(t *testing.T) {
	resourceID, err := NewBillingRecordResourceID(newTestCluster(t, testClusterResourceID, "cluster-uid"))
	require.NoError(t, err, "building the record ID of a valid cluster")
	require.Empty(t, cmp.Diff("/subscriptions/sub-1/providers/Microsoft.RedHatOpenShift/billingRecords/cluster-uid", resourceID.String()), "the record ID must be in the cluster's subscription and named by the cluster's UID")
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
			require.Error(t, err, "a cluster without a usable resource ID or UID must be refused")
		})
	}
}
