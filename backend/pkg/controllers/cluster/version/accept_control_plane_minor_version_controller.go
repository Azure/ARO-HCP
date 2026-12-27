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

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/kubeapplierhelpers"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/database/listers/fleetlisters"
	"github.com/Azure/ARO-HCP/internal/database/listers/kubeapplierlisters"
	unionkubeapplierinformers "github.com/Azure/ARO-HCP/internal/database/unioninformers/kubeapplier"
	"github.com/Azure/ARO-HCP/internal/utils"
	"github.com/Azure/ARO-HCP/internal/utils/apihelpers"
)

const AcceptControlPlaneMinorVersionControllerName = "AcceptControlPlaneMinorVersion"

type acceptControlPlaneMinorVersionSyncer struct {
	resourcesDBClient            corecosmosstorage.ResourcesDBClient
	clusterLister                corelisters.ClusterLister
	serviceProviderClusterLister corelisters.ServiceProviderClusterLister
	readDesireLister             kubeapplierlisters.ReadDesireLister
	rolloutLister                fleetlisters.ControlPlaneVersionRolloutLister
}

func NewAcceptControlPlaneMinorVersionController(
	resourcesDBClient corecosmosstorage.ResourcesDBClient,
	informers coreinformers.BackendInformers,
	kubeApplierInformers *unionkubeapplierinformers.UnionKubeApplierInformers,
	rolloutLister fleetlisters.ControlPlaneVersionRolloutLister,
) controllerutils.Controller {
	_, clusters := informers.Clusters()
	_, serviceProviderClusters := informers.ServiceProviderClusters()
	_, readDesires := kubeApplierInformers.ReadDesires()
	syncer := &acceptControlPlaneMinorVersionSyncer{
		resourcesDBClient:            resourcesDBClient,
		clusterLister:                clusters,
		serviceProviderClusterLister: serviceProviderClusters,
		readDesireLister:             readDesires,
		rolloutLister:                rolloutLister,
	}
	controller := controllerutils.NewClusterWatchingController(AcceptControlPlaneMinorVersionControllerName,
		resourcesDBClient, informers, kubeApplierInformers, time.Minute, syncer)
	controller.AddInterestingResource(coreapi.ClusterResourceType, "*")
	controller.AddInterestingResource(coreapi.ServiceProviderClusterResourceType, coreapi.ServiceProviderClusterResourceName)
	controller.AddInterestingResource(kubeapplierapi.ClusterScopedReadDesireResourceType, kubeapplierapi.ReadDesireNameReadonlyHostedCluster)
	// Fleet pin changes are rechecked at the periodic resync.
	return controller
}

