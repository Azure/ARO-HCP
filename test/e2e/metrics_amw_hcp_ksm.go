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

	"github.com/Azure/ARO-HCP/test/util/config"
	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
	promutil "github.com/Azure/ARO-HCP/test/util/prometheus"
)

var _ = Describe("Engineering", func() {
	It("want metrics from HCP to be present in Azure Monitor Workspace", labels.StartPriority(20),
		labels.Medium,
		labels.Positive,
		labels.RequireNothing,
		labels.DevelopmentOnly,
		labels.AroRpApiCompatible,
		labels.RequiresConfig,
		labels.MIContainers(1),
		func(ctx context.Context) {
			const (
				customerClusterName = "ksm-hcp-metrics"
			)
			tc := framework.NewTestContext()
			if tc.UsePooledIdentities() {
				err := tc.AssignIdentityContainers(ctx, 1, framework.IdentityContainerAssignmentRetryInterval)
				Expect(err).NotTo(HaveOccurred(), "failed to assign pooled identity containers")
			}

			serviceConfig, err := config.GetServiceConfig()
			Expect(err).NotTo(HaveOccurred(), "failed to load service config")

			regionRGStr, err := config.GetStringByPath(serviceConfig, "regionRG")
			Expect(err).NotTo(HaveOccurred(), "failed to resolve regionRG")

			hcpWorkspaceNameStr, err := config.GetStringByPath(serviceConfig, "monitoring.hcpWorkspaceName")
			Expect(err).NotTo(HaveOccurred(), "failed to resolve monitoring.hcpWorkspaceName")

			By("creating a resource group")
			resourceGroup, err := tc.NewResourceGroup(ctx, "hcp-metrics", tc.Location())
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group for nodepool osDisk test")

			// creating cluster parameters
			clusterParams := framework.NewDefaultClusterParams20240610()
			clusterParams.ClusterName = customerClusterName
			managedResourceGroupName := framework.SuffixName(*resourceGroup.Name, "-managed", 64)
			clusterParams.ManagedResourceGroupName = managedResourceGroupName

			By("creating customer resources (infrastructure and managed identities) for cluster")
			clusterParams, err = tc.CreateClusterCustomerResources20240610(ctx,
				resourceGroup,
				clusterParams,
				map[string]interface{}{},
				TestArtifactsFS,
				framework.RBACScopeResourceGroup,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create customer resources for cluster %q", customerClusterName)

			By("creating the HCP cluster")
			err = tc.CreateHCPClusterFromParam20240610(ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				clusterParams,
				framework.ClusterCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create HCP cluster %q", customerClusterName)

			// Confusingly.the HCP workspace lives in the svc subscription, not mgmt
			svcSubscriptionNameStr, err := config.GetStringByPath(serviceConfig, "svc.subscription.key")
			Expect(err).NotTo(HaveOccurred(), "failed to resolve svc.subscription.key")

			cred, err := tc.AzureCredential()
			Expect(err).NotTo(HaveOccurred(), "failed to get Azure credential")

			subscriptionsClientFactory, err := tc.GetARMSubscriptionsClientFactory()
			Expect(err).NotTo(HaveOccurred(), "failed to get ARM subscriptions client factory")

			subscriptionID, err := framework.GetSubscriptionID(ctx, subscriptionsClientFactory.NewClient(), svcSubscriptionNameStr)
			Expect(err).NotTo(HaveOccurred(), "failed to look up svc subscription ID for %q", svcSubscriptionNameStr)

			By("Resolving HCP workspace Prometheus endpoint")
			endpoint, err := promutil.LookupPrometheusEndpoint(ctx, cred, subscriptionID, regionRGStr, hcpWorkspaceNameStr)
			Expect(err).NotTo(HaveOccurred(), "failed to look up HCP Prometheus endpoint")

			httpClient := &http.Client{Timeout: 30 * time.Second}
			queryRange := func(ctx context.Context, query string, start, end time.Time) ([]promutil.Result, error) {
				resp, err := promutil.QueryRange(ctx, httpClient, cred, endpoint, query, start, end, "60s")
				if err != nil {
					return nil, err
				}
				return resp.Data.Result, nil
			}

			type metricCheck struct {
				description string
				// evaluate queries the workspace between start and end. It
				// reports whether the check is satisfied and what was observed.
				evaluate func(ctx context.Context, start, end time.Time) (satisfied bool, observed string, err error)
			}

			// The checks accept the series of any HCP in the workspace, not only
			// those of the cluster created by this test. While the parallel
			// suite runs, the HCP workspace of a CI environment can reach its
			// active time series limit, and Azure Monitor then throttles new
			// series and drops their samples, so the series of a cluster that is
			// created late in the suite might never be ingested.
			checks := []metricCheck{
				{
					description: "positive install completion time with the same HostedCluster identity as the deletion gauge",
					evaluate: func(ctx context.Context, start, end time.Time) (bool, string, error) {
						// Match at the same evaluation step after deduplicating
						// replicas. A missing series must never count as zero.
						const query = `(
  max by (name, namespace, _id, resource_id, cluster) (
    hostedClusterAPI_install_completed_time_seconds{name!="",namespace!="",_id!="",resource_id!="",cluster!=""}
  ) > 0
) and max by (name, namespace, _id, resource_id, cluster) (
  hostedClusterAPI_deletion_timestamp_seconds
)`
						series, err := queryRange(ctx, query, start, end)
						if err != nil {
							return false, "", err
						}
						return len(series) > 0, fmt.Sprintf("%d completed HostedClusters matched", len(series)), nil
					},
				},
				{
					description: "ingresscontroller_info from kube-state-metrics",
					evaluate: func(ctx context.Context, start, end time.Time) (bool, string, error) {
						series, err := queryRange(ctx, `ingresscontroller_info{hostedcontrolplane=~".+", container="kube-state-metrics"}`, start, end)
						if err != nil {
							return false, "", err
						}
						return len(series) > 0, fmt.Sprintf("%d series returned", len(series)), nil
					},
				},
				{
					// The IngressController condition series carry the _id and
					// resource_id of the HostedCluster that owns their HCP, the
					// same values as the hostedClusterAPI_* series of the
					// management cluster kube-state-metrics. Each series is
					// compared with the identity of the HostedCluster that owns
					// the control plane namespace in its hostedcontrolplane
					// label, so a series is only verified by the identity of its
					// own cluster, and a series with the identity of another
					// cluster fails the test.
					description: "ingresscontroller_available from kube-state-metrics with the _id and resource_id of its HostedCluster",
					evaluate: func(ctx context.Context, start, end time.Time) (bool, string, error) {
						conditionSeries, err := queryRange(ctx, `ingresscontroller_available{hostedcontrolplane=~".+", container="kube-state-metrics", name="default"}`, start, end)
						if err != nil {
							return false, "", err
						}
						hostedClusterSeries, err := queryRange(ctx, `hostedClusterAPI_deletion_timestamp_seconds{_id!="", resource_id!=""}`, start, end)
						if err != nil {
							return false, "", err
						}
						check := promutil.CheckHCPIdentities(conditionSeries, promutil.HostedClusterIdentities(hostedClusterSeries))
						if len(check.Mismatches) > 0 {
							// More polling cannot fix a series that carries the
							// identity of another cluster.
							const maxReported = 5
							reported := check.Mismatches[:min(len(check.Mismatches), maxReported)]
							StopTrying(fmt.Sprintf("ingresscontroller_available series carry an identity that differs from the identity of their HostedCluster (%d distinct mismatches): %s",
								len(check.Mismatches), strings.Join(reported, "; "))).Now()
						}
						return len(check.Verified) > 0, fmt.Sprintf(
							"%d series returned: %d HCPs verified, %d series without the complete identity labels, %d series whose HostedCluster has no identity series",
							len(conditionSeries), len(check.Verified), check.Incomplete, check.Unknown), nil
					},
				},
			}

			// Track which metrics have been found so we don't re-query them.
			found := make(map[string]bool, len(checks))
			// Log the poll status only when it changes.
			var lastStatus string

			By("Polling Azure Monitor for KSM HCP metrics")
			// Azure Monitor Prometheus ingestion latency for new metric series can exceed 10 minutes.
			Eventually(func(g Gomega) {
				now := time.Now()
				// Ingestion latency (noted above) can exceed 10 minutes, so a
				// generous lookback prevents missing samples that land with an
				// older timestamp once ingestion catches up.
				start := now.Add(-35 * time.Minute)

				var missing []string
				for _, c := range checks {
					if found[c.description] {
						continue
					}

					satisfied, observed, err := c.evaluate(ctx, start, now)
					g.Expect(err).NotTo(HaveOccurred(), "Prometheus query_range failed for %s", c.description)
					if err != nil {
						return
					}
					if satisfied {
						found[c.description] = true
						GinkgoLogr.Info("metric found", "metric", c.description, "observed", observed)
						continue
					}
					missing = append(missing, fmt.Sprintf("%s (%s)", c.description, observed))
				}

				status := strings.Join(missing, "; ")
				if len(missing) > 0 && status != lastStatus {
					GinkgoLogr.Info("poll status",
						"found", len(found),
						"total", len(checks),
						"missingMetrics", status)
				}
				lastStatus = status

				g.Expect(missing).To(BeEmpty(), "expected %s", status)
			}).WithTimeout(25*time.Minute).WithPolling(30*time.Second).WithContext(ctx).Should(Succeed(),
				"not all KSM metrics appeared in Azure Monitor")

			for _, c := range checks {
				GinkgoWriter.Printf("  [OK] %s\n", c.description)
			}
		})
})
