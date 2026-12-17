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

package orphanednamespacecleanup

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	clocktesting "k8s.io/utils/clock/testing"

	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
)

const (
	controlPlaneNamespace = "test-control-plane"
	otherFinalizer        = "example.com/keep"
)

var testNow = time.Date(2026, time.December, 17, 0, 0, 0, 0, time.UTC)

func TestEnqueueNamespaceKeys(t *testing.T) {
	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
	defer queue.ShutDown()
	controller := &Controller{queue: queue}

	controller.enqueue(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "active-and-unlabeled"}})

	require.Equal(t, 1, queue.Len())
	key, shuttingDown := queue.Get()
	defer queue.Done(key)
	require.False(t, shuttingDown)
	require.Equal(t, "active-and-unlabeled", key)
}

func TestReconcileNamespaceEligibility(t *testing.T) {
	for _, tc := range []struct {
		name      string
		namespace string
		manager   string
		clusterID string
		deleting  bool
		age       time.Duration
		wantDelay time.Duration
	}{
		{name: "naming convention without labels", namespace: "ocm-arohcpint-0123456789abcdef0123456789abcdef-cluster-a", deleting: true, age: minimumDeletionAge},
		{name: "no control-plane label", namespace: "hosted-cluster", manager: clustersServiceManager, deleting: true, age: minimumDeletionAge},
		{name: "different manager", namespace: "other", manager: "other-manager", clusterID: "test-cluster", deleting: true, age: minimumDeletionAge},
		{name: "active namespace", namespace: controlPlaneNamespace, manager: clustersServiceManager, clusterID: "test-cluster"},
		{name: "recent deletion", namespace: controlPlaneNamespace, manager: clustersServiceManager, clusterID: "test-cluster", deleting: true, age: minimumDeletionAge - time.Hour, wantDelay: time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
				Name: tc.namespace,
				Labels: map[string]string{
					managedByLabel:                       tc.manager,
					hypershiftv1beta1.HostedClusterLabel: tc.clusterID,
				},
			}}
			if tc.deleting {
				stamp := metav1.NewTime(testNow.Add(-tc.age))
				ns.DeletionTimestamp = &stamp
			}
			controller := &Controller{namespaces: namespaceLister(t, ns), clock: clocktesting.NewFakeClock(testNow)}
			delay, err := controller.reconcile(t.Context(), tc.namespace)
			require.NoError(t, err)
			require.Equal(t, tc.wantDelay, delay)
		})
	}
}

func TestReconcileWaitsForEachStep(t *testing.T) {
	namespaces, dynamic := clientsForCleanup(t)
	controller := &Controller{namespaces: namespaces, dynamicClient: dynamic, clock: clocktesting.NewFakeClock(testNow)}
	stamp := metav1.NewTime(testNow.Add(-minimumDeletionAge))
	kindNames := []string{"AzureMachine", "Machine", "MachineSet", "MachineDeployment", "Deployment", "Cluster", "HostedControlPlane"}
	steps := append([]cleanupStep{{resource: azureMachineResource}}, cleanupSteps...)
	require.Len(t, steps, len(kindNames))
	for i, step := range steps {
		obj := cleanupObject(step, kindNames[i], &stamp)
		require.NoError(t, dynamic.Tracker().Add(obj))
	}

	for _, step := range steps {
		t.Run(step.resource.Resource, func(t *testing.T) {
			dynamic.ClearActions()
			delay, err := controller.reconcile(t.Context(), controlPlaneNamespace)
			require.NoError(t, err)
			require.Positive(t, delay)
			actions := dynamic.Actions()
			if step.resource == azureMachineResource {
				require.Len(t, actions, 1)
				require.Equal(t, "list", actions[0].GetVerb())
				require.Equal(t, azureMachineResource, actions[0].GetResource())
				require.NoError(t, dynamic.Tracker().Delete(step.resource, controlPlaneNamespace, "stuck"))
				return
			}
			patch := actions[len(actions)-1].(clienttesting.PatchAction)
			require.Equal(t, step.resource, patch.GetResource())
			require.Equal(t, types.JSONPatchType, patch.GetPatchType())
			require.JSONEq(t, `[
				{"op":"test","path":"/metadata/uid","value":"original-uid"},
				{"op":"test","path":"/metadata/resourceVersion","value":"42"},
				{"op":"replace","path":"/metadata/finalizers","value":["example.com/keep"]}
			]`, string(patch.GetPatch()))

			dynamic.ClearActions()
			_, err = controller.reconcile(t.Context(), controlPlaneNamespace)
			require.NoError(t, err)
			actions = dynamic.Actions()
			last := actions[len(actions)-1]
			require.Equal(t, "list", last.GetVerb())
			require.Equal(t, step.resource, last.GetResource(), "later steps must wait for the current objects to disappear")
			require.NoError(t, dynamic.Tracker().Delete(step.resource, controlPlaneNamespace, "stuck"))
		})
	}

	delay, err := controller.reconcile(t.Context(), controlPlaneNamespace)
	require.NoError(t, err)
	require.Zero(t, delay)
}

func TestReconcileWaitsForChildDeletionAge(t *testing.T) {
	for _, tc := range []struct {
		name     string
		deleting bool
	}{
		{name: "active"},
		{name: "recently deleting", deleting: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			namespaces, dynamic := clientsForCleanup(t)
			controller := &Controller{namespaces: namespaces, dynamicClient: dynamic, clock: clocktesting.NewFakeClock(testNow)}
			var stamp *metav1.Time
			if tc.deleting {
				deletion := metav1.NewTime(testNow.Add(-time.Hour))
				stamp = &deletion
			}
			machine := cleanupSteps[0]
			require.NoError(t, dynamic.Tracker().Add(cleanupObject(machine, "Machine", stamp)))
			delay, err := controller.reconcile(t.Context(), controlPlaneNamespace)
			require.NoError(t, err)
			require.Equal(t, blockedRecheckInterval, delay)
			actions := dynamic.Actions()
			require.Len(t, actions, 2)
			require.Equal(t, machine.resource, actions[1].GetResource())
			require.Equal(t, "list", actions[1].GetVerb())
		})
	}
}

func namespaceLister(t *testing.T, namespace *corev1.Namespace) corelisters.NamespaceLister {
	t.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, indexer.Add(namespace))
	return corelisters.NewNamespaceLister(indexer)
}

func clientsForCleanup(t *testing.T) (corelisters.NamespaceLister, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	stamp := metav1.NewTime(testNow.Add(-minimumDeletionAge))
	namespaces := namespaceLister(t, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:              controlPlaneNamespace,
			DeletionTimestamp: &stamp,
			Labels: map[string]string{
				managedByLabel:                       clustersServiceManager,
				hypershiftv1beta1.HostedClusterLabel: "test-cluster",
			},
		},
	})
	listKinds := map[schema.GroupVersionResource]string{azureMachineResource: "AzureMachineList"}
	for _, step := range cleanupSteps {
		listKinds[step.resource] = "List"
	}
	return namespaces, dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds)
}

func cleanupObject(step cleanupStep, kind string, timestamp *metav1.Time) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion(step.resource.GroupVersion().String())
	obj.SetKind(kind)
	obj.SetNamespace(controlPlaneNamespace)
	obj.SetName("stuck")
	obj.SetUID("original-uid")
	obj.SetResourceVersion("42")
	obj.SetDeletionTimestamp(timestamp)
	if step.resource == azureMachineResource {
		obj.SetFinalizers([]string{"azuremachine.infrastructure.cluster.x-k8s.io"})
	} else {
		obj.SetFinalizers([]string{otherFinalizer, step.finalizer})
	}
	return obj
}
