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

package placement

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/fleetcosmosstorage"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	controllerutil "github.com/Azure/ARO-HCP/internal/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/database/listers/fleetlisters"
	unionkubeapplierinformers "github.com/Azure/ARO-HCP/internal/database/unioninformers/kubeapplier"
	"github.com/Azure/ARO-HCP/internal/kuberesources"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// PlacementControllerName is the single logical name for this controller. It is
// used for the workqueue name (a Prometheus label), the context controller name,
// and log values so metrics, ctx, and log fields never drift.
const PlacementControllerName = "Placement"

// swiftNICsPerHCP is the number of SWIFT NICs a highly-available (default)
// HostedControlPlane consumes: one NIC per control-plane replica, three
// replicas. The same value doubles as the conservative fallback whenever a
// cluster's networking mode or control-plane availability cannot be determined.
const swiftNICsPerHCP int64 = 3

// singleReplicaSwiftNICsPerHCP is the number of SWIFT NICs a SingleReplica
// HostedControlPlane consumes: its single control-plane replica needs one NIC.
const singleReplicaSwiftNICsPerHCP int64 = 1

// placementRetryInterval is how long to wait before re-checking a HostedControlPlane
// that currently has no eligible management cluster with capacity. A capacity
// shortfall is an expected transient (capacity frees up as HCPs churn), so the
// scheduler re-checks on a fixed sub-30s cadence rather than error-based backoff.
const placementRetryInterval = 29 * time.Second

// swiftNICsForCluster returns zero for non-SWIFT clusters, one for SWIFT
// SingleReplica clusters, and three for other SWIFT or unknown clusters.
func swiftNICsForCluster(cluster *coreapi.Cluster) int64 {
	if cluster == nil {
		return swiftNICsPerHCP
	}
	if cluster.CustomerProperties.Platform.VnetIntegrationSubnetID == nil {
		return 0
	}
	if cluster.ServiceProviderProperties.ExperimentalFeatures.ControlPlaneAvailability == coreapi.SingleReplicaControlPlane {
		return singleReplicaSwiftNICsPerHCP
	}
	return swiftNICsPerHCP
}

// swiftNICsForResourceID resolves how many SWIFT NICs the HCP identified by
// clusterResourceID reserves, from its networking mode and availability in the
// cluster informer cache. A cluster that cannot be resolved (nil ID, missing
// from the cache, or an unexpected lister error) reserves the conservative
// swiftNICsPerHCP maximum, so a cache miss never under-reserves capacity.
func (c *placementSyncer) swiftNICsForResourceID(ctx context.Context, clusterResourceID *azcorearm.ResourceID) int64 {
	if clusterResourceID == nil || c.clusterLister == nil {
		return swiftNICsPerHCP
	}
	cluster, err := c.clusterLister.Get(ctx, clusterResourceID.SubscriptionID, clusterResourceID.ResourceGroupName, clusterResourceID.Name)
	if err != nil {
		return swiftNICsPerHCP
	}
	return swiftNICsForCluster(cluster)
}

// swiftNICReservation sums swiftNICsForResourceID over a slice of cluster
// resource IDs, skipping nil entries (a nil entry does not correspond to a
// real HCP and must not reserve capacity).
func (c *placementSyncer) swiftNICReservation(ctx context.Context, resourceIDs []*azcorearm.ResourceID) int64 {
	var total int64
	for _, resourceID := range resourceIDs {
		if resourceID == nil {
			continue
		}
		total += c.swiftNICsForResourceID(ctx, resourceID)
	}
	return total
}

// stampIdentifierFromResourceID extracts the parent stamp identifier from a
// management cluster's resource ID, or "" when it has none. This mirrors
// fleetapi.ManagementCluster.GetStampIdentifier(), which operates on a full
// ManagementCluster object; here only the bare resource ID is available (e.g.
// the chosen management cluster returned by selectByCapacity), so the two must
// be kept in sync by hand if the resource ID shape ever changes.
func stampIdentifierFromResourceID(resourceID *azcorearm.ResourceID) string {
	if resourceID == nil || resourceID.Parent == nil {
		return ""
	}
	return resourceID.Parent.Name
}

