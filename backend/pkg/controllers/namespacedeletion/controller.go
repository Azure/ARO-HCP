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

// Package namespacedeletion observes HostedCluster namespace cleanup requests
// and reports eligibility through Fleet Cosmos status.
package namespacedeletion

import (
	"context"
	"fmt"
	"strings"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/fleetcosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/kubeappliercosmosstorage"
	azureclient "github.com/Azure/ARO-HCP/backend/pkg/azure/client"
	backendcontrollerutils "github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	controllerutil "github.com/Azure/ARO-HCP/internal/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/fleetinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/fleetlisters"
	"github.com/Azure/ARO-HCP/internal/database/listers/kubeapplierlisters"
	"github.com/Azure/ARO-HCP/internal/namespacedeletiongate"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	// NamespaceDeletionControllerName is the single source of truth for this
	// controller's name: the controller struct, the workqueue name (and
	// therefore the Prometheus label), the ctx controller name, and the logger
	// field all take their value from here.
	NamespaceDeletionControllerName = "NamespaceDeletion"

	// resyncPeriod re-enqueues each request so an observation that has not
	// arrived yet, or a dwell that has since elapsed, is picked up without an
	// external trigger. The management cluster's state changes outside the
	// Cosmos change feed, so a timer is the only thing that notices.
	resyncPeriod = 2 * time.Minute

	// desireNamePrefix namespaces the desires this controller creates within
	// the management cluster's desire collection, so they are recognisable and
	// cannot collide with another controller's.
	desireNamePrefix = "namespacedeletion-"

	// terminalRetentionPeriod is how long a settled request is kept before the
	// controller deletes it.
	//
	// Nothing else collects these documents: they are stamp-rooted, so
	// DeleteOrphanedCosmosResources cannot reach them by its subscription-prefix
	// walk. The window is long enough that an operator who acts on Friday can
	// still read the result the following week.
	terminalRetentionPeriod = 14 * 24 * time.Hour
)

// Config controls eligibility checks.
type Config struct {
	// MinimumDwell is the minimum age of a Terminating namespace eligible for cleanup.
	MinimumDwell time.Duration

	// EnvIdentifier anchors the ocm-<env>-<id> namespace grammar. The admin API
	// does not receive it and validates structure only, so this is where the
	// environment check actually happens.
	EnvIdentifier string
}

type namespaceDeletionSyncer struct {
	fleetDBClient         fleetcosmosstorage.FleetDBClient
	requestLister         fleetlisters.NamespaceDeletionLister
	resourcesDBClient     corecosmosstorage.ResourcesDBClient
	kubeApplierDBClients  kubeappliercosmosstorage.KubeApplierDBClients
	readDesireLister      kubeapplierlisters.ReadDesireLister
	azureFPAClientBuilder azureclient.FirstPartyApplicationClientBuilder
	config                Config
}

// NewNamespaceDeletionController reconciles NamespaceDeletion documents.
func NewNamespaceDeletionController(
	fleetDBClient fleetcosmosstorage.FleetDBClient,
	resourcesDBClient corecosmosstorage.ResourcesDBClient,
	kubeApplierDBClients kubeappliercosmosstorage.KubeApplierDBClients,
	readDesireLister kubeapplierlisters.ReadDesireLister,
	azureFPAClientBuilder azureclient.FirstPartyApplicationClientBuilder,
	fleetInformers fleetinformers.FleetInformers,
	config Config,
) *controllerutil.GenericWatchingController[backendcontrollerutils.NamespaceDeletionKey] {
	syncer := &namespaceDeletionSyncer{
		fleetDBClient:         fleetDBClient,
		resourcesDBClient:     resourcesDBClient,
		kubeApplierDBClients:  kubeApplierDBClients,
		readDesireLister:      readDesireLister,
		azureFPAClientBuilder: azureFPAClientBuilder,
		config:                config,
	}

	if fleetInformers != nil {
		_, syncer.requestLister = fleetInformers.NamespaceDeletions()
	}

	return backendcontrollerutils.NewNamespaceDeletionWatchingController(
		NamespaceDeletionControllerName,
		fleetInformers,
		resyncPeriod,
		syncer,
	)
}

func desireName(requestName string) string {
	return desireNamePrefix + requestName
}

func ReadDesireNameFor(requestName string) string {
	return desireName(requestName)
}

