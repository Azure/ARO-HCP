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

package rollout

import (
	"context"
	"fmt"
	"time"

	"github.com/blang/semver/v4"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilsclock "k8s.io/utils/clock"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	clusterversion "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/version"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/admission"
	"github.com/Azure/ARO-HCP/internal/cpoutofband"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/database/listers/fleetlisters"
	"github.com/Azure/ARO-HCP/internal/utils"
	"github.com/Azure/ARO-HCP/internal/utils/apihelpers"
)

const MinorUpgradeNormalClusterDesiredVersionControllerName = "MinorUpgradeNormalClusterDesiredVersion"

// minorUpgradeNormalClusterDesiredVersionSyncer updates a cluster's desired
// version from its requested channel, without progressive rollout gates or writes
// to ControlPlaneVersionRollout conditions.
type minorUpgradeNormalClusterDesiredVersionSyncer struct {
	clock                         utilsclock.PassiveClock
	resourcesDBClient             corecosmosstorage.ResourcesDBClient
	clusterLister                 corelisters.ClusterLister
	nodePoolLister                corelisters.NodePoolLister
	serviceProviderNodePoolLister corelisters.ServiceProviderNodePoolLister
	serviceProviderClusterLister  corelisters.ServiceProviderClusterLister
	rolloutLister                 fleetlisters.ControlPlaneVersionRolloutLister
	bridgeSelector                BridgeVersionSelector
	enqueueAfter                  controllerutils.AfterEnqueuer
}

func NewMinorUpgradeNormalClusterDesiredVersionController(clock utilsclock.PassiveClock, resourcesDBClient corecosmosstorage.ResourcesDBClient, informers coreinformers.BackendInformers, rolloutLister fleetlisters.ControlPlaneVersionRolloutLister, bridgeSelector BridgeVersionSelector) controllerutils.Controller {
	_, clusterLister := informers.Clusters()
	_, nodePoolLister := informers.NodePools()
	_, serviceProviderNodePoolLister := informers.ServiceProviderNodePools()
	_, serviceProviderClusterLister := informers.ServiceProviderClusters()
	// Default to the live Cincinnati-backed selector so EUS stepwise selection never dereferences a
	// nil bridgeSelector; callers that do not need EUS behavior may pass nil.
	if bridgeSelector == nil {
		bridgeSelector = NewCincinnatiBridgeVersionSelector()
	}
	syncer := &minorUpgradeNormalClusterDesiredVersionSyncer{
		clock: clock, resourcesDBClient: resourcesDBClient, clusterLister: clusterLister,
		nodePoolLister: nodePoolLister, serviceProviderNodePoolLister: serviceProviderNodePoolLister,
		serviceProviderClusterLister: serviceProviderClusterLister, rolloutLister: rolloutLister,
		bridgeSelector: bridgeSelector,
	}
	controller := controllerutils.NewClusterWatchingController(
		MinorUpgradeNormalClusterDesiredVersionControllerName, resourcesDBClient, informers, nil, time.Minute, syncer)
	controller.AddInterestingResource(coreapi.ClusterResourceType, "*")
	controller.AddInterestingResource(coreapi.ServiceProviderClusterResourceType, coreapi.ServiceProviderClusterResourceName)
	controller.AddInterestingResource(fleetapi.ControlPlaneVersionRolloutResourceType, "*")
	controller.AddInterestingResource(coreapi.NodePoolResourceType, "*")
	controller.AddInterestingResource(coreapi.ServiceProviderNodePoolResourceType, coreapi.ServiceProviderNodePoolResourceName)
	nodePoolInformer, _ := informers.NodePools()
	serviceProviderNodePoolInformer, _ := informers.ServiceProviderNodePools()
	if err := controller.QueueForDescendantInformers(0, 2, nodePoolInformer, serviceProviderNodePoolInformer); err != nil {
		panic(err)
	}

	if enqueuer, ok := controller.(controllerutils.AfterEnqueuer); ok {
		syncer.enqueueAfter = enqueuer
	} else {
		panic(fmt.Sprintf("%s controller must implement AfterEnqueuer", MinorUpgradeNormalClusterDesiredVersionControllerName))
	}
	return controller
}

