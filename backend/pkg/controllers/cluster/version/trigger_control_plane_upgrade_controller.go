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

package version

import (
	"context"
	"fmt"
	"time"

	"github.com/blang/semver/v4"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilsclock "k8s.io/utils/clock"

	arohcpv1alpha1 "github.com/openshift-online/ocm-sdk-go/arohcp/v1alpha1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	controllerutil "github.com/Azure/ARO-HCP/internal/controllerutils"
	"github.com/Azure/ARO-HCP/internal/cpoutofband"
	cpoutofbandhelpers "github.com/Azure/ARO-HCP/internal/cpoutofband/helpers"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/database/listers/fleetlisters"
	unionkubeapplierinformers "github.com/Azure/ARO-HCP/internal/database/unioninformers/kubeapplier"
	"github.com/Azure/ARO-HCP/internal/ocm"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// clusterCreateGracePeriod is how long after a cluster's CreatedAt we suppress
// automatic upgrade triggering while an active Create operation is still in
// flight. After this window the create is expected to have finished, so resuming
// upgrade triggering is safe.
const clusterCreateGracePeriod = 2 * time.Hour

// triggerControlPlaneUpgradeSyncer is a Cluster syncer that triggers control plane upgrades
type triggerControlPlaneUpgradeSyncer struct {
	clock                        utilsclock.PassiveClock
	resourcesDBClient            corecosmosstorage.ResourcesDBClient
	clusterLister                corelisters.ClusterLister
	clusterServiceClient         ocm.ClusterServiceClientSpec
	activeOperationLister        corelisters.ActiveOperationLister
	serviceProviderClusterLister corelisters.ServiceProviderClusterLister
	rolloutLister                fleetlisters.ControlPlaneVersionRolloutLister
}

var _ controllerutils.ClusterSyncer = (*triggerControlPlaneUpgradeSyncer)(nil)

const TriggerControlPlaneUpgradeControllerName = "TriggerControlPlaneUpgrade"

// NewTriggerControlPlaneUpgradeController creates a new controller that triggers control plane upgrades.
// It monitors clusters where the desired version differs from the actual version and calls
// the version service API to initiate the upgrade.
//
// The version service API is idempotent:
//   - If desiredVersion == current cluster version: NOOP
//   - Otherwise: Initiate the upgrade to desiredVersion
func NewTriggerControlPlaneUpgradeController(
	clock utilsclock.PassiveClock,
	resourcesDBClient corecosmosstorage.ResourcesDBClient,
	clusterLister corelisters.ClusterLister,
	clusterServiceClient ocm.ClusterServiceClientSpec,
	activeOperationLister corelisters.ActiveOperationLister,
	serviceProviderClusterLister corelisters.ServiceProviderClusterLister,
	rolloutLister fleetlisters.ControlPlaneVersionRolloutLister,
	informers coreinformers.BackendInformers,
	kubeApplierInformers *unionkubeapplierinformers.UnionKubeApplierInformers,
) controllerutils.Controller {
	syncer := &triggerControlPlaneUpgradeSyncer{
		clock:                        clock,
		resourcesDBClient:            resourcesDBClient,
		clusterLister:                clusterLister,
		clusterServiceClient:         clusterServiceClient,
		activeOperationLister:        activeOperationLister,
		serviceProviderClusterLister: serviceProviderClusterLister,
		rolloutLister:                rolloutLister,
	}

	controller := controllerutils.NewClusterWatchingController(
		TriggerControlPlaneUpgradeControllerName,
		resourcesDBClient,
		informers,
		kubeApplierInformers,
		1*time.Minute,
		syncer,
	)
	controller.AddInterestingResource(coreapi.ClusterResourceType, "*")
	controller.AddInterestingResource(coreapi.ServiceProviderClusterResourceType, coreapi.ServiceProviderClusterResourceName)
	controller.AddInterestingResource(coreapi.OperationStatusResourceType, "*")

	return controller
}

// SyncOnce performs a single reconciliation to trigger a control plane upgrade if needed.
//
// High-level flow:
//  1. Fetch the customer's desired cluster configuration and service provider state
//  2. Check if desiredVersion differs from latest actual version
//  3. If different, call version service API to trigger upgrade
//  4. The version service API is idempotent and handles the actual upgrade orchestration
func (c *triggerControlPlaneUpgradeSyncer) SyncOnce(ctx context.Context, key controllerutils.HCPClusterKey) error {
	logger := utils.LoggerFromContext(ctx)
	existingCluster, err := c.clusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil // cluster doesn't exist, no work to do
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get Cluster: %w", err))
	}
	existingServiceProviderCluster, err := c.serviceProviderClusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		// CreateServiceProviderCluster will populate it; we'll be re-enqueued via the ServiceProviderCluster informer.
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get ServiceProviderCluster: %w", err))
	}

	if existingCluster.ServiceProviderProperties.DeletionTimestamp != nil {
		return c.setMonitoringCondition(ctx, key, existingServiceProviderCluster, metav1.ConditionFalse, "Deleting", "Cluster deletion has been requested.")
	}
	if existingCluster.ServiceProviderProperties.ClusterServiceDeletionTimestamp != nil {
		return c.setMonitoringCondition(ctx, key, existingServiceProviderCluster, metav1.ConditionFalse, "Uninstalling", "Cluster Service deletion has been dispatched.")
	}
	if existingCluster.ServiceProviderProperties.ClusterServiceID == nil {
		return nil
	}

	// here we check to see if we should be triggering an upgrade. We do this by
	// 1. if the cluster was created more than two hours ago, then we can run
	// 2. if there is no active operation that is a create, then we can run
	shouldRun, err := c.shouldTriggerUpgrade(ctx, existingCluster)
	if err != nil {
		logger.Error(err, "error determining if control plane upgrade should be triggered")
	} else if !shouldRun {
		logger.Info("Skipping control plane upgrade trigger", "cluster", existingCluster.Name)
		return nil
	}

	desiredVersion := existingServiceProviderCluster.Spec.ControlPlaneVersion.DesiredVersion
	if desiredVersion == nil {
		return nil // No desired version set
	}

	// No active version yet (installation ongoing); skip upgrade trigger.
	if len(existingServiceProviderCluster.Status.ControlPlaneVersion.ActiveVersions) == 0 {
		return nil
	}

	// Get latest actual version from active versions
	actualLatestVersion := existingServiceProviderCluster.Status.ControlPlaneVersion.ActiveVersions[0].Version
	if actualLatestVersion == nil {
		return utils.TrackError(fmt.Errorf("latest active control plane version is missing"))
	}

	// If desired version matches latest actual version, nothing to do
	if desiredVersion.EQ(*actualLatestVersion) {
		return nil
	}

	effectiveDesiredVersion := desiredVersion
	if cpoutofband.IsOutOfBandControlPlaneVersion(desiredVersion.String()) {
		// Z-only pin within same Major/Minor (X.Y) stays out of band via HostedCluster controlPlaneRelease. Don't tell CS.
		if desiredVersion.Major == actualLatestVersion.Major && desiredVersion.Minor == actualLatestVersion.Minor {
			return nil
		}
		// Major/Minor change while pinned (X or Y, e.g. 4.19.99 -> 4.20.99 or 4.19.99 -> 5.0.99):
		// tell CS the recognized version for the new Y-stream so the upgrade still flows through.
		substitute, err := cpoutofbandhelpers.RecognizedVersionForOutOfBandPin(ctx, c.rolloutLister, existingCluster, *desiredVersion)
		if err != nil {
			return utils.TrackError(err)
		}
		effectiveDesiredVersion = substitute
	}

	// Only dispatch candidates depend on CS. Converged/initializing clusters
	// neither poll CS nor write an initial Active condition across the fleet.
	csCtx, cancel := context.WithTimeout(ctx, controllerutils.CSReadTimeout)
	csStatus, csErr := c.clusterServiceClient.GetClusterStatus(csCtx, *existingCluster.ServiceProviderProperties.ClusterServiceID)
	cancel()
	if csErr != nil {
		return utils.TrackError(fmt.Errorf("failed to observe cluster lifecycle before upgrade: %w", csErr))
	}
	if csStatus == nil || csStatus.State() == "" {
		return utils.TrackError(fmt.Errorf("cluster service returned no cluster lifecycle state"))
	}
	uninstalling := csStatus.State() == arohcpv1alpha1.ClusterStateUninstalling
	if existingCluster.ServiceProviderProperties.ClusterServiceUninstallingObserved != uninstalling {
		clusterReplacement := existingCluster.DeepCopy()
		clusterReplacement.ServiceProviderProperties.ClusterServiceUninstallingObserved = uninstalling
		_, err = c.resourcesDBClient.HCPClusters(key.SubscriptionID, key.ResourceGroupName).Replace(ctx, clusterReplacement, nil)
		if cosmosstorageutils.IsPreconditionFailedError(err) {
			return nil
		}
		if err != nil {
			return utils.TrackError(fmt.Errorf("failed to retain cluster uninstallation observation: %w", err))
		}
	}
	if uninstalling {
		return c.setMonitoringCondition(ctx, key, existingServiceProviderCluster, metav1.ConditionFalse, "Uninstalling", "Cluster Service is uninstalling the cluster.")
	}
	if err := c.setMonitoringCondition(ctx, key, existingServiceProviderCluster, metav1.ConditionTrue, "Active", "Cluster is not deleting or uninstalling."); err != nil {
		return err
	}
	return c.createUpgradePolicyIfNeeded(ctx, effectiveDesiredVersion, *existingCluster.ServiceProviderProperties.ClusterServiceID)
}

