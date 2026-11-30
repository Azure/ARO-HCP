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
	"context"
	"fmt"
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
)

// NodePlacement selects a set of nodes (typically a node pool) for
// connectivity-check workloads and the tolerations needed to schedule there.
type NodePlacement struct {
	// NodeSelector is applied as the pod nodeSelector. It must be non-empty
	// so that the placement is explicit rather than left to the scheduler.
	NodeSelector map[string]string
	// Tolerations are added to the pod spec, e.g. for a NoSchedule taint on
	// the target node pool.
	Tolerations []corev1.Toleration
}

// CiliumConnectivityCheckOption customizes VerifyCiliumConnectivityChecks.
type CiliumConnectivityCheckOption func(*verifyCiliumConnectivityChecks)

// WithCrossNodePoolPlacement splits the connectivity-check workloads across two
// node pools so that the datapath of both pools, and the traffic between them,
// is exercised:
//
//   - primary: echo-a (the target of the pod-to-a* checks) and every
//     "multi-node" client of echo-b, so primary -> secondary traffic is tested
//     for ClusterIP, headless and NodePort services, from both pod and host
//     network.
//   - secondary: echo-b and echo-b-host, the intra-node NodePort client (which
//     must share echo-b's node), and the pod-to-a* clients, so
//     secondary -> primary traffic and CiliumNetworkPolicy enforcement on the
//     secondary pool's endpoints are tested.
//
// Without this option, the scheduler decides where each pod goes, and a tainted
// node pool never receives any connectivity-check pod.
func WithCrossNodePoolPlacement(primary, secondary NodePlacement) CiliumConnectivityCheckOption {
	return func(v *verifyCiliumConnectivityChecks) {
		v.placements = map[ciliumPlacementRole]NodePlacement{
			ciliumPlacementPrimary:   primary,
			ciliumPlacementSecondary: secondary,
		}
	}
}

type ciliumPlacementRole string

const (
	ciliumPlacementPrimary   ciliumPlacementRole = "primary"
	ciliumPlacementSecondary ciliumPlacementRole = "secondary"
)

// ciliumDeploymentPlacementRoles assigns every Deployment in the
// connectivity-check manifests to a role. It is exhaustive on purpose: a
// Deployment missing from this map (e.g. after bumping the manifests) makes
// the verifier fail, rather than leaving the pod's placement to the scheduler.
var ciliumDeploymentPlacementRoles = map[string]ciliumPlacementRole{
	"echo-a":                         ciliumPlacementPrimary,
	"echo-b":                         ciliumPlacementSecondary,
	"echo-b-host":                    ciliumPlacementSecondary, // podAffinity to echo-b
	"pod-to-a":                       ciliumPlacementSecondary,
	"pod-to-a-denied-cnp":            ciliumPlacementSecondary,
	"pod-to-a-allowed-cnp":           ciliumPlacementSecondary,
	"pod-to-b-multi-node-clusterip":  ciliumPlacementPrimary,
	"pod-to-b-multi-node-headless":   ciliumPlacementPrimary,
	"host-to-b-multi-node-clusterip": ciliumPlacementPrimary,
	"host-to-b-multi-node-headless":  ciliumPlacementPrimary,
	"pod-to-b-multi-node-nodeport":   ciliumPlacementPrimary,
	"pod-to-b-intra-node-nodeport":   ciliumPlacementSecondary, // podAffinity to echo-b
}

func validateNodePlacements(placements map[ciliumPlacementRole]NodePlacement) error {
	for _, role := range []ciliumPlacementRole{ciliumPlacementPrimary, ciliumPlacementSecondary} {
		if len(placements[role].NodeSelector) == 0 {
			return fmt.Errorf("%s node placement must have a non-empty node selector", role)
		}
	}
	if maps.Equal(placements[ciliumPlacementPrimary].NodeSelector, placements[ciliumPlacementSecondary].NodeSelector) {
		return fmt.Errorf("primary and secondary node placements must use different node selectors")
	}
	return nil
}

