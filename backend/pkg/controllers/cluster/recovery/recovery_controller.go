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

package recovery

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	velerov1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilsclock "k8s.io/utils/clock"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/kubeapplierapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/kubeappliercosmosstorage"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/backups"
	"github.com/Azure/ARO-HCP/backend/pkg/kubeapplierhelpers"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	hcprecoveryv1alpha1 "github.com/Azure/ARO-HCP/hcp-recovery/pkg/apis/hcprecovery/v1alpha1"
	"github.com/Azure/ARO-HCP/internal/backup"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/database/listers/kubeapplierlisters"
	unionkubeapplier "github.com/Azure/ARO-HCP/internal/database/unioninformers/kubeapplier"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const RecoveryControllerName = "Recovery"

type recoverySyncer struct {
	cosmosClient                 corecosmosstorage.ResourcesDBClient
	kubeApplierDBClients         kubeappliercosmosstorage.KubeApplierDBClients
	clusterLister                corelisters.ClusterLister
	serviceProviderClusterLister corelisters.ServiceProviderClusterLister
	applyDesireLister            kubeapplierlisters.ApplyDesireLister
	readDesireLister             kubeapplierlisters.ReadDesireLister
	backupConfig                 *backups.BackupConfig
	clock                        utilsclock.PassiveClock
}

func NewRecoveryController(
	cosmosClient corecosmosstorage.ResourcesDBClient,
	kubeApplierDBClients kubeappliercosmosstorage.KubeApplierDBClients,
	informers coreinformers.BackendInformers,
	kubeApplierInformers *unionkubeapplier.UnionKubeApplierInformers,
	backupConfig *backups.BackupConfig,
	clock utilsclock.PassiveClock,
) controllerutils.Controller {
	_, clusterLister := informers.Clusters()
	_, serviceProviderClusterLister := informers.ServiceProviderClusters()
	_, applyDesireLister := kubeApplierInformers.ApplyDesires()
	_, readDesireLister := kubeApplierInformers.ReadDesires()
	syncer := &recoverySyncer{
		cosmosClient: cosmosClient, kubeApplierDBClients: kubeApplierDBClients,
		clusterLister:     clusterLister,
		applyDesireLister: applyDesireLister, readDesireLister: readDesireLister,
		serviceProviderClusterLister: serviceProviderClusterLister,
		backupConfig:                 backupConfig, clock: clock,
	}
	controller := controllerutils.NewClusterWatchingController(
		RecoveryControllerName, cosmosClient, informers, kubeApplierInformers, 5*time.Minute, syncer,
	)
	controller.AddInterestingResource(coreapi.ClusterResourceType, "*")
	controller.AddInterestingResource(coreapi.ServiceProviderClusterResourceType, coreapi.ServiceProviderClusterResourceName)
	controller.AddInterestingResource(kubeapplierapi.ClusterScopedApplyDesireResourceType, "*")
	controller.AddInterestingResource(kubeapplierapi.ClusterScopedReadDesireResourceType, "*")
	return controller
}

func needsWork(cluster *coreapi.Cluster, serviceProviderCluster *coreapi.ServiceProviderCluster) bool {
	return cluster.ResourceID != nil &&
		cluster.ServiceProviderProperties.DeletionTimestamp == nil &&
		serviceProviderCluster.Status.ManagementClusterResourceID != nil &&
		serviceProviderCluster.Status.HostedClusterNamespace != "" &&
		serviceProviderCluster.Status.ControlPlaneNamespace != "" &&
		cluster.CustomerProperties.DNS.BaseDomainPrefix != "" &&
		len(serviceProviderCluster.Spec.RecoveryRequests) > 0
}