func (c *triggerControlPlaneUpgradeSyncer) setMonitoringCondition(ctx context.Context, key controllerutils.HCPClusterKey, existing *coreapi.ServiceProviderCluster, status metav1.ConditionStatus, reason, message string) error {
	previous := apimeta.FindStatusCondition(existing.Status.Conditions, coreapi.ControlPlaneUpgradeMonitoringEnabled)
	// Active is implied until teardown is observed. Only write True to recover
	// from an existing disabled/unknown observation, not to initialize every SPC.
	if status == metav1.ConditionTrue && previous == nil {
		return nil
	}
	replacement := existing.DeepCopy()
	apimeta.SetStatusCondition(&replacement.Status.Conditions, metav1.Condition{
		Type: coreapi.ControlPlaneUpgradeMonitoringEnabled, Status: status,
		Reason: reason, Message: message, LastTransitionTime: metav1.NewTime(c.clock.Now()),
	})
	if !controllerutil.NeedsUpdate(existing.Status.Conditions, replacement.Status.Conditions) {
		return nil
	}
	_, err := c.resourcesDBClient.ServiceProviderClusters(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName).Replace(ctx, replacement, nil)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to update upgrade monitoring lifecycle: %w", err))
	}
	return nil
}

// createUpgradePolicyIfNeeded ensures a control plane upgrade policy exists for the desired version.
// It creates a new policy only if the most recently created policy does not match the desired version.
//
// The method:
//  1. Queries existing upgrade policies from Cluster Service (sorted by creation_timestamp desc)
//  2. Checks if the latest policy matches the desired version - returns nil if it does
//  3. Otherwise, creates a new upgrade policy with the desired version
func (c *triggerControlPlaneUpgradeSyncer) createUpgradePolicyIfNeeded(ctx context.Context, desiredVersion *semver.Version, clusterServiceID metadataapi.InternalID) error {
	logger := utils.LoggerFromContext(ctx)

	// Query existing control plane upgrade policies from Cluster Service
	csCtx, cancel := context.WithTimeout(ctx, controllerutils.CSWriteTimeout)
	defer cancel()

	iterator := c.clusterServiceClient.ListControlPlaneUpgradePolicies(clusterServiceID, "creation_timestamp desc")

	// Only create a new upgrade policy if the latest created policy doesn't match the desired version
	for policy := range iterator.Items(csCtx) {
		// Only check the first (latest) policy
		if latestPolicyVersion, ok := policy.GetVersion(); ok {
			if latestPolicyVersion == desiredVersion.String() {
				return nil
			}
		}
		break // Only need to check the first policy
	}

	if err := iterator.GetError(); err != nil {
		return utils.TrackError(fmt.Errorf("failed to list control plane upgrade policies: %w", err))
	}

	// Create a new control plane upgrade policy for the desired version
	logger.Info("Creating control plane upgrade policy", "desiredVersion", desiredVersion)

	_, policyErr := c.clusterServiceClient.PostControlPlaneUpgradePolicy(csCtx, clusterServiceID, arohcpv1alpha1.NewControlPlaneUpgradePolicy().Version(desiredVersion.String()))
	if policyErr != nil {
		return utils.TrackError(fmt.Errorf("failed to create control plane upgrade policy: %w", policyErr))
	}

	logger.Info("Successfully created control plane upgrade policy", "desiredVersion", desiredVersion)

	return nil
}

