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

	"github.com/stretchr/testify/require"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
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
	require.NoError(t, err)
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
	require.NoError(t, err)
	database, err := client.NewDatabase("test")
	require.NoError(t, err)
	container, err := database.NewContainer(billingContainer)
	require.NoError(t, err)
	return container, &requests
}

func respondWith(status int, body string) func(cosmosRequest) cosmosResponse {
	return func(cosmosRequest) cosmosResponse { return cosmosResponse{status: status, body: body} }
}

func TestBillingRecordLocationListerRequests(t *testing.T) {
	t.Run("sends the HCP Billing service's location query for one page", func(t *testing.T) {
		doc := testBillingDocument(t, "uid-1")
		docJSON, err := json.Marshal(doc)
		require.NoError(t, err)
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
		require.NoError(t, err)
		names, records := collectRecords(t, iter)
		require.NoError(t, iter.GetError())

		require.Len(t, *requests, 1, "List must read one page")
		request := (*requests)[0]
		require.Equal(t, http.MethodPost, request.method)
		require.Equal(t, testBillingDocsPath, request.path)
		require.JSONEq(t, `{"query":"SELECT * FROM c WHERE STRINGEQUALS(c.location, @location, true)","parameters":[{"name":"@location","value":"eastus"}]}`, request.body)
		require.Empty(t, request.header.Values(partitionKeyHeader), "a query without a partition key searches every subscription")
		require.Equal(t, "50", request.header.Get("x-ms-max-item-count"))
		require.Equal(t, "this-page", request.header.Get("x-ms-continuation"))

		require.Equal(t, "next-page", iter.GetContinuationToken())
		require.Equal(t, []string{"uid-1"}, names)
		require.Len(t, records, 1)
		requireRecordFor(t, doc, records[0])
		require.Empty(t, iter.Unreadable())
	})

	t.Run("requires a location", func(t *testing.T) {
		container, requests := newTestBillingContainer(t, respondWith(http.StatusOK, `{"Documents":[]}`))
		_, err := NewBillingRecordLocationLister(container, "").List(t.Context(), nil)
		require.ErrorContains(t, err, "location is required")
		require.Empty(t, *requests)
	})

	t.Run("reports Cosmos errors", func(t *testing.T) {
		container, _ := newTestBillingContainer(t, respondWith(http.StatusBadRequest, `{"code":"BadRequest"}`))
		iter, err := NewBillingRecordLocationLister(container, "eastus").List(t.Context(), nil)
		require.NoError(t, err)
		_, records := collectRecords(t, iter)
		require.Empty(t, records)
		var responseErr *azcore.ResponseError
		require.ErrorAs(t, iter.GetError(), &responseErr)
		require.Equal(t, http.StatusBadRequest, responseErr.StatusCode)
		require.Empty(t, iter.Unreadable(), "a Cosmos error is not an unreadable document")
	})
}

// unreadablePage returns one page of stored documents in which the documents
// between two readable ones cannot be read, and the names of the readable ones.
func unreadablePage(t *testing.T) (string, []*BillingDocument) {
	t.Helper()
	first, second := testBillingDocument(t, "uid-1"), testBillingDocument(t, "uid-2")
	firstJSON, err := json.Marshal(first)
	require.NoError(t, err)
	secondJSON, err := json.Marshal(second)
	require.NoError(t, err)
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
	require.NoError(t, err)
	names, records := collectRecords(t, iter)

	require.NoError(t, iter.GetError(), "an unreadable document is not an error")
	require.Equal(t, "next-page", iter.GetContinuationToken())
	require.Equal(t, []string{"uid-1", "uid-2"}, names)
	require.Len(t, records, 2)
	requireRecordFor(t, readable[0], records[0])
	requireRecordFor(t, readable[1], records[1])

	unreadable := iter.Unreadable()
	require.Len(t, unreadable, 3)
	require.Equal(t, "uid-bad-cluster-id", unreadable[0].ID)
	require.ErrorContains(t, unreadable[0].Err, "invalid resource ID")
	require.Equal(t, "uid-no-subscription", unreadable[1].ID)
	require.ErrorContains(t, unreadable[1].Err, "subscription ID is empty")
	require.Empty(t, unreadable[2].ID)
	require.Error(t, unreadable[2].Err)
}

