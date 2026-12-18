// Copyright 2025 Microsoft Corporation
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
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/blang/semver/v4"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/set"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"

	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/Azure/ARO-HCP/test/util/framework"
)

type verifyNodesReady struct{}

func (v verifyNodesReady) Name() string {
	return "VerifyNodesReady"
}

func (v verifyNodesReady) Verify(ctx context.Context, adminRESTConfig *rest.Config) error {
	kubeClient, err := kubernetes.NewForConfig(adminRESTConfig)
	if err != nil {
		return fmt.Errorf("failed to create kubernetes client: %w", err)
	}

	nodes, err := kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("can't list nodes in the cluster: %w", err)
	}

	if len(nodes.Items) == 0 {
		return fmt.Errorf("no nodes found in the cluster")
	}

	var notReadyNodes []string
	for _, node := range nodes.Items {
		if !nodeReady(&node) {
			notReadyNodes = append(notReadyNodes, nodeReadyConditionSummary(&node))
		}
	}
	if len(notReadyNodes) > 0 {
		return fmt.Errorf("there are not ready nodes: %s", strings.Join(notReadyNodes, ", "))
	}

	return nil
}

func VerifyNodesReady() HostedClusterVerifier {
	return verifyNodesReady{}
}

type verifyNodeCount struct {
	clusterName string
	expected    int
}

func (v verifyNodeCount) Name() string {
	return fmt.Sprintf("VerifyNodeCount(cluster=%s, expected=%d)", v.clusterName, v.expected)
}

func (v verifyNodeCount) Verify(ctx context.Context, adminRESTConfig *rest.Config) error {
	kubeClient, err := kubernetes.NewForConfig(adminRESTConfig)
	if err != nil {
		return fmt.Errorf("failed to create kubernetes client: %w", err)
	}

	nodes, err := kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("can't list nodes in the cluster: %w", err)
	}

	if len(nodes.Items) != v.expected {
		if len(nodes.Items) == 0 {
			return fmt.Errorf("cluster %s: expected %d nodes, found 0", v.clusterName, v.expected)
		}
		return fmt.Errorf("cluster %s: expected %d nodes, found %d; nodes per pool: %s",
			v.clusterName, v.expected, len(nodes.Items), formatNodesByPool(nodes.Items))
	}

	return nil
}

func VerifyNodeCount(clusterName string, expected int) HostedClusterVerifier {
	return verifyNodeCount{
		clusterName: clusterName,
		expected:    expected,
	}
}

type verifyAllNodesFromNodePool struct {
	nodePoolName string
}

func (v verifyAllNodesFromNodePool) Name() string {
	return fmt.Sprintf("VerifyAllNodesFromNodePool(nodePool=%s)", v.nodePoolName)
}

func (v verifyAllNodesFromNodePool) Verify(ctx context.Context, adminRESTConfig *rest.Config) error {
	kubeClient, err := kubernetes.NewForConfig(adminRESTConfig)
	if err != nil {
		return fmt.Errorf("failed to create kubernetes client: %w", err)
	}

	nodes, err := kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("can't list nodes in the cluster: %w", err)
	}

	if len(nodes.Items) == 0 {
		return fmt.Errorf("no nodes found in the cluster")
	}

	var nodesFromOtherPools []string
	for i := range nodes.Items {
		nodePoolLabel, ok := nodes.Items[i].Labels[hypershiftv1beta1.NodePoolLabel]
		if !ok {
			nodesFromOtherPools = append(nodesFromOtherPools, fmt.Sprintf("%s (no nodepool label)", nodes.Items[i].Name))
			continue
		}
		nodePoolName := extractNodePoolName(nodePoolLabel)
		if nodePoolName != v.nodePoolName {
			nodesFromOtherPools = append(nodesFromOtherPools, fmt.Sprintf("%s (from nodepool %q)", nodes.Items[i].Name, nodePoolName))
		}
	}

	if len(nodesFromOtherPools) > 0 {
		return fmt.Errorf("expected all nodes to be from nodepool %q, but found nodes from other pools: %s; all nodes by pool: %s",
			v.nodePoolName, strings.Join(nodesFromOtherPools, ", "), formatNodesByPool(nodes.Items))
	}

	return nil
}

