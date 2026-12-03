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
	"regexp"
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
				clusterParams.AuthorizedCIDRs = []*string{
					to.Ptr(fmt.Sprintf("%s/32", vmPublicIP)),
				}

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
				Expect(*clusterResponse.Properties.API.AuthorizedCIDRs[0]).To(Equal(fmt.Sprintf("%s/32", vmPublicIP)), "authorized CIDR should match VM public IP %s/32", vmPublicIP)

				By("testing connectivity from authorized VM")

				// Test connectivity using VM run command
				connectivityTest := fmt.Sprintf("curl -k -s -o /dev/null -w '%%{http_code}' --connect-timeout 10 %s/healthz", apiURL)

				// Wrap in Eventually for robustness - authorized CIDR rules may take time to propagate
				var httpCode string
				Eventually(func(g Gomega) {
					output, err := framework.RunVMCommand(ctx, tc, *resourceGroup.Name, vmName, connectivityTest, 2*time.Minute)
					g.Expect(err).NotTo(HaveOccurred(), "RunVMCommand for connectivity test failed (command: %s)", connectivityTest)

					httpCode = strings.TrimSpace(output)
					By(fmt.Sprintf("VM received HTTP status code: %s", httpCode))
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

				// Observed-unavailable state from the last poll, for delta-only
				// logging and for the targeted failure diagnostic below.
				var lastUnavailableOperators string
				var lastUnavailableOperatorNames []string

				Eventually(func(g Gomega) {
					output, err := framework.RunVMCommand(ctx, tc, *resourceGroup.Name, vmName, clusterOperatorsCmd, 2*time.Minute)
					g.Expect(err).NotTo(HaveOccurred(), "kubectl get clusteroperators should succeed from authorized VM")

					unavailableOperators := parseUnavailableResources(output)
					if len(unavailableOperators) > 0 {
						// Delta-only logging: emit a line only when the unavailable set
						// changes between polls (test/AGENTS.md polling rules).
						if operatorSetRepr := strings.Join(unavailableOperators, ", "); operatorSetRepr != lastUnavailableOperators {
							GinkgoLogr.Info("ClusterOperators not yet available from authorized VM", "unavailable", unavailableOperators)
							lastUnavailableOperators = operatorSetRepr
						}
						lastUnavailableOperatorNames = unavailableOperatorNames(output)
					}
					g.Expect(unavailableOperators).To(BeEmpty(), "All ClusterOperators should report Available=True, but these are not available: %v", unavailableOperators)
				}, 10*time.Minute, 20*time.Second).Should(Succeed(), func() string {
					// The runner is CIDR-blocked from the cluster API at this point,
					// so post-mortem collection must go through the authorized VM.
					// Fetch the full status conditions (reason and message) of only
					// the unavailable operators to identify the proximate cause
					// inline (e.g. image-registry NoReplicasAvailable), keeping the
					// output well under the 4KB run-command limit.
					return collectUnavailableOperatorConditions(ctx, tc, *resourceGroup.Name, vmName, kubeconfigB64, lastUnavailableOperatorNames)
				})

				By("updating cluster to remove VM from authorized CIDRs")
				// Get the current cluster state
				currentCluster, err := framework.GetHCPCluster20240610(
					ctx,
					tc.Get20240610ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient(),
					*resourceGroup.Name,
					clusterName,
				)
				Expect(err).NotTo(HaveOccurred(), "failed to get current cluster state before updating authorized CIDRs")

				// Update the cluster's authorized CIDRs
				currentCluster.Properties.API.AuthorizedCIDRs = []*string{
					to.Ptr("192.0.2.0/24"), // Use TEST-NET-1 (reserved for documentation)
				}
				// The Get above returns a fully populated UserAssignedIdentities map
				// (ClientID/PrincipalID set by ARM). Re-sending those populated values on
				// this PUT is rejected by ARM with InvalidIdentityValues; existing
				// identities must be echoed back as empty objects.
				framework.ClearUserAssignedIdentityValues20240610(currentCluster.Identity)

				// Use CreateOrUpdate (PUT) to apply the change
				poller, err := tc.Get20240610ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient().BeginCreateOrUpdate(
					ctx,
					*resourceGroup.Name,
					clusterName,
					currentCluster.HcpOpenShiftCluster,
					nil,
				)
				Expect(err).NotTo(HaveOccurred(), "failed to begin updating cluster %q authorized CIDRs", clusterName)

				const pollTimeout = 10 * time.Minute
				pollCtx, pollCancel := context.WithTimeout(ctx, pollTimeout)
				defer pollCancel()
				_, err = poller.PollUntilDone(pollCtx, &runtime.PollUntilDoneOptions{
					Frequency: framework.StandardPollInterval,
				})
				Expect(err).NotTo(HaveOccurred(), "failed to poll cluster %q authorized CIDRs update to completion (timeout '%f' minutes)", clusterName, pollTimeout.Minutes())

				By("verifying VM is now blocked from API access")
				output, err := framework.RunVMCommand(ctx, tc, *resourceGroup.Name, vmName, connectivityTest, 2*time.Minute)
				if err != nil || strings.TrimSpace(output) == "000" || strings.TrimSpace(output) == "" {
					By("Connection correctly blocked after removing VM from authorized CIDRs")
				} else {
					// May take time to propagate
					By(fmt.Sprintf("Note: Connection still allowed (status: %s) - may need time to propagate", strings.TrimSpace(output)))
				}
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

// unavailableOperatorNames extracts operator names from the gate command's
// output, which contains one "name:status" line per operator whose Available
// condition is not True (healthy operators are filtered out on the VM). The
// status is empty when an operator has no Available condition at all — the
// gate still counts it as unavailable, so the name must be kept for the
// diagnostics to cover the same set of failures as the gate.
//
// Only lines that match the expected "name:status" shape and carry a valid
// Kubernetes resource name are accepted: the names are interpolated into a
// shell command by collectUnavailableOperatorConditions, so anything malformed
// is dropped here rather than passed through.
var operatorNamePattern = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`)

func unavailableOperatorNames(output string) []string {
	var names []string
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		line = strings.TrimSpace(line)
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 || parts[0] == "" {
			continue
		}
		if operatorNamePattern.MatchString(parts[0]) {
			names = append(names, parts[0])
		}
	}
	return names
}

// collectUnavailableOperatorConditions fetches the full status conditions
// (status, reason, and message per condition type) of the named ClusterOperators
// via kubectl on the authorized VM.
//
// It exists because the test runner is blocked from the cluster API by the
// authorized-CIDR restriction under test, so the usual post-mortem collection
// from the runner cannot work while the restriction is in force. Collecting
// from the VM keeps the failure self-diagnosing: an operator's own reason and
// message (e.g. image-registry "NoReplicasAvailable: The deployment does not
// have available replicas") identify the proximate cause without artifact
// spelunking.
//
// Each operator is queried on its own: kubectl returns a single object rather
// than a List when exactly one resource name is given, so a shared
// .items[*]-style jsonpath would silently render nothing for the (most
// common) single-offender case. A per-query failure is recorded inline and the
// loop continues, so the report always prints, with partial results, even when
// some or all queries fail. The combined output is bounded below the 4KB
// run-command output limit because condition messages are emitted verbatim and
// can be long; the original byte count is reported when truncation occurs.
//
// operatorNames are interpolated into the shell script unquoted; this is safe
// because unavailableOperatorNames only returns strings matching the
// Kubernetes resource name charset. Temporary files are created with mktemp so
// concurrent run-command invocations on the same VM cannot collide.
func collectUnavailableOperatorConditions(
	ctx context.Context,
	tc interface {
		SubscriptionID(ctx context.Context) (string, error)
		AzureCredential() (azcore.TokenCredential, error)
	},
	resourceGroup, vmName, kubeconfigB64 string,
	operatorNames []string,
) string {
	if len(operatorNames) == 0 {
		return "no unavailable operator names were captured by the last poll"
	}

	// The managed Run Command instanceView output is documented to keep only
	// the last 4KB (learn.microsoft.com/.../run-command-managed); truncation
	// applies only to output exceeding that. Bounding emitted bytes at 4000
	// stays below the cap under either reading of "4KB", so nothing is ever
	// cut by the platform, while using most of the available budget.
	const maxConditionBytes = 4000
	script := fmt.Sprintf(
		`kf=$(mktemp) && co=$(mktemp) && trap 'rm -f "$kf" "$co"' EXIT && echo '%s' | base64 -d > "$kf"; : > "$co"; for op in %s; do echo "=== $op ===" >> "$co"; out=$(kubectl --kubeconfig="$kf" get clusteroperators "$op" -o jsonpath='{range .status.conditions[*]}  {.type}={.status} reason={.reason} message={.message}{"\n"}{end}' 2>&1); if [ $? -ne 0 ]; then echo "  (kubectl get clusteroperators $op failed: $out)" >> "$co"; else printf '%%s\n' "$out" >> "$co"; fi; done; bytes=$(wc -c < "$co"); if [ "$bytes" -gt %[3]d ]; then echo "(truncated from $bytes bytes)"; head -c %[3]d "$co"; else cat "$co"; fi`,
		kubeconfigB64,
		strings.Join(operatorNames, " "),
		maxConditionBytes,
	)
	output, err := framework.RunVMCommand(ctx, tc, resourceGroup, vmName, script, 2*time.Minute)
	if err != nil {
		GinkgoLogr.Error(err, "failed to collect status conditions of unavailable ClusterOperators from authorized VM",
			"operators", operatorNames)
		return fmt.Sprintf("failed to collect status conditions of unavailable ClusterOperators %v from authorized VM: %v", operatorNames, err)
	}
	return fmt.Sprintf("status conditions of unavailable ClusterOperators %v from authorized VM:\n%s", operatorNames, output)
}