func (c *acceptControlPlaneMinorVersionSyncer) SyncOnce(ctx context.Context, key controllerutils.HCPClusterKey) error {
	logger := utils.LoggerFromContext(ctx)
	cluster, err := c.clusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get Cluster: %w", err))
	}
	if cluster.ServiceProviderProperties.DeletionTimestamp != nil {
		return nil
	}
	serviceProviderCluster, err := c.serviceProviderClusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get ServiceProviderCluster: %w", err))
	}

	version := serviceProviderCluster.Spec.ControlPlaneVersion
	requestedVersionID := cluster.CustomerProperties.Version.ID
	if len(requestedVersionID) == 0 {
		return utils.TrackError(fmt.Errorf("requested control plane version ID is missing"))
	}
	requestedVersion, err := semver.ParseTolerant(requestedVersionID)
	if err != nil {
		return utils.TrackError(fmt.Errorf("invalid requested control plane version %q: %w", requestedVersionID, err))
	}
	requestedMinor := fmt.Sprintf("%d.%d", requestedVersion.Major, requestedVersion.Minor)

	// The minor to accept this pass. An EUS upgrade walks the bridge one minor at a time
	// (4.20 -> 4.21 -> 4.22), and the release-image controller only resolves the image once the
	// accepted minor equals the desired step's minor; accepting the requested minor directly would
	// strand the intermediate bridge release and stall the upgrade. So for EUS, track the rollout's
	// current desired step while it is still below the requested minor. Non-EUS upgrades advance one
	// minor at a time, so desired already sits in the requested minor and the requested minor is used.
	targetVersion := requestedVersion
	targetMinor := requestedMinor
	isIntermediateEUSStep := false
	if cluster.CustomerProperties.Version.ChannelGroup == metadataapi.ChannelGroupEus {
		if desired := version.DesiredVersion; desired != nil && desired.Major == requestedVersion.Major && desired.Minor < requestedVersion.Minor {
			targetVersion = *desired
			targetMinor = fmt.Sprintf("%d.%d", desired.Major, desired.Minor)
			isIntermediateEUSStep = true
		}
	}

	if version.AcceptedMinorVersion == nil {
		return c.writeAcceptedMinor(ctx, key, serviceProviderCluster, targetMinor)
	}

	acceptedMinor := *version.AcceptedMinorVersion
	if acceptedMinor == targetMinor {
		return nil
	}
	currentAcceptedMinorVersion, err := semver.ParseTolerant(acceptedMinor)
	if err != nil {
		return utils.TrackError(fmt.Errorf("invalid accepted control plane minor %q: %w", acceptedMinor, err))
	}
	if err := validateControlPlaneMinorUpgrade(currentAcceptedMinorVersion, targetVersion); err != nil {
		return utils.TrackError(fmt.Errorf("failed to classify control plane minor change: %w", err))
	}

	// A fleet or cluster pin authorizes jumping straight to the customer-requested minor. An
	// intermediate EUS bridge minor has no rollout channel and is never pin-authorized; it is always
	// gated on observed control-plane readiness below.
	if !isIntermediateEUSStep {
		pinned, err := c.hasAuthorizedPin(ctx, cluster, serviceProviderCluster, requestedMinor)
		if err != nil {
			return utils.TrackError(fmt.Errorf("failed to check pin for control plane minor %s: %w", requestedMinor, err))
		}
		if pinned {
			return c.writeAcceptedMinor(ctx, key, serviceProviderCluster, requestedMinor)
		}
	}

	observedHostedCluster, observationSucceeded, err := kubeapplierhelpers.GetCachedHostedClusterForCluster(ctx, c.readDesireLister, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to read observed HostedCluster: %w", err))
	}
	if observedHostedCluster == nil || !observationSucceeded {
		logger.Info("Waiting for a successful HostedCluster observation before accepting control plane minor", "targetMinor", targetMinor)
		return nil
	}
	decision, err := evaluateControlPlaneMinorUpgradeDecision(observedHostedCluster.Status.Conditions)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to evaluate HostedCluster conditions for control plane minor %s: %w", targetMinor, err))
	}

	if !decision.eligible {
		logger.Info("Control plane minor acceptance blocked", "targetMinor", targetMinor, "condition", decision.conditionType, "reason", decision.reason, "message", decision.message)
		return nil
	}
	return c.writeAcceptedMinor(ctx, key, serviceProviderCluster, targetMinor)
}

func (c *acceptControlPlaneMinorVersionSyncer) hasAuthorizedPin(ctx context.Context, cluster *coreapi.Cluster, serviceProviderCluster *coreapi.ServiceProviderCluster, requestedMinor string) (bool, error) {
	pinnedVersion := serviceProviderCluster.Spec.PinnedVersion.ExactVersion
	if pinnedVersion != nil && fmt.Sprintf("%d.%d", pinnedVersion.Major, pinnedVersion.Minor) == requestedMinor {
		// A pin retained from a previous minor cannot authorize this request.
		return true, nil
	}
	if cluster.ServiceProviderProperties.ExperimentalFeatures.ControlPlaneExactVersion != nil {
		// A customer exact-version request takes precedence over fleet
		// selection and does not authorize a minor eligibility override.
		return false, nil
	}

	channel := cluster.CustomerProperties.Version.ChannelGroup + "-" + requestedMinor
	rollout, err := c.rolloutLister.Get(ctx, channel)
	if err != nil {
		return false, utils.TrackError(fmt.Errorf("failed to get ControlPlaneVersionRollout %q: %w", channel, err))
	}
	return apihelpers.HasActiveControlPlaneRolloutPin(&rollout.Spec), nil
}

func (c *acceptControlPlaneMinorVersionSyncer) writeAcceptedMinor(ctx context.Context, key controllerutils.HCPClusterKey, serviceProviderCluster *coreapi.ServiceProviderCluster, minor string) error {
	replacement := serviceProviderCluster.DeepCopy()
	replacement.Spec.ControlPlaneVersion.AcceptedMinorVersion = &minor
	_, err := c.resourcesDBClient.ServiceProviderClusters(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName).Replace(ctx, replacement, nil)
	if cosmosstorageutils.IsPreconditionFailedError(err) {
		return nil // Re-evaluate against the fresh SPC on the next reconcile.
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to write accepted control plane minor %s: %w", minor, err))
	}
	utils.LoggerFromContext(ctx).Info("Recorded accepted control plane minor", "acceptedMinor", minor)
	return nil
}