// placementSyncer selects the management cluster a newly-created HCP should be
// scheduled onto and records that intent on ServiceProviderCluster.Spec.
// ManagementClusterResourceID. Status.ManagementClusterResourceID (the observed
// placement) continues to be written by ManagementClusterPlacementSync.
type placementSyncer struct {
	serviceProviderClusterLister      corelisters.ServiceProviderClusterLister
	clusterLister                     corelisters.ClusterLister
	managementClusterLister           fleetlisters.ManagementClusterLister
	managementClusterSchedulingLister fleetlisters.ManagementClusterSchedulingLister
	cosmosClient                      corecosmosstorage.ResourcesDBClient
	fleetDBClient                     fleetcosmosstorage.FleetDBClient
	enqueueAfter                      controllerutils.AfterEnqueuer
	writeFailureClassification        bool
}

var _ controllerutils.ClusterSyncer = (*placementSyncer)(nil)

// NewPlacementController creates the scheduling controller that resolves initial
// placement for a HostedControlPlane by choosing an eligible management cluster
// with sufficient swift-NIC capacity and writing it to
// ServiceProviderCluster.Spec.ManagementClusterResourceID.
func NewPlacementController(
	cosmosClient corecosmosstorage.ResourcesDBClient,
	fleetDBClient fleetcosmosstorage.FleetDBClient,
	managementClusterLister fleetlisters.ManagementClusterLister,
	managementClusterSchedulingLister fleetlisters.ManagementClusterSchedulingLister,
	informers coreinformers.BackendInformers,
	kubeApplierInformers *unionkubeapplierinformers.UnionKubeApplierInformers,
	writeFailureClassification bool,
) controllerutils.Controller {
	_, serviceProviderClusterLister := informers.ServiceProviderClusters()
	_, clusterLister := informers.Clusters()

	syncer := &placementSyncer{
		serviceProviderClusterLister:      serviceProviderClusterLister,
		clusterLister:                     clusterLister,
		managementClusterLister:           managementClusterLister,
		managementClusterSchedulingLister: managementClusterSchedulingLister,
		cosmosClient:                      cosmosClient,
		fleetDBClient:                     fleetDBClient,
		writeFailureClassification:        writeFailureClassification,
	}

	controller := controllerutils.NewClusterWatchingController(
		PlacementControllerName,
		cosmosClient,
		informers,
		kubeApplierInformers,
		5*time.Minute, // Check every 5 minutes
		syncer,
	)
	controller.AddInterestingResource(coreapi.ClusterResourceType, "*")
	controller.AddInterestingResource(coreapi.ServiceProviderClusterResourceType, coreapi.ServiceProviderClusterResourceName)
	controller.AddInterestingResource(fleetapi.ManagementClusterResourceType, fleetapi.ManagementClusterResourceName)
	controller.AddInterestingResource(fleetapi.ManagementClusterSchedulingResourceType, fleetapi.SchedulingResourceName)

	// Assert the controller implements AfterEnqueuer so the syncer can schedule a
	// fixed-cadence requeue when placement is deferred for lack of capacity, rather
	// than relying on error-based rate-limited backoff. Panics at startup otherwise.
	if enqueuer, ok := controller.(controllerutils.AfterEnqueuer); ok {
		syncer.enqueueAfter = enqueuer
	} else {
		panic("PlacementController must implement AfterEnqueuer")
	}

	return controller
}

// needsWork reports whether placement is unresolved and the cluster is neither
// deleting nor terminal. Both documents must be present.
func (c *placementSyncer) needsWork(serviceProviderCluster *coreapi.ServiceProviderCluster, cluster *coreapi.Cluster) bool {
	if serviceProviderCluster.Spec.ManagementClusterResourceID != nil {
		return false
	}
	return cluster.ServiceProviderProperties.DeletionTimestamp == nil &&
		!cluster.ServiceProviderProperties.ProvisioningState.IsTerminal()
}

