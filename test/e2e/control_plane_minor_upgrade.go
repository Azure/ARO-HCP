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
	DescribeTable("should be able to successfully upgrade control plane minor version",
		labels.MIContainers(1),
		func(ctx context.Context, channelGroup string, targetMinor string) {
			if len(channelGroup) == 0 {
				channelGroup = framework.DefaultOpenshiftChannelGroup()
			}
			upgradeVersion := metadataapi.Must(semver.ParseTolerant(targetMinor))

			var installVersion semver.Version
			switch {
			case channelGroup == metadataapi.ChannelGroupEus:
				// EUS is published only for even 4.x minors, so an eus-to-eus upgrade advances two
				// y-stream minors at once (e.g. 4.20 -> 4.22).
				installVersion = semver.Version{Major: upgradeVersion.Major, Minor: upgradeVersion.Minor - 2}
			case targetMinor == "5.0":
				installVersion = semver.Version{Major: 4, Minor: 22}
			default:
				installVersion = semver.Version{Major: upgradeVersion.Major, Minor: upgradeVersion.Minor - 1}
			}

			// Resolve the install (previous minor) and upgrade (target minor) version strings up front
			// so a missing version skips before we burn resources on cluster creation. For nightly,
			// each resolves to its exact build tag (the RP cannot resolve major.minor to a nightly
			// build). For other channel groups, each is the bare major.minor string, verified
			// resolvable via the OpenShift update service at the channel's z-stream offset.
			installVersionId := fmt.Sprintf("%d.%d", installVersion.Major, installVersion.Minor)
			upgradeVersionId := fmt.Sprintf("%d.%d", upgradeVersion.Major, upgradeVersion.Minor)
			if channelGroup == "nightly" {
				resolvedInstall, err := framework.GetLatestNightlyInstallVersion(ctx, channelGroup, installVersionId)
				if framework.IsVersionNotFoundError(err) || framework.IsIncompatibleNightlyVersionError(err) {
					Skip(fmt.Sprintf("no usable nightly version for %s: %v", installVersionId, err))
				}
				Expect(err).NotTo(HaveOccurred(), "failed to resolve nightly install version for %s", installVersionId)
				installVersionId = resolvedInstall

				resolvedUpgrade, err := framework.GetLatestNightlyInstallVersion(ctx, channelGroup, upgradeVersionId)
				if framework.IsVersionNotFoundError(err) || framework.IsIncompatibleNightlyVersionError(err) {
					Skip(fmt.Sprintf("no usable nightly version for %s: %v", upgradeVersionId, err))
				}
				Expect(err).NotTo(HaveOccurred(), "failed to resolve nightly upgrade version for %s", upgradeVersionId)
				upgradeVersionId = resolvedUpgrade
			} else {
				for _, minorLine := range []string{installVersionId, upgradeVersionId} {
					desiredVersion, err := framework.SelectControlPlaneVersion(ctx, http.DefaultTransport.RoundTrip, nil, fmt.Sprintf("%s-%s", channelGroup, minorLine), clusterversion.GetZStreamOffset(channelGroup))
					if err != nil {
						Skip(fmt.Sprintf("failed to resolve a version for channel %s-%s: %v", channelGroup, minorLine, err))
					}
					if desiredVersion == nil {
						Skip(fmt.Sprintf("no version resolved for channel %s-%s; skipping y-stream upgrade %s -> %s",
							channelGroup, minorLine, installVersionId, upgradeVersionId))
					}
				}
			}

			tc := framework.NewTestContext()
			if tc.UsePooledIdentities() {
				err := tc.AssignIdentityContainers(ctx, 1, framework.IdentityContainerAssignmentRetryInterval)
				Expect(err).NotTo(HaveOccurred(), "failed to assign pooled identity containers")
			}

			versionLabel := strings.ReplaceAll(targetMinor, ".", "-")
			suffix := rand.String(6)
			clusterName := "cp-ystream-upgrade-" + versionLabel + "-" + suffix

			By("creating resource group")
			resourceGroup, err := tc.NewResourceGroup(ctx, "rg-cp-ystream-upgrade-"+versionLabel, tc.Location())
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group for y-stream upgrade to %s", targetMinor)

			By("creating cluster parameters at install (previous minor) version")
			clusterParams := framework.NewDefaultClusterParams20240610()
			clusterParams.ClusterName = clusterName
			clusterParams.OpenshiftVersionId = installVersionId
			clusterParams.ChannelGroup = channelGroup
			clusterParams.ManagedResourceGroupName = framework.SuffixName(*resourceGroup.Name+"-cp-ystream-"+suffix, "-managed", 64)

			By("creating customer resources")
			clusterParams, err = tc.CreateClusterCustomerResources20240610(ctx,
				resourceGroup,
				clusterParams,
				map[string]interface{}{
					"customerNsgName":        "customer-nsg-cp-ystream-" + suffix,
					"customerVnetName":       "customer-vnet-cp-ystream-" + suffix,
					"customerVnetSubnetName": "customer-vnet-subnet-cp-ystream-" + suffix,
				},
				TestArtifactsFS,
				framework.RBACScopeResourceGroup,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create customer resources for y-stream upgrade cluster %q", clusterName)

			By(fmt.Sprintf("creating the HCP cluster at install version %s (previous minor)", installVersionId))
			err = tc.CreateHCPClusterFromParam20240610(
				ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				clusterParams,
				framework.ClusterCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create HCP cluster %q at install version %s", clusterName, installVersionId)

			By("getting admin credentials")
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

			Expect(ctx.Err()).NotTo(HaveOccurred(), "test context expired before triggering upgrade for cluster %q", clusterName)
			kubeClient, err := kubernetes.NewForConfig(adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to create Kubernetes client for cluster %q", clusterName)
			preUpgradeKubeAPIServerVersion, err := kubeClient.Discovery().ServerVersion()
			Expect(err).NotTo(HaveOccurred(), "failed to get pre-upgrade kube-apiserver version for cluster %q", clusterName)

			By(fmt.Sprintf("triggering control plane y-stream upgrade to %s (target minor %s)", upgradeVersionId,
				upgradeVersion.String()))
			upgradeVersionLine, upgradeTags := framework.ControlPlaneExactVersionPatchTags(upgradeVersionId)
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
			Expect(err).NotTo(HaveOccurred(), "failed to trigger y-stream upgrade of cluster %q to %s", clusterName, upgradeVersionId)

			By("verifying control plane reached desired version and cluster remains viable")
			convergenceStart := time.Now()
			var convergenceErr error
			defer func() {
				tc.RecordTestOperation(timing.KindConvergence, "Verify control plane converged", convergenceStart, time.Now(), convergenceErr)
			}()
			controlPlaneVerifiers := []verifiers.HostedClusterVerifier{
				verifiers.VerifyKubeAPIServerServerVersionUpgraded(preUpgradeKubeAPIServerVersion),
				verifiers.VerifyHostedControlPlaneYStreamUpgrade(installVersionId, upgradeVersionId),
			}
			if channelGroup == metadataapi.ChannelGroupEus {
				// An eus upgrade spans two minors (4.20 -> 4.22); the backend must walk the control
				// plane through the intermediate minor (4.21) rather than skip it, so the intermediate
				// minor must appear Completed in the history.
				bridgeMinorId := fmt.Sprintf("%d.%d", upgradeVersion.Major, upgradeVersion.Minor-1)
				controlPlaneVerifiers = append(controlPlaneVerifiers, verifiers.VerifyControlPlaneSteppedThroughMinor(bridgeMinorId))
			}
			Eventually(func() error {
				convergenceErr = verifiers.VerifyHCPCluster(ctx, adminRESTConfig, controlPlaneVerifiers...)
				return convergenceErr
			}, framework.HCPClusterVersionUpgradeTimeout, 2*time.Minute).Should(Succeed())

			if channelGroup == metadataapi.ChannelGroupEus {
				By("confirming the channel group stayed eus across the upgrade")
				clusterResp, err := hcpClient.Get(ctx, *resourceGroup.Name, clusterName, nil)
				Expect(err).NotTo(HaveOccurred(), "failed to get HCP cluster %q after upgrade", clusterName)
				Expect(clusterResp.Properties).NotTo(BeNil(), "cluster %q Properties was nil after upgrade", clusterName)
				Expect(clusterResp.Properties.Version).NotTo(BeNil(), "cluster %q Properties.Version was nil after upgrade", clusterName)
				Expect(clusterResp.Properties.Version.ChannelGroup).NotTo(BeNil(), "cluster %q Version.ChannelGroup was nil after upgrade", clusterName)
				Expect(*clusterResp.Properties.Version.ChannelGroup).To(Equal(channelGroup), "cluster %q should stay on the eus channel group after upgrade", clusterName)
			}
		},
		Entry("from 4.20 minor to 4.21 minor", labels.StartPriority(60), labels.RequireNothing, labels.Critical, labels.Positive, labels.AroRpApiCompatible, "", "4.21"),
		Entry("from 4.21 minor to 4.22 minor", labels.StartPriority(60), labels.RequireNothing, labels.Critical, labels.Positive, labels.AroRpApiCompatible, "", "4.22"),
		Entry("from 4.22 minor to 4.23 minor", labels.StartPriority(60), labels.RequireNothing, labels.Critical, labels.Positive, labels.AroRpApiCompatible, "", "4.23"),
		Entry("from 4.22 minor to 5.0 minor", labels.StartPriority(60), labels.RequireNothing, labels.Critical, labels.Positive, labels.AroRpApiCompatible, "", "5.0"),
		Entry("from 5.0 minor to 5.1 minor", labels.StartPriority(60), labels.RequireNothing, labels.Critical, labels.Positive, labels.AroRpApiCompatible, "", "5.1"),
		Entry("from 5.1 minor to 5.2 minor", labels.StartPriority(50), labels.RequireNothing, labels.Critical, labels.Positive, labels.AroRpApiCompatible, "", "5.2"),
		Entry("from 5.2 minor to 5.3 minor", labels.RequireNothing, labels.Critical, labels.Positive, labels.AroRpApiCompatible, "", "5.3"),
		Entry("from 5.3 minor to 5.4 minor", labels.RequireNothing, labels.Critical, labels.Positive, labels.AroRpApiCompatible, "", "5.4"),
		Entry("from 5.4 minor to 5.5 minor", labels.RequireNothing, labels.Critical, labels.Positive, labels.AroRpApiCompatible, "", "5.5"),
		Entry("from 5.5 minor to 5.6 minor", labels.RequireNothing, labels.Critical, labels.Positive, labels.AroRpApiCompatible, "", "5.6"),
		Entry("from 5.6 minor to 5.7 minor", labels.RequireNothing, labels.Critical, labels.Positive, labels.AroRpApiCompatible, "", "5.7"),
		Entry("from 5.7 minor to 5.8 minor", labels.RequireNothing, labels.Critical, labels.Positive, labels.AroRpApiCompatible, "", "5.8"),
		Entry("from 5.8 minor to 5.9 minor", labels.RequireNothing, labels.Critical, labels.Positive, labels.AroRpApiCompatible, "", "5.9"),
		Entry("from 5.9 minor to 5.10 minor", labels.RequireNothing, labels.Critical, labels.Positive, labels.AroRpApiCompatible, "", "5.10"),
		Entry("from 5.10 minor to 5.11 minor", labels.RequireNothing, labels.Critical, labels.Positive, labels.AroRpApiCompatible, "", "5.11"),
		Entry("from 5.11 minor to 5.12 minor", labels.RequireNothing, labels.Critical, labels.Positive, labels.AroRpApiCompatible, "", "5.12"),
		Entry("from 4.20 minor to 4.22 minor on eus channel", labels.StartPriority(60), labels.RequireNothing, labels.High, labels.Positive, labels.AroRpApiCompatible, metadataapi.ChannelGroupEus, "4.22"),
	)
})
