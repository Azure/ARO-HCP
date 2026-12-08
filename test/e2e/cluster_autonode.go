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
	"errors"
	"net/http"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	hcpsdk20270201 "github.com/Azure/ARO-HCP/test/sdk/v20270201/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
	"github.com/Azure/ARO-HCP/test/util/verifiers"
)

// This test covers the AutoNode enablement path and the node lifecycle.
//
// Enablement: API 2027-02-01 accepts properties.autoNode.mode.
// Admission requires feature registration to enable AutoNode at creation.
// Updates retain the stored mode.
//
// Identity and delivery: the cluster receives the "auto-node" data-plane operator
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
			version := resolveAutoNodeInstallVersion(ctx)

			if tc.UsePooledIdentities() {
				err := tc.AssignIdentityContainers(ctx, 1, framework.IdentityContainerAssignmentRetryInterval)
				Expect(err).NotTo(HaveOccurred(), "failed to assign pooled identity containers")
			}

			By("creating a resource group")
			resourceGroup, err := tc.NewResourceGroup(ctx, "autonode-enable", tc.Location())
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group for AutoNode enablement test")

			By("creating cluster parameters with version 4.22 and the typed AutoNode field set to Enabled")
			clusterParams := framework.NewClusterParams20270201WithVersion(version)
			clusterParams.ClusterName = clusterName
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
			nodePoolParams.ChannelGroup = clusterParams.ChannelGroup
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

			run := provisionKarpenterNode(ctx, adminRESTConfig, clusterName, karpenterRunOptions{})
			deprovisionKarpenterNode(ctx, adminRESTConfig, run)
		})

	It("should reject creating a cluster that supplies the autonode identity while AutoNode is disabled",
		labels.RequireNothing, labels.Medium, labels.Negative, labels.AroRpApiCompatible, labels.CreateCluster,
		labels.MIContainers(1),
		func(ctx context.Context) {
			const autoNodeIdentityTarget = "properties.platform.operatorsAuthentication.userAssignedIdentities.dataPlaneOperators[auto-node]"
			clusterName := "autonode-disabled-id-" + strings.ReplaceAll(autoNodeTestOpenshiftVersion, ".", "")

			tc := framework.NewTestContext()
			clustersClient := tc.Get20270201ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient()

			// Every request in this spec expects an immediate response.
			const rejectedRequestTimeout = 2 * time.Minute
			probeCtx, probeCancel := context.WithTimeout(ctx, rejectedRequestTimeout)
			defer probeCancel()
			skipUnlessAPI20270201Deployed(probeCtx, clustersClient)
			version := resolveAutoNodeInstallVersion(ctx)

			if tc.UsePooledIdentities() {
				err := tc.AssignIdentityContainers(ctx, 1, framework.IdentityContainerAssignmentRetryInterval)
				Expect(err).NotTo(HaveOccurred(), "failed to assign pooled identity containers")
			}

			By("creating a resource group")
			resourceGroup, err := tc.NewResourceGroup(ctx, "autonode-disabled-id", tc.Location())
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group for the AutoNode disabled identity test")

			By("creating customer resources with AutoNode enabled so the autonode identity is provisioned")
			clusterParams := framework.NewClusterParams20270201WithVersion(version)
			clusterParams.ClusterName = clusterName
			clusterParams.AutoNodeMode = to.Ptr(hcpsdk20270201.AutoNodeModeEnabled)
			clusterParams.ManagedResourceGroupName = framework.SuffixName(*resourceGroup.Name, "-managed", 64)
			clusterParams, err = tc.CreateClusterCustomerResources20270201(ctx,
				resourceGroup,
				clusterParams,
				map[string]interface{}{},
				TestArtifactsFS,
				framework.RBACScopeResourceGroup,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create customer resources for the AutoNode disabled identity cluster")

			By("verifying the autonode data-plane operator identity was provisioned")
			validateAutoNodeIdentity20270201(clusterParams.UserAssignedIdentitiesProfile)

			By("sending a single create request with AutoNode disabled and the autonode identity supplied")
			clusterParams.AutoNodeMode = to.Ptr(hcpsdk20270201.AutoNodeModeDisabled)
			cluster, err := framework.BuildHCPClusterFromParams20270201(clusterParams, tc.Location(), nil)
			Expect(err).NotTo(HaveOccurred(), "failed to build the HCP cluster request for %s", clusterName)
			requestCtx, requestCancel := context.WithTimeout(ctx, rejectedRequestTimeout)
			defer requestCancel()
			poller, err := clustersClient.BeginCreateOrUpdate(requestCtx, *resourceGroup.Name, clusterName, cluster, nil)
			Expect(err).To(HaveOccurred(), "expected the RP to reject the create request for %s that supplies the autonode identity with AutoNode disabled", clusterName)
			Expect(poller).To(BeNil(), "expected no create poller for the rejected cluster %s", clusterName)

			var respErr *azcore.ResponseError
			Expect(errors.As(err, &respErr)).To(BeTrue(), "expected azcore.ResponseError for the rejected create of %s, got %v", clusterName, err)
			Expect(respErr.StatusCode).To(Equal(http.StatusBadRequest), "expected HTTP 400 for the rejected create of %s, got %v", clusterName, err)
			Expect(respErr.RawResponse).NotTo(BeNil(), "expected a raw response on the rejected create of %s", clusterName)

			var armError struct {
				Error *coreapi.CloudErrorBody `json:"error"`
			}
			Expect(runtime.UnmarshalAsJSON(respErr.RawResponse, &armError)).To(Succeed(), "failed to decode the ARM error body for the rejected create of %s", clusterName)
			Expect(armError.Error).NotTo(BeNil(), "ARM error body for the rejected create of %s has no error object", clusterName)
			errorBodies := append([]coreapi.CloudErrorBody{*armError.Error}, armError.Error.Details...)
			var autoNodeError *coreapi.CloudErrorBody
			for i := range errorBodies {
				if errorBodies[i].Target == autoNodeIdentityTarget {
					autoNodeError = &errorBodies[i]
					break
				}
			}
			Expect(autoNodeError).NotTo(BeNil(), "expected an ARM error targeting %s for the rejected create of %s, got %v", autoNodeIdentityTarget, clusterName, err)
			Expect(autoNodeError.Message).To(ContainSubstring("must not be supplied when its feature is disabled"),
				"expected the ARM error at %s to explain that the identity is forbidden while AutoNode is disabled", autoNodeIdentityTarget)

			By("verifying the rejected cluster was not created (Not Found)")
			getCtx, getCancel := context.WithTimeout(ctx, rejectedRequestTimeout)
			defer getCancel()
			_, err = clustersClient.Get(getCtx, *resourceGroup.Name, clusterName, nil)
			Expect(err).To(HaveOccurred(), "expected an error when getting the rejected cluster %s", clusterName)
			respErr = nil
			Expect(errors.As(err, &respErr)).To(BeTrue(), "expected azcore.ResponseError when getting the rejected cluster %s, got %v", clusterName, err)
			Expect(respErr.StatusCode).To(Equal(http.StatusNotFound), "expected HTTP 404 when getting the rejected cluster %s", clusterName)
		})
})