func HostedClusterReadDesireNameFor(requestName string) string {
	return desireName(requestName) + "-hostedcluster"
}

func ControlPlaneNamespaceReadDesireNameFor(requestName string) string {
	return desireName(requestName) + "-controlplane"
}

func readDesireNames(requestName string) []string {
	return []string{
		ReadDesireNameFor(requestName),
		HostedClusterReadDesireNameFor(requestName),
		ControlPlaneNamespaceReadDesireNameFor(requestName),
	}
}

func namespaceTargetFor(hostedClusterNamespaceName string) kubeapplierapi.ResourceReference {
	return kubeapplierapi.ResourceReference{
		Group:    "",
		Version:  "v1",
		Resource: "namespaces",
		Name:     hostedClusterNamespaceName,
	}
}

func hostedClusterTargetFor(namespace, name string) kubeapplierapi.ResourceReference {
	return kubeapplierapi.ResourceReference{
		Group:     "hypershift.openshift.io",
		Version:   "v1beta1",
		Resource:  "hostedclusters",
		Namespace: namespace,
		Name:      name,
	}
}

// SyncOnce reconciles one NamespaceDeletion.
func (s *namespaceDeletionSyncer) SyncOnce(ctx context.Context, key backendcontrollerutils.NamespaceDeletionKey) error {
	requestCRUD := s.fleetDBClient.Stamps().ManagementClusters(key.StampIdentifier).NamespaceDeletions()

	var existing *fleetapi.NamespaceDeletion
	var err error
	if s.requestLister == nil {
		existing, err = requestCRUD.Get(ctx, key.Name)
	} else {
		existing, err = s.requestLister.Get(ctx, key.StampIdentifier, key.Name)
	}
	if cosmosstorageutils.IsNotFoundError(err) {
		return s.retireOwnedDesires(ctx, key)
	}
	if err != nil {
		return utils.TrackError(err)
	}

	if isSettled(existing) {
		return s.reconcileTerminal(ctx, requestCRUD, key, existing)
	}

	updated := existing.DeepCopy()
	outcome := s.reconcile(ctx, key, updated)
	if outcome == nil {
		clearDegraded(updated)
	}
	return s.persist(ctx, requestCRUD, updated, existing, outcome)
}

