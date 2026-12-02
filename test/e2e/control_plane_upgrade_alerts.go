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
	"path"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/google/uuid"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/alertsmanagement/armalertsmanagement"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/coreapihelpers"
	sdk "github.com/Azure/ARO-HCP/test/sdk/v20240610preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	"github.com/Azure/ARO-HCP/test/util/config"
	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
	promutil "github.com/Azure/ARO-HCP/test/util/prometheus"
)

var _ = Describe("Engineering", func() {
	It("should attribute new workload alerts during and after a control plane upgrade",
		labels.StartPriority(90),
		labels.RequireNothing,
		labels.Medium,
		labels.Positive,
		labels.RequiresConfig,
		labels.DevelopmentOnly,
		labels.MIContainers(1),
		func(ctx context.Context) {
			const (
				baseline           = "KubePodNotReady"
				during             = "KubeDeploymentReplicasMismatch"
				post               = "KubeDeploymentRolloutStuck"
				observationTimeout = 30 * time.Minute
			)
			tc := framework.NewTestContext()
			if tc.UsePooledIdentities() {
				Expect(tc.AssignIdentityContainers(ctx, 1, framework.IdentityContainerAssignmentRetryInterval)).To(Succeed(), "assign identities for the upgrade test")
			}
			cfg, err := config.GetServiceConfig()
			Expect(err).NotTo(HaveOccurred(), "load regional configuration")
			setting := func(key string) string {
				value, err := config.GetStringByPath(cfg, key)
				Expect(err).NotTo(HaveOccurred(), "read configuration setting %s", key)
				return value
			}
			cred, err := tc.AzureCredential()
			Expect(err).NotTo(HaveOccurred(), "get test credential")
			servicesID, err := tc.GetServicesAMWResourceID(ctx)
			Expect(err).NotTo(HaveOccurred(), "resolve services workspace")
			svc, err := azcorearm.ParseResourceID(servicesID)
			Expect(err).NotTo(HaveOccurred(), "parse services workspace ID")
			hcpWorkspaceID := svc.Parent.String() + "/providers/Microsoft.Monitor/accounts/" + setting("monitoring.hcpWorkspaceName")
			endpoint, err := promutil.LookupPrometheusEndpoint(ctx, cred, svc.SubscriptionID, svc.ResourceGroupName, svc.Name)
			Expect(err).NotTo(HaveOccurred(), "resolve services Prometheus endpoint")

			By("creating a dedicated HCP at the previous minor version")
			rg, err := tc.NewResourceGroup(ctx, "upgrade-alerts", tc.Location())
			Expect(err).NotTo(HaveOccurred(), "create customer resource group")
			sub, err := tc.SubscriptionID(ctx)
			Expect(err).NotTo(HaveOccurred(), "get customer subscription")
			params := framework.NewDefaultClusterParams20240610()
			params.ClusterName = "upgrade-alert"
			params.ManagedResourceGroupName = framework.SuffixName(*rg.Name, "managed", 64)
			params.ChannelGroup = framework.DefaultOpenshiftChannelGroup()
			const (
				installMinor = "4.21"
				targetMinor  = "4.22"
			)
			install, target := installMinor, targetMinor
			if params.ChannelGroup == "nightly" {
				for _, minor := range []*string{&install, &target} {
					resolved, err := framework.GetLatestNightlyInstallVersion(ctx, params.ChannelGroup, *minor)
					if framework.IsVersionNotFoundError(err) || framework.IsIncompatibleNightlyVersionError(err) {
						Skip(fmt.Sprintf("no usable nightly version for %s: %v", *minor, err))
					}
					Expect(err).NotTo(HaveOccurred(), "resolve nightly version for %s", *minor)
					*minor = resolved
				}
			}
			params.OpenshiftVersionId = install
			params, err = tc.CreateClusterCustomerResources20240610(ctx, rg, params, map[string]interface{}{}, TestArtifactsFS, framework.RBACScopeResourceGroup)
			Expect(err).NotTo(HaveOccurred(), "create customer infrastructure")
			Expect(tc.CreateHCPClusterFromParam20240610(ctx, GinkgoLogr, *rg.Name, params, framework.ClusterCreationTimeout)).To(Succeed(), "create HCP at %s", install)
			hcp, err := coreapihelpers.ToClusterResourceID(sub, *rg.Name, params.ClusterName)
			Expect(err).NotTo(HaveOccurred(), "construct test HCP ID")
			resourceID := strings.ToLower(hcp.String())
			// Backend reports each version of the control plane and its state. A state appears only after the control plane entered it.
			versionInState := func(minor, state string) string {
				var version string
				Eventually(ctx, func(g Gomega) {
					now := time.Now()
					query := fmt.Sprintf("backend_cluster_version_info{resource_id=%q,state=%q} == 1", resourceID, state)
					resp, err := promutil.QueryRange(ctx, http.DefaultClient, cred, endpoint, query, now.Add(-2*time.Minute), now, "60s")
					g.Expect(err).NotTo(HaveOccurred(), "query version state for %s", resourceID)
					for _, series := range resp.Data.Result {
						if strings.HasPrefix(series.Metric["version"], minor+".") {
							version = series.Metric["version"]
						}
					}
					g.Expect(version).NotTo(BeEmpty(), "waiting for %s to be %s", minor, state)
				}).WithTimeout(framework.HCPClusterVersionUpgradeTimeout).WithPolling(30 * time.Second).Should(Succeed())
				return version
			}
			versionInState(installMinor, "completed")

			// Each run needs a rule group literally named kubernetes-apps in the workspace subscription.
			run := strings.ReplaceAll(uuid.NewString(), "-", "")
			fixtureName := "upgrade-alert-rules-" + run
			factory, err := armresources.NewClientFactory(svc.SubscriptionID, cred, nil)
			Expect(err).NotTo(HaveOccurred(), "create regional ARM client")
			groups := factory.NewResourceGroupsClient()
			DeferCleanup(func(cleanup context.Context) {
				op, err := groups.BeginDelete(cleanup, fixtureName, nil)
				Expect(err).NotTo(HaveOccurred(), "delete rules resource group %s", fixtureName)
				_, err = op.PollUntilDone(cleanup, nil)
				Expect(err).NotTo(HaveOccurred(), "wait for deletion of %s", fixtureName)
			}, NodeTimeout(20*time.Minute))
			fixture, err := framework.CreateResourceGroup(ctx, groups, fixtureName, tc.Location(), framework.StandardResourceGroupExpiration, 5*time.Minute)
			Expect(err).NotTo(HaveOccurred(), "create isolated rule group resource group")
			prefix := *fixture.ID + "/providers/Microsoft.AlertsManagement/prometheusRuleGroups/"
			put := func(name string, rules []map[string]any) {
				deadline, cancel := context.WithTimeout(ctx, 5*time.Minute)
				defer cancel()
				op, err := factory.NewClient().BeginCreateOrUpdateByID(deadline, prefix+name, "2023-03-01", armresources.GenericResource{
					Location: to.Ptr(tc.Location()), Properties: map[string]any{"interval": "PT1M", "scopes": []string{hcpWorkspaceID}, "rules": rules},
				}, nil)
				Expect(err).NotTo(HaveOccurred(), "deploy %s", name)
				_, err = op.PollUntilDone(deadline, nil)
				Expect(err).NotTo(HaveOccurred(), "wait for deployment of %s", name)
			}
			names := []string{baseline, during, post}
			marker := "hcp_upgrade_e2e_" + run + "_"
			// Change only the recording rules so that switching phases preserves Azure alert instance IDs.
			activate := func(count int) {
				var rules []map[string]any
				for i, name := range names {
					value := 0
					if i < count {
						value = 1
					}
					rules = append(rules, map[string]any{"record": marker + name, "expression": fmt.Sprintf("vector(%d)", value), "enabled": true})
				}
				put("phases", rules)
			}
			actionGroupID := svc.Parent.String() + "/providers/Microsoft.Insights/actionGroups/alert-eventhub-action-group"
			var rules []map[string]any
			for _, name := range names {
				rules = append(rules, map[string]any{
					"alert":                name,
					"expression":           marker + name + " == 1",
					"enabled":              true,
					"severity":             4,
					"for":                  "PT1M",
					"labels":               map[string]string{"resource_id": hcp.String(), "region": tc.Location(), "upgrade_alert_e2e": run},
					"actions":              []map[string]string{{"actionGroupId": actionGroupID}},
					"resolveConfiguration": map[string]any{"autoResolved": true, "timeToResolve": "PT1M"},
				})
			}
			source, err := armalertsmanagement.NewAlertsClient(hcpWorkspaceID, cred, nil)
			Expect(err).NotTo(HaveOccurred(), "create HCP workspace alerts client")
			observe := func(name string) {
				Eventually(ctx, func(g Gomega) {
					ids, err := firingUpgradeAlertIDs(ctx, source, prefix+"kubernetes-apps", map[string]string{"upgrade_alert_e2e": run, "alertname": name})
					g.Expect(err).NotTo(HaveOccurred(), "read injected alert %s", name)
					g.Expect(ids).To(HaveLen(1), "waiting for a single firing %s instance", name)
				}).WithTimeout(observationTimeout).WithPolling(30 * time.Second).Should(Succeed())
			}
			By("observing the baseline firing alert before requesting the upgrade")
			activate(1)
			put("kubernetes-apps", rules)
			observe(baseline)
			line, tags := framework.ControlPlaneExactVersionPatchTags(target)
			patch := sdk.HcpOpenShiftClusterUpdate{
				Tags: framework.TagsForPatch(params.Tags, tags),
				Properties: &sdk.HcpOpenShiftClusterPropertiesUpdate{Version: &sdk.VersionProfile{
					ID:           to.Ptr(line),
					ChannelGroup: to.Ptr(params.ChannelGroup),
				}},
			}
			patch.Tags[metadataapi.TagClusterMaxUpdateDuration] = to.Ptr((framework.HCPClusterVersionUpgradeTimeout - time.Minute).String())
			upgradeCtx, cancel := context.WithTimeout(ctx, framework.HCPClusterVersionUpgradeTimeout)
			defer cancel()
			upgrade, err := tc.Get20240610ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient().BeginUpdate(upgradeCtx, *rg.Name, params.ClusterName, patch, nil)
			Expect(err).NotTo(HaveOccurred(), "start upgrade to %s", target)
			By("firing a second workload alert once the upgrade is in progress")
			versionInState(targetMinor, "partial")
			activate(2)
			observe(during)
			_, err = upgrade.PollUntilDone(upgradeCtx, nil)
			Expect(err).NotTo(HaveOccurred(), "wait for upgrade API operation")
			version := versionInState(targetMinor, "completed")
			completed := time.Now()

			selector := fmt.Sprintf("backend_cluster_upgrade_new_alert_info{resource_id=%q,version=%q}", resourceID, version)
			checkFindings := func(since time.Time, wantPost bool) {
				Eventually(ctx, func(g Gomega) {
					now := time.Now()
					// timestamp() excludes stale samples scraped before the phase being verified.
					query := fmt.Sprintf("(%s == 1) and (timestamp(%s) >= %d)", selector, selector, since.Unix())
					resp, err := promutil.QueryRange(ctx, http.DefaultClient, cred, endpoint, query, now.Add(-10*time.Minute), now, "60s")
					g.Expect(err).NotTo(HaveOccurred(), "query findings for %s", resourceID)
					found := map[string]bool{}
					for _, series := range resp.Data.Result {
						found[series.Metric["source_alert_name"]] = true
					}
					g.Expect(found).To(HaveKey(during), "expected a finding for the alert activated during the upgrade")
					g.Expect(found[post]).To(Equal(wantPost), "findings for %s", post)
					g.Expect(found).NotTo(HaveKey(baseline), "baseline alert was incorrectly attributed to the upgrade")
				}).WithTimeout(observationTimeout).WithPolling(30 * time.Second).Should(Succeed())
			}
			checkFindings(completed, false)
			services, err := armalertsmanagement.NewAlertsClient(servicesID, cred, nil)
			Expect(err).NotTo(HaveOccurred(), "create services workspace alerts client")
			meta := func(g Gomega) string {
				ids, err := firingUpgradeAlertIDs(ctx, services, svc.Parent.String()+"/providers/Microsoft.AlertsManagement/prometheusRuleGroups/backend-post-upgrade", map[string]string{
					"alertname":   "HCPPostUpgradeWorkloadAlert",
					"resource_id": resourceID,
					"version":     version,
				})
				g.Expect(err).NotTo(HaveOccurred(), "query post-upgrade Azure alerts")
				g.Expect(ids).To(HaveLen(1), "expected one active Azure alert for %s at %s", resourceID, version)
				return ids[0]
			}
			var instance string
			Eventually(ctx, func(g Gomega) { instance = meta(g) }).WithTimeout(observationTimeout).WithPolling(30 * time.Second).Should(Succeed())

			By("firing a third alert after the target version completed")
			activate(3)
			observe(post)
			checkFindings(completed, true)

			By("resolving the source alerts and verifying the findings and incident persist")
			activate(0)
			Eventually(ctx, func(g Gomega) {
				ids, err := firingUpgradeAlertIDs(ctx, source, prefix+"kubernetes-apps", map[string]string{"upgrade_alert_e2e": run})
				g.Expect(err).NotTo(HaveOccurred(), "read injected alerts")
				g.Expect(ids).To(BeEmpty(), "waiting for the injected alerts to resolve")
			}).WithTimeout(observationTimeout).WithPolling(30 * time.Second).Should(Succeed())
			// Backend needs time to read the resolutions from Kusto before the findings can be said to persist.
			checkFindings(time.Now().Add(15*time.Minute), true)
			Eventually(ctx, func(g Gomega) {
				g.Expect(meta(g)).To(Equal(instance), "same Azure alert after the source alerts resolve")
			}).WithTimeout(observationTimeout).WithPolling(30 * time.Second).Should(Succeed())
		})
})

// Alerts Management can return workspace-scoped IDs. The final segment identifies
// the same alert instance in the Common Alert Schema delivered to Kusto.
func firingUpgradeAlertIDs(ctx context.Context, client *armalertsmanagement.AlertsClient, group string, labels map[string]string) ([]string, error) {
	pager := client.NewGetAllPager(&armalertsmanagement.AlertsClientGetAllOptions{
		AlertRule: to.Ptr(group), IncludeContext: to.Ptr(true), MonitorCondition: to.Ptr(armalertsmanagement.MonitorConditionFired), TimeRange: to.Ptr(armalertsmanagement.TimeRangeOneD),
	})
	var ids []string
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, alert := range page.Value {
			if alert == nil || alert.Properties == nil || alert.ID == nil {
				continue
			}
			details, _ := alert.Properties.Context.(map[string]any)
			values, _ := details["labels"].(map[string]any)
			matches := true
			for k, v := range labels {
				actual, ok := values[k].(string)
				if !ok || !strings.EqualFold(actual, v) {
					matches = false
					break
				}
			}
			if matches {
				ids = append(ids, path.Base(*alert.ID))
			}
		}
	}
	return ids, nil
}
