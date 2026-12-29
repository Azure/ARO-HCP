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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/util/rand"

	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
	promutil "github.com/Azure/ARO-HCP/test/util/prometheus"
)

const customerAMWSpikeMetric = "aro_hcp_customer_amw_spike"

// Spike after ARO-31123: write one metric into a customer Azure Monitor
// Workspace through a dedicated DCR/DCE and see it with PromQL. This does
// not scrape HCP apiserver/etcd yet.
var _ = Describe("Engineering", func() {
	It("should be able to write a metric into a customer Azure Monitor Workspace and query it",
		labels.RequireNothing,
		labels.Medium,
		labels.Positive,
		labels.IntegrationOnly,
		labels.MIContainers(0),
		func(ctx context.Context) {
			tc := framework.NewTestContext()

			By("creating a resource group in the customer e2e subscription")
			resourceGroup, err := tc.NewResourceGroup(ctx, "customer-amw", tc.Location())
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group for customer AMW")

			subscriptionID, err := tc.SubscriptionID(ctx)
			Expect(err).NotTo(HaveOccurred(), "failed to resolve customer subscription ID")

			cred, err := tc.AzureCredential()
			Expect(err).NotTo(HaveOccurred(), "failed to get Azure credential")

			identity, err := tc.GetCurrentAzureIdentityDetails(ctx)
			Expect(err).NotTo(HaveOccurred(), "failed to resolve querying identity")
			principalType := "ServicePrincipal"
			if identity.PrincipalType == framework.PrincipalTypeDSTSUser {
				principalType = "User"
			}

			workspaceName := fmt.Sprintf("amw%s", rand.String(8))
			workspaceID := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Monitor/accounts/%s", subscriptionID, *resourceGroup.Name, workspaceName)
			By("creating an Azure Monitor Workspace in the customer subscription")
			err = promutil.CreateAzureMonitorWorkspace(ctx, cred, subscriptionID, *resourceGroup.Name, workspaceName, tc.Location())
			Expect(err).NotTo(HaveOccurred(), "failed to create Azure Monitor Workspace %s", workspaceName)

			By("granting Monitoring Data Reader on the customer AMW")
			err = promutil.GrantMonitoringDataReader(ctx, cred, subscriptionID, workspaceID, identity.ObjectID, principalType)
			Expect(err).NotTo(HaveOccurred(), "failed to grant Monitoring Data Reader on %s", workspaceName)

			var endpoint string
			By("waiting for the customer AMW Prometheus query endpoint")
			Eventually(func() error {
				var lookupErr error
				endpoint, lookupErr = promutil.LookupPrometheusEndpoint(ctx, cred, subscriptionID, *resourceGroup.Name, workspaceName)
				return lookupErr
			}).WithTimeout(10*time.Minute).WithPolling(15*time.Second).WithContext(ctx).Should(Succeed(),
				"customer AMW %s never exposed a Prometheus query endpoint", workspaceName)

			dceName := fmt.Sprintf("dce%s", rand.String(8))
			dcrName := fmt.Sprintf("dcr%s", rand.String(8))
			By("creating a dedicated DCE and DCR for Prometheus ingest")
			ingest, err := promutil.CreatePrometheusIngest(ctx, cred, subscriptionID, *resourceGroup.Name, tc.Location(), workspaceID, dceName, dcrName)
			Expect(err).NotTo(HaveOccurred(), "failed to create customer AMW DCE/DCR")

			ingestPrincipalID, err := promutil.IngestPrincipalID(ctx, cred)
			Expect(err).NotTo(HaveOccurred(), "failed to read principal from ingest token")

			By("granting Monitoring Metrics Publisher on the customer DCR")
			err = promutil.GrantMonitoringMetricsPublisher(ctx, cred, subscriptionID, ingest.DCRResourceID, ingestPrincipalID, principalType)
			Expect(err).NotTo(HaveOccurred(), "failed to grant Monitoring Metrics Publisher on %s", dcrName)

			resourceGroupID := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s", subscriptionID, *resourceGroup.Name)
			By("granting Monitoring Metrics Publisher on the customer resource group")
			err = promutil.GrantMonitoringMetricsPublisher(ctx, cred, subscriptionID, resourceGroupID, ingestPrincipalID, principalType)
			Expect(err).NotTo(HaveOccurred(), "failed to grant Monitoring Metrics Publisher on resource group %s", *resourceGroup.Name)

			runID := rand.String(8)
			httpClient := &http.Client{Timeout: 30 * time.Second}
			// Azure Monitor ingest can return 403 for up to 30 minutes after the
			// Monitoring Metrics Publisher assignment. See
			// https://learn.microsoft.com/azure/azure-monitor/metrics/prometheus-remote-write
			By("remote-writing one test metric into the customer AMW")
			Eventually(func() error {
				return promutil.RemoteWriteSample(ctx, httpClient, cred, ingest.RemoteWriteURL, customerAMWSpikeMetric, map[string]string{"run_id": runID}, time.Now(), 1)
			}).WithTimeout(30*time.Minute).WithPolling(15*time.Second).WithContext(ctx).Should(Succeed(),
				"Prometheus remote-write into customer AMW failed")

			query := fmt.Sprintf(`%s{run_id=%q}`, customerAMWSpikeMetric, runID)
			By("querying Prometheus on the customer AMW for the written series")
			var resp *promutil.Response
			Eventually(func() error {
				now := time.Now()
				var queryErr error
				resp, queryErr = promutil.QueryRange(ctx, httpClient, cred, endpoint, query, now.Add(-20*time.Minute), now, "60s")
				if queryErr != nil {
					return queryErr
				}
				if resp == nil || len(resp.Data.Result) == 0 {
					return fmt.Errorf("query %s returned no series yet", query)
				}
				return nil
			}).WithTimeout(15*time.Minute).WithPolling(20*time.Second).WithContext(ctx).Should(Succeed(),
				"customer AMW never showed the written metric")
			Expect(resp).NotTo(BeNil(), "Prometheus query_range returned no response")
			Expect(resp.Status).To(Equal("success"), "expected Prometheus status success from customer AMW")
			Expect(resp.Data.Result).NotTo(BeEmpty(), "expected at least one series for %s", query)
		})
})
