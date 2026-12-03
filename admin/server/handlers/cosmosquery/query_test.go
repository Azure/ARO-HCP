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

package cosmosquery

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/go-logr/logr/testr"
	"github.com/microsoft/go-otel-audit/audit/msgs"
	"github.com/stretchr/testify/require"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"

	"github.com/Azure/ARO-HCP/admin/server/middleware"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosclient"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosratelimit"
	"github.com/Azure/ARO-HCP/internal/errorutils"
	"github.com/Azure/ARO-HCP/internal/utils"
)

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) Do(req *http.Request) (*http.Response, error) { return f(req) }

func sdkResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Request: req, Header: http.Header{},
		Body: io.NopCloser(strings.NewReader(body))}
}

func databaseWithTransport(t *testing.T, transport testTransport) *azcosmos.DatabaseClient {
	t.Helper()
	key, err := azcosmos.NewKeyCredential("ZmFrZQ==")
	require.NoError(t, err)
	database, err := cosmosclient.NewCosmosDatabaseClient("https://cosmos.test", "test",
		cosmosclient.Options{KeyCredential: &key, ClientOptions: azcore.ClientOptions{
			Retry: policy.RetryOptions{MaxRetries: -1},
			Transport: testTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "" || req.URL.Path == "/" {
					return sdkResponse(req, http.StatusOK, `{"id":"test"}`), nil
				}
				return transport(req)
			}),
		}}, cosmosratelimit.NewUnlimitedTokenBucket("test-query"))
	require.NoError(t, err)
	return database
}

type capturingAudit struct {
	messages []msgs.Msg
}

func (c *capturingAudit) Send(_ context.Context, msg msgs.Msg) error {
	c.messages = append(c.messages, msg)
	return nil
}

func serveQuery(t *testing.T, ctx context.Context, db *azcosmos.DatabaseClient, body string) (*httptest.ResponseRecorder, msgs.Record) {
	t.Helper()
	client := &capturingAudit{}
	mux := middleware.NewMiddlewareMux(middleware.NewMiddlewareAudit(client).HandleRequest)
	mux.Handle("POST /admin/v1/cosmos/query", errorutils.ReportError(NewQueryHandler(db).ServeHTTP))
	req := httptest.NewRequest(http.MethodPost, "/admin/v1/cosmos/query", strings.NewReader(body))
	req.Header.Set(middleware.ClientPrincipalNameHeader, "query-user@example.com")
	req = req.WithContext(utils.ContextWithLogger(ctx, testr.New(t)))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	require.Len(t, client.messages, 1, "query must send exactly one audit record")
	record := client.messages[0].Record
	require.Equal(t, msgs.Read, record.OperationType)
	require.Equal(t, "query-user@example.com", record.CallerIdentities[msgs.UPN][0].Identity)
	if rec.Code >= http.StatusBadRequest {
		require.Equal(t, msgs.Failure, record.OperationResult)
		require.NotContains(t, record.CustomData, "resultCount", "failed queries must not record a successful count")
	} else {
		require.Equal(t, msgs.Success, record.OperationResult)
	}
	return rec, record
}