// cachedRecoveryApplyDesire returns the informer-cached ApplyDesire carrying a
// recovery, or nil when the cache holds none.
func (c *recoverySyncer) cachedRecoveryApplyDesire(ctx context.Context, key controllerutils.HCPClusterKey, recoveryID int) (*kubeapplierapi.ApplyDesire, error) {
	resourceID := kubeapplierapihelpers.ToClusterScopedApplyDesireResourceIDString(
		key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, backup.RecoveryDesireName(recoveryID),
	)
	desire, err := c.applyDesireLister.GetByResourceID(ctx, resourceID)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil, nil
	}
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("get cached recovery ApplyDesire: %w", err))
	}
	return desire, nil
}

// owesRetirement reports whether a delivered recovery still has an ApplyDesire
// waiting to be purged. Status.Recoveries never shrinks, so the receipt itself
// is the only thing that distinguishes a cluster still owed a purge from one
// that merely recovered at some point in the past.
func (c *recoverySyncer) owesRetirement(
	ctx context.Context,
	key controllerutils.HCPClusterKey,
	cached *coreapi.ServiceProviderCluster,
) (bool, error) {
	for _, status := range cached.Status.Recoveries {
		// Same filter as retireDeliveredRecovery: only these states have a receipt.
		if status.State != coreapi.RecoveryStateInProgress && !status.State.IsTerminal() {
			continue
		}
		desire, err := c.cachedRecoveryApplyDesire(ctx, key, status.RecoveryID)
		if err != nil {
			return false, err
		}
		if desire != nil {
			return true, nil
		}
	}
	return false, nil
}

// skipRecovery reports whether informer-cached state already shows there is
// nothing to do, so the sync can return before reading the ServiceProviderCluster
// live.
func (c *recoverySyncer) skipRecovery(
	ctx context.Context,
	key controllerutils.HCPClusterKey,
	cluster *coreapi.Cluster,
	cached *coreapi.ServiceProviderCluster,
) (bool, error) {
	if cluster.ServiceProviderProperties.DeletionTimestamp != nil || hasActiveRecovery(cached) {
		return false, nil
	}
	owed, err := c.owesRetirement(ctx, key, cached)
	return !owed, err
}

