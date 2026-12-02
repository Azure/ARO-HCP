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

package billingcosmosstorage

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
)

// The tests in this file check the HTTP requests that the Cosmos library sends
// for the billing client, by giving the library a transport that records each
// request and returns a prepared response instead of using the network.

// testSubscriptionID is upper case so tests can check that the partition key is lowercased.
const testSubscriptionID = "0F1E2D3C-AAAA-4BBB-8CCC-000000000001"

const (
	testBillingDocsPath    = "/dbs/test/colls/Billing/docs"
	partitionKeyHeader     = "x-ms-documentdb-partitionkey"
	testPartitionKeyHeader = `["0f1e2d3c-aaaa-4bbb-8ccc-000000000001"]`
)

type cosmosRequest struct {
	method string
	path   string
	header http.Header
	body   string
}

type cosmosResponse struct {
	status int
	header http.Header
	body   string
}

type billingTestTransport func(*http.Request) (*http.Response, error)

func (f billingTestTransport) Do(req *http.Request) (*http.Response, error) { return f(req) }

// newTestBillingContainer returns a Billing container client whose requests are
// answered by respond, and the list of requests it has sent.
func newTestBillingContainer(t *testing.T, respond func(cosmosRequest) cosmosResponse) (*azcosmos.ContainerClient, *[]cosmosRequest) {
	t.Helper()
	var requests []cosmosRequest
	credential, err := azcosmos.NewKeyCredential("ZmFrZQ==")
	require.NoError(t, err, "creating the test credential")
	client, err := azcosmos.NewClientWithKey("https://cosmos.test", credential, &azcosmos.ClientOptions{ClientOptions: azcore.ClientOptions{
		Retry: policy.RetryOptions{MaxRetries: -1},
		Transport: billingTestTransport(func(req *http.Request) (*http.Response, error) {
			// The client reads the account properties before its first request.
			response := cosmosResponse{status: http.StatusOK, body: `{"id":"test"}`}
			if req.URL.Path != "" && req.URL.Path != "/" {
				var body []byte
				if req.Body != nil {
					var err error
					if body, err = io.ReadAll(req.Body); err != nil {
						return nil, err
					}
				}
				request := cosmosRequest{method: req.Method, path: req.URL.Path, header: req.Header.Clone(), body: string(body)}
				requests = append(requests, request)
				response = respond(request)
			}
			header := response.header.Clone()
			if header == nil {
				header = http.Header{}
			}
			return &http.Response{StatusCode: response.status, Header: header, Body: io.NopCloser(strings.NewReader(response.body)), Request: req}, nil
		}),
	}})
	require.NoError(t, err, "creating the test Cosmos client")
	database, err := client.NewDatabase("test")
	require.NoError(t, err, "opening the test database")
	container, err := database.NewContainer(billingContainer)
	require.NoError(t, err, "opening the test container")
	return container, &requests
}

func respondWith(status int, body string) func(cosmosRequest) cosmosResponse {
	return func(cosmosRequest) cosmosResponse { return cosmosResponse{status: status, body: body} }
}

