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

package namespace

import (
	"context"
	"fmt"
	"time"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/kubeappliercosmosstorage"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/clusterresources"
	"github.com/Azure/ARO-HCP/backend/pkg/kubeapplierhelpers"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/database/listers/kubeapplierlisters"
	unionkubeapplierinformers "github.com/Azure/ARO-HCP/internal/database/unioninformers/kubeapplier"
	"github.com/Azure/ARO-HCP/internal/utils"
)

type namespaceSyncDeps struct {
	clusterLister                corelisters.ClusterLister
	serviceProviderClusterLister corelisters.ServiceProviderClusterLister
	kubeApplierDBClients         kubeappliercosmosstorage.KubeApplierDBClients
	applyDesireLister            kubeapplierlisters.ApplyDesireLister
	readDesireLister             kubeapplierlisters.ReadDesireLister
	// envIdentifier is the "env" segment of ocm-<env>-<csClusterID> namespace names.
	envIdentifier string
}

// newNamespaceSyncDeps collects the listers and clients both namespace
// controllers share.
func newNamespaceSyncDeps(
	kubeApplierDBClients kubeappliercosmosstorage.KubeApplierDBClients,
	informers coreinformers.BackendInformers,
	kubeApplierInformers *unionkubeapplierinformers.UnionKubeApplierInformers,
	envIdentifier string,
) namespaceSyncDeps {
	_, clusterLister := informers.Clusters()
	_, serviceProviderClusterLister := informers.ServiceProviderClusters()
	_, applyDesireLister := kubeApplierInformers.ApplyDesires()
	_, readDesireLister := kubeApplierInformers.ReadDesires()

	return namespaceSyncDeps{
		clusterLister:                clusterLister,
		serviceProviderClusterLister: serviceProviderClusterLister,
		kubeApplierDBClients:         kubeApplierDBClients,
		applyDesireLister:            applyDesireLister,
		readDesireLister:             readDesireLister,
		envIdentifier:                envIdentifier,
	}
}

