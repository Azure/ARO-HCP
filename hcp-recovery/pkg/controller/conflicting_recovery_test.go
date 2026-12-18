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
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	hcprecoveryv1alpha1 "github.com/Azure/ARO-HCP/hcp-recovery/pkg/apis/hcprecovery/v1alpha1"
)

// sibling adds another HCPRecovery targeting the same control plane to the informer
// cache, which is what the namespace index is built from.
func (f *recoveryTest) sibling(name string, phase hcprecoveryv1alpha1.RestoreState, cleanedUp bool) *hcprecoveryv1alpha1.HCPRecovery {
	f.t.Helper()
	other := &hcprecoveryv1alpha1.HCPRecovery{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: f.recovery.Namespace, UID: metav1.ObjectMeta{}.UID},
		Spec:       *f.recovery.Spec.DeepCopy(),
		Status:     hcprecoveryv1alpha1.HCPRecoveryStatus{Phase: phase},
	}
	if cleanedUp {
		other.Status.Conditions = []metav1.Condition{{
			Type: hcprecoveryv1alpha1.ConditionWorkerPodsCleanedUp, Status: metav1.ConditionTrue,
			Reason: WorkerPodsReapedReason, LastTransitionTime: metav1.NewTime(testNow),
		}}
	}
	if err := f.informers["HCPRecovery"].GetStore().Add(other); err != nil {
		f.t.Fatal(err)
	}
	return other
}

// foreignHolder is a holder pod left behind by some other recovery, which is what keeps
// holding the ReadWriteOnce etcd PVC this recovery needs deleted.
func (f *recoveryTest) foreignHolder(index int32, owner string, phase corev1.PodPhase) *corev1.Pod {
	pod := f.workerPod(etcdHolderPodName(index), etcdHolderApp,
		f.recovery.Spec.ControlPlaneNamespace, phase, "")
	if owner == "" {
		delete(pod.Labels, recoveryNameLabel)
	} else {
		pod.Labels[recoveryNameLabel] = owner
	}
	pod.UID = types.UID("uid-of-" + pod.Name)
	return pod
}