func TestBillingRecordLocationListerRequests(t *testing.T) {
	t.Run("sends the HCP Billing service's location query for one page", func(t *testing.T) {
		doc := testBillingDocument(t, "uid-1")
		docJSON, err := json.Marshal(doc)
		require.NoError(t, err, "encoding the test document")
		nextPage := http.Header{}
		nextPage.Set("x-ms-continuation", "next-page")
		container, requests := newTestBillingContainer(t, func(cosmosRequest) cosmosResponse {
			return cosmosResponse{status: http.StatusOK, header: nextPage, body: `{"Documents":[` + string(docJSON) + `],"_count":1}`}
		})
		pageSize, thisPage := int32(50), "this-page"

		iter, err := NewBillingRecordLocationLister(container, "EastUS").List(t.Context(), &cosmosstorageutils.DBClientListResourceDocsOptions{
			PageSizeHint:      &pageSize,
			ContinuationToken: &thisPage,
		})
		require.NoError(t, err, "starting the location listing")
		names, records := collectRecords(t, iter)
		require.NoError(t, iter.GetError(), "reading the page")

		require.Len(t, *requests, 1, "List must read one page")
		request := (*requests)[0]
		require.Empty(t, cmp.Diff(http.MethodPost, request.method), "the listing must be sent as a query (POST)")
		require.Empty(t, cmp.Diff(testBillingDocsPath, request.path), "the query must go to the Billing container's documents")
		requireEqualJSON(t, `{"query":"SELECT * FROM c WHERE STRINGEQUALS(c.location, @location, true)","parameters":[{"name":"@location","value":"eastus"}]}`, request.body, "the lister must send the HCP Billing service's location query, with the location lowercased")
		require.Empty(t, request.header.Values(partitionKeyHeader), "a query without a partition key searches every subscription")
		require.Empty(t, cmp.Diff("50", request.header.Get("x-ms-max-item-count")), "the page size hint must be sent as the maximum item count")
		require.Empty(t, cmp.Diff("this-page", request.header.Get("x-ms-continuation")), "the continuation token passed in must be sent")

		require.Empty(t, cmp.Diff("next-page", iter.GetContinuationToken()), "the iterator must return the next page's continuation token")
		require.Empty(t, cmp.Diff([]string{"uid-1"}, names), "the page must list its one record")
		require.Len(t, records, 1, "the page must hold one record")
		requireRecordFor(t, doc, records[0])
		require.Empty(t, iter.Unreadable(), "a readable page must report no unreadable documents")
	})

	t.Run("requires a location", func(t *testing.T) {
		container, requests := newTestBillingContainer(t, respondWith(http.StatusOK, `{"Documents":[]}`))
		_, err := NewBillingRecordLocationLister(container, "").List(t.Context(), nil)
		require.ErrorContains(t, err, "location is required", "listing without a location must be refused")
		require.Empty(t, *requests, "listing without a location must send no request")
	})

	t.Run("reports Cosmos errors", func(t *testing.T) {
		container, _ := newTestBillingContainer(t, respondWith(http.StatusBadRequest, `{"code":"BadRequest"}`))
		iter, err := NewBillingRecordLocationLister(container, "eastus").List(t.Context(), nil)
		require.NoError(t, err, "starting the location listing")
		_, records := collectRecords(t, iter)
		require.Empty(t, records, "a failed page must return no records")
		var responseErr *azcore.ResponseError
		require.ErrorAs(t, iter.GetError(), &responseErr, "the page error must be the Cosmos response error")
		require.Empty(t, cmp.Diff(http.StatusBadRequest, responseErr.StatusCode), "the page error must carry the Cosmos status code")
		require.Empty(t, iter.Unreadable(), "a Cosmos error is not an unreadable document")
	})
}

// unreadablePage returns one page of stored documents in which the documents
// between two readable ones cannot be read, and the names of the readable ones.
func unreadablePage(t *testing.T) (string, []*BillingDocument) {
	t.Helper()
	first, second := testBillingDocument(t, "uid-1"), testBillingDocument(t, "uid-2")
	firstJSON, err := json.Marshal(first)
	require.NoError(t, err, "encoding the first test document")
	secondJSON, err := json.Marshal(second)
	require.NoError(t, err, "encoding the second test document")
	return `{"Documents":[` + string(firstJSON) + `,` +
		// Cannot be decoded: the cluster ID is not a resource ID.
		`{"id":"uid-bad-cluster-id","subscriptionId":"` + testSubscriptionID + `","location":"eastus","resourceId":"not-a-resource-id"},` +
		// Cannot be converted: a record ID needs the subscription.
		`{"id":"uid-no-subscription","location":"eastus","resourceId":"` + testClusterResourceIDString + `"},` +
		// Cannot be decoded, and not even its ID can be read.
		`{"id":7,"subscriptionId":"` + testSubscriptionID + `","location":"eastus"},` +
		string(secondJSON) + `],"_count":5}`, []*BillingDocument{first, second}
}

