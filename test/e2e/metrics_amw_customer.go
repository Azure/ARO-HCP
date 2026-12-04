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

// Spike for ARO-26323: prove we can put an Azure Monitor Workspace in the
// customer e2e subscription (Red Hat tenant) and query Prometheus there.
// INT underlay is MSIT, e2e hosted-cluster subs are RH. This test does not
// yet send HCP apiserver/etcd series into that AMW.
var _ = Describe("Engineering", func() {
	It("should be able to create an Azure Monitor Workspace in the customer subscription and query Prometheus",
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

			workspaceName := fmt.Sprintf("amw%s", rand.String(8))
			By("creating an Azure Monitor Workspace in the customer subscription")
			err = promutil.CreateAzureMonitorWorkspace(ctx, cred, subscriptionID, *resourceGroup.Name, workspaceName, tc.Location())
			Expect(err).NotTo(HaveOccurred(), "failed to create Azure Monitor Workspace %s", workspaceName)

			By("granting Monitoring Data Reader on the customer AMW")
			identity, err := tc.GetCurrentAzureIdentityDetails(ctx)
			Expect(err).NotTo(HaveOccurred(), "failed to resolve querying identity")
			principalType := "ServicePrincipal"
			if identity.PrincipalType == framework.PrincipalTypeDSTSUser {
				principalType = "User"
			}
			workspaceID := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Monitor/accounts/%s", subscriptionID, *resourceGroup.Name, workspaceName)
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

			httpClient := &http.Client{Timeout: 30 * time.Second}

			By("querying Prometheus on the customer AMW")
			var resp *promutil.Response
			Eventually(func() error {
				now := time.Now()
				var queryErr error
				resp, queryErr = promutil.QueryRange(ctx, httpClient, cred, endpoint, "apiserver_request_total", now.Add(-5*time.Minute), now, "60s")
				return queryErr
			}).WithTimeout(10*time.Minute).WithPolling(15*time.Second).WithContext(ctx).Should(Succeed(),
				"Prometheus query_range failed against customer AMW")
			Expect(resp).NotTo(BeNil(), "Prometheus query_range returned no response")
			Expect(resp.Status).To(Equal("success"), "expected Prometheus status success from customer AMW")

			// Empty results are expected until HCP control-plane remote-write
			// into this customer AMW exists. Keep this check so a broken query
			// API still fails the test.
			GinkgoWriter.Printf("customer AMW query returned %d series (empty is expected until CP ingest exists)\n", len(resp.Data.Result))
		})
})
