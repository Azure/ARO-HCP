// Copyright 2025 Microsoft Corporation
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

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/rest"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
	"github.com/Azure/ARO-HCP/test/util/verifiers"
)

var _ = Describe("SRE", func() {
	BeforeEach(func() {
		// do nothing.  per test initialization usually ages better than shared.
	})

	It("should be able to log into a cluster via a breakglass session",
		labels.RequireNothing,
		labels.High,
		labels.Positive,
		labels.CoreInfraService,
		labels.DevelopmentOnly,
		labels.AroRpApiCompatible,
		labels.MIContainers(1),
		labels.StartPriority(30),
		func(ctx context.Context) {
			const (
				engineeringNetworkSecurityGroupName = "sre-nsg-name"
				engineeringVnetName                 = "sre-vnet-name"
				engineeringVnetSubnetName           = "sre-vnet-subnet1"
				engineeringClusterName              = "sre-hcp-cluster"
			)
			tc := framework.NewTestContext()

			if tc.UsePooledIdentities() {
				err := tc.AssignIdentityContainers(ctx, 1, framework.IdentityContainerAssignmentRetryInterval)
				Expect(err).NotTo(HaveOccurred(), "failed to assign identity containers")
			}

			By("creating a resource group")
			resourceGroup, err := tc.NewResourceGroup(ctx, "admin-api-breakglass", tc.Location())
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group for admin-api-breakglass")

			By("creating cluster parameters")
			clusterParams := framework.NewDefaultClusterParams20240610()
			clusterParams.ClusterName = engineeringClusterName
			managedResourceGroupName := framework.SuffixName(*resourceGroup.Name, "-managed", 64)
			clusterParams.ManagedResourceGroupName = managedResourceGroupName

			By("creating customer resources")
			clusterParams, err = tc.CreateClusterCustomerResources20240610(ctx,
				resourceGroup,
				clusterParams,
				map[string]interface{}{
					"customerNsgName":        engineeringNetworkSecurityGroupName,
					"customerVnetName":       engineeringVnetName,
					"customerVnetSubnetName": engineeringVnetSubnetName,
				},
				TestArtifactsFS,
				framework.RBACScopeResourceGroup,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create customer resources for breakglass cluster")

			By("creating the HCP cluster")
			err = tc.CreateHCPClusterFromParam20240610(
				ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				clusterParams,
				framework.ClusterCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create HCP cluster %q", engineeringClusterName)

			hcpResourceID := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.RedHatOpenshift/hcpOpenShiftClusters/%s", metadataapi.Must(tc.SubscriptionID(ctx)), *resourceGroup.Name, engineeringClusterName)

			// commonVerifiers are run for both aro-sre-pso and aro-sre-csa access levels.
			// They cover actual data access smoke tests and SSAR-based read permission
			// for both aro-sre-pso and aro-sre-csa access levels.
			commonVerifiers := []verifiers.HostedClusterVerifier{
				// Actual data access smoke tests
				verifiers.VerifyListNamespaced("kube-system", "pods", "configmaps"),
				verifiers.VerifyList("nodes", "namespaces"),
				//verifiers.VerifyGetDeploymentLogs("openshift-monitoring", "prometheus-operator", ""),
				// Read access across API groups
				verifiers.VerifyRBACAllowed(
					// core API resources
					verifiers.CanList("", "services"),
					verifiers.CanList("", "endpoints"),
					verifiers.CanList("", "events"),
					verifiers.CanList("", "persistentvolumeclaims"),
					verifiers.CanGet("", "persistentvolumes"),
					verifiers.CanList("", "serviceaccounts"),
					verifiers.CanList("", "resourcequotas"),
					verifiers.CanList("", "limitranges"),
					verifiers.CanList("", "replicationcontrollers"),
					verifiers.CanGet("", "componentstatuses"),
					// core subresource
					verifiers.CanGetSubresource("", "pods", "log"),
					// apps
					verifiers.CanList("apps", "deployments"),
					verifiers.CanList("apps", "daemonsets"),
					verifiers.CanList("apps", "statefulsets"),
					verifiers.CanList("apps", "replicasets"),
					// batch
					verifiers.CanList("batch", "jobs"),
					verifiers.CanList("batch", "cronjobs"),
					// networking
					verifiers.CanList("networking.k8s.io", "networkpolicies"),
					verifiers.CanList("networking.k8s.io", "ingresses"),
					// rbac
					verifiers.CanList("rbac.authorization.k8s.io", "clusterroles"),
					verifiers.CanList("rbac.authorization.k8s.io", "clusterrolebindings"),
					verifiers.CanList("rbac.authorization.k8s.io", "roles"),
					verifiers.CanList("rbac.authorization.k8s.io", "rolebindings"),
					// storage
					verifiers.CanList("storage.k8s.io", "storageclasses"),
					verifiers.CanList("storage.k8s.io", "volumeattachments"),
					// apiextensions
					verifiers.CanList("apiextensions.k8s.io", "customresourcedefinitions"),
					// policy
					verifiers.CanList("policy", "poddisruptionbudgets"),
					// autoscaling
					verifiers.CanList("autoscaling", "horizontalpodautoscalers"),
					// coordination
					verifiers.CanList("coordination.k8s.io", "leases"),
					// discovery
					verifiers.CanList("discovery.k8s.io", "endpointslices"),
					// certificates
					verifiers.CanList("certificates.k8s.io", "certificatesigningrequests"),
					// scheduling
					verifiers.CanList("scheduling.k8s.io", "priorityclasses"),
					// node
					verifiers.CanList("node.k8s.io", "runtimeclasses"),
					// admissionregistration
					verifiers.CanList("admissionregistration.k8s.io", "mutatingwebhookconfigurations"),
					verifiers.CanList("admissionregistration.k8s.io", "validatingwebhookconfigurations"),
					// apiregistration
					verifiers.CanList("apiregistration.k8s.io", "apiservices"),
					// OpenShift: config
					verifiers.CanList("config.openshift.io", "clusterversions"),
					verifiers.CanList("config.openshift.io", "clusteroperators"),
					verifiers.CanList("config.openshift.io", "infrastructures"),
					// OpenShift: security
					verifiers.CanList("security.openshift.io", "securitycontextconstraints"),
					// OpenShift: route
					verifiers.CanList("route.openshift.io", "routes"),
					// OpenShift: image
					verifiers.CanList("image.openshift.io", "imagestreams"),
					// auth: create permissions
					verifiers.CanCreate("authentication.k8s.io", "tokenreviews"),
					verifiers.CanCreate("authorization.k8s.io", "selfsubjectaccessreviews"),
					verifiers.CanCreate("authorization.k8s.io", "subjectaccessreviews"),
				),
			}

			By("resolving current Azure identity")
			currentIdentity, err := tc.GetCurrentAzureIdentityDetails(ctx)
			Expect(err).NotTo(HaveOccurred(), "failed to resolve current Azure identity")

			// aro-sre-pso access — bound to system:aro-sre ClusterRole (read-only)

			By("creating SRE breakglass credentials with aro-sre-pso permissions")
			aroSrePsoRestConfig, expiresAt, err := tc.CreateSREBreakglassCredentials(ctx, hcpResourceID, 2*time.Minute, "aro-sre-pso", currentIdentity)
			Expect(err).NotTo(HaveOccurred(), "failed to create SRE breakglass credentials with aro-sre-pso permissions")
			Expect(expiresAt).To(BeTemporally(">", time.Now()), "breakglass credentials already expired on obtain")
			err = runCreateSREBreakglassCredentialsVerifier(ctx, "system:cluster-readers", aroSrePsoRestConfig, append(commonVerifiers,
				// Negative: secrets read is forbidden (actual access test)
				verifiers.ExpectForbidden(verifiers.VerifyListNamespaced("kube-system", "secrets")),
				// Negative: write operations are forbidden
				verifiers.VerifyRBACDenied(
					verifiers.CanCreate("", "pods"),
					verifiers.CanDelete("", "pods"),
					verifiers.CanUpdate("", "pods"),
					verifiers.CanCreate("", "configmaps"),
					verifiers.CanDelete("", "configmaps"),
					verifiers.CanCreate("", "namespaces"),
					verifiers.CanDelete("", "namespaces"),
					verifiers.CanDelete("", "nodes"),
					verifiers.CanUpdate("apps", "deployments"),
					verifiers.CanDelete("apps", "deployments"),
					verifiers.CanCreate("apps", "deployments"),
					verifiers.CanGet("", "secrets"),
				),
			))
			Expect(err).NotTo(HaveOccurred(), "failed to verify aro-sre-pso breakglass session permissions")
			By("waiting for the session to expire")
			waitForSessionExpiration(expiresAt)
			By("verifying the session is expired")
			Eventually(func() error {
				return verifiers.VerifyList("namespaces").Verify(ctx, aroSrePsoRestConfig)
			}, 30*time.Second, 2*time.Second).Should(HaveOccurred())

			// aro-sre-csa access — bound to cluster-admin ClusterRole (full access)

			By("creating SRE breakglass credentials with aro-sre-csa permissions")
			aroSreCsaRestConfig, expiresAt, err := tc.CreateSREBreakglassCredentials(ctx, hcpResourceID, 2*time.Minute, "aro-sre-csa", currentIdentity)
			Expect(err).NotTo(HaveOccurred(), "failed to create SRE breakglass credentials with aro-sre-csa permissions")
			err = runCreateSREBreakglassCredentialsVerifier(ctx, "system:masters", aroSreCsaRestConfig, append(commonVerifiers,
				// Positive: can read secrets (cluster-admin)
				verifiers.VerifyListNamespaced("kube-system", "secrets"),
				// Positive: has full write access (cluster-admin)
				verifiers.VerifyRBACAllowed(
					verifiers.CanGet("", "secrets"),
					verifiers.CanCreate("", "pods"),
					verifiers.CanDelete("", "pods"),
					verifiers.CanCreate("", "namespaces"),
					verifiers.CanCreate("apps", "deployments"),
					verifiers.CanDelete("apps", "deployments"),
					verifiers.CanUpdate("apps", "deployments"),
					verifiers.CanList("monitoring.coreos.com", "prometheusrules"),
					verifiers.CanList("monitoring.coreos.com", "servicemonitors"),
					verifiers.CanList("operator.openshift.io", "ingresscontrollers"),
				),
			))
			Expect(err).NotTo(HaveOccurred(), "failed to verify aro-sre-csa breakglass session permissions")
			By("waiting for the session to expire")
			waitForSessionExpiration(expiresAt)
			By("verifying the session is expired")
			Eventually(func() error {
				return verifiers.VerifyList("namespaces").Verify(ctx, aroSreCsaRestConfig)
			}, 30*time.Second, 2*time.Second).Should(HaveOccurred())

			// owner access restriction

			By("trying to access a breakglass session of another user")
			otherUserRestConfig, expiresAt, err := tc.CreateSREBreakglassCredentials(ctx, hcpResourceID, framework.SessionReadyTTL, "aro-sre-pso", &framework.AzureIdentityDetails{
				PrincipalName: "other-app-oid",
				PrincipalType: framework.PrincipalTypeAADServicePrincipal,
			})
			Expect(err).NotTo(HaveOccurred(), "failed to create breakglass credentials for another user")
			Expect(expiresAt).To(BeTemporally(">", time.Now()), "breakglass credentials already expired on obtain")
			By("and expecting cluster access to be denied")
			Expect(verifiers.VerifyWhoAmI("aro-sre").Verify(ctx, otherUserRestConfig)).To(HaveOccurred(), "expected cluster access to be denied for a different user's breakglass session")
		})

	It("should be able to retrieve serial console logs for a VM",
		labels.RequireNothing,
		labels.Medium,
		labels.Positive,
		labels.CoreInfraService,
		labels.DevelopmentOnly,
		labels.AroRpApiCompatible,
		labels.MIContainers(1),
		labels.StartPriority(30),
		func(ctx context.Context) {
			const (
				engineeringNetworkSecurityGroupName = "sre-nsg-name"
				engineeringVnetName                 = "sre-vnet-name"
				engineeringVnetSubnetName           = "sre-vnet-subnet1"
				engineeringClusterName              = "sre-hcp-cluster-sc"
			)
			tc := framework.NewTestContext()

			if tc.UsePooledIdentities() {
				err := tc.AssignIdentityContainers(ctx, 1, framework.IdentityContainerAssignmentRetryInterval)
				Expect(err).NotTo(HaveOccurred(), "failed to assign identity containers")
			}

			By("creating a resource group")
			resourceGroup, err := tc.NewResourceGroup(ctx, "admin-api-serialconsole", tc.Location())
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group for serial console test")

			By("creating cluster parameters")
			clusterParams := framework.NewDefaultClusterParams20240610()
			clusterParams.ClusterName = engineeringClusterName
			managedResourceGroupName := framework.SuffixName(*resourceGroup.Name, "-managed", 64)
			clusterParams.ManagedResourceGroupName = managedResourceGroupName

			By("creating customer resources")
			clusterParams, err = tc.CreateClusterCustomerResources20240610(ctx,
				resourceGroup,
				clusterParams,
				map[string]interface{}{
					"customerNsgName":        engineeringNetworkSecurityGroupName,
					"customerVnetName":       engineeringVnetName,
					"customerVnetSubnetName": engineeringVnetSubnetName,
				},
				TestArtifactsFS,
				framework.RBACScopeResourceGroup,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create customer resources for serial console cluster")

			By("creating the HCP cluster")
			err = tc.CreateHCPClusterFromParam20240610(
				ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				clusterParams,
				framework.ClusterCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create HCP cluster %q for serial console test", engineeringClusterName)

			By("creating a nodepool to provision worker VMs")
			nodePoolParams := framework.NewDefaultNodePoolParams20240610()
			nodePoolParams.ClusterName = engineeringClusterName
			nodePoolParams.NodePoolName = "worker"
			nodePoolParams.Replicas = int32(1)

			err = tc.CreateNodePoolFromParam20240610(ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				managedResourceGroupName,
				engineeringClusterName,
				nodePoolParams,
				framework.NodePoolCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create worker nodepool for serial console test")

			hcpResourceID := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.RedHatOpenshift/hcpOpenShiftClusters/%s", metadataapi.Must(tc.SubscriptionID(ctx)), *resourceGroup.Name, engineeringClusterName)

			By("resolving current Azure identity")
			currentIdentity, err := tc.GetCurrentAzureIdentityDetails(ctx)
			Expect(err).NotTo(HaveOccurred(), "failed to resolve current Azure identity for serial console test")

			By("getting VM name from managed resource group")
			vmName, err := tc.GetFirstVMFromManagedResourceGroup(ctx, managedResourceGroupName)
			Expect(err).NotTo(HaveOccurred(), "failed to get VM name from managed resource group %q", managedResourceGroupName)
			Expect(vmName).NotTo(BeEmpty(), "VM name from managed resource group %q should not be empty", managedResourceGroupName)

			By(fmt.Sprintf("retrieving serial console logs for VM %s", vmName))
			logs, err := tc.GetSerialConsoleLogs(ctx, hcpResourceID, vmName, currentIdentity)
			Expect(err).NotTo(HaveOccurred(), "failed to retrieve serial console logs for VM %q", vmName)

			By("verifying serial console logs contain boot information")
			// Serial console logs typically contain boot messages, kernel output, or systemd logs
			// We just verify that we got some content back
			Expect(len(logs)).To(BeNumerically(">", 0), "serial console logs for VM %q should have length greater than 0", vmName)

			By("testing error case: non-existent VM name")
			_, err = tc.GetSerialConsoleLogs(ctx, hcpResourceID, "non-existent-vm-12345", currentIdentity)
			Expect(err).To(HaveOccurred(), "expected error when retrieving serial console logs for non-existent VM")
			Expect(err.Error()).To(ContainSubstring("404"), "error for non-existent VM should contain 404 status code")

			By("testing error case: invalid VM name format")
			_, err = tc.GetSerialConsoleLogs(ctx, hcpResourceID, "-invalid-vm-name", currentIdentity)
			Expect(err).To(HaveOccurred(), "expected error when retrieving serial console logs with invalid VM name format")
			Expect(err.Error()).To(ContainSubstring("400"), "error for invalid VM name format should contain 400 status code")

			By("testing error case: empty VM name")
			_, err = tc.GetSerialConsoleLogs(ctx, hcpResourceID, "", currentIdentity)
			Expect(err).To(HaveOccurred(), "expected error when retrieving serial console logs with empty VM name")
			Expect(err.Error()).To(ContainSubstring("400"), "error for empty VM name should contain 400 status code")
		})

	It("should return 409 when boot diagnostics is disabled on a VM",
		labels.RequireNothing,
		labels.Medium,
		labels.Negative,
		labels.CoreInfraService,
		labels.DevelopmentOnly,
		labels.IntegrationOnly,
		labels.AroRpApiCompatible,
		labels.MIContainers(1),
		labels.StartPriority(30),
		func(ctx context.Context) {
			const (
				engineeringNetworkSecurityGroupName = "sre-nsg-name"
				engineeringVnetName                 = "sre-vnet-name"
				engineeringVnetSubnetName           = "sre-vnet-subnet1"
				engineeringClusterName              = "sre-hcp-cluster-bootdiag"
			)
			tc := framework.NewTestContext()

			if tc.UsePooledIdentities() {
				err := tc.AssignIdentityContainers(ctx, 1, framework.IdentityContainerAssignmentRetryInterval)
				Expect(err).NotTo(HaveOccurred(), "failed to assign identity containers")
			}

			By("creating a resource group")
			resourceGroup, err := tc.NewResourceGroup(ctx, "admin-api-serialconsole-bootdiag", tc.Location())
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group for boot diagnostics test")

			By("creating cluster parameters")
			clusterParams := framework.NewDefaultClusterParams20240610()
			clusterParams.ClusterName = engineeringClusterName
			managedResourceGroupName := framework.SuffixName(*resourceGroup.Name, "-managed", 64)
			clusterParams.ManagedResourceGroupName = managedResourceGroupName

			By("creating customer resources")
			clusterParams, err = tc.CreateClusterCustomerResources20240610(ctx,
				resourceGroup,
				clusterParams,
				map[string]interface{}{
					"customerNsgName":        engineeringNetworkSecurityGroupName,
					"customerVnetName":       engineeringVnetName,
					"customerVnetSubnetName": engineeringVnetSubnetName,
				},
				TestArtifactsFS,
				framework.RBACScopeResourceGroup,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create customer resources for boot diagnostics cluster")

			By("creating the HCP cluster")
			err = tc.CreateHCPClusterFromParam20240610(
				ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				clusterParams,
				framework.ClusterCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create HCP cluster %q for boot diagnostics test", engineeringClusterName)

			By("creating a nodepool to provision worker VMs")
			nodePoolParams := framework.NewDefaultNodePoolParams20240610()
			nodePoolParams.ClusterName = engineeringClusterName
			nodePoolParams.NodePoolName = "worker"
			nodePoolParams.Replicas = int32(1)

			err = tc.CreateNodePoolFromParam20240610(ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				managedResourceGroupName,
				engineeringClusterName,
				nodePoolParams,
				framework.NodePoolCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create worker nodepool for boot diagnostics test")

			hcpResourceID := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.RedHatOpenshift/hcpOpenShiftClusters/%s", metadataapi.Must(tc.SubscriptionID(ctx)), *resourceGroup.Name, engineeringClusterName)

			By("resolving current Azure identity")
			currentIdentity, err := tc.GetCurrentAzureIdentityDetails(ctx)
			Expect(err).NotTo(HaveOccurred(), "failed to resolve current Azure identity for boot diagnostics test")

			By("getting VM name from managed resource group")
			vmName, err := tc.GetFirstVMFromManagedResourceGroup(ctx, managedResourceGroupName)
			Expect(err).NotTo(HaveOccurred(), "failed to get VM name from managed resource group %q", managedResourceGroupName)
			Expect(vmName).NotTo(BeEmpty(), "VM name from managed resource group %q should not be empty", managedResourceGroupName)

			By("testing error case: boot diagnostics disabled")
			err = tc.DisableVMBootDiagnostics(ctx, managedResourceGroupName, vmName)
			Expect(err).NotTo(HaveOccurred(), "failed to disable boot diagnostics on VM %q", vmName)

			_, err = tc.GetSerialConsoleLogs(ctx, hcpResourceID, vmName, currentIdentity)
			Expect(err).To(HaveOccurred(), "expected error when retrieving serial console logs with boot diagnostics disabled on VM %q", vmName)
			Expect(err.Error()).To(ContainSubstring("409"), "error for disabled boot diagnostics should contain 409 status code")
			Expect(err.Error()).To(ContainSubstring("Conflict"), "error for disabled boot diagnostics should contain Conflict")
			Expect(err.Error()).To(ContainSubstring("Boot diagnostics are unexpectedly not enabled"), "error should mention boot diagnostics not enabled")
			Expect(err.Error()).To(ContainSubstring(vmName), "error should reference VM name %q", vmName)
		})

	It("should be able to perform alert suppression rule CRUD operations and render alert processing rules",
		labels.RequireNothing,
		labels.Medium,
		labels.Positive,
		labels.CoreInfraService,
		labels.DevelopmentOnly,
		labels.AroRpApiCompatible,
		labels.MIContainers(0),
		labels.Slow,
		func(ctx context.Context) {
			tc := framework.NewTestContext()

			// The PUT validates against the alert rule catalog, which the
			// fleet controller's alert suppression controller maintains from
			// the region's Prometheus rule groups. The test owns its rule
			// group on the services AMW, so the suppression target exists
			// only where this test runs and cannot interfere with real
			// alerting.
			const (
				scope     = "services"
				alertName = "E2EAlertSuppressionTest"
			)
			ruleGroupName := fmt.Sprintf("e2e-alert-suppression-%s", rand.String(6))
			alertRuleName := fmt.Sprintf("%s/%s", ruleGroupName, alertName)

			By("getting services AMW resource ID")
			servicesAMW, err := tc.GetServicesAMWResourceID(ctx)
			Expect(err).NotTo(HaveOccurred(), "failed to get services AMW resource ID")

			By("creating a test alert rule")
			// The rule group must exist and be enabled for the fleet
			// controller to catalog it. The test asserts on the rendered
			// alert processing rules, not on fired alerts, so the rule is
			// inert (it never fires) and carries no action groups.
			inertExpression := "vector(0) > 0"
			err = tc.CreatePrometheusRuleGroupAlertRule(ctx, servicesAMW, ruleGroupName, alertName, inertExpression, nil, nil)
			DeferCleanup(func(ctx context.Context) {
				_ = tc.DeletePrometheusRuleGroup(ctx, servicesAMW, ruleGroupName)
			})
			Expect(err).NotTo(HaveOccurred(), "failed to create prometheus rule group %q", ruleGroupName)

			By("creating an alert suppression rule (waits for the fleet controller to catalog the test rule)")
			now := time.Now().UTC()
			createReq := framework.AlertRuleRequest{
				Suppression: &framework.AlertRuleRequestSuppression{
					Filters: []string{"cluster-one", "cluster-two"},
					Jira:    "ARO-1234",
					Reason:  "e2e test suppression",
					Start:   now.Add(-time.Hour).Format(time.RFC3339),
					End:     now.Add(2 * time.Hour).Format(time.RFC3339),
				},
			}
			var created framework.AlertRule
			// The catalog is maintained by the fleet controller's periodic
			// poll, so the PUT can return 404 until the rule is cataloged.
			var lastPutErr string
			Eventually(func(g Gomega) {
				var err error
				created, err = tc.PutAlertSuppressionRule(ctx, scope, alertRuleName, createReq, http.StatusOK)
				if err != nil && err.Error() != lastPutErr {
					GinkgoLogr.Info("alert suppression rule not accepted yet",
						"alertRuleName", alertRuleName, "error", err.Error())
					lastPutErr = err.Error()
				}
				g.Expect(err).NotTo(HaveOccurred(), "failed to put alert suppression rule %q", alertRuleName)
			}).WithTimeout(5*time.Minute).WithPolling(15*time.Second).Should(Succeed(),
				"alert rule %q was never accepted by the alert suppression routes", alertRuleName)
			Expect(created.AlertRuleName).To(Equal(alertRuleName), "created alert rule name mismatch")
			Expect(created.Suppression).NotTo(BeNil(), "created alert rule carries the declared suppression")
			Expect(created.Suppression.Jira).To(Equal(createReq.Suppression.Jira), "created suppression jira mismatch")

			By("getting the alert suppression rule")
			retrieved, err := tc.GetAlertSuppressionRule(ctx, scope, alertRuleName, http.StatusOK)
			Expect(err).NotTo(HaveOccurred(), "failed to get alert suppression rule")
			Expect(retrieved.Suppression).NotTo(BeNil(), "retrieved alert rule carries the suppression")
			Expect(retrieved.Suppression.Jira).To(Equal(createReq.Suppression.Jira), "retrieved suppression jira mismatch")
			Expect(retrieved.Suppression.Reason).To(Equal(createReq.Suppression.Reason), "retrieved suppression reason mismatch")
			Expect(retrieved.Suppression.Filters).To(Equal([]string{"cluster-one", "cluster-two"}), "retrieved suppression filters mismatch (expected deduplicated and sorted)")

			By("updating the alert suppression rule")
			// Six filters exceed the five values one alert processing rule
			// condition allows, so the controller shards the suppression
			// across two rules.
			updateReq := framework.AlertRuleRequest{
				Suppression: &framework.AlertRuleRequestSuppression{
					Filters: []string{"cluster-one", "cluster-two", "cluster-three", "cluster-four", "cluster-five", "cluster-six"},
					Jira:    "ARO-5678",
					Reason:  "updated e2e test suppression",
					Start:   createReq.Suppression.Start,
					End:     createReq.Suppression.End,
				},
			}
			updated, err := tc.PutAlertSuppressionRule(ctx, scope, alertRuleName, updateReq, http.StatusOK)
			Expect(err).NotTo(HaveOccurred(), "failed to update alert suppression rule")
			Expect(updated.Suppression).NotTo(BeNil(), "updated alert rule carries the suppression")
			Expect(updated.Suppression.Jira).To(Equal(updateReq.Suppression.Jira), "updated suppression jira mismatch")
			Expect(updated.Suppression.Filters).To(HaveLen(6), "updated suppression carries all six filters")

			By("listing the alert rule catalog for the scope")
			Eventually(func(g Gomega) {
				var err error
				listResp, err := tc.ListAlertSuppressionRules(ctx, scope, http.StatusOK)
				g.Expect(err).NotTo(HaveOccurred(), "failed to list alert rules")
				g.Expect(len(listResp.Value)).To(BeNumerically(">", 0), "list should contain at least one alert rule")
				g.Expect(listResp.Value).To(ContainElement(HaveField("AlertRuleName", Equal(alertRuleName))),
					"list should contain the alert rule %q", alertRuleName)
			}).WithTimeout(5*time.Minute).WithPolling(15*time.Second).Should(Succeed(),
				"alert rule %q was never listed in the alert rule catalog", alertRuleName)

			By("waiting for the fleet controller to render the suppression")
			// The controller renders the declared suppression into alert
			// processing rules on its next reconcile, recording their names
			// in the catalog entry's status and reporting the outcome on the
			// Rendered condition. Its observed generation must match the
			// update, and the six filters must shard across two rules.
			const expectedAPRCount = 2
			var lastRenderState string
			Eventually(func(g Gomega) {
				rule, err := tc.GetAlertSuppressionRule(ctx, scope, alertRuleName, http.StatusOK)
				g.Expect(err).NotTo(HaveOccurred(), "failed to get alert suppression rule %q", alertRuleName)
				rendered := meta.FindStatusCondition(rule.Conditions, fleetapi.ConditionTypeAlertSuppressionRendered)
				renderState := fmt.Sprintf("renderedAPRs=%v condition=<none>", rule.RenderedAPRs)
				if rendered != nil {
					renderState = fmt.Sprintf("renderedAPRs=%v condition=%s observedGeneration=%d (reason %q: %s)",
						rule.RenderedAPRs, rendered.Status, rendered.ObservedGeneration, rendered.Reason, rendered.Message)
				}
				if renderState != lastRenderState {
					GinkgoLogr.Info("alert suppression render state",
						"alertRuleName", alertRuleName, "expectedAPRCount", expectedAPRCount, "observed", renderState)
					lastRenderState = renderState
				}
				g.Expect(rendered).NotTo(BeNil(), "alert rule %q has no %s condition yet",
					alertRuleName, fleetapi.ConditionTypeAlertSuppressionRendered)
				g.Expect(rendered.ObservedGeneration).To(Equal(updated.Generation),
					"alert rule %q render condition must reflect generation %d from the update", alertRuleName, updated.Generation)
				g.Expect(rendered.Status).To(Equal(metav1.ConditionTrue),
					"alert rule %q %s condition is %s (reason %q: %s), expected True",
					alertRuleName, rendered.Type, rendered.Status, rendered.Reason, rendered.Message)
				g.Expect(rule.RenderedAPRs).To(HaveLen(expectedAPRCount),
					"alert rule %q rendered alert processing rules %v, expected %d (one per five-filter shard)",
					alertRuleName, rule.RenderedAPRs, expectedAPRCount)
			}).WithTimeout(5*time.Minute).WithPolling(15*time.Second).Should(Succeed(),
				"the fleet controller never rendered the suppression of %q into the expected alert processing rules", alertRuleName)

			By("clearing the suppression with a null PUT")
			cleared, err := tc.PutAlertSuppressionRule(ctx, scope, alertRuleName, framework.AlertRuleRequest{}, http.StatusOK)
			Expect(err).NotTo(HaveOccurred(), "failed to clear alert suppression rule")
			Expect(cleared.Suppression).To(BeNil(), "cleared alert rule must carry no suppression")

			By("verifying the cleared rule through the GET route")
			retrievedCleared, err := tc.GetAlertSuppressionRule(ctx, scope, alertRuleName, http.StatusOK)
			Expect(err).NotTo(HaveOccurred(), "failed to get alert rule after clearing its suppression")
			Expect(retrievedCleared.Suppression).To(BeNil(), "cleared alert rule must carry no suppression")

			By("deleting the test alert rule")
			// Removing the rule group retires its catalog entry through the
			// fleet controller's retirement sequence, which also removes any
			// suppression declared for it.
			Expect(tc.DeletePrometheusRuleGroup(ctx, servicesAMW, ruleGroupName)).
				NotTo(HaveOccurred(), "failed to delete prometheus rule group %q", ruleGroupName)

			By("verifying suppression requests are rejected once the catalog entry is cleaned up")
			// The fleet controller retires the catalog entry once the rule
			// has been missing for its retirement grace period (2m in the
			// environments this test runs in), so until then the PUT keeps
			// succeeding (and recreating the suppression); once the entry is
			// gone the PUT is rejected with the catalog 404.
			var lastPutOutcome string
			Eventually(func(g Gomega) {
				_, err := tc.PutAlertSuppressionRule(ctx, scope, alertRuleName, createReq, http.StatusNotFound)
				outcome := "rejected with 404"
				if err != nil {
					outcome = err.Error()
				}
				if outcome != lastPutOutcome {
					GinkgoLogr.Info("suppression PUT outcome",
						"alertRuleName", alertRuleName, "outcome", outcome)
					lastPutOutcome = outcome
				}
				g.Expect(err).NotTo(HaveOccurred(), "expected PUT to be rejected with 404 once the alert rule is no longer cataloged")
			}).WithTimeout(10*time.Minute).WithPolling(15*time.Second).Should(Succeed(),
				"suppression requests for %q were never rejected after the alert rule was deleted", alertRuleName)
		})
})

// waitForSessionExpiration sleeps until the session's expiration time has passed.
// If the expiration is already in the past (e.g. session creation took longer
// than the TTL), this returns immediately.
func waitForSessionExpiration(expiresAt time.Time) {
	if remaining := time.Until(expiresAt); remaining > 0 {
		time.Sleep(remaining)
	}
}

func runCreateSREBreakglassCredentialsVerifier(ctx context.Context, expectedGroup string, restConfig *rest.Config, tests []verifiers.HostedClusterVerifier) error {
	By(fmt.Sprintf("verifying %s group membership", expectedGroup))
	Eventually(func() error {
		return verifiers.VerifyWhoAmI(expectedGroup).Verify(ctx, restConfig)
	}, 30*time.Second, 2*time.Second).Should(Succeed())
	for _, verifier := range tests {
		By(fmt.Sprintf("verifying %s", verifier.Name()))
		Eventually(func() error {
			return verifier.Verify(ctx, restConfig)
		}, 30*time.Second, 2*time.Second).Should(Succeed())
	}
	return nil
}