func TestBillingRecordLocationListerSkipsUnreadableDocuments(t *testing.T) {
	page, readable := unreadablePage(t)
	nextPage := http.Header{}
	nextPage.Set("x-ms-continuation", "next-page")
	container, _ := newTestBillingContainer(t, func(cosmosRequest) cosmosResponse {
		return cosmosResponse{status: http.StatusOK, header: nextPage, body: page}
	})
	pageSize := int32(50)

	iter, err := NewBillingRecordLocationLister(container, "eastus").List(t.Context(), &cosmosstorageutils.DBClientListResourceDocsOptions{PageSizeHint: &pageSize})
	require.NoError(t, err, "starting the location listing")
	names, records := collectRecords(t, iter)

	require.NoError(t, iter.GetError(), "an unreadable document is not an error")
	require.Empty(t, cmp.Diff("next-page", iter.GetContinuationToken()), "the iterator must return the next page's continuation token")
	require.Empty(t, cmp.Diff([]string{"uid-1", "uid-2"}, names), "only the readable documents must be listed, in page order")
	require.Len(t, records, 2, "the page must hold the two readable records")
	requireRecordFor(t, readable[0], records[0])
	requireRecordFor(t, readable[1], records[1])

	unreadable := iter.Unreadable()
	require.Len(t, unreadable, 3, "the three unreadable documents must be reported")
	require.Empty(t, cmp.Diff("uid-bad-cluster-id", unreadable[0].ID), "the first unreadable document must be reported by its ID")
	require.ErrorContains(t, unreadable[0].Err, "invalid resource ID", "an invalid cluster resource ID must be the reason")
	require.Empty(t, cmp.Diff("uid-no-subscription", unreadable[1].ID), "the second unreadable document must be reported by its ID")
	require.ErrorContains(t, unreadable[1].Err, "subscription ID is empty", "a missing subscription must be the reason")
	require.Empty(t, unreadable[2].ID, "a document whose ID cannot be read must be reported without one")
	require.Error(t, unreadable[2].Err, "a document that cannot be decoded must report the decoding error")
}

// The listers that ARO-HCP uses must keep stopping at the first document they
// cannot read and report it as an error.
// ARO-HCP's informer lists billing records with the global lister. Before records,
// it listed every document it could decode, including documents whose record ID
// cannot be built, so one of those must not stop the list now.
func TestBillingRecordGlobalListerSkipsDocumentsWithoutARecordID(t *testing.T) {
	first, second := testBillingDocument(t, "uid-1"), testBillingDocument(t, "uid-2")
	firstJSON, err := json.Marshal(first)
	require.NoError(t, err, "encoding the first test document")
	secondJSON, err := json.Marshal(second)
	require.NoError(t, err, "encoding the second test document")
	page := `{"Documents":[` + string(firstJSON) + `,` +
		`{"id":"uid-no-subscription","location":"eastus","resourceId":"` + testClusterResourceIDString + `"},` +
		`{"id":"uid-empty-subscription","subscriptionId":"","location":"eastus","resourceId":"` + testClusterResourceIDString + `"},` +
		string(secondJSON) + `,` +
		// Cannot be decoded: this still stops the list, as it did before records.
		`{"id":"uid-bad-cluster-id","subscriptionId":"` + testSubscriptionID + `","location":"eastus","resourceId":"not-a-resource-id"},` +
		`{"id":"uid-3","subscriptionId":"` + testSubscriptionID + `","location":"eastus","resourceId":"` + testClusterResourceIDString + `"}],"_count":6}`
	container, _ := newTestBillingContainer(t, respondWith(http.StatusOK, page))
	ctx, logs := contextWithJSONLogs(t)

	iter, err := NewBillingRecordGlobalLister(container).List(ctx, nil)
	names, err := readNames(t, iter, err)

	require.Empty(t, cmp.Diff([]string{"uid-1", "uid-2"}, names), "the global lister must list the readable documents before the undecodable one")
	require.ErrorContains(t, err, "invalid resource ID", "a document that cannot be decoded must still stop the list")
	require.Empty(t, cmp.Diff([]string{"uid-no-subscription", "uid-empty-subscription"}, skippedDocumentIDs(t, *logs)), "the documents without a record ID must be logged as skipped")
}