// newNamespaceClusterWatchingController builds a cluster-watching controller
// that resyncs on the cluster, its service provider cluster, and cluster-scoped desires.
func newNamespaceClusterWatchingController(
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

// syncOnceNamespaceApplyDesire creates or reconciles this namespace while the
// cluster is live, and deletes it only after the HostedCluster ApplyDesire is gone.
func (d namespaceSyncDeps) syncOnceNamespaceApplyDesire(
	ctx context.Context,
	controllerName string,
	stepName string,
	namespaceApplyDesireName string,
	key controllerutils.HCPClusterKey,
) error {
	cluster, err := d.clusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get cluster from cache: %w", err))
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

	if cluster.ServiceProviderProperties.DeletionTimestamp == nil {
		return d.ensureNamespaceApplyDesire(ctx, controllerName, namespaceApplyDesireName, key, cluster, managementCluster)
	}
	return d.deleteNamespaceApplyDesire(ctx, stepName, namespaceApplyDesireName, key, managementCluster)
}

func (d namespaceSyncDeps) deleteNamespaceApplyDesire(
	ctx context.Context,
	stepName string,
	namespaceApplyDesireName string,
	key controllerutils.HCPClusterKey,
	managementCluster *azcorearm.ResourceID,
) error {
	logger := utils.LoggerFromContext(ctx)

	// A missing namespace ApplyDesire means a previous pass already finished; do not retry it as an error.
	desires, err := d.applyDesireLister.ListForCluster(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if err != nil {
		return utils.TrackError(fmt.Errorf("list ApplyDesires: %w", err))
	}
	namespaceDesire := findClusterScopedApplyDesire(desires, namespaceApplyDesireName)
	// The paired ReadDesire can still be there, so delete that too. A NotFound read is success, not an error.
	if namespaceDesire == nil {
		return d.deleteNamespaceReadDesire(ctx, namespaceApplyDesireName, key, managementCluster)
	}

	kubeApplierDBClient, err := d.kubeApplierDBClients.For(ctx, managementCluster)
	if err != nil {
		return err
	}
	if kubeApplierDBClient == nil {
		return nil
	}

	// clusterresources owns HostedCluster teardown. The informer is enough while it still
	// lists that ApplyDesire. A miss is checked with a live read before deletion starts.
	gateOpen, err := hostedClusterApplyDesireRemoved(ctx, d.applyDesireLister, kubeApplierDBClient, key)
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

// deleteNamespaceReadDesire removes the ReadDesire with the same name once the ApplyDesire is gone.
// A NotFound read is success. Any other delete error is returned so the next pass retries.
func (d namespaceSyncDeps) deleteNamespaceReadDesire(
	ctx context.Context,
	namespaceApplyDesireName string,
	key controllerutils.HCPClusterKey,
	managementCluster *azcorearm.ResourceID,
) error {
	kubeApplierDBClient, err := d.kubeApplierDBClients.For(ctx, managementCluster)
	if err != nil {
		return err
	}
	if kubeApplierDBClient == nil {
		return nil
	}
	readCRUD, err := kubeApplierDBClient.ReadDesiresForCluster(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if err != nil {
		return utils.TrackError(err)
	}
	if _, err := readCRUD.Get(ctx, namespaceApplyDesireName); err != nil {
		if cosmosstorageutils.IsNotFoundError(err) {
			return nil
		}
		return utils.TrackError(fmt.Errorf("get ReadDesire %s: %w", namespaceApplyDesireName, err))
	}
	if err := readCRUD.Delete(ctx, namespaceApplyDesireName); err != nil && !cosmosstorageutils.IsNotFoundError(err) {
		return utils.TrackError(fmt.Errorf("delete ReadDesire %s: %w", namespaceApplyDesireName, err))
	}
	return nil
}

func (d namespaceSyncDeps) ensureNamespaceApplyDesire(
	ctx context.Context,
	controllerName string,
	namespaceApplyDesireName string,
	key controllerutils.HCPClusterKey,
	cluster *coreapi.Cluster,
	managementCluster *azcorearm.ResourceID,
) error {
	// The namespace name needs a Cluster Service id, the env segment, and for the control plane a DNS prefix.
	if cluster.ServiceProviderProperties.ClusterServiceID == nil {
		return nil
	}
	if d.envIdentifier == "" {
		return utils.TrackError(fmt.Errorf("hosted cluster namespace env identifier is empty"))
	}
	domainPrefix := cluster.CustomerProperties.DNS.BaseDomainPrefix
	if namespaceApplyDesireName == clusterresources.DesireNameControlPlaneNamespace && domainPrefix == "" {
		return nil
	}

	// Desires for this cluster live in the management cluster's kube-applier database.
	client, err := d.kubeApplierDBClients.For(ctx, managementCluster)
	if err != nil {
		return err
	}
	if client == nil {
		return nil
	}
	applyCRUD, err := client.ApplyDesiresForCluster(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if err != nil {
		return utils.TrackError(err)
	}
	readCRUD, err := client.ReadDesiresForCluster(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if err != nil {
		return utils.TrackError(err)
	}

	// Publish the ReadDesire first so kube-applier has a paired read for the ApplyDesire.
	applyDesire, readDesire, err := buildNamespaceDesires(
		key, managementCluster, controllerName, namespaceApplyDesireName,
		d.envIdentifier, cluster.ServiceProviderProperties.ClusterServiceID.ID(), domainPrefix, cluster.Name,
	)
	if err != nil {
		return utils.TrackError(err)
	}
	if err := kubeapplierhelpers.EnsureReadDesire(ctx, readCRUD, d.readDesireLister, readDesire); err != nil {
		return err
	}
	return kubeapplierhelpers.EnsureApplyDesire(ctx, applyCRUD, d.applyDesireLister, applyDesire)
}
