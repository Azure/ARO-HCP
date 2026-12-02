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

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/alertepisodes"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// postUpgradeFindingsReader is the part of the alert episodes cached reader this handler reads.
type postUpgradeFindingsReader interface {
	PostUpgradeFindings(location string, serviceProviderCluster *coreapi.ServiceProviderCluster) []alertepisodes.PostUpgradeFinding
}

type clusterUpgradeNewAlertMetricsHandler struct {
	upgradeNewAlertInfo       *prometheus.GaugeVec
	postUpgradeFindingsReader postUpgradeFindingsReader
	clusterLister             corelisters.ClusterLister
}

// NewClusterUpgradeNewAlertMetricsHandler creates a metrics handler that emits, per cluster:
//
//   - backend_cluster_upgrade_new_alert_info: an info gauge (value always 1) with one
//     series per target version and source alert name, for every workload alert that
//     started firing during or after a completed control-plane upgrade and was not
//     firing before it. A series exists while the upgrade's reporting window is open
//     and does not depend on the alert still firing.
//
// The alerts come from the alert episodes cached reader, which changes without a
// ServiceProviderCluster event. Run the handler with a resync so it picks them up.
func NewClusterUpgradeNewAlertMetricsHandler(
	registerer prometheus.Registerer,
	postUpgradeFindingsReader postUpgradeFindingsReader,
	clusterLister corelisters.ClusterLister,
) Handler[*coreapi.ServiceProviderCluster] {
	handler := &clusterUpgradeNewAlertMetricsHandler{
		upgradeNewAlertInfo: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "backend_cluster_upgrade_new_alert_info",
			Help: "Info metric for workload alerts that are new since a completed control-plane upgrade. Value is always 1.",
		}, []string{"resource_id", "version", "management_cluster_resource_id", "source_alert_name"}),
		postUpgradeFindingsReader: postUpgradeFindingsReader,
		clusterLister:             clusterLister,
	}
	registerer.MustRegister(handler.upgradeNewAlertInfo)
	return handler
}

func (h *clusterUpgradeNewAlertMetricsHandler) Sync(ctx context.Context, serviceProviderCluster *coreapi.ServiceProviderCluster) {
	clusterResourceID := clusterResourceIDFromServiceProviderCluster(serviceProviderCluster)
	if clusterResourceID == nil {
		return
	}

	var postUpgradeFindings []alertepisodes.PostUpgradeFinding
	cluster, err := h.clusterLister.Get(ctx, clusterResourceID.SubscriptionID, clusterResourceID.ResourceGroupName, clusterResourceID.Name)
	switch {
	case err == nil:
		postUpgradeFindings = h.postUpgradeFindingsReader.PostUpgradeFindings(cluster.Location, serviceProviderCluster)
	case !cosmosstorageutils.IsNotFoundError(err):
		logger := utils.LoggerFromContext(ctx)
		logger.Error(utils.TrackError(err), "error getting cluster, keeping its upgrade new alert metrics unchanged")
		return
	}

	resourceID := resourceIDMetricLabel(clusterResourceID)
	managementClusterResourceID := resourceIDMetricLabel(serviceProviderCluster.Status.ManagementClusterResourceID)

	h.upgradeNewAlertInfo.DeletePartialMatch(prometheus.Labels{"resource_id": resourceID})
	for _, postUpgradeFinding := range postUpgradeFindings {
		h.upgradeNewAlertInfo.With(prometheus.Labels{
			"resource_id":                    resourceID,
			"version":                        postUpgradeFinding.Version,
			"management_cluster_resource_id": managementClusterResourceID,
			"source_alert_name":              postUpgradeFinding.AlertName,
		}).Set(1.0)
	}
}

func (h *clusterUpgradeNewAlertMetricsHandler) Delete(key string) {
	if len(key) == 0 {
		return
	}
	resourceID := clusterResourceIDFromSPCKey(key)
	if len(resourceID) == 0 {
		return
	}
	h.upgradeNewAlertInfo.DeletePartialMatch(prometheus.Labels{"resource_id": resourceID})
}
