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
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/alertepisodes"
)

// postUpgradeFindings returns the same findings for every ServiceProviderCluster.
type postUpgradeFindings struct {
	findings []alertepisodes.PostUpgradeFinding
}

func (r *postUpgradeFindings) PostUpgradeFindings(_ *coreapi.ServiceProviderCluster) []alertepisodes.PostUpgradeFinding {
	return r.findings
}

func TestClusterUpgradeNewAlertMetricsHandler(t *testing.T) {
	clusterResourceID := metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/sub-1/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster-1"))
	spcResourceID := metadataapi.Must(azcorearm.ParseResourceID(clusterResourceID.String() + "/serviceProviderClusters/default"))
	mcResourceID := metadataapi.Must(azcorearm.ParseResourceID("/providers/microsoft.redhatopenshift/stamps/1/managementclusters/default"))

	tests := []struct {
		name            string
		first           []alertepisodes.PostUpgradeFinding
		second          []alertepisodes.PostUpgradeFinding
		syncTwice       bool
		expectedMetrics string
	}{
		{
			name: "one series per target version and source alert name",
			first: []alertepisodes.PostUpgradeFinding{
				{Version: "4.21.40", AlertName: "KubePodNotReady"},
				{Version: "4.21.40", AlertName: "KubeDeploymentRolloutStuck"},
				{Version: "4.22.1", AlertName: "KubePodNotReady"},
			},
			expectedMetrics: `# HELP backend_cluster_upgrade_new_alert_info Info metric for alerts that are new since a control-plane upgrade. Value is always 1.
# TYPE backend_cluster_upgrade_new_alert_info gauge
backend_cluster_upgrade_new_alert_info{management_cluster_resource_id="/providers/microsoft.redhatopenshift/stamps/1/managementclusters/default",resource_id="/subscriptions/sub-1/resourcegroups/rg/providers/microsoft.redhatopenshift/hcpopenshiftclusters/cluster-1",source_alert_name="KubeDeploymentRolloutStuck",version="4.21.40"} 1
backend_cluster_upgrade_new_alert_info{management_cluster_resource_id="/providers/microsoft.redhatopenshift/stamps/1/managementclusters/default",resource_id="/subscriptions/sub-1/resourcegroups/rg/providers/microsoft.redhatopenshift/hcpopenshiftclusters/cluster-1",source_alert_name="KubePodNotReady",version="4.21.40"} 1
backend_cluster_upgrade_new_alert_info{management_cluster_resource_id="/providers/microsoft.redhatopenshift/stamps/1/managementclusters/default",resource_id="/subscriptions/sub-1/resourcegroups/rg/providers/microsoft.redhatopenshift/hcpopenshiftclusters/cluster-1",source_alert_name="KubePodNotReady",version="4.22.1"} 1
`,
		},
		{
			name: "a later sync replaces the series",
			first: []alertepisodes.PostUpgradeFinding{
				{Version: "4.21.40", AlertName: "KubePodNotReady"},
				{Version: "4.21.40", AlertName: "KubeDeploymentRolloutStuck"},
			},
			second: []alertepisodes.PostUpgradeFinding{
				{Version: "4.21.40", AlertName: "KubeDeploymentRolloutStuck"},
			},
			syncTwice: true,
			expectedMetrics: `# HELP backend_cluster_upgrade_new_alert_info Info metric for alerts that are new since a control-plane upgrade. Value is always 1.
# TYPE backend_cluster_upgrade_new_alert_info gauge
backend_cluster_upgrade_new_alert_info{management_cluster_resource_id="/providers/microsoft.redhatopenshift/stamps/1/managementclusters/default",resource_id="/subscriptions/sub-1/resourcegroups/rg/providers/microsoft.redhatopenshift/hcpopenshiftclusters/cluster-1",source_alert_name="KubeDeploymentRolloutStuck",version="4.21.40"} 1
`,
		},
		{
			name: "a later sync without alerts removes the series",
			first: []alertepisodes.PostUpgradeFinding{
				{Version: "4.21.40", AlertName: "KubePodNotReady"},
			},
			syncTwice:       true,
			expectedMetrics: ``,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spc := &coreapi.ServiceProviderCluster{
				CosmosMetadata: coreapi.CosmosMetadata{ResourceID: spcResourceID},
				Status:         coreapi.ServiceProviderClusterStatus{ManagementClusterResourceID: mcResourceID},
			}
			reg := prometheus.NewRegistry()
			reader := &postUpgradeFindings{findings: tt.first}
			handler := NewClusterUpgradeNewAlertMetricsHandler(reg, reader)
			handler.Sync(context.Background(), spc)
			if tt.syncTwice {
				reader.findings = tt.second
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
		&postUpgradeFindings{findings: []alertepisodes.PostUpgradeFinding{{Version: "4.21.40", AlertName: "KubePodNotReady"}}},
	)
	handler.Sync(context.Background(), &coreapi.ServiceProviderCluster{CosmosMetadata: coreapi.CosmosMetadata{ResourceID: spcResourceID}})
	count, err := testutil.GatherAndCount(reg, "backend_cluster_upgrade_new_alert_info")
	require.NoError(t, err)
	require.Equal(t, 1, count)

	handler.Delete(strings.ToLower(spcResourceID.String()))
	require.NoError(t, testutil.GatherAndCompare(reg, strings.NewReader(""), "backend_cluster_upgrade_new_alert_info"))
}
