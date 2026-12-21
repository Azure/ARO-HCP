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
	"math"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"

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

				// Test connectivity using VM run command, keeping HTTP status, TCP/TLS handshake
				// completion, connected IP, and curl exit code separate so shared-ingress pre-TLS
				// rejections (curl exit 35/56) and L3/L4 blocks (curl exit 7/28 before TCP connects)
				// are distinguished from DNS timeouts and post-TLS API stalls.
				const vmConnectivityPhaseTimeout = 5 * time.Minute
				assertVMConnectivity := func(wantBlocked bool, pinnedIP, intent string) string {
					probeCmd, err := buildCurlProbeCommand(apiURL, pinnedIP)
					Expect(err).NotTo(HaveOccurred(), "failed to build VM connectivity probe command while %s", intent)
					var previousObservation string
					var resolvedIP string
					phaseCtx, cancelPhase := context.WithTimeout(ctx, vmConnectivityPhaseTimeout)
					defer cancelPhase()
					Eventually(func(g Gomega) {
						output, err := framework.RunVMCommand(phaseCtx, tc, *resourceGroup.Name, vmName, probeCmd, 2*time.Minute)
						g.Expect(phaseCtx.Err()).NotTo(HaveOccurred(), "VM connectivity probe phase timed out while %s", intent)
						g.Expect(err).NotTo(HaveOccurred(), "VM connectivity probe should run while %s", intent)
						probe, err := parseCurlProbeOutput(output)
						g.Expect(err).NotTo(HaveOccurred(), "VM connectivity probe output should be well-formed while %s", intent)
						observation := probe.String()
						if observation != previousObservation {
							expected := "HTTP 1xx-5xx (tcpConnected=true, tlsConnected=true, curl exit 0)"
							if wantBlocked {
								expected = "HTTP 000 with pre-TLS CIDR denial (tcpConnected=true exit 35/56 or tcpConnected=false exit 7/28)"
							}
							GinkgoWriter.Printf("VM API probe while %s: observed %s (expected %s)\n", intent, observation, expected)
							previousObservation = observation
						}
						if wantBlocked {
							g.Expect(probe.isCIDRDenial()).To(BeTrue(), "API denial from the VM should fail before TLS completion with a CIDR block signal while %s (observed %s)", intent, observation)
							return
						}
						g.Expect(probe.exitCode).To(Equal(0), "API access from the authorized VM should complete without curl errors while %s (observed %s)", intent, observation)
						g.Expect(probe.tcpConnected).To(BeTrue(), "API access from the authorized VM should establish TCP while %s (observed %s)", intent, observation)
						g.Expect(probe.tlsConnected).To(BeTrue(), "API access from the authorized VM should complete TLS while %s (observed %s)", intent, observation)
						g.Expect(probe.status).To(MatchRegexp("^[1-5][0-9]{2}$"), "API access from the authorized VM should return a valid HTTP status while %s (observed %s)", intent, observation)
						g.Expect(net.ParseIP(probe.remoteIP)).NotTo(BeNil(), "API access from the authorized VM should report the connected IP while %s (observed %s)", intent, observation)
						resolvedIP = probe.remoteIP
					}).WithContext(phaseCtx).WithTimeout(vmConnectivityPhaseTimeout).WithPolling(10*time.Second).Should(Succeed(), "VM API connectivity did not reach expected state while %s", intent)
					return resolvedIP
				}

				// Wrap in Eventually for robustness - authorized CIDR rules may take time to propagate
				resolvedAPIIP := assertVMConnectivity(false, "", "verifying initial authorized VM connectivity")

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

				externalAuthParams := framework.NewDefaultExternalAuthParams20240610()
				By("provisioning the Entra external auth provider with an explicit username prefix")
				eac, err := tc.SetupEntraExternalAuth20240610(ctx, *resourceGroup.Name, clusterName, customerExternalAuthName, externalAuthParams)
				Expect(err).NotTo(HaveOccurred(), "failed to set up external auth %q for cluster %q", customerExternalAuthName, clusterName)

				By("verifying ExternalAuth is in a Succeeded state")
				eaResult, err := framework.GetExternalAuth20240610(ctx, tc.Get20240610ClientFactoryOrDie(ctx).NewExternalAuthsClient(), *resourceGroup.Name, clusterName, customerExternalAuthName)
				Expect(err).NotTo(HaveOccurred(), "failed to get external auth config %q", customerExternalAuthName)
				Expect(*eaResult.Properties.ProvisioningState).To(Equal(hcpsdk20240610preview.ExternalAuthProvisioningStateSucceeded), "external auth %q provisioning state should be Succeeded", customerExternalAuthName)

				By("creating a cluster role binding for the entra application via VM")
				createClusterRoleBindingCmd := fmt.Sprintf(
					`echo '%s' | base64 -d > /tmp/kubeconfig && kubectl --kubeconfig=/tmp/kubeconfig create clusterrolebinding external-auth-cluster-admin --clusterrole=cluster-admin --user=%s`,
					kubeconfigB64,
					eac.Subject,
				)
				_, err = framework.RunVMCommand(ctx, tc, *resourceGroup.Name, vmName, createClusterRoleBindingCmd, 2*time.Minute)
				Expect(err).NotTo(HaveOccurred(), "failed to create cluster role binding for external auth via VM")

				By("creating a rest config using OIDC authentication")
				config, err := eac.GetRESTConfig(ctx, adminRESTConfig)
				Expect(err).NotTo(HaveOccurred(), "failed to get OIDC REST config for external auth %q", customerExternalAuthName)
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
				clientSecretB64 := base64.StdEncoding.EncodeToString([]byte(eac.ClientSecret))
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

				By("updating cluster to remove VM from authorized CIDRs")
				updateAuthorizedCIDRs([]*string{to.Ptr("192.0.2.0/24")}, "removing the VM from authorized CIDRs")

				By("verifying VM is blocked from API access after the RP update")
				// Pin the API IP observed during the authorized probe so a transient DNS timeout
				// cannot be misclassified as an L3/L4 CIDR drop while preserving TLS SNI.
				assertVMConnectivity(true, resolvedAPIIP, "its CIDR is removed")

				By("restoring the VM as an authorized CIDR through the RP")
				updateAuthorizedCIDRs([]*string{to.Ptr(vmCIDR)}, "restoring the VM authorized CIDR")

				By("verifying VM API access recovers after restoring the authorized CIDR")
				assertVMConnectivity(false, resolvedAPIIP, "its CIDR is restored")

				By("verifying authenticated VM API access recovers after restoring the authorized CIDR")
				var previousKubectlState string
				recoveryCtx, cancelRecovery := context.WithTimeout(ctx, vmConnectivityPhaseTimeout)
				defer cancelRecovery()
				Eventually(func(g Gomega) {
					output, err := framework.RunVMCommand(recoveryCtx, tc, *resourceGroup.Name, vmName, kubectlTest, 2*time.Minute)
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
					g.Expect(recoveryCtx.Err()).NotTo(HaveOccurred(), "authenticated kubectl recovery phase timed out after restoring the VM CIDR")
					g.Expect(err).NotTo(HaveOccurred(), "authenticated kubectl access should recover after restoring the VM CIDR")
					g.Expect(strings.TrimSpace(output)).NotTo(BeEmpty(), "kubectl get nodes should return a response after restoring the VM CIDR")
				}).WithContext(recoveryCtx).WithTimeout(vmConnectivityPhaseTimeout).WithPolling(10*time.Second).Should(Succeed(), "authenticated kubectl access from the authorized VM did not recover after restoring the VM CIDR")
			},
		)
	})
})

