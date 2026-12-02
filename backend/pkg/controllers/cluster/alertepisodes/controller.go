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

package alertepisodes

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const HCPAlertEpisodesControllerName = "HCPAlertEpisodes"

// maxFiringAlerts bounds what one HCP adds to its ServiceProviderCluster document.
const maxFiringAlerts = 100

type hcpAlertEpisodesSyncer struct {
	cachedReader                 *CachedReader
	serviceProviderClusterLister corelisters.ServiceProviderClusterLister
	clusterLister                corelisters.ClusterLister
	resourcesDBClient            corecosmosstorage.ResourcesDBClient
}

var _ controllerutils.ClusterSyncer = (*hcpAlertEpisodesSyncer)(nil)

func NewHCPAlertEpisodesController(cachedReader *CachedReader, resourcesDBClient corecosmosstorage.ResourcesDBClient, informers coreinformers.BackendInformers) controllerutils.Controller {
	_, serviceProviderClusterLister := informers.ServiceProviderClusters()
	_, clusterLister := informers.Clusters()
	// The cached reader refreshes on its own schedule. The resync picks up each new snapshot.
	controller := controllerutils.NewClusterWatchingController(
		HCPAlertEpisodesControllerName, resourcesDBClient, informers, nil, refreshInterval,
		&hcpAlertEpisodesSyncer{
			cachedReader:                 cachedReader,
			serviceProviderClusterLister: serviceProviderClusterLister,
			clusterLister:                clusterLister,
			resourcesDBClient:            resourcesDBClient,
		},
	)
	controller.AddInterestingResource(coreapi.ClusterResourceType, "*")
	controller.AddInterestingResource(coreapi.ServiceProviderClusterResourceType, coreapi.ServiceProviderClusterResourceName)
	controller.AddCacheSyncs(cachedReader.HasSynced)
	return controller
}

func (c *hcpAlertEpisodesSyncer) SyncOnce(ctx context.Context, key controllerutils.HCPClusterKey) error {
	spc, err := c.serviceProviderClusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return c.reconcile(ctx, spc, c.cachedReader.episodes.Load().episodesOf(spc))
}

func (c *hcpAlertEpisodesSyncer) reconcile(ctx context.Context, spc *coreapi.ServiceProviderCluster, episodes []episode) error {
	if len(spc.Status.ControlPlaneNamespace) == 0 || len(spc.Status.HostedClusterNamespace) == 0 {
		return nil
	}
	hcp := spc.ResourceID.Parent
	cluster, err := c.clusterLister.Get(ctx, hcp.SubscriptionID, hcp.ResourceGroupName, hcp.Name)
	if err != nil {
		return err
	}
	if !strings.EqualFold(cluster.Location, c.cachedReader.region) {
		return nil
	}

	found := map[string]coreapi.FiringAlert{}
	for _, e := range episodes {
		if !e.resolvedAt.IsZero() {
			continue
		}
		alert := e.FiringAlert
		alert.FiredAt = metav1.NewTime(alert.FiredAt.Truncate(time.Second))
		found[strings.ToLower(alert.AlertResourceID.String())] = alert
	}
	var next []coreapi.FiringAlert
	for _, e := range found {
		next = append(next, e)
	}
	byAlertResourceID := func(a, b coreapi.FiringAlert) int {
		return cmp.Compare(strings.ToLower(a.AlertResourceID.String()), strings.ToLower(b.AlertResourceID.String()))
	}
	if len(next) > maxFiringAlerts {
		slices.SortFunc(next, func(a, b coreapi.FiringAlert) int {
			return cmp.Or(b.FiredAt.Compare(a.FiredAt.Time), byAlertResourceID(a, b))
		})
		next = next[:maxFiringAlerts]
	}
	slices.SortFunc(next, byAlertResourceID)
	if equality.Semantic.DeepEqual(spc.Status.Alerts.Firing, next) {
		return nil
	}
	replacement := spc.DeepCopy()
	replacement.Status.Alerts.Firing = next
	_, err = c.resourcesDBClient.ServiceProviderClusters(hcp.SubscriptionID, hcp.ResourceGroupName, hcp.Name).Replace(ctx, replacement, nil)
	if cosmosstorageutils.IsPreconditionFailedError(err) {
		// The informer will see the conflicting update and trigger us again.
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to replace ServiceProviderCluster: %w", err))
	}
	return nil
}