// The listers that ARO-HCP uses must keep stopping at the first document they
// cannot read and report it as an error.
// ARO-HCP's informer lists billing records with the global lister. Before records,
// it listed every document it could decode, including documents whose record ID
// cannot be built, so one of those must not stop the list now.
func TestBillingRecordGlobalListerSkipsDocumentsWithoutARecordID(t *testing.T) {
	first, second := testBillingDocument(t, "uid-1"), testBillingDocument(t, "uid-2")
	firstJSON, err := json.Marshal(first)
	require.NoError(t, err)
	secondJSON, err := json.Marshal(second)
	require.NoError(t, err)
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

	require.Equal(t, []string{"uid-1", "uid-2"}, names)
	require.ErrorContains(t, err, "invalid resource ID")
	require.Equal(t, []string{"uid-no-subscription", "uid-empty-subscription"}, skippedDocumentIDs(t, *logs))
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
			require.Equal(t, []string{"uid-1"}, names)
			require.ErrorContains(t, err, "invalid resource ID")
		})
	}
}

// readNames reads every item of iter and returns their names and the iterator's error.
func readNames[T any](t *testing.T, iter cosmosstorageutils.DBClientIterator[T], listErr error) ([]string, error) {
	t.Helper()
	require.NoError(t, listErr)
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
			require.NoError(t, list(t.Context(), container))

			require.Len(t, *requests, 1)
			request := (*requests)[0]
			require.Equal(t, http.MethodPost, request.method)
			require.Equal(t, testBillingDocsPath, request.path)
			require.JSONEq(t, `{"query":"SELECT * FROM c"}`, request.body)
			require.Empty(t, request.header.Values(partitionKeyHeader), "a query without a partition key searches every subscription")
			require.Equal(t, "-1", request.header.Get("x-ms-max-item-count"))
		})
	}
}

func TestBillingRecordCRUDPatchBillingTimesRequest(t *testing.T) {
	container, requests := newTestBillingContainer(t, respondWith(http.StatusOK, `{}`))
	var patch BillingRecordPatch
	patch.SetLastBillingTimeOfVMEvent(testVMBilledUntil)
	patch.SetLastBillingTimeOfMngtEvent(testMngtBilledUntil)

	require.NoError(t, NewBillingRecordCRUD(container, testSubscriptionID).Patch(t.Context(), "uid-1", patch))

	require.Len(t, *requests, 1)
	request := (*requests)[0]
	require.Equal(t, http.MethodPatch, request.method)
	require.Equal(t, testBillingDocsPath+"/uid-1", request.path)
	require.Equal(t, testPartitionKeyHeader, request.header.Get(partitionKeyHeader))
	require.JSONEq(t, billingTimesPatchJSON, request.body)
}

