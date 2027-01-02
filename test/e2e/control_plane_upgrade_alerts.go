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

	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/kubernetes"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/coreapihelpers"
	hcpsdk20240610preview "github.com/Azure/ARO-HCP/test/sdk/v20240610preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	"github.com/Azure/ARO-HCP/test/util/config"
	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
	promutil "github.com/Azure/ARO-HCP/test/util/prometheus"
	"github.com/Azure/ARO-HCP/test/util/verifiers"
)

// The test follows one alert from Azure Monitor through Kusto and Backend until
// HCPPostUpgradeNewAlert fires for its HCP. The rule that decides which alerts count is covered
// by the Backend unit tests.
var _ = Describe("Engineering", func() {
	It("should report alerts that are new since a control plane upgrade",
		labels.StartPriority(90),
		labels.RequireNothing,
		labels.Medium,
		labels.Positive,
		labels.RequiresConfig,
		labels.DevelopmentOnly,
		labels.MIContainers(1),
		func(ctx context.Context) {
			const (
				installMinor = "4.21"
				targetMinor  = "4.22"
				alertName    = "E2EAlertAfterUpgrade"
				// The wait for HCPPostUpgradeNewAlert starts when the control plane serves the new
				// version. Backend reports the alert 17 minutes after the upgrade completed at the
				// earliest, and a new series can reach Azure Monitor more than ten minutes late.
				firingTimeout = 45 * time.Minute
			)
			tc := framework.NewTestContext()
			if tc.UsePooledIdentities() {
				Expect(tc.AssignIdentityContainers(ctx, 1, framework.IdentityContainerAssignmentRetryInterval)).To(Succeed(), "assign identities for the upgrade test")
			}
			cred, err := tc.AzureCredential()
			Expect(err).NotTo(HaveOccurred(), "get test credential")
			servicesWorkspaceID, err := tc.GetServicesAMWResourceID(ctx)
			Expect(err).NotTo(HaveOccurred(), "resolve services workspace")
			servicesWorkspace, err := azcorearm.ParseResourceID(servicesWorkspaceID)
			Expect(err).NotTo(HaveOccurred(), "parse services workspace ID")

			By("creating an HCP at the previous minor version")
			params := framework.NewDefaultClusterParams20240610()
			params.ClusterName = "upgrade-alert"
			params.ChannelGroup = framework.DefaultOpenshiftChannelGroup()
			install, target := installMinor, targetMinor
			if params.ChannelGroup == "nightly" {
				for _, version := range []*string{&install, &target} {
					resolved, err := framework.GetLatestNightlyInstallVersion(ctx, params.ChannelGroup, *version)
					if framework.IsVersionNotFoundError(err) || framework.IsIncompatibleNightlyVersionError(err) {
						Skip(fmt.Sprintf("no usable nightly version for %s: %v", *version, err))
					}
					Expect(err).NotTo(HaveOccurred(), "resolve nightly version for %s", *version)
					*version = resolved
				}
			}
			params.OpenshiftVersionId = install
			rg, err := tc.NewResourceGroup(ctx, "upgrade-alerts", tc.Location())
			Expect(err).NotTo(HaveOccurred(), "create customer resource group")
			params.ManagedResourceGroupName = framework.SuffixName(*rg.Name, "managed", 64)
			params, err = tc.CreateClusterCustomerResources20240610(ctx, rg, params, map[string]interface{}{}, TestArtifactsFS, framework.RBACScopeResourceGroup)
			Expect(err).NotTo(HaveOccurred(), "create customer infrastructure")
			Expect(tc.CreateHCPClusterFromParam20240610(ctx, GinkgoLogr, *rg.Name, params, framework.ClusterCreationTimeout)).To(Succeed(), "create HCP at %s", install)

			clusters := tc.Get20240610ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient()
			adminRESTConfig, err := tc.GetAdminRESTConfigForHCPCluster20240610(ctx, clusters, *rg.Name, params.ClusterName, framework.GetAdminRESTConfigTimeout)
			Expect(err).NotTo(HaveOccurred(), "get admin credentials")
			kubeClient, err := kubernetes.NewForConfig(adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "create Kubernetes client")
			versionBeforeUpgrade, err := kubeClient.Discovery().ServerVersion()
			Expect(err).NotTo(HaveOccurred(), "get kube-apiserver version before the upgrade")

			By(fmt.Sprintf("triggering the control plane upgrade from %s to %s", install, target))
			versionLine, versionTags := framework.ControlPlaneExactVersionPatchTags(target)
			upgrade := hcpsdk20240610preview.HcpOpenShiftClusterUpdate{
				Tags: framework.TagsForPatch(params.Tags, versionTags),
				Properties: &hcpsdk20240610preview.HcpOpenShiftClusterPropertiesUpdate{Version: &hcpsdk20240610preview.VersionProfile{
					ID:           to.Ptr(versionLine),
					ChannelGroup: to.Ptr(params.ChannelGroup),
				}},
			}
			_, err = framework.UpdateHCPCluster20240610(ctx, clusters, *rg.Name, params.ClusterName, upgrade, framework.HCPClusterVersionUpgradeTimeout)
			Expect(err).NotTo(HaveOccurred(), "trigger the upgrade to %s", target)

			By("raising an alert that names the HCP")
			subscriptionID, err := tc.SubscriptionID(ctx)
			Expect(err).NotTo(HaveOccurred(), "get customer subscription")
			hcp, err := coreapihelpers.ToClusterResourceID(subscriptionID, *rg.Name, params.ClusterName)
			Expect(err).NotTo(HaveOccurred(), "construct the HCP resource ID")
			deployFiringAlert(ctx, cred, tc.Location(), servicesWorkspace, alertName, hcp.String())

			By("waiting for the control plane to serve the new version")
			Eventually(ctx, func() error {
				return verifiers.VerifyHCPCluster(ctx, adminRESTConfig,
					verifiers.VerifyKubeAPIServerServerVersionUpgraded(versionBeforeUpgrade),
					verifiers.VerifyHostedControlPlaneYStreamUpgrade(install, target))
			}).WithTimeout(framework.HCPClusterVersionUpgradeTimeout).WithPolling(2*time.Minute).Should(Succeed(), "control plane serves %s", target)

			By("waiting for HCPPostUpgradeNewAlert to fire for the HCP")
			endpoint, err := promutil.LookupPrometheusEndpoint(ctx, cred, servicesWorkspace.SubscriptionID, servicesWorkspace.ResourceGroupName, servicesWorkspace.Name)
			Expect(err).NotTo(HaveOccurred(), "resolve services Prometheus endpoint")
			firing := fmt.Sprintf(`ALERTS{alertname="HCPPostUpgradeNewAlert",alertstate="firing",resource_id=%q}`, strings.ToLower(hcp.String()))
			waitStart := time.Now()
			lastProgress := waitStart
			Eventually(ctx, func(g Gomega) {
				now := time.Now()
				resp, err := promutil.QueryRange(ctx, http.DefaultClient, cred, endpoint, firing, now.Add(-20*time.Minute), now, "60s")
				g.Expect(err).NotTo(HaveOccurred(), "query HCPPostUpgradeNewAlert for %s", hcp)
				if len(resp.Data.Result) == 0 && now.Sub(lastProgress) >= 5*time.Minute {
					GinkgoLogr.Info("HCPPostUpgradeNewAlert is not firing yet", "waited", now.Sub(waitStart).Round(time.Second).String())
					lastProgress = now
				}
				g.Expect(resp.Data.Result).NotTo(BeEmpty(), "waiting for HCPPostUpgradeNewAlert to fire for %s", hcp)
				for _, series := range resp.Data.Result {
					g.Expect(series.Metric["version"]).To(HavePrefix(targetMinor+"."), "alert is for the version upgraded to")
					GinkgoLogr.Info("HCPPostUpgradeNewAlert fired", "version", series.Metric["version"], "severity", series.Metric["severity"], "waited", now.Sub(waitStart).Round(time.Second).String())
				}
			}).WithTimeout(firingTimeout).WithPolling(30 * time.Second).Should(Succeed())
		})
})

