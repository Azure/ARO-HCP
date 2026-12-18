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

package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/klog/v2"

	hcprecoveryv1alpha1 "github.com/Azure/ARO-HCP/hcp-recovery/pkg/apis/hcprecovery/v1alpha1"
)

const (
	NoConflictingRecoveryReason           = "NoConflictingRecovery"
	ConflictingRecoveryActiveReason       = "ConflictingRecoveryActive"
	ConflictingRecoveryCleaningUpReason   = "ConflictingRecoveryCleaningUp"
	ConflictingWorkerPodsPresentReason    = "ConflictingWorkerPodsPresent"
	ConflictingRecoveryLookupFailedReason = "ConflictingRecoveryLookupFailed"
	ConflictingWorkerPodReapFailedReason  = "ConflictingWorkerPodReapFailed"
)

// validateNoConflictingRecovery keeps a recovery from starting on a control plane that
// an earlier recovery has not finished with.
//
// The admin API already rejects a second recovery while one is in flight, but it gates
// on the Cosmos recovery state, and that goes terminal the moment this controller
// reports phase Failed — which is before the Failed phase reaps the worker pods the
// stopped pipeline left running. Those pods hold the ReadWriteOnce etcd PVCs that this
// recovery is about to delete, so starting inside that window means deleteEtcdPVCs
// blocks on the pvc-protection finalizer and the recovery parks at ScaledDownValidated
// with no indication of what is holding it. The admin API also cannot see this: it runs
// on the service cluster against Cosmos, with no view of pods or volumes here.
//
// This runs after validateRecoveryInputs, so an unusable backup still fails fast, and
// before pauseHostedCluster, so nothing destructive happens behind the gate.
func (c *RecoveryController) validateNoConflictingRecovery(ctx context.Context, recovery *hcprecoveryv1alpha1.HCPRecovery) (stepResult, error) {
	siblings, err := c.recoveriesForControlPlane(recovery)
	if err != nil {
		return c.retryableError(recovery, ConflictingRecoveryCondition(
			ConflictingRecoveryLookupFailedReason, err.Error(), recovery.Generation, c.TimeNow()), err), nil
	}

	// An earlier recovery that is still running, or still reaping what it left, owns
	// this control plane until it is done. Report the furthest-along blocker first so
	// the message does not flap between siblings.
	for _, sibling := range siblings {
		reason, blocked := blockingSiblingReason(sibling)
		if !blocked {
			continue
		}
		message := fmt.Sprintf("Recovery %q is in phase %q and has not finished with control plane %q",
			sibling.Name, siblingPhase(sibling), recovery.Spec.ControlPlaneNamespace)
		statusUpdate, needsUpdate := NewStatus(recovery.Status).
			WithConditions(ConflictingRecoveryCondition(reason, message, recovery.Generation, c.TimeNow())).
			AsApplyConfiguration(recovery)
		return waiting(statusUpdate, needsUpdate), nil
	}

	// No sibling is working, so anything still labelled for another recovery is a leak
	// that nothing will ever remove: the reap only runs in the Failed phase, and these
	// pods are cross-namespace, so they carry no owner reference and outlive deletion of
	// the recovery that made them.
	stale, err := c.foreignWorkerPods(recovery, siblings)
	if err != nil {
		return c.retryableError(recovery, ConflictingRecoveryCondition(
			ConflictingRecoveryLookupFailedReason, err.Error(), recovery.Generation, c.TimeNow()), err), nil
	}
	if len(stale) > 0 {
		pod := stale[0]
		klog.FromContext(ctx).Info("Reaping a worker pod left by a recovery that will not clean it up",
			"pod", pod.Namespace+"/"+pod.Name, "recoveryName", pod.Labels[recoveryNameLabel])
		if pod.DeletionTimestamp == nil {
			if err := c.deleteStaleWorkerPod(ctx, pod); err != nil {
				return c.retryableError(recovery, ConflictingRecoveryCondition(
					ConflictingWorkerPodReapFailedReason, err.Error(), recovery.Generation, c.TimeNow()), err), nil
			}
		}
		// Pod events in the control-plane namespace enqueue every recovery indexed
		// against it, so the delete brings us back without a rate-limited retry.
		message := fmt.Sprintf("Worker pods left by an earlier recovery still hold the etcd volumes in namespace %q: %s",
			recovery.Spec.ControlPlaneNamespace, foreignPodSummary(stale))
		statusUpdate, needsUpdate := NewStatus(recovery.Status).
			WithConditions(ConflictingRecoveryCondition(
				ConflictingWorkerPodsPresentReason, message, recovery.Generation, c.TimeNow())).
			AsApplyConfiguration(recovery)
		return waiting(statusUpdate, needsUpdate), nil
	}

	statusUpdate, needsUpdate := NewStatus(recovery.Status).
		WithConditions(NoConflictingRecoveryCondition(recovery.Generation, c.TimeNow())).
		AsApplyConfiguration(recovery)
	return satisfied(statusUpdate, needsUpdate), nil
}

