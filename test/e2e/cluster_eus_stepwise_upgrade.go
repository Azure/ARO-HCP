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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/blang/semver/v4"

	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/kubernetes"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	clusterversion "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/version"
	hcpsdk20240610preview "github.com/Azure/ARO-HCP/test/sdk/v20240610preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
	"github.com/Azure/ARO-HCP/test/util/timing"
	"github.com/Azure/ARO-HCP/test/util/verifiers"
)

var _ = Describe("Customer", func() {
	It("should install an eus cluster, add a node pool, then upgrade both through the bridge minor",
		labels.RequireNothing,
		labels.High,
		labels.Positive,
		labels.AroRpApiCompatible,
		labels.MIContainers(1),
		labels.StartPriority(60),
		func(ctx context.Context) {
			const channelGroup = metadataapi.ChannelGroupEus
			offset := clusterversion.GetZStreamOffset(channelGroup)
			// eus spans even minors; a 4.20 cluster requesting 4.22 must walk through 4.21.
			const installMinor = "4.20"
			const bridgeMinor = "4.21"
			const targetMinor = "4.22"

			resolvedVersions := map[string]semver.Version{}
			for _, minorLine := range []string{installMinor, targetMinor} {
				desiredVersion, err := framework.SelectControlPlaneVersion(ctx, http.DefaultTransport.RoundTrip, nil, fmt.Sprintf("%s-%s", channelGroup, minorLine), offset)
				if err != nil {
					Expect(framework.IsReleaseAbsenceError(err)).To(BeTrue(), fmt.Sprintf("failed to resolve %s-%s channel: %v", channelGroup, minorLine, err))
					Skip(fmt.Sprintf("no eus version resolved for %s-%s; skipping stepwise upgrade", channelGroup, minorLine))
				}
				if desiredVersion == nil {
					Skip(fmt.Sprintf("no eus version resolved for %s-%s; skipping stepwise upgrade", channelGroup, minorLine))
				}
				resolvedVersions[minorLine] = metadataapi.Must(semver.ParseTolerant(desiredVersion.Version))
			}
			// eus channels publish only even minors, so the bridge (4.21) exists only inside the
			// even eus-4.22 graph; preflight that a bridge reachable from the install version and
			// reaching the target exists, the way the backend selector does, rather than querying a
			// non-existent eus-4.21 channel.
			bridgeVersion, err := clusterversion.SelectControlPlaneVersionBridge(ctx, http.DefaultTransport.RoundTrip, channelGroup, resolvedVersions[installMinor], resolvedVersions[targetMinor], 0)
			if err != nil {
				Expect(framework.IsReleaseAbsenceError(err)).To(BeTrue(), fmt.Sprintf("failed to resolve eus bridge version %s from the %s-%s graph: %v", bridgeMinor, channelGroup, targetMinor, err))
				Skip(fmt.Sprintf("no eus bridge version resolved for %s from the %s-%s graph; skipping stepwise upgrade", bridgeMinor, channelGroup, targetMinor))
			}
			if bridgeVersion == nil {
				Skip(fmt.Sprintf("no eus bridge version resolved for %s from the %s-%s graph; skipping stepwise upgrade", bridgeMinor, channelGroup, targetMinor))
			}

			nodePoolInstallVersion, err := resolveNodePoolTestVersion(ctx, channelGroup, installMinor, offset)
			if err != nil {
				Expect(framework.IsReleaseAbsenceError(err)).To(BeTrue(), fmt.Sprintf("failed to resolve eus node pool install version for %s-%s: %v", channelGroup, installMinor, err))
				Skip(fmt.Sprintf("no eus node pool install version resolved for %s-%s", channelGroup, installMinor))
			}
			if nodePoolInstallVersion == "" {
				Skip(fmt.Sprintf("no eus node pool install version resolved for %s-%s", channelGroup, installMinor))
			}
			nodePoolTargetVersion, err := resolveNodePoolTestVersion(ctx, channelGroup, targetMinor, offset)
			if err != nil {
				Expect(framework.IsReleaseAbsenceError(err)).To(BeTrue(), fmt.Sprintf("failed to resolve eus node pool target version for %s-%s: %v", channelGroup, targetMinor, err))
				Skip(fmt.Sprintf("no eus node pool target version resolved for %s-%s", channelGroup, targetMinor))
			}
			if nodePoolTargetVersion == "" {
				Skip(fmt.Sprintf("no eus node pool target version resolved for %s-%s", channelGroup, targetMinor))
			}

			tc := framework.NewTestContext()
			if tc.UsePooledIdentities() {
				err := tc.AssignIdentityContainers(ctx, 1, framework.IdentityContainerAssignmentRetryInterval)
				Expect(err).NotTo(HaveOccurred(), "failed to assign pooled identity containers")
			}

			suffix := rand.String(6)
			clusterName := "eus-stepwise-" + suffix

			By("creating resource group")
			resourceGroup, err := tc.NewResourceGroup(ctx, "rg-eus-stepwise-"+suffix, tc.Location())
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group for eus stepwise upgrade")

			managedResourceGroupName := framework.SuffixName(*resourceGroup.Name+"-eus-step-"+suffix, "-managed", 64)

			By("creating cluster parameters at eus install minor")
			clusterParams := framework.NewDefaultClusterParams20240610()
			clusterParams.ClusterName = clusterName
			clusterParams.OpenshiftVersionId = installMinor
			clusterParams.ChannelGroup = channelGroup
			clusterParams.ManagedResourceGroupName = managedResourceGroupName

			By("creating customer resources")
			clusterParams, err = tc.CreateClusterCustomerResources20240610(ctx,
				resourceGroup,
				clusterParams,
				map[string]interface{}{
					"customerNsgName":        "customer-nsg-eus-step-" + suffix,
					"customerVnetName":       "customer-vnet-eus-step-" + suffix,
					"customerVnetSubnetName": "customer-vnet-subnet-eus-step-" + suffix,
				},
				TestArtifactsFS,
				framework.RBACScopeResourceGroup,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create customer resources for cluster %q", clusterName)

			By(fmt.Sprintf("creating the HCP cluster at eus install minor %s", installMinor))
			err = tc.CreateHCPClusterFromParam20240610(
				ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				clusterParams,
				framework.ClusterCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create HCP cluster %q at eus install minor %s", clusterName, installMinor)

			hcpClient := tc.Get20240610ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient()
			adminRESTConfig, err := tc.GetAdminRESTConfigForHCPCluster20240610(
				ctx,
				hcpClient,
				*resourceGroup.Name,
				clusterName,
				framework.GetAdminRESTConfigTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to get admin REST config for cluster %q", clusterName)

			By("verifying the cluster is viable before upgrade")
			err = verifiers.VerifyHCPCluster(ctx, adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to verify cluster %q is viable before upgrade", clusterName)

			By("confirming the RP recorded the freshly installed cluster on the eus channel group")
			installResp, err := hcpClient.Get(ctx, *resourceGroup.Name, clusterName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to get HCP cluster %q after install", clusterName)
			Expect(installResp.Properties).NotTo(BeNil(), "cluster %q Properties was nil after install", clusterName)
			Expect(installResp.Properties.Version).NotTo(BeNil(), "cluster %q Properties.Version was nil after install", clusterName)
			Expect(installResp.Properties.Version.ChannelGroup).NotTo(BeNil(), "cluster %q Version.ChannelGroup was nil after install", clusterName)
			Expect(*installResp.Properties.Version.ChannelGroup).To(Equal(channelGroup), "cluster %q should be recorded on the eus channel group at install", clusterName)

			By(fmt.Sprintf("creating node pool at eus install version %s (at the control plane minor)", nodePoolInstallVersion))
			nodePoolName := "np-" + suffix
			nodePoolParams := framework.NewDefaultNodePoolParams20240610()
			nodePoolParams.ClusterName = clusterName
			nodePoolParams.NodePoolName = nodePoolName
			nodePoolParams.OpenshiftVersionId = nodePoolInstallVersion
			nodePoolParams.ChannelGroup = channelGroup
			nodePoolParams.NodeDrainTimeoutMinutes = to.Ptr(int32(10))
			err = tc.CreateNodePoolFromParam20240610(
				ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				managedResourceGroupName,
				clusterName,
				nodePoolParams,
				framework.NodePoolCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create node pool %q for cluster %q", nodePoolName, clusterName)

			// The cluster starts with authentication type None, so the console operator has no OAuth
			// client and never becomes available, which keeps the version rollout from completing.
			// Configure Console login through the RP, then wait for the install rollout to complete
			// before upgrading, following cluster_create_hypershift_presubmit.go.
			By("configuring an ephemeral Dex provider for Console login")
			consoleFixture, err := tc.SetupConsoleFixture20240610(ctx, *resourceGroup.Name, clusterName, adminRESTConfig, 15*time.Minute)
			Expect(err).NotTo(HaveOccurred(), "failed to set up Console login fixture for cluster %q", clusterName)

			By("verifying Console login")
			err = verifiers.VerifyConsoleLogin(consoleFixture, 15*time.Minute).Verify(ctx, adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to verify Console login for cluster %q", clusterName)

			By("waiting for the install version rollout to complete before upgrading")
			err = verifiers.VerifyClusterVersionRolloutCompleted(45*time.Minute).Verify(ctx, adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "cluster %q should complete its install version rollout", clusterName)

			kubeClient, err := kubernetes.NewForConfig(adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to create Kubernetes client for cluster %q", clusterName)
			preUpgradeKubeAPIServerVersion, err := kubeClient.Discovery().ServerVersion()
			Expect(err).NotTo(HaveOccurred(), "failed to get pre-upgrade kube-apiserver version for cluster %q", clusterName)

			By(fmt.Sprintf("triggering control plane upgrade to eus %s (channel group unchanged)", targetMinor))
			upgradeVersionLine, upgradeTags := framework.ControlPlaneExactVersionPatchTags(targetMinor)
			update := hcpsdk20240610preview.HcpOpenShiftClusterUpdate{
				Tags: framework.TagsForPatch(clusterParams.Tags, upgradeTags),
				Properties: &hcpsdk20240610preview.HcpOpenShiftClusterPropertiesUpdate{
					Version: &hcpsdk20240610preview.VersionProfile{
						ID:           to.Ptr(upgradeVersionLine),
						ChannelGroup: to.Ptr(channelGroup),
					},
				},
			}
			_, err = framework.UpdateHCPCluster20240610(ctx, hcpClient, *resourceGroup.Name, clusterName, update, framework.HCPClusterVersionUpgradeTimeout)
			Expect(err).NotTo(HaveOccurred(), "failed to trigger eus upgrade of cluster %q to %s", clusterName, targetMinor)

			By("verifying the control plane completed the bridge minor before reaching the target")
			// Scope the timer and the control-plane polling loop together in an IIFE: the deferred
			// RecordTestOperation fires when the loop finishes (or fails), so the recorded convergence
			// span ends before the node-pool upgrade below rather than at spec exit.
			func() {
				convergenceStart := time.Now()
				var convergenceErr error
				defer func() {
					tc.RecordTestOperation(timing.KindConvergence, "Verify eus stepwise control plane converged", convergenceStart, time.Now(), convergenceErr)
				}()
				Eventually(func() error {
					convergenceErr = verifiers.VerifyHCPCluster(ctx, adminRESTConfig,
						verifiers.VerifyKubeAPIServerServerVersionUpgraded(preUpgradeKubeAPIServerVersion),
						verifiers.VerifyHostedControlPlaneYStreamUpgrade(installMinor, targetMinor),
						verifiers.VerifyControlPlaneSteppedThroughMinor(bridgeMinor),
						// Require the target rollout to complete before the node-pool upgrade: minor presence
						// and a kube-apiserver change only prove the rollout started.
						verifiers.VerifyControlPlaneMinorCompleted(targetMinor))
					return convergenceErr
				}, framework.HCPClusterVersionUpgradeTimeout, 2*time.Minute).Should(Succeed())
			}()

			By("confirming the channel group stayed eus across the upgrade")
			clusterResp, err := hcpClient.Get(ctx, *resourceGroup.Name, clusterName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to get HCP cluster %q after upgrade", clusterName)
			Expect(clusterResp.Properties).NotTo(BeNil(), "cluster %q Properties was nil after upgrade", clusterName)
			Expect(clusterResp.Properties.Version).NotTo(BeNil(), "cluster %q Properties.Version was nil after upgrade", clusterName)
			Expect(clusterResp.Properties.Version.ChannelGroup).NotTo(BeNil(), "cluster %q Version.ChannelGroup was nil after upgrade", clusterName)
			Expect(*clusterResp.Properties.Version.ChannelGroup).To(Equal(channelGroup), "cluster %q should stay on the eus channel group after upgrade", clusterName)

			By("capturing node release images before the node pool upgrade")
			previousReleaseImages, err := framework.NodePoolReleaseImages(ctx, adminRESTConfig, nodePoolName)
			Expect(err).NotTo(HaveOccurred(), "failed to capture node release images before node pool upgrade")
			Expect(previousReleaseImages).NotTo(BeEmpty(), "expected node pool %q to report at least one release image before upgrade", nodePoolName)

			By(fmt.Sprintf("upgrading the node pool directly to eus %s (Replace strategy, one step)", nodePoolTargetVersion))
			nodePoolsClient := tc.Get20240610ClientFactoryOrDie(ctx).NewNodePoolsClient()
			nodePoolUpdate := hcpsdk20240610preview.NodePoolUpdate{
				Properties: &hcpsdk20240610preview.NodePoolPropertiesUpdate{
					Version: &hcpsdk20240610preview.NodePoolVersionProfile{
						ID:           to.Ptr(nodePoolTargetVersion),
						ChannelGroup: to.Ptr(channelGroup),
					},
				},
			}
			_, err = framework.UpdateNodePoolAndWait20240610(ctx, nodePoolsClient, *resourceGroup.Name, clusterName, nodePoolName, nodePoolUpdate, framework.NodePoolVersionUpgradeTimeout)
			Expect(err).NotTo(HaveOccurred(), "failed to upgrade node pool %q to %s", nodePoolName, nodePoolTargetVersion)

			By("verifying node pool nodes are recreated at the target version and Ready")
			Eventually(func() error {
				return verifiers.VerifyNodePoolUpgrade(nodePoolTargetVersion, nodePoolName, previousReleaseImages).Verify(ctx, adminRESTConfig)
			}, framework.NodePoolVersionUpgradeTimeout, 2*time.Minute).Should(Succeed())

			err = verifiers.VerifyNodesReady().Verify(ctx, adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "all nodes should be Ready in cluster %q after node pool upgrade", clusterName)
		})
})