// VerifyAllNodesFromNodePool verifies that all nodes in the cluster belong to the specified node pool.
// This is useful after deleting a nodepool to ensure only nodes from the expected nodepool remain.
func VerifyAllNodesFromNodePool(nodePoolName string) HostedClusterVerifier {
	return verifyAllNodesFromNodePool{
		nodePoolName: nodePoolName,
	}
}

// nodePoolNameRegex matches valid ARO-HCP node pool resource names
// Same pattern as internal/validation/validators.go nodePoolResourceName, which is unexported.
var nodePoolNameRegex = regexp.MustCompile(`^[a-zA-Z][-a-zA-Z0-9]{1,13}[a-zA-Z0-9]$`)

// extractNodePoolName extracts the node pool name from a node's node pool label value.
// The node pool label format is "<HostedCluster prefix>-<nodePoolName>". This scans left to right
// for each "-" and returns the first suffix that matches the node pool name regex.
// Falls back to the full label if no suffix matches.
func extractNodePoolName(nodePoolLabel string) string {
	for i := range len(nodePoolLabel) {
		if nodePoolLabel[i] == '-' {
			suffix := nodePoolLabel[i+1:]
			if nodePoolNameRegex.MatchString(suffix) {
				return suffix
			}
		}
	}
	return nodePoolLabel
}

// formatNodesByPool groups node names by their node pool name (extracted from the
// node's node pool label value) and returns a sorted, human-readable summary such as:
//
//	np-scale-down: [node-1, node-2], np-scale-up: [node-3]
func formatNodesByPool(nodes []corev1.Node) string {
	const noLabel = "<no-nodepool-label>"
	byNodePool := make(map[string][]string)
	for i := range nodes {
		nodePoolLabel, ok := nodes[i].Labels[hypershiftv1beta1.NodePoolLabel]
		nodePoolName := noLabel
		if ok {
			nodePoolName = extractNodePoolName(nodePoolLabel)
		}
		byNodePool[nodePoolName] = append(byNodePool[nodePoolName], nodes[i].Name)
	}

	nodePoolNames := make([]string, 0, len(byNodePool))
	for name := range byNodePool {
		nodePoolNames = append(nodePoolNames, name)
	}
	sort.Strings(nodePoolNames)

	parts := make([]string, 0, len(nodePoolNames))
	for _, nodePoolName := range nodePoolNames {
		nodeNames := byNodePool[nodePoolName]
		sort.Strings(nodeNames)
		parts = append(parts, fmt.Sprintf("%s: [%s]", nodePoolName, strings.Join(nodeNames, ", ")))
	}
	return strings.Join(parts, ", ")
}

// formatMatchingNodesStatus returns a compact summary of each node's status:
// name, ready, schedulable, and creation timestamp.
func formatMatchingNodesStatus(nodes []corev1.Node) string {
	parts := make([]string, 0, len(nodes))
	for i := range nodes {
		parts = append(parts, fmt.Sprintf("%s (ready=%t, unschedulable=%t, kubelet=%s, created=%s)",
			nodes[i].Name,
			nodeReady(&nodes[i]),
			nodes[i].Spec.Unschedulable,
			nodes[i].Status.NodeInfo.KubeletVersion,
			nodes[i].CreationTimestamp.Format("2006-01-02T15:04:05Z")))
	}
	return strings.Join(parts, ", ")
}

type verifyNodePoolReadyAndSchedulableNodeCount struct {
	nodePoolName string
	expected     int
}

func (v verifyNodePoolReadyAndSchedulableNodeCount) Name() string {
	return fmt.Sprintf("VerifyNodePoolReadyAndSchedulableNodeCount(nodePool=%s, expected=%d)", v.nodePoolName, v.expected)
}