// The admin API rejects a second recovery only while the first is in flight, and its
// notion of in flight ends when this controller reports phase Failed — before the
// Failed phase has reaped the pods it left running. Those pods hold the etcd PVCs this
// recovery must delete, so starting inside that window parks it at ScaledDownValidated
// with no indication of the cause.
func TestValidateNoConflictingRecovery(t *testing.T) {
	for _, test := range []struct {
		name string
		// setup seeds siblings and leftover pods.
		setup func(*recoveryTest)
		// wantClear means the control plane is free and the pipeline may proceed.
		wantClear  bool
		wantReason string
		// wantDeleted is the pod the step must reap, if any.
		wantDeleted string
		// wantNamed appears in the condition message.
		wantNamed string
	}{
		{
			name:      "nothing else is using the control plane",
			setup:     func(f *recoveryTest) {},
			wantClear: true,
		},
		{
			name:      "this recovery's own pods are not a conflict",
			setup:     func(f *recoveryTest) { f.addPods(f.holderPods(corev1.PodRunning)...) },
			wantClear: true,
		},
		{
			name: "a sibling is still running",
			setup: func(f *recoveryTest) {
				f.sibling("earlier-recovery", hcprecoveryv1alpha1.RestoreStateRestoring, false)
			},
			wantReason: ConflictingRecoveryActiveReason,
			wantNamed:  "earlier-recovery",
		},
		{
			name: "a sibling has not started yet",
			setup: func(f *recoveryTest) {
				f.sibling("earlier-recovery", "", false)
			},
			wantReason: ConflictingRecoveryActiveReason,
			wantNamed:  "earlier-recovery",
		},
		{
			name: "a failed sibling has not finished reaping",
			setup: func(f *recoveryTest) {
				f.sibling("earlier-recovery", hcprecoveryv1alpha1.RestoreStateFailed, false)
				// Its pods are present, but they are its to delete, not ours.
				f.addPods(f.foreignHolder(0, "earlier-recovery", corev1.PodRunning))
			},
			wantReason: ConflictingRecoveryCleaningUpReason,
			wantNamed:  "earlier-recovery",
		},
		{
			name: "a failed sibling recorded cleanup but left a straggler",
			setup: func(f *recoveryTest) {
				f.sibling("earlier-recovery", hcprecoveryv1alpha1.RestoreStateFailed, true)
				f.addPods(f.foreignHolder(0, "earlier-recovery", corev1.PodRunning))
			},
			wantReason:  ConflictingWorkerPodsPresentReason,
			wantDeleted: etcdHolderPodName(0),
			wantNamed:   "earlier-recovery",
		},
		{
			name: "a completed sibling left a pod that nothing reaps",
			setup: func(f *recoveryTest) {
				// The reap only runs in the Failed phase, so a Completed recovery will
				// never come back for this.
				f.sibling("earlier-recovery", hcprecoveryv1alpha1.RestoreStateCompleted, false)
				f.addPods(f.foreignHolder(1, "earlier-recovery", corev1.PodRunning))
			},
			wantReason:  ConflictingWorkerPodsPresentReason,
			wantDeleted: etcdHolderPodName(1),
			wantNamed:   "earlier-recovery",
		},
		{
			name: "the owning recovery is gone entirely",
			setup: func(f *recoveryTest) {
				// No HCPRecovery to find: these pods carry no owner reference, so
				// deleting the recovery left them with nothing to clean them up.
				f.addPods(f.foreignHolder(2, "deleted-recovery", corev1.PodRunning))
			},
			wantReason:  ConflictingWorkerPodsPresentReason,
			wantDeleted: etcdHolderPodName(2),
			wantNamed:   "deleted-recovery",
		},
		{
			name: "an orphan pod carries no recovery label",
			setup: func(f *recoveryTest) {
				f.addPods(f.foreignHolder(0, "", corev1.PodRunning))
			},
			wantReason:  ConflictingWorkerPodsPresentReason,
			wantDeleted: etcdHolderPodName(0),
		},
		{
			name: "an orphan pod is already terminating",
			setup: func(f *recoveryTest) {
				pod := f.foreignHolder(0, "deleted-recovery", corev1.PodRunning)
				pod.DeletionTimestamp = &metav1.Time{Time: testNow}
				f.addPods(pod)
			},
			// Still blocks: the volume is not free until the pod is actually gone.
			wantReason: ConflictingWorkerPodsPresentReason,
			wantNamed:  "deleted-recovery",
		},
		{
			name: "a recovery for a different control plane is not a conflict",
			setup: func(f *recoveryTest) {
				other := f.sibling("unrelated-recovery", hcprecoveryv1alpha1.RestoreStateRestoring, false)
				other.Spec.ControlPlaneNamespace = "some-other-control-plane"
			},
			wantClear: true,
		},
		{
			name: "an index hit on the hosted-cluster namespace is not a conflict",
			setup: func(f *recoveryTest) {
				// The index emits both namespaces, so a recovery whose hosted-cluster
				// namespace happens to equal our control-plane namespace comes back
				// from ByIndex without targeting our control plane at all.
				other := f.sibling("unrelated-recovery", hcprecoveryv1alpha1.RestoreStateRestoring, false)
				other.Spec.HostedClusterNamespace = f.recovery.Spec.ControlPlaneNamespace
				other.Spec.ControlPlaneNamespace = "some-other-control-plane"
			},
			wantClear: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newRecoveryTest(t, nil)
			test.setup(f)

			result, err := f.runStep(f.validateNoConflictingRecovery, f.recovery)
			if err != nil {
				t.Fatal(err)
			}
			update := f.requireStepStatusUpdate(result, err)
			condition := meta.FindStatusCondition(update.Status.Conditions, hcprecoveryv1alpha1.ConditionNoConflictingRecovery)
			if condition == nil {
				t.Fatalf("the step must always record whether the control plane is free, got %#v", update.Status.Conditions)
			}
			deleted := f.deletedPodPreconditionUIDs()

			if test.wantClear {
				if condition.Status != metav1.ConditionTrue || len(deleted) != 0 {
					t.Fatalf("expected a clear control plane, got condition=%#v deletions=%v", condition, deleted)
				}
				return
			}

			if condition.Status != metav1.ConditionFalse || condition.Reason != test.wantReason {
				t.Fatalf("unexpected condition: %#v", condition)
			}
			if test.wantNamed != "" && !strings.Contains(condition.Message, test.wantNamed) {
				t.Fatalf("the condition must name %q so an operator knows what to chase, got %q",
					test.wantNamed, condition.Message)
			}
			if test.wantDeleted == "" {
				if len(deleted) != 0 {
					t.Fatalf("a pod a live recovery still owns must never be deleted, got %v", deleted)
				}
				return
			}
			if uid, ok := deleted[test.wantDeleted]; len(deleted) != 1 || !ok ||
				uid != types.UID("uid-of-"+test.wantDeleted) {
				t.Fatalf("expected exactly one UID-conditioned delete of %s, got %v", test.wantDeleted, deleted)
			}
		})
	}
}