func (c *recoverySyncer) SyncOnce(ctx context.Context, key controllerutils.HCPClusterKey) error {
	cluster, err := c.clusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("get cluster: %w", err))
	}

	cachedServiceProviderCluster, err := c.serviceProviderClusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("get cached ServiceProviderCluster: %w", err))
	}
	skip, err := c.skipRecovery(ctx, key, cluster, cachedServiceProviderCluster)
	if err != nil {
		return err
	}
	if skip {
		return nil
	}
	// Delivery acknowledgement must not regress with a delayed informer cache:
	// recreating a retired desire would replay the recovery.
	existing, err := c.cosmosClient.ServiceProviderClusters(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("get ServiceProviderCluster: %w", err))
	}
	if existing.Status.ManagementClusterResourceID == nil {
		return nil
	}
	client, err := c.kubeApplierDBClients.For(ctx, existing.Status.ManagementClusterResourceID)
	if err != nil {
		return utils.TrackError(err)
	}
	if client == nil {
		return nil // The management-cluster registry will retrigger when available.
	}
	applyCRUD, err := client.ApplyDesiresForCluster(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if err != nil {
		return utils.TrackError(err)
	}
	readCRUD, err := client.ReadDesiresForCluster(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if err != nil {
		return utils.TrackError(err)
	}
	if cluster.ServiceProviderProperties.DeletionTimestamp != nil {
		return c.deleteRecoveryDesires(ctx, key, applyCRUD, readCRUD)
	}
	serviceProviderCluster := existing.DeepCopy()
	if retired, err := c.retireDeliveredRecovery(ctx, key, serviceProviderCluster, applyCRUD); retired || err != nil {
		return err
	}
	if !needsWork(cluster, existing) {
		return nil
	}
	request, status, err := findActiveRecovery(serviceProviderCluster)
	if err != nil {
		return utils.TrackError(err)
	}
	if request == nil {
		return nil
	}
	if status.StartedAt == nil {
		started := metav1.NewTime(c.clock.Now())
		status.StartedAt = &started
		return c.updateServiceProviderCluster(ctx, key, serviceProviderCluster, existing)
	}
	applyDesire, readDesire, err := buildRecoveryDesires(key, cluster, serviceProviderCluster, request)
	if err != nil {
		return utils.TrackError(err)
	}
	var observed *kubeapplierapi.ReadDesire
	if status.State == coreapi.RecoveryStateInProgress {
		// Once delivery is acknowledged, use persisted observation rather than
		// a delayed cache to determine whether the recovery has disappeared.
		observed, err = readCRUD.Get(ctx, readDesire.ResourceID.Name)
	} else {
		observed, err = c.readDesireLister.GetByResourceID(ctx, readDesire.ResourceID.String())
	}
	if err != nil && !cosmosstorageutils.IsNotFoundError(err) {
		return utils.TrackError(fmt.Errorf("get recovery ReadDesire: %w", err))
	}
	recovery, err := observedRecovery(observed, readDesire.Spec.TargetItem)
	if err != nil {
		return utils.TrackError(err)
	}
	if recovery != nil {
		switch recovery.Status.Phase {
		case hcprecoveryv1alpha1.RestoreStateCompleted:
			if status.State != coreapi.RecoveryStateInProgress ||
				serviceProviderCluster.Spec.BackupScheduleState != coreapi.BackupScheduleStateEnabled {
				status.State = coreapi.RecoveryStateInProgress
				serviceProviderCluster.Spec.BackupScheduleState = coreapi.BackupScheduleStateEnabled
				return c.updateServiceProviderCluster(ctx, key, serviceProviderCluster, existing)
			}
			resumed, err := c.schedulesMatchDesiredPauseState(ctx, key, cluster, serviceProviderCluster)
			if err != nil {
				return utils.TrackError(err)
			}
			if !resumed {
				return nil
			}
			status.State = coreapi.RecoveryStateCompleted
			status.CompletedAt = recovery.Status.CompletedAt
		case hcprecoveryv1alpha1.RestoreStateFailed:
			status.State = coreapi.RecoveryStateFailed
			status.CompletedAt = recovery.Status.CompletedAt
			serviceProviderCluster.Spec.BackupScheduleState = coreapi.BackupScheduleStateDisabled
		default:
			status.State = coreapi.RecoveryStateInProgress
		}
		return c.updateServiceProviderCluster(ctx, key, serviceProviderCluster, existing)
	}
	if status.State == coreapi.RecoveryStateInProgress {
		if observed != nil && meta.IsStatusConditionTrue(observed.Status.Conditions, kubeapplierapi.ConditionTypeSuccessful) &&
			observed.Status.KubeContent == nil {
			completedAt := metav1.NewTime(c.clock.Now())
			status.State = coreapi.RecoveryStateFailed
			status.CompletedAt = &completedAt
			serviceProviderCluster.Spec.BackupScheduleState = coreapi.BackupScheduleStateDisabled
			utils.LoggerFromContext(ctx).Info("acknowledged HCPRecovery disappeared", "recoveryID", request.RecoveryID)
			return c.updateServiceProviderCluster(ctx, key, serviceProviderCluster, existing)
		}
		return kubeapplierhelpers.EnsureReadDesire(ctx, readCRUD, c.readDesireLister, readDesire)
	}

	if serviceProviderCluster.Spec.BackupScheduleState != coreapi.BackupScheduleStateDisabled {
		serviceProviderCluster.Spec.BackupScheduleState = coreapi.BackupScheduleStateDisabled
		return c.updateServiceProviderCluster(ctx, key, serviceProviderCluster, existing)
	}
	paused, err := c.schedulesMatchDesiredPauseState(ctx, key, cluster, serviceProviderCluster)
	if err != nil {
		return utils.TrackError(err)
	}
	if !paused {
		return nil
	}
	if err := kubeapplierhelpers.EnsureReadDesire(ctx, readCRUD, c.readDesireLister, readDesire); err != nil {
		return err
	}
	if err := kubeapplierhelpers.EnsureApplyDesire(ctx, applyCRUD, c.applyDesireLister, applyDesire); err != nil {
		return err
	}
	if status.State == coreapi.RecoveryStatePending {
		status.State = coreapi.RecoveryStateRecoveryCRCreated
	}
	return c.updateServiceProviderCluster(ctx, key, serviceProviderCluster, existing)
}

func (c *recoverySyncer) retireDeliveredRecovery(
	ctx context.Context,
	key controllerutils.HCPClusterKey,
	serviceProviderCluster *coreapi.ServiceProviderCluster,
	applyCRUD cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire],
) (bool, error) {
	for _, status := range serviceProviderCluster.Status.Recoveries {
		// These states durably acknowledge the ReadDesire's observed CR.
		// Keep that receipt even if observation disappears before a purge retry.
		if status.State != coreapi.RecoveryStateInProgress && !status.State.IsTerminal() {
			continue
		}
		// An absent cached desire means there is nothing left to purge, so skip
		// the live read.
		cached, err := c.cachedRecoveryApplyDesire(ctx, key, status.RecoveryID)
		if err != nil {
			return false, err
		}
		if cached == nil {
			continue
		}
		name := backup.RecoveryDesireName(status.RecoveryID)
		desire, err := applyCRUD.Get(ctx, name)
		if cosmosstorageutils.IsNotFoundError(err) {
			continue
		}
		if err != nil {
			return false, utils.TrackError(fmt.Errorf("get recovery ApplyDesire: %w", err))
		}
		if desire.Tags[kubeapplierapi.TagControllerName] != RecoveryControllerName ||
			desire.Spec.Type != kubeapplierapi.ApplyDesireTypeServerSideApply ||
			!meta.IsStatusConditionTrue(desire.Status.Conditions, kubeapplierapi.ConditionTypeSuccessful) {
			continue
		}
		return true, kubeapplierhelpers.PurgeApplyDesire(ctx, name, applyCRUD)
	}
	return false, nil
}