func (v verifyNodePoolReadyAndSchedulableNodeCount) Verify(ctx context.Context, adminRESTConfig *rest.Config) error {
	kubeClient, err := kubernetes.NewForConfig(adminRESTConfig)
	if err != nil {
		return fmt.Errorf("failed to create kubernetes client: %w", err)
	}

	nodes, err := kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("can't list nodes in the cluster: %w", err)
	}

	matchingNodes, err := framework.SelectNodesBelongingToNodePool(nodes.Items, v.nodePoolName)
	if err != nil {
		return fmt.Errorf("failed to select nodes for node pool %q: %w", v.nodePoolName, err)
	}

	readyCount := 0
	for i := range matchingNodes {
		if nodeReadyAndSchedulable(&matchingNodes[i]) {
			readyCount++
		}
	}

	if readyCount != v.expected {
		return fmt.Errorf("expected %d ready (and schedulable) nodes in node pool %q, found %d; matching nodes: %s; all nodes by pool (%d total): %s",
			v.expected, v.nodePoolName, readyCount,
			formatMatchingNodesStatus(matchingNodes),
			len(nodes.Items), formatNodesByPool(nodes.Items))
	}

	return nil
}

// VerifyNodePoolReadyAndSchedulableNodeCount verifies that the specified node pool has exactly
// the expected number of ready and schedulable nodes. This excludes cordoned nodes
// (Unschedulable=true), which is useful during rolling upgrades when old nodes are
// being replaced and the total node count may temporarily exceed the target replica count.
func VerifyNodePoolReadyAndSchedulableNodeCount(nodePoolName string, expected int) HostedClusterVerifier {
	return verifyNodePoolReadyAndSchedulableNodeCount{
		nodePoolName: nodePoolName,
		expected:     expected,
	}
}

type verifyNodePoolConverged struct {
	nodePoolName string
	expected     int
	timeout      time.Duration
}

func (v verifyNodePoolConverged) Name() string {
	return fmt.Sprintf("VerifyNodePoolConverged(nodePool=%s, expected=%d)", v.nodePoolName, v.expected)
}

func (v verifyNodePoolConverged) Verify(ctx context.Context, adminRESTConfig *rest.Config) error {
	kubeClient, err := kubernetes.NewForConfig(adminRESTConfig)
	if err != nil {
		return fmt.Errorf("failed to create kubernetes client: %w", err)
	}

	return pollUntilReady(ctx, v.Name(), v.timeout, DefaultPollInterval, adminRESTConfig, 0, nil, func(ctx context.Context) error {
		nodes, err := kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
		if err != nil {
			return fmt.Errorf("can't list nodes in the cluster: %w", err)
		}
		matchingNodes, err := framework.SelectNodesBelongingToNodePool(nodes.Items, v.nodePoolName)
		if err != nil {
			return fmt.Errorf("failed to select nodes for node pool %q: %w", v.nodePoolName, err)
		}

		// Check the total as well as the ready count so stale, cordoned, or
		// terminating nodes cannot hide alongside the expected healthy nodes.
		if len(nodes.Items) != v.expected || len(matchingNodes) != v.expected {
			return fmt.Errorf("expected exactly %d nodes, all in node pool %q; found %d total and %d matching; nodes per pool: %s",
				v.expected, v.nodePoolName, len(nodes.Items), len(matchingNodes), formatNodesByPool(nodes.Items))
		}
		var unhealthyNodes []string
		for i := range matchingNodes {
			node := &matchingNodes[i]
			if !nodeReadyAndSchedulable(node) || node.DeletionTimestamp != nil {
				unhealthyNodes = append(unhealthyNodes, fmt.Sprintf("%s (unschedulable=%t, terminating=%t)",
					nodeReadyConditionSummary(node), node.Spec.Unschedulable, node.DeletionTimestamp != nil))
			}
		}
		if len(unhealthyNodes) > 0 {
			return fmt.Errorf("expected all %d nodes in node pool %q to be ready, schedulable and non-terminating; unhealthy nodes: %s",
				v.expected, v.nodePoolName, strings.Join(unhealthyNodes, ", "))
		}
		return nil
	})
}

