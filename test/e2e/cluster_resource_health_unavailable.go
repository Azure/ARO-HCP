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

package e2e

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resourcehealth/armresourcehealth"

	"github.com/Azure/ARO-HCP/test/pkg/leaseenv"
	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
	"github.com/Azure/ARO-HCP/test/util/verifiers"
)

var _ = Describe("Customer", func() {
	// This spec validates the negative path: Resource Health must report
	// Unavailable or Degraded after the node pool's only worker VM has been
	// deallocated (stopped), making the node NotReady for longer than one full
	// function-app cycle (15 minutes).
	//
	// Cordoning is not sufficient: a cordoned node stays Ready and kube-state-
	// metrics continues to report it healthy. The function app reacts to
	// kube_node_status_condition{condition="Ready"} going false, which only
	// happens when the kubelet stops heartbeating — i.e. when the VM is stopped.
	//
	// Gating follows the same reasoning as cluster_resource_health.go:
	// StageAndProdOnly + runtime IsProdDeployEnvironment guard + RolloutExcluded.
	// The spec is additionally skipped in brazilsouth, the only prod region
	// where the Resource Health function app is not deployed due to App Service
	// quota restrictions (AROSLSRE-3151).
	//
	// The timeout is long: observe Available first, then stop the VM, then wait
	// for the signal to degrade. Allow three full function-app cycles (55 min)
	// on top of cluster bootstrap.
	It("should see Unavailable or Degraded resource health for an HCP cluster whose node pool VM is stopped",
		labels.RequireNothing,
		labels.Medium,
		labels.Negative,
		labels.StageAndProdOnly,
		labels.RolloutExcluded,
		labels.Slow,
		labels.MIContainers(1),
		labels.StartPriority(80),
		func(ctx context.Context) {
			if !framework.IsProdDeployEnvironment() {
				skipMsg := fmt.Sprintf("resource health validation runs only in prod; %s is %q",
					leaseenv.RuntimeDeployEnvironment, os.Getenv(leaseenv.RuntimeDeployEnvironment))
				GinkgoLogr.Info(skipMsg)
				Skip(skipMsg)
			}

			tc := framework.NewTestContext()

			// TODO(AROSLSRE-3151): remove "brazilsouth" once the function app is
			// deployed there.
			unsupportedRegions := map[string]struct{}{
				"brazilsouth": {},
			}
			clusterLocation := strings.ToLower(tc.Location())
			if _, unsupported := unsupportedRegions[clusterLocation]; unsupported {
				skipMsg := fmt.Sprintf("resource health validation skipped in region %q: the Resource Health function app is not deployed there due to App Service quota restrictions (AROSLSRE-3151)", clusterLocation)
				GinkgoLogr.Info(skipMsg)
				Skip(skipMsg)
			}

			if tc.UsePooledIdentities() {
				err := tc.AssignIdentityContainers(ctx, 1, framework.IdentityContainerAssignmentRetryInterval)
				Expect(err).NotTo(HaveOccurred(), "failed to assign pooled identity containers")
			}

			const (
				customerClusterName  = "rh-unavail"
				customerNodePoolName = "rh-unav-np"
				nodePoolReplicas     = 1

				// Phase 1: how long to wait for the initial Available signal.
				resourceHealthAvailableTimeout = 45 * time.Minute
				resourceHealthPollInterval     = time.Minute

				// Phase 2: after stopping the VM, the node goes NotReady. The
				// function app publishes Unavailable only after the node has
				// been unhealthy for more than 30 minutes (two consecutive
				// 15-min cycles confirm persistence). Worst-case the cycle
				// boundary adds another 15 min on top, so allow three full
				// cycles plus headroom.
				resourceHealthDegradedTimeout = 55 * time.Minute

				nodeReadinessPollTimeout  = 10 * time.Minute
				nodeReadinessPollInterval = 30 * time.Second

				// How long to wait for the node to become NotReady after the VM
				// is deallocated. The kubelet stops heartbeating when the VM is
				// powered off, but the HCP node-monitor-grace-period can be up
				// to 5 minutes, so the node controller may not mark the node
				// NotReady for several minutes after power-off.
				nodeNotReadyTimeout  = 10 * time.Minute
				nodeNotReadyInterval = 15 * time.Second
			)

			By("creating a resource group")
			resourceGroup, err := tc.NewResourceGroup(ctx, "res-hlth-unav", tc.Location())
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group for resource health unavailable test")

			By("creating cluster parameters")
			clusterParams := framework.NewDefaultClusterParams20261001()
			clusterParams.ClusterName = customerClusterName
			managedResourceGroupName := framework.SuffixName(*resourceGroup.Name, "-managed", 64)
			clusterParams.ManagedResourceGroupName = managedResourceGroupName

			By("creating customer resources (infrastructure and managed identities) for cluster")
			clusterParams, err = tc.CreateClusterCustomerResources20261001(ctx,
				resourceGroup,
				clusterParams,
				map[string]interface{}{},
				TestArtifactsFS,
				framework.RBACScopeResourceGroup,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create customer resources for cluster %q", customerClusterName)

			By("creating the HCP cluster")
			err = tc.CreateHCPClusterFromParam20261001(ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				clusterParams,
				nil,
				framework.ClusterCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create HCP cluster %q", customerClusterName)

			By("creating a single node node pool")
			nodePoolParams := framework.NewDefaultNodePoolParams20261001()
			nodePoolParams.ClusterName = customerClusterName
			nodePoolParams.NodePoolName = customerNodePoolName
			nodePoolParams.Replicas = int32(nodePoolReplicas)
			nodePoolParams.AutoRepair = false
			err = tc.CreateNodePoolFromParam20261001(ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				managedResourceGroupName,
				customerClusterName,
				nodePoolParams,
				framework.NodePoolCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create node pool %q", customerNodePoolName)

			hcpClient := tc.Get20261001ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient()

			By("verifying the node pool node is ready and schedulable")
			adminRESTConfig, err := tc.GetAdminRESTConfigForHCPCluster20261001(ctx,
				hcpClient,
				*resourceGroup.Name,
				customerClusterName,
				framework.GetAdminRESTConfigTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to get admin REST config for cluster %q", customerClusterName)

			nodeReadinessCtx, cancelNodeReadiness := context.WithTimeout(ctx, nodeReadinessPollTimeout)
			defer cancelNodeReadiness()
			Eventually(func() error {
				return verifiers.VerifyNodePoolReadyAndSchedulableNodeCount(customerNodePoolName, nodePoolReplicas).Verify(nodeReadinessCtx, adminRESTConfig)
			}).WithContext(nodeReadinessCtx).WithTimeout(nodeReadinessPollTimeout).WithPolling(nodeReadinessPollInterval).Should(Succeed(),
				"node pool %q never reached %d ready and schedulable node(s)", customerNodePoolName, nodePoolReplicas)
			nodeReadyAt := time.Now()

			By("resolving the cluster ARM resource ID")
			clusterResp, err := framework.GetHCPCluster20261001(ctx, hcpClient, *resourceGroup.Name, customerClusterName)
			Expect(err).NotTo(HaveOccurred(), "failed to get HCP cluster %q", customerClusterName)
			Expect(clusterResp.ID).NotTo(BeNil(), "HCP cluster %q response ID was nil", customerClusterName)
			resourceID := *clusterResp.ID

			By("building the Azure Resource Health client")
			healthClient, err := tc.NewAvailabilityStatusesClient(ctx)
			Expect(err).NotTo(HaveOccurred(), "failed to create resource health client")

			// ── Phase 1: wait for Available ──────────────────────────────────────
			By("polling Azure Resource Health until the cluster reports Available")
			healthCtx, cancelHealth := context.WithTimeout(ctx, resourceHealthAvailableTimeout)
			defer cancelHealth()

			var lastObserved string
			Eventually(func(g Gomega) error {
				status, err := framework.GetAvailabilityStatus(healthCtx, healthClient, resourceID)
				if err != nil {
					if framework.IsPermanentConfigError(err) {
						return StopTrying(fmt.Sprintf("Azure Resource Health is not usable for %s", resourceID)).Wrap(err)
					}
					observed := fmt.Sprintf("no availability status yet: %v", err)
					if observed != lastObserved {
						GinkgoLogr.Info("resource health observed", "resourceID", resourceID, "status", observed)
						lastObserved = observed
					}
					g.Expect(err).NotTo(HaveOccurred(), "failed to read Azure Resource Health for %s", resourceID)
				}
				observed := framework.FormatAvailabilityStatus(status)
				if observed != lastObserved {
					GinkgoLogr.Info("resource health observed", "resourceID", resourceID, "status", observed)
					lastObserved = observed
				}
				g.Expect(status.Properties).NotTo(BeNil(), "resource health response for %s had nil Properties", resourceID)
				g.Expect(status.Properties.AvailabilityState).NotTo(BeNil(), "resource health response for %s had nil AvailabilityState", resourceID)
				g.Expect(*status.Properties.AvailabilityState).To(Equal(armresourcehealth.AvailabilityStateValuesAvailable),
					"expected Resource Health Available for %s, observed %s", resourceID, observed)
				// Require a fresh signal: ReportedTime must be non-nil and later
				// than when the node went Ready, so a stale Available does not mask
				// a reporting path that stopped updating.
				g.Expect(status.Properties.ReportedTime).NotTo(BeNil(),
					"resource health response for %s had nil ReportedTime", resourceID)
				g.Expect(status.Properties.ReportedTime.After(nodeReadyAt)).To(BeTrue(),
					"resource health ReportedTime %v is not after node readiness time %v for %s",
					status.Properties.ReportedTime, nodeReadyAt, resourceID)
				return nil
			}).WithPolling(resourceHealthPollInterval).
				WithContext(healthCtx).
				Should(Succeed(), "Azure Resource Health never reported Available for %s", resourceID)

			GinkgoLogr.Info("[OK] initial Available signal received", "resourceID", resourceID)

			// ── Phase 2: stop the backing Azure VM ───────────────────────────────
			// Cordoning only marks the node unschedulable; the node stays Ready.
			// Stopping the VM kills the kubelet so the node misses heartbeats and
			// transitions to NotReady — the signal the function app reacts to.
			By("listing nodes in the node pool to find the backing VM")
			kubeClient, err := kubernetes.NewForConfig(adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to build kube client")

			allNodes, err := kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
			Expect(err).NotTo(HaveOccurred(), "failed to list nodes")

			poolNodes, err := framework.SelectNodesBelongingToNodePool(allNodes.Items, customerNodePoolName)
			Expect(err).NotTo(HaveOccurred(), "failed to select nodes for node pool %q", customerNodePoolName)
			Expect(poolNodes).To(HaveLen(nodePoolReplicas), "expected exactly %d node(s) for node pool %q, got %d", nodePoolReplicas, customerNodePoolName, len(poolNodes))

			targetNode := poolNodes[0]
			Expect(targetNode.Spec.ProviderID).NotTo(BeEmpty(), "node %s has no providerID", targetNode.Name)

			coords, err := framework.ParseNodeProviderID(targetNode.Spec.ProviderID)
			Expect(err).NotTo(HaveOccurred(), "failed to parse providerID %q for node %s", targetNode.Spec.ProviderID, targetNode.Name)

			// Guard: confirm the node's providerID points at a VM in the test
			// subscription and the cluster's managed resource group before
			// triggering the destructive deallocate.
			subID, err := tc.SubscriptionID(ctx)
			Expect(err).NotTo(HaveOccurred(), "failed to resolve test subscription ID")
			Expect(strings.EqualFold(coords.SubscriptionID, subID)).To(BeTrue(),
				"providerID %q is not in test subscription %s — refusing to deallocate",
				targetNode.Spec.ProviderID, subID)
			Expect(strings.EqualFold(coords.ResourceGroup, managedResourceGroupName)).To(BeTrue(),
				"providerID RG %q does not match cluster managed RG %q — refusing to deallocate",
				coords.ResourceGroup, managedResourceGroupName)

			vmClient := tc.GetARMComputeClientFactoryOrDie(ctx).NewVirtualMachinesClient()

			stoppedAt := time.Now()
			By(fmt.Sprintf("deallocating VM %s/%s to stop the node", coords.ResourceGroup, coords.VMName))
			deallocPoller, err := vmClient.BeginDeallocate(ctx, coords.ResourceGroup, coords.VMName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to begin VM deallocate for %s/%s", coords.ResourceGroup, coords.VMName)

			// Restart the VM at cleanup regardless of test outcome so the cluster
			// is not left with a permanently stopped worker.
			DeferCleanup(func(ctx context.Context) {
				GinkgoLogr.Info("restarting VM at cleanup", "resourceGroup", coords.ResourceGroup, "vmName", coords.VMName)
				startPoller, err := vmClient.BeginStart(ctx, coords.ResourceGroup, coords.VMName, nil)
				if err != nil {
					GinkgoLogr.Error(err, "failed to begin VM start at cleanup")
					return
				}
				if _, err := startPoller.PollUntilDone(ctx, nil); err != nil {
					GinkgoLogr.Error(err, "VM start did not complete at cleanup")
				}
			}, NodeTimeout(5*time.Minute))

			_, err = deallocPoller.PollUntilDone(ctx, nil)
			Expect(err).NotTo(HaveOccurred(), "VM deallocate did not complete for %s/%s", coords.ResourceGroup, coords.VMName)
			GinkgoLogr.Info("VM deallocated", "resourceGroup", coords.ResourceGroup, "vmName", coords.VMName, "at", stoppedAt)

			// ── Phase 2b: wait for node to go NotReady ───────────────────────────
			By(fmt.Sprintf("waiting for node %s to become NotReady after VM stop", targetNode.Name))
			notReadyCtx, cancelNotReady := context.WithTimeout(ctx, nodeNotReadyTimeout)
			defer cancelNotReady()
			Eventually(func(g Gomega) {
				node, err := kubeClient.CoreV1().Nodes().Get(notReadyCtx, targetNode.Name, metav1.GetOptions{})
				g.Expect(err).NotTo(HaveOccurred(), "failed to get node %s", targetNode.Name)
				ready, found := nodeReadyCondition(node)
				g.Expect(found).To(BeTrue(), "node %s has no Ready condition yet", targetNode.Name)
				g.Expect(ready).To(Or(Equal(corev1.ConditionFalse), Equal(corev1.ConditionUnknown)),
					"expected node %s to be NotReady after VM deallocate, got %s", targetNode.Name, ready)
			}).WithContext(notReadyCtx).WithTimeout(nodeNotReadyTimeout).WithPolling(nodeNotReadyInterval).
				Should(Succeed(), "node %s never became NotReady after VM was stopped", targetNode.Name)

			GinkgoLogr.Info("node is NotReady", "node", targetNode.Name, "secondsSinceStop", time.Since(stoppedAt).Seconds())

			// ── Phase 3: wait for Unavailable / Degraded ─────────────────────────
			By("polling Azure Resource Health until the cluster reports Unavailable or Degraded (VM stopped)")
			degradedCtx, cancelDegraded := context.WithTimeout(ctx, resourceHealthDegradedTimeout)
			defer cancelDegraded()

			lastObserved = ""
			Eventually(func(g Gomega) error {
				status, err := framework.GetAvailabilityStatus(degradedCtx, healthClient, resourceID)
				if err != nil {
					if framework.IsPermanentConfigError(err) {
						return StopTrying(fmt.Sprintf("Azure Resource Health is not usable for %s", resourceID)).Wrap(err)
					}
					observed := fmt.Sprintf("no availability status: %v", err)
					if observed != lastObserved {
						GinkgoLogr.Info("resource health observed", "resourceID", resourceID, "status", observed)
						lastObserved = observed
					}
					g.Expect(err).NotTo(HaveOccurred(), "failed to read Azure Resource Health for %s", resourceID)
				}
				observed := framework.FormatAvailabilityStatus(status)
				if observed != lastObserved {
					GinkgoLogr.Info("resource health observed", "resourceID", resourceID, "status", observed)
					lastObserved = observed
				}
				g.Expect(status.Properties).NotTo(BeNil(), "resource health response for %s had nil Properties", resourceID)
				g.Expect(status.Properties.AvailabilityState).NotTo(BeNil(), "resource health response for %s had nil AvailabilityState", resourceID)

				state := *status.Properties.AvailabilityState
				g.Expect(state).To(BeElementOf(armresourcehealth.AvailabilityStateValuesUnavailable, armresourcehealth.AvailabilityStateValuesDegraded),
					"expected Resource Health Unavailable or Degraded after VM was stopped at %v; observed %s for %s after %v",
					stoppedAt, state, resourceID, time.Since(stoppedAt))
				// Require a fresh signal: ReportedTime must be non-nil and later
				// than when the VM was stopped, so a stale cached response does
				// not mask a reporting pipeline that stopped updating.
				g.Expect(status.Properties.ReportedTime).NotTo(BeNil(),
					"resource health response for %s had nil ReportedTime", resourceID)
				g.Expect(status.Properties.ReportedTime.After(stoppedAt)).To(BeTrue(),
					"expected a Resource Health report after VM stop at %v, got ReportedTime %v for %s",
					stoppedAt, status.Properties.ReportedTime, resourceID)
				return nil
			}).WithPolling(resourceHealthPollInterval).
				WithContext(degradedCtx).
				Should(Succeed(), "Azure Resource Health never degraded for %s after VM was stopped", resourceID)

			GinkgoLogr.Info("[OK] resource health degraded after VM stop",
				"resourceID", resourceID,
				"lastObserved", lastObserved,
				"secondsSinceStop", time.Since(stoppedAt).Seconds())
		})
})

// nodeReadyCondition returns the status of the node's Ready condition and
// whether the condition was present. A missing condition is distinct from
// Ready=Unknown: the caller can keep polling until the condition appears.
func nodeReadyCondition(node *corev1.Node) (corev1.ConditionStatus, bool) {
	for _, c := range node.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status, true
		}
	}
	return "", false
}
