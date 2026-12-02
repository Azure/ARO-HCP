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

package metrics

import (
	"context"
	"maps"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/alertepisodes"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
)

// postUpgradeFindingsByLocation returns the findings recorded for the location the handler asks for.
type postUpgradeFindingsByLocation map[string][]alertepisodes.PostUpgradeFinding

func (r postUpgradeFindingsByLocation) PostUpgradeFindings(location string, _ *coreapi.ServiceProviderCluster) []alertepisodes.PostUpgradeFinding {
	return r[location]
}

func TestClusterUpgradeNewAlertMetricsHandler(t *testing.T) {
	clusterResourceID := metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/sub-1/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster-1"))
	spcResourceID := metadataapi.Must(azcorearm.ParseResourceID(clusterResourceID.String() + "/serviceProviderClusters/default"))
	mcResourceID := metadataapi.Must(azcorearm.ParseResourceID("/providers/microsoft.redhatopenshift/stamps/1/managementclusters/default"))

	tests := []struct {
		name            string
		clusters        []*coreapi.Cluster
		first           postUpgradeFindingsByLocation
		second          postUpgradeFindingsByLocation
		expectedMetrics string
	}{
		{
			name:     "one series per target version and source alert name",
			clusters: []*coreapi.Cluster{coreapi.NewDefaultCluster(clusterResourceID, "eastus2")},
			first: postUpgradeFindingsByLocation{"eastus2": {
				{Version: "4.21.40", AlertName: "KubePodNotReady"},
				{Version: "4.21.40", AlertName: "KubeDeploymentRolloutStuck"},
				{Version: "4.22.1", AlertName: "KubePodNotReady"},
			}},
			expectedMetrics: `# HELP backend_cluster_upgrade_new_alert_info Info metric for workload alerts that are new since a completed control-plane upgrade. Value is always 1.
# TYPE backend_cluster_upgrade_new_alert_info gauge
backend_cluster_upgrade_new_alert_info{management_cluster_resource_id="/providers/microsoft.redhatopenshift/stamps/1/managementclusters/default",resource_id="/subscriptions/sub-1/resourcegroups/rg/providers/microsoft.redhatopenshift/hcpopenshiftclusters/cluster-1",source_alert_name="KubeDeploymentRolloutStuck",version="4.21.40"} 1
backend_cluster_upgrade_new_alert_info{management_cluster_resource_id="/providers/microsoft.redhatopenshift/stamps/1/managementclusters/default",resource_id="/subscriptions/sub-1/resourcegroups/rg/providers/microsoft.redhatopenshift/hcpopenshiftclusters/cluster-1",source_alert_name="KubePodNotReady",version="4.21.40"} 1
backend_cluster_upgrade_new_alert_info{management_cluster_resource_id="/providers/microsoft.redhatopenshift/stamps/1/managementclusters/default",resource_id="/subscriptions/sub-1/resourcegroups/rg/providers/microsoft.redhatopenshift/hcpopenshiftclusters/cluster-1",source_alert_name="KubePodNotReady",version="4.22.1"} 1
`,
		},
		{
			name:     "a later sync replaces the series",
			clusters: []*coreapi.Cluster{coreapi.NewDefaultCluster(clusterResourceID, "eastus2")},
			first: postUpgradeFindingsByLocation{"eastus2": {
				{Version: "4.21.40", AlertName: "KubePodNotReady"},
				{Version: "4.21.40", AlertName: "KubeDeploymentRolloutStuck"},
			}},
			second: postUpgradeFindingsByLocation{"eastus2": {
				{Version: "4.21.40", AlertName: "KubeDeploymentRolloutStuck"},
			}},
			expectedMetrics: `# HELP backend_cluster_upgrade_new_alert_info Info metric for workload alerts that are new since a completed control-plane upgrade. Value is always 1.
# TYPE backend_cluster_upgrade_new_alert_info gauge
backend_cluster_upgrade_new_alert_info{management_cluster_resource_id="/providers/microsoft.redhatopenshift/stamps/1/managementclusters/default",resource_id="/subscriptions/sub-1/resourcegroups/rg/providers/microsoft.redhatopenshift/hcpopenshiftclusters/cluster-1",source_alert_name="KubeDeploymentRolloutStuck",version="4.21.40"} 1
`,
		},
		{
			name:     "a later sync without alerts removes the series",
			clusters: []*coreapi.Cluster{coreapi.NewDefaultCluster(clusterResourceID, "eastus2")},
			first: postUpgradeFindingsByLocation{"eastus2": {
				{Version: "4.21.40", AlertName: "KubePodNotReady"},
			}},
			second:          postUpgradeFindingsByLocation{},
			expectedMetrics: ``,
		},
		{
			name:     "the reader is asked for the cluster's location",
			clusters: []*coreapi.Cluster{coreapi.NewDefaultCluster(clusterResourceID, "westus3")},
			first: postUpgradeFindingsByLocation{"eastus2": {
				{Version: "4.21.40", AlertName: "KubePodNotReady"},
			}},
			expectedMetrics: ``,
		},
		{
			name:     "no cluster for the ServiceProviderCluster",
			clusters: nil,
			first: postUpgradeFindingsByLocation{"eastus2": {
				{Version: "4.21.40", AlertName: "KubePodNotReady"},
			}},
			expectedMetrics: ``,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spc := &coreapi.ServiceProviderCluster{
				CosmosMetadata: coreapi.CosmosMetadata{ResourceID: spcResourceID},
				Status:         coreapi.ServiceProviderClusterStatus{ManagementClusterResourceID: mcResourceID},
			}
			clusterLister := &corelistertesting.SliceClusterLister{Clusters: tt.clusters}
			reg := prometheus.NewRegistry()
			reader := maps.Clone(tt.first)
			handler := NewClusterUpgradeNewAlertMetricsHandler(reg, reader, clusterLister)
			handler.Sync(context.Background(), spc)
			if tt.second != nil {
				clear(reader)
				maps.Copy(reader, tt.second)
				handler.Sync(context.Background(), spc)
			}
			require.NoError(t, testutil.GatherAndCompare(reg, strings.NewReader(tt.expectedMetrics), "backend_cluster_upgrade_new_alert_info"))
		})
	}
}

func TestClusterUpgradeNewAlertMetricsHandler_DeleteCleansUp(t *testing.T) {
	clusterResourceID := metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/sub-1/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster-1"))
	spcResourceID := metadataapi.Must(azcorearm.ParseResourceID(clusterResourceID.String() + "/serviceProviderClusters/default"))

	reg := prometheus.NewRegistry()
	handler := NewClusterUpgradeNewAlertMetricsHandler(
		reg,
		postUpgradeFindingsByLocation{"eastus2": {{Version: "4.21.40", AlertName: "KubePodNotReady"}}},
		&corelistertesting.SliceClusterLister{Clusters: []*coreapi.Cluster{coreapi.NewDefaultCluster(clusterResourceID, "eastus2")}},
	)
	handler.Sync(context.Background(), &coreapi.ServiceProviderCluster{CosmosMetadata: coreapi.CosmosMetadata{ResourceID: spcResourceID}})
	count, err := testutil.GatherAndCount(reg, "backend_cluster_upgrade_new_alert_info")
	require.NoError(t, err)
	require.Equal(t, 1, count)

	handler.Delete(strings.ToLower(spcResourceID.String()))
	require.NoError(t, testutil.GatherAndCompare(reg, strings.NewReader(""), "backend_cluster_upgrade_new_alert_info"))
}