// reconcile runs the gate sequence and records the outcome on updated. It
// returns an error only for conditions worth retrying at the workqueue level;
// everything the operator needs to see is written to conditions.
func (s *namespaceDeletionSyncer) reconcile(
	ctx context.Context,
	key backendcontrollerutils.NamespaceDeletionKey,
	request *fleetapi.NamespaceDeletion,
) error {
	if request.Spec.ManagementClusterName != fleetapi.ManagementClusterResourceName {
		setStopped(request, reasonNamespaceIdentityMismatch, fmt.Sprintf(
			"Management cluster %q is not supported for this request.", request.Spec.ManagementClusterName))
		return nil
	}
	relationship, err := fleetapihelpers.RelateHostedClusterNamespace(
		request.Spec.HostedClusterNamespaceName, request.Spec.HostedClusterName, s.config.EnvIdentifier)
	if err != nil {
		// The grammar is checked at POST too, but the environment identifier is
		// only known here, so a request can reach this point and fail. It is a
		// latched stop rather than a retry: no amount of waiting fixes a name.
		setStopped(request, reasonNamespaceIdentityMismatch, utils.ErrorMessageWithoutLineTracking(err))
		return nil
	}

	// Collect all three observations before evaluating eligibility.
	namespaceObs, err := s.observeNamespace(ctx, key, request)
	if err != nil {
		setIncomplete(request, reasonObservationFailed, "Waiting for successful management cluster observations.")
		setDegraded(request, reasonObservationFailed, utils.ErrorMessageWithoutLineTracking(err))
		return utils.TrackError(err)
	}
	hostedClusterObs, err := s.observeHostedCluster(ctx, key, request.Spec.HostedClusterName, relationship)
	if err != nil {
		setIncomplete(request, reasonObservationFailed, "Waiting for successful management cluster observations.")
		setDegraded(request, reasonObservationFailed, utils.ErrorMessageWithoutLineTracking(err))
		return utils.TrackError(err)
	}
	controlPlaneObs, err := s.observeNamespaceTarget(ctx, key, ControlPlaneNamespaceReadDesireNameFor(key.Name), relationship.ControlPlaneNamespace)
	if err != nil {
		setIncomplete(request, reasonObservationFailed, "Waiting for successful management cluster observations.")
		setDegraded(request, reasonObservationFailed, utils.ErrorMessageWithoutLineTracking(err))
		return utils.TrackError(err)
	}

	if namespaceObs.pending || hostedClusterObs.pending || controlPlaneObs.pending {
		setIncomplete(request, reasonObservationPending, fmt.Sprintf(
			"Waiting for observations of namespace %q and its related resources on management cluster %q.",
			request.Spec.HostedClusterNamespaceName, key.StampIdentifier))
		return nil
	}

	if namespaceObs.absent && controlPlaneObs.absent {
		setComplete(request, reasonNamespaceAbsent, fmt.Sprintf(
			"HostedCluster namespace %q and its control-plane namespace %q are absent.",
			relationship.HostedClusterNamespace, relationship.ControlPlaneNamespace))
		return nil
	}

	// A namespace must already be Terminating to qualify.
	if !namespaceObs.absent && namespaceObs.deletionTimestamp == nil {
		setStopped(request, reasonNamespaceNotTerminating, fmt.Sprintf(
			"Namespace %q is Active. Only namespaces already Terminating are eligible for cleanup.",
			request.Spec.HostedClusterNamespaceName))
		return nil
	}

	if hostedClusterObs.present && hostedClusterObs.name != request.Spec.HostedClusterName {
		setStopped(request, reasonHostedClusterIdentityMismatch, fmt.Sprintf(
			"Requested HostedCluster %q in namespace %q, but observed HostedCluster %q. No change was made. Verify the name, then submit a corrected request.",
			request.Spec.HostedClusterName, relationship.HostedClusterNamespace, hostedClusterObs.name))
		return nil
	}

	// Persist observed UIDs before reporting eligibility.
	if (!namespaceObs.absent && len(namespaceObs.uid) == 0) || (hostedClusterObs.present && len(hostedClusterObs.uid) == 0) ||
		(!controlPlaneObs.absent && len(controlPlaneObs.uid) == 0) {
		setStopped(request, reasonNamespaceIdentityMismatch, "A live Kubernetes object has no UID; no cleanup action was scheduled.")
		return nil
	}
	if !namespaceObs.absent {
		switch {
		case len(request.Status.NamespaceUID) == 0:
			request.Status.NamespaceUID = namespaceObs.uid
			setIncomplete(request, reasonObservationPending, "Pinned namespace identity; persisting it before cleanup.")
			return nil
		case request.Status.NamespaceUID != namespaceObs.uid:
			setStopped(request, reasonNamespaceUIDChanged, fmt.Sprintf(
				"Namespace %q now has UID %q but this request pinned %q; it was replaced and this attempt is void.",
				request.Spec.HostedClusterNamespaceName, namespaceObs.uid, request.Status.NamespaceUID))
			return nil
		}
	}
	if hostedClusterObs.present {
		switch {
		case len(request.Status.HostedClusterUID) == 0:
			request.Status.HostedClusterUID = hostedClusterObs.uid
			setIncomplete(request, reasonObservationPending, "Pinned HostedCluster identity; persisting it before cleanup.")
			return nil
		case request.Status.HostedClusterUID != hostedClusterObs.uid:
			setStopped(request, reasonHostedClusterIdentityMismatch, "HostedCluster UID changed since this request was bound; no cleanup action was scheduled.")
			return nil
		}
	}
	if !controlPlaneObs.absent {
		switch {
		case len(request.Status.ControlPlaneNamespaceUID) == 0:
			request.Status.ControlPlaneNamespaceUID = controlPlaneObs.uid
			setIncomplete(request, reasonObservationPending, "Pinned control-plane namespace identity; persisting it before cleanup.")
			return nil
		case request.Status.ControlPlaneNamespaceUID != controlPlaneObs.uid:
			setStopped(request, reasonNamespaceUIDChanged, "Control-plane namespace UID changed; no cleanup action was scheduled.")
			return nil
		}
	}

	if stop := s.checkHostedClusterOrphaned(ctx, key, request, relationship); stop != nil {
		return stop.apply(request)
	}

	if namespaceObs.absent && len(request.Status.NamespaceUID) == 0 {
		setStopped(request, reasonNamespaceIdentityMismatch, "The HostedCluster namespace is absent before its UID could be pinned; no control-plane cleanup action was scheduled.")
		return nil
	}

	// Reject recently started namespace deletions.
	if !namespaceObs.absent {
		elapsed := time.Since(namespaceObs.deletionTimestamp.Time)
		if elapsed < s.config.MinimumDwell {
			setIncomplete(request, reasonDwellNotElapsed, fmt.Sprintf(
				"Namespace %q has been terminating for %s, which is less than the required dwell of %s. deletionTimestamp=%s.",
				request.Spec.HostedClusterNamespaceName, elapsed.Round(time.Second), s.config.MinimumDwell,
				namespaceObs.deletionTimestamp.UTC().Format(time.RFC3339)))
			return nil
		}
	}

	if !controlPlaneObs.absent && controlPlaneObs.deletionTimestamp == nil {
		setStopped(request, reasonNamespaceNotTerminating, "Control-plane namespace is not Terminating.")
		return nil
	}

	if hostedClusterObs.present {
		if hostedClusterObs.deletionTimestamp == nil {
			setStopped(request, reasonHostedClusterLive, fmt.Sprintf("HostedCluster %q must already be deleting to qualify for cleanup.", hostedClusterObs.name))
			return nil
		}
		state, err := s.readManagedResourceGroupState(ctx, hostedClusterObs)
		if err != nil {
			setIncomplete(request, reasonObservationFailed, "Waiting for the Azure managed resource group observation.")
			setDegraded(request, reasonObservationFailed, utils.ErrorMessageWithoutLineTracking(err))
			return utils.TrackError(err)
		}
		switch state {
		case managedResourceGroupDeleting:
			setIncomplete(request, reasonWaitingForManagedResourceGroupDeletion, fmt.Sprintf(
				"Azure managed resource group %q is deleting. Waiting for Azure to report it absent.", hostedClusterObs.azureResourceGroup))
			return nil
		case managedResourceGroupInProgress:
			setIncomplete(request, reasonWaitingForManagedResourceGroupDeletion, fmt.Sprintf(
				"Azure managed resource group %q is still provisioning. Waiting for Azure to report it absent.", hostedClusterObs.azureResourceGroup))
			return nil
		case managedResourceGroupDeletionFailed:
			setIncomplete(request, reasonManagedResourceGroupDeletionFailed, fmt.Sprintf("Azure managed resource group %q still exists and Azure reports Failed or Canceled. Eligibility will be checked again.", hostedClusterObs.azureResourceGroup))
			return nil
		case managedResourceGroupStable:
			setIncomplete(request, reasonManagedResourceGroupPresent, fmt.Sprintf("Azure managed resource group %q still exists. Eligibility will be checked again.", hostedClusterObs.azureResourceGroup))
			return nil
		}
	}

	firstStep := "check HostedCluster namespace inventory"
	if !controlPlaneObs.absent {
		firstStep = "check control-plane namespace inventory"
		if hostedClusterObs.present {
			firstStep = "check control-plane CAPI Machines, MachineSets and MachineDeployments"
		}
	} else if hostedClusterObs.present {
		firstStep = "check NodePools in the HostedCluster namespace"
	}
	message := fmt.Sprintf("HostedCluster namespace %q and control-plane namespace %q are eligible for cleanup. Waiting for an executor to %s.",
		relationship.HostedClusterNamespace, relationship.ControlPlaneNamespace, firstStep)
	if !controlPlaneObs.absent {
		message += " " + controlPlaneNamespaceStuckMessage(relationship.ControlPlaneNamespace, controlPlaneObs)
	}
	setIncomplete(request, reasonAwaitingExecutor, message)
	return nil
}

