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

package backups

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	velerov1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/kubeappliercosmosstorage"
	"github.com/Azure/ARO-HCP/backend/pkg/kubeapplierhelpers"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/backup"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/database/listers/kubeapplierlisters"
	unionkubeapplierinformers "github.com/Azure/ARO-HCP/internal/database/unioninformers/kubeapplier"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// OnDemandBackupControllerName names the controller that reaps the desires
// behind admin-requested on-demand backups. The value is shared with the admin
// API, which stamps it into the desires' ControllerName tag when it creates
// them; see internal/backup for why it lives there.
const OnDemandBackupControllerName = backup.OnDemandBackupControllerName

// onDemandBackupSyncer creates observers from admin-owned ApplyDesires and
// purges ApplyDesire as soon as creation is observed. ReadDesire remains for
// status reporting until Velero removes the Backup. Rotation-owned desires
// belong to KeyRotationBackup and must never be changed by this controller.
type onDemandBackupSyncer struct {
	clusterLister                corelisters.ClusterLister
	serviceProviderClusterLister corelisters.ServiceProviderClusterLister
	kubeApplierDBClients         kubeappliercosmosstorage.KubeApplierDBClients
	applyDesireLister            kubeapplierlisters.ApplyDesireLister
	readDesireLister             kubeapplierlisters.ReadDesireLister
}

var _ controllerutils.ClusterSyncer = (*onDemandBackupSyncer)(nil)

// NewOnDemandBackupController builds the cleanup controller. backupConfig is
// accepted for symmetry with the other backup controllers' registrations but is
// unused: cleanup is driven entirely by observed Velero state, and the TTL of an
// admin-requested backup is fixed at backup.OnDemandBackupTTL.
func NewOnDemandBackupController(
	cosmosClient corecosmosstorage.ResourcesDBClient,
	kubeApplierDBClients kubeappliercosmosstorage.KubeApplierDBClients,
	informers coreinformers.BackendInformers,
	kubeApplierInformers *unionkubeapplierinformers.UnionKubeApplierInformers,
	_ *BackupConfig,
) controllerutils.Controller {
	_, clusterLister := informers.Clusters()
	_, serviceProviderClusterLister := informers.ServiceProviderClusters()
	applyInformer, applyDesireLister := kubeApplierInformers.ApplyDesires()
	_, readDesireLister := kubeApplierInformers.ReadDesires()
	syncer := &onDemandBackupSyncer{
		clusterLister:                clusterLister,
		serviceProviderClusterLister: serviceProviderClusterLister,
		kubeApplierDBClients:         kubeApplierDBClients,
		applyDesireLister:            applyDesireLister,
		readDesireLister:             readDesireLister,
	}
	controller := controllerutils.NewClusterWatchingController(OnDemandBackupControllerName, cosmosClient, informers, kubeApplierInformers, 5*time.Minute, syncer)
	controller.AddInterestingResource(coreapi.ClusterResourceType, "*")
	controller.AddInterestingResource(coreapi.ServiceProviderClusterResourceType, coreapi.ServiceProviderClusterResourceName)
	controller.AddInterestingResource(kubeapplierapi.ClusterScopedApplyDesireResourceType, "*")
	controller.AddInterestingResource(kubeapplierapi.ClusterScopedReadDesireResourceType, "*")
	if err := controller.QueueForInformers(5*time.Minute, applyInformer); err != nil {
		panic(err)
	}
	return controller
}