const (
	curlExitCouldntConnect   = 7
	curlExitOperationTimeout = 28
	curlExitSSLConnectError  = 35
	curlExitRecvError        = 56
)

type curlProbeResult struct {
	status       string
	tcpConnected bool
	tlsConnected bool
	remoteIP     string
	exitCode     int
}

func (r curlProbeResult) String() string {
	return fmt.Sprintf("HTTP %q (tcpConnected=%t, tlsConnected=%t, remoteIP=%q, curl exit %d)", r.status, r.tcpConnected, r.tlsConnected, r.remoteIP, r.exitCode)
}

func (r curlProbeResult) isCIDRDenial() bool {
	if r.status != "000" || r.tlsConnected {
		return false
	}
	if r.tcpConnected {
		// Shared ingress HAProxy accepts TCP, inspects SNI on the TLS ClientHello,
		// and rejects unauthorized CIDRs via backend no-match before TLS completes.
		return r.exitCode == curlExitSSLConnectError || r.exitCode == curlExitRecvError
	}
	// L3/L4 enforcement (NSG or LoadBalancer) refuses or drops TCP before connect completes.
	return r.exitCode == curlExitCouldntConnect || r.exitCode == curlExitOperationTimeout
}

func buildCurlProbeCommand(apiURL, pinnedIP string) (string, error) {
	parsedURL, err := url.Parse(apiURL)
	if err != nil || parsedURL.Scheme == "" || parsedURL.Hostname() == "" {
		return "", fmt.Errorf("invalid API URL %q for curl probe", apiURL)
	}
	resolveFlag := ""
	if pinnedIP != "" {
		ip := net.ParseIP(strings.TrimSpace(pinnedIP))
		if ip == nil {
			return "", fmt.Errorf("invalid pinned IP %q for curl probe", pinnedIP)
		}
		port := parsedURL.Port()
		if port == "" {
			if parsedURL.Scheme == "http" {
				port = "80"
			} else {
				port = "443"
			}
		}
		addr := ip.String()
		if ip.To4() == nil {
			addr = "[" + addr + "]"
		}
		resolveFlag = fmt.Sprintf("--resolve '%s:%s:%s' ", parsedURL.Hostname(), port, addr)
	}
	return fmt.Sprintf(
		`rc=0; out=$(LC_ALL=C curl -k -s -o /dev/null %s-w '%%{http_code}|%%{time_connect}|%%{time_appconnect}|%%{remote_ip}' --connect-timeout 10 --max-time 15 '%s/healthz') || rc=$?; printf '%%s|%%s' "$out" "$rc"`,
		resolveFlag,
		strings.TrimRight(apiURL, "/"),
	), nil
}