// SyncOnce resolves placement for a single HCP cluster and records it on
// ServiceProviderCluster.Spec.ManagementClusterResourceID.
func (c *placementSyncer) SyncOnce(ctx context.Context, key controllerutils.HCPClusterKey) error {
	logger := utils.LoggerFromContext(ctx)

	serviceProviderCluster, err := c.serviceProviderClusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		logger.V(1).Info("ServiceProviderCluster not found in cache, skipping")
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get ServiceProviderCluster from cache: %w", err))
	}

	cluster, err := c.clusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		logger.V(1).Info("HCP cluster not found in cache, skipping")
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get cluster from cache: %w", err))
	}
	if !c.needsWork(serviceProviderCluster, cluster) {
		logger.V(1).Info("HCP placement is resolved, or the cluster is deleting or terminal; skipping placement")
		return nil
	}
	operationID := cluster.ServiceProviderProperties.ActiveOperationID
	// Fresh capacity-aware selection: evaluate management clusters paired
	// with their scheduling documents, then let selectByCapacity perform all
	// candidate elimination and choose the preferred eligible one. The new HCP
	// reserves swift NICs according to its networking mode and availability.
	evaluations, err := c.evaluateManagementClusters(ctx)
	if err != nil {
		return err
	}
	requiredSwiftNICs := swiftNICsForCluster(cluster)
	chosen, scheduling, condition := selectByCapacity(evaluations, requiredSwiftNICs)
	if chosen == nil {
		if err := c.recordPlacementDecision(ctx, key, serviceProviderCluster, nil, condition, operationID); err != nil {
			return err
		}
		logger.Info("no eligible management cluster with capacity; deferring placement",
			"reason", condition.Reason, "retryAfter", placementRetryInterval.String())
		if c.enqueueAfter != nil {
			c.enqueueAfter.EnqueueAfter(key, placementRetryInterval)
		}
		return nil
	}

	// Reserve capacity on the chosen management cluster before recording the
	// placement intent, so concurrent decisions do not overbook it. A crash
	// between the reservation and the Spec write is safe: the reservation is
	// preserved while Spec is nil and a re-run may pick the same or a different
	// management cluster (stale reservations are cleaned up later).
	clusterResourceID := key.GetResourceID()
	if err := c.reservePendingAssignment(ctx, scheduling, chosen, clusterResourceID); err != nil {
		return err
	}
	if err := c.recordPlacementDecision(ctx, key, serviceProviderCluster, chosen, condition, operationID); err != nil {
		return err
	}
	logger.Info("assigned management cluster placement", "managementClusterID", chosen.String())
	return nil
}

// eligibility classifies whether a management cluster is a viable placement
// candidate: eligible, definitively ineligible (a known blocker), or
// unknownEligibility when the observations needed to decide are incomplete.
type eligibility string

const (
	eligible           eligibility = "Eligible"
	ineligible         eligibility = "Ineligible"
	unknownEligibility eligibility = "Unknown"
)

// managementClusterEvaluation records a management cluster's eligibility and
// available capacity. reason explains an ineligible or unknown result.
type managementClusterEvaluation struct {
	resourceID         *azcorearm.ResourceID
	eligibility        eligibility
	reason             string
	availableResources corev1.ResourceList
	contention         *float64
	pendingAssignments int
	scheduling         *fleetapi.ManagementClusterScheduling
}

