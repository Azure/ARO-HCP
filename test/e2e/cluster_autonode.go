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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"

	hcpsdk20270201 "github.com/Azure/ARO-HCP/test/sdk/v20270201/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
	"github.com/Azure/ARO-HCP/test/util/verifiers"
)

// This test covers the AutoNode enablement path and the node lifecycle.
//
// Enablement: the typed properties.autoNode.mode field is recorded on
// ExperimentalFeatures.AutoNode by the v20270201 Normalize
// (normalizeAutoNode). Admission enforces the AFEC gate and the
// create-only stickiness for both the typed field and the legacy tag.
//
// Identity and delivery: the cluster receives the "autonode" data-plane operator
// identity (ClusterOperatorIdentifierAutoNode, in
// internal/azure/cluster_scoped_identities_config.go). The backend
// AutoNodeEnabler controller writes spec.autoNode to the HostedCluster.
//
// Provisioning: Karpenter provisions a real Azure node under scheduling
// pressure, and removes it when the pressure is gone.
var _ = Describe("Customer", func() {
	It("should run a web app on a node provisioned by autonode on OCP 4.22 or later",
		labels.RequireNothing, labels.Medium, labels.Slow, labels.Positive, labels.AroRpApiCompatible, labels.CreateCluster,
		labels.DevelopmentOnly,
		labels.MIContainers(1),
		func(ctx context.Context) {
			clusterName := "autonode-enable-" + strings.ReplaceAll(autoNodeTestOpenshiftVersion, ".", "")

			tc := framework.NewTestContext()

			skipUnlessAPI20270201Deployed(ctx, tc.Get20270201ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient())

			if tc.UsePooledIdentities() {
				err := tc.AssignIdentityContainers(ctx, 1, framework.IdentityContainerAssignmentRetryInterval)
				Expect(err).NotTo(HaveOccurred(), "failed to assign pooled identity containers")
			}

			By("creating a resource group")
			resourceGroup, err := tc.NewResourceGroup(ctx, "autonode-enable", tc.Location())
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group for AutoNode enablement test")

			By("creating cluster parameters with version 4.22 and the typed AutoNode field set to Enabled")
			clusterParams := framework.NewClusterParams20270201WithVersion(autoNodeTestOpenshiftVersion)
			clusterParams.ClusterName = clusterName
			clusterParams.OpenshiftVersionId = autoNodeTestOpenshiftVersion
			// The served 4.22 payload predates OCPBUGS-131839. Without the
			// override, the payload control plane operator does not tolerate the
			// karpenter.sh/unregistered taint, and Karpenter nodes never register.
			applyAutoNodeCPOImage(clusterParams)
			// The typed AutoNode field needs the ExperimentalReleaseFeatures AFEC
			// registered on the E2E subscription (see the NOTE in
			// NewDefaultClusterParams20270201). Without it, the create call fails
			// with a Forbidden error at properties.autoNode.mode.
			clusterParams.AutoNodeMode = to.Ptr(hcpsdk20270201.AutoNodeModeEnabled)

			managedResourceGroupName := framework.SuffixName(*resourceGroup.Name, "-managed", 64)
			clusterParams.ManagedResourceGroupName = managedResourceGroupName

			By("creating customer resources")
			clusterParams, err = tc.CreateClusterCustomerResources20270201(ctx,
				resourceGroup,
				clusterParams,
				map[string]interface{}{},
				TestArtifactsFS,
				framework.RBACScopeResourceGroup,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create customer resources for AutoNode enablement cluster")

			By("verifying the autonode data-plane operator identity was provisioned")
			validateAutoNodeIdentity20270201(clusterParams.UserAssignedIdentitiesProfile)

			By("creating the HCP cluster with the typed AutoNode field set")
			err = tc.CreateHCPClusterFromParam20270201(
				ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				clusterParams,
				nil, // imageDigestMirrors
				framework.ClusterCreationTimeout,
			)
			// The preflight probe above already confirmed the API is deployed,
			// so a create error here is a real failure. It must not skip.
			Expect(err).NotTo(HaveOccurred(), "failed to create HCP cluster with the typed AutoNode field set")

			By("verifying the typed AutoNode field round-trips on the created cluster")
			validateAutoNodeEnabled20270201(ctx, tc.Get20270201ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient(), *resourceGroup.Name, clusterName, tc.SubscriptionID)

			By("getting admin REST config")
			adminRESTConfig, err := tc.GetAdminRESTConfigForHCPCluster20270201(
				ctx,
				tc.Get20270201ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient(),
				*resourceGroup.Name,
				clusterName,
				framework.GetAdminRESTConfigTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to get admin REST config for HCP cluster %s", clusterName)

			By("verifying the cluster is healthy with AutoNode enabled")
			err = verifiers.VerifyHCPCluster(ctx, adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to verify HCP cluster %s is healthy", clusterName)

			By("creating a regular worker node pool so cluster-infra pods have somewhere to run besides the Karpenter node")
			// Cluster-infra pods (router, monitoring, image-registry) need a home
			// outside the Karpenter node, or NodePool deletion cannot drain it.
			// Other multi-node e2e tests create the same pool; see
			// complete_cluster_create_multiversion.go. The workload below is pinned
			// away from this pool through its nodeSelector.
			const workerNodePoolName = "workers"
			nodePoolParams := framework.NewNodePoolParams20270201WithoutVersion()
			nodePoolParams.ClusterName = clusterName
			nodePoolParams.NodePoolName = workerNodePoolName
			nodePoolParams.Replicas = autoNodeRegularWorkerReplicas

			// The node pool API requires a full Major.Minor.Patch version. The control
			// plane accepts a bare "4.22". Resolve the node version from the ClusterVersion
			// history of the cluster.
			nodePoolParams.OpenshiftVersionId = resolveAutoNodeWorkerVersion(ctx, adminRESTConfig, clusterName)

			err = tc.CreateNodePoolFromParam20270201(
				ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				managedResourceGroupName,
				clusterName,
				nodePoolParams,
				framework.NodePoolCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create worker node pool %q for cluster %s", workerNodePoolName, clusterName)

			// The metrics check reads samples only from this time on. Thus a
			// retained sample from an earlier run cannot pass the check.
			metricsStart := time.Now()
			run := provisionKarpenterNode(ctx, adminRESTConfig, clusterName, karpenterRunOptions{})

			By("verifying Karpenter resource health metrics are ingested in the HCP workspace")
			Expect(run.nodeNames).NotTo(BeEmpty(), "no Karpenter node was captured for the metrics check on cluster %q", clusterName)
			cred, err := tc.AzureCredential()
			Expect(err).NotTo(HaveOccurred(), "failed to get the Azure credential for the Karpenter metrics check")
			subscriptionsClientFactory, err := tc.GetARMSubscriptionsClientFactory()
			Expect(err).NotTo(HaveOccurred(), "failed to get the ARM client factory for the workspace subscription lookup")
			verifyKarpenterMetricsInWorkspace(ctx, adminRESTConfig, clusterName, run.nodeNames[0], metricsStart, cred, subscriptionsClientFactory)

			deprovisionKarpenterNode(ctx, adminRESTConfig, run)
		})
})