// ownershipStop carries a gate verdict that blocks the request.
type ownershipStop struct {
	degraded bool
	reason   string
	message  string
	cause    error
}

func (o *ownershipStop) apply(request *fleetapi.NamespaceDeletion) error {
	if o.degraded {
		setIncomplete(request, o.reason, o.message)
		setDegraded(request, o.reason, o.message)
		// Persist Degraded and return an error so the workqueue retries a failed
		// ownership lookup instead of waiting for the periodic resync.
		if o.cause != nil {
			return utils.TrackError(o.cause)
		}
		return utils.TrackError(fmt.Errorf("ownership check unavailable: %s", o.message))
	}
	setStopped(request, o.reason, o.message)
	return nil
}

// checkHostedClusterOrphaned checks whether a Cosmos cluster record or another
// ApplyDesire still owns the HostedCluster or either of its namespaces.
func (s *namespaceDeletionSyncer) checkHostedClusterOrphaned(
	ctx context.Context,
	key backendcontrollerutils.NamespaceDeletionKey,
	request *fleetapi.NamespaceDeletion,
	relationship *fleetapihelpers.NamespaceRelationship,
) *ownershipStop {
	managementClusterResourceID, err := fleetapihelpers.ToManagementClusterResourceID(key.StampIdentifier)
	if err != nil {
		return &ownershipStop{degraded: true, reason: reasonOwnershipCheckFailed, message: utils.ErrorMessageWithoutLineTracking(err), cause: err}
	}

	var clusterLister namespacedeletiongate.ServiceProviderClusterLister
	if s.resourcesDBClient != nil {
		clusterLister = s.resourcesDBClient.ResourcesGlobalListers().ServiceProviderClusters()
	}

	var desireLister namespacedeletiongate.ApplyDesireLister
	if s.kubeApplierDBClients != nil {
		client, clientErr := s.kubeApplierDBClients.For(ctx, managementClusterResourceID)
		if clientErr != nil {
			return &ownershipStop{degraded: true, reason: reasonOwnershipCheckFailed, message: utils.ErrorMessageWithoutLineTracking(clientErr), cause: clientErr}
		}
		if client != nil {
			desireLister = client.Listers().ApplyDesires()
		}
	}

	result := namespacedeletiongate.Evaluate(ctx, clusterLister, desireLister, namespacedeletiongate.Target{
		ManagementClusterResourceID: managementClusterResourceID.String(),
		HostedClusterNamespace:      relationship.HostedClusterNamespace,
		ControlPlaneNamespace:       relationship.ControlPlaneNamespace,
	})

	switch result.Verdict {
	case namespacedeletiongate.VerdictUnowned:
		return nil
	case namespacedeletiongate.VerdictOwned:
		if len(result.ConflictingDesire) > 0 {
			return &ownershipStop{reason: reasonActiveDesirePresent, message: fmt.Sprintf(
				"ApplyDesire %q still maintains namespace %q; resolve that owner before retrying. No change was made.",
				result.ConflictingDesire, request.Spec.HostedClusterNamespaceName)}
		}
		return &ownershipStop{reason: reasonClusterRecordPresent, message: fmt.Sprintf(
			"Cluster %q now claims namespace %q (%s); use the normal cluster deletion flow. No change was made.",
			result.OwnerResourceID, request.Spec.HostedClusterNamespaceName, result.Detail)}
	default:
		// Indeterminate and Unavailable both block and both are retryable. A
		// failed lookup is never reported as absence.
		return &ownershipStop{
			degraded: true,
			reason:   reasonOwnershipCheckFailed,
			message: fmt.Sprintf(
				"The ownership check for namespace %q did not complete (%s): %s. This is not evidence that the namespace is unowned.",
				request.Spec.HostedClusterNamespaceName, result.Verdict, result.Detail),
			cause: result.Err,
		}
	}
}