func TestBoundedQuery(t *testing.T) {
	for _, tc := range []struct {
		name      string
		body      string
		pages     []string
		count     int
		pageSize  string
		partition string
		query     string
	}{
		{name: "default and raw JSON", body: `{"containerName":"scratch","query":"SELECT * FROM c"}`,
			pages: []string{`{"Documents":[{"id":"one","value":123},7,null]}`}, count: 3, pageSize: "100", query: "SELECT * FROM c"},
		{name: "cap across pages", body: `{"containerName":"scratch","query":"SELECT * FROM c","maxItems":3}`,
			pages: []string{`{"Documents":[{"id":"one"},{"id":"two"}]}`, `{"Documents":[{"id":"three"},{"id":"four"}]}`, `{"Documents":[{"id":"unreached"}]}`},
			count: 3, pageSize: "3", query: "SELECT * FROM c"},
		{name: "partition and SQL keyword in data", body: `{"containerName":"scratch","query":"SELECT * FROM c WHERE c.name = 'DELETE'","partitionKey":"partition-a","maxItems":1}`,
			pages: []string{`{"Documents":[{"id":"one"}]}`}, count: 1, pageSize: "1", partition: `["partition-a"]`, query: "SELECT * FROM c WHERE c.name = 'DELETE'"},
		{name: "empty", body: `{"containerName":"scratch","query":"SELECT * FROM c","maxItems":0}`,
			pages: []string{`{"Documents":[]}`}, pageSize: "100", query: "SELECT * FROM c"},
		{name: "maximum cap and empty string partition", body: `{"containerName":"scratch","query":"SELECT * FROM c","partitionKey":"","maxItems":1000}`,
			pages: []string{`{"Documents":[{"id":"one"}]}`}, count: 1, pageSize: "1000", partition: `[""]`, query: "SELECT * FROM c"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			db := databaseWithTransport(t, func(req *http.Request) (*http.Response, error) {
				require.Equal(t, "/dbs/test/colls/scratch/docs", req.URL.Path)
				require.Equal(t, http.MethodPost, req.Method)
				require.Equal(t, tc.pageSize, req.Header.Get("x-ms-max-item-count"))
				require.Equal(t, tc.partition, req.Header.Get("x-ms-documentdb-partitionkey"))
				if tc.partition == "" {
					require.Equal(t, "true", req.Header.Get("x-ms-documentdb-query-enablecrosspartition"))
				}
				if calls > 0 {
					require.Equal(t, "next", req.Header.Get("x-ms-continuation"))
				}
				var query map[string]any
				require.NoError(t, json.NewDecoder(req.Body).Decode(&query))
				require.Equal(t, tc.query, query["query"])
				require.Less(t, calls, len(tc.pages))
				response := sdkResponse(req, http.StatusOK, tc.pages[calls])
				calls++
				if calls < len(tc.pages) {
					response.Header.Set("x-ms-continuation", "next")
				}
				return response, nil
			})
			rec, record := serveQuery(t, t.Context(), db, tc.body)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var result QueryResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
			require.Equal(t, tc.count, result.Count)
			require.Len(t, result.Results, tc.count)
			require.NotNil(t, result.Results, "empty results must be [] rather than null")
			require.Equal(t, tc.count, record.CustomData["resultCount"])
			require.Equal(t, tc.query, record.CustomData["query"])
			require.Equal(t, "scratch", record.CustomData["container"])
			if tc.name == "cap across pages" {
				require.Equal(t, 2, calls)
				require.JSONEq(t, `{"id":"three"}`, string(result.Results[2]))
			}
		})
	}
}

func TestInvalidQueryRequest(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		code int
	}{
		{"empty", "", http.StatusBadRequest},
		{"null", "null", http.StatusBadRequest},
		{"array", "[]", http.StatusBadRequest},
		{"malformed", "{", http.StatusBadRequest},
		{"missing container", `{"query":"SELECT * FROM c"}`, http.StatusBadRequest},
		{"blank query", `{"containerName":"scratch","query":"  "}`, http.StatusBadRequest},
		{"negative cap", `{"containerName":"scratch","query":"SELECT * FROM c","maxItems":-1}`, http.StatusBadRequest},
		{"oversized cap", `{"containerName":"scratch","query":"SELECT * FROM c","maxItems":1001}`, http.StatusBadRequest},
		{"wrong partition type", `{"containerName":"scratch","query":"SELECT * FROM c","partitionKey":12}`, http.StatusBadRequest},
		{"trailing object", `{"containerName":"scratch","query":"SELECT * FROM c"}{}`, http.StatusBadRequest},
		{"trailing garbage", `{"containerName":"scratch","query":"SELECT * FROM c"}invalid`, http.StatusBadRequest},
		{"oversized body", `{"containerName":"scratch","query":"` + strings.Repeat("x", maxRequestBody) + `"}`, http.StatusRequestEntityTooLarge},
		{"oversized trailing whitespace", `{"containerName":"scratch","query":"SELECT * FROM c"}` + strings.Repeat(" ", maxRequestBody), http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, _ := serveQuery(t, t.Context(), nil, tc.body)
			require.Equal(t, tc.code, rec.Code, rec.Body.String())
		})
	}
}

