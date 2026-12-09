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

package namespacedeletion

import (
	"context"
	"fmt"
	"time"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/kubeappliercosmosstorage"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/database/listers/kubeapplierlisters"
	unionkubeapplierinformers "github.com/Azure/ARO-HCP/internal/database/unioninformers/kubeapplier"
	"github.com/Azure/ARO-HCP/internal/utils"
)

type namespaceDeletionSyncDeps struct {
	clusterLister                corelisters.ClusterLister
	serviceProviderClusterLister corelisters.ServiceProviderClusterLister
	kubeApplierDBClients         kubeappliercosmosstorage.KubeApplierDBClients
	applyDesireLister            kubeapplierlisters.ApplyDesireLister
}

// newNamespaceDeletionSyncDeps collects the listers and clients both namespace
// deletion controllers share.
func newNamespaceDeletionSyncDeps(
	kubeApplierDBClients kubeappliercosmosstorage.KubeApplierDBClients,
	informers coreinformers.BackendInformers,
	kubeApplierInformers *unionkubeapplierinformers.UnionKubeApplierInformers,
) namespaceDeletionSyncDeps {
	_, clusterLister := informers.Clusters()
	_, serviceProviderClusterLister := informers.ServiceProviderClusters()
	_, applyDesireLister := kubeApplierInformers.ApplyDesires()

	return namespaceDeletionSyncDeps{
		clusterLister:                clusterLister,
		serviceProviderClusterLister: serviceProviderClusterLister,
		kubeApplierDBClients:         kubeApplierDBClients,
		applyDesireLister:            applyDesireLister,
	}
}

// newNamespaceDeletionClusterWatchingController builds a cluster-watching controller
// that resyncs on the cluster, its service provider cluster, and cluster-scoped desires.
func newNamespaceDeletionClusterWatchingController(
	controllerName string,
	syncer controllerutils.ClusterSyncer,
	resourcesDBClient corecosmosstorage.ResourcesDBClient,
	informers coreinformers.BackendInformers,
	kubeApplierInformers *unionkubeapplierinformers.UnionKubeApplierInformers,
) controllerutils.Controller {
	controller := controllerutils.NewClusterWatchingController(
		controllerName,
		resourcesDBClient,
		informers,
		kubeApplierInformers,
		30*time.Second,
		syncer,
	)
	controller.AddInterestingResource(coreapi.ClusterResourceType, "*")
	controller.AddInterestingResource(coreapi.ServiceProviderClusterResourceType, coreapi.ServiceProviderClusterResourceName)
	controller.AddInterestingResource(kubeapplierapi.ClusterScopedApplyDesireResourceType, "*")
	controller.AddInterestingResource(kubeapplierapi.ClusterScopedReadDesireResourceType, "*")

	return controller
}

// While the cluster is being deleted, clear this namespace's apply desire
// only after the hosted cluster itself is gone.
func (d namespaceDeletionSyncDeps) syncOnceNamespaceApplyDesireDeletion(
	ctx context.Context,
	stepName string,
	namespaceApplyDesireName string,
	key controllerutils.HCPClusterKey,
) error {
	logger := utils.LoggerFromContext(ctx)

	cluster, err := d.clusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get cluster from cache: %w", err))
	}
	if cluster.ServiceProviderProperties.DeletionTimestamp == nil {
		return nil
	}

	// Apply and read desires are stored per management cluster, so the client is chosen from this id.
	spc, err := d.serviceProviderClusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get ServiceProviderCluster from cache: %w", err))
	}
	managementCluster := spc.Status.ManagementClusterResourceID
	if managementCluster == nil {
		return nil
	}

	// A missing namespace ApplyDesire means a previous pass already finished; do not retry it as an error.
	desires, err := d.applyDesireLister.ListForCluster(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if err != nil {
		return utils.TrackError(fmt.Errorf("list ApplyDesires: %w", err))
	}
	namespaceDesire := findClusterScopedApplyDesire(desires, namespaceApplyDesireName)
	if namespaceDesire == nil {
		return nil
	}

	kubeApplierDBClient, err := d.kubeApplierDBClients.For(ctx, managementCluster)
	if err != nil {
		return err
	}
	if kubeApplierDBClient == nil {
		return nil
	}

	// clusterresources owns HostedCluster teardown; deleting the namespace first would garbage-collect it before its finalizer runs.
	gateOpen, err := hostedClusterApplyDesireRemoved(ctx, d.applyDesireLister, key)
	if err != nil {
		return err
	}
	if !gateOpen {
		logger.Info("waiting for HostedCluster apply desire teardown before deleting namespace",
			"namespaceApplyDesire", namespaceApplyDesireName)
		return nil
	}

	// The paired ReadDesire is a separate document; leaving it blocks ServiceProviderCluster deletion.
	_, err = ensureClusterScopedApplyDesireRemoved(ctx, kubeApplierDBClient, stepName, namespaceDesire)
	return err
}
