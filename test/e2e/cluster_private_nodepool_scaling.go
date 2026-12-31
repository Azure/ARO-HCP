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
	"encoding/base64"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"

	hcpsdk20251223preview "github.com/Azure/ARO-HCP/test/sdk/v20251223preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
)

// This test creates a cluster with private KAS and validates that NodePool
// scaling operations work correctly in private topology. Worker nodes must
// be able to join the cluster and reach the KAS via the private endpoint.
var _ = Describe("Customer", func() {
	It("should create a cluster with private KAS and successfully scale nodepool replicas",
		labels.RequireNothing,
		labels.High,
		labels.Positive,
		labels.AroRpApiCompatible,
		labels.CreateCluster,
		labels.Slow,
		labels.MIContainers(1),
		labels.StartPriority(80),
		func(ctx context.Context) {
			const (
				customerClusterName  = "priv-np-scale"
				customerNodePoolName = "np-scale"
			)

			tc := framework.NewTestContext()

			if tc.UsePooledIdentities() {
				err := tc.AssignIdentityContainers(ctx, 1, framework.IdentityContainerAssignmentRetryInterval)
				Expect(err).NotTo(HaveOccurred(), "failed to assign pooled identity containers")
			}

			By("creating a resource group")
			resourceGroup, err := tc.NewResourceGroup(ctx, "priv-np-scale", tc.Location())
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group for private nodepool scaling test")

			By("creating cluster parameters with private API visibility")
			clusterParams := framework.NewDefaultClusterParams20251223()
			clusterParams.ClusterName = customerClusterName
			clusterParams.ManagedResourceGroupName = framework.SuffixName(*resourceGroup.Name, "-managed", 64)
			clusterParams.APIVisibility = "Private"
			clusterParams.DisableSwift = false

			// Private KAS requires OCP >= 4.22 (CS validation rejects lower versions)
			openshiftVersionID, err := framework.PickAtLeastOpenshiftVersionId(clusterParams.OpenshiftVersionId, "4.22")
			// If the default is nightly which isn't >= 4.22, skip this test with an explanation.
			// Log the reason before calling Skip: Skip() stores its message internally and the
			// Ginkgo reporter only emits file:line in verbose mode, never the message text itself.
			if framework.IsIncompatibleNightlyVersionError(err) {
				skipMsg := fmt.Sprintf("private KAS requires OCP >= 4.22, but default version %q does not satisfy it: %v", clusterParams.OpenshiftVersionId, err)
				GinkgoLogr.Info(skipMsg)
				Skip(skipMsg)
			}
			Expect(err).NotTo(HaveOccurred(), "failed to select OpenShift version >= 4.22 for private nodepool scaling test (default version: %q)", clusterParams.OpenshiftVersionId)
			clusterParams.OpenshiftVersionId = openshiftVersionID

			By("creating customer resources (infrastructure and managed identities)")
			clusterParams, err = tc.CreateClusterCustomerResources20251223(ctx,
				resourceGroup,
				clusterParams,
				map[string]interface{}{},
				TestArtifactsFS,
				framework.RBACScopeResourceGroup,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create customer resources for private nodepool scaling cluster")

			By("deploying test VM in customer VNet for KAS verification")
			vmName, _, err := tc.DeployTestVM(ctx, TestArtifactsFS, *resourceGroup.Name, customerClusterName, clusterParams.VnetName, clusterParams.SubnetName)
			Expect(err).NotTo(HaveOccurred(), "failed to deploy test VM for private nodepool scaling verification")

			By("creating the HCP cluster with private KAS")
			err = tc.CreateHCPClusterFromParam20251223(ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				clusterParams,
				nil,
				framework.ClusterCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create private HCP cluster %q", customerClusterName)

			By("verifying cluster API visibility is Private via ARM GET")
			hcpClient := tc.Get20251223ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient()
			cluster, err := hcpClient.Get(ctx, *resourceGroup.Name, customerClusterName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to get cluster %q", customerClusterName)
			Expect(cluster.Properties).ToNot(BeNil(), "cluster %q Properties was nil", customerClusterName)
			Expect(cluster.Properties.API).ToNot(BeNil(), "cluster %q Properties.API was nil", customerClusterName)
			Expect(cluster.Properties.API.Visibility).ToNot(BeNil(), "cluster %q Properties.API.Visibility was nil", customerClusterName)
			Expect(*cluster.Properties.API.Visibility).To(Equal(hcpsdk20251223preview.VisibilityPrivate),
				"cluster %q API visibility should be Private", customerClusterName)
			Expect(cluster.Properties.API.URL).ToNot(BeNil(), "cluster %q Properties.API.URL was nil", customerClusterName)
			apiURL := *cluster.Properties.API.URL
			GinkgoLogr.Info("Cluster created with private KAS", "clusterName", customerClusterName, "apiURL", apiURL)

			By("verifying API hostname DNS resolves to the internal KAS LB private IP")
			// The public DNS A record for a private KAS cluster must point to the
			// private IP of the KAS internal load balancer — not the shared ingress
			// public IP. GetPrivateKASInternalIP uses the "kube-apiserver" load
			// balancing rule to select the correct LB. Test this explicitly to catch
			// regressions like ARO-29270.
			lbIP, err := framework.GetPrivateKASInternalIP(ctx, tc, clusterParams.ManagedResourceGroupName)
			Expect(err).NotTo(HaveOccurred(), "failed to find private KAS internal LB IP in managed resource group %q", clusterParams.ManagedResourceGroupName)
			GinkgoLogr.Info("Found private KAS internal LB IP", "ip", lbIP, "managedRG", clusterParams.ManagedResourceGroupName)

			parsedURL, err := url.Parse(apiURL)
			Expect(err).NotTo(HaveOccurred(), "failed to parse API URL %q", apiURL)
			apiHost := parsedURL.Hostname()
			// Retry transient DNS failures or empty answers for a bounded period.
			// Once DNS returns addresses, the lbIP check below is strict — a resolved
			// wrong endpoint fails immediately without retrying.
			var ips []string
			Eventually(func(g Gomega) {
				var lookupErr error
				ips, lookupErr = net.DefaultResolver.LookupHost(ctx, apiHost)
				if lookupErr != nil {
					GinkgoLogr.Info("DNS lookup transient failure, retrying", "hostname", apiHost, "error", lookupErr)
				}
				g.Expect(lookupErr).NotTo(HaveOccurred(), "DNS lookup failed for API hostname %q", apiHost)
				g.Expect(ips).NotTo(BeEmpty(), "DNS lookup returned no IPs for API hostname %q", apiHost)
			}, 2*time.Minute, 10*time.Second).Should(Succeed(),
				"DNS lookup for API hostname %q failed or returned no IPs after retries", apiHost)
			GinkgoLogr.Info("API hostname DNS resolved", "hostname", apiHost, "ips", ips)
			Expect(ips).To(ContainElement(lbIP),
				"API hostname %q resolved to %v but expected it to include internal KAS LB IP %s — DNS may be pointing to wrong endpoint (ARO-29270)", apiHost, ips, lbIP)

			By("creating the initial node pool with 1 replica")
			initialReplicas := int32(1)
			nodePoolParams := framework.NewDefaultNodePoolParams20251223()
			nodePoolParams.ClusterName = customerClusterName
			nodePoolParams.NodePoolName = customerNodePoolName
			nodePoolParams.Replicas = initialReplicas

			err = tc.CreateNodePoolFromParam20251223(ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				clusterParams.ManagedResourceGroupName,
				customerClusterName,
				nodePoolParams,
				framework.NodePoolCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create initial node pool %q for private cluster %q",
				customerNodePoolName, customerClusterName)

			By("getting admin credentials and verifying KAS reachability from VM via DNS")
			// The API hostname in the kubeconfig resolves (via public DNS) to the
			// private IP of the internal load balancer, so kubectl on the VM
			// connects through the private KAS endpoint without any host override.
			adminRESTConfig, err := tc.GetAdminRESTConfigForHCPCluster20240610(
				ctx,
				tc.Get20240610ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient(),
				*resourceGroup.Name,
				customerClusterName,
				framework.GetAdminRESTConfigTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to get admin REST config for private cluster %q", customerClusterName)

			kubeconfig, err := framework.GenerateKubeconfig(adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to generate kubeconfig")
			kubeconfigB64 := base64.StdEncoding.EncodeToString([]byte(kubeconfig))

			// kubectl version hits /version through the DNS-resolved private IP →
			// internal LB → Swift → KAS pods, proving the private KAS network path
			// is functional end-to-end. Retry because the internal LB backend pool
			// may take time to become healthy after node pool creation.
			var lastKubectlErr error
			assertCtx, cancelAssert := context.WithTimeout(ctx, 5*time.Minute)
			defer cancelAssert()
			Eventually(func(g Gomega) {
				output, runErr := framework.RunKubectlOnVM(assertCtx, tc, *resourceGroup.Name, vmName, kubeconfigB64, "version", 5*time.Minute)
				if runErr != nil && (lastKubectlErr == nil || runErr.Error() != lastKubectlErr.Error()) {
					GinkgoLogr.Info("KAS not yet reachable from VM via DNS", "error", runErr, "output", output)
					lastKubectlErr = runErr
				}
				g.Expect(runErr).NotTo(HaveOccurred(),
					"kubectl version should succeed from VM via DNS-resolved private KAS (output: %s)", output)
			}, 5*time.Minute, 15*time.Second).Should(Succeed(),
				"KAS was never reachable from VM inside the VNet via DNS")
			GinkgoLogr.Info("KAS is reachable from VM inside VNet via DNS")

			By("verifying initial node count and ready status")
			assertCtx, cancelAssert = context.WithTimeout(ctx, framework.NodePoolScalingTimeout)
			defer cancelAssert()
			Eventually(func(g Gomega) {
				output, runErr := framework.RunKubectlOnVM(assertCtx, tc, *resourceGroup.Name, vmName, kubeconfigB64, "get nodes --no-headers", framework.NodePoolScalingTimeout)
				g.Expect(runErr).NotTo(HaveOccurred(), "failed to get nodes via VM")
				var nodeLines []string
				for _, l := range strings.Split(strings.TrimSpace(output), "\n") {
					if strings.TrimSpace(l) != "" {
						nodeLines = append(nodeLines, l)
					}
				}
				g.Expect(nodeLines).To(HaveLen(int(initialReplicas)), "expected %d nodes, got output: %s", initialReplicas, output)
				for _, line := range nodeLines {
					g.Expect(line).To(ContainSubstring(" Ready "), "node not in Ready state: %s", line)
				}
			}, framework.NodePoolScalingTimeout, 30*time.Second).Should(Succeed(), "all %d initial nodes should be Ready", initialReplicas)
			GinkgoLogr.Info("Initial node pool verified", "replicas", initialReplicas)

			By("verifying KAS→kubelet path by fetching logs of a DNS pod")
			// kubectl logs proxies the request through KAS to the kubelet on the
			// worker node — a separate Swift connection from the kubelet→KAS
			// registration path. openshift-dns DaemonSet pods run on every worker
			// node, so fetching their logs proves the reverse (KAS→worker) path.
			assertCtx, cancelAssert = context.WithTimeout(ctx, 5*time.Minute)
			defer cancelAssert()
			Eventually(func(g Gomega) {
				podList, runErr := framework.RunKubectlOnVM(assertCtx, tc, *resourceGroup.Name, vmName, kubeconfigB64,
					"get pods -n openshift-dns -o name --field-selector=status.phase=Running", 5*time.Minute)
				g.Expect(runErr).NotTo(HaveOccurred(), "failed to list running pods in openshift-dns")
				podNames := strings.Split(strings.TrimSpace(podList), "\n")
				g.Expect(podNames[0]).NotTo(BeEmpty(), "no running pods found in openshift-dns")
				pod := strings.TrimPrefix(podNames[0], "pod/")
				_, logErr := framework.RunKubectlOnVM(assertCtx, tc, *resourceGroup.Name, vmName, kubeconfigB64,
					fmt.Sprintf("logs -n openshift-dns %s --tail=1", pod), 5*time.Minute)
				g.Expect(logErr).NotTo(HaveOccurred(),
					"kubectl logs should succeed — KAS→kubelet path must be working for pod %q", pod)
			}, 5*time.Minute, 15*time.Second).Should(Succeed(),
				"KAS→kubelet log path never became reachable from VM inside the VNet")
			GinkgoLogr.Info("KAS→kubelet path verified via kubectl logs on DNS pod")

			By("scaling up the nodepool from 1 to 2 replicas")
			scaledUpReplicas := int32(2)
			update := hcpsdk20251223preview.NodePoolUpdate{
				Properties: &hcpsdk20251223preview.NodePoolPropertiesUpdate{
					Replicas: to.Ptr(scaledUpReplicas),
				},
			}
			scaleUpResp, err := framework.UpdateNodePoolAndWait20251223(ctx,
				tc.Get20251223ClientFactoryOrDie(ctx).NewNodePoolsClient(),
				*resourceGroup.Name,
				customerClusterName,
				customerNodePoolName,
				update,
				framework.NodePoolScalingTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to scale up node pool %q from %d to %d replicas",
				customerNodePoolName, initialReplicas, scaledUpReplicas)
			Expect(scaleUpResp.Properties).NotTo(BeNil(), "scale up response Properties was nil")
			Expect(scaleUpResp.Properties.Replicas).NotTo(BeNil(), "scale up response Properties.Replicas was nil")
			Expect(*scaleUpResp.Properties.Replicas).To(Equal(scaledUpReplicas),
				"expected scale up response replicas to equal %d", scaledUpReplicas)

			By("verifying scaled-up node count and ready status")
			assertCtx, cancelAssert = context.WithTimeout(ctx, framework.NodePoolScalingTimeout)
			defer cancelAssert()
			Eventually(func(g Gomega) {
				output, runErr := framework.RunKubectlOnVM(assertCtx, tc, *resourceGroup.Name, vmName, kubeconfigB64, "get nodes --no-headers", framework.NodePoolScalingTimeout)
				g.Expect(runErr).NotTo(HaveOccurred(), "failed to get nodes via VM")
				var nodeLines []string
				for _, l := range strings.Split(strings.TrimSpace(output), "\n") {
					if strings.TrimSpace(l) != "" {
						nodeLines = append(nodeLines, l)
					}
				}
				g.Expect(nodeLines).To(HaveLen(int(scaledUpReplicas)), "expected %d nodes after scale up, got output: %s", scaledUpReplicas, output)
				for _, line := range nodeLines {
					g.Expect(line).To(ContainSubstring(" Ready "), "node not in Ready state after scale up: %s", line)
				}
			}, framework.NodePoolScalingTimeout, 30*time.Second).Should(Succeed(), "all %d nodes should be Ready after scale up", scaledUpReplicas)
			GinkgoLogr.Info("Scale up verified", "replicas", scaledUpReplicas)

			By("verifying KAS→kubelet path on the newly added node")
			// The earlier kubectl logs check ran against the original node.
			// After scale-up, also verify KAS→kubelet connectivity for the new
			// node by fetching logs from an openshift-dns pod scheduled on it.
			assertCtx, cancelAssert = context.WithTimeout(ctx, 5*time.Minute)
			defer cancelAssert()
			Eventually(func(g Gomega) {
				// Get nodes sorted by creation time; the last entry is the newest.
				nodeOutput, runErr := framework.RunKubectlOnVM(assertCtx, tc, *resourceGroup.Name, vmName, kubeconfigB64,
					"get nodes --sort-by=.metadata.creationTimestamp -o name", 5*time.Minute)
				g.Expect(runErr).NotTo(HaveOccurred(), "failed to list nodes sorted by creation time after scale-up")
				nodeNames := strings.Split(strings.TrimSpace(nodeOutput), "\n")
				g.Expect(nodeNames).To(HaveLen(int(scaledUpReplicas)),
					"expected %d nodes after scale-up, got: %s", scaledUpReplicas, nodeOutput)
				newNodeName := strings.TrimPrefix(nodeNames[len(nodeNames)-1], "node/")
				GinkgoLogr.Info("Identified newest node after scale-up", "node", newNodeName)

				// Find a running openshift-dns pod on the new node.
				podOutput, runErr := framework.RunKubectlOnVM(assertCtx, tc, *resourceGroup.Name, vmName, kubeconfigB64,
					fmt.Sprintf("get pods -n openshift-dns -o name --field-selector=status.phase=Running,spec.nodeName=%s", newNodeName),
					5*time.Minute)
				g.Expect(runErr).NotTo(HaveOccurred(), "failed to list openshift-dns pods on new node %q", newNodeName)
				podNames := strings.Split(strings.TrimSpace(podOutput), "\n")
				g.Expect(podNames[0]).NotTo(BeEmpty(), "no running openshift-dns pod found on new node %q", newNodeName)
				pod := strings.TrimPrefix(podNames[0], "pod/")

				_, logErr := framework.RunKubectlOnVM(assertCtx, tc, *resourceGroup.Name, vmName, kubeconfigB64,
					fmt.Sprintf("logs -n openshift-dns %s --tail=1", pod), 5*time.Minute)
				g.Expect(logErr).NotTo(HaveOccurred(),
					"kubectl logs should succeed for pod %q on new node %q — KAS→kubelet path must work for newly added nodes", pod, newNodeName)
			}, 5*time.Minute, 15*time.Second).Should(Succeed(),
				"KAS→kubelet log path never became reachable for the new node after scale-up")
			GinkgoLogr.Info("KAS→kubelet path verified for newly added node after scale-up")

			By("scaling down the nodepool from 2 to 1 replica")
			update = hcpsdk20251223preview.NodePoolUpdate{
				Properties: &hcpsdk20251223preview.NodePoolPropertiesUpdate{
					Replicas: to.Ptr(initialReplicas),
				},
			}
			// Scale-down for private clusters takes longer than the standard
			// NodePoolScalingTimeout because the v20251223preview ARM LRO for
			// node deletion exceeds 20 minutes in this topology.
			scaleDownResp, err := framework.UpdateNodePoolAndWait20251223(ctx,
				tc.Get20251223ClientFactoryOrDie(ctx).NewNodePoolsClient(),
				*resourceGroup.Name,
				customerClusterName,
				customerNodePoolName,
				update,
				60*time.Minute,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to scale down node pool %q from %d to %d replicas",
				customerNodePoolName, scaledUpReplicas, initialReplicas)
			Expect(scaleDownResp.Properties).NotTo(BeNil(), "scale down response Properties was nil")
			Expect(scaleDownResp.Properties.Replicas).NotTo(BeNil(), "scale down response Properties.Replicas was nil")
			Expect(*scaleDownResp.Properties.Replicas).To(Equal(initialReplicas),
				"expected scale down response replicas to equal %d", initialReplicas)

			By("verifying scaled-down node count via kubectl from inside the VNet")
			assertCtx, cancelAssert = context.WithTimeout(ctx, 30*time.Minute)
			defer cancelAssert()
			Eventually(func(g Gomega) {
				output, runErr := framework.RunKubectlOnVM(assertCtx, tc, *resourceGroup.Name, vmName, kubeconfigB64, "get nodes --no-headers", 30*time.Minute)
				g.Expect(runErr).NotTo(HaveOccurred(), "failed to get nodes via VM")
				var nodeLines []string
				for _, l := range strings.Split(strings.TrimSpace(output), "\n") {
					if strings.TrimSpace(l) != "" {
						nodeLines = append(nodeLines, l)
					}
				}
				g.Expect(nodeLines).To(HaveLen(int(initialReplicas)),
					"expected %d nodes after scale down, got output: %s", initialReplicas, output)
				for _, line := range nodeLines {
					g.Expect(line).To(ContainSubstring(" Ready "), "node not in Ready state after scale down: %s", line)
				}
			}, 30*time.Minute, 30*time.Second).Should(Succeed(),
				"all %d nodes should be Ready after scale down", initialReplicas)
			GinkgoLogr.Info("Private cluster nodepool scaling verified successfully",
				"clusterName", customerClusterName)
		},
	)
})
