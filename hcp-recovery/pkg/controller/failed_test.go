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
	"errors"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clienttesting "k8s.io/client-go/testing"

	hcprecoveryv1alpha1 "github.com/Azure/ARO-HCP/hcp-recovery/pkg/apis/hcprecovery/v1alpha1"
)

func newFailedTest(t *testing.T, configure func(*recoveryTest)) *recoveryTest {
	t.Helper()
	return newRecoveryTest(t, func(f *recoveryTest) {
		f.recovery.Status.Phase = hcprecoveryv1alpha1.RestoreStateFailed
		completedAt := metav1.NewTime(testNow)
		f.recovery.Status.CompletedAt = &completedAt
		if configure != nil {
			configure(f)
		}
	})
}

// controlPlaneWorkerPod builds a worker pod in the control-plane namespace. Unlike the
// pods in the controller's own namespace these carry no owner reference, because the
// real builder cannot set one across namespaces — which is exactly why nothing
// garbage collects them, and why workerPodOwnedBy falls back to the recovery-name
// label for them. workerPod drops the owner reference for this namespace on its own.
func (f *recoveryTest) controlPlaneWorkerPod(name, app string, phase corev1.PodPhase) *corev1.Pod {
	return f.workerPod(name, app, f.recovery.Spec.ControlPlaneNamespace, phase, "")
}

// A permanent error stops the pipeline where it stood, so the step that would have
// deleted the current stage's worker pods never runs. Every one of them has to be
// reaped from the terminal phase instead, one per pass like the pipeline's own cleanup
// steps, and the controller's own namespace goes first because the transfer pod drives
// the holder pods over exec.
func TestReapWorkerPodsAfterFailureDeletesEveryWorkerPodOnePerPass(t *testing.T) {
	for _, test := range []struct {
		name string
		// pods is what the recovery left behind, and order is the order the step must
		// reap them in.
		pods  func(f *recoveryTest) []*corev1.Pod
		order func(f *recoveryTest) []string
	}{
		{
			// What the pers cluster actually leaked: the transfer pod exhausted its
			// internal retries copying the snapshot into etcd-holder-1 and exited
			// non-zero, failing the recovery while all three holders were still running.
			name: "failed during snapshot distribution",
			pods: func(f *recoveryTest) []*corev1.Pod {
				pods := []*corev1.Pod{f.workerPod(snapshotTransferPodName(f.recovery), snapshotTransferApp,
					f.recovery.Namespace, corev1.PodFailed, "copied snapshot checksum does not match canonical")}
				for i := int32(0); i < testEtcdReplicas; i++ {
					pods = append(pods, f.controlPlaneWorkerPod(etcdHolderPodName(i), etcdHolderApp, corev1.PodRunning))
				}
				return pods
			},
			order: func(f *recoveryTest) []string {
				return []string{snapshotTransferPodName(f.recovery),
					etcdHolderPodName(0), etcdHolderPodName(1), etcdHolderPodName(2)}
			},
		},
		{
			// By the member restore the holders are gone, but the restore pods are not,
			// and they hold the same ReadWriteOnce PVCs.
			name: "failed during member restore",
			pods: func(f *recoveryTest) []*corev1.Pod {
				pods := make([]*corev1.Pod, 0, testEtcdReplicas)
				for i := int32(0); i < testEtcdReplicas; i++ {
					pods = append(pods, f.controlPlaneWorkerPod(etcdRestorePodName(i), etcdRestoreApp, corev1.PodFailed))
				}
				return pods
			},
			order: func(f *recoveryTest) []string {
				return []string{etcdRestorePodName(0), etcdRestorePodName(1), etcdRestorePodName(2)}
			},
		},
		{
			// A health-check failure happens after etcd is back up, so only the pod in
			// the controller's namespace is left.
			name: "failed during the etcd health check",
			pods: func(f *recoveryTest) []*corev1.Pod {
				return []*corev1.Pod{f.workerPod(etcdHealthCheckPodName(f.recovery), etcdHealthCheckApp,
					f.recovery.Namespace, corev1.PodFailed, "deadline exceeded")}
			},
			order: func(f *recoveryTest) []string { return []string{etcdHealthCheckPodName(f.recovery)} },
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFailedTest(t, nil)
			pods := test.pods(f)
			byName := make(map[string]*corev1.Pod, len(pods))
			for _, pod := range pods {
				pod.UID = types.UID("uid-of-" + pod.Name)
				byName[pod.Name] = pod
			}
			f.addPods(pods...)

			for _, name := range test.order(f) {
				f.kubeClient.ClearActions()
				result, err := f.runStep(f.reapWorkerPodsAfterFailure, f.recovery)
				if result.outcome != stepStop || err != nil {
					t.Fatalf("expected %s to be reaped, got outcome=%v err=%v", name, result.outcome, err)
				}
				// Reaping runs while a replacement recovery may already be creating its
				// own pods, so a stale cache read must not delete one of those.
				if uid, ok := f.deletedPodPreconditionUIDs()[name]; !ok || uid != byName[name].UID {
					t.Fatalf("expected the delete of %s to be conditioned on UID %q, got %v",
						name, byName[name].UID, f.deletedPodPreconditionUIDs())
				}
				if deleted := f.deletedPodNames(); !slices.Equal(deleted, []string{name}) {
					t.Fatalf("expected only %s to be deleted this pass, got %v", name, deleted)
				}
				if len(f.updates) != 0 {
					t.Fatalf("deleting a pod is the action for the pass, no status write expected: %v", f.updates)
				}
				// The real delete event is what brings the controller back.
				if err := f.informers["Pod"].GetStore().Delete(byName[name]); err != nil {
					t.Fatal(err)
				}
			}

			f.kubeClient.ClearActions()
			update := f.requireStepStatusUpdate(f.runStep(f.reapWorkerPodsAfterFailure, f.recovery))
			if deleted := f.deletedPodNames(); len(deleted) != 0 {
				t.Fatalf("nothing is left to delete, got %v", deleted)
			}
			condition := meta.FindStatusCondition(update.Status.Conditions, hcprecoveryv1alpha1.ConditionWorkerPodsCleanedUp)
			if condition == nil || condition.Status != metav1.ConditionTrue || condition.Reason != WorkerPodsReapedReason {
				t.Fatalf("unexpected cleanup condition: %#v", condition)
			}
			// Failed is terminal. Reaping the pods reports what it did; it must not look
			// like the recovery made progress.
			if update.Status.Phase != hcprecoveryv1alpha1.RestoreStateFailed {
				t.Fatalf("cleanup must leave the recovery in Failed, got %q", update.Status.Phase)
			}
			if update.Status.CompletedAt == nil || !update.Status.CompletedAt.Time.Equal(testNow) {
				t.Fatalf("cleanup must not move completedAt: %#v", update.Status.CompletedAt)
			}
		})
	}
}