func observedRecovery(desire *kubeapplierapi.ReadDesire, target kubeapplierapi.ResourceReference) (*hcprecoveryv1alpha1.HCPRecovery, error) {
	if desire == nil || !meta.IsStatusConditionTrue(desire.Status.Conditions, kubeapplierapi.ConditionTypeSuccessful) {
		return nil, nil
	}
	if desire.Tags[kubeapplierapi.TagControllerName] != RecoveryControllerName ||
		desire.Spec.TargetItem != target {
		return nil, fmt.Errorf("unexpected observed HCPRecovery identity for %s", desire.ResourceID.Name)
	}
	if desire.Status.KubeContent == nil || len(desire.Status.KubeContent.Raw) == 0 {
		return nil, nil
	}
	var recovery hcprecoveryv1alpha1.HCPRecovery
	if err := json.Unmarshal(desire.Status.KubeContent.Raw, &recovery); err != nil {
		return nil, fmt.Errorf("decode observed HCPRecovery: %w", err)
	}
	if recovery.Name != target.Name || recovery.Namespace != target.Namespace {
		return nil, fmt.Errorf("unexpected observed HCPRecovery identity for %s", desire.ResourceID.Name)
	}
	return &recovery, nil
}

func (c *recoverySyncer) deleteRecoveryDesires(
	ctx context.Context,
	key controllerutils.HCPClusterKey,
	applyCRUD cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire],
	readCRUD cosmosstorageutils.ResourceCRUD[kubeapplierapi.ReadDesire, *kubeapplierapi.ReadDesire],
) error {
	applyDesires, err := cosmosstorageutils.ListAll(ctx, -1, applyCRUD.List)
	if err != nil {
		return utils.TrackError(fmt.Errorf("list recovery ApplyDesires: %w", err))
	}
	for _, desire := range applyDesires {
		if desire.Tags[kubeapplierapi.TagControllerName] != RecoveryControllerName {
			continue
		}
		if desire.Spec.Type == kubeapplierapi.ApplyDesireTypeDelete &&
			meta.IsStatusConditionTrue(desire.Status.Conditions, kubeapplierapi.ConditionTypeSuccessfullyDeleted) {
			observed, err := readCRUD.Get(ctx, desire.ResourceID.Name)
			if err != nil && !cosmosstorageutils.IsNotFoundError(err) {
				return utils.TrackError(err)
			}
			if observed != nil && observed.Tags[kubeapplierapi.TagControllerName] == RecoveryControllerName {
				// Retire the observer first, so its target cannot recreate a
				// delete desire after the acknowledged ApplyDesire is purged.
				err := readCRUD.Delete(ctx, desire.ResourceID.Name)
				if cosmosstorageutils.IsNotFoundError(err) {
					return nil
				}
				return utils.TrackError(err)
			}
		}
		// Cancel even active recoveries through kube-applier, and retain the
		// observation until it confirms the recovery CR is gone.
		_, err := kubeapplierhelpers.EnsureApplyDesireRemoved(ctx, desire.ResourceID.Name, applyCRUD)
		return err
	}

	readDesires, err := cosmosstorageutils.ListAll(ctx, -1, readCRUD.List)
	if err != nil {
		return utils.TrackError(fmt.Errorf("list recovery ReadDesires: %w", err))
	}
	for _, desire := range readDesires {
		if desire.Tags[kubeapplierapi.TagControllerName] != RecoveryControllerName {
			continue
		}
		// One-shot delivery leaves only the observer. Its persisted target
		// still identifies the CR to remove during cluster deletion.
		resourceID, err := azcorearm.ParseResourceID(kubeapplierapihelpers.ToClusterScopedApplyDesireResourceIDString(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, desire.ResourceID.Name))
		if err != nil {
			return utils.TrackError(err)
		}
		_, err = applyCRUD.Create(ctx, &kubeapplierapi.ApplyDesire{
			CosmosMetadata: coreapi.CosmosMetadata{ResourceID: resourceID, PartitionKey: desire.PartitionKey},
			Spec: kubeapplierapi.ApplyDesireSpec{
				ManagementCluster: desire.Spec.ManagementCluster, TargetItem: desire.Spec.TargetItem,
				Type: kubeapplierapi.ApplyDesireTypeDelete,
			},
			Tags: map[string]string{kubeapplierapi.TagControllerName: RecoveryControllerName},
		}, nil)
		if cosmosstorageutils.IsConflictError(err) {
			return nil
		}
		return utils.TrackError(err)
	}
	return nil
}