func TestBillingListersStopAtUnreadableDocuments(t *testing.T) {
	for name, list := range map[string]func(*testing.T, *azcosmos.ContainerClient) ([]string, error){
		"document lister": func(t *testing.T, container *azcosmos.ContainerClient) ([]string, error) {
			iter, err := (&cosmosBillingGlobalLister{containerClient: container}).List(t.Context(), nil)
			return readNames(t, iter, err)
		},
		"record lister": func(t *testing.T, container *azcosmos.ContainerClient) ([]string, error) {
			iter, err := NewCosmosBillingGlobalListers(container).BillingRecords().List(t.Context(), nil)
			return readNames(t, iter, err)
		},
		"subscription record list": func(t *testing.T, container *azcosmos.ContainerClient) ([]string, error) {
			iter, err := NewBillingRecordCRUD(container, testSubscriptionID).List(t.Context())
			return readNames(t, iter, err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			page, _ := unreadablePage(t)
			container, _ := newTestBillingContainer(t, respondWith(http.StatusOK, page))

			names, err := list(t, container)
			require.Empty(t, cmp.Diff([]string{"uid-1"}, names), "the list must stop at the first unreadable document")
			require.ErrorContains(t, err, "invalid resource ID", "the stop must be reported as the decoding error")
		})
	}
}

// readNames reads every item of iter and returns their names and the iterator's error.
func readNames[T any](t *testing.T, iter cosmosstorageutils.DBClientIterator[T], listErr error) ([]string, error) {
	t.Helper()
	require.NoError(t, listErr, "starting the listing")
	var names []string
	for name := range iter.Items(t.Context()) {
		names = append(names, name)
	}
	return names, iter.GetError()
}

// The listers that ARO-HCP uses today must keep sending the same query.
func TestBillingGlobalListersSendUnchangedQuery(t *testing.T) {
	for name, list := range map[string]func(context.Context, *azcosmos.ContainerClient) error{
		"document lister": func(ctx context.Context, container *azcosmos.ContainerClient) error {
			iter, err := (&cosmosBillingGlobalLister{containerClient: container}).List(ctx, nil)
			if err != nil {
				return err
			}
			for range iter.Items(ctx) {
			}
			return iter.GetError()
		},
		"record lister": func(ctx context.Context, container *azcosmos.ContainerClient) error {
			iter, err := NewCosmosBillingGlobalListers(container).BillingRecords().List(ctx, nil)
			if err != nil {
				return err
			}
			for range iter.Items(ctx) {
			}
			return iter.GetError()
		},
	} {
		t.Run(name, func(t *testing.T) {
			container, requests := newTestBillingContainer(t, respondWith(http.StatusOK, `{"Documents":[]}`))
			require.NoError(t, list(t.Context(), container), "listing the container")

			require.Len(t, *requests, 1, "the listing must read one page")
			request := (*requests)[0]
			require.Empty(t, cmp.Diff(http.MethodPost, request.method), "the listing must be sent as a query (POST)")
			require.Empty(t, cmp.Diff(testBillingDocsPath, request.path), "the query must go to the Billing container's documents")
			requireEqualJSON(t, `{"query":"SELECT * FROM c"}`, request.body, "the global listers must keep sending the unfiltered query")
			require.Empty(t, request.header.Values(partitionKeyHeader), "a query without a partition key searches every subscription")
			require.Empty(t, cmp.Diff("-1", request.header.Get("x-ms-max-item-count")), "the global listers must not limit the page size")
		})
	}
}

func TestBillingRecordCRUDPatchBillingTimesRequest(t *testing.T) {
	container, requests := newTestBillingContainer(t, respondWith(http.StatusOK, `{}`))
	var patch BillingRecordPatch
	patch.SetLastBillingTimeOfVMEvent(testVMBilledUntil)
	patch.SetLastBillingTimeOfMngtEvent(testMngtBilledUntil)

	require.NoError(t, NewBillingRecordCRUD(container, testSubscriptionID).Patch(t.Context(), "uid-1", patch), "patching the billing times")

	require.Len(t, *requests, 1, "the patch must be one request")
	request := (*requests)[0]
	require.Empty(t, cmp.Diff(http.MethodPatch, request.method), "the update must be sent as a PATCH")
	require.Empty(t, cmp.Diff(testBillingDocsPath+"/uid-1", request.path), "the patch must address the record's document")
	require.Empty(t, cmp.Diff(testPartitionKeyHeader, request.header.Get(partitionKeyHeader)), "the patch must be sent to the subscription's partition")
	requireEqualJSON(t, billingTimesPatchJSON, request.body, "the patch must set both billing times, with no condition")
}