// A terminal recovery is still enqueued by every pod, PVC and HostedControlPlane event
// in its control-plane namespace, for as long as the object exists. The recorded
// condition is what keeps those wake-ups from re-running the live API confirmation
// inside deleteWorkerPods forever.
func TestReapWorkerPodsAfterFailureStopsOnceRecorded(t *testing.T) {
	f := newFailedTest(t, func(f *recoveryTest) {
		f.recovery.Status.Conditions = append(f.recovery.Status.Conditions, metav1.Condition{
			Type: hcprecoveryv1alpha1.ConditionWorkerPodsCleanedUp, Status: metav1.ConditionTrue,
			Reason: WorkerPodsReapedReason, Message: "no worker pod remains",
			ObservedGeneration: 1, LastTransitionTime: metav1.NewTime(testNow),
		})
	})

	result, err := f.runStep(f.reapWorkerPodsAfterFailure, f.recovery)
	if result.outcome != stepContinue || err != nil {
		t.Fatalf("recorded cleanup must fall through, got outcome=%v err=%v", result.outcome, err)
	}
	if actions := f.kubeClient.Actions(); len(actions) != 0 {
		t.Fatalf("recorded cleanup must not reach the API server again, got %v", actions)
	}
	if len(f.client.Actions()) != 0 {
		t.Fatalf("recorded cleanup must not rewrite status, got %v", f.client.Actions())
	}
}

