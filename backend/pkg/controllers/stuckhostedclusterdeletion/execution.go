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

package stuckhostedclusterdeletion

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/kubeapplierapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	backendcontrollerutils "github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/stuckclustercleanup"
	"github.com/Azure/ARO-HCP/internal/utils"
)

func executionDesireName(requestName string) string {
	return desireName(requestName) + "-executor"
}

var errExecutionPaused = errors.New("cleanup authorization was paused for operator review")

func (s *stuckHostedClusterDeletionSyncer) reconcileExecution(ctx context.Context, key backendcontrollerutils.NamespaceDeletionKey, request *fleetapi.NamespaceDeletion, relationship *fleetapihelpers.NamespaceRelationship) error {
	spec := stuckclustercleanup.Spec{
		HostedClusterName:        request.Spec.HostedClusterName,
		HostedClusterNamespace:   relationship.HostedClusterNamespace,
		HostedClusterUID:         request.Status.HostedClusterUID,
		NamespaceUID:             request.Status.NamespaceUID,
		ControlPlaneNamespace:    relationship.ControlPlaneNamespace,
		ControlPlaneNamespaceUID: request.Status.ControlPlaneNamespaceUID,
	}
	// A new namespace incarnation gets a separate immutable Kubernetes request.
	targetHash := sha256.Sum256(fmt.Appendf(nil, "%s/%s/%s/%s/%s", spec.HostedClusterNamespace, spec.HostedClusterName, spec.NamespaceUID, spec.HostedClusterUID, spec.ControlPlaneNamespaceUID))
	target := kubeapplierapi.ResourceReference{
		Group: stuckclustercleanup.Resource.Group, Version: stuckclustercleanup.Resource.Version,
		Resource: stuckclustercleanup.Resource.Resource, Name: fmt.Sprintf("namespace-cleanup-%x", targetHash[:16]),
	}
	name := executionDesireName(key.Name)
	if err := s.ensureCleanupApplyDesire(ctx, key, name, target, spec); err != nil {
		if errors.Is(err, errExecutionPaused) {
			setIncomplete(request, reasonExecutionPaused, errExecutionPaused.Error())
			return nil
		}
		setDegraded(request, reasonExecutionHandoffFailed, utils.ErrorMessageWithoutLineTracking(err))
		return utils.TrackError(err)
	}
	content, state, err := s.ensureReadDesire(ctx, key, name, target)
	if err != nil {
		setDegraded(request, reasonExecutionHandoffFailed, utils.ErrorMessageWithoutLineTracking(err))
		return utils.TrackError(err)
	}
	if state != observationReady {
		return nil
	}
	var observed stuckclustercleanup.Request
	if err := json.Unmarshal(content, &observed); err != nil {
		err = utils.TrackError(fmt.Errorf("decode cleanup executor request: %w", err))
		setDegraded(request, reasonExecutionObservationMismatch, utils.ErrorMessageWithoutLineTracking(err))
		return utils.TrackError(err)
	}
	if observed.Name != target.Name || observed.Spec != spec ||
		observed.Kind != stuckclustercleanup.Kind || observed.APIVersion != stuckclustercleanup.Resource.GroupVersion().String() {
		message := fmt.Sprintf("ReadDesire %q returned a cleanup CR that does not match the expected object %q and pinned target identity.", name, target.Name)
		setIncomplete(request, reasonAwaitingExecutor, message)
		setDegraded(request, reasonExecutionObservationMismatch, message)
		return utils.TrackError(errors.New(message))
	}
	if observed.Status == nil {
		return nil
	}
	progress := meta.FindStatusCondition(observed.Status.Conditions, stuckclustercleanup.ConditionSuccessfullyDeleted)
	if progress != nil && progress.ObservedGeneration == observed.Generation {
		// The namespace observations still determine Fleet completion.
		setIncomplete(request, reasonExecutionInProgress, fmt.Sprintf("Management cluster cleanup (%s): %s", progress.Reason, progress.Message))
	}
	return nil
}

func (s *stuckHostedClusterDeletionSyncer) executionApplyCRUD(ctx context.Context, key backendcontrollerutils.NamespaceDeletionKey) (cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire], *azcorearm.ResourceID, error) {
	cluster, err := s.managementCluster(key)
	if err != nil {
		return nil, nil, utils.TrackError(err)
	}
	client, err := s.kubeApplierDBClients.For(ctx, cluster)
	if err != nil {
		return nil, nil, utils.TrackError(err)
	}
	if client == nil {
		return nil, nil, utils.TrackError(fmt.Errorf("kube-applier client is unavailable for management cluster %q", key.StampIdentifier))
	}
	crud, err := client.ApplyDesiresForManagementCluster(key.StampIdentifier)
	return crud, cluster, utils.TrackError(err)
}