func (c *onDemandBackupSyncer) SyncOnce(ctx context.Context, key controllerutils.HCPClusterKey) error {
	cluster, err := c.clusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(err)
	}
	serviceProviderCluster, err := c.serviceProviderClusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(err)
	}
	if serviceProviderCluster.Status.ManagementClusterResourceID == nil {
		return nil
	}

	client, err := c.kubeApplierDBClients.For(ctx, serviceProviderCluster.Status.ManagementClusterResourceID)
	if err != nil {
		return utils.TrackError(err)
	}
	if client == nil {
		return utils.TrackError(fmt.Errorf("kube-applier client unavailable for on-demand backups"))
	}
	applyCRUD, err := client.ApplyDesiresForCluster(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if err != nil {
		return utils.TrackError(err)
	}
	readCRUD, err := client.ReadDesiresForCluster(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if err != nil {
		return utils.TrackError(err)
	}

	// A deleting cluster takes everything down regardless of Backup phase. The
	// Velero Backup itself is left intact for Velero to expire, matching the
	// rotation controller's deletion path.
	deleting := needsDeletionWork(*cluster, *serviceProviderCluster)

	liveApplyDesireNames, mutated, err := c.sweepApplyDesires(ctx, key, applyCRUD, readCRUD, deleting)
	if mutated || err != nil {
		return err
	}
	return c.sweepReadDesires(ctx, key, readCRUD, applyCRUD, liveApplyDesireNames, deleting)
}

// sweepApplyDesires repairs missing observers and retires observed creation.
// The mutation flag makes SyncOnce return before using a stale cached view.
func (c *onDemandBackupSyncer) sweepApplyDesires(
	ctx context.Context,
	key controllerutils.HCPClusterKey,
	applyCRUD cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire],
	readCRUD cosmosstorageutils.ResourceCRUD[kubeapplierapi.ReadDesire, *kubeapplierapi.ReadDesire],
	deleting bool,
) (map[string]bool, bool, error) {
	logger := utils.LoggerFromContext(ctx)

	applyDesires, err := c.applyDesireLister.ListForCluster(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if err != nil {
		return nil, false, utils.TrackError(err)
	}

	stillLive := map[string]bool{}
	for _, applyDesire := range applyDesires {
		if !backup.OwnsBackupDesire(applyDesire.Tags, OnDemandBackupControllerName) {
			continue
		}
		name := applyDesire.ResourceID.Name

		if deleting {
			logger.Info("purging requested backup ApplyDesire for deleted cluster", "desire", name)
			return nil, true, kubeapplierhelpers.PurgeApplyDesire(ctx, name, applyCRUD)
		}

		readDesire, err := c.readDesireLister.GetForCluster(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, name)
		if err != nil && !cosmosstorageutils.IsNotFoundError(err) {
			return nil, false, utils.TrackError(err)
		}
		if readDesire == nil {
			// Confirm intent still exists: a cached ApplyDesire may already be
			// retired, and must not recreate an observer after garbage collection.
			existingApplyDesire, err := applyCRUD.Get(ctx, name)
			if err != nil && !cosmosstorageutils.IsNotFoundError(err) {
				return nil, false, utils.TrackError(err)
			}
			if existingApplyDesire == nil || !backup.OwnsBackupDesire(existingApplyDesire.Tags, OnDemandBackupControllerName) {
				continue
			}
			desiredReadDesire, err := backup.BuildReadDesireFromApplyDesire(
				key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, existingApplyDesire)
			if err != nil {
				return nil, false, utils.TrackError(err)
			}
			return nil, true, kubeapplierhelpers.EnsureReadDesire(ctx, readCRUD, c.readDesireLister, desiredReadDesire)
		}

		if !backup.IsDesireSuccessful(readDesire.Status.Conditions) || readDesire.Status.KubeContent == nil || len(readDesire.Status.KubeContent.Raw) == 0 {
			stillLive[name] = true
			continue
		}
		var observedBackup velerov1.Backup
		if err := json.Unmarshal(readDesire.Status.KubeContent.Raw, &observedBackup); err != nil {
			return nil, false, utils.TrackError(fmt.Errorf("failed to decode observed Backup for %s: %w", name, err))
		}
		if !backup.OwnsBackupDesire(readDesire.Tags, OnDemandBackupControllerName) ||
			readDesire.Spec.TargetItem != applyDesire.Spec.TargetItem ||
			observedBackup.Name != applyDesire.Spec.TargetItem.Name || observedBackup.Namespace != applyDesire.Spec.TargetItem.Namespace {
			return nil, false, utils.TrackError(fmt.Errorf("unexpected observed Backup identity for %s", name))
		}
		logger.Info("purging requested backup ApplyDesire", "desire", name, "reason", "backup creation observed; Velero owns execution")
		return nil, true, kubeapplierhelpers.PurgeApplyDesire(ctx, name, applyCRUD)
	}
	return stillLive, false, nil
}

// sweepReadDesires deletes the ReadDesire behind every requested backup whose
// Velero Backup has been garbage-collected.
//
// The "its ApplyDesire is gone" precondition is what makes this safe without
// any recorded state: a freshly created ReadDesire can legitimately report nil
// KubeContent with Successful=True in the window before kube-applier lands the
// Backup, and deleting it then would leave the backup unobservable forever.
// Because sweepApplyDesires purges an ApplyDesire only on observed creation, the
// ApplyDesire's absence is the durable signal that creation is finished — but
// only when read from Cosmos. The cached absence in liveApplyDesireNames is also
// what a just-created ApplyDesire looks like before it reaches the informer, and
// reaping on that permanently blinds the admin API to a backup that is still
// being created: nothing recreates the ReadDesire. Candidates are therefore
// confirmed against Cosmos, as the key-rotation sweep does for the same reason.
func (c *onDemandBackupSyncer) sweepReadDesires(
	ctx context.Context,
	key controllerutils.HCPClusterKey,
	readCRUD cosmosstorageutils.ResourceCRUD[kubeapplierapi.ReadDesire, *kubeapplierapi.ReadDesire],
	applyCRUD cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire],
	liveApplyDesireNames map[string]bool,
	deleting bool,
) error {
	logger := utils.LoggerFromContext(ctx)

	readDesires, err := c.readDesireLister.ListForCluster(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if err != nil {
		return utils.TrackError(err)
	}

	for _, readDesire := range readDesires {
		if !backup.OwnsBackupDesire(readDesire.Tags, OnDemandBackupControllerName) {
			continue
		}
		name := readDesire.ResourceID.Name
		reason := "cluster is being deleted"

		if !deleting {
			if liveApplyDesireNames[name] {
				// Backup still in flight.
				continue
			}
			backupGarbageCollected := readDesire.Status.KubeContent == nil && backup.IsDesireSuccessful(readDesire.Status.Conditions)
			if !backupGarbageCollected {
				continue
			}
			// Read Cosmos directly (not the informer lister) so a just-created
			// ApplyDesire that hasn't reached the cache yet is never mistaken
			// for "backup finished and Velero GC'd it" and its ReadDesire
			// reaped. Only needed once the cached view already says the desire
			// is gone, to disambiguate "not started" from "GC'd"; skip the
			// extra read otherwise.
			existingApplyDesire, err := applyCRUD.Get(ctx, name)
			if err != nil && !cosmosstorageutils.IsNotFoundError(err) {
				return utils.TrackError(fmt.Errorf("failed to get requested backup ApplyDesire: %w", err))
			}
			if existingApplyDesire != nil {
				continue
			}
			reason = "its ApplyDesire is gone and kube-applier observes no Backup"
		}

		logger.Info("deleting requested backup ReadDesire", "desire", name, "reason", reason)
		if err := readCRUD.Delete(ctx, name); err != nil && !cosmosstorageutils.IsNotFoundError(err) {
			return utils.TrackError(fmt.Errorf("failed to delete ReadDesire %s: %w", name, err))
		}
		return nil
	}
	return nil
}
