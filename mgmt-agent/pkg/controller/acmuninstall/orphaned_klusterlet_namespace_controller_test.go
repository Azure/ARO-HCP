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

package acmuninstall

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubeinformers "k8s.io/client-go/informers"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

const (
	testCSClusterID              = "2r9nhugpbdko2vai55lv2ikki9h9958r"
	configurationPolicyFinalizer = "policy.open-cluster-management.io/delete-related-objects"
)

func testKlusterletNamespaceName() string {
	return klusterletNamespacePrefix + testCSClusterID
}

type orphanedKlusterletFixture struct {
	controller    *OrphanedKlusterletNamespaceController
	kubeClient    *kubernetesfake.Clientset
	dynamicClient *dynamicfake.FakeDynamicClient
	factory       kubeinformers.SharedInformerFactory
}

func newOrphanedKlusterletFixture(t *testing.T, namespaces []*corev1.Namespace, policies ...runtime.Object) *orphanedKlusterletFixture {
	t.Helper()

	kubeObjects := make([]runtime.Object, 0, len(namespaces))
	for _, namespace := range namespaces {
		kubeObjects = append(kubeObjects, namespace)
	}
	kubeClient := kubernetesfake.NewClientset(kubeObjects...)
	factory := kubeinformers.NewSharedInformerFactory(kubeClient, 0)
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		configurationPoliciesGVR: "ConfigurationPolicyList",
		HostedClustersGVR:        "HostedClusterList",
		hostedControlPlanesGVR:   "HostedControlPlaneList",
	}, policies...)
	controller, err := NewOrphanedKlusterletNamespaceController(kubeClient, dynamicClient, factory.Core().V1().Namespaces())
	require.NoError(t, err)
	require.Equal(t, orphanedKlusterletNamespaceControllerName, controller.name)
	t.Cleanup(controller.queue.ShutDown)
	return &orphanedKlusterletFixture{
		controller:    controller,
		kubeClient:    kubeClient,
		dynamicClient: dynamicClient,
		factory:       factory,
	}
}

func klusterletNamespace(name string, terminating bool) *corev1.Namespace {
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if terminating {
		now := metav1.Now()
		namespace.SetDeletionTimestamp(&now)
	}
	return namespace
}

func newHostedCluster(namespaceName, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "hypershift.openshift.io/v1beta1",
		"kind":       "HostedCluster",
		"metadata": map[string]interface{}{
			"name":      name,
			"namespace": namespaceName,
		},
	}}
}

func newHostedControlPlane(namespaceName, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "hypershift.openshift.io/v1beta1",
		"kind":       "HostedControlPlane",
		"metadata": map[string]interface{}{
			"name":      name,
			"namespace": namespaceName,
		},
	}}
}

func newConfigurationPolicy(namespaceName, name string, finalizers ...string) *unstructured.Unstructured {
	configurationPolicy := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "policy.open-cluster-management.io/v1",
		"kind":       "ConfigurationPolicy",
		"metadata": map[string]interface{}{
			"name":      name,
			"namespace": namespaceName,
		},
	}}
	if len(finalizers) > 0 {
		configurationPolicy.SetFinalizers(finalizers)
	}
	return configurationPolicy
}

func TestCsClusterIDFromKlusterletNamespace(t *testing.T) {
	tests := []struct {
		name    string
		wantID  string
		matches bool
	}{
		{name: testKlusterletNamespaceName(), wantID: testCSClusterID, matches: true},
		{name: "kube-system"},
		{name: "klusterlet-addon-controller"},
		{name: klusterletNamespacePrefix + testCSClusterID[:len(testCSClusterID)-1]},
		{name: klusterletNamespacePrefix + testCSClusterID + "0"},
		{name: klusterletNamespacePrefix + strings.Replace(testCSClusterID, "2", "w", 1)},
		{name: klusterletNamespacePrefix + strings.ToUpper(testCSClusterID)},
		{name: testCSClusterID},
		{name: klusterletNamespacePrefix},
		{name: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotID, matches := csClusterIDFromKlusterletNamespace(tt.name)
			require.Equal(t, tt.matches, matches)
			require.Equal(t, tt.wantID, gotID)
		})
	}
}