// VerifyNodePoolConverged waits for exactly the expected nodes in a single pool,
// all ready, schedulable and non-terminating, with no extra nodes in the cluster.
func VerifyNodePoolConverged(nodePoolName string, expected int, timeout time.Duration) HostedClusterVerifier {
	return verifyNodePoolConverged{nodePoolName: nodePoolName, expected: expected, timeout: timeout}
}

type verifyNodePoolUpgrade struct {
	expectedVersion       string
	nodePoolName          string
	previousReleaseImages set.Set[string]
}

// nodeSummary is a compact representation of a node for error messages.
// Full node objects can be 10KB+ due to annotations and image lists,
// and are too large for error output.
type nodeSummary struct {
	Name                    string `json:"name"`
	Ready                   bool   `json:"ready"`
	KubeletVersion          string `json:"kubeletVersion"`
	ContainerRuntimeVersion string `json:"containerRuntimeVersion"`
	ImageCount              int    `json:"imageCount"`
}

func summarizeNodes(nodes []corev1.Node) []nodeSummary {
	summaries := make([]nodeSummary, len(nodes))
	for i, node := range nodes {
		summaries[i] = nodeSummary{
			Name:                    node.Name,
			Ready:                   nodeReady(to.Ptr(node)),
			KubeletVersion:          node.Status.NodeInfo.KubeletVersion,
			ContainerRuntimeVersion: node.Status.NodeInfo.ContainerRuntimeVersion,
			ImageCount:              len(node.Status.Images),
		}
	}
	return summaries
}

func (v verifyNodePoolUpgrade) Name() string {
	return fmt.Sprintf("VerifyNodePoolUpgrade(expected=%s, nodePool=%s)", v.expectedVersion, v.nodePoolName)
}

func (v verifyNodePoolUpgrade) Verify(ctx context.Context, adminRESTConfig *rest.Config) error {
	expectedSemver, err := semver.ParseTolerant(v.expectedVersion)
	if err != nil {
		return fmt.Errorf("parse expected version %q: %w", v.expectedVersion, err)
	}

	kubeClient, err := kubernetes.NewForConfig(adminRESTConfig)
	if err != nil {
		return fmt.Errorf("failed to create kubernetes client: %w", err)
	}
	nodes, err := kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list nodes (nodePool=%s): %w", v.nodePoolName, err)
	}
	matchingNodes, err := framework.SelectNodesBelongingToNodePool(nodes.Items, v.nodePoolName)
	if err != nil {
		return err
	}
	var reasons []string
	for i := range matchingNodes {
		node := &matchingNodes[i]
		if !nodeReady(node) {
			reasons = append(reasons, fmt.Sprintf("%s (not ready)", node.Name))
			continue
		}
		if reason := v.nodeVersionInMinor(node, expectedSemver); len(reason) > 0 {
			reasons = append(reasons, reason)
			continue
		}
		if reason := v.nodeReleaseImagesUpdated(node); len(reason) > 0 {
			reasons = append(reasons, reason)
		}
	}
	if len(matchingNodes) == 0 {
		return fmt.Errorf("no nodes found in node pool %q", v.nodePoolName)
	}
	if len(reasons) == 0 {
		return nil
	}

	msg := fmt.Sprintf("node pool upgrade verification failed: %s", strings.Join(reasons, "; "))
	nodeSummaries := summarizeNodes(matchingNodes)
	nodeSummariesJSON, err := json.Marshal(nodeSummaries)
	if err != nil {
		return fmt.Errorf("%s; marshal node summaries: %w", msg, err)
	}
	return fmt.Errorf("%s; nodes=%s", msg, string(nodeSummariesJSON))
}

// VerifyNodePoolUpgrade verifies after a node pool upgrade (y-stream or z-stream) for nodes in the
// given node pool only: (1) all those nodes are ready, (2) they report a version in the same
// major.minor as expectedVersion, and (3) each node's release images differ from previousReleaseImages.
// nodePoolName must be non-empty. Nodes are selected with
// framework.SelectNodesBelongingToNodePool (hypershift nodePool label ends with -<nodePoolName>; shortest label wins).
func VerifyNodePoolUpgrade(expectedVersion string, nodePoolName string, previousReleaseImages set.Set[string]) HostedClusterVerifier {
	return verifyNodePoolUpgrade{
		expectedVersion:       expectedVersion,
		nodePoolName:          nodePoolName,
		previousReleaseImages: previousReleaseImages,
	}
}