// evaluateManagementClusters resolves eligibility and available capacity from
// cached observations. It retains ineligible and unknown results so selection
// can distinguish known exhaustion from incomplete observations.
func (c *placementSyncer) evaluateManagementClusters(ctx context.Context) ([]managementClusterEvaluation, error) {
	managementClusters, err := c.managementClusterLister.List(ctx)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to list management clusters: %w", err))
	}

	evaluations := make([]managementClusterEvaluation, 0, len(managementClusters))
	now := time.Now()
	for _, managementCluster := range managementClusters {
		if managementCluster == nil || managementCluster.ResourceID == nil {
			continue
		}
		var scheduling *fleetapi.ManagementClusterScheduling
		if stampIdentifier := managementCluster.GetStampIdentifier(); stampIdentifier != "" {
			var err error
			scheduling, err = c.managementClusterSchedulingLister.Get(ctx, stampIdentifier)
			switch {
			case cosmosstorageutils.IsNotFoundError(err):
				// No capacity data cached yet: leave scheduling nil.
				scheduling = nil
			case err != nil:
				return nil, utils.TrackError(fmt.Errorf("failed to get scheduling document for management cluster %q from cache: %w", managementCluster.ResourceID.String(), err))
			}
		}

		evaluation := managementClusterEvaluation{
			resourceID:         managementCluster.ResourceID,
			availableResources: c.availableResources(ctx, scheduling),
			contention:         resourceContention(scheduling, now),
			scheduling:         scheduling,
		}
		if scheduling != nil {
			pending := sets.New[string]()
			for _, id := range scheduling.Status.PendingAssignedClusters {
				if id != nil {
					pending.Insert(strings.ToLower(id.String()))
				}
			}
			evaluation.pendingAssignments = pending.Len()
		}
		// Policy and readiness take precedence over missing capacity observations.
		switch {
		case managementCluster.Spec.SchedulingPolicy == fleetapi.ManagementClusterSchedulingPolicyUnschedulable:
			evaluation.eligibility, evaluation.reason = ineligible, "management cluster is not schedulable"
		case managementCluster.Spec.SchedulingPolicy != fleetapi.ManagementClusterSchedulingPolicySchedulable:
			evaluation.eligibility, evaluation.reason = unknownEligibility, fmt.Sprintf("unknown scheduling policy %q", managementCluster.Spec.SchedulingPolicy)
		case meta.IsStatusConditionFalse(managementCluster.Status.Conditions, string(fleetapi.ManagementClusterConditionReady)):
			evaluation.eligibility, evaluation.reason = ineligible, "management cluster is not Ready"
		case !meta.IsStatusConditionTrue(managementCluster.Status.Conditions, string(fleetapi.ManagementClusterConditionReady)):
			evaluation.eligibility, evaluation.reason = unknownEligibility, "management cluster readiness is unknown"
		case scheduling == nil:
			evaluation.eligibility, evaluation.reason = unknownEligibility, "no scheduling/capacity data available"
		case !meta.IsStatusConditionTrue(scheduling.Status.Conditions, fleetapi.ConditionTypeCapacityDataCurrent) ||
			!meta.IsStatusConditionTrue(scheduling.Status.Conditions, fleetapi.ConditionTypeScalingDataCurrent):
			evaluation.eligibility, evaluation.reason = unknownEligibility, "scheduling/capacity data is not current"
		default:
			evaluation.eligibility = eligible
		}
		evaluations = append(evaluations, evaluation)
	}
	return evaluations, nil
}