func (c *minorUpgradeNormalClusterDesiredVersionSyncer) NeedsWork(cluster *coreapi.Cluster, serviceProviderCluster *coreapi.ServiceProviderCluster) bool {
	if hasForcedVersion(cluster, serviceProviderCluster) {
		return false
	}
	desired := serviceProviderCluster.Spec.ControlPlaneVersion.DesiredVersion
	if desired == nil {
		return false
	}
	requested, err := semver.ParseTolerant(cluster.CustomerProperties.Version.ID)
	if err != nil {
		return false
	}
	// Ownership ends once desired reaches the requested minor; comparing only the minor is intentional.
	// Within a minor the control plane needs no graph stepping (HyperShift drives it from the release
	// image directly, CS has every z-stream row, and the channel and skew are unchanged), so z-stream
	// progression to the channel best is safely handed to progressive/Immediate rollout.
	return minorString(requested) != minorString(*desired)
}

func (c *minorUpgradeNormalClusterDesiredVersionSyncer) SyncOnce(ctx context.Context, key controllerutils.HCPClusterKey) error {
	logger := utils.LoggerFromContext(ctx)
	logger.Info("Syncing minor upgrade desired version")
	serviceProviderCluster, err := c.serviceProviderClusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		logger.Info("Waiting for ServiceProviderCluster")
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get ServiceProviderCluster: %w", err))
	}
	cluster, err := c.clusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		logger.Info("Cluster no longer exists")
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get cluster: %w", err))
	}
	yStreamChannel, ok := clusterYStreamChannel(cluster)
	if !ok {
		return utils.TrackError(fmt.Errorf("cannot determine requested channel: channel group %q, requested version %q", cluster.CustomerProperties.Version.ChannelGroup, cluster.CustomerProperties.Version.ID))
	}
	if !c.NeedsWork(cluster, serviceProviderCluster) {
		return nil
	}
	rollout, err := c.rolloutLister.Get(ctx, yStreamChannel)
	if cosmosstorageutils.IsNotFoundError(err) {
		logger.Info("Waiting for rollout", "ystreamChannel", yStreamChannel, "retryAfter", 10*time.Second)
		c.enqueueAfter.EnqueueAfter(key, 10*time.Second)
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get rollout %q: %w", yStreamChannel, err))
	}
	if effectiveExactVersion(&rollout.Spec) == nil {
		logger.Info("Waiting for best version", "ystreamChannel", yStreamChannel, "retryAfter", 10*time.Second)
		c.enqueueAfter.EnqueueAfter(key, 10*time.Second)
		return nil
	}
	best := *effectiveExactVersion(&rollout.Spec)
	bestIsPin := apihelpers.HasActiveControlPlaneRolloutPin(&rollout.Spec)
	target, err := c.stepTarget(ctx, cluster, serviceProviderCluster, yStreamChannel, best, bestIsPin, rollout.Spec.BestExactVersion)
	if err != nil {
		return utils.TrackError(err)
	}
	// Skip the write when the desired version already resolves to target with a transition
	// time recorded. During an in-progress EUS bridge the requested minor still differs from
	// desired, so NeedsWork stays true every reconcile; re-persisting an unchanged target
	// would only bump the document version, self-requeue, and repeat graph queries.
	currentDesired := serviceProviderCluster.Spec.ControlPlaneVersion.DesiredVersion
	if currentDesired != nil && currentDesired.EQ(target) && !serviceProviderCluster.Spec.ControlPlaneVersion.DesiredVersionLastTransitionTime.IsZero() {
		return nil
	}
	if err := c.validateNodePoolSkew(ctx, key, target); err != nil {
		return utils.TrackError(fmt.Errorf("cannot assign minor upgrade target %s: %w", target, err))
	}
	replacement := serviceProviderCluster.DeepCopy()
	setDesiredVersion(replacement, &target, metav1.Time{Time: c.clock.Now()})
	if _, err := c.resourcesDBClient.ServiceProviderClusters(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName).Replace(ctx, replacement, nil); cosmosstorageutils.IsPreconditionFailedError(err) {
		logger.Info("Write conflicted; waiting for informer to provide current resource")
		return nil
	} else if err != nil {
		return utils.TrackError(fmt.Errorf("failed to update desired version for minor upgrade: %w", err))
	}
	logger.Info("Updated desired version for minor upgrade", "ystreamChannel", yStreamChannel, "desiredVersion", target.String())
	return nil
}

