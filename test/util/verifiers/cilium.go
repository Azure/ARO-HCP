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

// NOTE: This file depends on the staticFiles embed.FS variable defined in
// serving_app.go, which embeds the artifacts directory containing the
// cilium-connectivity-check YAML files.

import (
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

type verifyCiliumOperational struct {
	ciliumNamespace     string
	ciliumLabelSelector string
	pollInterval        time.Duration
	pollTimeout         time.Duration
}

func (v verifyCiliumOperational) Name() string {
	return "VerifyCiliumOperational"
}

func (v verifyCiliumOperational) Verify(ctx context.Context, adminRESTConfig *rest.Config) error {
	logger := ginkgo.GinkgoLogr

	kubeClient, err := kubernetes.NewForConfig(adminRESTConfig)
	if err != nil {
		return fmt.Errorf("failed to create kubernetes client: %w", err)
	}

	// Verify that cilium namespace exists
	_, err = kubeClient.CoreV1().Namespaces().Get(ctx, v.ciliumNamespace, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get cilium namespace: %w", err)
	}

	// Wait for all cilium pods to be running
	interval := v.pollInterval
	if interval == 0 {
		interval = 30 * time.Second
	}
	timeout := v.pollTimeout
	if timeout == 0 {
		timeout = 10 * time.Minute
	}
	var lastErr error
	var lastErrMsg string
	var lastNotRunningPods []string
	err = wait.PollUntilContextTimeout(ctx, interval, timeout, true, func(ctx context.Context) (done bool, err error) {
		listOptions := metav1.ListOptions{}
		if v.ciliumLabelSelector != "" {
			listOptions = metav1.ListOptions{LabelSelector: v.ciliumLabelSelector}
		}
		pods, err := kubeClient.CoreV1().Pods(v.ciliumNamespace).List(ctx, listOptions)
		if err != nil {
			if isContextExpiration(ctx, err) {
				if lastErr != nil {
					lastErr = &pollObservationError{observation: lastErr, interruption: err}
				}
				return false, nil
			}
			lastErr = fmt.Errorf("failed to list pods in %s namespace: %w", v.ciliumNamespace, err)
			lastNotRunningPods = nil
			if msg := lastErr.Error(); msg != lastErrMsg {
				logger.Info("failed to list pods", "error", err)
				lastErrMsg = msg
			}
			return false, nil
		}

		if len(pods.Items) == 0 {
			lastErr = fmt.Errorf("no cilium pods found in %s namespace", v.ciliumNamespace)
			lastNotRunningPods = nil
			if msg := lastErr.Error(); msg != lastErrMsg {
				logger.Info("no cilium pods found yet in namespace", "namespace", v.ciliumNamespace)
				lastErrMsg = msg
			}
			return false, nil
		}

		notRunningPods := []string{}
		for _, pod := range pods.Items {
			if pod.Status.Phase != corev1.PodRunning {
				notRunningPods = append(notRunningPods, fmt.Sprintf("%s (phase: %s)", pod.Name, pod.Status.Phase))
			}
		}

		if len(notRunningPods) > 0 {
			slices.Sort(notRunningPods)
			lastErr = fmt.Errorf("cilium pods not yet running: %v", notRunningPods)
			if !slices.Equal(notRunningPods, lastNotRunningPods) {
				logger.Info("waiting for cilium pods to be running", "notRunning", notRunningPods)
				lastNotRunningPods = notRunningPods
			}
			return false, nil
		}

		return true, nil
	})
	if err != nil {
		if lastErr != nil {
			return fmt.Errorf("not all pods in %s namespace are running: %w", v.ciliumNamespace, lastErr)
		}
		return fmt.Errorf("timeout waiting for pods in %s namespace to be running: %w", v.ciliumNamespace, err)
	}
	logger.Info("all pods are running", "namespace", v.ciliumNamespace)

	return nil
}

// Verifies that all Cilium pods are running in given namespace.
func VerifyCiliumOperational(ciliumNamespace string, ciliumLabelSelector string) HostedClusterVerifier {
	return verifyCiliumOperational{ciliumNamespace: ciliumNamespace, ciliumLabelSelector: ciliumLabelSelector}
}

type verifyCiliumConnectivityChecks struct {
	ciliumVersion string
	// placements, when set, pins every connectivity-check Deployment to a
	// node pool; see WithCrossNodePoolPlacement.
	placements map[ciliumPlacementRole]NodePlacement
}

func (v verifyCiliumConnectivityChecks) Name() string {
	return "VerifyCiliumConnectivityChecks"
}

func (v verifyCiliumConnectivityChecks) Verify(ctx context.Context, adminRESTConfig *rest.Config) error {
	logger := ginkgo.GinkgoLogr

	if v.placements != nil {
		if err := validateNodePlacements(v.placements); err != nil {
			return err
		}
	}

	kubeClient, err := kubernetes.NewForConfig(adminRESTConfig)
	if err != nil {
		return fmt.Errorf("failed to create kubernetes client: %w", err)
	}

	dynamicClient, err := dynamic.NewForConfig(adminRESTConfig)
	if err != nil {
		return fmt.Errorf("failed to create dynamic client: %w", err)
	}

	// Create namespace for the connectivity check. A random suffix keeps the
	// namespace (and the cluster-scoped SCC below) unique so the verifier can
	// be invoked multiple times within a single test without colliding with a
	// still-terminating namespace from a previous invocation.
	suffix := rand.String(6)
	namespaceName := fmt.Sprintf("cilium-connectivity-check-%s", suffix)
	namespace, err := kubeClient.CoreV1().Namespaces().Create(
		ctx,
		&corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespaceName,
			},
		},
		metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("failed to create test namespace: %w", err)
	}
	logger.Info("namespace for connectivity check was created", "namespace", namespaceName)

	// Ensure namespace and SCCs cleanup on exit, SCCs are cluster-scoped so
	// must be deleted explicitly
	sccNames := []string{}
	sccGVR := schema.GroupVersionResource{Group: "security.openshift.io", Version: "v1", Resource: "securitycontextconstraints"}
	defer func() {
		deleteCtx := context.Background()
		for _, sccName := range sccNames {
			err := dynamicClient.Resource(sccGVR).Delete(deleteCtx, sccName, metav1.DeleteOptions{})
			if err != nil {
				logger.Error(err, "failed to delete SCC", "name", sccName)
			}
		}
		err := kubeClient.CoreV1().Namespaces().Delete(deleteCtx, namespaceName, metav1.DeleteOptions{})
		if err != nil {
			logger.Error(err, "failed to delete test namespace", "namespace", namespaceName)
		}
	}()

	// Deploy all YAML files from the connectivity check directory.
	// Several connectivity check deployments use requiredDuringScheduling
	// podAntiAffinity against the echo-b label to enforce cross-node
	// placement. Because this constraint is bidirectional, the scheduler
	// also blocks echo-b from landing on a node that already hosts one of
	// those anti-affinity pods. When all deployments are created at once,
	// a scheduling race can prevent echo-b from ever being placed.
	// To avoid this, we deploy echo-a and echo-b first and wait for their
	// pods to be scheduled before creating the remaining resources.
	expectedPodCount := 0
	checkDir := fmt.Sprintf("artifacts/cilium-connectivity-check-%s", v.ciliumVersion)
	entries, err := fs.ReadDir(staticFiles, checkDir)
	if err != nil {
		return fmt.Errorf("failed to read connectivity check artifacts directory: %w", err)
	}

	echoDeploymentNames := map[string]bool{"echo-a": true, "echo-b": true}
	echoDeploymentsCreated := 0

	createResource := func(entry fs.DirEntry) error {
		filePath := filepath.Join(checkDir, entry.Name())
		deploymentYAML, err := staticFiles.ReadFile(filePath)
		if err != nil {
			return fmt.Errorf("failed to read file %s: %w", filePath, err)
		}

		resource, err := createArbitraryResource(ctx, dynamicClient, namespace.Name, deploymentYAML,
			func(obj *unstructured.Unstructured) error {
				if obj.GetKind() == "Deployment" && v.placements != nil {
					return applyNodePlacement(obj, v.placements)
				}
				return nil
			},
			func(obj *unstructured.Unstructured) error {
				// The connectivity-check SCC is cluster-scoped, so its name must
				// be unique across repeated invocations. Append the same random
				// suffix used for the namespace to the SCC's original name rather
				// than replacing the name entirely, and rewrite its
				// service-account reference to point at the unique namespace so
				// the SCC grants access to the correct service account.
				if obj.GetKind() != "SecurityContextConstraints" {
					return nil
				}
				obj.SetName(fmt.Sprintf("%s-%s", obj.GetName(), suffix))
				// Preserve the service account names (and any non-service-account
				// entries) from the YAML, rewriting only the "<namespace>" portion of
				// each "system:serviceaccount:<namespace>:<name>" user so the SCC
				// grants access to the correct service accounts in the unique test
				// namespace instead of hard-coding a single reference.
				const saPrefix = "system:serviceaccount:"
				users, _, err := unstructured.NestedStringSlice(obj.Object, "users")
				if err != nil {
					return fmt.Errorf("failed to read SCC users field: %w", err)
				}
				for idx, user := range users {
					rest, ok := strings.CutPrefix(user, saPrefix)
					if !ok {
						continue
					}
					_, saName, ok := strings.Cut(rest, ":")
					if !ok {
						continue
					}
					users[idx] = saPrefix + namespaceName + ":" + saName
				}
				return unstructured.SetNestedStringSlice(obj.Object, users, "users")
			})
		if err != nil {
			return fmt.Errorf("failed to create test resource from %s: %w", filePath, err)
		}
		if resource.GetKind() == "SecurityContextConstraints" {
			sccNames = append(sccNames, resource.GetName())
		}
		if resource.GetKind() == "Deployment" {
			replicas := int64(1)
			if spec, ok := resource.Object["spec"].(map[string]any); ok {
				if r, ok := spec["replicas"].(int64); ok {
					replicas = r
				}
			}
			expectedPodCount += int(replicas)

			if echoDeploymentNames[resource.GetName()] {
				echoDeploymentsCreated++
			}
		}

		logger.Info("created resource",
			"file", entry.Name(),
			"kind", resource.GetKind(),
			"name", resource.GetName(),
			"namespace", resource.GetNamespace(),
		)
		return nil
	}

	// Phase 1: create resources up to and including both echo deployments.
	phase2Start := 0
	for i, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yaml") {
			continue
		}
		if err := createResource(entry); err != nil {
			return err
		}
		if echoDeploymentsCreated >= len(echoDeploymentNames) {
			phase2Start = i + 1
			break
		}
	}

	// Wait for echo-a and echo-b pods to be assigned to nodes before
	// creating resources with anti-affinity rules against them.
	if echoDeploymentsCreated >= len(echoDeploymentNames) {
		logger.Info("waiting for echo-a and echo-b pods to be scheduled")
		waitErr := wait.PollUntilContextTimeout(ctx, 2*time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
			pods, listErr := kubeClient.CoreV1().Pods(namespaceName).List(ctx, metav1.ListOptions{
				LabelSelector: "name in (echo-a, echo-b)",
			})
			if listErr != nil {
				return false, nil
			}
			scheduled := 0
			for _, pod := range pods.Items {
				if pod.Spec.NodeName != "" {
					scheduled++
				}
			}
			return scheduled >= 2, nil
		})
		if waitErr != nil {
			return fmt.Errorf("echo-a/echo-b pods were not scheduled in time: %w", waitErr)
		}
		logger.Info("echo-a and echo-b pods are scheduled, deploying remaining resources")
	}

	// Phase 2: create remaining resources.
	for _, entry := range entries[phase2Start:] {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yaml") {
			continue
		}
		if err := createResource(entry); err != nil {
			return err
		}
	}

	// Wait for all test pods to be running and ready. Any unhealthy pod
	// indicates a failed connectivity check.
	var lastErr error
	logger.Info("expecting pods from deployed Deployments", "count", expectedPodCount)
	var lastNotReadyPods []string
	err = wait.PollUntilContextTimeout(ctx, 30*time.Second, 10*time.Minute, true, func(ctx context.Context) (done bool, err error) {
		pods, err := kubeClient.CoreV1().Pods(namespaceName).List(ctx, metav1.ListOptions{})
		if err != nil {
			if isContextExpiration(ctx, err) {
				if lastErr != nil {
					lastErr = &pollObservationError{observation: lastErr, interruption: err}
				}
				return false, nil
			}
			lastErr = fmt.Errorf("failed to list pods in %s namespace: %w", namespaceName, err)
			return false, nil
		}

		if len(pods.Items) < expectedPodCount {
			lastErr = fmt.Errorf("expected %d pods in %s namespace, found %d", expectedPodCount, namespaceName, len(pods.Items))
			return false, nil
		}

		notReadyPods := []string{}
		for _, pod := range pods.Items {
			// Check if the pod is running, any other state (including
			// succeeded) indicates an error reported by a connectivity check
			if pod.Status.Phase != corev1.PodRunning {
				notReadyPods = append(notReadyPods, fmt.Sprintf("%s (phase: %s)", pod.Name, pod.Status.Phase))
				continue
			}

			// Check if pod is ready - this is critical for connectivity checks
			// as readiness probes are used to indicate test success/failure
			podReady := false
			for _, condition := range pod.Status.Conditions {
				if condition.Type == corev1.PodReady {
					if condition.Status == corev1.ConditionTrue {
						podReady = true
					}
					break
				}
			}

			// Detect liveness probe failures: a failing liveness probe kills
			// and restarts the container, leaving it in Waiting state
			// (e.g. CrashLoopBackOff) while the pod phase stays Running.
			livenessFailure := ""
			for _, cs := range pod.Status.ContainerStatuses {
				if cs.State.Waiting != nil && cs.State.Waiting.Reason != "" {
					livenessFailure = fmt.Sprintf("container %s waiting: %s", cs.Name, cs.State.Waiting.Reason)
					podReady = false
					break
				}
			}

			if !podReady {
				if livenessFailure != "" {
					notReadyPods = append(notReadyPods, fmt.Sprintf("%s (%s)", pod.Name, livenessFailure))
				} else {
					notReadyPods = append(notReadyPods, fmt.Sprintf("%s (running but not ready)", pod.Name))
				}
			}
		}

		if len(notReadyPods) > 0 {
			// We are logging only status changes
			slices.Sort(notReadyPods)
			if !slices.Equal(notReadyPods, lastNotReadyPods) {
				logger.Info("waiting for test pods to be ready", "notReady", notReadyPods)
			}
			lastErr = fmt.Errorf("test pods not yet ready: %v", notReadyPods)
			lastNotReadyPods = notReadyPods
			return false, nil
		}

		logger.Info("all connectivity check test pods are ready")

		lastNotReadyPods = []string{}
		return true, nil
	})

	// If the waiting failed on a timeout, some connectivity check pod must
	// have failed, so we need to report what failed exactly.
	if err != nil {
		// The pods use "terminationMessagePolicy: FallbackToLogsOnError"
		// to report errors, so we log termination messages
		pods, podsErr := kubeClient.CoreV1().Pods(namespaceName).List(ctx, metav1.ListOptions{})
		if podsErr != nil {
			logger.Error(podsErr, "failed to list pods for error reporting purposes", "namespace", namespaceName)
		} else {
			for _, pod := range pods.Items {
				for _, cs := range pod.Status.ContainerStatuses {
					if t := cs.State.Terminated; t != nil {
						logger.Info("terminated container",
							"pod", pod.Name,
							"container", cs.Name,
							"exitCode", t.ExitCode,
							"message", t.Message,
						)
					}
					if t := cs.LastTerminationState.Terminated; t != nil {
						logger.Info("last terminated container",
							"pod", pod.Name,
							"container", cs.Name,
							"exitCode", t.ExitCode,
							"message", t.Message,
						)
					}
				}
			}
		}
		if lastErr != nil {
			return fmt.Errorf("connectivity check failed, not all pods in %s namespace are ready: %w", namespaceName, lastErr)
		}
		return fmt.Errorf("connectivity check failed waiting for pods in %s namespace: %w", namespaceName, err)
	}

	// Readiness alone does not show which nodes the checks ran between, so
	// confirm that every pod landed on the node pool it was pinned to.
	if v.placements != nil {
		if err := verifyPodPlacement(ctx, kubeClient, namespaceName, v.placements); err != nil {
			return err
		}
		logger.Info("connectivity check pods ran on their expected node pools")
	}

	return nil
}

// Deploy and run Cilium Connectivity Checks, set of deployments that will
// perform a series of connectivity checks via liveness and readiness checks.
// An unhealthy/unready pod indicates a problem.
func VerifyCiliumConnectivityChecks(ciliumVersion string, opts ...CiliumConnectivityCheckOption) HostedClusterVerifier {
	v := verifyCiliumConnectivityChecks{ciliumVersion: ciliumVersion}
	for _, opt := range opts {
		opt(&v)
	}
	return v
}