func TestBillingRecordCRUDDeleteRequest(t *testing.T) {
	t.Run("deletes the named record in the subscription's partition", func(t *testing.T) {
		container, requests := newTestBillingContainer(t, respondWith(http.StatusNoContent, ""))

		require.NoError(t, NewBillingRecordCRUD(container, testSubscriptionID).Delete(t.Context(), "uid-1"), "deleting the record")

		require.Len(t, *requests, 1, "the delete must be one request")
		request := (*requests)[0]
		require.Empty(t, cmp.Diff(http.MethodDelete, request.method), "the delete must be sent as a DELETE")
		require.Empty(t, cmp.Diff(testBillingDocsPath+"/uid-1", request.path), "the delete must address the record's document")
		require.Empty(t, cmp.Diff(testPartitionKeyHeader, request.header.Get(partitionKeyHeader)), "the delete must be sent to the subscription's partition")
		require.Empty(t, request.body, "a delete request must have no body")
	})

	t.Run("a missing record is a not found error", func(t *testing.T) {
		container, _ := newTestBillingContainer(t, respondWith(http.StatusNotFound, `{"code":"NotFound"}`))
		err := NewBillingRecordCRUD(container, testSubscriptionID).Delete(t.Context(), "uid-1")
		require.True(t, cosmosstorageutils.IsNotFoundError(err), "want not found, got %v", err)
	})
}

// Writes address a record's document by the subscription and name in its
// resource ID, and the resource ID parser trims white space that Cosmos DB keeps
// in the stored keys. So a document whose ID or subscription starts or ends with
// white space must not become a record, or a write for it would change a
// different document.
func TestBillingListersDoNotTrimStoredKeys(t *testing.T) {
	readable := testBillingDocument(t, "uid-1")
	readableJSON, err := json.Marshal(readable)
	require.NoError(t, err, "encoding the readable test document")
	page := `{"Documents":[` +
		`{"id":" uid-1","subscriptionId":"` + testSubscriptionID + `","location":"eastus","resourceId":"` + testClusterResourceIDString + `"},` +
		`{"id":"uid-1","subscriptionId":" ` + testSubscriptionID + `","location":"eastus","resourceId":"` + testClusterResourceIDString + `"},` +
		string(readableJSON) + `],"_count":3}`

	t.Run("the location lister reports them", func(t *testing.T) {
		container, _ := newTestBillingContainer(t, respondWith(http.StatusOK, page))
		pageSize := int32(50)

		iter, err := NewBillingRecordLocationLister(container, "eastus").List(t.Context(), &cosmosstorageutils.DBClientListResourceDocsOptions{PageSizeHint: &pageSize})
		require.NoError(t, err, "starting the location listing")
		names, _ := collectRecords(t, iter)

		require.NoError(t, iter.GetError(), "documents with white space around their keys must not fail the page")
		require.Empty(t, cmp.Diff([]string{"uid-1"}, names), "only the document with exact keys must be listed")
		var unreadable []string
		for _, doc := range iter.Unreadable() {
			require.ErrorContains(t, doc.Err, "white space", "white space around the keys must be the reason")
			unreadable = append(unreadable, doc.ID)
		}
		require.Empty(t, cmp.Diff([]string{" uid-1", "uid-1"}, unreadable), "both documents with white space around their keys must be reported")
	})

	t.Run("the global lister logs and skips them", func(t *testing.T) {
		container, _ := newTestBillingContainer(t, respondWith(http.StatusOK, page))
		ctx, logs := contextWithJSONLogs(t)

		iter, err := NewBillingRecordGlobalLister(container).List(ctx, nil)
		names, err := readNames(t, iter, err)

		require.NoError(t, err, "documents with white space around their keys must not stop the global list")
		require.Empty(t, cmp.Diff([]string{"uid-1"}, names), "only the document with exact keys must be listed")
		require.Empty(t, cmp.Diff([]string{" uid-1", "uid-1"}, skippedDocumentIDs(t, *logs)), "both documents with white space around their keys must be logged as skipped")
	})
}