func parseCurlProbeOutput(output string) (curlProbeResult, error) {
	trimmed := strings.TrimSpace(output)
	parts := strings.Split(trimmed, "|")
	if len(parts) != 5 {
		return curlProbeResult{}, fmt.Errorf("unexpected curl probe output %q (expected <http_code>|<time_connect>|<time_appconnect>|<remote_ip>|<exit_code>)", trimmed)
	}
	timeConnect, err := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
	if err != nil || math.IsNaN(timeConnect) || math.IsInf(timeConnect, 0) || timeConnect < 0 {
		return curlProbeResult{}, fmt.Errorf("invalid curl time_connect in %q", trimmed)
	}
	timeAppConnect, err := strconv.ParseFloat(strings.TrimSpace(parts[2]), 64)
	if err != nil || math.IsNaN(timeAppConnect) || math.IsInf(timeAppConnect, 0) || timeAppConnect < 0 {
		return curlProbeResult{}, fmt.Errorf("invalid curl time_appconnect in %q", trimmed)
	}
	exitCode, err := strconv.Atoi(strings.TrimSpace(parts[4]))
	if err != nil {
		return curlProbeResult{}, fmt.Errorf("invalid curl exit code in %q: %w", trimmed, err)
	}
	return curlProbeResult{
		status:       strings.TrimSpace(parts[0]),
		tcpConnected: timeConnect > 0,
		tlsConnected: timeAppConnect > 0,
		remoteIP:     strings.TrimSpace(parts[3]),
		exitCode:     exitCode,
	}, nil
}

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
