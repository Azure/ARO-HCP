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
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
)

var _ = Describe("SRE", labels.RequireNothing, labels.DevelopmentOnly, labels.AdminCosmosReadOnly, func() {
	var client *http.Client
	var endpoint string
	var fixture *framework.AdminCosmosFixture

	BeforeEach(func(ctx context.Context) {
		tc := framework.NewTestContext()
		var err error
		client, endpoint, err = tc.NewReadOnlyAdminAPIHTTPClient(ctx)
		Expect(err).NotTo(HaveOccurred(), "configure the read-only admin client")
		endpoint += "/admin/v1/cosmos/query"
		fixture, err = tc.NewAdminCosmosFixture(ctx, func(cleanup framework.CleanupFunc) {
			DeferCleanup(func(ctx context.Context) {
				Expect(cleanup(ctx)).To(Succeed(), "delete the Cosmos scratch container")
			}, NodeTimeout(2*time.Minute))
		})
		Expect(err).NotTo(HaveOccurred(), "seed the Cosmos scratch container")
	})

	queryBody := func(query string) *bytes.Reader {
		body, err := json.Marshal(framework.AdminCosmosQueryRequest{ContainerName: fixture.ContainerName, Query: query})
		Expect(err).NotTo(HaveOccurred(), "encode the Cosmos query")
		return bytes.NewReader(body)
	}

	expectSeedDocument := func(ctx context.Context) {
		GinkgoHelper()
		body := queryBody("SELECT c.id, c.partition, c.value FROM c WHERE c.id = 'seed-a'")
		response, err := framework.DoAdminAPIRequest[framework.AdminCosmosQueryResponse](ctx, client, http.MethodPost, endpoint, http.StatusOK, body)
		Expect(err).NotTo(HaveOccurred(), "read the seeded document through the read-only endpoint")
		Expect(response.Results).To(HaveLen(1), "expected exactly one matching document")
		Expect(string(response.Results[0])).To(MatchJSON(string(fixture.Seeds[0])), "expected the original seeded document")
	}

	It("should be able to execute a read-only Cosmos query", labels.High, labels.Positive, labels.MIContainers(0), func(ctx context.Context) {
		expectSeedDocument(ctx)
	})

	It("should not be able to write or delete documents in Cosmos", labels.Critical, labels.Negative, labels.MIContainers(0), func(ctx context.Context) {
		for _, statement := range []string{
			"UPDATE c SET c.value = 'changed' WHERE c.id = 'seed-a'",
			"DELETE FROM c WHERE c.id = 'seed-a'",
		} {
			By("attempting " + statement)
			rejection, err := framework.DoAdminAPIRequest[coreapi.CloudError](ctx, client, http.MethodPost, endpoint, http.StatusBadRequest, queryBody(statement))
			Expect(err).NotTo(HaveOccurred(), "expected the read-only endpoint to reject %s", statement)
			Expect(rejection.CloudErrorBody).NotTo(BeNil(), "expected a query rejection reason for %s", statement)
			Expect(rejection.Message).To(ContainSubstring("Cosmos rejected the query"), "expected Cosmos to reject %s", statement)
			expectSeedDocument(ctx)
		}
	})
})