// schedulesMatchDesiredPauseState reports whether every Velero Schedule has been
// observed at the pause state the schedule controller is actually driving it to.
//
// The expectation has to be computed the same way ScheduleController does
// (BackupConfig.SchedulePaused, see backups/schedule_controller.go), not from the
// cluster-level BackupScheduleState alone. The deployment-wide --backup-schedule-state
// outranks that field: where it is Disabled and the cluster carries no
// BackupScheduleOverride=Enabled tag, Schedules stay paused: true however this
// controller sets Spec.BackupScheduleState. Asserting an unqualified paused: false
// after a restore therefore waits on a value that will never be written, pinning the
// recovery at InProgress forever on any such deployment (every ci0* environment, which
// is where the e2e recovery specs run).
//
// Both callers set Spec.BackupScheduleState to the state they want before calling, so
// deriving the expectation from it here keeps one source of truth instead of two.
func (c *recoverySyncer) schedulesMatchDesiredPauseState(
	ctx context.Context,
	key controllerutils.HCPClusterKey,
	cluster *coreapi.Cluster,
	serviceProviderCluster *coreapi.ServiceProviderCluster,
) (bool, error) {
	if c.backupConfig == nil {
		return false, fmt.Errorf("backup configuration is required to verify schedule pause state")
	}
	paused := c.backupConfig.SchedulePaused(
		serviceProviderCluster.Spec.BackupScheduleState,
		cluster.ServiceProviderProperties.ExperimentalFeatures.BackupScheduleOverride,
	)
	for _, config := range c.backupConfig.Schedules() {
		schedule := backups.NewScheduledBackup(cluster.ResourceID.String(), "", serviceProviderCluster.Status.HostedClusterNamespace, serviceProviderCluster.Status.ControlPlaneNamespace, config, paused)
		resourceID := kubeapplierapihelpers.ToClusterScopedReadDesireResourceIDString(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, backup.BackupScheduleDesireNamePrefix+config.Name)
		desire, err := c.readDesireLister.GetByResourceID(ctx, resourceID)
		if cosmosstorageutils.IsNotFoundError(err) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("get schedule ReadDesire: %w", err)
		}
		if desire == nil || desire.Status.KubeContent == nil || !meta.IsStatusConditionTrue(desire.Status.Conditions, kubeapplierapi.ConditionTypeSuccessful) {
			return false, nil
		}
		var observed velerov1.Schedule
		if err := json.Unmarshal(desire.Status.KubeContent.Raw, &observed); err != nil {
			return false, fmt.Errorf("decode schedule %s: %w", schedule.Name, err)
		}
		if observed.Name != schedule.Name || observed.Namespace != backup.VeleroNamespace || observed.Spec.Paused != paused {
			return false, nil
		}
	}
	return true, nil
}