// A published ApplyDesire may already have authorized changes even while the
// backend is waiting for the first CR observation.
func (s *stuckHostedClusterDeletionSyncer) pauseCleanupForOwner(ctx context.Context, key backendcontrollerutils.NamespaceDeletionKey, request *fleetapi.NamespaceDeletion, ownershipMessage string) (bool, error) {
	crud, _, err := s.executionApplyCRUD(ctx, key)
	if err != nil {
		return false, utils.TrackError(err)
	}
	name := executionDesireName(key.Name)
	current, err := crud.Get(ctx, name)
	if cosmosstorageutils.IsNotFoundError(err) {
		return false, nil
	}
	if err != nil {
		return false, utils.TrackError(err)
	}
	if current.Spec.Type != kubeapplierapi.ApplyDesireTypeServerSideApply ||
		current.Spec.ServerSideApply == nil || current.Spec.ServerSideApply.KubeContent == nil {
		return false, utils.TrackError(fmt.Errorf("cleanup ApplyDesire %q has no server-side apply payload", name))
	}
	var cleanupRequest stuckclustercleanup.Request
	if err := json.Unmarshal(current.Spec.ServerSideApply.KubeContent.Raw, &cleanupRequest); err != nil {
		return false, utils.TrackError(fmt.Errorf("decode cleanup ApplyDesire %q: %w", name, err))
	}
	if cleanupRequest.Annotations[stuckclustercleanup.AuthorizationAnnotation] != stuckclustercleanup.PausedAuthorization {
		if cleanupRequest.Annotations == nil {
			cleanupRequest.Annotations = map[string]string{}
		}
		cleanupRequest.Annotations[stuckclustercleanup.AuthorizationAnnotation] = stuckclustercleanup.PausedAuthorization
		raw, err := json.Marshal(cleanupRequest)
		if err != nil {
			return false, utils.TrackError(err)
		}
		replacement := current.DeepCopy()
		replacement.Spec.ServerSideApply.KubeContent = &runtime.RawExtension{Raw: raw}
		if _, err := crud.Replace(ctx, replacement, &azcosmos.ItemOptions{IfMatchEtag: &current.CosmosETag}); err != nil {
			return false, utils.TrackError(err)
		}
	}

	message := fmt.Sprintf("Cleanup authorization paused after ownership reappeared. Cleanup request %q and its observations are retained for operator review. Earlier finalizer changes may already have taken effect. %s", cleanupRequest.Name, ownershipMessage)
	if previous := meta.FindStatusCondition(request.Status.Conditions, fleetapi.ConditionTypeNamespaceDeletionComplete); previous != nil && previous.Reason == reasonExecutionInProgress {
		message += " Last observed progress: " + previous.Message
	}
	setIncomplete(request, reasonExecutionPaused, message)
	return true, nil
}

func (s *stuckHostedClusterDeletionSyncer) ensureCleanupApplyDesire(ctx context.Context, key backendcontrollerutils.NamespaceDeletionKey, name string, target kubeapplierapi.ResourceReference, spec stuckclustercleanup.Spec) error {
	crud, cluster, err := s.executionApplyCRUD(ctx, key)
	if err != nil {
		return utils.TrackError(err)
	}
	current, err := crud.Get(ctx, name)
	if err != nil && !cosmosstorageutils.IsNotFoundError(err) {
		return utils.TrackError(err)
	}

	now := time.Now().UTC()
	desired := stuckclustercleanup.Request{
		TypeMeta: metav1.TypeMeta{APIVersion: stuckclustercleanup.Resource.GroupVersion().String(), Kind: stuckclustercleanup.Kind},
		ObjectMeta: metav1.ObjectMeta{Name: target.Name, Annotations: map[string]string{
			stuckclustercleanup.AuthorizationAnnotation: now.Add(stuckclustercleanup.AuthorizationLifetime).Format(time.RFC3339),
		}},
		Spec: spec,
	}
	if current != nil && current.Spec.Type == kubeapplierapi.ApplyDesireTypeServerSideApply &&
		current.Spec.ServerSideApply != nil && current.Spec.ServerSideApply.KubeContent != nil {
		var previous stuckclustercleanup.Request
		if err := json.Unmarshal(current.Spec.ServerSideApply.KubeContent.Raw, &previous); err != nil {
			return utils.TrackError(fmt.Errorf("decode existing cleanup ApplyDesire: %w", err))
		}
		if previous.Annotations[stuckclustercleanup.AuthorizationAnnotation] == stuckclustercleanup.PausedAuthorization {
			return utils.TrackError(errExecutionPaused)
		}
		expiresAt, parseErr := time.Parse(time.RFC3339, previous.Annotations[stuckclustercleanup.AuthorizationAnnotation])
		if current.Spec.TargetItem == target && previous.Name == target.Name && previous.Spec == spec && parseErr == nil &&
			expiresAt.After(now.Add(2*resyncPeriod)) && !expiresAt.After(now.Add(stuckclustercleanup.AuthorizationLifetime)) {
			return nil
		}
	}

	raw, err := json.Marshal(desired)
	if err != nil {
		return utils.TrackError(err)
	}
	// Send only the spec and metadata. The status subresource belongs to mgmt-agent.
	content := &runtime.RawExtension{Raw: raw}
	applySpec := kubeapplierapi.ApplyDesireSpec{
		ManagementCluster: cluster, Type: kubeapplierapi.ApplyDesireTypeServerSideApply, TargetItem: target,
		ServerSideApply: &kubeapplierapi.ServerSideApplyConfig{KubeContent: content},
	}
	if current == nil {
		id, err := azcorearm.ParseResourceID(kubeapplierapihelpers.ToManagementClusterScopedApplyDesireResourceIDString(key.StampIdentifier, name))
		if err != nil {
			return utils.TrackError(err)
		}
		_, err = crud.Create(ctx, &kubeapplierapi.ApplyDesire{
			CosmosMetadata: coreapi.CosmosMetadata{ResourceID: id, PartitionKey: strings.ToLower(cluster.String())},
			Spec:           applySpec, Tags: map[string]string{kubeapplierapi.TagControllerName: StuckHostedClusterDeletionControllerName},
		}, nil)
		if cosmosstorageutils.IsConflictError(err) {
			return nil
		}
		return utils.TrackError(err)
	}
	replacement := current.DeepCopy()
	replacement.Spec = applySpec
	_, err = crud.Replace(ctx, replacement, &azcosmos.ItemOptions{IfMatchEtag: &current.CosmosETag})
	if cosmosstorageutils.IsPreconditionFailedError(err) {
		return nil
	}
	return utils.TrackError(err)
}
