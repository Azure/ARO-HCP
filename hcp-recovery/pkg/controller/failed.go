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

	"k8s.io/apimachinery/pkg/api/meta"

	hcprecoveryv1alpha1 "github.com/Azure/ARO-HCP/hcp-recovery/pkg/apis/hcprecovery/v1alpha1"
)

const (
	WorkerPodsReapedReason                = "WorkerPodsReaped"
	WorkerPodsTerminatingReason           = "WorkerPodsTerminating"
	WorkerPodReapFailedReason             = "WorkerPodReapFailed"
	WorkerPodReapInvalidPodSelectorReason = "WorkerPodReapInvalidPodSelector"
)

// workerPodReapTarget is one namespace and the worker pod kinds that live in it.
type workerPodReapTarget struct {
	namespace string
	apps      []string
}

// workerPodReapTargets lists every place a recovery leaves a worker pod, in the order
// they are reaped. The controller's own namespace goes first because the transfer pod
// drives the holder pods over exec: reaping the caller before its targets keeps a
// transfer that is somehow still running from losing the pods out from under it.
func workerPodReapTargets(recovery *hcprecoveryv1alpha1.HCPRecovery) []workerPodReapTarget {
	return []workerPodReapTarget{
		{recovery.Namespace, []string{snapshotTransferApp, etcdHealthCheckApp}},
		{recovery.Spec.ControlPlaneNamespace, []string{etcdHolderApp, etcdRestoreApp}},
	}
}

// reapWorkerPodsAfterFailure deletes every worker pod this recovery created once it has
// reached the terminal Failed phase.
//
// On the happy path each worker pod is deleted by the step that owns it, so a Completed
// recovery leaves nothing behind. A permanent error stops the pipeline where it stood,
// which means the pod the failing step was waiting on — and every earlier pod of that
// phase — is never reached by its cleanup step. Nothing else removes them: only the
// pods in the controller's own namespace carry an owner reference, so the cross-namespace
// etcd-holder-N and etcd-restore-N pods outlive even deletion of the HCPRecovery, and
// each of them holds a ReadWriteOnce etcd PVC that the StatefulSet cannot remount while
// they exist.
//
// Deleting them loses no evidence. Every worker pod's logs are shipped to Kusto and
// stay reachable through the hcpRecoveryLogs must-gather query after the pod is gone,
// and the failing pod's own termination message is already recorded in the condition
// that failed the recovery.
//
// Like the pipeline's other cleanup steps this deletes at most one pod per pass and
// relies on the resulting delete event to come back for the next one. The
// WorkerPodsCleanedUp condition is the stopping point: a terminal recovery is still
// enqueued by every pod event in its control-plane namespace, so without it the live
// API confirmation inside deleteWorkerPods would run for the lifetime of the object.
func (c *RecoveryController) reapWorkerPodsAfterFailure(ctx context.Context, recovery *hcprecoveryv1alpha1.HCPRecovery) (stepResult, error) {
	if meta.IsStatusConditionTrue(recovery.Status.Conditions, hcprecoveryv1alpha1.ConditionWorkerPodsCleanedUp) {
		return proceed(), nil
	}

	for _, target := range workerPodReapTargets(recovery) {
		selector, err := workerPodSelector(recovery, target.apps...)
		if err != nil {
			// permanentError has nothing left to do here — the phase is already Failed —
			// and a selector built from constants and the recovery's own name will not
			// become valid on a retry. Record why cleanup cannot run and stop.
			statusUpdate, needsUpdate := NewStatus(recovery.Status).
				WithConditions(WorkerPodsNotCleanedUpCondition(WorkerPodReapInvalidPodSelectorReason,
					err.Error(), recovery.Generation, c.TimeNow())).
				AsApplyConfiguration(recovery)
			return waiting(statusUpdate, needsUpdate), nil
		}

		acted, remaining, err := c.deleteWorkerPods(ctx, target.namespace, selector)
		if err != nil {
			return c.retryableError(recovery, WorkerPodsNotCleanedUpCondition(
				WorkerPodReapFailedReason, err.Error(), recovery.Generation, c.TimeNow()), err), nil
		}
		if acted {
			return yield(), nil
		}
		if remaining {
			// Everything that matches is already terminating; its delete event brings us
			// back, so this needs no rate-limited retry of its own.
			statusUpdate, needsUpdate := NewStatus(recovery.Status).
				WithConditions(WorkerPodsNotCleanedUpCondition(WorkerPodsTerminatingReason,
					fmt.Sprintf("Waiting for this recovery's worker pods in namespace %q to finish terminating", target.namespace),
					recovery.Generation, c.TimeNow())).
				AsApplyConfiguration(recovery)
			return waiting(statusUpdate, needsUpdate), nil
		}
	}

	statusUpdate, needsUpdate := NewStatus(recovery.Status).
		WithConditions(WorkerPodsCleanedUpCondition(
			fmt.Sprintf("No worker pod created by this recovery remains in namespace %q or %q",
				recovery.Namespace, recovery.Spec.ControlPlaneNamespace),
			recovery.Generation, c.TimeNow())).
		AsApplyConfiguration(recovery)
	return satisfied(statusUpdate, needsUpdate), nil
}
