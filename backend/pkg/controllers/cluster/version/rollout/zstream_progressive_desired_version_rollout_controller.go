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
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/blang/semver/v4"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilsclock "k8s.io/utils/clock"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/fleetcosmosstorage"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/informers/fleetinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/database/listers/fleetlisters"
	"github.com/Azure/ARO-HCP/internal/utils"
	"github.com/Azure/ARO-HCP/internal/utils/apihelpers"
)

// ZStreamProgressiveDesiredVersionRolloutControllerName is the single source of the name.
const ZStreamProgressiveDesiredVersionRolloutControllerName = "ZStreamProgressiveDesiredVersionRollout"

// Rollout status condition types written by this controller.
const (
	ConditionProgressing = "Progressing"
	ConditionDegraded    = "Degraded"
)

// Failure-budget constants from the design (§5.5 step 1): abort the rollout when
// the number of failed clusters exceeds the budget. The budget is the larger of
// failureBudgetAbsolute and failureBudgetFraction of the clusters desiring best;
// the absolute value is a floor so small channels tolerate a couple of failures
// before the fraction would.
const (
	failureBudgetAbsolute = int64(2)
	failureBudgetFraction = 0.05
)

// zStreamProgressiveDesiredVersionRolloutSyncer implements the z-stream progressive
// desired-version rollout controller (docs/controllers/fleet-control-plane-version-rollout-implementation-plan.md, §5.5). For one rollout channel it advances a
// bounded set of eligible clusters toward Spec.BestExactVersion using a canary
// then rolling strategy, guarded by the failure budget.
type zStreamProgressiveDesiredVersionRolloutSyncer struct {
	clock                        utilsclock.PassiveClock
	resourcesDBClient            corecosmosstorage.ResourcesDBClient
	rolloutLister                fleetlisters.ControlPlaneVersionRolloutLister
	fleetDBClient                fleetcosmosstorage.FleetDBClient
	serviceProviderClusterLister corelisters.ServiceProviderClusterLister
	clusterLister                corelisters.ClusterLister
	selector                     ClusterSelector
	config                       RolloutConfig
	enqueueAfter                 controllerutils.AfterEnqueuer
}

// NewZStreamProgressiveDesiredVersionRolloutController wires the syncer into a rollout
// watching controller, with filtered cluster and ServiceProviderCluster watches
// for candidate channels. selector defaults to RandomClusterSelector when nil.
func NewZStreamProgressiveDesiredVersionRolloutController(clock utilsclock.PassiveClock, resourcesDBClient corecosmosstorage.ResourcesDBClient, fleetDBClient fleetcosmosstorage.FleetDBClient, fleetInformers fleetinformers.FleetInformers, informers coreinformers.BackendInformers, selector ClusterSelector, config RolloutConfig) controllerutils.Controller {
	if selector == nil {
		selector = RandomClusterSelector{}
	}
	_, rolloutLister := fleetInformers.ControlPlaneVersionRollouts()
	clusterInformer, clusterLister := informers.Clusters()
	serviceProviderClusterInformer, serviceProviderClusterLister := informers.ServiceProviderClusters()
	syncer := &zStreamProgressiveDesiredVersionRolloutSyncer{
		clock:                        clock,
		resourcesDBClient:            resourcesDBClient,
		rolloutLister:                rolloutLister,
		fleetDBClient:                fleetDBClient,
		serviceProviderClusterLister: serviceProviderClusterLister,
		clusterLister:                clusterLister,
		selector:                     selector,
		config:                       config,
	}
	controller := controllerutils.NewControlPlaneVersionRolloutWatchingController(
		ZStreamProgressiveDesiredVersionRolloutControllerName, fleetInformers, 5*time.Minute, syncer)
	controller.AddInterestingResource(fleetapi.ControlPlaneVersionRolloutResourceType, "*")
	controller.AddInterestingResource(coreapi.ClusterResourceType, "*")
	controller.AddInterestingResource(coreapi.ServiceProviderClusterResourceType, coreapi.ServiceProviderClusterResourceName)

	syncer.enqueueAfter = controller
	if err := syncer.watchVersionCandidates(clusterInformer, serviceProviderClusterInformer, controller); err != nil {
		panic(err) // coding error
	}
	return controller
}