// shouldTriggerUpgrade decides whether the syncer should trigger a control
// plane upgrade on this pass. It returns true when ANY of:
//
//  1. The cluster's ARM CreatedAt is older than clusterCreateGracePeriod —
//     past that window the create flow is expected to be done and triggering
//     an upgrade cannot race the initial creation.
//  2. There is no active Create operation for the cluster itself — without a
//     create in flight there is nothing to race with, so we can run.
//
// Otherwise (cluster still young, Create in flight) we skip so a freshly
// created cluster doesn't have a control plane upgrade policy posted while
// creation is still in progress.
func (c *triggerControlPlaneUpgradeSyncer) shouldTriggerUpgrade(ctx context.Context, cluster *coreapi.Cluster) (bool, error) {
	logger := utils.LoggerFromContext(ctx)
	if c.clusterOlderThanGracePeriod(cluster) {
		logger.Info("Cluster is older than grace period, skipping upgrade trigger", "cluster", cluster.Name)
		return true, nil
	}
	hasCreate, err := c.clusterHasActiveCreateOperation(ctx, cluster)
	if err != nil {
		logger.Error(err, "Failed to check if cluster has active create operation, checking upgrade trigger", "cluster", cluster.Name)
		return true, err
	}
	if hasCreate {
		logger.Info("Cluster has active create operation", "cluster", cluster.Name, "hasCreate", hasCreate)
		return false, nil
	}
	return true, nil
}

