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

package controllerutils

import (
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/billingapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/billingcosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/utils"
)

func TestMarkBillingDocumentDeleted(t *testing.T) {
	ctx := utils.ContextWithLogger(t.Context(), testr.New(t))
	clusterResourceID, err := azcorearm.ParseResourceID("/subscriptions/sub-1/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster")
	require.NoError(t, err, "parsing the test cluster resource ID")
	otherClusterResourceID, err := azcorearm.ParseResourceID(clusterResourceID.String() + "-other")
	require.NoError(t, err, "parsing the other cluster's resource ID")
	earlier := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	cutoff := time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)

	db := billingcosmosstoragetesting.NewMockBillingDBClient()
	for _, seed := range []struct {
		name      string
		cluster   *azcorearm.ResourceID
		deletedAt *time.Time
	}{
		{name: "active", cluster: clusterResourceID},
		{name: "closed", cluster: clusterResourceID, deletedAt: &earlier},
		{name: "other-cluster", cluster: otherClusterResourceID},
	} {
		billingCluster := &coreapi.Cluster{}
		billingCluster.ID = seed.cluster
		billingCluster.ServiceProviderProperties.ClusterUID = seed.name
		record, err := billingapi.NewBillingRecord(billingCluster)
		require.NoError(t, err, "building a test billing record")
		record.CreationTime = earlier.Add(-time.Hour)
		record.DeletionTime = seed.deletedAt
		require.NoError(t, db.BillingRecords("sub-1").Create(ctx, record), "storing a test billing record")
	}

	require.NoError(t, MarkBillingDocumentDeleted(ctx, db, clusterResourceID, cutoff), "marking the cluster's billing record deleted")
	stored := db.GetBillingRecords()
	require.Empty(t, cmp.Diff(&cutoff, stored["active"].DeletionTime), "the cluster's active record gets the cutoff")
	require.Empty(t, cmp.Diff(&earlier, stored["closed"].DeletionTime), "a closed record keeps its cutoff")
	require.Nil(t, stored["other-cluster"].DeletionTime, "other clusters' records are not changed")

	// With no active record left, the missing record is not an error.
	require.NoError(t, MarkBillingDocumentDeleted(ctx, db, clusterResourceID, cutoff.Add(time.Hour)), "marking again with no active record left must not fail")
	require.Empty(t, cmp.Diff(&cutoff, db.GetBillingRecords()["active"].DeletionTime), "marking again must not move the cutoff of the record it already closed")
}