// eligibleClusters returns the clusters that may be advanced to best now: those
// with a desired version below best (or different when allowRollback is set)
// that are either unpinned or pinned
// with a release threshold at/under best. Clusters whose backing
// HCPOpenShiftCluster carries an experimental exact version or Immediate policy
// (their lowercased cluster ID is in clustersWithExperimentalAssignment) are owned
// by the forced assignment controller and never advanced here. It is a pure function.
func eligibleClusters(serviceProviderClusters []*coreapi.ServiceProviderCluster, best semver.Version, allowRollback bool, clustersWithExperimentalAssignment map[string]bool) []*coreapi.ServiceProviderCluster {
	var eligible []*coreapi.ServiceProviderCluster
	for _, serviceProviderCluster := range serviceProviderClusters {
		// Experimental version assignment belongs to the forced controller,
		// including Immediate updates that bypass progressive rollout gates.
		if serviceProviderCluster.ResourceID != nil && serviceProviderCluster.ResourceID.Parent != nil &&
			clustersWithExperimentalAssignment[strings.ToLower(serviceProviderCluster.ResourceID.Parent.String())] {
			continue
		}
		desired := serviceProviderCluster.Spec.ControlPlaneVersion.DesiredVersion
		// Initial assignment owns uninitialized clusters. Their active minor may
		// differ from the requested minor, so this rollout must not initialize them.
		// MinorUpgradeNormalClusterDesiredVersion owns requested minor changes.
		// Only an active channel pin permits backwards z-stream assignment.
		if desired == nil || desired.EQ(best) || (!allowRollback && desired.GT(best)) {
			continue
		}
		pin := serviceProviderCluster.Spec.PinnedVersion
		switch {
		case pin.ExactVersion == nil:
			eligible = append(eligible, serviceProviderCluster)
		case pin.UntilExactVersion != nil && pin.UntilExactVersion.LTE(best):
			eligible = append(eligible, serviceProviderCluster)
		default:
			// pinned and still holding; not eligible
		}
	}
	return eligible
}

// clustersWithExperimentalAssignment returns the set of cluster resource IDs
// (lowercased) whose experimental exact version or Immediate policy is set.
// The forced assignment controller owns these clusters, so normal rollout
// excludes them from eligibility.
func (c *zStreamProgressiveDesiredVersionRolloutSyncer) clustersWithExperimentalAssignment(ctx context.Context) (map[string]bool, error) {
	clusters, err := c.clusterLister.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list Clusters: %w", err)
	}
	out := map[string]bool{}
	for _, cluster := range clusters {
		features := cluster.ServiceProviderProperties.ExperimentalFeatures
		if cluster.ID != nil && (features.ControlPlaneExactVersion != nil || features.ZStreamUpdatePolicy == coreapi.ImmediateZStreamUpdatePolicy) {
			out[strings.ToLower(cluster.ID.String())] = true
		}
	}
	return out, nil
}

// rolloutOutcome enumerates the decisions of the normal rollout logic.
type rolloutOutcome string

const (
	outcomeNoBest      rolloutOutcome = "NoBestVersion"
	outcomeFailure     rolloutOutcome = "Failure"
	outcomeStable      rolloutOutcome = "Stable"
	outcomeCanary      rolloutOutcome = "Canary"
	outcomeProgressing rolloutOutcome = "Progressing"
	outcomeRolling     rolloutOutcome = "Rolling"
)

// rolloutDecisionResult is the outcome of the pure rollout logic.
type rolloutDecisionResult struct {
	Outcome     rolloutOutcome
	SelectCount int
	Message     string
}