func TestEnqueueNamespaceFiltersToKlusterletCsClusterID(t *testing.T) {
	fixture := newOrphanedKlusterletFixture(t, nil)
	matchingName := testKlusterletNamespaceName()

	ignored := []interface{}{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "klusterlet-addon-controller"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: klusterletNamespacePrefix + strings.ToUpper(testCSClusterID)}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: matchingName}},
		cache.DeletedFinalStateUnknown{Obj: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: matchingName}}},
		"not-an-object",
	}
	for _, obj := range ignored {
		fixture.controller.enqueueNamespace(obj)
	}
	require.Zero(t, fixture.controller.queue.Len(), "ignored objects were enqueued")

	fixture.controller.enqueueNamespace(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: matchingName}})
	fixture.controller.enqueueNamespace(cache.DeletedFinalStateUnknown{Obj: &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: matchingName}}})
	require.Equal(t, 1, fixture.controller.queue.Len())
	key, shutdown := fixture.controller.queue.Get()
	require.False(t, shutdown, "queue shut down unexpectedly")
	fixture.controller.queue.Done(key)
	require.Equal(t, matchingName, key)
}

func TestNamespaceInformerEnqueuesMatchingNamespace(t *testing.T) {
	matchingName := testKlusterletNamespaceName()
	fixture := newOrphanedKlusterletFixture(t, []*corev1.Namespace{
		klusterletNamespace(matchingName, false),
		klusterletNamespace("klusterlet-addon-controller", false),
		klusterletNamespace("kube-system", false),
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fixture.factory.Start(ctx.Done())
	require.True(t, cache.WaitForCacheSync(ctx.Done(), fixture.controller.namespaceInformerCacheSynced), "namespace informer cache did not sync")
	require.Equal(t, 1, fixture.controller.queue.Len())
	key, shutdown := fixture.controller.queue.Get()
	require.False(t, shutdown, "queue shut down unexpectedly")
	fixture.controller.queue.Done(key)
	require.Equal(t, matchingName, key)
}

func TestReconcileRefusesNamespaceThatStillHasHostedClusterOrHostedControlPlane(t *testing.T) {
	namespaceName := testKlusterletNamespaceName()
	tests := []struct {
		name   string
		object *unstructured.Unstructured
	}{
		{name: "HostedCluster", object: newHostedCluster(namespaceName, "cluster")},
		{name: "HostedControlPlane", object: newHostedControlPlane(namespaceName, "cluster")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newOrphanedKlusterletFixture(t, []*corev1.Namespace{
				klusterletNamespace(namespaceName, false),
			}, tt.object)
			fixture.kubeClient.ClearActions()

			_, err := fixture.controller.reconcile(context.Background(), namespaceName)
			require.ErrorContains(t, err, "REFUSING TO DELETE")
			require.ErrorContains(t, err, tt.name)
			require.Empty(t, namespaceDeleteActions(fixture.kubeClient))
		})
	}
}

func TestReconcileReportsMissingNamespaceDeleted(t *testing.T) {
	fixture := newOrphanedKlusterletFixture(t, nil)
	fixture.kubeClient.ClearActions()

	delay, err := fixture.controller.reconcile(context.Background(), testKlusterletNamespaceName())
	require.NoError(t, err)
	require.Zero(t, delay)
	require.Empty(t, namespaceDeleteActions(fixture.kubeClient), "delete was issued for a missing namespace")
	require.Empty(t, configurationPolicyActions(fixture.dynamicClient, "list"), "ConfigurationPolicies were listed for a missing namespace")
}

func TestReconcileDeletesNamespaceBeforeConfigurationPolicies(t *testing.T) {
	namespaceName := testKlusterletNamespaceName()
	configurationPolicy := newConfigurationPolicy(namespaceName, "policy-a", configurationPolicyFinalizer)
	fixture := newOrphanedKlusterletFixture(t, []*corev1.Namespace{
		klusterletNamespace(namespaceName, false),
	}, configurationPolicy)
	fixture.kubeClient.ClearActions()
	fixture.dynamicClient.ClearActions()

	delay, err := fixture.controller.reconcile(context.Background(), namespaceName)
	require.NoError(t, err)
	require.Equal(t, orphanedKlusterletRecheckInterval, delay)
	require.Len(t, namespaceDeleteActions(fixture.kubeClient), 1)
	require.Empty(t, configurationPolicyActions(fixture.dynamicClient, "update"), "ConfigurationPolicy finalizers were cleared before the namespace delete was requeued")
	remaining, err := fixture.dynamicClient.Resource(configurationPoliciesGVR).Namespace(namespaceName).Get(context.Background(), "policy-a", metav1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, remaining.GetFinalizers(), 1)
}

func TestReconcileClearsConfigurationPolicyFinalizersWhenNamespaceIsTerminating(t *testing.T) {
	ctx := context.Background()
	namespaceName := testKlusterletNamespaceName()
	withFinalizer := newConfigurationPolicy(namespaceName, "policy-a", configurationPolicyFinalizer)
	withoutFinalizer := newConfigurationPolicy(namespaceName, "policy-b")
	otherNamespace := newConfigurationPolicy("klusterlet-addon-controller", "policy-c", configurationPolicyFinalizer)
	namespace := klusterletNamespace(namespaceName, true)
	fixture := newOrphanedKlusterletFixture(t, []*corev1.Namespace{namespace}, withFinalizer, withoutFinalizer, otherNamespace)
	fixture.dynamicClient.ClearActions()

	delay, err := fixture.controller.reconcile(ctx, namespaceName)
	require.NoError(t, err)
	require.Equal(t, orphanedKlusterletRecheckInterval, delay)
	require.Empty(t, namespaceDeleteActions(fixture.kubeClient), "delete was reissued for a terminating namespace")

	cleared, err := fixture.dynamicClient.Resource(configurationPoliciesGVR).Namespace(namespaceName).Get(ctx, "policy-a", metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, cleared.GetFinalizers())
	untouched, err := fixture.dynamicClient.Resource(configurationPoliciesGVR).Namespace("klusterlet-addon-controller").Get(ctx, "policy-c", metav1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, untouched.GetFinalizers(), 1)

	result, err := fixture.controller.ensureConfigurationPolicyFinalizersCleared(ctx, namespace)
	require.NoError(t, err)
	require.False(t, result.done)
	require.Equal(t, "namespace is terminating", result.reason)
}

func TestEnsureOrphanedKlusterletNamespaceDeletedRequeuesAfterDelete(t *testing.T) {
	namespaceName := testKlusterletNamespaceName()
	namespace := klusterletNamespace(namespaceName, false)
	fixture := newOrphanedKlusterletFixture(t, []*corev1.Namespace{namespace})

	result, err := fixture.controller.ensureOrphanedKlusterletNamespaceDeleted(context.Background(), namespace)
	require.NoError(t, err)
	require.False(t, result.done)
	require.Equal(t, "deletion issued; requeue", result.reason)
	require.Equal(t, namespaceName, stepValue(t, result, "namespace"))
}

func TestReconcileFinishesWhenConfigurationPoliciesAreGone(t *testing.T) {
	namespaceName := testKlusterletNamespaceName()
	fixture := newOrphanedKlusterletFixture(t, []*corev1.Namespace{
		klusterletNamespace(namespaceName, true),
	})

	delay, err := fixture.controller.reconcile(context.Background(), namespaceName)
	require.NoError(t, err)
	require.Zero(t, delay)
}

func TestReconcileFinishesWhenConfigurationPolicyAPIIsGone(t *testing.T) {
	namespaceName := testKlusterletNamespaceName()
	fixture := newOrphanedKlusterletFixture(t, []*corev1.Namespace{
		klusterletNamespace(namespaceName, true),
	})
	fixture.dynamicClient.PrependReactor("list", "configurationpolicies", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, &meta.NoResourceMatchError{PartialResource: configurationPoliciesGVR}
	})

	delay, err := fixture.controller.reconcile(context.Background(), namespaceName)
	require.NoError(t, err)
	require.Zero(t, delay)
}

