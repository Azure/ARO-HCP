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

package verifiers

import (
	"io/fs"
	"path"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"sigs.k8s.io/yaml"
)

var testPlacements = map[ciliumPlacementRole]NodePlacement{
	ciliumPlacementPrimary: {NodeSelector: map[string]string{"pool": "a"}},
	ciliumPlacementSecondary: {
		NodeSelector: map[string]string{"pool": "b"},
		Tolerations: []corev1.Toleration{{
			Key:      "dedicated",
			Operator: corev1.TolerationOpEqual,
			Value:    "specialized",
			Effect:   corev1.TaintEffectNoSchedule,
		}},
	},
}

// TestCiliumDeploymentPlacementRolesCoverManifests makes sure every Deployment
// in every embedded connectivity-check version has a placement role, so that
// bumping the manifests cannot silently leave a pod's placement unpinned.
func TestCiliumDeploymentPlacementRolesCoverManifests(t *testing.T) {
	dirs, err := fs.Glob(staticFiles, "artifacts/cilium-connectivity-check-*")
	require.NoError(t, err)
	require.NotEmpty(t, dirs, "no embedded connectivity-check manifests found")

	for _, dir := range dirs {
		entries, err := fs.ReadDir(staticFiles, dir)
		require.NoError(t, err)
		deployments := 0
		for _, entry := range entries {
			if !strings.HasSuffix(entry.Name(), ".yaml") {
				continue
			}
			raw, err := staticFiles.ReadFile(path.Join(dir, entry.Name()))
			require.NoError(t, err)
			obj := &unstructured.Unstructured{}
			require.NoError(t, yaml.Unmarshal(raw, obj), "failed to parse %s", entry.Name())
			if obj.GetKind() != "Deployment" {
				continue
			}
			deployments++
			_, ok := ciliumDeploymentPlacementRoles[obj.GetName()]
			require.True(t, ok, "%s/%s: deployment %q has no placement role", dir, entry.Name(), obj.GetName())
			podName, _, _ := unstructured.NestedString(obj.Object, "spec", "template", "metadata", "labels", "name")
			require.Equal(t, obj.GetName(), podName, "%s: pod template label name must equal the deployment name for placement checks", entry.Name())
		}
		require.Len(t, ciliumDeploymentPlacementRoles, deployments, "%s: placement roles must match the manifest deployments exactly", dir)
	}
}

func TestApplyNodePlacement(t *testing.T) {
	newDeployment := func(name string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata":   map[string]any{"name": name},
			"spec":       map[string]any{"template": map[string]any{"spec": map[string]any{}}},
		}}
	}

	t.Run("secondary gets node selector and tolerations", func(t *testing.T) {
		obj := newDeployment("echo-b")
		require.NoError(t, applyNodePlacement(obj, testPlacements))
		selector, _, _ := unstructured.NestedStringMap(obj.Object, "spec", "template", "spec", "nodeSelector")
		require.Equal(t, map[string]string{"pool": "b"}, selector)
		tolerations, found, _ := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "tolerations")
		require.True(t, found, "tolerations must be set for the secondary pool")
		require.Len(t, tolerations, 1)
		require.Equal(t, "dedicated", tolerations[0].(map[string]any)["key"])
		require.Equal(t, "NoSchedule", tolerations[0].(map[string]any)["effect"])
	})

	t.Run("primary gets node selector only", func(t *testing.T) {
		obj := newDeployment("pod-to-b-multi-node-clusterip")
		require.NoError(t, applyNodePlacement(obj, testPlacements))
		selector, _, _ := unstructured.NestedStringMap(obj.Object, "spec", "template", "spec", "nodeSelector")
		require.Equal(t, map[string]string{"pool": "a"}, selector)
		_, found, _ := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "tolerations")
		require.False(t, found, "primary pool must not get the secondary pool's tolerations")
	})

	t.Run("unknown deployment is rejected", func(t *testing.T) {
		require.Error(t, applyNodePlacement(newDeployment("pod-to-somewhere-new"), testPlacements))
	})
}

func TestValidateNodePlacements(t *testing.T) {
	require.NoError(t, validateNodePlacements(testPlacements))
	require.Error(t, validateNodePlacements(map[ciliumPlacementRole]NodePlacement{
		ciliumPlacementPrimary: {NodeSelector: map[string]string{"pool": "a"}},
	}), "missing secondary selector must be rejected")
	require.Error(t, validateNodePlacements(map[ciliumPlacementRole]NodePlacement{
		ciliumPlacementPrimary:   {NodeSelector: map[string]string{"pool": "a"}},
		ciliumPlacementSecondary: {NodeSelector: map[string]string{"pool": "a"}},
	}), "identical selectors must be rejected")
}

func TestCheckPodPlacement(t *testing.T) {
	nodes := []corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{"pool": "a"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-b", Labels: map[string]string{"pool": "b"}}},
	}
	pod := func(name, nodeName string) corev1.Pod {
		return corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-xyz", Labels: map[string]string{"name": name}},
			Spec:       corev1.PodSpec{NodeName: nodeName},
		}
	}

	t.Run("pods on expected pools", func(t *testing.T) {
		pods := []corev1.Pod{pod("echo-a", "node-a"), pod("echo-b", "node-b"), pod("pod-to-b-multi-node-clusterip", "node-a")}
		require.NoError(t, checkPodPlacement(pods, nodes, testPlacements))
	})

	t.Run("secondary pod on primary pool", func(t *testing.T) {
		pods := []corev1.Pod{pod("echo-a", "node-a"), pod("echo-b", "node-a")}
		err := checkPodPlacement(pods, nodes, testPlacements)
		require.Error(t, err)
		require.Contains(t, err.Error(), "echo-b-xyz")
	})

	t.Run("no pods on secondary pool", func(t *testing.T) {
		pods := []corev1.Pod{pod("echo-a", "node-a")}
		require.ErrorContains(t, checkPodPlacement(pods, nodes, testPlacements), "secondary")
	})

	t.Run("pod on unknown node", func(t *testing.T) {
		pods := []corev1.Pod{pod("echo-a", "node-gone"), pod("echo-b", "node-b")}
		require.ErrorContains(t, checkPodPlacement(pods, nodes, testPlacements), "not found")
	})
}