// rolloutDecision decides what the rollout should do this round given the
// rollout's best version + status counts, the total number of clusters in the
// channel, and how many are currently eligible to advance. It is a pure function
// mirroring design §5.5.
func rolloutDecision(rollout *fleetapi.ControlPlaneVersionRollout, totalClusters, eligibleCount int, config RolloutConfig) rolloutDecisionResult {
	best := effectiveExactVersion(&rollout.Spec)
	if best == nil {
		return rolloutDecisionResult{Outcome: outcomeNoBest, Message: "no best version selected yet"}
	}
	key := best.String()
	status := rollout.Status
	failed := status.FailedClusterCountByDesiredExactVersion[key]
	desiredAtBest := status.ClusterCountByDesiredExactVersion[key]
	mismatched := status.MismatchedClusterCountByDesiredExactVersion[key]
	achieved := status.ClusterCountByAchievedExactVersion[key]
	successful := status.SuccessfulClusterCountByAchievedExactVersion[key]

	// Step 1: failure budget. The absolute count is a floor: abort only when the
	// number of failed clusters exceeds the larger of the absolute minimum and
	// the per-channel fraction of clusters desiring best.
	failureBudget := max(float64(failureBudgetAbsolute), failureBudgetFraction*float64(desiredAtBest))
	if float64(failed) > failureBudget {
		return rolloutDecisionResult{
			Outcome: outcomeFailure,
			Message: fmt.Sprintf("%d clusters failed to reach %s, exceeding the failure budget", failed, key),
		}
	}

	// Step 2: eligibility.
	if eligibleCount == 0 {
		return rolloutDecisionResult{Outcome: outcomeStable, Message: fmt.Sprintf("no clusters eligible to advance to %s", key)}
	}

	total := int64(totalClusters)
	inFlightOrDone := mismatched + achieved

	// Step 3: canary — select until in-flight reaches canary% + 2.
	canaryThreshold := percentOfCeil(config.CanaryPercentage, total) + 2
	if inFlightOrDone < canaryThreshold {
		n := int(min(canaryThreshold-inFlightOrDone, int64(eligibleCount)))
		return rolloutDecisionResult{Outcome: outcomeCanary, SelectCount: n, Message: fmt.Sprintf("selecting %d canary clusters for %s", n, key)}
	}

	// Step 5: canary gate — wait for canary% successful before rolling.
	if successful < percentOfCeil(config.CanaryPercentage, total) {
		return rolloutDecisionResult{Outcome: outcomeProgressing, Message: fmt.Sprintf("waiting for canaries to become successful at %s", key)}
	}

	// Step 6: rolling — select until in-flight reaches rolling%.
	rollingThreshold := percentOfCeil(config.RollingPercentage, total)
	inFlight := max(int64(0), inFlightOrDone-successful)
	if inFlight < rollingThreshold {
		n := int(min(rollingThreshold-inFlight, int64(eligibleCount)))
		return rolloutDecisionResult{Outcome: outcomeRolling, SelectCount: n, Message: fmt.Sprintf("selecting %d rolling clusters for %s", n, key)}
	}

	return rolloutDecisionResult{Outcome: outcomeProgressing, Message: fmt.Sprintf("rollout to %s in progress", key)}
}