// reconcileTerminal handles a request that has settled.
//
// Two things have to happen and neither happens on its own. The desires this
// controller created are released, because otherwise every invocation would
// leave a permanent watch behind. Then, once the request has aged past the
// retention window, the document itself is deleted.
//
// The desires go first. Deleting the document first would lose the only
// reference to them and strand them permanently — and failure to retire is not
// success.
func (s *namespaceDeletionSyncer) reconcileTerminal(
	ctx context.Context,
	requestCRUD cosmosstorageutils.ValidatingResourceCRUD[fleetapi.NamespaceDeletion, *fleetapi.NamespaceDeletion],
	key backendcontrollerutils.NamespaceDeletionKey,
	request *fleetapi.NamespaceDeletion,
) error {
	logger := utils.LoggerFromContext(ctx)

	if err := s.retireOwnedDesires(ctx, key); err != nil {
		return utils.TrackError(err)
	}

	if request.Status.CompletedAt == nil {
		updated := request.DeepCopy()
		now := metav1.NewTime(time.Now())
		updated.Status.CompletedAt = &now
		return s.persist(ctx, requestCRUD, updated, request, nil)
	}
	if apimeta.IsStatusConditionTrue(request.Status.Conditions, fleetapi.ConditionTypeNamespaceDeletionStopped) &&
		request.Spec.RetryGeneration == request.Status.AttemptGeneration+1 {
		// The retry uses the same names. Wait for the cache to drop the old
		// observations before allowing a new attempt to consume them.
		if s.readDesireLister != nil {
			for _, name := range readDesireNames(key.Name) {
				_, err := s.readDesireLister.GetForManagementCluster(ctx, key.StampIdentifier, name)
				if err == nil {
					return nil
				}
				if !cosmosstorageutils.IsNotFoundError(err) {
					return utils.TrackError(err)
				}
			}
		}
		updated := request.DeepCopy()
		stopped := apimeta.FindStatusCondition(request.Status.Conditions, fleetapi.ConditionTypeNamespaceDeletionStopped)
		reason := request.Status.AttemptReason
		if request.Status.AttemptGeneration == 0 {
			reason = request.Spec.RequestReason
		}
		updated.Status.PreviousAttempts = append(updated.Status.PreviousAttempts, fleetapi.NamespaceDeletionAttempt{
			Generation:  request.Status.AttemptGeneration,
			Reason:      reason,
			StoppedAt:   *request.Status.CompletedAt,
			StopReason:  stopped.Reason,
			StopMessage: stopped.Message,
		})
		updated.Status.AttemptGeneration = request.Spec.RetryGeneration
		updated.Status.AttemptReason = request.Spec.RetryReason
		updated.Status.CleanupIntent = ""
		updated.Status.Conditions = nil
		updated.Status.CompletedAt = nil
		return s.persist(ctx, requestCRUD, updated, request, nil)
	}

	if time.Since(request.Status.CompletedAt.Time) < terminalRetentionPeriod {
		return nil
	}

	logger.Info("retiring settled namespace deletion request past its retention window",
		"completedAt", request.Status.CompletedAt.Time, "retentionPeriod", terminalRetentionPeriod)

	if err := requestCRUD.DeleteWithETag(ctx, key.Name, request.CosmosETag); err != nil {
		if cosmosstorageutils.IsNotFoundError(err) || cosmosstorageutils.IsPreconditionFailedError(err) {
			return nil
		}
		return utils.TrackError(err)
	}
	return nil
}

