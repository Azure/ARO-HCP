// Copyright 2025 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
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
	"encoding/json"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"

	hcpsdk20240610preview "github.com/Azure/ARO-HCP/test/sdk/v20240610preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
)

var _ = Describe("Authorized CIDRs", func() {
	Context("Connectivity", func() {
		It("should allow API access only from authorized VM IP",
			labels.RequireNothing,
			labels.Critical,
			labels.Positive,
			labels.AroRpApiCompatible,
			labels.HypershiftPresubmit,
			labels.MIContainers(1),
			labels.StartPriority(70),
			func(ctx context.Context) {
				const (
					clusterName                      = "cidr-connectivity-test"
					customerNetworkSecurityGroupName = "customer-nsg-name"
					customerVnetName                 = "customer-vnet-name"
					customerVnetSubnetName           = "customer-vnet-subnet1"
					customerExternalAuthName         = "ext-auth-cidr"
					externalAuthSubjectPrefix        = "prefix-"
				)

				tc := framework.NewTestContext()

				if tc.UsePooledIdentities() {
					err := tc.AssignIdentityContainers(ctx, 1, framework.IdentityContainerAssignmentRetryInterval)
					Expect(err).NotTo(HaveOccurred(), "failed to assign identity containers")
				}

				By("creating a resource group")
				resourceGroup, err := tc.NewResourceGroup(ctx, "e2e-cidr-connectivity", tc.Location())
				Expect(err).NotTo(HaveOccurred(), "failed to create resource group for authorized CIDRs connectivity test")

				By("creating cluster parameters")
				clusterParams := framework.NewDefaultClusterParams20240610()
				clusterParams.ClusterName = clusterName
				managedResourceGroupName := framework.SuffixName(*resourceGroup.Name, "-managed", 64)
				clusterParams.ManagedResourceGroupName = managedResourceGroupName

				By("creating customer resources")
				clusterParams, err = tc.CreateClusterCustomerResources20240610(ctx,
					resourceGroup,
					clusterParams,
					map[string]interface{}{
						"customerNsgName":        customerNetworkSecurityGroupName,
						"customerVnetName":       customerVnetName,
						"customerVnetSubnetName": customerVnetSubnetName,
					},
					TestArtifactsFS,
					framework.RBACScopeResourceGroup,
				)
				Expect(err).NotTo(HaveOccurred(), "failed to create customer resources for authorized CIDRs cluster")

				By("deploying test VM")
				vmName, vmDeployment, err := tc.DeployTestVM(ctx, TestArtifactsFS, *resourceGroup.Name, clusterName, customerVnetName, customerVnetSubnetName)
				Expect(err).NotTo(HaveOccurred(), "failed to deploy test VM")

				By("extracting VM public IP from deployment outputs")
				vmPublicIP, err := framework.GetOutputValueString(vmDeployment, "publicIP")
				Expect(err).NotTo(HaveOccurred(), "failed to extract VM public IP from deployment outputs")
				Expect(vmPublicIP).NotTo(BeEmpty(), "VM public IP should be in deployment outputs")

				By("Creating a cluster with authorized CIDR containing VM IP")
				vmCIDR := fmt.Sprintf("%s/32", vmPublicIP)
				clusterParams.AuthorizedCIDRs = []*string{to.Ptr(vmCIDR)}

				err = tc.CreateHCPClusterFromParam20240610(
					ctx,
					GinkgoLogr,
					*resourceGroup.Name,
					clusterParams,
					framework.ClusterCreationTimeout,
				)
				Expect(err).NotTo(HaveOccurred(), "failed to create HCP cluster %q with authorized CIDRs", clusterName)

				By("getting cluster details")
				clusterResponse, err := framework.GetHCPCluster20240610(
					ctx,
					tc.Get20240610ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient(),
					*resourceGroup.Name,
					clusterName,
				)
				Expect(err).NotTo(HaveOccurred(), "failed to get cluster details for %q", clusterName)
				Expect(clusterResponse.Properties).ToNot(BeNil(), "cluster response Properties was nil")
				Expect(clusterResponse.Properties.API).ToNot(BeNil(), "cluster Properties.API was nil")
				Expect(clusterResponse.Properties.API.URL).ToNot(BeNil(), "cluster Properties.API.URL was nil")
				apiURL := *clusterResponse.Properties.API.URL

				By("verifying authorized CIDRs contains VM IP")
				Expect(clusterResponse.Properties.API.AuthorizedCIDRs).ToNot(BeNil(), "cluster Properties.API.AuthorizedCIDRs was nil")
				Expect(clusterResponse.Properties.API.AuthorizedCIDRs).To(HaveLen(1), "authorized CIDRs should contain exactly one entry")
				Expect(*clusterResponse.Properties.API.AuthorizedCIDRs[0]).To(Equal(vmCIDR), "authorized CIDR should match VM public IP %s/32", vmPublicIP)

				By("testing connectivity from authorized VM")

				// Test connectivity using VM run command
				connectivityTest := fmt.Sprintf(
					`status=$(curl -k -s -o /dev/null -w '%%{http_code}' --connect-timeout 10 %s/healthz) || status=000; printf '%%s' "$status"`,
					apiURL,
				)

				// Wrap in Eventually for robustness - authorized CIDR rules may take time to propagate
				var httpCode, previousHTTPCode string
				Eventually(func(g Gomega) {
					output, err := framework.RunVMCommand(ctx, tc, *resourceGroup.Name, vmName, connectivityTest, 2*time.Minute)
					g.Expect(err).NotTo(HaveOccurred(), "RunVMCommand for connectivity test failed (command: %s)", connectivityTest)

					httpCode = strings.TrimSpace(output)
					if httpCode != previousHTTPCode {
						GinkgoWriter.Printf("authorized VM health probe returned HTTP %s\n", httpCode)
						previousHTTPCode = httpCode
					}
					g.Expect(httpCode).NotTo(Equal("000"), "Should receive HTTP response from authorized IP, got curl error code 000 (no response)")
				}, 5*time.Minute, 10*time.Second).Should(Succeed())

				By("testing connectivity from current machine (should be blocked)")
				// Try to connect from the test runner (which is not in authorized CIDRs)
				err = framework.TestHTTPSConnectivity(ctx, apiURL+"/healthz", 5*time.Second, true)
				Expect(err).To(HaveOccurred(), "Connection from unauthorized IP should be blocked")
				GinkgoWriter.Printf("Connection from unauthorized IP address failed as expected on error: %v\n", err)

				By("verifying VM can access cluster API with credentials")
				adminRESTConfig, err := tc.GetAdminRESTConfigForHCPCluster20260901(
					ctx,
					tc.Get20260901ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient(),
					*resourceGroup.Name,
					clusterName,
					framework.GetAdminRESTConfigTimeout,
				)
				Expect(err).NotTo(HaveOccurred(), "failed to get admin REST config for cluster %q", clusterName)

				// Create kubeconfig and copy to VM
				kubeconfig, err := framework.GenerateKubeconfig(adminRESTConfig)
				Expect(err).NotTo(HaveOccurred(), "failed to generate kubeconfig from admin REST config")

				// Test kubectl command from VM
				kubeconfigB64 := base64.StdEncoding.EncodeToString([]byte(kubeconfig))
				kubectlTest := fmt.Sprintf("echo '%s' | base64 -d > /tmp/kubeconfig && kubectl --kubeconfig=/tmp/kubeconfig get nodes -o json", kubeconfigB64)

				Eventually(func(g Gomega) {
					var err error
					output, err := framework.RunVMCommand(ctx, tc, *resourceGroup.Name, vmName, kubectlTest, 2*time.Minute)
					By("kubectl command executed from authorized VM")

					// Should be able to run kubectl commands successfully (exit code 0)
					g.Expect(err).NotTo(HaveOccurred(), "kubectl should execute successfully from authorized VM")

					// Deserialize JSON response to validate API connectivity
					var nodeList corev1.NodeList
					err = json.Unmarshal([]byte(output), &nodeList)
					g.Expect(err).NotTo(HaveOccurred(), "Should receive valid JSON response from Kubernetes API, got: %s", output)

					// Verify the response has correct Kubernetes API structure
					g.Expect(nodeList.APIVersion).To(Equal("v1"), "Response should have v1 API version")
					g.Expect(nodeList.Kind).To(Equal("List"), "Response should be a List kind")
					// Note: Items may be empty if nodes aren't ready yet, but structure should be valid
					By(fmt.Sprintf("Successfully retrieved node list with %d items", len(nodeList.Items)))
				}, 5*time.Minute, 10*time.Second).Should(Succeed())

				By("verifying aggregated API services from authorized VM")
				// Filter :True lines on the VM to stay within the 4KB run-command output limit.
				// Write kubectl output first so a kubectl failure fails the command. Isolate grep
				// so only its rc=1 ("no matches", the healthy case) is treated as success.
				apiServicesCmd := fmt.Sprintf(
					`echo '%s' | base64 -d > /tmp/kubeconfig && kubectl --kubeconfig=/tmp/kubeconfig get apiservices -o jsonpath='{range .items[*]}{.metadata.name}:{.status.conditions[?(@.type=="Available")].status}{"\n"}{end}' > /tmp/apiservices.status && { grep -v ':True$' /tmp/apiservices.status; rc=$?; [ $rc -le 1 ]; }`,
					kubeconfigB64,
				)

				Eventually(func(g Gomega) {
					output, err := framework.RunVMCommand(ctx, tc, *resourceGroup.Name, vmName, apiServicesCmd, 2*time.Minute)
					g.Expect(err).NotTo(HaveOccurred(), "kubectl get apiservices should succeed from authorized VM")

					unavailableServices := parseUnavailableResources(output)
					g.Expect(unavailableServices).To(BeEmpty(), "All APIServices should report Available=True, but these are not available: %v", unavailableServices)
				}, 5*time.Minute, 10*time.Second).Should(Succeed())

				By("creating the node pool")
				nodePoolParams := framework.NewDefaultNodePoolParams20240610()
				nodePoolParams.ClusterName = clusterName
				nodePoolParams.NodePoolName = "np-1"
				nodePoolParams.Replicas = int32(2)

				err = tc.CreateNodePoolFromParam20240610(ctx,
					GinkgoLogr,
					*resourceGroup.Name,
					managedResourceGroupName,
					clusterName,
					nodePoolParams,
					framework.NodePoolCreationTimeout,
				)
				Expect(err).NotTo(HaveOccurred(), "failed to create nodepool %q for authorized CIDRs cluster", nodePoolParams.NodePoolName)

				By("creating an app registration with a client secret")
				app, sp, err := tc.NewAppRegistrationWithServicePrincipal(ctx)
				Expect(err).NotTo(HaveOccurred(), "failed to create app registration with service principal")

				graphClient, err := tc.GetGraphClient(ctx)
				Expect(err).NotTo(HaveOccurred(), "failed to get graph client")

				baseTime := time.Now()
				// Start time shifted 5 minutes into the past to handle clock skew between test runner and Graph API
				pass, err := graphClient.AddPassword(ctx, app.ID, "cidr-external-auth-pass", baseTime.Add(-5*time.Minute), baseTime.Add(24*time.Hour))
				Expect(err).NotTo(HaveOccurred(), "failed to add password to app registration")

				By("creating an external auth config with a prefix")
				extAuth := hcpsdk20240610preview.ExternalAuth{
					Properties: &hcpsdk20240610preview.ExternalAuthProperties{
						Issuer: &hcpsdk20240610preview.TokenIssuerProfile{
							URL:       to.Ptr(fmt.Sprintf("https://login.microsoftonline.com/%s/v2.0", tc.TenantID())),
							Audiences: []*string{to.Ptr(app.AppID)},
						},
						Claim: &hcpsdk20240610preview.ExternalAuthClaimProfile{
							Mappings: &hcpsdk20240610preview.TokenClaimMappingsProfile{
								Username: &hcpsdk20240610preview.UsernameClaimProfile{
									Claim:        to.Ptr("sub"), // objectID of SP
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
				_, err = framework.CreateOrUpdateExternalAuthAndWait20240610(ctx, tc.Get20240610ClientFactoryOrDie(ctx).NewExternalAuthsClient(), *resourceGroup.Name, clusterName, customerExternalAuthName, extAuth, framework.ExternalAuthCreationTimeout)
				Expect(err).NotTo(HaveOccurred(), "failed to create external auth config %q", customerExternalAuthName)

				By("verifying ExternalAuth is in a Succeeded state")
				eaResult, err := framework.GetExternalAuth20240610(ctx, tc.Get20240610ClientFactoryOrDie(ctx).NewExternalAuthsClient(), *resourceGroup.Name, clusterName, customerExternalAuthName)
				Expect(err).NotTo(HaveOccurred(), "failed to get external auth config %q", customerExternalAuthName)
				Expect(*eaResult.Properties.ProvisioningState).To(Equal(hcpsdk20240610preview.ExternalAuthProvisioningStateSucceeded), "external auth %q provisioning state should be Succeeded", customerExternalAuthName)

				By("creating a cluster role binding for the entra application via VM")
				clusterRoleBindingName := "external-auth-cluster-admin"
				clusterRoleBindingSubject := externalAuthSubjectPrefix + sp.ID
				createClusterRoleBindingCmd := fmt.Sprintf(
					`echo '%s' | base64 -d > /tmp/kubeconfig && kubectl --kubeconfig=/tmp/kubeconfig create clusterrolebinding %s --clusterrole=cluster-admin --user=%s`,
					kubeconfigB64,
					clusterRoleBindingName,
					clusterRoleBindingSubject,
				)
				_, err = framework.RunVMCommand(ctx, tc, *resourceGroup.Name, vmName, createClusterRoleBindingCmd, 2*time.Minute)
				Expect(err).NotTo(HaveOccurred(), "failed to create cluster role binding for external auth via VM")

				By("creating a rest config using OIDC authentication")
				Expect(tc.TenantID()).NotTo(BeEmpty(), "tenant ID should not be empty for OIDC authentication")
				cred, err := azidentity.NewClientSecretCredential(tc.TenantID(), app.AppID, pass.SecretText, nil)
				Expect(err).NotTo(HaveOccurred(), "failed to create client secret credential for OIDC authentication")

				// MSGraph is eventually consistent, wait up to 2 minutes for the token to be valid
				var accessToken azcore.AccessToken
				var lastTokenErr string
				Eventually(func() error {
					var err error
					accessToken, err = cred.GetToken(ctx, policy.TokenRequestOptions{
						Scopes: []string{fmt.Sprintf("%s/.default", app.AppID)},
					})

					if err != nil {
						if msg := err.Error(); msg != lastTokenErr {
							GinkgoWriter.Printf("GetToken failed: %v\n", err)
							lastTokenErr = msg
						}
					}
					return err
				}, 2*time.Minute, 10*time.Second).Should(Succeed())

				config := &rest.Config{
					Host:        adminRESTConfig.Host,
					BearerToken: accessToken.Token,
					TLSClientConfig: rest.TLSClientConfig{
						Insecure: framework.IsDevelopmentEnvironment(),
					},
				}
				kubeconfigExternalAuth, err := framework.GenerateKubeconfig(config)
				Expect(err).NotTo(HaveOccurred(), "failed to generate kubeconfig for external auth OIDC config")

				kubeconfigB64ExternalAuth := base64.StdEncoding.EncodeToString([]byte(kubeconfigExternalAuth))
				// Use -o name to keep output minimal and avoid 4KB VM output limit
				kubectlTestExternalAuth := fmt.Sprintf("echo '%s' | base64 -d > /tmp/kubeconfig && kubectl --kubeconfig=/tmp/kubeconfig get nodes -o name", kubeconfigB64ExternalAuth)

				Eventually(func(g Gomega) {
					output, err := framework.RunVMCommand(ctx, tc, *resourceGroup.Name, vmName, kubectlTestExternalAuth, 2*time.Minute)
					g.Expect(err).NotTo(HaveOccurred(), "kubectl should execute successfully from authorized VM with OIDC token")

					output = strings.TrimSpace(output)
					g.Expect(output).NotTo(BeEmpty(), "Should receive node list from Kubernetes API")

					// Count nodes - each line is a node
					lines := strings.Split(output, "\n")
					nodeCount := 0
					for _, line := range lines {
						if strings.TrimSpace(line) != "" {
							nodeCount++
						}
					}
					g.Expect(nodeCount).To(Equal(2), "Should have 2 nodes, got: %s", output)
					By(fmt.Sprintf("Successfully retrieved %d nodes using external auth", nodeCount))
				}, 5*time.Minute, 20*time.Second).Should(Succeed())

				By("creating the console OAuth client secret for external auth via VM")
				consoleOAuthSecretName := fmt.Sprintf("%s-console-openshift-console", customerExternalAuthName)
				clientSecretB64 := base64.StdEncoding.EncodeToString([]byte(pass.SecretText))
				createSecretCmd := fmt.Sprintf(
					`echo '%s' | base64 -d > /tmp/kubeconfig && kubectl --kubeconfig=/tmp/kubeconfig create secret generic %s --namespace=openshift-config --from-literal=clientSecret="$(echo '%s' | base64 -d)"`,
					kubeconfigB64,
					consoleOAuthSecretName,
					clientSecretB64,
				)
				_, err = framework.RunVMCommand(ctx, tc, *resourceGroup.Name, vmName, createSecretCmd, 2*time.Minute)
				Expect(err).NotTo(HaveOccurred(), "failed to create console OAuth client secret for external auth via VM")

				By("verifying all cluster operators are healthy from authorized VM")
				// Filter :True lines on the VM to stay within the 4KB run-command output limit.
				// Write kubectl output first so a kubectl failure fails the command. Isolate grep
				// so only its rc=1 ("no matches", the healthy case) is treated as success.
				clusterOperatorsCmd := fmt.Sprintf(
					`echo '%s' | base64 -d > /tmp/kubeconfig && kubectl --kubeconfig=/tmp/kubeconfig get clusteroperators -o jsonpath='{range .items[*]}{.metadata.name}:{.status.conditions[?(@.type=="Available")].status}{"\n"}{end}' > /tmp/clusteroperators.status && { grep -v ':True$' /tmp/clusteroperators.status; rc=$?; [ $rc -le 1 ]; }`,
					kubeconfigB64,
				)

				Eventually(func(g Gomega) {
					output, err := framework.RunVMCommand(ctx, tc, *resourceGroup.Name, vmName, clusterOperatorsCmd, 2*time.Minute)
					g.Expect(err).NotTo(HaveOccurred(), "kubectl get clusteroperators should succeed from authorized VM")

					unavailableOperators := parseUnavailableResources(output)
					g.Expect(unavailableOperators).To(BeEmpty(), "All ClusterOperators should report Available=True, but these are not available: %v", unavailableOperators)
				}, 10*time.Minute, 20*time.Second).Should(Succeed())

				client := tc.Get20240610ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient()
				updateAuthorizedCIDRs := func(authorizedCIDRs []*string, intent string) {
					currentCluster, err := framework.GetHCPCluster20240610(ctx, client, *resourceGroup.Name, clusterName)
					Expect(err).NotTo(HaveOccurred(), "failed to get the current cluster before %s", intent)
					Expect(currentCluster.Properties).NotTo(BeNil(), "cluster properties should be present before %s", intent)
					Expect(currentCluster.Properties.API).NotTo(BeNil(), "cluster API properties should be present before %s", intent)
					currentCluster.Properties.API.AuthorizedCIDRs = authorizedCIDRs

					// ARM returns identity values that must be cleared before a full PUT.
					framework.ClearUserAssignedIdentityValues20240610(currentCluster.Identity)
					poller, err := client.BeginCreateOrUpdate(ctx, *resourceGroup.Name, clusterName, currentCluster.HcpOpenShiftCluster, nil)
					Expect(err).NotTo(HaveOccurred(), "failed to begin %s", intent)

					pollCtx, pollCancel := context.WithTimeout(ctx, framework.UpdateHCPClusterTimeout)
					defer pollCancel()
					_, err = poller.PollUntilDone(pollCtx, &runtime.PollUntilDoneOptions{
						Frequency: framework.StandardPollInterval,
					})
					Expect(err).NotTo(HaveOccurred(), "failed to complete %s within %s", intent, framework.UpdateHCPClusterTimeout)
				}

				assertVMConnectivity := func(wantBlocked bool, intent string) {
					var previousStatus string
					Eventually(func(g Gomega) {
						output, err := framework.RunVMCommand(ctx, tc, *resourceGroup.Name, vmName, connectivityTest, 2*time.Minute)
						g.Expect(err).NotTo(HaveOccurred(), "VM connectivity probe should run while %s", intent)
						status := strings.TrimSpace(output)
						if status != previousStatus {
							expected := "HTTP 1xx-5xx response"
							if wantBlocked {
								expected = "HTTP 000 (blocked)"
							}
							GinkgoWriter.Printf("VM API probe while %s: observed HTTP %q (expected %s)\n", intent, status, expected)
							previousStatus = status
						}
						if wantBlocked {
							g.Expect(status).To(Equal("000"), "API access from the VM should be blocked while %s", intent)
							return
						}
						g.Expect(status).To(MatchRegexp("^[1-5][0-9]{2}$"), "API access from the authorized VM should return a valid HTTP status while %s", intent)
					}, 5*time.Minute, 10*time.Second).Should(Succeed(), "VM API connectivity did not reach expected state while %s", intent)
				}

				By("updating cluster to remove VM from authorized CIDRs")
				updateAuthorizedCIDRs([]*string{to.Ptr("192.0.2.0/24")}, "removing the VM from authorized CIDRs")

				By("verifying VM is blocked from API access after the RP update")
				assertVMConnectivity(true, "its CIDR is removed")

				By("restoring the VM as an authorized CIDR through the RP")
				updateAuthorizedCIDRs([]*string{to.Ptr(vmCIDR)}, "restoring the VM authorized CIDR")

				By("verifying VM API access recovers after restoring the authorized CIDR")
				assertVMConnectivity(false, "its CIDR is restored")

				By("verifying authenticated VM API access recovers after restoring the authorized CIDR")
				var previousKubectlState string
				Eventually(func(g Gomega) {
					output, err := framework.RunVMCommand(ctx, tc, *resourceGroup.Name, vmName, kubectlTest, 2*time.Minute)
					state := "empty output"
					if err != nil {
						state = fmt.Sprintf("error: %v", err)
					} else if trimmed := strings.TrimSpace(output); trimmed != "" {
						state = "non-empty output"
					}
					if state != previousKubectlState {
						GinkgoWriter.Printf("VM authenticated kubectl probe after restoring CIDR: observed %s (expected non-empty output)\n", state)
						previousKubectlState = state
					}
					g.Expect(err).NotTo(HaveOccurred(), "authenticated kubectl access should recover after restoring the VM CIDR")
					g.Expect(strings.TrimSpace(output)).NotTo(BeEmpty(), "kubectl get nodes should return a response after restoring the VM CIDR")
				}, 5*time.Minute, 10*time.Second).Should(Succeed(), "authenticated kubectl access from the authorized VM did not recover after restoring the VM CIDR")
			},
		)
	})
})

func parseUnavailableResources(output string, skip ...string) []string {
	skipSet := make(map[string]bool)
	for _, s := range skip {
		skipSet[s] = true
	}

	var unavailable []string
	lines := strings.Split(strings.TrimSpace(output), "\n")

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		parts := strings.SplitN(line, ":", 2)
		if len(parts) == 2 {
			name := parts[0]
			if skipSet[name] {
				continue
			}
			unavailable = append(unavailable, fmt.Sprintf("%s (Available=%s)", name, parts[1]))
		} else {
			unavailable = append(unavailable, line)
		}
	}

	return unavailable
}