// SyncOnce advances clusters for one rollout channel and records the rollout
// condition.
func (c *zStreamProgressiveDesiredVersionRolloutSyncer) SyncOnce(ctx context.Context, key controllerutils.ControlPlaneVersionRolloutKey) error {
	logger := utils.LoggerFromContext(ctx)

	rollout, err := c.rolloutLister.Get(ctx, key.YStreamChannel)
	if cosmosstorageutils.IsNotFoundError(err) {
		logger.Info("Skipping sync because watched resource was not found")
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get ControlPlaneVersionRollout %q: %w", key.YStreamChannel, err))
	}

	logger.Info("Loaded rollout", "bestVersion", versionString(effectiveExactVersion(&rollout.Spec)), "conditions", rollout.Status.Conditions)
	if last := rollout.Status.LastAssignmentTime; last != nil {
		if remaining := last.Add(time.Minute).Sub(c.clock.Now()); remaining > 0 {
			if c.enqueueAfter != nil {
				c.enqueueAfter.EnqueueAfter(key, remaining)
			}
			return nil
		}
	}
	// serviceProviderClusters is the full accounting membership (totals); assignableClusters excludes EUS
	// clusters still owned by the minor-upgrade controller mid-bridge, which must not be handed to
	// progressive z-stream assignment; bridgingClusters are those excluded clusters, folded into the
	// destination best version for accounting so a stalled bridge trips this channel's failure budget.
	serviceProviderClusters, assignableClusters, bridgingClusters, err := serviceProviderClustersForChannel(ctx, c.serviceProviderClusterLister, c.clusterLister, key.YStreamChannel)
	if err != nil {
		return utils.TrackError(err)
	}
	// Evaluate counts and eligibility from the same cluster snapshot. Persisted
	// status can lag behind assignments even after the cooldown has elapsed.
	counts := computeRolloutStatusCounts(assignableClusters, c.config, c.clock.Now())
	foldBridgingClustersIntoBest(counts, bridgingClusters, effectiveExactVersion(&rollout.Spec), c.config, c.clock.Now())
	observedRollout := rollout
	rollout = rollout.DeepCopy()
	rollout.Status.ClusterCountByDesiredExactVersion = counts.Desired
	rollout.Status.MismatchedClusterCountByDesiredExactVersion = counts.Mismatched
	rollout.Status.FailedClusterCountByDesiredExactVersion = counts.Failed
	rollout.Status.ClusterCountByAchievedExactVersion = counts.Achieved
	rollout.Status.SuccessfulClusterCountByAchievedExactVersion = counts.Successful

	clustersWithExperimentalAssignment, err := c.clustersWithExperimentalAssignment(ctx)
	if err != nil {
		return utils.TrackError(err)
	}

	logger.Info("Loaded rollout membership and overrides", "channelMemberCount", len(serviceProviderClusters), "experimentalOverrideCount", len(clustersWithExperimentalAssignment))
	var eligible []*coreapi.ServiceProviderCluster
	if effectiveExactVersion(&rollout.Spec) != nil {
		eligible = eligibleClusters(assignableClusters, *effectiveExactVersion(&rollout.Spec), apihelpers.HasActiveControlPlaneRolloutPin(&rollout.Spec), clustersWithExperimentalAssignment)
	}

	eligibleSet := make(map[*coreapi.ServiceProviderCluster]bool, len(eligible))
	for _, cluster := range eligible {
		eligibleSet[cluster] = true
	}
	for _, cluster := range serviceProviderClusters {
		experimentalOverride := cluster.ResourceID != nil && cluster.ResourceID.Parent != nil && clustersWithExperimentalAssignment[strings.ToLower(cluster.ResourceID.Parent.String())]
		reason := "cluster eligible for rollout target"
		best := effectiveExactVersion(&rollout.Spec)
		desired := cluster.Spec.ControlPlaneVersion.DesiredVersion
		pin := cluster.Spec.PinnedVersion
		switch {
		case best == nil:
			reason = "no best version selected for channel"
		case experimentalOverride:
			reason = "experimental version assignment is owned by forced assignment controller"
		case desired == nil:
			reason = "initial desired version is owned by initial assignment controller"
		case desired.EQ(*best) || (!apihelpers.HasActiveControlPlaneRolloutPin(&rollout.Spec) && desired.GT(*best)):
			reason = "desired version is already at or above best version"
		case pin.ExactVersion != nil && pin.UntilExactVersion == nil:
			reason = "version pin has no release threshold"
		case pin.ExactVersion != nil && pin.UntilExactVersion.GT(*best):
			reason = "best version has not reached pin release threshold"
		case pin.ExactVersion != nil:
			reason = "best version has reached pin release threshold"
		}
		logger.V(1).Info("Evaluated cluster rollout eligibility", "reason", reason, "bestVersion", versionString(best), "resourceID", cluster.ResourceID, "eligible", eligibleSet[cluster], "experimentalOverride", experimentalOverride, "desiredVersion", versionString(cluster.Spec.ControlPlaneVersion.DesiredVersion), "pinnedVersion", versionString(cluster.Spec.PinnedVersion.ExactVersion), "untilVersion", versionString(cluster.Spec.PinnedVersion.UntilExactVersion))
	}
	logger.Info("Evaluating rollout progress", "desired", rollout.Status.ClusterCountByDesiredExactVersion, "mismatched", rollout.Status.MismatchedClusterCountByDesiredExactVersion, "failed", rollout.Status.FailedClusterCountByDesiredExactVersion, "achieved", rollout.Status.ClusterCountByAchievedExactVersion, "successful", rollout.Status.SuccessfulClusterCountByAchievedExactVersion)
	if best := effectiveExactVersion(&rollout.Spec); best != nil {
		version := best.String()
		total := int64(len(serviceProviderClusters))
		desired := rollout.Status.ClusterCountByDesiredExactVersion[version]
		failed := rollout.Status.FailedClusterCountByDesiredExactVersion[version]
		successful := rollout.Status.SuccessfulClusterCountByAchievedExactVersion[version]
		inFlightOrDone := rollout.Status.MismatchedClusterCountByDesiredExactVersion[version] + rollout.Status.ClusterCountByAchievedExactVersion[version]
		failureBudget := max(float64(failureBudgetAbsolute), failureBudgetFraction*float64(desired))
		canarySuccessThreshold := percentOfCeil(c.config.CanaryPercentage, total)
		canaryThreshold := canarySuccessThreshold + 2
		rollingThreshold := percentOfCeil(c.config.RollingPercentage, total)
		logger.Info("Evaluated rollout thresholds", "bestVersion", version, "failed", failed, "failureBudget", failureBudget, "failureBudgetExceeded", float64(failed) > failureBudget,
			"inFlightOrDone", inFlightOrDone, "canaryThreshold", canaryThreshold, "canarySlotsRemaining", max(int64(0), canaryThreshold-inFlightOrDone),
			"successful", successful, "canarySuccessThreshold", canarySuccessThreshold, "waitingForCanarySuccess", successful < canarySuccessThreshold,
			"rollingThreshold", rollingThreshold, "rollingSlotsRemaining", max(int64(0), rollingThreshold-max(int64(0), inFlightOrDone-successful)))
	}
	decision := rolloutDecision(rollout, len(serviceProviderClusters), len(eligible), c.config)
	logger.Info("Computed rollout decision", "bestVersion", versionString(effectiveExactVersion(&rollout.Spec)), "totalClusters", len(serviceProviderClusters), "eligibleClusters", len(eligible), "outcome", decision.Outcome, "reason", decision.Message, "selectCount", decision.SelectCount, "canaryPercentage", c.config.CanaryPercentage, "rollingPercentage", c.config.RollingPercentage)

	// Advance the selected clusters, accumulating errors so one failure does not
	// stop the others; a partial failure still records the rollout condition and
	// marks it degraded.
	// The refreshed counts above are only a decision input; the status collector
	// remains their sole persistent writer.
	rollout = observedRollout.DeepCopy()
	var assignErrs []error
	if decision.SelectCount > 0 {
		best := *effectiveExactVersion(&rollout.Spec)
		now := metav1.Time{Time: c.clock.Now()}
		// Reserve the batch with an ETag-guarded write before changing clusters.
		// A stale rollout cache or a competing writer cannot start another batch.
		rollout.Status.LastAssignmentTime = &now
		rollout, err = c.fleetDBClient.ControlPlaneVersionRollouts().Replace(ctx, rollout, observedRollout, nil)
		if cosmosstorageutils.IsPreconditionFailedError(err) {
			logger.Info("Rollout assignment batch was not reserved because write conflicted; waiting for informer to provide current resource")
			return nil
		}
		if err != nil {
			return utils.TrackError(fmt.Errorf("failed to reserve rollout assignment batch: %w", err))
		}
		selected := c.selector.Select(eligible, decision.SelectCount)
		logger.Info("Selected clusters for desired version assignment", "requestedCount", decision.SelectCount, "selectedCount", len(selected), "eligibleCount", len(eligible), "desiredVersion", best.String())
		selectedSet := make(map[*coreapi.ServiceProviderCluster]bool, len(selected))
		for _, cluster := range selected {
			selectedSet[cluster] = true
		}
		for _, cluster := range eligible {
			logger.V(1).Info("Cluster selection result", "resourceID", cluster.ResourceID, "selected", selectedSet[cluster], "outcome", decision.Outcome, "selectCount", decision.SelectCount)
		}
		for _, serviceProviderCluster := range selected {
			if assignErr := c.assignDesiredVersion(ctx, serviceProviderCluster, best, now); assignErr != nil {
				logger.Error(assignErr, "Failed to assign desired version; continuing with remaining selected clusters", "resourceID", serviceProviderCluster.ResourceID, "desiredVersion", best.String())
				assignErrs = append(assignErrs, assignErr)
			}
		}
	} else {
		logger.Info("No desired version assignments this sync", "outcome", decision.Outcome, "reason", decision.Message)
	}
	logger.Info("Finished desired version assignment attempts", "assignmentErrorCount", len(assignErrs))
	assignErr := errors.Join(assignErrs...)

	conditionErr := c.recordCondition(ctx, rollout, decision, assignErr)
	return errors.Join(assignErr, conditionErr)
}