// applyNodePlacement sets the nodeSelector and tolerations of a
// connectivity-check Deployment according to its role.
func applyNodePlacement(obj *unstructured.Unstructured, placements map[ciliumPlacementRole]NodePlacement) error {
	role, ok := ciliumDeploymentPlacementRoles[obj.GetName()]
	if !ok {
		return fmt.Errorf("deployment %q has no node placement role; add it to ciliumDeploymentPlacementRoles", obj.GetName())
	}
	placement := placements[role]

	if err := unstructured.SetNestedStringMap(obj.Object, placement.NodeSelector, "spec", "template", "spec", "nodeSelector"); err != nil {
		return fmt.Errorf("failed to set nodeSelector on deployment %q: %w", obj.GetName(), err)
	}
	if len(placement.Tolerations) == 0 {
		return nil
	}
	tolerations := make([]any, 0, len(placement.Tolerations))
	for i := range placement.Tolerations {
		toleration, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&placement.Tolerations[i])
		if err != nil {
			return fmt.Errorf("failed to convert toleration for deployment %q: %w", obj.GetName(), err)
		}
		tolerations = append(tolerations, toleration)
	}
	if err := unstructured.SetNestedSlice(obj.Object, tolerations, "spec", "template", "spec", "tolerations"); err != nil {
		return fmt.Errorf("failed to set tolerations on deployment %q: %w", obj.GetName(), err)
	}
	return nil
}

// checkPodPlacement returns an error unless every connectivity-check pod runs
// on a node matching its role's node selector, and both roles have at least
// one pod. The pods carry a "name" label equal to their Deployment name.
func checkPodPlacement(pods []corev1.Pod, nodes []corev1.Node, placements map[ciliumPlacementRole]NodePlacement) error {
	nodeLabels := make(map[string]labels.Set, len(nodes))
	for i := range nodes {
		nodeLabels[nodes[i].Name] = nodes[i].Labels
	}

	podsPerRole := map[ciliumPlacementRole]int{}
	var misplaced []string
	for i := range pods {
		pod := &pods[i]
		name := pod.Labels["name"]
		role, ok := ciliumDeploymentPlacementRoles[name]
		if !ok {
			misplaced = append(misplaced, fmt.Sprintf("%s (no placement role for name=%q)", pod.Name, name))
			continue
		}
		nodeSet, ok := nodeLabels[pod.Spec.NodeName]
		if !ok {
			misplaced = append(misplaced, fmt.Sprintf("%s (node %q not found)", pod.Name, pod.Spec.NodeName))
			continue
		}
		if !labels.SelectorFromSet(placements[role].NodeSelector).Matches(nodeSet) {
			misplaced = append(misplaced, fmt.Sprintf("%s (on node %q, expected %s node matching %v)", pod.Name, pod.Spec.NodeName, role, placements[role].NodeSelector))
			continue
		}
		podsPerRole[role]++
	}
	if len(misplaced) > 0 {
		slices.Sort(misplaced)
		return fmt.Errorf("connectivity-check pods not on their expected node pool: %v", misplaced)
	}
	for _, role := range []ciliumPlacementRole{ciliumPlacementPrimary, ciliumPlacementSecondary} {
		if podsPerRole[role] == 0 {
			return fmt.Errorf("no connectivity-check pods ran on the %s node pool (selector %v)", role, placements[role].NodeSelector)
		}
	}
	return nil
}

// verifyPodPlacement lists the connectivity-check pods and nodes and runs
// checkPodPlacement on them.
func verifyPodPlacement(ctx context.Context, kubeClient kubernetes.Interface, namespace string, placements map[ciliumPlacementRole]NodePlacement) error {
	pods, err := kubeClient.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("failed to list connectivity-check pods in %s: %w", namespace, err)
	}
	nodes, err := kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("failed to list nodes: %w", err)
	}
	return checkPodPlacement(pods.Items, nodes.Items, placements)
}
