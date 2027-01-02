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

	hcpsdk20260901preview "github.com/Azure/ARO-HCP/test/sdk/v20260901preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
)

// This test creates a fully private cluster with all three visibility
// dimensions set to Private: api.visibility, ingress.type, and
// keyVault.visibility. It validates that there are no interaction effects
// between the private settings and the cluster is fully operational.
var _ = Describe("Customer", func() {
	It("should create a fully private cluster with private KAS, private ingress, and private KeyVault and verify all are operational",
		labels.RequireNothing,
		labels.Critical,
		labels.Positive,
		labels.AroRpApiCompatible,
		labels.CreateCluster,
		labels.MIContainers(1),
		labels.StartPriority(70),
		func(ctx context.Context) {
			const (
				customerClusterName  = "full-priv-kv"
				customerNodePoolName = "np-1"
			)

			tc := framework.NewTestContext()

			if tc.UsePooledIdentities() {
				err := tc.AssignIdentityContainers(ctx, 1, framework.IdentityContainerAssignmentRetryInterval)
				Expect(err).NotTo(HaveOccurred(), "failed to assign pooled identity containers")
			}

			By("creating a resource group")
			resourceGroup, err := tc.NewResourceGroup(ctx, "full-priv-kv", tc.Location())
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group for fully private with KV test")

			By("creating cluster parameters with all visibility set to Private")
			clusterParams := framework.NewDefaultClusterParams20260901()
			clusterParams.ClusterName = customerClusterName
			clusterParams.ManagedResourceGroupName = framework.SuffixName(*resourceGroup.Name, "-managed", 64)
			clusterParams.APIVisibility = "Private"
			clusterParams.IngressType = "Private"
			clusterParams.KeyVaultVisibility = "Private"
			clusterParams.DisableSwift = false

			// Fully-private cluster requires OCP >= 4.22 (CS validation rejects lower versions)
			openshiftVersionID, err := framework.PickAtLeastOpenshiftVersionId(clusterParams.OpenshiftVersionId, "4.22")
			// If the default is nightly which isn't >= 4.22, skip this test with an explanation.
			// Log the reason before calling Skip: Skip() stores its message internally and the
			// Ginkgo reporter only emits file:line in verbose mode, never the message text itself.
			if framework.IsIncompatibleNightlyVersionError(err) {
				skipMsg := fmt.Sprintf("fully-private cluster requires OCP >= 4.22, but default version %q does not satisfy it: %v", clusterParams.OpenshiftVersionId, err)
				GinkgoLogr.Info(skipMsg)
				Skip(skipMsg)
			}
			Expect(err).NotTo(HaveOccurred(), "failed to select OpenShift version >= 4.22 for fully-private-with-kv test (default version: %q)", clusterParams.OpenshiftVersionId)
			clusterParams.OpenshiftVersionId = openshiftVersionID

			By("creating customer resources with private KeyVault")
			clusterParams, err = tc.CreateClusterCustomerResources20260901(ctx,
				resourceGroup,
				clusterParams,
				map[string]interface{}{
					"privateKeyVault": true,
				},
				TestArtifactsFS,
				framework.RBACScopeResourceGroup,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create customer resources for fully private cluster with private KV")

			By("deploying test VM in customer VNet")
			vmName, _, err := tc.DeployTestVM(ctx, TestArtifactsFS, *resourceGroup.Name, customerClusterName, clusterParams.VnetName, clusterParams.SubnetName)
			Expect(err).NotTo(HaveOccurred(), "failed to deploy test VM for fully private with KV verification")

			By("creating the HCP cluster with all private settings")
			clusterResource, err := framework.BuildHCPClusterFromParams20260901(clusterParams, tc.Location(), nil)
			Expect(err).NotTo(HaveOccurred(), "failed to build HCP cluster resource from params")

			if clusterResource.Properties != nil && clusterResource.Properties.Etcd != nil &&
				clusterResource.Properties.Etcd.DataEncryption != nil &&
				clusterResource.Properties.Etcd.DataEncryption.CustomerManaged != nil &&
				clusterResource.Properties.Etcd.DataEncryption.CustomerManaged.Kms != nil {
				clusterResource.Properties.Etcd.DataEncryption.CustomerManaged.Kms.Visibility = to.Ptr(hcpsdk20260901preview.KeyVaultVisibilityPrivate)
			}

			_, err = framework.CreateHCPClusterAndWait20260901(
				ctx,
				GinkgoLogr,
				tc.Get20260901ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient(),
				*resourceGroup.Name,
				customerClusterName,
				clusterResource,
				framework.ClusterCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create fully private HCP cluster %q with private KV", customerClusterName)

			By("verifying all visibility settings are Private via ARM GET")
			hcpClient := tc.Get20260901ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient()
			cluster, err := hcpClient.Get(ctx, *resourceGroup.Name, customerClusterName, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to get cluster %q to verify fully private config with KV", customerClusterName)

			Expect(cluster.Properties).ToNot(BeNil(), "cluster %q Properties was nil", customerClusterName)

			Expect(cluster.Properties.API).ToNot(BeNil(), "cluster %q Properties.API was nil", customerClusterName)
			Expect(cluster.Properties.API.Visibility).ToNot(BeNil(), "cluster %q Properties.API.Visibility was nil", customerClusterName)
			Expect(*cluster.Properties.API.Visibility).To(Equal(hcpsdk20260901preview.VisibilityPrivate),
				"cluster %q API visibility should be Private", customerClusterName)

			Expect(cluster.Properties.Ingress).ToNot(BeNil(), "cluster %q Properties.Ingress was nil", customerClusterName)
			Expect(cluster.Properties.Ingress.Type).ToNot(BeNil(), "cluster %q Properties.Ingress.Type was nil", customerClusterName)
			Expect(*cluster.Properties.Ingress.Type).To(Equal(hcpsdk20260901preview.IngressTypePrivate),
				"cluster %q ingress type should be Private", customerClusterName)

			Expect(cluster.Properties.Etcd).ToNot(BeNil(), "cluster %q Properties.Etcd was nil", customerClusterName)
			Expect(cluster.Properties.Etcd.DataEncryption).ToNot(BeNil(), "cluster %q Properties.Etcd.DataEncryption was nil", customerClusterName)
			Expect(cluster.Properties.Etcd.DataEncryption.CustomerManaged).ToNot(BeNil(), "cluster %q Properties.Etcd.DataEncryption.CustomerManaged was nil", customerClusterName)
			Expect(cluster.Properties.Etcd.DataEncryption.CustomerManaged.Kms).ToNot(BeNil(), "cluster %q Properties.Etcd.DataEncryption.CustomerManaged.Kms was nil", customerClusterName)
			Expect(cluster.Properties.Etcd.DataEncryption.CustomerManaged.Kms.Visibility).ToNot(BeNil(), "cluster %q KV Visibility was nil", customerClusterName)
			Expect(*cluster.Properties.Etcd.DataEncryption.CustomerManaged.Kms.Visibility).To(Equal(hcpsdk20260901preview.KeyVaultVisibilityPrivate),
				"cluster %q KeyVault visibility should be Private", customerClusterName)

			Expect(cluster.Properties.API.URL).ToNot(BeNil(), "cluster %q Properties.API.URL was nil", customerClusterName)
			apiURL := *cluster.Properties.API.URL
			GinkgoLogr.Info("Cluster created fully private with private KV",
				"clusterName", customerClusterName,
				"apiURL", apiURL,
				"keyVaultName", clusterParams.KeyVaultName)

			By("verifying API hostname DNS resolves to the internal KAS LB private IP")
			// The public DNS A record for a private KAS cluster must point to the
			// private IP of the KAS internal load balancer — not the shared ingress
			// public IP or the ingress private LB. Fully-private clusters have two
			// internal LBs; GetPrivateKASInternalIP uses the "kube-apiserver" load
			// balancing rule to select the KAS one. Test this explicitly to catch
			// regressions like ARO-29270.
			lbIP, err := framework.GetPrivateKASInternalIP(ctx, tc, clusterParams.ManagedResourceGroupName)
			Expect(err).NotTo(HaveOccurred(), "failed to find private KAS internal LB IP in managed resource group %q", clusterParams.ManagedResourceGroupName)
			GinkgoLogr.Info("Found private KAS internal LB IP", "ip", lbIP, "managedRG", clusterParams.ManagedResourceGroupName)

			parsedURL, err := url.Parse(apiURL)
			Expect(err).NotTo(HaveOccurred(), "failed to parse API URL %q", apiURL)
			apiHost := parsedURL.Hostname()
			ips, err := net.DefaultResolver.LookupHost(ctx, apiHost)
			Expect(err).NotTo(HaveOccurred(), "DNS lookup failed for API hostname %q", apiHost)
			Expect(ips).NotTo(BeEmpty(), "DNS lookup returned no IPs for API hostname %q", apiHost)
			GinkgoLogr.Info("API hostname DNS resolved", "hostname", apiHost, "ips", ips)
			Expect(ips).To(ContainElement(lbIP),
				"API hostname %q resolved to %v but expected it to include internal KAS LB IP %s — DNS may be pointing to wrong endpoint (ARO-29270)", apiHost, ips, lbIP)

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
			Expect(err).NotTo(HaveOccurred(), "failed to create node pool %q for fully private cluster with KV %q",
				customerNodePoolName, customerClusterName)

			By("getting admin credentials for the cluster")
			adminRESTConfig, err := tc.GetAdminRESTConfigForHCPCluster20240610(
				ctx,
				tc.Get20240610ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient(),
				*resourceGroup.Name,
				customerClusterName,
				framework.GetAdminRESTConfigTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to get admin REST config for fully private cluster with KV %q", customerClusterName)

			By("verifying KAS is reachable from VM inside the VNet via DNS")
			// The API hostname in the kubeconfig resolves (via public DNS) to the
			// private IP of the internal load balancer, so kubectl on the VM
			// connects through the private KAS endpoint without any host override.
			kubeconfig, err := framework.GenerateKubeconfig(adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to generate kubeconfig from admin REST config")
			kubeconfigB64 := base64.StdEncoding.EncodeToString([]byte(kubeconfig))

			// kubectl version hits /version through the DNS-resolved private IP →
			// internal LB → Swift → KAS pods, proving the private KAS network path
			// is functional end-to-end. Retry because the internal LB backend pool
			// may take time to become healthy after node pool creation.
			var lastKubectlErr error
			assertCtx, cancelAssert := context.WithTimeout(ctx, 5*time.Minute)
			defer cancelAssert()
			Eventually(func(g Gomega) {
				output, runErr := framework.RunKubectlOnVM(assertCtx, tc, *resourceGroup.Name, vmName, kubeconfigB64, "version", 2*time.Minute)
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
			axNodeCtx, cancelNodeAssert := context.WithTimeout(ctx, 15*time.Minute)
			defer cancelNodeAssert()
			Eventually(func(g Gomega) {
				output, runErr := framework.RunKubectlOnVM(axNodeCtx, tc, *resourceGroup.Name, vmName, kubeconfigB64, "get nodes --no-headers", 2*time.Minute)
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
			}, 15*time.Minute, 30*time.Second).Should(Succeed(), "all 2 nodes should be Ready")
			GinkgoLogr.Info("Initial nodes verified as Ready")

			By("verifying KAS→kubelet path by fetching logs of a DNS pod")
			// kubectl logs proxies the request through KAS to the kubelet on the
			// worker node — a separate Swift connection from the kubelet→KAS
			// registration path. openshift-dns DaemonSet pods run on every worker
			// node and are guaranteed to be present once nodes are Ready.
			podsCtx, cancelPodsAssert := context.WithTimeout(ctx, 5*time.Minute)
			defer cancelPodsAssert()
			Eventually(func(g Gomega) {
				podList, runErr := framework.RunKubectlOnVM(podsCtx, tc, *resourceGroup.Name, vmName, kubeconfigB64,
					"get pods -n openshift-dns -o name --field-selector=status.phase=Running", 2*time.Minute)
				g.Expect(runErr).NotTo(HaveOccurred(), "failed to list running pods in openshift-dns")
				podNames := strings.Split(strings.TrimSpace(podList), "\n")
				g.Expect(podNames[0]).NotTo(BeEmpty(), "no running pods found in openshift-dns")
				pod := strings.TrimPrefix(podNames[0], "pod/")
				_, logErr := framework.RunKubectlOnVM(podsCtx, tc, *resourceGroup.Name, vmName, kubeconfigB64,
					fmt.Sprintf("logs -n openshift-dns %s --tail=1", pod), 2*time.Minute)
				g.Expect(logErr).NotTo(HaveOccurred(),
					"kubectl logs should succeed — KAS→kubelet path must be working for pod %q", pod)
			}, 5*time.Minute, 15*time.Second).Should(Succeed(),
				"KAS→kubelet log path never became reachable from VM inside the VNet")
			GinkgoLogr.Info("KAS→kubelet path verified via kubectl logs on DNS pod")

			By("verifying KAS is NOT reachable from outside the VNet")
			Consistently(func(g Gomega) {
				err := framework.TestHTTPSConnectivity(ctx, apiURL+"/healthz", 10*time.Second, true)
				g.Expect(err).To(HaveOccurred(),
					"private KAS should not be reachable from outside the VNet, but connection to %s succeeded", apiURL)
			}, 2*time.Minute, 15*time.Second).Should(Succeed(),
				"private KAS should consistently be unreachable from outside the VNet")

			By("verifying ingress is reachable from VM and NOT from outside (via sample app)")
			// Sample app assertions share one absolute budget so VM lookup, execution, and reconciliation cannot outlive the assertion block.
			routeCtx, cancelRoute := context.WithTimeout(ctx, 15*time.Minute)
			defer cancelRoute()
			curlCtx, cancelCurl := context.WithTimeout(ctx, 10*time.Minute)
			defer cancelCurl()

			sampleAppManifests, err := framework.SampleAppManifests("e2e-sample-app")
			Expect(err).NotTo(HaveOccurred(), "failed to generate sample app manifests")
			applyCmd := fmt.Sprintf(
				"KUBECONFIG=$(mktemp) && "+
					"trap 'rm -f $KUBECONFIG' EXIT && "+
					"echo '%s' | base64 -d > $KUBECONFIG && "+
					"chmod 600 $KUBECONFIG && "+
					"kubectl --kubeconfig=$KUBECONFIG create namespace e2e-sample-app --dry-run=client -o yaml 2>/dev/null | kubectl --kubeconfig=$KUBECONFIG apply -f - 2>/dev/null && "+
					"echo '%s' | base64 -d | kubectl --kubeconfig=$KUBECONFIG apply -f - 2>/dev/null",
				kubeconfigB64,
				base64.StdEncoding.EncodeToString([]byte(sampleAppManifests)),
			)
			applyOutput, err := framework.RunVMCommand(routeCtx, tc, *resourceGroup.Name, vmName, applyCmd, 5*time.Minute)
			Expect(err).NotTo(HaveOccurred(),
				"failed to deploy sample app from VM (output: %s)", applyOutput)

			var routeHost string
			Eventually(func(g Gomega) {
				routeCmd := fmt.Sprintf(
					"KUBECONFIG=$(mktemp) && "+
						"trap 'rm -f $KUBECONFIG' EXIT && "+
						"echo '%s' | base64 -d > $KUBECONFIG && "+
						"chmod 600 $KUBECONFIG && "+
						"kubectl --kubeconfig=$KUBECONFIG get route -n e2e-sample-app agnhost -o jsonpath='{.spec.host}' 2>/dev/null",
					kubeconfigB64,
				)
				output, runErr := framework.RunVMCommand(routeCtx, tc, *resourceGroup.Name, vmName, routeCmd, 2*time.Minute)
				g.Expect(runErr).NotTo(HaveOccurred(), "failed to get route host from VM")
				routeHost = strings.TrimSpace(output)
				g.Expect(routeHost).NotTo(BeEmpty(), "route host should not be empty")
			}, 15*time.Minute, 15*time.Second).Should(Succeed(), "sample app route should become available")

			appURL := "https://" + routeHost

			curlCmd := fmt.Sprintf("curl -k -s -o /dev/null -w '%%{http_code}' --connect-timeout 10 %s", appURL)
			Eventually(func(g Gomega) {
				output, runErr := framework.RunVMCommand(curlCtx, tc, *resourceGroup.Name, vmName, curlCmd, 2*time.Minute)
				g.Expect(runErr).NotTo(HaveOccurred(), "RunVMCommand failed for ingress connectivity test")
				httpCode := strings.TrimSpace(output)
				g.Expect(httpCode).To(Equal("200"),
					"expected HTTP 200 from sample app via private ingress, got %s", httpCode)
			}, 10*time.Minute, 15*time.Second).Should(Succeed())

			Consistently(func(g Gomega) {
				err := framework.TestHTTPSConnectivity(ctx, appURL, 10*time.Second, true)
				g.Expect(err).To(HaveOccurred(),
					"private ingress should not be reachable from outside the VNet, but connection succeeded")
			}, 2*time.Minute, 15*time.Second).Should(Succeed(),
				"private ingress should consistently be unreachable from outside the VNet")

			GinkgoLogr.Info("Fully private cluster with private KeyVault is fully operational",
				"clusterName", customerClusterName)
		},
	)
})