// assignDesiredVersion sets a single cluster's desired version to best, recording
// the transition time.
func (c *zStreamProgressiveDesiredVersionRolloutSyncer) assignDesiredVersion(ctx context.Context, serviceProviderCluster *coreapi.ServiceProviderCluster, best semver.Version, now metav1.Time) error {
	logger := utils.LoggerFromContext(ctx).WithValues("resourceID", serviceProviderCluster.ResourceID, "desiredVersion", best.String())
	logger.Info("Assigning desired version", "previousDesiredVersion", versionString(serviceProviderCluster.Spec.ControlPlaneVersion.DesiredVersion), "previousTransitionTime", serviceProviderCluster.Spec.ControlPlaneVersion.DesiredVersionLastTransitionTime, "transitionTime", now)
	subscription, resourceGroup, cluster, ok := serviceProviderClusterCoords(serviceProviderCluster)
	if !ok {
		return fmt.Errorf("ServiceProviderCluster is missing a cluster-scoped resource ID")
	}
	replacement := serviceProviderCluster.DeepCopy()
	bestCopy := best
	setDesiredVersion(replacement, &bestCopy, now)
	if _, err := c.resourcesDBClient.ServiceProviderClusters(subscription, resourceGroup, cluster).Replace(ctx, replacement, nil); cosmosstorageutils.IsPreconditionFailedError(err) {
		logger.Info("Desired version was not persisted because write conflicted; waiting for informer to provide current resource")
		return nil
	} else if err != nil {
		return fmt.Errorf("failed to replace ServiceProviderCluster %s/%s/%s: %w", subscription, resourceGroup, cluster, err)
	}
	logger.Info("Persisted desired version")
	return nil
}