// Billing's reader before the shared client kept the last string value under
// any "resourceId" key in any letter case, "resourceID" included, as the
// cluster ID, and a later null did not clear it. The shared client never reads
// the cluster ID from "resourceID", and a null under any other spelling clears
// it, so it must refuse such a document instead of returning a record without
// a cluster ID, whose usage would be billed without one.
func TestBillingReadersRefuseResourceIDValuesWithoutClusterID(t *testing.T) {
	stored := func(name, clusterKeys string) string {
		return `{"id":"` + name + `","subscriptionId":"` + testSubscriptionID + `","location":"eastus"` + clusterKeys + `}`
	}
	const refusal = `a "resourceId" key in some letter case has a value, but no cluster resource ID was read from it`
	const onlyRecordID = `,"resourceID":"` + testClusterResourceIDString + `"`
	const clearedClusterID = `,"resourceId":"` + testClusterResourceIDString + `","resourceid":null`
	readable := testBillingDocument(t, "uid-2")
	readableJSON, err := json.Marshal(readable)
	require.NoError(t, err, "encoding the readable test document")

	for name, clusterKeys := range map[string]string{
		"only resourceID":                                onlyRecordID,
		"resourceID and a null resourceId":               `,"resourceId":null,"resourceID":"` + testClusterResourceIDString + `"`,
		"a resourceId value and a later null resourceid": clearedClusterID,
	} {
		t.Run("Get refuses a document with "+name, func(t *testing.T) {
			container, _ := newTestBillingContainer(t, respondWith(http.StatusOK, stored("uid-1", clusterKeys)))
			_, err := NewBillingRecordCRUD(container, testSubscriptionID).Get(t.Context(), "uid-1")
			require.ErrorContains(t, err, refusal, "Get must refuse a document with a value under a resourceId key but no cluster ID")
			require.False(t, cosmosstorageutils.IsNotFoundError(err), "a refused document is not a missing one")
		})
	}

	t.Run("Get reads the cluster ID from resourceId when both keys are set", func(t *testing.T) {
		withRecordID := strings.TrimSuffix(string(readableJSON), "}") + `,"resourceID":"` + testRecordResourceIDString + `"}`
		container, _ := newTestBillingContainer(t, respondWith(http.StatusOK, withRecordID))
		record, err := NewBillingRecordCRUD(container, testSubscriptionID).Get(t.Context(), "uid-2")
		require.NoError(t, err, "Get must read a document that has both keys")
		requireRecordFor(t, readable, record)
	})

	for name, clusterKeys := range map[string]string{
		"neither key":       ``,
		"a null resourceID": `,"resourceID":null`,
		"only null values":  `,"resourceId":null,"resourceid":null,"resourceID":null`,
	} {
		t.Run("Get still reads a document with "+name+" without a cluster ID", func(t *testing.T) {
			container, _ := newTestBillingContainer(t, respondWith(http.StatusOK, stored("uid-1", clusterKeys)))
			record, err := NewBillingRecordCRUD(container, testSubscriptionID).Get(t.Context(), "uid-1")
			require.NoError(t, err, "Get must still read a document with no value under any resourceId key")
			require.NotNil(t, record, "Get must return the record")
			require.Nil(t, record.ClusterResourceID, "the record must have no cluster ID")
		})
	}

	// Get decodes each document into a new variable. For a document with the
	// same "id" and "subscriptionId", decoding into a variable that held
	// another document must give the same cluster ID, or the same refusal.
	for earlierName, earlier := range map[string]string{
		"a document with a cluster ID": "",
		"a refused document":           onlyRecordID,
	} {
		t.Run("decoding into a variable that held "+earlierName+" gives the same result as Get", func(t *testing.T) {
			for _, clusterKeys := range []string{
				onlyRecordID,
				`,"resourceID":"` + testOtherClusterResourceIDString + `","resourceID":null`,
				`,"resourceID":7`,
				`,"resourceId":null,"resourceID":null`,
				clearedClusterID,
				`,"resourceid":"` + testOtherClusterResourceIDString + `"`,
			} {
				document := stored("uid-1", clusterKeys)
				container, _ := newTestBillingContainer(t, respondWith(http.StatusOK, document))
				want, wantErr := NewBillingRecordCRUD(container, testSubscriptionID).Get(t.Context(), "uid-1")

				// testBillingDocument holds a cluster ID.
				reused := testBillingDocument(t, "uid-1")
				if earlier != "" {
					require.NoError(t, json.Unmarshal([]byte(stored("uid-1", earlier)), reused), "decoding the earlier document into the reused variable")
				}
				require.NoError(t, json.Unmarshal([]byte(document), reused), "decoding the document into the reused variable")
				got, gotErr := billingDocumentToRecord(reused)

				require.Empty(t, cmp.Diff(wantErr != nil, gotErr != nil), "whether %s is refused", document)
				if wantErr == nil {
					require.Empty(t, cmp.Diff(want.ClusterResourceID, got.ClusterResourceID, cmp.AllowUnexported(azcorearm.ResourceID{}, azcorearm.ResourceType{})), "the cluster ID read from %s", document)
				}
			}
		})
	}

	page := `{"Documents":[` + stored("uid-1", onlyRecordID) + `,` + string(readableJSON) + `,` + stored("uid-3", clearedClusterID) + `],"_count":3}`

	t.Run("the location lister reports them", func(t *testing.T) {
		container, _ := newTestBillingContainer(t, respondWith(http.StatusOK, page))
		pageSize := int32(50)

		iter, err := NewBillingRecordLocationLister(container, "eastus").List(t.Context(), &cosmosstorageutils.DBClientListResourceDocsOptions{PageSizeHint: &pageSize})
		require.NoError(t, err, "starting the location listing")
		names, records := collectRecords(t, iter)

		require.NoError(t, iter.GetError(), "refused documents must not fail the page")
		require.Empty(t, cmp.Diff([]string{"uid-2"}, names), "only the readable document must be listed")
		requireRecordFor(t, readable, records[0])
		var unreadable []string
		for _, doc := range iter.Unreadable() {
			require.ErrorContains(t, doc.Err, refusal, "the reason must be the missing cluster ID")
			unreadable = append(unreadable, doc.ID)
		}
		require.Empty(t, cmp.Diff([]string{"uid-1", "uid-3"}, unreadable), "both refused documents must be reported")
	})

	t.Run("the global lister logs and skips them", func(t *testing.T) {
		container, _ := newTestBillingContainer(t, respondWith(http.StatusOK, page))
		ctx, logs := contextWithJSONLogs(t)

		iter, err := NewBillingRecordGlobalLister(container).List(ctx, nil)
		names, err := readNames(t, iter, err)

		require.NoError(t, err, "refused documents must not stop the global list")
		require.Empty(t, cmp.Diff([]string{"uid-2"}, names), "only the readable document must be listed")
		require.Empty(t, cmp.Diff([]string{"uid-1", "uid-3"}, skippedDocumentIDs(t, *logs)), "both refused documents must be logged as skipped")
	})
}

