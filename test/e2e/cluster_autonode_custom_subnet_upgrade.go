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
	It("should be able to provision a Karpenter node on a custom subnet and upgrade the Karpenter node through the nodeclass",
		labels.RequireNothing, labels.Medium, labels.Slow, labels.Positive, labels.AroRpApiCompatible, labels.CreateCluster,
		labels.MIContainers(1),
		func(ctx context.Context) {
			tc := framework.NewTestContext()

			By("checking that the v20270201 API is deployed before creating Azure resources")
			apiDeployed, probeErr := framework.IsAPI20270201Deployed(ctx, tc.Get20270201ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient())
			Expect(probeErr).NotTo(HaveOccurred(), "failed to probe the v20270201 API")
			if !apiDeployed {
				if time.Now().Before(framework.V20270201DeploymentDeadline) {
					Skip(fmt.Sprintf("v20270201 API not yet deployed; skipping until %s", framework.V20270201DeploymentDeadline.Format(time.RFC3339)))
				}
				Fail(fmt.Sprintf("v20270201 API still not deployed as of %s deadline", framework.V20270201DeploymentDeadline.Format(time.RFC3339)))
			}

			By("resolving the upgrade pair from the channel graph")
			channelGroup := framework.DefaultOpenshiftChannelGroup()
			pair, err := framework.ResolveKarpenterUpgradePair(ctx, http.DefaultTransport.RoundTrip, nil, channelGroup, autoNodeTestOpenshiftVersion)
			Expect(err).NotTo(HaveOccurred(), "failed to select the NodeClass upgrade shape for %s-%s", channelGroup, autoNodeTestOpenshiftVersion)
			pairExists := pair.Unavailable == nil
			clusterName, version := "autonode-subnet-422", autoNodeTestOpenshiftVersion
			if pairExists {
				version = pair.Target
				clusterName = "autonode-subnet-upg-" + strings.ReplaceAll(pair.Initial, ".", "") + "-" + strings.ReplaceAll(pair.Target, ".", "")
			} else {
				Expect(pair.WriteOutcome(GinkgoWriter)).To(Succeed(), "failed to record why the upgrade is unavailable")
			}

			By("creating cluster parameters for the selected shape")
			clusterParams := framework.NewClusterParams20270201WithVersion(version)
			nodePoolParams := framework.NewNodePoolParams20270201WithoutVersion()
			if pairExists {
				clusterParams.ChannelGroup = channelGroup
				nodePoolParams.ChannelGroup = channelGroup
			}
			clusterParams.ClusterName = clusterName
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
				Expect(nodePoolParams.OpenshiftVersionId).To(Equal(pair.Target), "expected the control plane to finish installing %s before the upgrade", pair.Target)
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
				options.nodeClassOptions = append(options.nodeClassOptions, framework.WithNodeClassVersion(pair.Initial))
			}
			run := provisionKarpenterNode(ctx, adminRESTConfig, clusterName, options)
			By("verifying the workload runs on exactly one Karpenter node")
			oldNodeNames := run.nodeNames
			Expect(oldNodeNames).To(HaveLen(1), "expected exactly one workload node before the subnet check")
			if pairExists {
				By("verifying the initial NodeClass version and checking the node is undisrupted")
				err = verifiers.VerifyKarpenterNodeClassVersion(run.resourceName, pair.Initial, verifiers.NodeClassUpgradeEvidence{}, 5*time.Minute).Verify(ctx, adminRESTConfig)
				Expect(err).NotTo(HaveOccurred(), "expected a Ready NodeClass and healthy nodes at %s", pair.Initial)
				err = verifiers.VerifyKarpenterNodesUndisrupted("the NodeClass version change", oldNodeNames...).Verify(ctx, adminRESTConfig)
				Expect(err).NotTo(HaveOccurred(), "the initial node must remain intact before the version change")
			}

			By("checking the initial node's Azure NIC is attached to the custom subnet")
			oldNode, err := kubeClient.CoreV1().Nodes().Get(ctx, oldNodeNames[0], metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred(), "failed to get initial Karpenter node %q", oldNodeNames[0])
			if pairExists {
				GinkgoLogr.Info("Captured the initial Karpenter node", "name", oldNode.Name, "uid", oldNode.UID,
					"kubeletVersion", oldNode.Status.NodeInfo.KubeletVersion, "providerID", oldNode.Spec.ProviderID)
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
			checkNIC(oldNode)
			if !pairExists {
				return
			}

			By("capturing the NodeClass drift state before the version change")
			// Karpenter replaces a node when the NodeClaim hash differs from the
			// AKSNodeClass hash. Capture both, so the check after the change can
			// prove that the drift source moved.
			upgradeState, err := verifiers.CaptureNodeClassUpgradeState(ctx, adminRESTConfig, run.resourceName)
			Expect(err).NotTo(HaveOccurred(), "failed to capture the NodeClass drift state before the version change")
			Expect(upgradeState.NodeClassHash).NotTo(BeEmpty(), "the AKSNodeClass must carry the %s annotation before the version change", "karpenter.azure.com/aksnodeclass-hash")
			Expect(upgradeState.NodeClaimNames).NotTo(BeEmpty(), "expected at least one NodeClaim before the version change")

			// Replacement nodes need the same CSR workaround as the initial node.
			csrApproverCtx, stopCSRApprover := context.WithCancel(ctx)
			csrApproverDone := make(chan struct{})
			var csrApproverErr error
			go func() {
				defer close(csrApproverDone)
				_, csrApproverErr = framework.RunKarpenterNodeCSRApprover(csrApproverCtx, adminRESTConfig, 10*time.Second)
			}()
			DeferCleanup(func() {
				stopCSRApprover()
				<-csrApproverDone
			})

			By(fmt.Sprintf("changing only NodeClass spec.version from %s to %s", pair.Initial, pair.Target))
			err = framework.UpdateOpenShiftAzureNodeClassVersion(ctx, adminRESTConfig, run.resourceName, pair.Target)
			Expect(err).NotTo(HaveOccurred(), "failed to set NodeClass %q spec.version to %s", run.resourceName, pair.Target)

			By("waiting for the old node to disappear and replacement nodes to report the target NodeClass version")
			// Allow 25 minutes for provisioning and 10 for drain and deletion.
			// The shared 45-minute upgrade budget also allows time for drift detection.
			evidence := verifiers.NodeClassUpgradeEvidence{
				PreviousNodeNames:      oldNodeNames,
				PreviousNodeClaimNames: upgradeState.NodeClaimNames,
				PreviousNodeClassHash:  upgradeState.NodeClassHash,
			}
			upgradeErr := verifiers.VerifyKarpenterNodeClassVersion(run.resourceName, pair.Target, evidence, framework.NodePoolVersionUpgradeTimeout).Verify(ctx, adminRESTConfig)
			stopCSRApprover()
			<-csrApproverDone
			Expect(csrApproverErr).NotTo(HaveOccurred(), "failed to approve replacement node CSRs")
			Expect(upgradeErr).NotTo(HaveOccurred(), "failed to replace old Karpenter nodes and reach OpenShift %s after the NodeClass version change", pair.Target)

			By("verifying the existing workload runs on a replacement node")
			var replacement *corev1.Node
			Eventually(ctx, func(g Gomega, ctx context.Context) {
				pods, err := kubeClient.CoreV1().Pods(run.workloadNamespace).List(ctx, metav1.ListOptions{LabelSelector: "app=" + run.workloadName})
				g.Expect(err).NotTo(HaveOccurred(), "failed to list workload pods after the NodeClass upgrade")
				g.Expect(pods.Items).To(HaveLen(1), "expected one workload pod after node replacement")
				pod := &pods.Items[0]
				g.Expect(pod.Status.Phase).To(Equal(corev1.PodRunning), "expected workload pod %q to run after node replacement", pod.Name)
				g.Expect(pod.Spec.NodeName).NotTo(BeEmpty(), "expected workload pod %q to have a replacement node", pod.Name)
				g.Expect(oldNodeNames).NotTo(ContainElement(pod.Spec.NodeName), "expected workload pod %q to leave the old node", pod.Name)
				node, err := kubeClient.CoreV1().Nodes().Get(ctx, pod.Spec.NodeName, metav1.GetOptions{})
				g.Expect(err).NotTo(HaveOccurred(), "failed to get replacement node %q for the workload", pod.Spec.NodeName)
				g.Expect(node.Labels[framework.KarpenterNodePoolLabel]).To(Equal(run.resourceName), "expected the workload to stay on the test Karpenter NodePool")
				replacement = node
			}, 5*time.Minute, verifiers.DefaultPollInterval).Should(Succeed(), "the workload did not run on a replacement Karpenter node")

			By("checking the replacement node's Azure NIC is attached to the custom subnet")
			checkNIC(replacement)
			By("verifying a web app is served from the upgraded cluster")
			// The serving pod cannot be pinned to the replacement node:
			// DeploySampleApp drops its nodeSelector parameter (an upstream
			// yaml/v2 decoding bug). The workload check above already proves
			// that the replacement node runs the pinned workload. This check
			// proves that the cluster still serves apps after the upgrade.
			err = verifiers.VerifySimpleWebApp().Verify(ctx, adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to serve an app from the upgraded cluster")
			Expect(pair.WriteOutcome(GinkgoWriter)).To(Succeed(), "failed to record the completed NodeClass upgrade")
		})
})