// nodeReadyConditionSummary returns a compact description of a node's NodeReady condition
// for use in error messages: name, reason, message, and last transition time.
func nodeReadyConditionSummary(node *corev1.Node) string {
	for _, c := range node.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return fmt.Sprintf("%s (status=%s, reason=%s, message=%s, since=%s)",
				node.Name, c.Status, c.Reason, c.Message,
				c.LastTransitionTime.Format("2006-01-02T15:04:05Z"))
		}
	}
	return fmt.Sprintf("%s (no NodeReady condition found)", node.Name)
}

// rhcosMajorVersionRegex extracts the major version from an RHCOS OS image
// string like "Red Hat Enterprise Linux CoreOS 10.2.20260724-0 (Coughlan)".
var rhcosMajorVersionRegex = regexp.MustCompile(`CoreOS (\d+)\.`)

type verifyNodePoolOSImage struct {
	nodePoolName         string
	expectedMajorVersion string // "9" or "10"
}

func (v verifyNodePoolOSImage) Name() string {
	return fmt.Sprintf("VerifyNodePoolOSImage(nodePool=%s, expectedRHEL=%s)", v.nodePoolName, v.expectedMajorVersion)
}

func (v verifyNodePoolOSImage) Verify(ctx context.Context, adminRESTConfig *rest.Config) error {
	kubeClient, err := kubernetes.NewForConfig(adminRESTConfig)
	if err != nil {
		return fmt.Errorf("failed to create kubernetes client: %w", err)
	}

	nodes, err := kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("can't list nodes in the cluster: %w", err)
	}

	matchingNodes, err := framework.SelectNodesBelongingToNodePool(nodes.Items, v.nodePoolName)
	if err != nil {
		return fmt.Errorf("failed to select nodes for node pool %q: %w", v.nodePoolName, err)
	}

	if len(matchingNodes) == 0 {
		return fmt.Errorf("no nodes found in node pool %q", v.nodePoolName)
	}

	return checkNodePoolOSImages(v.nodePoolName, v.expectedMajorVersion, matchingNodes)
}

// checkNodePoolOSImages returns an error listing every node whose OS image
// does not report the expected RHEL major version, including nodes whose
// OS image cannot be parsed.
func checkNodePoolOSImages(nodePoolName, expectedMajorVersion string, nodes []corev1.Node) error {
	var mismatches []string
	for i := range nodes {
		osImage := nodes[i].Status.NodeInfo.OSImage
		m := rhcosMajorVersionRegex.FindStringSubmatch(osImage)
		if len(m) < 2 {
			mismatches = append(mismatches, fmt.Sprintf("%s (could not parse RHEL version from osImage=%q)",
				nodes[i].Name, osImage))
			continue
		}
		if m[1] != expectedMajorVersion {
			mismatches = append(mismatches, fmt.Sprintf("%s (osImage=%q, RHEL major=%s, expected=%s)",
				nodes[i].Name, osImage, m[1], expectedMajorVersion))
		}
	}

	if len(mismatches) > 0 {
		return fmt.Errorf("node pool %q OS image mismatch: %s", nodePoolName, strings.Join(mismatches, "; "))
	}
	return nil
}

// VerifyNodePoolOSImage verifies that all nodes in the specified node pool
// are running the expected RHEL major version by checking
// node.Status.NodeInfo.OSImage (e.g. "Red Hat Enterprise Linux CoreOS
// 10.2.20260724-0 (Coughlan)"). expectedMajorVersion should be "9" or "10".
func VerifyNodePoolOSImage(nodePoolName, expectedMajorVersion string) HostedClusterVerifier {
	return verifyNodePoolOSImage{
		nodePoolName:         nodePoolName,
		expectedMajorVersion: expectedMajorVersion,
	}
}