// Billing's reader before the shared client kept the cluster ID as text, so it
// took the last value that is not null under any "resourceId" key in any letter
// case. Whenever such a reader finds a cluster ID, Get must find one too or
// refuse the document: it must never return a record without a cluster ID.
func TestBillingRecordCRUDGetNeverDropsAClusterIDSilently(t *testing.T) {
	var keyValues []string
	for _, key := range []string{"resourceId", "resourceID", "resourceid"} {
		for _, value := range []string{`"` + testClusterResourceIDString + `"`, `null`, `""`, `7`} {
			keyValues = append(keyValues, `,"`+key+`":`+value)
		}
	}
	// Every sequence of up to three of those keys and values.
	sequences, longest := []string{""}, []string{""}
	for range 3 {
		var longer []string
		for _, start := range longest {
			for _, keyValue := range keyValues {
				longer = append(longer, start+keyValue)
			}
		}
		sequences, longest = append(sequences, longer...), longer
	}

	var body string
	container, _ := newTestBillingContainer(t, func(cosmosRequest) cosmosResponse {
		return cosmosResponse{status: http.StatusOK, body: body}
	})
	crud := NewBillingRecordCRUD(container, testSubscriptionID)
	var found, refused int
	for _, sequence := range sequences {
		body = `{"id":"uid-1","subscriptionId":"` + testSubscriptionID + `","location":"eastus"` + sequence + `}`
		var text struct {
			ClusterResourceID string `json:"resourceId"`
		}
		if json.Unmarshal([]byte(body), &text) != nil || text.ClusterResourceID == "" {
			continue
		}
		found++
		record, err := crud.Get(t.Context(), "uid-1")
		if err != nil {
			refused++
			continue
		}
		require.NotNil(t, record.ClusterResourceID, "a reader that keeps the cluster ID as text finds one in %s", body)
	}
	require.NotZero(t, found, "the test must include documents in which an old reader finds a cluster ID")
	require.NotZero(t, refused, "the test must include documents that Get refuses")
}
