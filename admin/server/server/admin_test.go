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

package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-logr/logr/testr"
	"github.com/microsoft/go-otel-audit/audit/msgs"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/alertprocessingrules/armalertprocessingrules"

	"github.com/Azure/ARO-HCP/admin/server/middleware"
	"github.com/Azure/ARO-HCP/internal/utils"
)

type capturedAudit struct {
	records []msgs.Record
}

func (c *capturedAudit) Send(_ context.Context, msg msgs.Msg) error {
	c.records = append(c.records, msg.Record)
	return nil
}

func TestModeRouteIsolation(t *testing.T) {
	for _, mode := range []Mode{ModeReadOnly, ModeReadWrite} {
		t.Run(string(mode), func(t *testing.T) {
			registry := prometheus.NewRegistry()
			auditClient := &capturedAudit{}
			api := NewAdminAPI(testr.New(t), "westus3", nil, nil,
				nil, nil, nil, nil, nil, nil, auditClient, nil, nil, 0, 0, nil,
				registry, registry, nil, &armalertprocessingrules.Client{}, "", nil, mode, nil)
			request := func(method, path string) *httptest.ResponseRecorder {
				t.Helper()
				req := httptest.NewRequest(method, path, strings.NewReader("{}"))
				req.Header.Set(middleware.ClientPrincipalNameHeader, "query-user@example.com")
				req = req.WithContext(utils.ContextWithLogger(t.Context(), testr.New(t)))
				rec := httptest.NewRecorder()
				api.server.Handler.ServeHTTP(rec, req)
				return rec
			}
			query := request(http.MethodPost, "/admin/v1/cosmos/query")
			if mode == ModeReadWrite {
				require.Equal(t, http.StatusNotFound, query.Code)
				require.Equal(t, "404 page not found\n", query.Body.String())
			} else {
				require.Equal(t, http.StatusBadRequest, query.Code, "query must reach the handler, not a mux 404")
				resource := "/admin/v1/hcp/subscriptions/11111111-1111-4111-8111-111111111111/resourcegroups/test/providers/microsoft.redhatopenshift/hcpopenshiftclusters/test"
				for _, endpoint := range []struct{ method, path string }{
					{http.MethodPost, resource + "/breakglass"},
					{http.MethodGet, resource + "/breakglass/session/kubeconfig"},
					{http.MethodGet, resource + "/cosmosdump"},
					{http.MethodGet, resource + "/billingdump"},
					{http.MethodGet, resource + "/serialconsole"},
					{http.MethodPost, resource + "/desiredcontrolplanesize"},
					{http.MethodPost, resource + "/controlplaneversionpin"},
					{http.MethodGet, resource + "/backupschedules"},
					{http.MethodPatch, resource + "/backupschedules"},
					{http.MethodGet, resource + "/backups"},
					{http.MethodPost, "/admin/v1/versionrollouts/stable/controlplaneversionpin"},
					{http.MethodGet, "/admin/v1/stamps"},
					{http.MethodGet, "/admin/v1/stamps/test"},
					{http.MethodGet, "/admin/v1/stamps/test/managementclusters/test"},
					{http.MethodGet, "/admin/v1/stamps/test/managementclusters/test/scheduling"},
					{http.MethodPut, "/admin/v1/stamps/test/managementclusters/test/schedulingpolicy"},
					{http.MethodPost, "/admin/v1/stamps/test/approval"},
					{http.MethodGet, "/admin/v1/hcpresourcerequirements/test"},
					{http.MethodGet, "/admin/v1/alertprocessingrules"},
					{http.MethodGet, "/admin/v1/alertprocessingrules/test"},
					{http.MethodPut, "/admin/v1/alertprocessingrules/test"},
					{http.MethodDelete, "/admin/v1/alertprocessingrules/test"},
				} {
					rec := request(endpoint.method, endpoint.path)
					require.Equal(t, http.StatusNotFound, rec.Code, "%s %s", endpoint.method, endpoint.path)
					require.Equal(t, "404 page not found\n", rec.Body.String(), "must be an unregistered route, not a domain-level 404")
				}
				require.Equal(t, http.StatusMethodNotAllowed, request(http.MethodGet, "/admin/v1/cosmos/query").Code)
			}
			require.Equal(t, http.StatusOK, request(http.MethodGet, "/healthz/ready").Code)
			require.Equal(t, http.StatusOK, request(http.MethodGet, "/healthz/live").Code)
			for _, path := range []string{"/metrics", "/healthz/ready", "/healthz/live"} {
				rec := httptest.NewRecorder()
				api.metricsServer.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
				require.Equal(t, http.StatusOK, rec.Code, "metrics listener %s", path)
			}
			req := httptest.NewRequest(http.MethodPost, "/admin/v1/cosmos/query", strings.NewReader("{}"))
			req = req.WithContext(utils.ContextWithLogger(t.Context(), testr.New(t)))
			rec := httptest.NewRecorder()
			before := len(auditClient.records)
			api.server.Handler.ServeHTTP(rec, req)
			require.Equal(t, http.StatusUnauthorized, rec.Code, "principal middleware must remain active in both modes")
			require.Len(t, auditClient.records, before+1, "rejected requests must still be audited")
			require.Equal(t, msgs.Read, auditClient.records[before].OperationType, "rejected query requests are read operations")
		})
	}
}