// nodeReady returns true if the node has NodeReady condition status True.
func nodeReady(node *corev1.Node) bool {
	for _, c := range node.Status.Conditions {
		if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// nodeReadyAndSchedulable returns true if the node is ready and schedulable.
// Excludes cordoned nodes (Unschedulable=true), which occurs during rolling
// upgrades when old nodes are being replaced.
func nodeReadyAndSchedulable(node *corev1.Node) bool {
	return nodeReady(node) && !node.Spec.Unschedulable
}

// ocpToK8sMinor maps known OCP major.minor versions to the Kubernetes minor version they ship.
// The Kubernetes minor cannot be derived from the OCP version, so every OCP version we test must
// be listed explicitly; an unlisted version fails loudly instead of silently producing an
// unverified expected value. Add an entry whenever we start testing against a new OCP release.
var ocpToK8sMinor = map[string]uint64{
	"4.14": 27, // OCP 4.14 = k8s 1.27
	"4.15": 28, // OCP 4.15 = k8s 1.28
	"4.16": 29, // OCP 4.16 = k8s 1.29
	"4.17": 30, // OCP 4.17 = k8s 1.30
	"4.18": 31, // OCP 4.18 = k8s 1.31
	"4.19": 32, // OCP 4.19 = k8s 1.32
	"4.20": 33, // OCP 4.20 = k8s 1.33
	"4.21": 34, // OCP 4.21 = k8s 1.34
	"4.22": 35, // OCP 4.22 = k8s 1.35
	"5.0":  36, // OCP 5.0 = k8s 1.36
}

// nodeVersionInMinor returns a non-empty reason if the node's KubeletVersion minor does not match
// the expected Kubernetes minor for the given OCP version. It parses KubeletVersion (e.g. "v1.35.6+abc")
// and checks that its minor equals the value in ocpToK8sMinor for expectedSemver's major.minor.
func (v verifyNodePoolUpgrade) nodeVersionInMinor(node *corev1.Node, expectedSemver semver.Version) string {
	kubeletVer := node.Status.NodeInfo.KubeletVersion
	kv, err := semver.ParseTolerant(kubeletVer)
	if err != nil {
		return fmt.Sprintf("%s (cannot parse KubeletVersion %q: %v)",
			node.Name, kubeletVer, err)
	}

	if kv.Major != 1 {
		return fmt.Sprintf("%s (KubeletVersion %s has unexpected major %d, expected 1)",
			node.Name, kubeletVer, kv.Major)
	}

	ocpVersion := fmt.Sprintf("%d.%d", expectedSemver.Major, expectedSemver.Minor)
	expectedK8sMinor, ok := ocpToK8sMinor[ocpVersion]
	if !ok {
		return fmt.Sprintf("%s (no known Kubernetes minor mapping for OCP %s; add it to ocpToK8sMinor in nodes.go)",
			node.Name, ocpVersion)
	}

	if kv.Minor != expectedK8sMinor {
		return fmt.Sprintf("%s (KubeletVersion %s has minor %d, expected %d for OCP %s)",
			node.Name, kubeletVer, kv.Minor, expectedK8sMinor, v.expectedVersion)
	}
	return ""
}

// nodeReleaseImagesUpdated returns a non-empty reason if no release image on the node differs from previous.
func (v verifyNodePoolUpgrade) nodeReleaseImagesUpdated(node *corev1.Node) string {
	if len(node.Status.Images) == 0 {
		return fmt.Sprintf("%s (node has no images yet)", node.Name)
	}
	var currentImgs []string
	for _, img := range node.Status.Images {
		currentImgs = append(currentImgs, img.Names...)
	}
	for _, name := range currentImgs {
		if !v.previousReleaseImages.Has(name) {
			return "" // at least one new image differs from previous
		}
	}
	return fmt.Sprintf("%s (release images unchanged: %d image entries on node, none differ from pre-upgrade set)", node.Name, len(node.Status.Images))
}