// resourceContention estimates HCP contention against current worker capacity,
// not the scale ceiling. It excludes non-HCP workloads and does not reserve CPU
// or memory for pending HCPs. Incomplete, invalid or stale observations are unknown.
func resourceContention(scheduling *fleetapi.ManagementClusterScheduling, now time.Time) *float64 {
	if scheduling == nil {
		return nil
	}
	observed := scheduling.Status.ObservedResources
	if observed.LastReportedAt == nil || observed.LastReportedAt.IsZero() ||
		observed.LastReportedAt.After(now) || now.Sub(observed.LastReportedAt.Time) > 5*time.Minute {
		return nil
	}
	var score float64
	for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		capacity, hasCapacity := observed.Capacity[name]
		requests, hasRequests := observed.Requests[name]
		usage, hasUsage := observed.Usage[name]
		if !hasCapacity || !hasRequests || !hasUsage || capacity.Sign() <= 0 || requests.Sign() < 0 || usage.Sign() < 0 {
			return nil
		}
		c, r, u := capacity.AsApproximateFloat64(), requests.AsApproximateFloat64(), usage.AsApproximateFloat64()
		for _, value := range []float64{c, r, u} {
			if math.IsNaN(value) || math.IsInf(value, 0) {
				return nil
			}
		}
		if c <= 0 {
			return nil
		}
		ratio := math.Max(r, u) / c
		if math.IsNaN(ratio) || math.IsInf(ratio, 0) {
			return nil
		}
		score = math.Max(score, ratio)
	}
	return &score
}

// selectByCapacity chooses an eligible cluster meeting requiredSwiftNICs. SWIFT
// placements prefer the most available NICs. Zero-NIC placements prefer lower
// known contention, then fewer pending assignments, then the lowest resource ID.
// If all scores are unknown, legacy NIC ordering (then resource ID) is preserved.
// A known fit yields CapacityAvailable=True regardless of other unknown evaluations.
// Only when no fit exists do we collect rejection details and report Unknown or False.
// Returns the chosen resource ID and the exact scheduling snapshot evaluated;
// reservation must write through that snapshot's ETag. Both are nil when no fit exists.
func selectByCapacity(evaluations []managementClusterEvaluation, requiredSwiftNICs int64) (*azcorearm.ResourceID, *fleetapi.ManagementClusterScheduling, metav1.Condition) {
	var chosen *managementClusterEvaluation
	var highestAvailable int64
	for _, evaluation := range evaluations {
		if evaluation.eligibility != eligible {
			continue
		}
		available := swiftNICCount(evaluation.availableResources)
		if available < requiredSwiftNICs {
			continue
		}
		better := chosen == nil || available > highestAvailable ||
			(available == highestAvailable && evaluation.resourceID.String() < chosen.resourceID.String())
		if chosen != nil && requiredSwiftNICs == 0 && (evaluation.contention != nil || chosen.contention != nil) {
			switch {
			case evaluation.contention == nil:
				better = false
			case chosen.contention == nil:
				better = true
			case *evaluation.contention != *chosen.contention:
				better = *evaluation.contention < *chosen.contention
			case evaluation.pendingAssignments != chosen.pendingAssignments:
				better = evaluation.pendingAssignments < chosen.pendingAssignments
			default:
				better = evaluation.resourceID.String() < chosen.resourceID.String()
			}
		}
		if better {
			chosen = &evaluation
			highestAvailable = available
		}
	}
	if chosen == nil {
		return nil, nil, noPlacementCondition(evaluations, requiredSwiftNICs)
	}
	return chosen.resourceID, chosen.scheduling, metav1.Condition{
		Type:    coreapi.CapacityAvailableConditionType,
		Status:  metav1.ConditionTrue,
		Reason:  coreapi.CapacityReasonAvailable,
		Message: "placed on " + chosen.resourceID.Name,
	}
}