// deployFiringAlert deploys a rule group to the HCP workspace whose only alert fires after a
// minute and carries the resource ID of the HCP. The alert reaches Kusto through the Event Hub
// action group. The rule group lives in a resource group of its own, which is deleted when the
// test ends.
func deployFiringAlert(ctx context.Context, cred azcore.TokenCredential, location string, servicesWorkspace *azcorearm.ResourceID, alertName, hcpResourceID string) {
	cfg, err := config.GetServiceConfig()
	Expect(err).NotTo(HaveOccurred(), "load regional configuration")
	hcpWorkspaceName, err := config.GetStringByPath(cfg, "monitoring.hcpWorkspaceName")
	Expect(err).NotTo(HaveOccurred(), "read the HCP workspace name")
	regionalResourceGroup := servicesWorkspace.Parent.String()

	factory, err := armresources.NewClientFactory(servicesWorkspace.SubscriptionID, cred, framework.StandaloneARMClientOptions())
	Expect(err).NotTo(HaveOccurred(), "create regional ARM client")
	resourceGroups := factory.NewResourceGroupsClient()
	name := "upgrade-alert-rules-" + rand.String(8)
	DeferCleanup(func(cleanup context.Context) {
		deletion, err := resourceGroups.BeginDelete(cleanup, name, nil)
		Expect(err).NotTo(HaveOccurred(), "delete rules resource group %s", name)
		_, err = deletion.PollUntilDone(cleanup, nil)
		Expect(err).NotTo(HaveOccurred(), "wait for deletion of %s", name)
	}, NodeTimeout(20*time.Minute))
	resourceGroup, err := framework.CreateResourceGroup(ctx, resourceGroups, name, location, framework.StandardResourceGroupExpiration, 5*time.Minute)
	Expect(err).NotTo(HaveOccurred(), "create rules resource group %s", name)

	deployment, err := factory.NewClient().BeginCreateOrUpdateByID(ctx, *resourceGroup.ID+"/providers/Microsoft.AlertsManagement/prometheusRuleGroups/alerts", "2023-03-01", armresources.GenericResource{
		Location: to.Ptr(location),
		Properties: map[string]any{
			"interval": "PT1M",
			"scopes":   []string{regionalResourceGroup + "/providers/Microsoft.Monitor/accounts/" + hcpWorkspaceName},
			"rules": []map[string]any{{
				"alert":      alertName,
				"expression": "vector(1)",
				"for":        "PT1M",
				"severity":   4,
				"enabled":    true,
				"labels":     map[string]string{"resource_id": hcpResourceID},
				"actions":    []map[string]string{{"actionGroupId": regionalResourceGroup + "/providers/Microsoft.Insights/actionGroups/alert-eventhub-action-group"}},
			}},
		},
	}, nil)
	Expect(err).NotTo(HaveOccurred(), "deploy the alert rule group")
	_, err = deployment.PollUntilDone(ctx, nil)
	Expect(err).NotTo(HaveOccurred(), "wait for the alert rule group")
	GinkgoLogr.Info("deployed alert rule group", "resourceGroup", name, "alert", alertName, "hcp", hcpResourceID)
}
