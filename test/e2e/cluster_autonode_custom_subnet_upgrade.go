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
	"net/http"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"

	hcpsdk20270201 "github.com/Azure/ARO-HCP/test/sdk/v20270201/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
	"github.com/Azure/ARO-HCP/test/util/verifiers"
)

var _ = Describe("Customer", func() {
	It("should provision an autonode node on a custom subnet and upgrade it through the NodeClass when the channel serves an upgrade pair",
		labels.RequireNothing, labels.Medium, labels.Slow, labels.Positive, labels.AroRpApiCompatible, labels.CreateCluster,
		labels.DevelopmentOnly,
		labels.MIContainers(1),
		func(ctx context.Context) {
			tc := framework.NewTestContext()

			skipUnlessAPI20270201Deployed(ctx, tc.Get20270201ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient())

			By("resolving the upgrade pair from the channel graph")
			channelGroup := framework.DefaultOpenshiftChannelGroup()
			initial, target, unavailable := framework.ResolveKarpenterUpgradePair(ctx, http.DefaultTransport.RoundTrip, nil, channelGroup, autoNodeTestOpenshiftVersion)
			// Run only the subnet checks if the channel has no upgrade pair.
			if unavailable != nil && (target == "" || !framework.IsKarpenterUpgradePairAbsent(unavailable)) {
				Fail(fmt.Sprintf("failed to resolve the AutoNode upgrade pair on %s-%s: %v", channelGroup, autoNodeTestOpenshiftVersion, unavailable))
			}
			pairExists := unavailable == nil
			clusterName := "autonode-subnet-" + strings.ReplaceAll(autoNodeTestOpenshiftVersion, ".", "")
			if pairExists {
				clusterName = "autonode-subnet-upg-" + strings.ReplaceAll(initial, ".", "") + "-" + strings.ReplaceAll(target, ".", "")
			} else {
				AddReportEntry("upgrade-leg", fmt.Sprintf("not exercised: channel %s-%s serves no upgrade pair: %v", channelGroup, autoNodeTestOpenshiftVersion, unavailable))
				GinkgoLogr.Info("NodeClass upgrade unavailable; running the custom-subnet scenario without the upgrade leg",
					"channel", channelGroup+"-"+autoNodeTestOpenshiftVersion, "reason", unavailable)
			}

			By("creating cluster parameters for the selected shape")
			clusterParams := framework.NewClusterParams20270201WithVersion(target)
			nodePoolParams := framework.NewNodePoolParams20270201WithoutVersion()
			nodePoolParams.ChannelGroup = channelGroup
			clusterParams.ClusterName = clusterName
			// The served 4.22 payload predates OCPBUGS-131839; see
			// cluster_autonode.go for the override rationale.
			applyAutoNodeCPOImage(clusterParams)
			clusterParams.AutoNodeMode = to.Ptr(hcpsdk20270201.AutoNodeModeEnabled)

			if tc.UsePooledIdentities() {
				err := tc.AssignIdentityContainers(ctx, 1, framework.IdentityContainerAssignmentRetryInterval)
				Expect(err).NotTo(HaveOccurred(), "failed to assign pooled identity containers")
			}

			By("creating a resource group")
			resourceGroup, err := tc.NewResourceGroup(ctx, "autonode-subnet", tc.Location())
			Expect(err).NotTo(HaveOccurred(), "failed to create the resource group for the AutoNode custom subnet test")

			managedResourceGroupName := framework.SuffixName(*resourceGroup.Name, "-managed", 64)
			clusterParams.ManagedResourceGroupName = managedResourceGroupName

			By("creating customer resources")
			clusterParams, err = tc.CreateClusterCustomerResources20270201(ctx,
				resourceGroup,
				clusterParams,
				map[string]any{},
				TestArtifactsFS,
				framework.RBACScopeResourceGroup,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create customer resources for the AutoNode custom subnet test")

			By("creating a separate customer subnet in the cluster VNet")
			networkFactory, err := tc.GetARMNetworkClientFactory(ctx)
			Expect(err).NotTo(HaveOccurred(), "failed to create the Azure network client for the custom subnet")
			// customer-infra.json reserves 10.0.0.0/24 and 10.0.1.0/24.
			// This subnet stays inside its 10.0.0.0/16 VNet and machine CIDR.
			// TestContext removes the subnet with the customer resource group.
			subnetID, err := framework.CreateKarpenterSubnet(ctx, networkFactory,
				clusterParams.SubnetResourceID, "autonode-custom-subnet", "10.0.2.0/24", clusterParams.NsgResourceID)
			Expect(err).NotTo(HaveOccurred(), "failed to create the custom subnet in the cluster VNet")
			Expect(strings.EqualFold(subnetID, clusterParams.SubnetResourceID)).To(BeFalse(),
				"custom subnet %q must differ from cluster default subnet %q", subnetID, clusterParams.SubnetResourceID)

			By("verifying the autonode data-plane operator identity was provisioned")
			validateAutoNodeIdentity20270201(clusterParams.UserAssignedIdentitiesProfile)

			By("creating the HCP cluster with AutoNode enabled")
			err = tc.CreateHCPClusterFromParam20270201(ctx, GinkgoLogr, *resourceGroup.Name, clusterParams, nil, framework.ClusterCreationTimeout)
			Expect(err).NotTo(HaveOccurred(), "failed to create the HCP cluster for the AutoNode custom subnet test")

			By("verifying the typed AutoNode field round-trips on the created cluster")
			validateAutoNodeEnabled20270201(ctx, tc.Get20270201ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient(), *resourceGroup.Name, clusterName, tc.SubscriptionID)

			By("getting admin REST config")
			adminRESTConfig, err := tc.GetAdminRESTConfigForHCPCluster20270201(ctx, tc.Get20270201ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient(), *resourceGroup.Name, clusterName, framework.GetAdminRESTConfigTimeout)
			Expect(err).NotTo(HaveOccurred(), "failed to get admin REST config for HCP cluster %s", clusterName)

			if pairExists {
				adminRESTConfig.QPS = 50
				adminRESTConfig.Burst = 100
			}
			By("verifying the cluster is available with AutoNode enabled")
			err = verifiers.VerifyHCPCluster(ctx, adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to verify HCP cluster %s is available", clusterName)

			By("creating two regular workers for cluster services and node drain")
			nodePoolParams.ClusterName = clusterName
			nodePoolParams.NodePoolName = "workers"
			nodePoolParams.OpenshiftVersionId = resolveAutoNodeWorkerVersion(ctx, adminRESTConfig, clusterName)
			if pairExists {
				Expect(nodePoolParams.OpenshiftVersionId).To(Equal(target), "expected the control plane to finish installing %s before the upgrade", target)
			}
			nodePoolParams.Replicas = autoNodeRegularWorkerReplicas
			err = tc.CreateNodePoolFromParam20270201(ctx, GinkgoLogr, *resourceGroup.Name, managedResourceGroupName, clusterName, nodePoolParams, framework.NodePoolCreationTimeout)
			Expect(err).NotTo(HaveOccurred(), "failed to create the regular workers for HCP cluster %s", clusterName)

			if pairExists {
				err = verifiers.VerifyNodesReady().Verify(ctx, adminRESTConfig)
				Expect(err).NotTo(HaveOccurred(), "regular workers must be Ready before Karpenter provisioning")
			}

			By("checking that no Karpenter node exists before the NodeClass carries the custom subnet")
			// The node must start on the custom subnet. A node that already exists
			// would make the subnet a change to a running NodeClass, and the check
			// below could then describe a replacement instead of the first node.
			kubeClient, err := kubernetes.NewForConfig(adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to create the Kubernetes client for the node subnet check")
			existing, err := kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: framework.KarpenterNodePoolLabel})
			Expect(err).NotTo(HaveOccurred(), "failed to list Karpenter nodes before the custom subnet NodeClass")
			Expect(existing.Items).To(BeEmpty(), "expected no Karpenter node before the NodeClass is created with the custom subnet, observed %d", len(existing.Items))

			By("provisioning a Karpenter node on the custom subnet")
			options := karpenterRunOptions{
				nodeClassOptions: []framework.OpenShiftAzureNodeClassOption{framework.WithNodeClassVNetSubnetID(subnetID)},
			}
			if pairExists {
				options.nodeClassOptions = append(options.nodeClassOptions, framework.WithNodeClassVersion(initial))
			}
			run := provisionKarpenterNode(ctx, adminRESTConfig, clusterName, options)
			// The workload node names are continuity evidence for the upgrade:
			// the pressure workload must keep running across the NodeClass
			// change. They are not a pool census: unrelated guest pods can
			// also drive capacity through the untainted NodePool, so the pool
			// may hold more nodes.
			oldNodeNames := run.nodeNames

			By("verifying the NodeClass carries the requested custom subnet")
			classSubnetID, err := framework.GetOpenShiftAzureNodeClassVNetSubnetID(ctx, adminRESTConfig, run.resourceName)
			Expect(err).NotTo(HaveOccurred(), "failed to read spec.vnetSubnetID from the OpenShiftAzureNodeClass %q", run.resourceName)
			Expect(strings.EqualFold(classSubnetID, subnetID)).To(BeTrue(),
				"NodeClass %q spec.vnetSubnetID %q must record the created custom subnet %q", run.resourceName, classSubnetID, subnetID)
			if pairExists {
				By("verifying the initial NodeClass version and checking the workload nodes are undisrupted")
				err = verifiers.VerifyKarpenterNodeClassVersion(run.resourceName, initial, verifiers.NodeClassUpgradeEvidence{}, 5*time.Minute).Verify(ctx, adminRESTConfig)
				Expect(err).NotTo(HaveOccurred(), "expected a Ready NodeClass and healthy nodes at %s", initial)
				err = verifiers.VerifyKarpenterNodesUndisrupted("the NodeClass version change", oldNodeNames...).Verify(ctx, adminRESTConfig)
				Expect(err).NotTo(HaveOccurred(), "the workload nodes must remain intact before the version change")
			}

			computeFactory, err := tc.GetARMComputeClientFactory(ctx)
			Expect(err).NotTo(HaveOccurred(), "failed to create the Azure compute client for the subnet check")
			checkNIC := func(node *corev1.Node) {
				GinkgoHelper()
				nic, err := framework.ResolveNodePrimaryNIC(ctx, computeFactory, networkFactory, node)
				Expect(err).NotTo(HaveOccurred(), "failed to resolve the primary NIC for node %q (uid %s)", node.Name, node.UID)
				err = framework.CheckKarpenterNICSubnet(nic, subnetID)
				Expect(err).NotTo(HaveOccurred(), "node %q (uid %s) must use custom subnet %q", node.Name, node.UID, subnetID)
			}
			checkPoolNICs := func() {
				GinkgoHelper()
				var poolNodes *corev1.NodeList
				Eventually(ctx, func(g Gomega, ctx context.Context) {
					nodes, err := kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: framework.KarpenterNodePoolLabel + "=" + run.resourceName})
					g.Expect(err).NotTo(HaveOccurred(), "failed to list nodes of Karpenter NodePool %q for the subnet check", run.resourceName)
					g.Expect(nodes.Items).NotTo(BeEmpty(), "expected at least one node in Karpenter NodePool %q for the subnet check", run.resourceName)
					for i := range nodes.Items {
						node := &nodes.Items[i]
						g.Expect(node.Spec.ProviderID).NotTo(BeEmpty(), "expected node %q (uid %s) in Karpenter NodePool %q to have a provider ID", node.Name, node.UID, run.resourceName)
					}
					poolNodes = nodes
				}, framework.KarpenterNodeProvisioningTimeout, verifiers.DefaultPollInterval).Should(Succeed(), "expected a nonempty Karpenter NodePool %q with a provider ID on every node before checking NIC subnets", run.resourceName)
				for i := range poolNodes.Items {
					node := &poolNodes.Items[i]
					GinkgoLogr.Info("Checking the pool node's Azure NIC subnet", "pool", run.resourceName, "node", node.Name,
						"uid", node.UID, "kubeletVersion", node.Status.NodeInfo.KubeletVersion, "providerID", node.Spec.ProviderID)
					checkNIC(node)
				}
			}
			By("checking every pool node's primary Azure NIC is attached to the custom subnet")
			checkPoolNICs()
			if !pairExists {
				return
			}

			By("capturing the NodeClass drift state and the pool node census before the version change")
			// Karpenter replaces a node when the NodeClaim hash differs from the
			// AKSNodeClass hash. Capture both, so the check after the change can
			// prove that the drift source moved. The census records every pool
			// node, not only the workload nodes: the version change must remove
			// them all.
			upgradeState, err := verifiers.CaptureNodeClassUpgradeState(ctx, adminRESTConfig, run.resourceName)
			Expect(err).NotTo(HaveOccurred(), "failed to capture the NodeClass drift state before the version change")
			Expect(upgradeState.NodeClassHash).NotTo(BeEmpty(), "the AKSNodeClass must carry the %s annotation before the version change", "karpenter.azure.com/aksnodeclass-hash")
			Expect(upgradeState.NodeClaimNames).NotTo(BeEmpty(), "expected at least one NodeClaim before the version change")
			Expect(upgradeState.NodeNames).NotTo(BeEmpty(), "expected the pool census to record at least one node before the version change")
			for _, workloadNode := range oldNodeNames {
				Expect(upgradeState.NodeNames).To(ContainElement(workloadNode),
					"workload node %q disappeared from NodePool %q before the version change; the upgrade baseline never replaces missing workload evidence with a fresh binding", workloadNode, run.resourceName)
			}

			By(fmt.Sprintf("changing only NodeClass spec.version from %s to %s", initial, target))
			err = framework.UpdateOpenShiftAzureNodeClassVersion(ctx, adminRESTConfig, run.resourceName, target)
			Expect(err).NotTo(HaveOccurred(), "failed to set NodeClass %q spec.version to %s", run.resourceName, target)

			By("waiting for the old node to disappear and replacement nodes to report the target NodeClass version")
			// Allow 25 minutes for provisioning and 10 for drain and deletion.
			// The shared 45-minute upgrade budget also allows time for drift detection.
			evidence := verifiers.NodeClassUpgradeEvidence{
				// Every node in the pre-change census must leave the pool: the
				// drift replaces the whole pool, including nodes that
				// unrelated guest pods requested.
				PreviousNodeNames:      upgradeState.NodeNames,
				PreviousNodeClaimNames: upgradeState.NodeClaimNames,
				PreviousNodeClassHash:  upgradeState.NodeClassHash,
			}
			upgradeErr := verifiers.VerifyKarpenterNodeClassVersion(run.resourceName, target, evidence, framework.NodePoolVersionUpgradeTimeout).Verify(ctx, adminRESTConfig)
			Expect(upgradeErr).NotTo(HaveOccurred(), "failed to replace old Karpenter nodes and reach OpenShift %s after the NodeClass version change", target)

			By("verifying the existing workload runs on a replacement pool node")
			Eventually(ctx, func(g Gomega, ctx context.Context) {
				pods, err := kubeClient.CoreV1().Pods(run.workloadNamespace).List(ctx, metav1.ListOptions{LabelSelector: "app=" + run.workloadName})
				g.Expect(err).NotTo(HaveOccurred(), "failed to list workload pods after the NodeClass upgrade")
				g.Expect(pods.Items).To(HaveLen(1), "expected one workload pod after node replacement")
				pod := &pods.Items[0]
				g.Expect(pod.Status.Phase).To(Equal(corev1.PodRunning), "expected workload pod %q to run after node replacement", pod.Name)
				g.Expect(pod.Spec.NodeName).NotTo(BeEmpty(), "expected workload pod %q to have a replacement node", pod.Name)
				g.Expect(upgradeState.NodeNames).NotTo(ContainElement(pod.Spec.NodeName), "expected workload pod %q to leave the pre-change pool nodes %v", pod.Name, upgradeState.NodeNames)
				node, err := kubeClient.CoreV1().Nodes().Get(ctx, pod.Spec.NodeName, metav1.GetOptions{})
				g.Expect(err).NotTo(HaveOccurred(), "failed to get the workload's replacement node %q", pod.Spec.NodeName)
				g.Expect(node.Labels[framework.KarpenterNodePoolLabel]).To(Equal(run.resourceName), "expected the workload to stay on the test Karpenter NodePool")
			}, 5*time.Minute, verifiers.DefaultPollInterval).Should(Succeed(), "the workload did not run on a replacement Karpenter node")

			GinkgoLogr.Info("NodeClass upgrade completed", "initial", initial, "target", target)
		})
})