// recordCondition writes the rollout's Progressing/Degraded conditions from the
// decision, skipping the write when nothing changed. A non-nil syncErr forces
// Degraded to true regardless of the decision.
func (c *zStreamProgressiveDesiredVersionRolloutSyncer) recordCondition(ctx context.Context, rollout *fleetapi.ControlPlaneVersionRollout, decision rolloutDecisionResult, syncErr error) error {
	logger := utils.LoggerFromContext(ctx)
	replacement := rollout.DeepCopy()

	progressing := metav1.ConditionFalse
	degraded := metav1.ConditionFalse
	degradedReason := string(decision.Outcome)
	degradedMessage := decision.Message
	switch decision.Outcome {
	case outcomeCanary, outcomeRolling, outcomeProgressing:
		progressing = metav1.ConditionTrue
	case outcomeFailure:
		degraded = metav1.ConditionTrue
	case outcomeStable, outcomeNoBest:
		// both false
	}
	if syncErr != nil {
		degraded = metav1.ConditionTrue
		degradedReason = "AssignmentFailed"
		degradedMessage = fmt.Sprintf("failed to advance one or more clusters: %v", syncErr)
	}

	meta.SetStatusCondition(&replacement.Status.Conditions, metav1.Condition{
		Type:    ConditionProgressing,
		Status:  progressing,
		Reason:  string(decision.Outcome),
		Message: decision.Message,
	})
	meta.SetStatusCondition(&replacement.Status.Conditions, metav1.Condition{
		Type:    ConditionDegraded,
		Status:  degraded,
		Reason:  degradedReason,
		Message: degradedMessage,
	})

	logger.Info("Evaluated rollout conditions", "previousConditions", rollout.Status.Conditions, "newConditions", replacement.Status.Conditions, "assignmentFailed", syncErr != nil)
	if equality.Semantic.DeepEqual(rollout.Status.Conditions, replacement.Status.Conditions) {
		logger.Info("Rollout conditions are unchanged")
		return nil
	}
	if _, err := c.fleetDBClient.ControlPlaneVersionRollouts().Replace(ctx, replacement, rollout, nil); cosmosstorageutils.IsPreconditionFailedError(err) {
		logger.Info("Write conflicted; waiting for informer to provide current resource")
		return nil
	} else if err != nil {
		return fmt.Errorf("failed to replace ControlPlaneVersionRollout %q: %w", rollout.GetStampIdentifier(), err)
	}
	logger.Info("Persisted rollout conditions", "progressing", progressing, "degraded", degraded, "reason", degradedReason)
	return nil
}

// serviceProviderClusterCoords extracts the subscription, resource group, and
// cluster name from a ServiceProviderCluster's resource ID (it is nested under
// its cluster).
func serviceProviderClusterCoords(serviceProviderCluster *coreapi.ServiceProviderCluster) (subscription, resourceGroup, cluster string, ok bool) {
	id := serviceProviderCluster.ResourceID
	if id == nil || id.Parent == nil || id.SubscriptionID == "" || id.ResourceGroupName == "" {
		return "", "", "", false
	}
	return id.SubscriptionID, id.ResourceGroupName, id.Parent.Name, true
}