// indexOfRecoveryStatus returns the position of recoveryID in Status.Recoveries,
// or -1 when no status has been recorded for it yet.
func indexOfRecoveryStatus(serviceProviderCluster *coreapi.ServiceProviderCluster, recoveryID int) int {
	for i, status := range serviceProviderCluster.Status.Recoveries {
		if status.RecoveryID == recoveryID {
			return i
		}
	}
	return -1
}

// hasActiveRecovery reports whether any request is still awaiting a terminal
// state. Read-only counterpart to findActiveRecovery, which records a status
// when one is missing and so cannot be pointed at a shared informer object.
func hasActiveRecovery(serviceProviderCluster *coreapi.ServiceProviderCluster) bool {
	for _, request := range serviceProviderCluster.Spec.RecoveryRequests {
		i := indexOfRecoveryStatus(serviceProviderCluster, request.RecoveryID)
		if i < 0 || !serviceProviderCluster.Status.Recoveries[i].State.IsTerminal() {
			return true
		}
	}
	return false
}

func findActiveRecovery(serviceProviderCluster *coreapi.ServiceProviderCluster) (*coreapi.RecoveryRequest, *coreapi.RecoveryStatus, error) {
	requestIndex, statusIndex := -1, -1
	for i, request := range serviceProviderCluster.Spec.RecoveryRequests {
		foundStatus := indexOfRecoveryStatus(serviceProviderCluster, request.RecoveryID)
		if foundStatus >= 0 && serviceProviderCluster.Status.Recoveries[foundStatus].State.IsTerminal() {
			continue
		}
		if requestIndex >= 0 {
			return nil, nil, fmt.Errorf("found multiple active recoveries, expected at most 1")
		}
		requestIndex, statusIndex = i, foundStatus
	}
	if requestIndex < 0 {
		return nil, nil, nil
	}
	request := &serviceProviderCluster.Spec.RecoveryRequests[requestIndex]
	if statusIndex < 0 {
		serviceProviderCluster.Status.Recoveries = append(serviceProviderCluster.Status.Recoveries, coreapi.RecoveryStatus{RecoveryID: request.RecoveryID, State: coreapi.RecoveryStatePending})
		statusIndex = len(serviceProviderCluster.Status.Recoveries) - 1
	}
	return request, &serviceProviderCluster.Status.Recoveries[statusIndex], nil
}

