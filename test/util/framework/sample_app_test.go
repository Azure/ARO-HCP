// Copyright 2026 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package framework

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	sigyaml "sigs.k8s.io/yaml"
)

// TestInjectNodeSelector pins that the nodeSelector reaches the rendered pod
// template. The selector previously vanished silently: the YAML was decoded
// with a library that produces map[interface{}]interface{} trees, so the
// map[string]any assertions failed and the deployment was created unchanged.
func TestInjectNodeSelector(t *testing.T) {
	deploymentYAML, err := servingAppFiles.ReadFile("artifacts/serving_app/deployment.yaml")
	require.NoError(t, err)

	selector := map[string]string{"autonode": "true", "karpenter.sh/nodepool": "autonode-e2e"}
	patched, err := injectNodeSelector(deploymentYAML, selector)
	require.NoError(t, err)

	// The patched manifest must decode back to a typed tree with the
	// selector on the pod template.
	patchedObj := &unstructured.Unstructured{}
	require.NoError(t, sigyaml.Unmarshal(patched, patchedObj))
	gotSelector, found, err := unstructured.NestedStringMap(patchedObj.Object, "spec", "template", "spec", "nodeSelector")
	require.NoError(t, err)
	require.True(t, found, "the pod template must carry a nodeSelector")
	assert.Equal(t, selector, gotSelector, "the nodeSelector must reach the pod template")

	// A manifest without the pod template path must be rejected, not
	// silently returned unchanged.
	broken := []byte("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: no-template\nspec:\n  replicas: 1\n")
	_, err = injectNodeSelector(broken, selector)
	require.ErrorContains(t, err, "no spec.template.spec path")
}