// noPlacementCondition explains a failed selection. Call only after finding no fit:
// every eligible cluster therefore lacks capacity. Any unknown eligibility prevents
// declaring capacity unavailable, even when other clusters have known blockers.
func noPlacementCondition(evaluations []managementClusterEvaluation, requiredSwiftNICs int64) metav1.Condition {
	var unknownCount, insufficientCapacityCount int
	var eliminated []string
	for _, evaluation := range evaluations {
		id := evaluation.resourceID.String()
		switch evaluation.eligibility {
		case eligible:
			insufficientCapacityCount++
			eliminated = append(eliminated, fmt.Sprintf("%s: insufficient swift-NIC capacity (available %d, need %d)", id, swiftNICCount(evaluation.availableResources), requiredSwiftNICs))
		case unknownEligibility:
			unknownCount++
			eliminated = append(eliminated, fmt.Sprintf("%s: %s", id, evaluation.reason))
		default:
			eliminated = append(eliminated, fmt.Sprintf("%s: %s", id, evaluation.reason))
		}
	}

	condition := metav1.Condition{Type: coreapi.CapacityAvailableConditionType}
	switch {
	case unknownCount > 0:
		condition.Status = metav1.ConditionUnknown
		condition.Reason = coreapi.CapacityReasonEvaluationIncomplete
		condition.Message = "capacity availability could not be established"
	case insufficientCapacityCount > 0:
		condition.Status = metav1.ConditionFalse
		condition.Reason = coreapi.CapacityReasonInsufficientCapacity
		condition.Message = fmt.Sprintf("no eligible management cluster with at least %d available swift NICs among %d management cluster(s)", requiredSwiftNICs, len(evaluations))
	default:
		condition.Status = metav1.ConditionFalse
		condition.Reason = coreapi.CapacityReasonNoEligibleManagementCluster
		condition.Message = "no management cluster is currently eligible"
	}
	if len(eliminated) > 0 {
		condition.Message += ": " + strings.Join(eliminated, " ; ")
	}
	return condition
}

// availableResources returns the resources still available on a management
// cluster: ScaleCeiling.Capacity minus the higher of ObservedResources.Usage
// and ObservedResources.Requests (per resource), with swift-NIC further
// reduced by the per-cluster reservation for each NotReady or Pending HCP.
// A nil scheduling document yields an empty ResourceList
//
//	available = ScaleCeiling.Capacity
//	          - max(ObservedResources.Usage, ObservedResources.Requests)
//	          - sum(swiftNICsForResourceID(each NotReadyResourceIDs entry))    (swift-nic only)
//	          - sum(swiftNICsForResourceID(each PendingAssignedClusters entry)) (swift-nic only)
//
// Usage reflects actual consumption (from live metrics); Requests reflects
// what the scheduler has already committed the node to, which kube-scheduler
// enforces regardless of real usage. A resource whose pods run hotter than
// their requests (Usage > Requests) is under-reported by Requests alone, and
// a resource that is requested but idle (Requests > Usage) is over-reported by
// Usage alone — taking the higher of the two never understates consumption.
// For swift-NIC, Usage and Requests are always equal by construction (NICs
// have no real utilization metric), so this is a no-op there.
//
// NotReady and Pending HCPs each reserve their own swift-NIC count, resolved
// per-cluster via swiftNICsForResourceID (0 for non-SWIFT, 1 for SWIFT
// SingleReplica, else swiftNICsPerHCP); nil list entries reserve nothing.
// Capacity is bounded against the ScaleCeiling (max node count), reflecting
// the worst case.
func (c *placementSyncer) availableResources(ctx context.Context, scheduling *fleetapi.ManagementClusterScheduling) corev1.ResourceList {
	if scheduling == nil {
		return corev1.ResourceList{}
	}
	available := scheduling.Status.ScaleCeiling.Capacity.DeepCopy()
	if available == nil {
		available = corev1.ResourceList{}
	}
	usage := scheduling.Status.ObservedResources.Usage
	requests := scheduling.Status.ObservedResources.Requests
	for name := range sets.KeySet(usage).Union(sets.KeySet(requests)) {
		consumed := usage[name]
		if requested := requests[name]; requested.Cmp(consumed) > 0 {
			consumed = requested
		}
		quantity := available[name]
		quantity.Sub(consumed)
		available[name] = quantity
	}

	swiftNICReservation := c.swiftNICReservation(ctx, scheduling.Status.NotReadyResourceIDs) + c.swiftNICReservation(ctx, scheduling.Status.PendingAssignedClusters)
	if swiftNICReservation != 0 {
		quantity := available[kuberesources.SwiftNICResourceName]
		quantity.Sub(*resource.NewQuantity(swiftNICReservation, resource.DecimalSI))
		available[kuberesources.SwiftNICResourceName] = quantity
	}

	return available
}