func TestQueryPagingFailure(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusNotFound, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			calls := 0
			db := databaseWithTransport(t, func(req *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					response := sdkResponse(req, http.StatusOK, `{"Documents":[{"id":"not-a-partial-success"}]}`)
					response.Header.Set("x-ms-continuation", "next")
					return response, nil
				}
				return sdkResponse(req, status, `{"code":"QueryFailed","message":"test failure"}`), nil
			})
			rec, _ := serveQuery(t, t.Context(), db, `{"containerName":"scratch","query":"SELECT * FROM c"}`)
			require.Equal(t, status, rec.Code, rec.Body.String())
			require.NotContains(t, rec.Body.String(), "not-a-partial-success")
		})
	}
}

func TestQueryCancellationAndDeadline(t *testing.T) {
	for _, callerCanceled := range []bool{false, true} {
		t.Run(map[bool]string{true: "caller cancellation", false: "deadline"}[callerCanceled], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				db := databaseWithTransport(t, func(req *http.Request) (*http.Response, error) {
					deadline, ok := req.Context().Deadline()
					require.True(t, ok, "Cosmos requests must have a deadline")
					require.LessOrEqual(t, time.Until(deadline), queryTimeout)
					if callerCanceled {
						cancel()
					}
					<-req.Context().Done()
					return nil, req.Context().Err()
				})
				rec, _ := serveQuery(t, ctx, db, `{"containerName":"scratch","query":"SELECT * FROM c"}`)
				expected := http.StatusGatewayTimeout
				if callerCanceled {
					expected = http.StatusRequestTimeout
				}
				require.Equal(t, expected, rec.Code, rec.Body.String())
			})
		})
	}
}

func TestQueryCompletionLog(t *testing.T) {
	for _, success := range []bool{false, true} {
		t.Run(map[bool]string{true: "success", false: "failure"}[success], func(t *testing.T) {
			var logs []string
			logger := funcr.NewJSON(func(line string) { logs = append(logs, line) }, funcr.Options{})
			ctx := utils.ContextWithLogger(t.Context(), logger)
			ctx = middleware.ContextWithClientPrincipal(ctx, middleware.ClientPrincipalReference{Name: "query-user@example.com"})
			db := databaseWithTransport(t, func(req *http.Request) (*http.Response, error) {
				if success {
					return sdkResponse(req, http.StatusOK, `{"Documents":[{"id":"one","private":"do-not-log-documents"}]}`), nil
				}
				return sdkResponse(req, http.StatusInternalServerError, `{"code":"InternalServerError"}`), nil
			})
			req := httptest.NewRequest(http.MethodPost, "/admin/v1/cosmos/query",
				strings.NewReader(`{"containerName":"scratch","query":"SELECT * FROM c"}`)).WithContext(ctx)
			err := NewQueryHandler(db).ServeHTTP(httptest.NewRecorder(), req)
			if success {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			require.Len(t, logs, 1)
			require.NotContains(t, logs[0], "do-not-log-documents")
			var entry map[string]any
			require.NoError(t, json.Unmarshal([]byte(logs[0]), &entry))
			require.Equal(t, "Cosmos query completed", entry["msg"])
			require.Equal(t, "query-user@example.com", entry["clientPrincipalName"])
			require.Equal(t, "scratch", entry["container"])
			require.Equal(t, "SELECT * FROM c", entry["query"])
			require.Equal(t, success, entry["success"])
			if success {
				require.Equal(t, float64(1), entry["resultCount"])
			} else {
				require.NotContains(t, entry, "resultCount")
			}
		})
	}
}
