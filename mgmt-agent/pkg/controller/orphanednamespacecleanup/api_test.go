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
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func TestAPIServerFinalizerPatch(t *testing.T) {
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if len(assets) == 0 {
		t.Skip("set KUBEBUILDER_ASSETS to run against a local API server")
	}

	server := &envtest.Environment{
		UseExistingCluster:    ptr.To(false), // Keep the test local even when USE_EXISTING_CLUSTER is set.
		BinaryAssetsDirectory: assets,
	}
	config, err := server.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, server.Stop()) })

	client, err := dynamic.NewForConfig(config)
	require.NoError(t, err)
	resource := corev1.SchemeGroupVersion.WithResource("configmaps")
	resourceClient := client.Resource(resource).Namespace("default")
	const name = "cleanup-target"
	const targetFinalizer = "example.com/target"

	applied := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":       name,
			"namespace":  "default",
			"finalizers": []any{targetFinalizer, otherFinalizer},
		},
	}}
	obj, err := resourceClient.Apply(t.Context(), name, applied, metav1.ApplyOptions{FieldManager: "original-controller"})
	require.NoError(t, err)
	require.NoError(t, resourceClient.Delete(t.Context(), name, metav1.DeleteOptions{}))

	// Even a forced apply from a different manager merges metadata.finalizers
	// as a set. Omitting the target entry does not remove it.
	applied.SetUID(obj.GetUID())
	applied.SetFinalizers([]string{otherFinalizer})
	data, err := applied.MarshalJSON()
	require.NoError(t, err)
	obj, err = resourceClient.Patch(t.Context(), name, types.ApplyPatchType, data, metav1.PatchOptions{
		FieldManager: OrphanedNamespaceCleanupControllerName,
		Force:        ptr.To(true),
	})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{targetFinalizer, otherFinalizer}, obj.GetFinalizers())

	controller := &Controller{clock: clocktesting.NewFakeClock(obj.GetDeletionTimestamp().Add(minimumDeletionAge))}
	step := cleanupStep{resource: resource, finalizer: targetFinalizer}

	updated := obj.DeepCopy()
	updated.SetAnnotations(map[string]string{"example.com/updated": "true"})
	updated, err = resourceClient.Update(t.Context(), updated, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NotEqual(t, obj.GetResourceVersion(), updated.GetResourceVersion())
	_, err = controller.reconcileResource(t.Context(), resourceClient, obj, step)
	require.Error(t, err, "the API must reject a stale resource version")

	wrongUID := updated.DeepCopy()
	wrongUID.SetUID("obsolete-uid")
	_, err = controller.reconcileResource(t.Context(), resourceClient, wrongUID, step)
	require.Error(t, err, "the API must reject a different UID")

	live, err := resourceClient.Get(t.Context(), name, metav1.GetOptions{})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{targetFinalizer, otherFinalizer}, live.GetFinalizers())
	_, err = controller.reconcileResource(t.Context(), resourceClient, live, step)
	require.NoError(t, err)

	live, err = resourceClient.Get(t.Context(), name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{otherFinalizer}, live.GetFinalizers())
}