// Worker pods are selected by recovery name, so a second recovery running in the same
// control-plane namespace does not lose its pods to this one's cleanup.
func TestReapWorkerPodsAfterFailureLeavesOtherRecoveriesAlone(t *testing.T) {
	f := newFailedTest(t, nil)
	mine := f.controlPlaneWorkerPod(etcdHolderPodName(0), etcdHolderApp, corev1.PodRunning)
	theirs := f.controlPlaneWorkerPod(etcdHolderPodName(1), etcdHolderApp, corev1.PodRunning)
	theirs.Labels[recoveryNameLabel] = "another-recovery"
	f.addPods(mine, theirs)

	result, err := f.runStep(f.reapWorkerPodsAfterFailure, f.recovery)
	if result.outcome != stepStop || err != nil {
		t.Fatalf("expected this recovery's holder pod to be reaped, got outcome=%v err=%v", result.outcome, err)
	}
	if deleted := f.deletedPodNames(); !slices.Equal(deleted, []string{mine.Name}) {
		t.Fatalf("a concurrent recovery's holder pod must survive, got %v", deleted)
	}
}

// A pod that is already terminating needs no second delete, and its deletion event is
// what brings the controller back, so this waits rather than retrying.
func TestReapWorkerPodsAfterFailureWaitsOutTerminatingPods(t *testing.T) {
	f := newFailedTest(t, nil)
	pod := f.workerPod(snapshotTransferPodName(f.recovery), snapshotTransferApp,
		f.recovery.Namespace, corev1.PodFailed, "checksum mismatch")
	deleting := metav1.NewTime(testNow)
	pod.DeletionTimestamp = &deleting
	pod.Finalizers = []string{"hcprecovery.aro-hcp.azure.com/test-hold"}
	f.addPods(pod)

	update := f.requireStepStatusUpdate(f.runStep(f.reapWorkerPodsAfterFailure, f.recovery))
	if deleted := f.deletedPodNames(); len(deleted) != 0 {
		t.Fatalf("a pod already terminating must not be deleted again, got %v", deleted)
	}
	condition := meta.FindStatusCondition(update.Status.Conditions, hcprecoveryv1alpha1.ConditionWorkerPodsCleanedUp)
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != WorkerPodsTerminatingReason {
		t.Fatalf("unexpected cleanup condition: %#v", condition)
	}
}

// Cleanup is the last thing the recovery owes, so a delete the API server rejects must
// come back rather than leaving the pod behind silently.
func TestReapWorkerPodsAfterFailureRetriesDeleteFailures(t *testing.T) {
	f := newFailedTest(t, nil)
	f.addPods(f.workerPod(snapshotTransferPodName(f.recovery), snapshotTransferApp,
		f.recovery.Namespace, corev1.PodFailed, "checksum mismatch"))
	deleteErr := apierrors.NewInternalError(errors.New("etcdserver: request timed out"))
	f.kubeClient.PrependReactor("delete", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, deleteErr
	})

	f.assertStepFailureContract(f.reapWorkerPodsAfterFailure, stepFailureExpectation{
		conditionType: hcprecoveryv1alpha1.ConditionWorkerPodsCleanedUp,
		reason:        WorkerPodReapFailedReason,
		messageParts:  []string{"failed to delete worker pod", "request timed out"},
		retryError:    func(err error) bool { return errors.Is(err, deleteErr) },
	})
}

// The Failed phase has to actually run the cleanup: before this it returned immediately
// and the pods stayed for the lifetime of the HCPRecovery.
func TestReconcileFailedPhaseReapsWorkerPods(t *testing.T) {
	f := newFailedTest(t, nil)
	pod := f.workerPod(snapshotTransferPodName(f.recovery), snapshotTransferApp,
		f.recovery.Namespace, corev1.PodFailed, "checksum mismatch")
	f.addPods(pod)

	if err := f.syncHandler(f.ctx, f.recovery.Namespace+"/"+f.recovery.Name); err != nil {
		t.Fatal(err)
	}
	if deleted := f.deletedPodNames(); !slices.Equal(deleted, []string{pod.Name}) {
		t.Fatalf("expected the leaked transfer pod to be reaped, got %v", deleted)
	}
}