// retireOwnedDesires removes the request's three ReadDesires. Missing desires
// are already retired.
//
// An unreachable management cluster is reported as an error rather than
// swallowed. Returning success here would let retention delete the request
// while its watch may still exist, losing the only durable reference to it.
func (s *namespaceDeletionSyncer) retireOwnedDesires(ctx context.Context, key backendcontrollerutils.NamespaceDeletionKey) error {
	managementClusterResourceID, err := fleetapihelpers.ToManagementClusterResourceID(key.StampIdentifier)
	if err != nil {
		return utils.TrackError(err)
	}

	kubeApplierClient, err := s.kubeApplierDBClients.For(ctx, managementClusterResourceID)
	if err != nil {
		return utils.TrackError(err)
	}
	if kubeApplierClient == nil {
		return utils.TrackError(fmt.Errorf("kube-applier Cosmos client not available for management cluster %q; cannot confirm desires were retired", key.StampIdentifier))
	}

	readCRUD, err := kubeApplierClient.ReadDesiresForManagementCluster(key.StampIdentifier)
	if err != nil {
		return utils.TrackError(err)
	}
	// The scoped CRUD takes a leaf name and builds the full resource ID itself.
	// Passing a full resource ID here would make it prepend the scope a second
	// time, so the delete would miss and its NotFound would be swallowed as
	// success — leaving the desire behind forever.
	for _, name := range readDesireNames(key.Name) {
		if err := readCRUD.Delete(ctx, name); err != nil && !cosmosstorageutils.IsNotFoundError(err) {
			return utils.TrackError(err)
		}
	}

	return nil
}