// recoveriesForControlPlane returns every other recovery targeting this recovery's
// control-plane namespace, sorted by name so repeated passes report the same blocker.
func (c *RecoveryController) recoveriesForControlPlane(
	recovery *hcprecoveryv1alpha1.HCPRecovery,
) ([]*hcprecoveryv1alpha1.HCPRecovery, error) {
	objects, err := c.hcpRecoveryIndexer.ByIndex(namespaceIndex, recovery.Spec.ControlPlaneNamespace)
	if err != nil {
		return nil, fmt.Errorf("failed to list recoveries for control plane namespace %q: %w",
			recovery.Spec.ControlPlaneNamespace, err)
	}
	siblings := make([]*hcprecoveryv1alpha1.HCPRecovery, 0, len(objects))
	for _, object := range objects {
		sibling, ok := object.(*hcprecoveryv1alpha1.HCPRecovery)
		if !ok {
			return nil, fmt.Errorf("expected *hcprecoveryv1alpha1.HCPRecovery from the namespace index, got %T", object)
		}
		// The index emits both the control-plane and the hosted-cluster namespace, so a
		// hit does not by itself mean this recovery's control plane.
		if sibling.Spec.ControlPlaneNamespace != recovery.Spec.ControlPlaneNamespace {
			continue
		}
		if sibling.Namespace == recovery.Namespace && sibling.Name == recovery.Name {
			continue
		}
		siblings = append(siblings, sibling)
	}
	slices.SortFunc(siblings, func(a, b *hcprecoveryv1alpha1.HCPRecovery) int {
		return strings.Compare(a.Name, b.Name)
	})
	return siblings, nil
}

// blockingSiblingReason reports whether a sibling recovery still owns the control plane.
// A recovery that is running may act on these objects at any moment, and one that is
// still reaping owns the pods it is deleting — neither is ours to interfere with.
func blockingSiblingReason(sibling *hcprecoveryv1alpha1.HCPRecovery) (string, bool) {
	switch sibling.Status.Phase {
	case hcprecoveryv1alpha1.RestoreStateCompleted:
		return "", false
	case hcprecoveryv1alpha1.RestoreStateFailed:
		// The Failed phase reaps the worker pods it left behind; until it records that,
		// it is still working.
		if meta.IsStatusConditionTrue(sibling.Status.Conditions, hcprecoveryv1alpha1.ConditionWorkerPodsCleanedUp) {
			return "", false
		}
		return ConflictingRecoveryCleaningUpReason, true
	default:
		// "" (not yet started), Preparing, Restoring, Resuming.
		return ConflictingRecoveryActiveReason, true
	}
}

func siblingPhase(sibling *hcprecoveryv1alpha1.HCPRecovery) hcprecoveryv1alpha1.RestoreState {
	if sibling.Status.Phase == "" {
		return "Pending"
	}
	return sibling.Status.Phase
}

// foreignWorkerPods returns the worker pods in the control-plane namespace that belong
// to some other recovery, sorted by name. Callers reach it only once no sibling is
// working, so everything it returns is a leak: either its recovery is gone, or that
// recovery has already declared itself finished.
func (c *RecoveryController) foreignWorkerPods(
	recovery *hcprecoveryv1alpha1.HCPRecovery,
	siblings []*hcprecoveryv1alpha1.HCPRecovery,
) ([]*corev1.Pod, error) {
	app, err := labels.NewRequirement("app", selection.In, []string{etcdHolderApp, etcdRestoreApp})
	if err != nil {
		return nil, fmt.Errorf("failed to build worker pod app selector: %w", err)
	}
	notMine, err := labels.NewRequirement(recoveryNameLabel, selection.NotEquals, []string{recovery.Name})
	if err != nil {
		return nil, fmt.Errorf("failed to build worker pod owner selector: %w", err)
	}
	selector := labels.NewSelector().Add(*app, *notMine)

	pods, err := c.podLister.Pods(recovery.Spec.ControlPlaneNamespace).List(selector)
	if err != nil {
		return nil, fmt.Errorf("failed to list worker pods from cache in namespace %q: %w",
			recovery.Spec.ControlPlaneNamespace, err)
	}
	slices.SortFunc(pods, func(a, b *corev1.Pod) int { return strings.Compare(a.Name, b.Name) })
	return pods, nil
}

func foreignPodSummary(pods []*corev1.Pod) string {
	details := make([]string, 0, len(pods))
	for _, pod := range pods {
		owner := pod.Labels[recoveryNameLabel]
		if owner == "" {
			owner = "<unlabelled>"
		}
		details = append(details, fmt.Sprintf("%s (recovery %q, phase=%q, terminating=%t)",
			pod.Name, owner, pod.Status.Phase, pod.DeletionTimestamp != nil))
	}
	return strings.Join(details, ", ")
}