func TestBillingRecordCRUDDeleteRequest(t *testing.T) {
	t.Run("deletes the named record in the subscription's partition", func(t *testing.T) {
		container, requests := newTestBillingContainer(t, respondWith(http.StatusNoContent, ""))

		require.NoError(t, NewBillingRecordCRUD(container, testSubscriptionID).Delete(t.Context(), "uid-1"))

		require.Len(t, *requests, 1)
		request := (*requests)[0]
		require.Equal(t, http.MethodDelete, request.method)
		require.Equal(t, testBillingDocsPath+"/uid-1", request.path)
		require.Equal(t, testPartitionKeyHeader, request.header.Get(partitionKeyHeader))
		require.Empty(t, request.body)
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
	require.NoError(t, err)
	page := `{"Documents":[` +
		`{"id":" uid-1","subscriptionId":"` + testSubscriptionID + `","location":"eastus","resourceId":"` + testClusterResourceIDString + `"},` +
		`{"id":"uid-1","subscriptionId":" ` + testSubscriptionID + `","location":"eastus","resourceId":"` + testClusterResourceIDString + `"},` +
		string(readableJSON) + `],"_count":3}`

	t.Run("the location lister reports them", func(t *testing.T) {
		container, _ := newTestBillingContainer(t, respondWith(http.StatusOK, page))
		pageSize := int32(50)

		iter, err := NewBillingRecordLocationLister(container, "eastus").List(t.Context(), &cosmosstorageutils.DBClientListResourceDocsOptions{PageSizeHint: &pageSize})
		require.NoError(t, err)
		names, _ := collectRecords(t, iter)

		require.NoError(t, iter.GetError())
		require.Equal(t, []string{"uid-1"}, names)
		var unreadable []string
		for _, doc := range iter.Unreadable() {
			require.ErrorContains(t, doc.Err, "white space")
			unreadable = append(unreadable, doc.ID)
		}
		require.Equal(t, []string{" uid-1", "uid-1"}, unreadable)
	})

	t.Run("the global lister logs and skips them", func(t *testing.T) {
		container, _ := newTestBillingContainer(t, respondWith(http.StatusOK, page))
		ctx, logs := contextWithJSONLogs(t)

		iter, err := NewBillingRecordGlobalLister(container).List(ctx, nil)
		names, err := readNames(t, iter, err)

		require.NoError(t, err)
		require.Equal(t, []string{"uid-1"}, names)
		require.Equal(t, []string{" uid-1", "uid-1"}, skippedDocumentIDs(t, *logs))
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
	require.NoError(t, err)

	for name, clusterKeys := range map[string]string{
		"only resourceID":                                onlyRecordID,
		"resourceID and a null resourceId":               `,"resourceId":null,"resourceID":"` + testClusterResourceIDString + `"`,
		"a resourceId value and a later null resourceid": clearedClusterID,
	} {
		t.Run("Get refuses a document with "+name, func(t *testing.T) {
			container, _ := newTestBillingContainer(t, respondWith(http.StatusOK, stored("uid-1", clusterKeys)))
			_, err := NewBillingRecordCRUD(container, testSubscriptionID).Get(t.Context(), "uid-1")
			require.ErrorContains(t, err, refusal)
			require.False(t, cosmosstorageutils.IsNotFoundError(err), "a refused document is not a missing one")
		})
	}

	t.Run("Get reads the cluster ID from resourceId when both keys are set", func(t *testing.T) {
		withRecordID := strings.TrimSuffix(string(readableJSON), "}") + `,"resourceID":"` + testRecordResourceIDString + `"}`
		container, _ := newTestBillingContainer(t, respondWith(http.StatusOK, withRecordID))
		record, err := NewBillingRecordCRUD(container, testSubscriptionID).Get(t.Context(), "uid-2")
		require.NoError(t, err)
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
			require.NoError(t, err)
			require.NotNil(t, record)
			require.Nil(t, record.ClusterResourceID)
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
					require.NoError(t, json.Unmarshal([]byte(stored("uid-1", earlier)), reused))
				}
				require.NoError(t, json.Unmarshal([]byte(document), reused))
				got, gotErr := billingDocumentToRecord(reused)

				require.Equal(t, wantErr != nil, gotErr != nil, "whether %s is refused", document)
				if wantErr == nil {
					require.Equal(t, want.ClusterResourceID, got.ClusterResourceID, "the cluster ID read from %s", document)
				}
			}
		})
	}

	page := `{"Documents":[` + stored("uid-1", onlyRecordID) + `,` + string(readableJSON) + `,` + stored("uid-3", clearedClusterID) + `],"_count":3}`

	t.Run("the location lister reports them", func(t *testing.T) {
		container, _ := newTestBillingContainer(t, respondWith(http.StatusOK, page))
		pageSize := int32(50)

		iter, err := NewBillingRecordLocationLister(container, "eastus").List(t.Context(), &cosmosstorageutils.DBClientListResourceDocsOptions{PageSizeHint: &pageSize})
		require.NoError(t, err)
		names, records := collectRecords(t, iter)

		require.NoError(t, iter.GetError())
		require.Equal(t, []string{"uid-2"}, names)
		requireRecordFor(t, readable, records[0])
		var unreadable []string
		for _, doc := range iter.Unreadable() {
			require.ErrorContains(t, doc.Err, refusal)
			unreadable = append(unreadable, doc.ID)
		}
		require.Equal(t, []string{"uid-1", "uid-3"}, unreadable)
	})

	t.Run("the global lister logs and skips them", func(t *testing.T) {
		container, _ := newTestBillingContainer(t, respondWith(http.StatusOK, page))
		ctx, logs := contextWithJSONLogs(t)

		iter, err := NewBillingRecordGlobalLister(container).List(ctx, nil)
		names, err := readNames(t, iter, err)

		require.NoError(t, err)
		require.Equal(t, []string{"uid-2"}, names)
		require.Equal(t, []string{"uid-1", "uid-3"}, skippedDocumentIDs(t, *logs))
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
	require.NotZero(t, found)
	require.NotZero(t, refused)
}