// clusterOlderThanGracePeriod returns true when the cluster's ARM CreatedAt
// is more than clusterCreateGracePeriod in the past. A missing CreatedAt is
// treated as "old enough" so a malformed document does not pin the controller
// in skip-forever mode.
func (c *triggerControlPlaneUpgradeSyncer) clusterOlderThanGracePeriod(cluster *coreapi.Cluster) bool {
	if cluster.SystemData == nil || cluster.SystemData.CreatedAt == nil {
		return true
	}
	return c.clock.Since(*cluster.SystemData.CreatedAt) > clusterCreateGracePeriod
}

// clusterHasActiveCreateOperation reports whether there is a non-terminal
// Create operation whose ExternalID is the cluster itself. Operations on
// child resources (node pools, external auths) under the cluster are
// ignored on purpose: they don't gate control-plane upgrade triggering.
func (c *triggerControlPlaneUpgradeSyncer) clusterHasActiveCreateOperation(ctx context.Context, cluster *coreapi.Cluster) (bool, error) {
	logger := utils.LoggerFromContext(ctx)
	if len(cluster.ServiceProviderProperties.ActiveOperationID) == 0 {
		logger.Info("Cluster has no active create operation", "cluster", cluster.Name)
		return false, nil
	}
	operation, err := c.activeOperationLister.Get(ctx, cluster.ResourceID.SubscriptionID, cluster.ServiceProviderProperties.ActiveOperationID)
	if err != nil {
		return false, fmt.Errorf("failed to get operations %q for cluster: %w", cluster.ServiceProviderProperties.ActiveOperationID, err)
	}
	if operation.Request != cosmosstorageutils.OperationRequestCreate {
		logger.Info("Cluster has active create operation but it is not a create operation", "cluster", cluster.Name, "operation", operation.Request)
		return false, nil
	}
	if operation.Status.IsTerminal() {
		logger.Info("Cluster has active create operation but it is terminal", "cluster", cluster.Name, "operation", operation.Request)
		return false, nil
	}
	logger.Info("Cluster has active create operation", "cluster", cluster.Name, "operation", operation.Request)
	return true, nil
}
