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
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"

	configv1 "github.com/openshift/api/config/v1"
	operatorclient "github.com/openshift/client-go/operator/clientset/versioned"
	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/Azure/ARO-HCP/test/pkg/publicip"
	hcpsdk20240610preview "github.com/Azure/ARO-HCP/test/sdk/v20240610preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	hcpsdk20251223preview "github.com/Azure/ARO-HCP/test/sdk/v20251223preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
	"github.com/Azure/ARO-HCP/test/util/verifiers"
)

// This test aggregates the following features in one cluster+nodepools scenario:
// - External OIDC provider via ExternalAuth
// - Cilium CNI with kube-proxy replacement
// - ETCD data encryption with customer-managed keys
// - ETCD disk-level encryption with platform-managed keys
// - Internal image registry disabled
// - Image digest mirrors (IDMS) — enterprise mirroring with registry disabled
// - API IP address access control (authorized CIDRs)
// - KeyVaultVisibility set to Private
// - Node pool autoscaling configuration and minimum-node provisioning
// - Node pool labels and taints
// - Node pool encryption at host on both node pools, alongside Cilium and etcd encryption
// - Node pool customer-managed OS disk encryption via a Disk Encryption Set (node pool A)
// - Node pool ephemeral OS disk combined with encryption at host (node pool B)
// - Cilium connectivity between node pools, with endpoints pinned to the tainted node pool B
var _ = Describe("Customer", func() {
	It("should be able to create a cluster and node pools with aggregated advanced features",
		labels.RequireNothing,
		labels.Critical,
		labels.Positive,
		labels.AroRpApiCompatible,
		labels.CreateCluster,
		labels.MIContainers(1),
		labels.StartPriority(70),
		func(ctx context.Context) {
			const (
				customerClusterName       = "agg-cluster"
				customerNodePoolNameA     = "agg-np-a"
				customerNodePoolNameB     = "agg-np-b"
				customerExternalAuthName  = "agg-extauth"
				externalAuthSubjectPrefix = "prefix-"
				ciliumNamespace           = "kube-system"
				ciliumVersion             = "1.19.2"

				idmsSource = "fake-source.example.com/fake"
				idmsMirror = "fake-mirror.example.com/fake"

				autoscalingMin int32 = 2
				autoscalingMax int32 = 4

				nodeLabelKey   = "feature-agg.example.com/workload"
				nodeLabelValue = "general"
				nodeTaintKey   = "feature-agg.example.com/dedicated"
				nodeTaintValue = "specialized"
			)

			tc := framework.NewTestContext()

			if tc.UsePooledIdentities() {
				err := tc.AssignIdentityContainers(ctx, 1, framework.IdentityContainerAssignmentRetryInterval)
				Expect(err).NotTo(HaveOccurred(), "failed to assign pooled identity containers")
			}

			By("creating a resource group")
			resourceGroup, err := tc.NewResourceGroup(ctx, "feature-aggregation", tc.Location())
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group for feature aggregation test")

			By("building cluster parameters for aggregated feature coverage")
			clusterParams := framework.NewDefaultClusterParams20251223()
			clusterParams.DisableSwift = false
			clusterParams.ClusterName = customerClusterName
			clusterParams.ManagedResourceGroupName = framework.SuffixName(*resourceGroup.Name, "-managed", 64)
			clusterParams.Network.NetworkType = "Other"
			clusterParams.Network.PodCIDR = "10.255.0.0/16"
			clusterParams.Network.ServiceCIDR = "172.30.0.0/16"
			clusterParams.Network.MachineCIDR = "10.0.0.0/16"
			clusterParams.Network.HostPrefix = 23
			clusterParams.EncryptionKeyManagementMode = string(hcpsdk20251223preview.EtcdDataEncryptionKeyManagementModeTypeCustomerManaged)
			clusterParams.EncryptionType = string(hcpsdk20251223preview.CustomerManagedEncryptionTypeKms)
			clusterParams.KeyVaultVisibility = "Private"
			clusterParams.ImageRegistryState = string(hcpsdk20251223preview.ClusterImageRegistryStateDisabled)

			By("creating customer resources with private key vault support")
			clusterParams, err = tc.CreateClusterCustomerResources20251223(
				ctx,
				resourceGroup,
				clusterParams,
				map[string]any{
					"privateKeyVault": true,
				},
				TestArtifactsFS,
				framework.RBACScopeResourceGroup,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create customer resources for aggregated feature cluster")

			By("verifying the subscription has the EncryptionAtHost feature registered")
			// Fail fast with a clear message instead of a node pool validation failure
			// after the (slow) cluster creation.
			err = tc.VerifySubscriptionFeatureRegistered(ctx, framework.EncryptionAtHostFeatureNamespace, framework.EncryptionAtHostFeatureName)
			Expect(err).NotTo(HaveOccurred(), "test subscription must have %s/%s registered to create node pools with encryption at host",
				framework.EncryptionAtHostFeatureNamespace, framework.EncryptionAtHostFeatureName)

			By("selecting node pool VM sizes that support encryption at host (and ephemeral OS disks for node pool B)")
			nodePoolAVMSizeSelector := framework.DefaultWorkerVMSizeSelector()
			nodePoolAVMSizeSelector.RequireEncryptionAtHost = true
			nodePoolAVMSize, err := tc.SelectVMSize(ctx, nodePoolAVMSizeSelector)
			Expect(err).NotTo(HaveOccurred(), "failed to select a worker VM size supporting encryption at host for node pool %q; check VM SKU restrictions/quota in %s", customerNodePoolNameA, tc.Location())

			nodePoolBVMSizeSelector := framework.EphemeralOSDiskWorkerVMSizeSelector()
			nodePoolBVMSizeSelector.RequireEncryptionAtHost = true
			// Keep both node pools on x64 so the ephemeral/encryption-at-host interaction
			// is not confounded by a mixed-architecture cluster.
			nodePoolBVMSizeSelector.CPUArchitecture = "x64"
			nodePoolBVMSize, err := tc.SelectVMSize(ctx, nodePoolBVMSizeSelector)
			Expect(err).NotTo(HaveOccurred(), "failed to select a worker VM size supporting ephemeral OS disks and encryption at host for node pool %q; check VM SKU restrictions/quota in %s", customerNodePoolNameB, tc.Location())

			By("deploying a dedicated key vault for the disk encryption set key")
			// The etcd key vault is private, so the test runner cannot create keys in it
			// through the data plane; a DES also requires purge protection on its vault.
			desKeyVaultDeployment, err := tc.CreateBicepTemplateAndWait(ctx,
				framework.WithTemplateFromFS(TestArtifactsFS, "test-artifacts/generated-test-artifacts/modules/disk-encryption-keyvault.json"),
				framework.WithDeploymentName("des-keyvault"),
				framework.WithScope(framework.BicepDeploymentScopeResourceGroup),
				framework.WithClusterResourceGroup(*resourceGroup.Name),
				framework.WithParameters(map[string]any{
					"clusterName": customerClusterName,
				}),
				framework.WithTimeout(15*time.Minute),
			)
			Expect(err).NotTo(HaveOccurred(), "failed to deploy key vault for the disk encryption set")
			desKeyVaultName, err := framework.GetOutputValueString(desKeyVaultDeployment, "keyVaultName")
			Expect(err).NotTo(HaveOccurred(), "failed to read DES key vault name from deployment outputs")
			Expect(desKeyVaultName).NotTo(BeEmpty(), "DES key vault name should not be empty in deployment outputs")

			By("creating a customer-managed disk encryption set readable by the cluster identities")
			Expect(clusterParams.UserAssignedIdentitiesProfile).NotTo(BeNil(), "cluster params missing UserAssignedIdentitiesProfile")
			Expect(clusterParams.UserAssignedIdentitiesProfile.ServiceManagedIdentity).NotTo(BeNil(), "cluster params missing ServiceManagedIdentity resource ID")
			serviceMIPrincipalID, err := tc.GetUserAssignedIdentityPrincipalID(ctx, *clusterParams.UserAssignedIdentitiesProfile.ServiceManagedIdentity)
			Expect(err).NotTo(HaveOccurred(), "failed to resolve service managed identity principal ID")
			clusterAPIAzureMIResourceID := clusterParams.UserAssignedIdentitiesProfile.ControlPlaneOperators["cluster-api-azure"]
			Expect(clusterAPIAzureMIResourceID).NotTo(BeNil(), "cluster params missing cluster-api-azure control plane operator identity")
			clusterAPIAzureMIPrincipalID, err := tc.GetUserAssignedIdentityPrincipalID(ctx, *clusterAPIAzureMIResourceID)
			Expect(err).NotTo(HaveOccurred(), "failed to resolve cluster-api-azure managed identity principal ID")
			miMockPrincipalID, err := framework.MIMockPrincipalID()
			Expect(err).NotTo(HaveOccurred(), "failed to resolve MSI mock principal for disk encryption set roles")
			desResourceID, err := tc.CreateDiskEncryptionSet(ctx, *resourceGroup.Name, desKeyVaultName, customerClusterName, tc.Location(),
				serviceMIPrincipalID, clusterAPIAzureMIPrincipalID, miMockPrincipalID)
			Expect(err).NotTo(HaveOccurred(), "failed to create disk encryption set for node pool %q", customerNodePoolNameA)

			By("generating SSH key pair for authorized CIDR VM")
			sshPublicKey, _, err := framework.GenerateSSHKeyPair()
			Expect(err).NotTo(HaveOccurred(), "failed to generate SSH key pair for authorized CIDR VM")

			By("deploying a VM to source the authorized public IP")
			vmName := fmt.Sprintf("%s-test-vm", customerClusterName)
			// Use a restriction-aware VM size selector to reduce SkuNotAvailable flakiness.
			vmSize, err := tc.SelectVMSize(ctx, framework.JumpboxVMSizeSelector())
			Expect(err).NotTo(HaveOccurred(), "failed to resolve a jumpbox VM size; check VM SKU restrictions/quota for the test subscription in %s", tc.Location())
			var vmDeployment *armresources.DeploymentExtended
			var deployErr error
			for attempt := 0; attempt < 3; attempt++ {
				vmDeployment, deployErr = tc.CreateBicepTemplateAndWait(ctx,
					framework.WithTemplateFromFS(TestArtifactsFS, "test-artifacts/generated-test-artifacts/modules/test-vm.json"),
					framework.WithDeploymentName("test-vm"),
					framework.WithScope(framework.BicepDeploymentScopeResourceGroup),
					framework.WithClusterResourceGroup(*resourceGroup.Name),
					framework.WithParameters(map[string]any{
						"vmName":       vmName,
						"vnetName":     clusterParams.VnetName,
						"subnetName":   clusterParams.SubnetName,
						"sshPublicKey": sshPublicKey,
						"vmSize":       vmSize,
					}),
					framework.WithTimeout(30*time.Minute),
				)
				if deployErr == nil || !strings.Contains(deployErr.Error(), "SkuNotAvailable") {
					break
				}
				time.Sleep(20 * time.Second)
			}
			Expect(deployErr).NotTo(HaveOccurred(), "failed to deploy authorized CIDR VM")

			By("extracting VM and test runner public IPs to configure authorized CIDRs")
			vmPublicIP, err := framework.GetOutputValueString(vmDeployment, "publicIP")
			Expect(err).NotTo(HaveOccurred(), "failed to extract VM public IP from deployment outputs")
			Expect(vmPublicIP).NotTo(BeEmpty(), "VM public IP should not be empty in deployment outputs")
			vmCIDR := fmt.Sprintf("%s/32", vmPublicIP)

			testRunnerPublicIP, err := publicip.DiscoverIPv4(ctx)
			Expect(err).NotTo(HaveOccurred(), "failed to resolve test runner public IP")
			testRunnerCIDR := testRunnerPublicIP.String() + "/32"

			// Authorize only the VM's IP for now. The test runner's IP is deliberately excluded
			// so that we can verify below (via a direct connection attempt from the test runner)
			// that the authorized CIDR restriction is actually enforced for external callers.
			// The test runner's IP is added after the negative check via a cluster update.
			clusterParams.AuthorizedCIDRs = []*string{to.Ptr(vmCIDR)}

			By("creating cluster resource payload with private key vault visibility and image digest mirrors")
			imageDigestMirrors := []*hcpsdk20251223preview.ImageDigestMirror{
				{
					Source:  to.Ptr(idmsSource),
					Mirrors: []*string{to.Ptr(idmsMirror)},
				},
			}
			clusterResource, err := framework.BuildHCPClusterFromParams20251223(clusterParams, tc.Location(), imageDigestMirrors)
			Expect(err).NotTo(HaveOccurred(), "failed to build v20251223 cluster resource payload")
			if clusterResource.Properties != nil &&
				clusterResource.Properties.Etcd != nil &&
				clusterResource.Properties.Etcd.DataEncryption != nil &&
				clusterResource.Properties.Etcd.DataEncryption.CustomerManaged != nil &&
				clusterResource.Properties.Etcd.DataEncryption.CustomerManaged.Kms != nil {
				clusterResource.Properties.Etcd.DataEncryption.CustomerManaged.Kms.Visibility = to.Ptr(hcpsdk20251223preview.KeyVaultVisibilityPrivate)
			}

			By("creating the HCP cluster with aggregated settings")
			_, err = framework.CreateHCPClusterAndWait20251223(
				ctx,
				GinkgoLogr,
				tc.Get20251223ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient(),
				*resourceGroup.Name,
				customerClusterName,
				clusterResource,
				framework.ClusterCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create HCP cluster %q with aggregated settings", customerClusterName)

			By("verifying cluster properties for key vault visibility, image registry, IDMS, etcd data encryption and authorized CIDRs")
			cluster, err := tc.Get20251223ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient().Get(ctx, *resourceGroup.Name, customerClusterName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to get HCP cluster %q", customerClusterName)
			Expect(cluster.Properties).ToNot(BeNil(), "cluster %q Properties was nil", customerClusterName)
			Expect(cluster.Properties.Etcd).ToNot(BeNil(), "cluster %q Properties.Etcd was nil", customerClusterName)
			Expect(cluster.Properties.Etcd.DataEncryption).ToNot(BeNil(), "cluster %q Properties.Etcd.DataEncryption was nil", customerClusterName)
			Expect(cluster.Properties.Etcd.DataEncryption.KeyManagementMode).ToNot(BeNil(), "cluster %q Properties.Etcd.DataEncryption.KeyManagementMode was nil", customerClusterName)
			Expect(*cluster.Properties.Etcd.DataEncryption.KeyManagementMode).To(Equal(hcpsdk20251223preview.EtcdDataEncryptionKeyManagementModeTypeCustomerManaged), "cluster %q etcd data encryption key management mode should be CustomerManaged", customerClusterName)
			Expect(cluster.Properties.Etcd.DataEncryption.CustomerManaged).ToNot(BeNil(), "cluster %q Properties.Etcd.DataEncryption.CustomerManaged was nil", customerClusterName)
			Expect(cluster.Properties.Etcd.DataEncryption.CustomerManaged.Kms).ToNot(BeNil(), "cluster %q Properties.Etcd.DataEncryption.CustomerManaged.Kms was nil", customerClusterName)
			Expect(cluster.Properties.Etcd.DataEncryption.CustomerManaged.Kms.Visibility).ToNot(BeNil(), "cluster %q Properties.Etcd.DataEncryption.CustomerManaged.Kms.Visibility was nil", customerClusterName)
			Expect(*cluster.Properties.Etcd.DataEncryption.CustomerManaged.Kms.Visibility).To(Equal(hcpsdk20251223preview.KeyVaultVisibilityPrivate), "cluster %q key vault visibility should be Private", customerClusterName)
			Expect(cluster.Properties.ClusterImageRegistry).ToNot(BeNil(), "cluster %q Properties.ClusterImageRegistry was nil", customerClusterName)
			Expect(cluster.Properties.ClusterImageRegistry.State).ToNot(BeNil(), "cluster %q Properties.ClusterImageRegistry.State was nil", customerClusterName)
			Expect(*cluster.Properties.ClusterImageRegistry.State).To(Equal(hcpsdk20251223preview.ClusterImageRegistryStateDisabled), "cluster %q image registry state should be Disabled", customerClusterName)
			Expect(cluster.Properties.ImageDigestMirrors).NotTo(BeEmpty(), "cluster %q ImageDigestMirrors should not be empty", customerClusterName)
			Expect(ptr.Deref(cluster.Properties.ImageDigestMirrors[0].Source, "")).To(Equal(idmsSource), "cluster %q ImageDigestMirror source should be %s", customerClusterName, idmsSource)
			Expect(cluster.Properties.ImageDigestMirrors[0].Mirrors).NotTo(BeEmpty(), "cluster %q ImageDigestMirror mirrors list should not be empty", customerClusterName)
			Expect(ptr.Deref(cluster.Properties.ImageDigestMirrors[0].Mirrors[0], "")).To(Equal(idmsMirror), "cluster %q ImageDigestMirror mirror should be %s", customerClusterName, idmsMirror)
			Expect(cluster.Properties.API).ToNot(BeNil(), "cluster %q Properties.API was nil", customerClusterName)
			Expect(cluster.Properties.API.URL).ToNot(BeNil(), "cluster %q Properties.API.URL was nil", customerClusterName)
			apiURL := *cluster.Properties.API.URL
			Expect(cluster.Properties.API.AuthorizedCIDRs).To(HaveLen(1), "cluster %q should have exactly one authorized CIDR (VM only)", customerClusterName)
			Expect(cluster.Properties.API.AuthorizedCIDRs[0]).NotTo(BeNil(), "cluster %q authorized CIDR[0] should not be nil", customerClusterName)
			Expect(*cluster.Properties.API.AuthorizedCIDRs[0]).To(Equal(vmCIDR), "cluster %q authorized CIDR should match the VM public IP", customerClusterName)

			By("getting admin credentials")
			adminRESTConfig, err := tc.GetAdminRESTConfigForHCPCluster20240610(
				ctx,
				tc.Get20240610ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient(),
				*resourceGroup.Name,
				customerClusterName,
				framework.GetAdminRESTConfigTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to get admin REST config for cluster %q", customerClusterName)
			// This test runs many parallel Kubernetes clients/verifiers; raise the client-go
			// defaults (QPS=5, Burst=10) so API calls are not artificially throttled.
			adminRESTConfig.QPS = 50
			adminRESTConfig.Burst = 100
			adminKubeconfig, err := framework.GenerateKubeconfig(adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to generate admin kubeconfig for Helm installation")

			By("verifying that the test runner is blocked by the authorized CIDR restriction")
			// The test runner's IP is not yet in the authorized CIDR list, so a direct connection
			// from the test runner to the cluster's public API endpoint should be rejected.
			// Note: VNet-internal traffic (e.g. from the VM) bypasses this restriction, so
			// the test runner is the only reliable "external" caller we can use here.
			err = framework.TestHTTPSConnectivity(ctx, apiURL+"/healthz", 10*time.Second, true)
			Expect(err).To(HaveOccurred(), "connection from test runner (IP %s, not in authorized CIDRs) should be blocked by cluster %q API server", testRunnerPublicIP, customerClusterName)
			GinkgoWriter.Printf("Connection from test runner was correctly blocked: %v\n", err)

			By("updating the cluster to add the test runner IP to the authorized CIDR list")
			cluster.Properties.API.AuthorizedCIDRs = []*string{to.Ptr(vmCIDR), to.Ptr(testRunnerCIDR)}
			// The cluster we just Got has a fully populated UserAssignedIdentities map
			// (ClientID/PrincipalID set by ARM). Re-sending those populated values on this
			// PUT is rejected by ARM with InvalidIdentityValues; existing identities must be
			// echoed back as empty objects.
			framework.ClearUserAssignedIdentityValues20251223(cluster.Identity)
			cidrUpdatePoller, err := tc.Get20251223ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient().BeginCreateOrUpdate(
				ctx,
				*resourceGroup.Name,
				customerClusterName,
				cluster.HcpOpenShiftCluster,
				nil,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to begin cluster %q authorized CIDR update", customerClusterName)
			const cidrUpdateTimeout = 10 * time.Minute
			cidrUpdateCtx, cidrUpdateCancel := context.WithTimeout(ctx, cidrUpdateTimeout)
			defer cidrUpdateCancel()
			_, err = cidrUpdatePoller.PollUntilDone(cidrUpdateCtx, &runtime.PollUntilDoneOptions{
				Frequency: framework.StandardPollInterval,
			})
			Expect(err).NotTo(HaveOccurred(), "failed to update cluster %q authorized CIDRs to include test runner IP", customerClusterName)

			By("verifying customer-specified image digest mirrors are present in the cluster ImageDigestMirrorSet")
			// Verify after authorized CIDRs include the test runner so the Kubernetes API is reachable.
			expectedMirrors := []verifiers.ImageDigestMirrorExpectation{
				{
					Source:             idmsSource,
					Mirrors:            []configv1.ImageMirror{idmsMirror},
					MirrorSourcePolicy: configv1.AllowContactingSource,
				},
			}
			idmsVerifier := verifiers.VerifyImageDigestMirrorSets(expectedMirrors)
			Eventually(func() error {
				verifyErr := idmsVerifier.Verify(ctx, adminRESTConfig)
				if verifyErr != nil {
					GinkgoLogr.Info("Verifier check", "name", idmsVerifier.Name(), "status", "failed", "error", verifyErr.Error())
				}
				return verifyErr
			}, 1*time.Minute, 15*time.Second).Should(Succeed(), "ImageDigestMirrorSet CRDs should exist on cluster %q", customerClusterName)

			By("disabling kube-proxy in the cluster network operator")
			opClient, err := operatorclient.NewForConfig(adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to create operator client from admin REST config")
			networkPatch := []byte(`{"spec":{"deployKubeProxy":false}}`)
			Eventually(func(g Gomega) {
				_, patchErr := opClient.OperatorV1().Networks().Patch(ctx, "cluster", types.MergePatchType, networkPatch, metav1.PatchOptions{})
				g.Expect(patchErr).NotTo(HaveOccurred(), "failed to disable kube-proxy via network operator patch")
			}, 5*time.Minute, 10*time.Second).Should(Succeed(), "kube-proxy disable patch should succeed")

			By("providing a Multus-compatible custom CNI conflist for Cilium")
			err = framework.EnsureCiliumCNIConfigMap(ctx, adminRESTConfig, ciliumNamespace, framework.CiliumCNIConfigMapName, framework.CiliumConflistNone)
			Expect(err).NotTo(HaveOccurred(), "failed to create Cilium CNI conflist ConfigMap")

			By("installing cilium with kube-proxy replacement enabled via Helm SDK")
			// k8sServiceHost/k8sServicePort must point at the local kube-apiserver-proxy
			// static pod (HAProxy) that HyperShift embeds via ignition/MachineConfig on
			// every node, listening at the fixed, well-known address 172.20.0.1:6443.
			// It is host-networked and up before kubelet/CNI, and forwards to the real
			// control plane using a certificate trusted by the in-cluster CA bundle.
			//
			// This must NOT be the in-cluster Kubernetes Service ClusterIP: with
			// kube-proxy disabled, nothing routes packets to the ClusterIP until
			// Cilium's own eBPF datapath is programmed by the running agent - but the
			// "config" init container needs to reach the API server *before* the agent
			// starts, causing a bootstrap deadlock (config container stuck in
			// CrashLoopBackOff dialing the ClusterIP, CNI conf never written, node
			// stuck NotReady forever).
			//
			// It also must NOT be the external HCP API hostname (e.g. from the admin
			// kubeconfig): that endpoint is served through a different TLS-terminating
			// layer (shared ingress/router) whose certificate isn't trusted by the
			// standard in-cluster CA bundle, causing the config init container to fail
			// with "certificate signed by unknown authority".
			//
			// See test/e2e/cluster_create_complex_cilium_kv.go and the "kube-apiserver-
			// proxy" static pod documented in test/e2e/region_upgrade.go for the same
			// established convention.
			ciliumValues := map[string]any{
				"cni": map[string]any{
					"uninstall": false,
					"binPath":   "/var/lib/cni/bin",
					"confPath":  "/var/run/multus/cni/net.d",
					"configMap": framework.CiliumCNIConfigMapName,
				},
				"kubeProxyReplacement": true,
				"k8sServiceHost":       "172.20.0.1",
				"k8sServicePort":       6443,
				"ipam": map[string]any{
					"mode": "cluster-pool",
					"operator": map[string]any{
						"clusterPoolIPv4PodCIDRList": clusterParams.Network.PodCIDR,
						"clusterPoolIPv4MaskSize":    clusterParams.Network.HostPrefix,
					},
				},
				"cluster": map[string]any{
					"name": customerClusterName,
				},
				"operator": map[string]any{
					"replicas": 1,
				},
				"routingMode":    "tunnel",
				"tunnelProtocol": "vxlan",
			}
			err = framework.InstallCiliumChart(ctx, ciliumVersion, ciliumValues, adminKubeconfig, ciliumNamespace)
			Expect(err).NotTo(HaveOccurred(), "failed to install Cilium chart via Helm SDK")

			By("creating a node pool with autoscaling, encryption at host and a customer-managed disk encryption set")
			// This pool is created with autoscaling bounds; the test only checks that
			// those bounds are stored and that at least Min nodes join. It does not
			// create pending workload or otherwise raise desired capacity.
			nodePoolParamsA := framework.NewDefaultNodePoolParams20251223()
			nodePoolParamsA.ClusterName = customerClusterName
			nodePoolParamsA.NodePoolName = customerNodePoolNameA
			nodePoolParamsA.VMSize = nodePoolAVMSize
			nodePoolParamsA.AutoRepair = true
			nodePoolParamsA.EnableEncryptionAtHost = true
			nodePoolParamsA.EncryptionSetID = desResourceID
			nodePoolParamsA.AutoScaling = &framework.NodePoolAutoScalingParams{
				Min: autoscalingMin,
				Max: autoscalingMax,
			}
			nodePoolParamsA.Labels = []*hcpsdk20251223preview.Label{
				{
					Key:   to.Ptr(nodeLabelKey),
					Value: to.Ptr(nodeLabelValue),
				},
			}
			nodePoolErrA := tc.CreateNodePoolFromParam20251223(
				ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				clusterParams.ManagedResourceGroupName,
				customerClusterName,
				nodePoolParamsA,
				framework.NodePoolCreationTimeout,
			)
			// We delay checking the error on purpose to get more details
			// about the issue by running the verifiers.

			By("allowing DNS pods to reach the kube-apiserver-proxy via CiliumNetworkPolicy (OCP >= 4.22 only)")
			err = framework.EnsureDNSAllowHostAPIServerCiliumNetworkPolicy(ctx, adminRESTConfig, framework.NodePoolCreationTimeout)
			Expect(err).NotTo(HaveOccurred(), "failed to create CiliumNetworkPolicy allowing DNS pods to reach the kube-apiserver-proxy")

			By("checking that cilium is running and nodes are in Ready state")
			err = verifiers.VerifyHCPCluster(ctx, adminRESTConfig, verifiers.VerifyNodesReady(), verifiers.VerifyCiliumOperational(ciliumNamespace, "k8s-app=cilium"))
			Expect(errors.Join(err, nodePoolErrA)).NotTo(HaveOccurred(), "failed to verify cilium is running and nodes are Ready for cluster %q", customerClusterName)

			By("checking that network works via a simple web app and connectivity checks")
			err = verifiers.VerifyHCPCluster(ctx, adminRESTConfig, verifiers.VerifySimpleWebApp(), verifiers.VerifyCiliumConnectivityChecks(ciliumVersion))
			Expect(err).NotTo(HaveOccurred(), "failed to run simple web app and connectivity check app with cilium CNI")

			By("creating a second node pool with labels, NoSchedule taints, an ephemeral OS disk and encryption at host")
			// Keep NoSchedule only on this pool so general workloads still schedule on np-a.
			// Ephemeral OS disks place the OS disk on the host cache/temp disk, so with
			// encryption at host the OS disk itself is encrypted on the host (platform-managed
			// keys), and Cilium's eBPF datapath runs on top of it. Ephemeral OS disks require
			// autoRepair.
			nodePoolParamsB := framework.NewDefaultNodePoolParams20251223()
			nodePoolParamsB.ClusterName = customerClusterName
			nodePoolParamsB.NodePoolName = customerNodePoolNameB
			nodePoolParamsB.Replicas = int32(1)
			nodePoolParamsB.VMSize = nodePoolBVMSize
			nodePoolParamsB.DiskType = hcpsdk20251223preview.OsDiskTypeEphemeral
			nodePoolParamsB.AutoRepair = true
			nodePoolParamsB.EnableEncryptionAtHost = true
			nodePoolParamsB.Labels = []*hcpsdk20251223preview.Label{
				{
					Key:   to.Ptr(nodeLabelKey),
					Value: to.Ptr(nodeLabelValue),
				},
			}
			nodePoolParamsB.Taints = []*hcpsdk20251223preview.Taint{
				{
					Key:    to.Ptr(nodeTaintKey),
					Value:  to.Ptr(nodeTaintValue),
					Effect: to.Ptr(hcpsdk20251223preview.EffectNoSchedule),
				},
			}
			nodePoolErrB := tc.CreateNodePoolFromParam20251223(
				ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				clusterParams.ManagedResourceGroupName,
				customerClusterName,
				nodePoolParamsB,
				framework.NodePoolCreationTimeout,
			)
			// We delay checking the error on purpose to get more details
			// about the issue by running the verifiers.

			By("checking that cilium is running and all nodes are in Ready state")
			err = verifiers.VerifyHCPCluster(ctx, adminRESTConfig, verifiers.VerifyNodesReady(), verifiers.VerifyCiliumOperational(ciliumNamespace, "k8s-app=cilium"))
			Expect(errors.Join(err, nodePoolErrB)).NotTo(HaveOccurred(), "failed to verify cilium is running and nodes are Ready for cluster %q", customerClusterName)

			By("checking that network works via a simple web app and connectivity checks")
			err = verifiers.VerifyHCPCluster(ctx, adminRESTConfig, verifiers.VerifySimpleWebApp(), verifiers.VerifyCiliumConnectivityChecks(ciliumVersion))
			Expect(err).NotTo(HaveOccurred(), "failed to run simple web app and connectivity check app with cilium CNI")

			By("verifying node pools report encryption at host, OS disk configuration, autoscaling configuration, labels, and taints")
			nodePoolClient := tc.Get20251223ClientFactoryOrDie(ctx).NewNodePoolsClient()
			nodePoolA, err := framework.GetNodePool20251223(ctx, nodePoolClient, *resourceGroup.Name, customerClusterName, customerNodePoolNameA)
			Expect(err).NotTo(HaveOccurred(), "failed to get node pool %q", customerNodePoolNameA)
			Expect(nodePoolA.Properties).ToNot(BeNil(), "node pool %q Properties was nil", customerNodePoolNameA)
			Expect(nodePoolA.Properties.Platform).ToNot(BeNil(), "node pool %q Properties.Platform was nil", customerNodePoolNameA)
			Expect(nodePoolA.Properties.Platform.OSDisk).ToNot(BeNil(), "node pool %q Properties.Platform.OSDisk was nil", customerNodePoolNameA)
			Expect(ptr.Deref(nodePoolA.Properties.Platform.EnableEncryptionAtHost, false)).To(BeTrue(), "node pool %q should have encryption at host enabled", customerNodePoolNameA)
			Expect(nodePoolA.Properties.Platform.OSDisk.EncryptionSetID).ToNot(BeNil(), "node pool %q should specify the customer-managed OSDisk EncryptionSetID", customerNodePoolNameA)
			Expect(strings.EqualFold(*nodePoolA.Properties.Platform.OSDisk.EncryptionSetID, desResourceID)).To(BeTrue(),
				"node pool %q OSDisk EncryptionSetID %q should match the disk encryption set %q", customerNodePoolNameA, *nodePoolA.Properties.Platform.OSDisk.EncryptionSetID, desResourceID)
			Expect(ptr.Deref(nodePoolA.Properties.Platform.OSDisk.DiskType, "")).To(Equal(hcpsdk20251223preview.OsDiskTypeManaged), "node pool %q should use a managed OS disk", customerNodePoolNameA)
			Expect(nodePoolA.Properties.AutoScaling).NotTo(BeNil(), "node pool %q AutoScaling was nil", customerNodePoolNameA)
			Expect(nodePoolA.Properties.AutoScaling.Min).To(Equal(to.Ptr(autoscalingMin)), "node pool %q autoscaling min should be %d", customerNodePoolNameA, autoscalingMin)
			Expect(nodePoolA.Properties.AutoScaling.Max).To(Equal(to.Ptr(autoscalingMax)), "node pool %q autoscaling max should be %d", customerNodePoolNameA, autoscalingMax)
			Expect(nodePoolA.Properties.Labels).To(HaveLen(1), "node pool %q should have exactly one label", customerNodePoolNameA)
			Expect(ptr.Deref(nodePoolA.Properties.Labels[0].Key, "")).To(Equal(nodeLabelKey), "node pool %q label key should be %s", customerNodePoolNameA, nodeLabelKey)
			Expect(ptr.Deref(nodePoolA.Properties.Labels[0].Value, "")).To(Equal(nodeLabelValue), "node pool %q label value should be %s", customerNodePoolNameA, nodeLabelValue)

			nodePoolB, err := framework.GetNodePool20251223(ctx, nodePoolClient, *resourceGroup.Name, customerClusterName, customerNodePoolNameB)
			Expect(err).NotTo(HaveOccurred(), "failed to get node pool %q", customerNodePoolNameB)
			Expect(nodePoolB.Properties).ToNot(BeNil(), "node pool %q Properties was nil", customerNodePoolNameB)
			Expect(nodePoolB.Properties.Platform).ToNot(BeNil(), "node pool %q Properties.Platform was nil", customerNodePoolNameB)
			Expect(nodePoolB.Properties.Platform.OSDisk).ToNot(BeNil(), "node pool %q Properties.Platform.OSDisk was nil", customerNodePoolNameB)
			Expect(ptr.Deref(nodePoolB.Properties.Platform.EnableEncryptionAtHost, false)).To(BeTrue(), "node pool %q should have encryption at host enabled", customerNodePoolNameB)
			Expect(ptr.Deref(nodePoolB.Properties.Platform.OSDisk.DiskType, "")).To(Equal(hcpsdk20251223preview.OsDiskTypeEphemeral), "node pool %q should use an ephemeral OS disk", customerNodePoolNameB)
			Expect(nodePoolB.Properties.Platform.OSDisk.EncryptionSetID).To(BeNil(), "node pool %q should not specify an OSDisk EncryptionSetID when platform-managed disk encryption is expected", customerNodePoolNameB)
			Expect(ptr.Deref(nodePoolB.Properties.AutoRepair, false)).To(BeTrue(), "node pool %q should have autoRepair enabled as required by ephemeral OS disks", customerNodePoolNameB)
			Expect(nodePoolB.Properties.Labels).To(HaveLen(1), "node pool %q should have exactly one label", customerNodePoolNameB)
			Expect(ptr.Deref(nodePoolB.Properties.Labels[0].Key, "")).To(Equal(nodeLabelKey), "node pool %q label key should be %s", customerNodePoolNameB, nodeLabelKey)
			Expect(ptr.Deref(nodePoolB.Properties.Labels[0].Value, "")).To(Equal(nodeLabelValue), "node pool %q label value should be %s", customerNodePoolNameB, nodeLabelValue)
			Expect(nodePoolB.Properties.Taints).To(HaveLen(1), "node pool %q should have exactly one taint", customerNodePoolNameB)
			Expect(ptr.Deref(nodePoolB.Properties.Taints[0].Key, "")).To(Equal(nodeTaintKey), "node pool %q taint key should be %s", customerNodePoolNameB, nodeTaintKey)
			Expect(ptr.Deref(nodePoolB.Properties.Taints[0].Value, "")).To(Equal(nodeTaintValue), "node pool %q taint value should be %s", customerNodePoolNameB, nodeTaintValue)
			Expect(ptr.Deref(nodePoolB.Properties.Taints[0].Effect, "")).To(Equal(hcpsdk20251223preview.EffectNoSchedule), "node pool %q taint effect should be NoSchedule", customerNodePoolNameB)

			By("verifying the Azure VMs have encryption at host, the customer-managed OS disk key and the ephemeral OS disk")
			computeFactory := tc.GetARMComputeClientFactoryOrDie(ctx)
			err = verifiers.VerifyHCPCluster(ctx, adminRESTConfig,
				verifiers.VerifyVMEncryptionAtHost(computeFactory, clusterParams.ManagedResourceGroupName, customerNodePoolNameA),
				verifiers.VerifyVMOSDiskCustomerEncryption(computeFactory, clusterParams.ManagedResourceGroupName, customerNodePoolNameA, desResourceID),
				verifiers.VerifyVMEncryptionAtHost(computeFactory, clusterParams.ManagedResourceGroupName, customerNodePoolNameB),
				verifiers.VerifyVMEphemeralOSDisk(computeFactory, clusterParams.ManagedResourceGroupName, customerNodePoolNameB),
			)
			Expect(err).NotTo(HaveOccurred(), "failed to verify node pool VM encryption at host, customer-managed OS disk encryption and ephemeral OS disk for cluster %q", customerClusterName)

			By("verifying labels and taints persisted onto cluster nodes")
			// VerifyNodesReady only asserts that some nodes are Ready; poll until each
			// pool has joined with the labels/taints configured on that pool.
			kubeClient, err := kubernetes.NewForConfig(adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to create kubernetes client for node label/taint verification")
			var lastLabelTaintState string
			Eventually(func(g Gomega) {
				nodes, listErr := kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
				g.Expect(listErr).NotTo(HaveOccurred(), "failed to list nodes for label/taint verification")
				g.Expect(nodes.Items).NotTo(BeEmpty(), "cluster %q should have at least one node", customerClusterName)

				poolANodes, selectErr := framework.SelectNodesBelongingToNodePool(nodes.Items, customerNodePoolNameA)
				g.Expect(selectErr).NotTo(HaveOccurred(), "failed to select nodes belonging to node pool %q", customerNodePoolNameA)
				poolBNodes, selectErr := framework.SelectNodesBelongingToNodePool(nodes.Items, customerNodePoolNameB)
				g.Expect(selectErr).NotTo(HaveOccurred(), "failed to select nodes belonging to node pool %q", customerNodePoolNameB)

				poolALabeled := framework.HasNodeLabel(poolANodes, nodeLabelKey, nodeLabelValue, len(poolANodes))
				poolATainted := framework.HasNodeTaint(poolANodes, nodeTaintKey, nodeTaintValue, corev1.TaintEffectNoSchedule)
				poolBLabeled := framework.HasNodeLabel(poolBNodes, nodeLabelKey, nodeLabelValue, len(poolBNodes))
				poolBTainted := framework.HasNodeTaint(poolBNodes, nodeTaintKey, nodeTaintValue, corev1.TaintEffectNoSchedule, 1)
				state := fmt.Sprintf("np-a nodes=%d labeled=%t tainted=%t; np-b nodes=%d labeled=%t tainted=%t",
					len(poolANodes), poolALabeled, poolATainted, len(poolBNodes), poolBLabeled, poolBTainted)
				if state != lastLabelTaintState {
					GinkgoWriter.Printf("waiting for node labels/taints: %s\n", state)
					lastLabelTaintState = state
				}

				g.Expect(len(poolANodes)).To(BeNumerically(">=", int(autoscalingMin)),
					"node pool %q should have at least %d nodes (autoscaling min), found %d", customerNodePoolNameA, autoscalingMin, len(poolANodes))
				g.Expect(poolALabeled).To(BeTrue(),
					"all nodes in node pool %q should have label %s=%s", customerNodePoolNameA, nodeLabelKey, nodeLabelValue)
				g.Expect(poolATainted).To(BeFalse(),
					"node pool %q should not have taint %s=%s:NoSchedule", customerNodePoolNameA, nodeTaintKey, nodeTaintValue)

				g.Expect(poolBNodes).To(HaveLen(1),
					"node pool %q should have 1 node, found %d", customerNodePoolNameB, len(poolBNodes))
				g.Expect(poolBLabeled).To(BeTrue(),
					"all nodes in node pool %q should have label %s=%s", customerNodePoolNameB, nodeLabelKey, nodeLabelValue)
				g.Expect(poolBTainted).To(BeTrue(),
					"exactly one node in node pool %q should have taint %s=%s:NoSchedule", customerNodePoolNameB, nodeTaintKey, nodeTaintValue)
			}, 15*time.Minute, 15*time.Second).Should(Succeed(),
				"node labels/taints should appear on the intended node pools of cluster %q", customerClusterName)

			By("verifying Cilium connectivity across node pools, with endpoints pinned to the tainted ephemeral/encryption-at-host pool")
			// The earlier connectivity checks run without tolerations, so the NoSchedule
			// taint keeps every pod on np-a and np-b's datapath is never exercised.
			// Pin echo-b (and the checks that must share its node) plus the pod-to-a*
			// clients to np-b, and echo-a plus the multi-node clients to np-a, so traffic
			// flows in both directions between the two pools.
			nodes, err := kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
			Expect(err).NotTo(HaveOccurred(), "failed to list nodes to resolve node pool selectors for cross-pool connectivity checks")
			poolANodes, err := framework.SelectNodesBelongingToNodePool(nodes.Items, customerNodePoolNameA)
			Expect(err).NotTo(HaveOccurred(), "failed to select nodes belonging to node pool %q", customerNodePoolNameA)
			Expect(poolANodes).NotTo(BeEmpty(), "node pool %q should have nodes for cross-pool connectivity checks", customerNodePoolNameA)
			poolBNodes, err := framework.SelectNodesBelongingToNodePool(nodes.Items, customerNodePoolNameB)
			Expect(err).NotTo(HaveOccurred(), "failed to select nodes belonging to node pool %q", customerNodePoolNameB)
			Expect(poolBNodes).NotTo(BeEmpty(), "node pool %q should have nodes for cross-pool connectivity checks", customerNodePoolNameB)
			err = verifiers.VerifyCiliumConnectivityChecks(ciliumVersion, verifiers.WithCrossNodePoolPlacement(
				verifiers.NodePlacement{
					NodeSelector: map[string]string{hypershiftv1beta1.NodePoolLabel: poolANodes[0].Labels[hypershiftv1beta1.NodePoolLabel]},
				},
				verifiers.NodePlacement{
					NodeSelector: map[string]string{hypershiftv1beta1.NodePoolLabel: poolBNodes[0].Labels[hypershiftv1beta1.NodePoolLabel]},
					Tolerations: []corev1.Toleration{{
						Key:      nodeTaintKey,
						Operator: corev1.TolerationOpEqual,
						Value:    nodeTaintValue,
						Effect:   corev1.TaintEffectNoSchedule,
					}},
				},
			)).Verify(ctx, adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "Cilium connectivity checks between node pools %q and %q failed", customerNodePoolNameA, customerNodePoolNameB)

			By("creating an external OIDC auth provider and verifying its state")
			app, sp, err := tc.NewAppRegistrationWithServicePrincipal(ctx)
			Expect(err).NotTo(HaveOccurred(), "failed to create app registration for external OIDC configuration")
			graphClient, err := tc.GetGraphClient(ctx)
			Expect(err).NotTo(HaveOccurred(), "failed to get Microsoft Graph client for external OIDC configuration")
			pass, err := graphClient.AddPassword(ctx, app.ID, "agg-ext-auth-pass", time.Now(), time.Now().Add(24*time.Hour))
			Expect(err).NotTo(HaveOccurred(), "failed to add client secret to app registration for external OIDC configuration")
			extAuth := hcpsdk20240610preview.ExternalAuth{
				Properties: &hcpsdk20240610preview.ExternalAuthProperties{
					Issuer: &hcpsdk20240610preview.TokenIssuerProfile{
						URL:       to.Ptr(fmt.Sprintf("https://login.microsoftonline.com/%s/v2.0", tc.TenantID())),
						Audiences: []*string{to.Ptr(app.AppID)},
					},
					Claim: &hcpsdk20240610preview.ExternalAuthClaimProfile{
						Mappings: &hcpsdk20240610preview.TokenClaimMappingsProfile{
							Username: &hcpsdk20240610preview.UsernameClaimProfile{
								Claim:        to.Ptr("sub"),
								PrefixPolicy: to.Ptr(hcpsdk20240610preview.UsernameClaimPrefixPolicyPrefix),
								Prefix:       to.Ptr(externalAuthSubjectPrefix),
							},
							Groups: &hcpsdk20240610preview.GroupClaimProfile{
								Claim: to.Ptr("groups"),
							},
						},
					},
					Clients: []*hcpsdk20240610preview.ExternalAuthClientProfile{
						{
							ClientID: to.Ptr(app.AppID),
							Component: &hcpsdk20240610preview.ExternalAuthClientComponentProfile{
								Name:                to.Ptr("console"),
								AuthClientNamespace: to.Ptr("openshift-console"),
							},
							Type: to.Ptr(hcpsdk20240610preview.ExternalAuthClientTypeConfidential),
						},
						{
							ClientID: to.Ptr(app.AppID),
							Component: &hcpsdk20240610preview.ExternalAuthClientComponentProfile{
								Name:                to.Ptr("cli"),
								AuthClientNamespace: to.Ptr("openshift-console"),
							},
							Type: to.Ptr(hcpsdk20240610preview.ExternalAuthClientTypePublic),
						},
					},
				},
			}
			_, err = framework.CreateOrUpdateExternalAuthAndWait20240610(
				ctx,
				tc.Get20240610ClientFactoryOrDie(ctx).NewExternalAuthsClient(),
				*resourceGroup.Name,
				customerClusterName,
				customerExternalAuthName,
				extAuth,
				framework.ExternalAuthCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create external auth config %q for cluster %q", customerExternalAuthName, customerClusterName)
			extAuthResult, err := framework.GetExternalAuth20240610(
				ctx,
				tc.Get20240610ClientFactoryOrDie(ctx).NewExternalAuthsClient(),
				*resourceGroup.Name,
				customerClusterName,
				customerExternalAuthName,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to get external auth config %q for cluster %q", customerExternalAuthName, customerClusterName)
			Expect(extAuthResult.Properties).ToNot(BeNil(), "external auth %q Properties was nil", customerExternalAuthName)
			Expect(extAuthResult.Properties.ProvisioningState).ToNot(BeNil(), "external auth %q ProvisioningState was nil", customerExternalAuthName)
			Expect(*extAuthResult.Properties.ProvisioningState).To(Equal(hcpsdk20240610preview.ExternalAuthProvisioningStateSucceeded), "external auth %q provisioning state should be Succeeded", customerExternalAuthName)

			By("creating a cluster role binding for the external OIDC subject")
			clusterRoleBindingName := "agg-external-auth-cluster-admin"
			clusterRoleBindingSubject := externalAuthSubjectPrefix + sp.ID
			_, err = kubeClient.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: clusterRoleBindingName},
				RoleRef: rbacv1.RoleRef{
					APIGroup: "rbac.authorization.k8s.io",
					Kind:     "ClusterRole",
					Name:     "cluster-admin",
				},
				Subjects: []rbacv1.Subject{{
					APIGroup: "rbac.authorization.k8s.io",
					Kind:     "User",
					Name:     clusterRoleBindingSubject,
				}},
			}, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred(), "failed to create cluster role binding for external OIDC subject %q", clusterRoleBindingSubject)

			By("requesting an OIDC access token for the external auth client")
			Expect(tc.TenantID()).NotTo(BeEmpty(), "tenant ID must not be empty for OIDC authentication")
			cred, err := azidentity.NewClientSecretCredential(tc.TenantID(), app.AppID, pass.SecretText, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to create client secret credential for OIDC authentication")

			var accessToken azcore.AccessToken
			Eventually(func() error {
				var tokenErr error
				accessToken, tokenErr = cred.GetToken(ctx, policy.TokenRequestOptions{
					Scopes: []string{fmt.Sprintf("%s/.default", app.AppID)},
				})
				if tokenErr != nil {
					GinkgoWriter.Printf("GetToken failed for external OIDC flow: %v\n", tokenErr)
				}
				return tokenErr
			}, 2*time.Minute, 10*time.Second).Should(Succeed(), "failed to acquire OIDC access token for external auth flow")

			By("verifying Kubernetes API access using the external OIDC token")
			oidcRESTConfig := rest.CopyConfig(adminRESTConfig)
			oidcRESTConfig.BearerToken = accessToken.Token
			oidcRESTConfig.BearerTokenFile = ""
			oidcClient, err := kubernetes.NewForConfig(oidcRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to create kubernetes client with OIDC bearer token")
			Eventually(func(g Gomega) {
				nsList, listErr := oidcClient.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
				g.Expect(listErr).NotTo(HaveOccurred(), "external OIDC identity should be able to list namespaces")
				g.Expect(nsList.Items).NotTo(BeEmpty(), "external OIDC identity should observe at least one namespace")
			}, 5*time.Minute, 10*time.Second).Should(Succeed(), "external OIDC identity should be able to list namespaces through the Kubernetes API")

			By("Final verification of the cluster")
			err = verifiers.VerifyHCPCluster(ctx, adminRESTConfig, verifiers.VerifySimpleWebApp(), verifiers.VerifyCiliumConnectivityChecks(ciliumVersion))
			Expect(err).NotTo(HaveOccurred(), "failed to verify simple web app and connectivity checks for cluster %q", customerClusterName)
		},
	)
})
