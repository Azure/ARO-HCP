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

package stuckclustercleanup

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	cleanup "github.com/Azure/ARO-HCP/internal/stuckclustercleanup"
)

func TestCleanupWaitsForNodePoolsAndNamespaceDeletion(t *testing.T) {
	ctx := t.Context()
	spec := cleanup.Spec{
		HostedClusterName: "hcp1", HostedClusterNamespace: "ocm-arohcpprod-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		NamespaceUID: "namespace-uid", HostedClusterUID: "cluster-uid",
	}
	spec.ControlPlaneNamespace = spec.HostedClusterNamespace + "-hcp1"
	deletingAt := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	const externalFinalizer = "example.com/hold"
	namespace := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Namespace",
		"metadata": map[string]any{"name": spec.HostedClusterNamespace, "uid": spec.NamespaceUID, "deletionTimestamp": deletingAt},
	}}
	hostedCluster := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "hypershift.openshift.io/v1beta1", "kind": "HostedCluster",
		"metadata": map[string]any{"name": spec.HostedClusterName, "namespace": spec.HostedClusterNamespace,
			"uid": spec.HostedClusterUID, "deletionTimestamp": deletingAt, "resourceVersion": "1",
			"finalizers": []any{hyperShiftFinalizer, externalFinalizer}},
	}}
	pool := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "hypershift.openshift.io/v1beta1", "kind": "NodePool",
		"metadata": map[string]any{"name": "workers", "namespace": spec.HostedClusterNamespace, "deletionTimestamp": deletingAt},
	}}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		hostedClusters: "HostedClusterList", nodePools: "NodePoolList",
	}, namespace, hostedCluster, pool)
	controller := &Controller{client: client}
	expiresAt := time.Now().Add(time.Minute)
	result, err := controller.cleanup(ctx, spec, expiresAt)
	require.NoError(t, err)
	require.Equal(t, "NodePoolsRemain", result.reason)
	observed, err := client.Resource(hostedClusters).Namespace(spec.HostedClusterNamespace).Get(ctx, spec.HostedClusterName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{hyperShiftFinalizer, externalFinalizer}, observed.GetFinalizers())

	require.NoError(t, client.Resource(nodePools).Namespace(spec.HostedClusterNamespace).Delete(ctx, pool.GetName(), metav1.DeleteOptions{}))
	result, err = controller.cleanup(ctx, spec, expiresAt)
	require.NoError(t, err)
	require.Equal(t, "UnsupportedResourceFinalizers", result.reason)
	observed, err = client.Resource(hostedClusters).Namespace(spec.HostedClusterNamespace).Get(ctx, spec.HostedClusterName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{externalFinalizer}, observed.GetFinalizers())

	result, err = controller.cleanup(ctx, spec, expiresAt)
	require.NoError(t, err)
	require.Equal(t, "UnsupportedResourceFinalizers", result.reason)

	require.NoError(t, client.Resource(hostedClusters).Namespace(spec.HostedClusterNamespace).Delete(ctx, spec.HostedClusterName, metav1.DeleteOptions{}))
	result, err = controller.cleanup(ctx, spec, expiresAt)
	require.NoError(t, err)
	require.Equal(t, "WaitingForNamespaces", result.reason)
	require.False(t, result.done)

	require.NoError(t, client.Resource(namespaces).Delete(ctx, spec.HostedClusterNamespace, metav1.DeleteOptions{}))
	result, err = controller.cleanup(ctx, spec, time.Time{})
	require.NoError(t, err)
	require.True(t, result.done)
}

func TestNamespaceReportsFinalizersOutsideCleanupScope(t *testing.T) {
	namespace := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "control-plane", "deletionTimestamp": time.Now().UTC().Format(time.RFC3339)},
		"spec":     map[string]any{"finalizers": []any{"kubernetes", "example.com/hold"}},
	}}
	result := namespaceProgress(namespace, "WaitingForControlPlaneNamespace")
	require.Equal(t, "UnsupportedNamespaceBlockers", result.reason)
	require.Contains(t, result.message, "example.com/hold")
}

func TestPausedRequestRetainsProgressPastRetention(t *testing.T) {
	request := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": cleanup.Resource.GroupVersion().String(), "kind": cleanup.Kind,
		"metadata": map[string]any{
			"name": "paused-cleanup", "creationTimestamp": time.Now().Add(-2 * requestRetention).UTC().Format(time.RFC3339),
			"annotations": map[string]any{cleanup.AuthorizationAnnotation: cleanup.PausedAuthorization},
		},
		"status": map[string]any{"conditions": []any{map[string]any{
			"type": cleanup.ConditionSuccessfullyDeleted, "status": "False", "reason": "WaitingForResourceDeletion",
		}}},
	}}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		cleanup.Resource: cleanup.Kind + "List",
	}, request)
	controller := &Controller{client: client}

	delay, err := controller.sync(t.Context(), request.GetName())
	require.NoError(t, err)
	require.Zero(t, delay)
	require.Len(t, client.Actions(), 1)
	require.Equal(t, "get", client.Actions()[0].GetVerb())
}