func (s *namespaceDeletionSyncer) persist(
	ctx context.Context,
	crud cosmosstorageutils.ValidatingResourceCRUD[fleetapi.NamespaceDeletion, *fleetapi.NamespaceDeletion],
	updated, existing *fleetapi.NamespaceDeletion,
	syncErr error,
) error {
	// An unchanged status must not trigger a Cosmos write. Each write changes
	// the ETag and triggers another informer update, which would turn a waiting
	// request into a self-sustaining read/write loop instead of resting until
	// the next resync.
	if !controllerutil.NeedsUpdate(existing, updated) {
		return syncErr
	}
	if _, err := crud.Replace(ctx, updated, existing, nil); err != nil {
		if cosmosstorageutils.IsPreconditionFailedError(err) {
			// Another writer won the race; the resync reconciles any drift.
			return syncErr
		}
		return utils.TrackError(err)
	}
	return syncErr
}

func (s *namespaceDeletionSyncer) managementCluster(key backendcontrollerutils.NamespaceDeletionKey) (*azcorearm.ResourceID, error) {
	return fleetapihelpers.ToManagementClusterResourceID(key.StampIdentifier)
}

func controlPlaneNamespaceStuckMessage(name string, observation namespaceObservation) string {
	const relevant = "NamespaceContentRemaining, NamespaceFinalizersRemaining, NamespaceDeletionDiscoveryFailure"
	var details []string
	for _, condition := range observation.conditions {
		switch condition.Type {
		case "NamespaceContentRemaining", "NamespaceFinalizersRemaining", "NamespaceDeletionDiscoveryFailure":
			details = append(details, fmt.Sprintf("%s=%s: %s", condition.Type, condition.Status, condition.Message))
		}
	}
	if len(details) == 0 {
		return fmt.Sprintf("Control-plane namespace %q: live namespace conditions (%s) are unavailable.", name, relevant)
	}
	return fmt.Sprintf("Control-plane namespace %q: live namespace conditions: %s.", name, strings.Join(details, "; "))
}

// isSettled reports whether a request has reached an outcome no further
// reconciliation will change.
func isSettled(request *fleetapi.NamespaceDeletion) bool {
	return apimeta.IsStatusConditionTrue(request.Status.Conditions, fleetapi.ConditionTypeNamespaceDeletionComplete) ||
		apimeta.IsStatusConditionTrue(request.Status.Conditions, fleetapi.ConditionTypeNamespaceDeletionStopped)
}

func setComplete(request *fleetapi.NamespaceDeletion, reason, message string) {
	apimeta.SetStatusCondition(&request.Status.Conditions, metav1.Condition{
		Type: fleetapi.ConditionTypeNamespaceDeletionComplete, Status: metav1.ConditionTrue,
		Reason: reason, Message: message,
	})
}

func setIncomplete(request *fleetapi.NamespaceDeletion, reason, message string) {
	apimeta.SetStatusCondition(&request.Status.Conditions, metav1.Condition{
		Type: fleetapi.ConditionTypeNamespaceDeletionComplete, Status: metav1.ConditionFalse,
		Reason: reason, Message: message,
	})
}

// setStopped latches a safety stop. Complete is pinned False alongside it so a
// reader cannot mistake a stopped attempt for an unfinished one that is still
// making progress.
func setStopped(request *fleetapi.NamespaceDeletion, reason, message string) {
	apimeta.SetStatusCondition(&request.Status.Conditions, metav1.Condition{
		Type: fleetapi.ConditionTypeNamespaceDeletionStopped, Status: metav1.ConditionTrue,
		Reason: reason, Message: message,
	})
	if !apimeta.IsStatusConditionTrue(request.Status.Conditions, fleetapi.ConditionTypeNamespaceDeletionComplete) {
		setIncomplete(request, reason, message)
	}
}

func setDegraded(request *fleetapi.NamespaceDeletion, reason, message string) {
	apimeta.SetStatusCondition(&request.Status.Conditions, metav1.Condition{
		Type: fleetapi.ConditionTypeNamespaceDeletionDegraded, Status: metav1.ConditionTrue,
		Reason: reason, Message: message,
	})
}

func clearDegraded(request *fleetapi.NamespaceDeletion) {
	apimeta.SetStatusCondition(&request.Status.Conditions, metav1.Condition{
		Type: fleetapi.ConditionTypeNamespaceDeletionDegraded, Status: metav1.ConditionFalse,
		Reason: reasonNoErrors, Message: "No retryable error is preventing progress.",
	})
}
