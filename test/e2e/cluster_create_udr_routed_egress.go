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
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	sigyaml "sigs.k8s.io/yaml"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"

	hcpsdk20260901preview "github.com/Azure/ARO-HCP/test/sdk/v20260901preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
)

const (
	udrRoutedEgressNamespace      = "e2e-udr-routed-egress"
	udrRoutedEgressPodName        = "routed-egress"
	udrRoutedEgressServiceAccount = "routed-egress"
	udrRoutedEgressImage          = "mcr.microsoft.com/azurelinux/distroless/debug:3.0"
	// Plain HTTP for the same reason as udrPrivateEgressCheckURL: the minimal
	// busybox build in the image above is not guaranteed to have TLS support.
	udrRoutedEgressCheckURL = "http://checkip.amazonaws.com"
)

// THROWAWAY VALIDATION TEST — not intended to be merged as-is.
//
// This exists to close a gap found on 2026-12-07 while refining the zero-egress
// requirement on ARO-21567: grepping test/e2e-setup/bicep/ for routeTable,
// nextHop and VirtualAppliance returns nothing. customer-infra.bicep has only
// ever offered attachNatGateway (NAT Gateway, no route table) and zeroEgress
// (nothing attached, no route table). The 2026-11-14 zero-egress run confirmed
// it from the other side: every entry in the node NIC's effective route table
// had "source": "Default".
//
// So no e2e test of User Defined Routing has ever included a user-defined
// route. Everything previously proven — the a-g assertion chain closed on
// 2026-11-13 — demonstrates a narrower claim than it appears to: that the
// service correctly declines to create an egress load balancer, and that a
// cluster comes up when the customer attaches a NAT Gateway instead. Neither
// involves routing.
//
// This test closes that, and simultaneously covers the customer posture the
// ARO-21567 Goal line actually describes ("customers with expectations of no
// public IPs deployed"): egress via a route to an appliance rather than via a
// public IP attached to the cluster subnet itself.
//
// Deliberately a minimal delta from cluster_create_udr_private.go, which
// already passes. The only change is the egress mechanism: a route table on
// the primary subnet sending 0.0.0.0/0 to a NAT-ing virtual appliance, instead
// of a NAT Gateway. Everything else is held constant so a failure localizes to
// routing rather than to private topology or to cluster creation generally.
// The sample-app/ingress section of that test is omitted: it is already
// covered there, is unaffected by the egress mechanism, and costs ~25 minutes.
//
// Fidelity limitation, stated rather than papered over: the appliance holds a
// public IP and lives in the same VNet, so this is not literally "no public
// IPs in the customer's network". It is the cheap version that proves the
// route-table mechanics and the data path. The high-fidelity version puts the
// appliance in a peered hub VNet; that is strictly more bicep and does not
// change what is being tested here.
//
// Three assertions carry this test, in increasing order of strength:
//   - The node NIC's effective 0.0.0.0/0 route has Source "User" (not
//     "Default") and next hop VirtualAppliance at the appliance's address.
//     Azure always supplies a built-in default route, so "a route exists" is
//     not evidence; the Source field is.
//   - Nodes reach Ready, which cannot happen without working image pulls, and
//     the only path off the subnet is the route under test.
//   - A pod's observed egress address equals the appliance's public IP, which
//     is only possible if traffic actually traversed the route and was NATed
//     by the appliance.
var _ = Describe("Customer", func() {
	It("[THROWAWAY] should create a fully private cluster with outboundType=UserDefinedRouting egressing through an actual user-defined route to a virtual appliance",
		labels.RequireNothing,
		labels.Medium,
		labels.Positive,
		labels.AroRpApiCompatible,
		labels.CreateCluster,
		labels.MIContainers(1),
		labels.StartPriority(70),
		func(ctx context.Context) {
			const (
				customerClusterName  = "udr-routed"
				customerNodePoolName = "np-1"
			)

			tc := framework.NewTestContext()

			if tc.UsePooledIdentities() {
				err := tc.AssignIdentityContainers(ctx, 1, framework.IdentityContainerAssignmentRetryInterval)
				Expect(err).NotTo(HaveOccurred(), "failed to assign pooled identity containers")
			}

			By("creating a resource group")
			resourceGroup, err := tc.NewResourceGroup(ctx, "udr-routed", tc.Location())
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group for routed-egress UDR test")

			By("creating cluster parameters with UserDefinedRouting outbound type, private KAS, and private ingress")
			clusterParams := framework.NewDefaultClusterParams20260901()
			clusterParams.ClusterName = customerClusterName
			clusterParams.ManagedResourceGroupName = framework.SuffixName(*resourceGroup.Name, "-managed", 64)
			clusterParams.OutboundType = "UserDefinedRouting"
			clusterParams.APIVisibility = "Private"
			clusterParams.IngressType = "Private"
			clusterParams.DisableSwift = false

			// Fully-private clusters require OCP >= 4.22 (CS validation rejects lower versions).
			openshiftVersionID, err := framework.PickAtLeastOpenshiftVersionId(clusterParams.OpenshiftVersionId, "4.22")
			if framework.IsIncompatibleNightlyVersionError(err) {
				skipMsg := fmt.Sprintf("routed-egress UDR cluster requires OCP >= 4.22, but default version %q does not satisfy it: %v", clusterParams.OpenshiftVersionId, err)
				GinkgoLogr.Info(skipMsg)
				Skip(skipMsg)
			}
			Expect(err).NotTo(HaveOccurred(), "failed to select OpenShift version >= 4.22 for routed-egress UDR test (default version: %q)", clusterParams.OpenshiftVersionId)
			clusterParams.OpenshiftVersionId = openshiftVersionID

			By("creating customer resources with a route table sending 0.0.0.0/0 to a NAT-ing virtual appliance")
			// The appliance VM needs a key because Azure requires one for a
			// Linux VM; nothing in this test SSHes to it. Its NAT configuration
			// is applied by a CustomScript extension at provisioning time.
			applianceSSHPublicKey, _, err := framework.GenerateSSHKeyPair()
			Expect(err).NotTo(HaveOccurred(), "failed to generate SSH key pair for the UDR virtual appliance")
			applianceVMSize, err := tc.SelectVMSize(ctx, framework.JumpboxVMSizeSelector())
			Expect(err).NotTo(HaveOccurred(), "failed to resolve a VM size for the UDR virtual appliance")

			clusterParams, err = tc.CreateClusterCustomerResources20260901(ctx,
				resourceGroup,
				clusterParams,
				map[string]interface{}{
					"attachUdrAppliance":       true,
					"udrApplianceSshPublicKey": applianceSSHPublicKey,
					"udrApplianceVmSize":       applianceVMSize,
				},
				TestArtifactsFS,
				framework.RBACScopeResourceGroup,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create customer resources for routed-egress UDR cluster")
			Expect(clusterParams.UdrAppliancePublicIP).NotTo(BeEmpty(), "UDR appliance public IP was empty despite attachUdrAppliance=true")
			Expect(clusterParams.UdrApplianceNextHopIP).NotTo(BeEmpty(), "UDR appliance next-hop IP was empty despite attachUdrAppliance=true")
			Expect(clusterParams.NatGatewayPublicIP).To(BeEmpty(), "expected no NAT Gateway in the routed-egress test, got %q", clusterParams.NatGatewayPublicIP)
			GinkgoLogr.Info("UDR virtual appliance deployed",
				"publicIP", clusterParams.UdrAppliancePublicIP, "nextHopIP", clusterParams.UdrApplianceNextHopIP)

			By("deploying test VM in customer VNet")
			// The jumpbox lands in the primary subnet, which is the subnet
			// carrying the route table, so it is subject to the same user-defined
			// route as the worker nodes will be. Its own CustomScript extension
			// fetches kubectl over the internet, so a broken appliance surfaces
			// here as a deployment failure before any cluster exists.
			vmName, vmDeployment, err := tc.DeployTestVM(ctx, TestArtifactsFS, *resourceGroup.Name, customerClusterName, clusterParams.VnetName, clusterParams.SubnetName)
			Expect(err).NotTo(HaveOccurred(),
				"failed to deploy test VM for routed-egress UDR verification — the jumpbox is in the subnet carrying the user-defined route and installs kubectl over the internet, so this most likely means the virtual appliance is not forwarding, not that the cluster path is broken")

			// Needed only by the egress harvest at the end of this spec: the
			// jumpbox shares the subnet with the worker nodes, so its own egress
			// is indistinguishable from theirs in the appliance's log unless the
			// harvest knows which source address to attribute to it.
			jumpboxPrivateIP, err := framework.GetOutputValueString(vmDeployment, "privateIP")
			Expect(err).NotTo(HaveOccurred(), "failed to get privateIP from the test VM deployment")

			By("verifying the virtual appliance itself forwards and NATs, before any cluster exists")
			// Separates the two failure modes that would otherwise be
			// indistinguishable at the end of this test. If the appliance's
			// CustomScript iptables setup did not apply, nodes will not reach
			// Ready later — which looks exactly like "UDR with a real route is
			// broken". Checking from the jumpbox first pins the appliance as
			// working (or not) while nothing else is in play.
			//
			// Not folded into the DeployTestVM assertion above because that one
			// only proves *some* egress worked; this proves egress left via the
			// appliance specifically, which is the property under test.
			//
			// Eventually rather than a single shot: the appliance's extension
			// completes during the customer-infra deployment, but boot and
			// extension sequencing are not something this test controls.
			var jumpboxEgressIP string
			Eventually(func(g Gomega) {
				output, runErr := framework.RunVMCommand(ctx, tc, *resourceGroup.Name, vmName,
					fmt.Sprintf("curl -s --max-time 15 %s", udrRoutedEgressCheckURL), 2*time.Minute)
				g.Expect(runErr).NotTo(HaveOccurred(), "failed to run the egress check on the jumpbox (output: %s)", output)
				jumpboxEgressIP = strings.TrimSpace(output)
				g.Expect(jumpboxEgressIP).To(Equal(clusterParams.UdrAppliancePublicIP),
					"jumpbox egress source IP %q does not match the virtual appliance public IP %q", jumpboxEgressIP, clusterParams.UdrAppliancePublicIP)
			}, 5*time.Minute, 20*time.Second).Should(Succeed(),
				"traffic from the primary subnet never egressed via the virtual appliance — the appliance or its route is broken, independently of anything the cluster does")
			GinkgoLogr.Info("Virtual appliance confirmed forwarding and NATing before cluster creation", "observedEgressIP", jumpboxEgressIP)

			By("creating the HCP cluster with UserDefinedRouting, private KAS, and private ingress")
			err = tc.CreateHCPClusterFromParam20260901(ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				clusterParams,
				nil,
				framework.ClusterCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create private HCP cluster %q with UserDefinedRouting and routed egress", customerClusterName)

			By("verifying outbound type, API visibility, and ingress type via ARM GET")
			hcpClient := tc.Get20260901ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient()
			cluster, err := hcpClient.Get(ctx, *resourceGroup.Name, customerClusterName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to get cluster %q to verify routed-egress UDR config", customerClusterName)
			Expect(cluster.Properties).ToNot(BeNil(), "cluster %q Properties was nil", customerClusterName)
			Expect(cluster.Properties.Platform).ToNot(BeNil(), "cluster %q Properties.Platform was nil", customerClusterName)
			Expect(cluster.Properties.Platform.OutboundType).ToNot(BeNil(), "cluster %q Properties.Platform.OutboundType was nil", customerClusterName)
			Expect(*cluster.Properties.Platform.OutboundType).To(Equal(hcpsdk20260901preview.OutboundType("UserDefinedRouting")),
				"cluster %q outbound type should be UserDefinedRouting", customerClusterName)
			Expect(cluster.Properties.API).ToNot(BeNil(), "cluster %q Properties.API was nil", customerClusterName)
			Expect(cluster.Properties.API.Visibility).ToNot(BeNil(), "cluster %q Properties.API.Visibility was nil", customerClusterName)
			Expect(*cluster.Properties.API.Visibility).To(Equal(hcpsdk20260901preview.VisibilityPrivate),
				"cluster %q API visibility should be Private", customerClusterName)
			Expect(cluster.Properties.Ingress).ToNot(BeNil(), "cluster %q Properties.Ingress was nil", customerClusterName)
			Expect(cluster.Properties.Ingress.Type).ToNot(BeNil(), "cluster %q Properties.Ingress.Type was nil", customerClusterName)
			Expect(*cluster.Properties.Ingress.Type).To(Equal(hcpsdk20260901preview.IngressTypePrivate),
				"cluster %q ingress type should be Private", customerClusterName)
			Expect(cluster.Properties.API.URL).ToNot(BeNil(), "cluster %q Properties.API.URL was nil", customerClusterName)
			apiURL := *cluster.Properties.API.URL
			GinkgoLogr.Info("Cluster created with UserDefinedRouting, private KAS, private ingress, and routed egress",
				"clusterName", customerClusterName, "apiURL", apiURL)

			By("verifying CS did not provision the LoadBalancer-outbound egress rule or egress IPs")
			// Same regression guard as the other UDR tests: egress working via
			// the appliance would look identical if CS regressed and also
			// created the LB outbound rule and its public IPs, so this is
			// asserted separately rather than inferred from egress succeeding.
			lbState, err := framework.GetNodeOutboundLoadBalancerState(ctx, tc, clusterParams.ManagedResourceGroupName)
			Expect(err).NotTo(HaveOccurred(), "failed to get node-outbound load balancer state in managed resource group %q", clusterParams.ManagedResourceGroupName)
			Expect(lbState.OutboundRuleCount).To(Equal(0),
				"expected zero outbound rules on the node-outbound load balancer under UserDefinedRouting, found %d", lbState.OutboundRuleCount)
			Expect(lbState.FrontendIPConfigCount).To(BeNumerically("<=", 1),
				"expected at most 1 frontend IP on the node-outbound load balancer under UserDefinedRouting, found %d", lbState.FrontendIPConfigCount)

			By("creating the node pool")
			nodePoolParams := framework.NewDefaultNodePoolParams20260901()
			nodePoolParams.ClusterName = customerClusterName
			nodePoolParams.NodePoolName = customerNodePoolName
			nodePoolParams.Replicas = int32(2)

			err = tc.CreateNodePoolFromParam20260901(ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				clusterParams.ManagedResourceGroupName,
				customerClusterName,
				nodePoolParams,
				framework.NodePoolCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create node pool %q for routed-egress UDR cluster %q",
				customerNodePoolName, customerClusterName)

			By("verifying the node NIC's effective default route is the user-defined route, not Azure's built-in one")
			// The gap-closing assertion. Runs after node pool creation because
			// it needs a VM-attached NIC in the managed resource group.
			effectiveRoute, err := framework.GetNodeEffectiveDefaultRoute(ctx, tc, clusterParams.ManagedResourceGroupName)
			Expect(err).NotTo(HaveOccurred(), "failed to read the effective default route on a node NIC in managed resource group %q", clusterParams.ManagedResourceGroupName)
			GinkgoLogr.Info("Observed effective default route on node NIC",
				"nic", effectiveRoute.NICName, "source", effectiveRoute.Source,
				"state", effectiveRoute.State, "nextHopType", effectiveRoute.NextHopType,
				"nextHopIPs", effectiveRoute.NextHopIPAddresses,
				"allDefaultRoutes", effectiveRoute.AllDefaultRoutes)
			Expect(effectiveRoute.State).To(Equal("Active"),
				"node NIC %q has no Active 0.0.0.0/0 route; all 0.0.0.0/0 routes Azure returned: %v",
				effectiveRoute.NICName, effectiveRoute.AllDefaultRoutes)
			Expect(effectiveRoute.Source).To(Equal("User"),
				"node NIC %q resolved 0.0.0.0/0 from source %q, expected %q — a Default source means the user-defined route is not in effect and the cluster is using Azure's built-in routing; all 0.0.0.0/0 routes Azure returned: %v",
				effectiveRoute.NICName, effectiveRoute.Source, "User", effectiveRoute.AllDefaultRoutes)
			Expect(effectiveRoute.NextHopType).To(Equal("VirtualAppliance"),
				"node NIC %q resolved 0.0.0.0/0 to next hop type %q, expected VirtualAppliance; all 0.0.0.0/0 routes Azure returned: %v",
				effectiveRoute.NICName, effectiveRoute.NextHopType, effectiveRoute.AllDefaultRoutes)
			Expect(effectiveRoute.NextHopIPAddresses).To(ContainElement(clusterParams.UdrApplianceNextHopIP),
				"node NIC %q resolved 0.0.0.0/0 to next hops %v, expected it to include the appliance address %q",
				effectiveRoute.NICName, effectiveRoute.NextHopIPAddresses, clusterParams.UdrApplianceNextHopIP)

			By("getting admin credentials for the cluster")
			adminRESTConfig, err := tc.GetAdminRESTConfigForHCPCluster20260901(
				ctx,
				tc.Get20260901ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient(),
				*resourceGroup.Name,
				customerClusterName,
				framework.GetAdminRESTConfigTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to get admin REST config for routed-egress UDR cluster %q", customerClusterName)

			kubeconfig, err := framework.GenerateKubeconfig(adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to generate kubeconfig from admin REST config")
			kubeconfigB64 := base64.StdEncoding.EncodeToString([]byte(kubeconfig))

			By("verifying KAS is reachable from VM inside the VNet via DNS")
			var lastKubectlErr error
			Eventually(func(g Gomega) {
				output, runErr := framework.RunKubectlOnVM(ctx, tc, *resourceGroup.Name, vmName, kubeconfigB64, "version", 2*time.Minute)
				if runErr != nil && (lastKubectlErr == nil || runErr.Error() != lastKubectlErr.Error()) {
					GinkgoLogr.Info("KAS not yet reachable from VM via DNS", "error", runErr, "output", output)
					lastKubectlErr = runErr
				}
				g.Expect(runErr).NotTo(HaveOccurred(),
					"kubectl version should succeed from VM via DNS-resolved private KAS (output: %s)", output)
			}, 5*time.Minute, 15*time.Second).Should(Succeed(),
				"KAS was never reachable from VM inside the VNet via DNS")

			By("verifying node pool nodes are Ready via VM")
			// Nodes cannot reach Ready without pulling images, and the route
			// under test is the only path off the subnet, so this is a real
			// end-to-end check of the appliance path rather than a formality.
			Eventually(func(g Gomega) {
				output, runErr := framework.RunKubectlOnVM(ctx, tc, *resourceGroup.Name, vmName, kubeconfigB64, "get nodes --no-headers", 2*time.Minute)
				g.Expect(runErr).NotTo(HaveOccurred(), "failed to get nodes via VM")
				var nodeLines []string
				for _, l := range strings.Split(strings.TrimSpace(output), "\n") {
					if strings.TrimSpace(l) != "" {
						nodeLines = append(nodeLines, l)
					}
				}
				g.Expect(nodeLines).To(HaveLen(2), "expected 2 nodes, got output: %s", output)
				for _, line := range nodeLines {
					g.Expect(line).To(ContainSubstring(" Ready "), "node not in Ready state: %s", line)
				}
			}, framework.NodePoolScalingTimeout, 30*time.Second).Should(Succeed(),
				"all 2 nodes should be Ready — if they are not, egress through the user-defined route to the appliance is not working")
			GinkgoLogr.Info("Node pool nodes Ready, which means image pulls succeeded through the user-defined route")

			By("verifying pod egress traffic leaves via the virtual appliance's public IP")
			// Same VM-relayed apply as cluster_create_udr_private.go, for the
			// same reason: this cluster's KAS is private, so the direct
			// client-go path used by verifiers.VerifyNATGatewayEgressIP cannot
			// reach it from the test runner. The explicit ServiceAccount avoids
			// racing the service-account controller's "default" account.
			egressServiceAccount := &corev1.ServiceAccount{
				TypeMeta: metav1.TypeMeta{
					Kind:       "ServiceAccount",
					APIVersion: "v1",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      udrRoutedEgressServiceAccount,
					Namespace: udrRoutedEgressNamespace,
				},
			}
			egressServiceAccountYAML, err := sigyaml.Marshal(egressServiceAccount)
			Expect(err).NotTo(HaveOccurred(), "failed to marshal routed-egress check service account")

			automountSAToken := false
			egressPod := &corev1.Pod{
				TypeMeta: metav1.TypeMeta{
					Kind:       "Pod",
					APIVersion: "v1",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      udrRoutedEgressPodName,
					Namespace: udrRoutedEgressNamespace,
				},
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					ServiceAccountName:           udrRoutedEgressServiceAccount,
					AutomountServiceAccountToken: &automountSAToken,
					Containers: []corev1.Container{{
						Name:    "egress-check",
						Image:   udrRoutedEgressImage,
						Command: []string{"busybox", "wget", "-qO-", udrRoutedEgressCheckURL},
					}},
				},
			}
			egressPodYAML, err := sigyaml.Marshal(egressPod)
			Expect(err).NotTo(HaveOccurred(), "failed to marshal routed-egress check pod")

			deployEgressPodCmd := fmt.Sprintf(
				"KUBECONFIG=$(mktemp) && "+
					"trap 'rm -f $KUBECONFIG' EXIT && "+
					"echo '%s' | base64 -d > $KUBECONFIG && "+
					"chmod 600 $KUBECONFIG && "+
					"kubectl --kubeconfig=$KUBECONFIG create namespace %s --dry-run=client -o yaml 2>/dev/null | kubectl --kubeconfig=$KUBECONFIG apply -f - 2>/dev/null && "+
					"echo '%s' | base64 -d | kubectl --kubeconfig=$KUBECONFIG apply -f - 2>/dev/null && "+
					"echo '%s' | base64 -d | kubectl --kubeconfig=$KUBECONFIG apply -f - 2>/dev/null",
				kubeconfigB64,
				udrRoutedEgressNamespace,
				base64.StdEncoding.EncodeToString(egressServiceAccountYAML),
				base64.StdEncoding.EncodeToString(egressPodYAML),
			)
			deployOutput, err := framework.RunVMCommand(ctx, tc, *resourceGroup.Name, vmName, deployEgressPodCmd, 2*time.Minute)
			Expect(err).NotTo(HaveOccurred(), "failed to deploy routed-egress check pod from VM (output: %s)", deployOutput)

			Eventually(func(g Gomega) {
				phase, runErr := framework.RunKubectlOnVM(ctx, tc, *resourceGroup.Name, vmName, kubeconfigB64,
					fmt.Sprintf("get pod -n %s %s -o jsonpath='{.status.phase}'", udrRoutedEgressNamespace, udrRoutedEgressPodName), 2*time.Minute)
				g.Expect(runErr).NotTo(HaveOccurred(), "failed to get routed-egress check pod status via VM")
				g.Expect(strings.TrimSpace(phase)).To(Equal("Succeeded"),
					"routed-egress check pod phase is %q, expected Succeeded", strings.TrimSpace(phase))
			}, framework.NATGatewayEgressVerifyTimeout, 15*time.Second).Should(Succeed(),
				"routed-egress check pod never reached Succeeded")

			observedIPOutput, err := framework.RunKubectlOnVM(ctx, tc, *resourceGroup.Name, vmName, kubeconfigB64,
				fmt.Sprintf("logs -n %s %s", udrRoutedEgressNamespace, udrRoutedEgressPodName), 2*time.Minute)
			Expect(err).NotTo(HaveOccurred(), "failed to get routed-egress check pod logs via VM")
			observedIP := strings.TrimSpace(observedIPOutput)
			Expect(observedIP).To(Equal(clusterParams.UdrAppliancePublicIP),
				"pod egress source IP %q does not match the UDR virtual appliance public IP %q for cluster %q — traffic did not traverse the user-defined route",
				observedIP, clusterParams.UdrAppliancePublicIP, customerClusterName)
			GinkgoLogr.Info("Confirmed pod egress traffic leaves via the user-defined route to the virtual appliance", "ip", observedIP)

			By("harvesting the set of egress destinations the cluster reached through the appliance")
			harvestApplianceEgressDestinations(ctx, tc, *resourceGroup.Name, clusterParams.UdrApplianceVmName, jumpboxPrivateIP, tc.LogDirPath)
		},
	)
})

// harvestApplianceEgressDestinations collects the deduplicated set of
// destinations the cluster contacted through the virtual appliance and writes
// it to the spec's artifact directory as udr-egress/destinations.txt.
//
// This is the Phase A discovery capture: ARO-HCP documents no required-egress
// list for customer worker nodes (docs/ingress-egress.md covers only the
// service and management clusters), so a customer placing a default-deny
// firewall at the next hop has nothing to configure it from. This output is
// that list.
//
// Destinations are IP/port and cannot be FQDNs: nodes resolve through
// 168.63.129.16, which is exempt from user-defined routes, so DNS never
// traverses the appliance.
//
// Three columns exist because the first capture (job 2130381530898370560)
// could not be read as a required-egress list without them:
//
//   - origin/src — the jumpbox shares the subnet with the worker nodes, so the
//     appliance logs its egress too. That run's output contained
//     api.snapcraft.io and entropy.ubuntu.com, which are the Ubuntu jumpbox and
//     have nothing to do with ARO-HCP, and nothing in the file could tell them
//     apart from node traffic.
//   - first/last — that run also logged 38 flows to the cluster service CIDR
//     (172.30.0.0/16), which the appliance cannot deliver. Whether that is
//     transient pre-programming leakage at node boot or a standing misroute is
//     decided by whether those flows cluster at node registration or recur
//     across the window.
//
// Every failure is logged, never asserted. The subject of this spec is
// routing; a harvest problem must not be reported as a routing problem.
func harvestApplianceEgressDestinations(ctx context.Context, tc interface {
	SubscriptionID(ctx context.Context) (string, error)
	AzureCredential() (azcore.TokenCredential, error)
}, resourceGroup, applianceVM, jumpboxIP, logDir string) {
	if applianceVM == "" || logDir == "" {
		GinkgoLogr.Info("Skipping appliance egress harvest", "applianceVM", applianceVM, "logDir", logDir)
		return
	}
	// The address is interpolated into a shell command. It comes from an ARM
	// deployment output, but validating it keeps that from being load-bearing.
	if net.ParseIP(jumpboxIP) == nil {
		GinkgoLogr.Info("Skipping appliance egress harvest: jumpbox private IP is not an IP address", "jumpboxIP", jumpboxIP)
		return
	}

	// Emits "<count> <origin> <src> <proto> <dst> <dport> <first> <last>" per
	// unique flow, most frequent first. ICMP has no DPT and is intentionally
	// dropped.
	const harvestAwk = `
{
  ts = $1; src = ""; dst = ""; proto = ""; dpt = "";
  for (i = 2; i <= NF; i++) {
    if      (substr($i, 1, 4) == "SRC=")   src   = substr($i, 5);
    else if (substr($i, 1, 4) == "DST=")   dst   = substr($i, 5);
    else if (substr($i, 1, 6) == "PROTO=") proto = substr($i, 7);
    else if (substr($i, 1, 4) == "DPT=")   dpt   = substr($i, 5);
  }
  if (dpt == "") next;
  k = src " " proto " " dst " " dpt;
  n[k]++;
  if (!(k in first)) first[k] = ts;
  last[k] = ts;
}
END {
  for (k in n) {
    split(k, f, " ");
    printf "%d %s %s %s %s\n", n[k], (f[1] == jb ? "jumpbox" : "node"), k, first[k], last[k];
  }
}`
	// gzip+base64 rather than plain text because Azure's Run Command caps
	// instanceView.Output at 4096 bytes and keeps the *tail*. Job
	// 2130418682310955008 returned exactly 4095 bytes beginning mid-row: the
	// rows sorted first — the highest-volume destinations, the ones that matter
	// most — were the ones silently discarded. Compression buys roughly 6x on
	// output this repetitive, and converts any remaining overflow into a gzip
	// decode error below instead of a plausible-looking short file.
	harvestCmd := `journalctl -k --no-pager -o short-iso 2>/dev/null | grep -F 'UDR-EGRESS' | awk -v jb='` +
		jumpboxIP + `' '` + harvestAwk + `' | sort -rn | gzip -9 | base64 -w0`

	encoded, err := framework.RunVMCommand(ctx, tc, resourceGroup, applianceVM, harvestCmd, 3*time.Minute)
	if err != nil {
		GinkgoLogr.Error(err, "Failed to harvest egress destinations from the appliance", "applianceVM", applianceVM)
		return
	}
	output, err := decodeHarvest(encoded)
	if err != nil {
		GinkgoLogr.Error(err, "Failed to decode the harvested egress destinations", "encodedBytes", len(strings.TrimSpace(encoded)))
		return
	}

	directory := filepath.Join(logDir, "udr-egress")
	if err := os.MkdirAll(directory, 0700); err != nil {
		GinkgoLogr.Error(err, "Failed to create egress harvest directory", "directory", directory)
		return
	}
	// The header is written here rather than echoed on the appliance so the
	// row count logged below stays exact. It exists because this file will be
	// read by people who did not run the test, and every caveat it states has
	// already been violated once in interpretation.
	header := fmt.Sprintf(
		"# Egress observed by the UDR virtual appliance: new flows only, from subnet-local sources.\n"+
			"# NOT a required-egress list. It covers one cluster's lifetime up to this point in the\n"+
			"# spec, so anything periodic with an interval longer than that window is absent. It covers\n"+
			"# worker-node egress only — the hosted control plane runs on the management cluster and\n"+
			"# never traverses this appliance. Addresses are environment-specific (CI ACR, CI region).\n"+
			"# origin=jumpbox is the e2e test VM at %s sharing the subnet; that traffic is not the cluster's.\n"+
			"# IP/port only, never FQDN: nodes resolve via 168.63.129.16, which is exempt from user-defined routes.\n"+
			"# count origin src proto dst dport first_seen last_seen\n",
		jumpboxIP)
	path := filepath.Join(directory, "destinations.txt")
	if err := os.WriteFile(path, []byte(header+output), 0600); err != nil {
		GinkgoLogr.Error(err, "Failed to write egress destinations", "path", path)
		return
	}
	GinkgoLogr.Info("Wrote appliance egress destinations",
		"path", path, "uniqueFlows", len(strings.Split(strings.TrimSpace(output), "\n")))
}

// decodeHarvest reverses the appliance-side `gzip -9 | base64 -w0`. A gzip
// error here means the Run Command output hit Azure's 4096-byte cap again and
// the payload arrived with its front missing, so say that rather than leaving
// the caller to guess.
func decodeHarvest(encoded string) (string, error) {
	compressed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return "", fmt.Errorf("harvest output is not valid base64, most likely truncated by Azure's 4096-byte Run Command output cap: %w", err)
	}
	reader, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return "", fmt.Errorf("harvest output is not a valid gzip stream, most likely truncated by Azure's 4096-byte Run Command output cap: %w", err)
	}
	defer reader.Close()
	plain, err := io.ReadAll(reader)
	if err != nil {
		return "", fmt.Errorf("harvest gzip stream ended early, most likely truncated by Azure's 4096-byte Run Command output cap: %w", err)
	}
	return string(plain), nil
}