func buildRecoveryDesires(key controllerutils.HCPClusterKey, cluster *coreapi.Cluster, serviceProviderCluster *coreapi.ServiceProviderCluster, request *coreapi.RecoveryRequest) (*kubeapplierapi.ApplyDesire, *kubeapplierapi.ReadDesire, error) {
	name := backup.RecoveryDesireName(request.RecoveryID)
	applyID, err := azcorearm.ParseResourceID(kubeapplierapihelpers.ToClusterScopedApplyDesireResourceIDString(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, name))
	if err != nil {
		return nil, nil, err
	}
	readID, err := azcorearm.ParseResourceID(kubeapplierapihelpers.ToClusterScopedReadDesireResourceIDString(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, name))
	if err != nil {
		return nil, nil, err
	}
	recovery := hcprecoveryv1alpha1.HCPRecovery{
		TypeMeta:   metav1.TypeMeta{APIVersion: hcprecoveryv1alpha1.SchemeGroupVersion.String(), Kind: "HCPRecovery"},
		ObjectMeta: metav1.ObjectMeta{Name: backup.HCPRecoveryName(serviceProviderCluster.Status.HostedClusterNamespace, request.RecoveryID), Namespace: hcprecoveryv1alpha1.HCPRecoveryNamespace},
		Spec: hcprecoveryv1alpha1.HCPRecoverySpec{
			HcpClusterAzureResourceID: cluster.ResourceID.String(),
			HostedClusterName:         cluster.CustomerProperties.DNS.BaseDomainPrefix,
			HostedClusterNamespace:    serviceProviderCluster.Status.HostedClusterNamespace,
			ControlPlaneNamespace:     serviceProviderCluster.Status.ControlPlaneNamespace,
			VeleroBackupName:          request.VeleroBackupName,
		},
	}
	raw, err := json.Marshal(recovery)
	if err != nil {
		return nil, nil, err
	}
	target := kubeapplierapi.ResourceReference{
		Group: hcprecoveryv1alpha1.SchemeGroupVersion.Group, Version: hcprecoveryv1alpha1.SchemeGroupVersion.Version,
		Resource: hcprecoveryv1alpha1.HCPRecoveryResource, Namespace: recovery.Namespace, Name: recovery.Name,
	}
	tags := map[string]string{kubeapplierapi.TagControllerName: RecoveryControllerName}
	partition := strings.ToLower(serviceProviderCluster.Status.ManagementClusterResourceID.String())
	return &kubeapplierapi.ApplyDesire{
			CosmosMetadata: coreapi.CosmosMetadata{ResourceID: applyID, PartitionKey: partition},
			Spec: kubeapplierapi.ApplyDesireSpec{
				ManagementCluster: serviceProviderCluster.Status.ManagementClusterResourceID, TargetItem: target,
				Type:            kubeapplierapi.ApplyDesireTypeServerSideApply,
				ServerSideApply: &kubeapplierapi.ServerSideApplyConfig{KubeContent: &runtime.RawExtension{Raw: raw}},
			}, Tags: tags,
		}, &kubeapplierapi.ReadDesire{
			CosmosMetadata: coreapi.CosmosMetadata{ResourceID: readID, PartitionKey: partition},
			Spec:           kubeapplierapi.ReadDesireSpec{ManagementCluster: serviceProviderCluster.Status.ManagementClusterResourceID, TargetItem: target},
			Tags:           tags,
		}, nil
}

func (c *recoverySyncer) updateServiceProviderCluster(ctx context.Context, key controllerutils.HCPClusterKey, serviceProviderCluster, existing *coreapi.ServiceProviderCluster) error {
	if equality.Semantic.DeepEqual(serviceProviderCluster, existing) {
		return nil
	}
	_, err := c.cosmosClient.ServiceProviderClusters(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName).Replace(ctx, serviceProviderCluster, nil)
	if cosmosstorageutils.IsPreconditionFailedError(err) {
		return nil
	}
	return utils.TrackError(err)
}