// stepTarget resolves the desired version to assign this pass. For non-eus clusters, or when the
// control plane has already reached the requested minor, it returns the rollout best version. For an
// eus cluster still below the requested minor it advances one graph edge per completed release toward
// the target: the control plane can only upgrade to a direct successor of its current version, so a
// 4.20 -> 4.22 EUS upgrade is walked 4.20.48 -> 4.20.49 -> 4.21.45 -> 4.22.25 one hop at a time. The
// destination is the rollout best version when it is an authoritative pin (held if unreachable), else
// the release in the requested minor reachable from where the control plane currently sits. recognizedBest
// is the channel's graph-derived best (rollout Spec.BestExactVersion), used to plan the bridge when the
// authoritative pin is an out-of-band build absent from Cincinnati.
func (c *minorUpgradeNormalClusterDesiredVersionSyncer) stepTarget(ctx context.Context, cluster *coreapi.Cluster, serviceProviderCluster *coreapi.ServiceProviderCluster, yStreamChannel string, best semver.Version, bestIsPin bool, recognizedBest *semver.Version) (semver.Version, error) {
	if cluster.CustomerProperties.Version.ChannelGroup != clusterversion.EUSChannelGroup {
		return best, nil
	}
	requested, err := semver.ParseTolerant(cluster.CustomerProperties.Version.ID)
	if err != nil {
		return semver.Version{}, fmt.Errorf("failed to parse requested version %q: %w", cluster.CustomerProperties.Version.ID, err)
	}
	highest := highestCompletedActiveVersion(serviceProviderCluster.Status.ControlPlaneVersion.ActiveVersions)
	if highest == nil {
		// No completed control-plane observation yet, so we cannot tell which edge to take next;
		// hold the current desired version and wait for the backend to mirror a completed active
		// version rather than jumping ahead and skipping an edge. NeedsWork gates SyncOnce on a
		// non-nil desired version, so it is set in the normal path; fall back to best defensively if
		// it is ever nil rather than dereferencing a nil pointer.
		if desired := serviceProviderCluster.Spec.ControlPlaneVersion.DesiredVersion; desired != nil {
			return *desired, nil
		}
		return best, nil
	}
	// Once the control plane has reached the requested minor (same major), z-stream movement within it
	// is normal best behavior. Cross-major requests are not eus upgrades and also defer to best.
	if requested.Major != highest.Major || requested.Minor <= highest.Minor {
		return best, nil
	}
	// Reuse an already-assigned step until the control plane completes it. While a hop is in flight the
	// completed version has not yet caught up to desired, so desired is strictly greater than highest;
	// re-selecting every reconcile would re-query Cincinnati needlessly and could retarget mid-rollout.
	currentDesired := serviceProviderCluster.Spec.ControlPlaneVersion.DesiredVersion
	if currentDesired != nil && currentDesired.GT(*highest) && currentDesired.Minor <= requested.Minor {
		return *currentDesired, nil
	}
	// An out-of-band current build carries a prerelease suffix (e.g. a pinned 4.20.48-assembly.art...
	// release) and is absent from Cincinnati, so the graph walk below would find no start node and fail
	// every reconcile. This happens after an exact-version pin is removed and a minor upgrade requested.
	// Move the control plane onto a recognized release in its own minor first; once that completes, the
	// graph walk proceeds from a known node.
	if len(highest.Pre) > 0 {
		sameMinorBest, err := c.recognizedSameMinorBest(ctx, cluster.CustomerProperties.Version.ChannelGroup, *highest)
		if err != nil {
			return semver.Version{}, err
		}
		if sameMinorBest != nil && sameMinorBest.GT(*highest) {
			return *sameMinorBest, nil
		}
		// No recognized same-minor release ahead yet; hold rather than querying the graph with an
		// unrecognized start node.
		if currentDesired != nil {
			return *currentDesired, nil
		}
		return *highest, nil
	}
	// An authoritative pin that is an out-of-band build (e.g. 4.22.24-assembly.art...) is absent from
	// Cincinnati, so it cannot be a graph destination for the bridge walk. Plan the bridge toward the
	// channel's recognized graph best in the pin's minor instead; the handoff to the exact out-of-band
	// pin happens once the control plane reaches the requested minor (handled above where
	// requested.Minor <= highest.Minor returns best). Hold if no recognized release is available yet.
	destination, destinationIsPin := best, bestIsPin
	if bestIsPin && cpoutofband.IsOutOfBandControlPlaneVersion(best.String()) {
		if recognizedBest == nil || cpoutofband.IsOutOfBandControlPlaneVersion(recognizedBest.String()) {
			if currentDesired != nil {
				return *currentDesired, nil
			}
			return *highest, nil
		}
		destination, destinationIsPin = *recognizedBest, false
	}
	next, err := c.bridgeSelector.NextStepVersionForChannel(ctx, yStreamChannel, *highest, destination, destinationIsPin)
	if err != nil {
		return semver.Version{}, fmt.Errorf("failed to select next eus step for channel %q stepping from %s to %s: %w", yStreamChannel, highest, requested, err)
	}
	if next == nil {
		// The selector returns nil only for a non-eus channel group, which cannot happen here. Hold the
		// current desired version rather than jumping to best and skipping an edge.
		if currentDesired != nil {
			return *currentDesired, nil
		}
		return *highest, nil
	}
	return *next, nil
}