// swiftNICCount returns the swift-NIC quantity in a ResourceList as an int64,
// or 0 when the resource is absent.
func swiftNICCount(resources corev1.ResourceList) int64 {
	quantity, ok := resources[kuberesources.SwiftNICResourceName]
	if !ok {
		return 0
	}
	return quantity.Value()
}

// reservePendingAssignment adds clusterResourceID to the chosen management
// cluster's PendingAssignedClusters list (idempotently). On a write conflict it
// returns an error so the workqueue retries the whole reconcile with backoff.
func (c *placementSyncer) reservePendingAssignment(ctx context.Context, scheduling *fleetapi.ManagementClusterScheduling, managementClusterResourceID, clusterResourceID *azcorearm.ResourceID) error {
	for _, pending := range scheduling.Status.PendingAssignedClusters {
		if controllerutil.ResourceIDsEqual(pending, clusterResourceID) {
			return nil // already reserved
		}
	}

	stampIdentifier := stampIdentifierFromResourceID(managementClusterResourceID)
	schedulingCRUD := c.fleetDBClient.Stamps().ManagementClusters(stampIdentifier).Scheduling()
	updated := scheduling.DeepCopy()
	// TODO: also increase the estimated resource utilization for this reservation
	// (e.g. reflect the swift-NIC cost of the pending HCP in
	// ObservedResources.Usage) so capacity accounting reflects the pending
	// assignment directly, not only indirectly via the PendingAssignedClusters
	// entries.
	updated.Status.PendingAssignedClusters = append(updated.Status.PendingAssignedClusters, coreapi.DeepCopyResourceID(clusterResourceID))
	if _, err := schedulingCRUD.Replace(ctx, updated, nil); err != nil {
		return utils.TrackError(fmt.Errorf("failed to reserve pending assignment on management cluster %q: %w", managementClusterResourceID.String(), err))
	}
	return nil
}

// recordPlacementDecision writes capacity evidence and any resolved placement
// together on the same ServiceProviderCluster revision.
func (c *placementSyncer) recordPlacementDecision(ctx context.Context, key controllerutils.HCPClusterKey, serviceProviderCluster *coreapi.ServiceProviderCluster, chosen *azcorearm.ResourceID, condition metav1.Condition, operationID string) error {
	updated := serviceProviderCluster.DeepCopy()
	if chosen != nil {
		updated.Spec.ManagementClusterResourceID = coreapi.DeepCopyResourceID(chosen)
	}
	if updated.Status.Placement == nil {
		updated.Status.Placement = &coreapi.ServiceProviderClusterPlacementStatus{}
	}
	placement := updated.Status.Placement
	previous := meta.FindStatusCondition(placement.Conditions, condition.Type)
	sameShortfall := previous != nil && previous.Status == metav1.ConditionFalse && condition.Status == metav1.ConditionFalse &&
		previous.Reason == condition.Reason && placement.ObservedOperationID == operationID
	changed := meta.SetStatusCondition(&placement.Conditions, condition)
	if c.writeFailureClassification && condition.Status == metav1.ConditionFalse {
		// A new attempt can observe the same shortfall without changing the condition.
		placement.ObservedOperationID = operationID
	} else if changed && !sameShortfall {
		// A diagnostic-only change during rollback doesn't invalidate the observation.
		placement.ObservedOperationID = ""
	}
	if !controllerutil.NeedsUpdate(serviceProviderCluster, updated) {
		return nil
	}

	spcCRUD := c.cosmosClient.ServiceProviderClusters(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if _, err := spcCRUD.Replace(ctx, updated, nil); err != nil {
		return utils.TrackError(fmt.Errorf("failed to record ServiceProviderCluster placement: %w", err))
	}
	return nil
}