// The gate must not fire again once it has cleared, or every later Preparing pass would
// rewrite the same condition.
func TestValidateNoConflictingRecoveryFallsThroughOnceRecorded(t *testing.T) {
	f := newRecoveryTest(t, nil)

	result, err := f.runStep(f.validateNoConflictingRecovery, f.recovery)
	cleared := f.requireStepStatusUpdate(result, err)

	settled := f.recovery.DeepCopy()
	settled.Status = cleared.Status
	f.client.ClearActions()
	f.kubeClient.ClearActions()

	if result, err := f.runStep(f.validateNoConflictingRecovery, settled); result.outcome != stepContinue ||
		err != nil || len(f.client.Actions()) != 0 {
		t.Fatalf("a cleared gate must fall through silently, got outcome=%v err=%v actions=%v",
			result.outcome, err, f.client.Actions())
	}
}

// The gate blocks before anything destructive: the pause, the scale-downs and the PVC
// deletion all come after it, so a predecessor's pods cannot be stranded mid-teardown.
func TestConflictingRecoveryBlocksBeforeAnythingDestructive(t *testing.T) {
	f := newRecoveryTest(t, func(f *recoveryTest) {
		f.recovery.Status.Phase = hcprecoveryv1alpha1.RestoreStatePreparing
	})
	f.sibling("earlier-recovery", hcprecoveryv1alpha1.RestoreStateFailed, false)
	f.addPods(f.foreignHolder(0, "earlier-recovery", corev1.PodRunning))

	// Several passes, so the pipeline gets past input validation and would reach the
	// pause if the gate did not hold it.
	recovery := f.recovery.DeepCopy()
	for range 5 {
		if err := f.reconcile(f.ctx, recovery); err != nil {
			t.Fatal(err)
		}
		if len(f.updates) > 0 {
			recovery.Status = f.updates[len(f.updates)-1].Status
		}
	}

	// Nothing may have been paused, scaled or deleted.
	for _, action := range f.kubeClient.Actions() {
		if verb := action.GetVerb(); verb != "get" && verb != "list" && verb != "watch" {
			t.Fatalf("the blocked recovery touched the cluster: %s %s", verb, action.GetResource().Resource)
		}
	}
	for _, action := range f.hcClient.Actions() {
		if verb := action.GetVerb(); verb != "get" && verb != "list" && verb != "watch" {
			t.Fatalf("the blocked recovery touched the HostedCluster: %s", verb)
		}
	}
	if recovery.Status.Phase != hcprecoveryv1alpha1.RestoreStatePreparing {
		t.Fatalf("the blocked recovery must not leave Preparing, got %q", recovery.Status.Phase)
	}
	condition := meta.FindStatusCondition(recovery.Status.Conditions, hcprecoveryv1alpha1.ConditionNoConflictingRecovery)
	if condition == nil || condition.Status != metav1.ConditionFalse ||
		condition.Reason != ConflictingRecoveryCleaningUpReason {
		t.Fatalf("unexpected condition: %#v", condition)
	}
	if paused := meta.FindStatusCondition(recovery.Status.Conditions, hcprecoveryv1alpha1.ConditionHostedClusterPaused); paused != nil {
		t.Fatalf("the pause step must not have run: %#v", paused)
	}
}