func TestReconcileNotFoundDeleteStillClearsConfigurationPolicyFinalizers(t *testing.T) {
	ctx := context.Background()
	namespaceName := testKlusterletNamespaceName()
	configurationPolicy := newConfigurationPolicy(namespaceName, "policy-a", configurationPolicyFinalizer)
	fixture := newOrphanedKlusterletFixture(t, []*corev1.Namespace{
		klusterletNamespace(namespaceName, false),
	}, configurationPolicy)
	fixture.kubeClient.PrependReactor("delete", "namespaces", func(action clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, action.(clienttesting.DeleteAction).GetName())
	})

	delay, err := fixture.controller.reconcile(ctx, namespaceName)
	require.NoError(t, err)
	require.Equal(t, orphanedKlusterletRecheckInterval, delay)
	cleared, err := fixture.dynamicClient.Resource(configurationPoliciesGVR).Namespace(namespaceName).Get(ctx, "policy-a", metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, cleared.GetFinalizers())
}

func TestReconcileConfigurationPolicyAPIGoneDuringFinalizerClear(t *testing.T) {
	namespaceName := testKlusterletNamespaceName()
	configurationPolicy := newConfigurationPolicy(namespaceName, "policy-a", configurationPolicyFinalizer)
	namespace := klusterletNamespace(namespaceName, true)
	fixture := newOrphanedKlusterletFixture(t, []*corev1.Namespace{namespace}, configurationPolicy)
	fixture.dynamicClient.PrependReactor("update", "configurationpolicies", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(schema.GroupResource{Group: configurationPoliciesGVR.Group, Resource: configurationPoliciesGVR.Resource}, "policy-a")
	})

	result, err := fixture.controller.ensureConfigurationPolicyFinalizersCleared(context.Background(), namespace)
	require.NoError(t, err)
	require.False(t, result.done)
	require.Equal(t, "cleared ConfigurationPolicy finalizers; verifying on next reconcile", result.reason)
	require.Equal(t, 1, stepValue(t, result, "remaining"))
}

