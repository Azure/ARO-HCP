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
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	clocktesting "k8s.io/utils/clock/testing"
)

const (
	hostedClusterNamespace = "ocm-arohcpint-0123456789abcdef0123456789abcdef"
	controlPlaneNamespace  = hostedClusterNamespace + "-cluster-a"
	otherFinalizer         = "example.com/keep"
)

func TestReconcileIgnoresOutOfScopeObjects(t *testing.T) {
	controller := &Controller{}
	for name, key := range map[string]cleanupKey{
		"hosted cluster in control-plane namespace":        {resource: hostedClusterResource, namespace: controlPlaneNamespace, name: "cluster-a"},
		"hosted control plane in hosted-cluster namespace": {resource: controlPlaneResource, namespace: hostedClusterNamespace, name: "cluster-a"},
		"hosted cluster outside ARO HCP":                   {resource: hostedClusterResource, namespace: "other", name: "cluster-a"},
		"node pool in hosted-cluster namespace": {
			resource:  hostedClusterResource.GroupVersion().WithResource("nodepools"),
			namespace: hostedClusterNamespace,
			name:      "worker",
		},
	} {
		t.Run(name, func(t *testing.T) {
			delay, err := controller.reconcile(t.Context(), key)
			require.NoError(t, err)
			require.Zero(t, delay)
		})
	}
}

func TestReconcile(t *testing.T) {
	targets := []struct {
		name string
		key  cleanupKey
		kind string
	}{
		{"hosted cluster namespace", cleanupKey{resource: namespaceResource, name: hostedClusterNamespace}, ""},
		{"control plane namespace", cleanupKey{resource: namespaceResource, name: controlPlaneNamespace}, ""},
		{"hosted cluster", cleanupKey{resource: hostedClusterResource, namespace: hostedClusterNamespace, name: "cluster-a"}, "HostedCluster"},
		{"hosted control plane", cleanupKey{resource: controlPlaneResource, namespace: controlPlaneNamespace, name: "cluster-a"}, "HostedControlPlane"},
		{"unrelated namespace", cleanupKey{resource: namespaceResource, name: "ocm-other-0123456789abcdef0123456789abcdef"}, ""},
	}
	for _, target := range targets {
		t.Run(target.name, func(t *testing.T) {
			for _, state := range []struct {
				name         string
				deleting     bool
				age          time.Duration
				wantRequeue  time.Duration
				wantMutation bool
			}{
				{name: "active"},
				{name: "recent deletion", deleting: true, age: 6 * 24 * time.Hour, wantRequeue: 24 * time.Hour},
				{name: "threshold reached", deleting: true, age: DefaultDeletionAge, wantMutation: true},
			} {
				t.Run(state.name, func(t *testing.T) {
					now := time.Now().Truncate(time.Second)
					metadata := metav1.ObjectMeta{
						Name: target.key.name, Namespace: target.key.namespace,
						UID: "original-uid", ResourceVersion: "42",
					}
					if state.deleting {
						stamp := metav1.NewTime(now.Add(-state.age))
						metadata.DeletionTimestamp = &stamp
					}
					kubeClient := kubefake.NewSimpleClientset()
					dynamicClient := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
					c := &Controller{
						kubeClient: kubeClient, dynamicClient: dynamicClient,
						deletionAge: DefaultDeletionAge, clock: clocktesting.NewFakeClock(now),
					}

					var finalization *corev1.Namespace
					if len(target.kind) == 0 {
						namespace := &corev1.Namespace{
							ObjectMeta: metadata,
							Spec:       corev1.NamespaceSpec{Finalizers: []corev1.FinalizerName{corev1.FinalizerKubernetes, otherFinalizer}},
						}
						require.NoError(t, kubeClient.Tracker().Add(namespace))
						// client-go's fake represents Namespace.Finalize as a create action.
						kubeClient.PrependReactor("create", "namespaces/finalize", func(action clienttesting.Action) (bool, runtime.Object, error) {
							finalization = action.(clienttesting.CreateAction).GetObject().(*corev1.Namespace)
							return true, finalization, nil
						})
					} else {
						obj := &unstructured.Unstructured{}
						obj.SetAPIVersion(target.key.resource.GroupVersion().String())
						obj.SetKind(target.kind)
						obj.SetName(metadata.Name)
						obj.SetNamespace(metadata.Namespace)
						obj.SetUID(metadata.UID)
						obj.SetResourceVersion(metadata.ResourceVersion)
						obj.SetDeletionTimestamp(metadata.DeletionTimestamp)
						obj.SetFinalizers([]string{hypershiftFinalizer, otherFinalizer})
						require.NoError(t, dynamicClient.Tracker().Add(obj))
					}

					delay, err := c.reconcile(t.Context(), target.key)
					require.NoError(t, err)
					if target.name == "unrelated namespace" {
						require.Zero(t, delay)
						require.Empty(t, kubeClient.Actions())
						return
					}
					require.Equal(t, state.wantRequeue, delay)
					if !state.wantMutation {
						require.Nil(t, finalization)
						require.Len(t, append(kubeClient.Actions(), dynamicClient.Actions()...), 1)
						return
					}
					if len(target.kind) == 0 {
						require.NotNil(t, finalization)
						require.Equal(t, []corev1.FinalizerName{otherFinalizer}, finalization.Spec.Finalizers)
						require.Equal(t, metadata.UID, finalization.UID)
						require.Equal(t, metadata.ResourceVersion, finalization.ResourceVersion)
					} else {
						require.Len(t, dynamicClient.Actions(), 2)
						patch := dynamicClient.Actions()[1].(clienttesting.PatchAction)
						require.JSONEq(t, `{"metadata":{"uid":"original-uid","resourceVersion":"42","finalizers":["example.com/keep"]}}`, string(patch.GetPatch()))
					}
				})
			}
		})
	}
}