// recognizedSameMinorBest returns a recognized Cincinnati release in the channel of current's own minor
// (e.g. eus-4.20 for a 4.20.z build), used as a transition target when the control plane sits on an
// out-of-band build. The transition target must itself be recognized, so an active channel pin that is
// an out-of-band build is skipped in favor of the graph-derived best; only a non-out-of-band channel pin
// is honored. This mirrors internal/cpoutofband/helpers.channelBestExactVersion. Returns nil when that
// channel's rollout or best version is not available yet.
func (c *minorUpgradeNormalClusterDesiredVersionSyncer) recognizedSameMinorBest(ctx context.Context, channelGroup string, current semver.Version) (*semver.Version, error) {
	channel := yStreamChannel(channelGroup, minorString(current))
	rollout, err := c.rolloutLister.Get(ctx, channel)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get rollout %q for same-minor transition: %w", channel, err)
	}
	if apihelpers.HasActiveControlPlaneRolloutPin(&rollout.Spec) &&
		rollout.Spec.PinnedVersion.ExactVersion != nil &&
		!cpoutofband.IsOutOfBandControlPlaneVersion(rollout.Spec.PinnedVersion.ExactVersion.String()) {
		return rollout.Spec.PinnedVersion.ExactVersion, nil
	}
	return rollout.Spec.BestExactVersion, nil
}

// validateNodePoolSkew rechecks both requested and observed node-pool versions
// immediately before assignment, since they may have changed since ARM admission.
func (c *minorUpgradeNormalClusterDesiredVersionSyncer) validateNodePoolSkew(ctx context.Context, key controllerutils.HCPClusterKey, target semver.Version) error {
	nodePools, err := c.nodePoolLister.ListForCluster(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if err != nil {
		return fmt.Errorf("failed to list node pools: %w", err)
	}
	clusterNodePools := make([]admission.ClusterAdmissionNodePool, 0, len(nodePools))
	for _, nodePool := range nodePools {
		serviceProviderNodePool, err := c.serviceProviderNodePoolLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, nodePool.ID.Name)
		if err != nil {
			return fmt.Errorf("failed to get service provider state for node pool %q: %w", nodePool.ID.Name, err)
		}
		// Deleting pools still constrain skew until they leave the inventory.
		clusterNodePools = append(clusterNodePools, admission.ClusterAdmissionNodePool{
			NodePool: nodePool, ServiceProviderNodePool: serviceProviderNodePool,
		})
	}
	return admission.AdmitClusterNodePoolsMinorVersionSkew(ctx, clusterNodePools, target)
}