func TestReconcileSurfacesClientErrors(t *testing.T) {
	namespaceName := testKlusterletNamespaceName()

	t.Run("get namespace", func(t *testing.T) {
		fixture := newOrphanedKlusterletFixture(t, []*corev1.Namespace{klusterletNamespace(namespaceName, false)})
		fixture.kubeClient.PrependReactor("get", "namespaces", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewInternalError(fmt.Errorf("get failed"))
		})
		_, err := fixture.controller.reconcile(context.Background(), namespaceName)
		require.ErrorContains(t, err, `get namespace "`+namespaceName+`"`)
	})

	t.Run("delete namespace", func(t *testing.T) {
		fixture := newOrphanedKlusterletFixture(t, []*corev1.Namespace{klusterletNamespace(namespaceName, false)})
		fixture.kubeClient.PrependReactor("delete", "namespaces", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewInternalError(fmt.Errorf("delete failed"))
		})
		_, err := fixture.controller.reconcile(context.Background(), namespaceName)
		require.ErrorContains(t, err, stepDeleteOrphanedKlusterletNamespace)
		require.ErrorContains(t, err, "delete namespace")
	})

	t.Run("list ConfigurationPolicies", func(t *testing.T) {
		fixture := newOrphanedKlusterletFixture(t, []*corev1.Namespace{klusterletNamespace(namespaceName, true)})
		fixture.dynamicClient.PrependReactor("list", "configurationpolicies", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewInternalError(fmt.Errorf("list failed"))
		})
		_, err := fixture.controller.reconcile(context.Background(), namespaceName)
		require.ErrorContains(t, err, stepClearConfigurationPolicyFinalizers)
		require.ErrorContains(t, err, "list ConfigurationPolicies")
	})

	t.Run("clear ConfigurationPolicy finalizers", func(t *testing.T) {
		configurationPolicy := newConfigurationPolicy(namespaceName, "policy-a", configurationPolicyFinalizer)
		fixture := newOrphanedKlusterletFixture(t, []*corev1.Namespace{klusterletNamespace(namespaceName, true)}, configurationPolicy)
		fixture.dynamicClient.PrependReactor("update", "configurationpolicies", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewInternalError(fmt.Errorf("update failed"))
		})
		_, err := fixture.controller.reconcile(context.Background(), namespaceName)
		require.ErrorContains(t, err, `clear ConfigurationPolicy "policy-a" finalizers`)
	})
}

func TestProcessNextRateLimitsReconcileErrors(t *testing.T) {
	namespaceName := testKlusterletNamespaceName()
	fixture := newOrphanedKlusterletFixture(t, []*corev1.Namespace{klusterletNamespace(namespaceName, false)})
	fixture.kubeClient.PrependReactor("get", "namespaces", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewInternalError(fmt.Errorf("get failed"))
	})
	fixture.controller.queue.Add(namespaceName)

	require.True(t, fixture.controller.processNext(context.Background()), "worker stopped")
	require.GreaterOrEqual(t, fixture.controller.queue.NumRequeues(namespaceName), 1)
}

func namespaceDeleteActions(kubeClient *kubernetesfake.Clientset) []clienttesting.Action {
	var deletes []clienttesting.Action
	for _, action := range kubeClient.Actions() {
		if action.GetVerb() == "delete" && action.GetResource().Resource == "namespaces" {
			deletes = append(deletes, action)
		}
	}
	return deletes
}

func configurationPolicyActions(dynamicClient *dynamicfake.FakeDynamicClient, verb string) []clienttesting.Action {
	var matched []clienttesting.Action
	for _, action := range dynamicClient.Actions() {
		if action.GetVerb() == verb && action.GetResource() == configurationPoliciesGVR {
			matched = append(matched, action)
		}
	}
	return matched
}

func stepValue(t *testing.T, result stepResult, key string) any {
	t.Helper()
	for i := 0; i+1 < len(result.values); i += 2 {
		if result.values[i] == key {
			return result.values[i+1]
		}
	}
	require.FailNow(t, "missing step value", "%q in %#v", key, result.values)
	return nil
}
