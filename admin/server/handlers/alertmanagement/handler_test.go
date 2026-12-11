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

package alertmanagement

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/fleetcosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	// testAlertRuleNoSeparator / testAlertRuleMultiSeparator cover alert
	// rule names with zero and multiple "/" separators.
	testScope                 = "hcps"
	testAlertRule             = "kubernetes-apps/KubePodNotReady"
	testAlertRuleNoSeparator  = "KubePodNotReady"
	testAlertRuleMultiSegment = "kubernetes-apps/deep/KubePodNotReady"
)

func newTestDB(t *testing.T, withCatalogEntry bool) *fleetcosmosstoragetesting.MockFleetDBClient {
	t.Helper()
	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	var resources []any
	if withCatalogEntry {
		for _, alertRuleName := range []string{testAlertRule, testAlertRuleNoSeparator, testAlertRuleMultiSegment} {
			entry, err := fleetapihelpers.ToAlertRuleCatalogEntry(testScope, alertRuleName)
			require.NoError(t, err)
			resources = append(resources, entry)
		}
	}
	mockDB, err := fleetcosmosstoragetesting.NewMockFleetDBClientWithResources(ctx, resources)
	require.NoError(t, err)
	return mockDB
}

func newPutHandler(t *testing.T, withCatalogEntry bool) (*AlertRulePutHandler, *fleetcosmosstoragetesting.MockFleetDBClient) {
	t.Helper()
	mockDB := newTestDB(t, withCatalogEntry)
	return NewAlertRulePutHandler(mockDB), mockDB
}

func validPutBody() AlertRulePutRequest {
	now := time.Now().UTC()
	return AlertRulePutRequest{
		Suppression: &AlertRulePutRequestSuppression{
			Filters: []string{"cluster-two", "cluster-one", "cluster-one"},
			Jira:    "ARO-1234",
			Reason:  "Noisy customer during known-issue investigation",
			Start:   now.Add(-time.Hour),
			End:     now.Add(24 * time.Hour),
		},
	}
}

func TestAlertRulePutHandler(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		scope             string
		alertRuleName     string
		wantAlertRuleName string
		body              *AlertRulePutRequest
		withCatalogEntry  bool
		expectedCloud     string
		expectedError     string
	}{
		{
			name:             "create for a cataloged alert rule",
			scope:            testScope,
			alertRuleName:    testAlertRule,
			body:             ptrOf(validPutBody()),
			withCatalogEntry: true,
		},
		{
			name:              "mixed case alert rule names resolve to the same document",
			scope:             testScope,
			alertRuleName:     "Kubernetes-Apps/KubePodNotReady",
			wantAlertRuleName: testAlertRule,
			body:              ptrOf(validPutBody()),
			withCatalogEntry:  true,
		},
		{
			name:             "replace an existing suppression",
			scope:            testScope,
			alertRuleName:    testAlertRule,
			body:             ptrOf(validPutBody()),
			withCatalogEntry: true,
		},
		{
			name:             "reject uncataloged alert rules",
			scope:            testScope,
			alertRuleName:    testAlertRule,
			body:             ptrOf(validPutBody()),
			withCatalogEntry: false,
			expectedCloud:    coreapi.CloudErrorCodeInvalidRequestContent,
			expectedError:    "not in the alert rule catalog",
		},
		{
			name:             "create for a cataloged alert rule without a separator",
			scope:            testScope,
			alertRuleName:    testAlertRuleNoSeparator,
			body:             ptrOf(validPutBody()),
			withCatalogEntry: true,
		},
		{
			name:             "create for a cataloged alert rule with multiple separators",
			scope:            testScope,
			alertRuleName:    testAlertRuleMultiSegment,
			body:             ptrOf(validPutBody()),
			withCatalogEntry: true,
		},
		{
			scope:            testScope,
			alertRuleName:    "kubernetes-apps~KubePodNotReady",
			name:             "reject alert rule names containing the document name separator",
			body:             ptrOf(validPutBody()),
			withCatalogEntry: true,
			expectedCloud:    coreapi.CloudErrorCodeInvalidRequestContent,
			expectedError:    "must not contain",
		},
		{
			scope:            "unknown",
			name:             "reject scopes outside the known set",
			alertRuleName:    testAlertRule,
			body:             ptrOf(validPutBody()),
			withCatalogEntry: true,
			expectedCloud:    coreapi.CloudErrorCodeInvalidRequestContent,
			expectedError:    `must one of: "hcps,services"`,
		},
		{
			scope:         testScope,
			alertRuleName: testAlertRule,
			name:          "require jira",
			body: func() *AlertRulePutRequest {
				body := validPutBody()
				body.Suppression.Jira = ""
				return &body
			}(),
			withCatalogEntry: true,
			expectedCloud:    coreapi.CloudErrorCodeInvalidRequestContent,
			expectedError:    "\"jira\" is required",
		},
		{
			scope:         testScope,
			alertRuleName: testAlertRule,
			name:          "require reason",
			body: func() *AlertRulePutRequest {
				body := validPutBody()
				body.Suppression.Reason = ""
				return &body
			}(),
			withCatalogEntry: true,
			expectedCloud:    coreapi.CloudErrorCodeInvalidRequestContent,
			expectedError:    "\"reason\" is required",
		},
		{
			scope:         testScope,
			alertRuleName: testAlertRule,
			name:          "reject expired windows",
			body: func() *AlertRulePutRequest {
				body := validPutBody()
				body.Suppression.Start = time.Now().Add(-48 * time.Hour)
				body.Suppression.End = time.Now().Add(-time.Hour)
				return &body
			}(),
			withCatalogEntry: true,
			expectedCloud:    coreapi.CloudErrorCodeInvalidRequestContent,
			expectedError:    "\"end\" must be in the future",
		},
		{
			scope:         testScope,
			alertRuleName: testAlertRule,
			name:          "reject windows longer than the cap",
			body: func() *AlertRulePutRequest {
				body := validPutBody()
				body.Suppression.End = body.Suppression.Start.Add(90 * 24 * time.Hour)
				return &body
			}(),
			withCatalogEntry: true,
			expectedCloud:    coreapi.CloudErrorCodeInvalidRequestContent,
			expectedError:    "at most",
		},
		{
			scope:         testScope,
			alertRuleName: testAlertRule,
			name:          "reject end before start",
			body: func() *AlertRulePutRequest {
				body := validPutBody()
				body.Suppression.End = body.Suppression.Start.Add(-time.Minute)
				return &body
			}(),
			withCatalogEntry: true,
			expectedCloud:    coreapi.CloudErrorCodeInvalidRequestContent,
			expectedError:    "must be after",
		},
		{
			scope:         testScope,
			alertRuleName: testAlertRule,
			name:          "reject zero-length window",
			body: func() *AlertRulePutRequest {
				body := validPutBody()
				body.Suppression.Start = body.Suppression.End
				return &body
			}(),
			withCatalogEntry: true,
			expectedCloud:    coreapi.CloudErrorCodeInvalidRequestContent,
			expectedError:    "must be after",
		},
		{
			scope:         testScope,
			alertRuleName: testAlertRule,
			name:          "reject empty filters",
			body: func() *AlertRulePutRequest {
				body := validPutBody()
				body.Suppression.Filters = []string{"", "cluster-one"}
				return &body
			}(),
			withCatalogEntry: true,
			expectedCloud:    coreapi.CloudErrorCodeInvalidRequestContent,
			expectedError:    "empty or blank values",
		},
		{
			scope:         testScope,
			alertRuleName: testAlertRule,
			name:          "reject blank filters",
			body: func() *AlertRulePutRequest {
				body := validPutBody()
				body.Suppression.Filters = []string{"   ", "cluster-one"}
				return &body
			}(),
			withCatalogEntry: true,
			expectedCloud:    coreapi.CloudErrorCodeInvalidRequestContent,
			expectedError:    "empty or blank values",
		},
		{
			scope:         testScope,
			alertRuleName: testAlertRule,
			name:          "reject filters short enough to match every instance",
			body: func() *AlertRulePutRequest {
				body := validPutBody()
				body.Suppression.Filters = []string{"a", "cluster-one"}
				return &body
			}(),
			withCatalogEntry: true,
			expectedCloud:    coreapi.CloudErrorCodeInvalidRequestContent,
			expectedError:    "at least 3 characters",
		},
		{
			scope:         testScope,
			alertRuleName: testAlertRule,
			name:          "reject whitespace-padded filters short once trimmed",
			body: func() *AlertRulePutRequest {
				body := validPutBody()
				body.Suppression.Filters = []string{"  b  ", "cluster-one"}
				return &body
			}(),
			withCatalogEntry: true,
			expectedCloud:    coreapi.CloudErrorCodeInvalidRequestContent,
			expectedError:    "at least 3 characters",
		},
		{
			scope:             testScope,
			alertRuleName:     testAlertRule,
			name:              "filters are trimmed before storage",
			wantAlertRuleName: testAlertRule,
			body: func() *AlertRulePutRequest {
				body := validPutBody()
				body.Suppression.Filters = []string{"  cluster-one  ", "cluster-two", "cluster-one"}
				return &body
			}(),
			withCatalogEntry: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			handler, mockDB := newPutHandler(t, tt.withCatalogEntry)
			// Seed an existing suppression for the replace case.
			if tt.name == "replace an existing suppression" {
				seedSuppression(t, mockDB)
			}

			var bodyReader *strings.Reader
			if tt.body != nil {
				encoded, err := json.Marshal(tt.body)
				require.NoError(t, err)
				bodyReader = strings.NewReader(string(encoded))
			}

			path := fmt.Sprintf("/admin/v1/alertrules/%s/%s", tt.scope, tt.alertRuleName)
			req := httptest.NewRequest(http.MethodPut, path, bodyReader)
			req.SetPathValue("scope", tt.scope)
			req.SetPathValue("alertRuleName", tt.alertRuleName)
			req = req.WithContext(utils.ContextWithLogger(t.Context(), testr.New(t)))
			recorder := httptest.NewRecorder()

			handlerErr := handler.ServeHTTP(recorder, req)

			if tt.expectedError != "" {
				require.Error(t, handlerErr)
				var cloudErr *coreapi.CloudError
				require.True(t, errors.As(handlerErr, &cloudErr), "expected CloudError but got %T: %v", handlerErr, handlerErr)
				require.Equal(t, tt.expectedCloud, cloudErr.Code)
				require.Contains(t, cloudErr.Message, tt.expectedError)
				return
			}

			require.NoError(t, handlerErr)
			require.Equal(t, http.StatusOK, recorder.Code)

			var rule AlertRule
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &rule))
			require.Equal(t, testScope, rule.Scope)
			wantAlertRuleName := tt.wantAlertRuleName
			if wantAlertRuleName == "" {
				wantAlertRuleName = tt.alertRuleName
			}
			require.Equal(t, wantAlertRuleName, rule.AlertRuleName)
			require.NotNil(t, rule.Suppression, "the declared suppression rides on the entry")
			require.Equal(t, "ARO-1234", rule.Suppression.Jira)
			// Filters are deduplicated and sorted for stable rendering.
			require.Equal(t, []string{"cluster-one", "cluster-two"}, rule.Suppression.Filters)
		})
	}
}

// TestAlertRuleRouteDispatch pins the routing semantics the alertrules
// routes rely on (the patterns registered in server/admin.go), including
// the MiddlewareLowercase rewrite: the alert rule name is a trailing
// multi-segment wildcard, so names containing "/" match in one PathValue.
func TestAlertRuleRouteDispatch(t *testing.T) {
	t.Parallel()

	const getPattern = "GET /admin/v1/alertrules/{scope}/{alertRuleName...}"
	const suppressPattern = "PUT /admin/v1/alertrules/{scope}/{alertRuleName...}"

	suppressPath := ""
	getPath := ""
	mux := http.NewServeMux()
	mux.Handle(getPattern, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		getPath = r.PathValue("scope") + "|" + r.PathValue("alertRuleName")
	}))
	mux.Handle(suppressPattern, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		suppressPath = r.PathValue("scope") + "|" + r.PathValue("alertRuleName")
	}))

	// The production chain lowercases the path before matching; mirror it.
	lower := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			r.URL.Path = strings.ToLower(r.URL.Path)
			next(w, r)
		}
	}

	serve := func(method, path string) *httptest.ResponseRecorder {
		t.Helper()
		suppressPath, getPath = "", ""
		recorder := httptest.NewRecorder()
		lower(mux.ServeHTTP)(recorder, httptest.NewRequest(method, path, nil))
		return recorder
	}

	// A rule name containing "/" matches the wildcard and arrives (lowercased)
	// in a single PathValue.
	recorder := serve(http.MethodGet, "/admin/v1/alertrules/hcps/Kubernetes-Apps/KubePodNotReady")
	require.Equal(t, http.StatusOK, recorder.Code, "multi-segment rule name must match the wildcard route")
	require.Equal(t, "hcps|kubernetes-apps/kubepodnotready", getPath)

	recorder = serve(http.MethodPut, "/admin/v1/alertrules/hcps/kubernetes-apps/deep/KubePodNotReady")
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, "hcps|kubernetes-apps/deep/kubepodnotready", suppressPath)
}

// testAlertRuleDocumentName is the encoded catalog entry document name of
// testAlertRule.
const testAlertRuleDocumentName = "kubernetes-apps~kubepodnotready"

// seedSuppression declares a suppression on testAlertRule's catalog entry.
func seedSuppression(t *testing.T, mockDB *fleetcosmosstoragetesting.MockFleetDBClient) *fleetapi.AlertRuleCatalogEntry {
	t.Helper()
	ctx := utils.ContextWithLogger(t.Context(), testr.New(t))
	entry, err := mockDB.AlertRuleCatalogEntries(testScope).Get(ctx, testAlertRuleDocumentName)
	require.NoError(t, err)
	updated := entry.DeepCopy()
	updated.Suppression = &fleetapi.AlertSuppressionSpec{
		Jira:   "ARO-0000",
		Reason: "original",
		Start:  metav1.Time{Time: time.Now().UTC()},
		End:    metav1.Time{Time: time.Now().UTC().Add(time.Hour)},
	}
	stored, err := mockDB.AlertRuleCatalogEntries(testScope).Replace(ctx, updated, nil)
	require.NoError(t, err)
	return stored
}

func TestAlertRulePutHandlerBumpsGeneration(t *testing.T) {
	t.Parallel()

	handler, mockDB := newPutHandler(t, true)
	existing := seedSuppression(t, mockDB)

	// Simulate the controller having acted on the current generation and
	// reported a render status.
	updated := existing.DeepCopy()
	updated.Generation = 7
	updated.Status.ObservedGeneration = 7
	updated.Status.Conditions = []metav1.Condition{{
		Type:               fleetapi.ConditionTypeAlertSuppressionRendered,
		Status:             metav1.ConditionTrue,
		Reason:             "Rendered",
		ObservedGeneration: 7,
	}}
	_, err := mockDB.AlertRuleCatalogEntries(testScope).Replace(utils.ContextWithLogger(t.Context(), testr.New(t)), updated, nil)
	require.NoError(t, err)

	body := validPutBody()
	encoded, err := json.Marshal(body)
	require.NoError(t, err)

	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/admin/v1/alertrules/"+testScope+"/"+testAlertRule, strings.NewReader(string(encoded)))
	req.SetPathValue("scope", testScope)
	req.SetPathValue("alertRuleName", testAlertRule)
	req = req.WithContext(utils.ContextWithLogger(t.Context(), testr.New(t)))
	require.NoError(t, handler.ServeHTTP(recorder, req))
	require.Equal(t, http.StatusOK, recorder.Code)

	var response AlertRule
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	require.Equal(t, int64(8), response.Generation)
	require.Len(t, response.Conditions, 1)
	require.Equal(t, int64(7), response.Conditions[0].ObservedGeneration, "the returned condition is for the previous declaration")

	stored, err := mockDB.AlertRuleCatalogEntries(testScope).Get(utils.ContextWithLogger(t.Context(), testr.New(t)), testAlertRuleDocumentName)
	require.NoError(t, err)
	require.Equal(t, int64(8), stored.Generation, "every declaration bumps the generation")
	require.Equal(t, int64(7), stored.Status.ObservedGeneration, "the controller owns the observed generation; it now lags")
	require.Equal(t, "ARO-1234", stored.Suppression.Jira)
	require.Len(t, stored.Status.Conditions, 1, "the previous render status stays visible until the controller acts on the new generation")
}

func TestAlertRuleGetHandler(t *testing.T) {
	t.Parallel()

	t.Run("existing suppression", func(t *testing.T) {
		t.Parallel()
		mockDB := newTestDB(t, true)
		handler := NewAlertRuleGetHandler(mockDB)
		seedSuppression(t, mockDB)

		req := httptest.NewRequest(http.MethodGet, "/admin/v1/alertrules/"+testScope+"/"+testAlertRule, nil)
		req.SetPathValue("scope", testScope)
		req.SetPathValue("alertRuleName", testAlertRule)
		req = req.WithContext(utils.ContextWithLogger(t.Context(), testr.New(t)))
		recorder := httptest.NewRecorder()

		require.NoError(t, handler.ServeHTTP(recorder, req))
		require.Equal(t, http.StatusOK, recorder.Code)

		var rule AlertRule
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &rule))
		require.Equal(t, "ARO-0000", rule.Suppression.Jira)
		require.Nil(t, rule.MissingSince, "a rule present upstream carries no missingSince")
	})

	t.Run("rendered suppression exposes its alert processing rules", func(t *testing.T) {
		t.Parallel()
		mockDB := newTestDB(t, true)
		handler := NewAlertRuleGetHandler(mockDB)
		existing := seedSuppression(t, mockDB)

		// Simulate the controller having rendered the suppression.
		rendered := existing.DeepCopy()
		rendered.Status.RenderedAPRs = []string{"kubepodnotready-ba5dca5f-hcps-0", "kubepodnotready-ba5dca5f-hcps-1"}
		rendered.Status.Conditions = []metav1.Condition{{
			Type:   fleetapi.ConditionTypeAlertSuppressionRendered,
			Status: metav1.ConditionTrue,
			Reason: "Rendered",
		}}
		_, err := mockDB.AlertRuleCatalogEntries(testScope).Replace(utils.ContextWithLogger(t.Context(), testr.New(t)), rendered, nil)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/admin/v1/alertrules/"+testScope+"/"+testAlertRule, nil)
		req.SetPathValue("scope", testScope)
		req.SetPathValue("alertRuleName", testAlertRule)
		req = req.WithContext(utils.ContextWithLogger(t.Context(), testr.New(t)))
		recorder := httptest.NewRecorder()

		require.NoError(t, handler.ServeHTTP(recorder, req))
		require.Equal(t, http.StatusOK, recorder.Code)

		var rule AlertRule
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &rule))
		require.Equal(t, rendered.Status.RenderedAPRs, rule.RenderedAPRs, "the response carries the rendered alert processing rule names")
		require.Len(t, rule.Conditions, 1, "the response carries the render condition")
	})

	t.Run("a missing rule exposes its retirement countdown", func(t *testing.T) {
		t.Parallel()
		mockDB := newTestDB(t, true)
		handler := NewAlertRuleGetHandler(mockDB)
		existing := seedSuppression(t, mockDB)

		// Simulate the controller having observed the rule missing
		// upstream: the response surfaces missingSince so operators can
		// see the retirement coming before suppressing.
		missing := existing.DeepCopy()
		since := metav1.NewTime(time.Now().UTC().Add(-time.Minute))
		missing.Status.MissingSince = &since
		_, err := mockDB.AlertRuleCatalogEntries(testScope).Replace(utils.ContextWithLogger(t.Context(), testr.New(t)), missing, nil)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/admin/v1/alertrules/"+testScope+"/"+testAlertRule, nil)
		req.SetPathValue("scope", testScope)
		req.SetPathValue("alertRuleName", testAlertRule)
		req = req.WithContext(utils.ContextWithLogger(t.Context(), testr.New(t)))
		recorder := httptest.NewRecorder()

		require.NoError(t, handler.ServeHTTP(recorder, req))
		require.Equal(t, http.StatusOK, recorder.Code)

		var rule AlertRule
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &rule))
		require.NotNil(t, rule.MissingSince, "the response carries missingSince")
		require.WithinDuration(t, since.Time, rule.MissingSince.Time, time.Second)
	})

	t.Run("mixed case alert rule names resolve case-insensitively", func(t *testing.T) {
		t.Parallel()
		mockDB := newTestDB(t, true)
		handler := NewAlertRuleGetHandler(mockDB)
		seedSuppression(t, mockDB)

		req := httptest.NewRequest(http.MethodGet, "/admin/v1/alertrules/"+testScope+"/"+"Kubernetes-Apps/KubePodNotReady", nil)
		req.SetPathValue("scope", testScope)
		req.SetPathValue("alertRuleName", "Kubernetes-Apps/KubePodNotReady")
		req = req.WithContext(utils.ContextWithLogger(t.Context(), testr.New(t)))
		recorder := httptest.NewRecorder()

		require.NoError(t, handler.ServeHTTP(recorder, req))
		require.Equal(t, http.StatusOK, recorder.Code)
	})

	t.Run("entry without a suppression returns 200 with a null suppression", func(t *testing.T) {
		t.Parallel()
		handler := NewAlertRuleGetHandler(newTestDB(t, true))

		req := httptest.NewRequest(http.MethodGet, "/admin/v1/alertrules/"+testScope+"/"+testAlertRule, nil)
		req.SetPathValue("scope", testScope)
		req.SetPathValue("alertRuleName", testAlertRule)
		req = req.WithContext(utils.ContextWithLogger(t.Context(), testr.New(t)))
		recorder := httptest.NewRecorder()

		require.NoError(t, handler.ServeHTTP(recorder, req))
		require.Equal(t, http.StatusOK, recorder.Code)

		var rule AlertRule
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &rule))
		require.Nil(t, rule.Suppression, "a cataloged but unsuppressed rule is readable")
	})

	t.Run("uncataloged alert rule returns 404", func(t *testing.T) {
		t.Parallel()
		handler := NewAlertRuleGetHandler(newTestDB(t, false))

		req := httptest.NewRequest(http.MethodGet, "/admin/v1/alertrules/"+testScope+"/"+testAlertRule, nil)
		req.SetPathValue("scope", testScope)
		req.SetPathValue("alertRuleName", testAlertRule)
		req = req.WithContext(utils.ContextWithLogger(t.Context(), testr.New(t)))
		recorder := httptest.NewRecorder()

		handlerErr := handler.ServeHTTP(recorder, req)
		require.Error(t, handlerErr)
		var cloudErr *coreapi.CloudError
		require.True(t, errors.As(handlerErr, &cloudErr))
		require.Equal(t, http.StatusNotFound, cloudErr.StatusCode)
		require.Contains(t, cloudErr.Message, "not in the alert rule catalog", "the 404 names the missing catalog entry")
	})
}

func TestAlertRuleListHandler(t *testing.T) {
	t.Parallel()

	mockDB := newTestDB(t, true)
	handler := NewAlertRuleListHandler(mockDB)
	seedSuppression(t, mockDB)

	req := httptest.NewRequest(http.MethodGet, "/admin/v1/alertrules/"+testScope, nil)
	req.SetPathValue("scope", testScope)
	req = req.WithContext(utils.ContextWithLogger(t.Context(), testr.New(t)))
	recorder := httptest.NewRecorder()

	require.NoError(t, handler.ServeHTTP(recorder, req))
	require.Equal(t, http.StatusOK, recorder.Code)

	// The list returns the scope's entire catalog, not just suppressed
	// rules; each entry carries its optional suppression.
	var response AlertRuleListResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	require.Len(t, response.Value, 3, "every cataloged alert rule is listed")
	suppressed := 0
	for _, rule := range response.Value {
		if rule.Suppression != nil {
			suppressed++
			require.Equal(t, "ARO-0000", rule.Suppression.Jira)
		}
	}
	require.Equal(t, 1, suppressed, "exactly one rule carries a suppression")
}

func TestAlertRuleListHandlerRejectsUnknownScope(t *testing.T) {
	t.Parallel()

	handler := NewAlertRuleListHandler(newTestDB(t, true))

	req := httptest.NewRequest(http.MethodGet, "/admin/v1/alertrules/unknown", nil)
	req.SetPathValue("scope", "unknown")
	req = req.WithContext(utils.ContextWithLogger(t.Context(), testr.New(t)))
	recorder := httptest.NewRecorder()

	handlerErr := handler.ServeHTTP(recorder, req)
	require.Error(t, handlerErr)
	var cloudErr *coreapi.CloudError
	require.True(t, errors.As(handlerErr, &cloudErr), "expected CloudError but got %T: %v", handlerErr, handlerErr)
	require.Equal(t, coreapi.CloudErrorCodeInvalidRequestContent, cloudErr.Code)
	require.Contains(t, cloudErr.Message, "must one of")
}

func TestValidatePutRequestTimeBoundaries(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	// A window ending exactly now is already expired.
	body := validPutBody()
	body.Suppression.Start = now.Add(-time.Hour)
	body.Suppression.End = now
	err := validatePutRequest(*body.Suppression, now)
	require.ErrorContains(t, err, "future")

	// The maximum window is accepted; one second more is rejected.
	body.Suppression.End = body.Suppression.Start.Add(maxSuppressionWindow)
	require.NoError(t, validatePutRequest(*body.Suppression, now))
	body.Suppression.End = body.Suppression.Start.Add(maxSuppressionWindow + time.Second)
	require.ErrorContains(t, validatePutRequest(*body.Suppression, now), "at most")

	// The maximum lead time is accepted; one second more is rejected.
	body.Suppression.Start = now.Add(maxSuppressionLeadTime)
	body.Suppression.End = body.Suppression.Start.Add(time.Hour)
	require.NoError(t, validatePutRequest(*body.Suppression, now))
	body.Suppression.Start = now.Add(maxSuppressionLeadTime + time.Second)
	body.Suppression.End = body.Suppression.Start.Add(time.Hour)
	require.ErrorContains(t, validatePutRequest(*body.Suppression, now), "\"start\" must be at most")
}

func ptrOf[T any](v T) *T {
	return &v
}

func TestAlertRulePutHandlerNullSuppressionClears(t *testing.T) {
	t.Parallel()

	mockDB := newTestDB(t, true)
	handler := NewAlertRulePutHandler(mockDB)
	existing := seedSuppression(t, mockDB)

	// Simulate the controller having reported a render status.
	updated := existing.DeepCopy()
	updated.Status.Conditions = []metav1.Condition{{
		Type:   fleetapi.ConditionTypeAlertSuppressionRendered,
		Status: metav1.ConditionTrue,
		Reason: "Rendered",
	}}
	_, err := mockDB.AlertRuleCatalogEntries(testScope).Replace(utils.ContextWithLogger(t.Context(), testr.New(t)), updated, nil)
	require.NoError(t, err)

	encoded, err := json.Marshal(AlertRulePutRequest{Suppression: nil})
	require.NoError(t, err)

	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/admin/v1/alertrules/"+testScope+"/"+testAlertRule, strings.NewReader(string(encoded)))
	req.SetPathValue("scope", testScope)
	req.SetPathValue("alertRuleName", testAlertRule)
	req = req.WithContext(utils.ContextWithLogger(t.Context(), testr.New(t)))
	require.NoError(t, handler.ServeHTTP(recorder, req))
	require.Equal(t, http.StatusOK, recorder.Code)

	// The response reports the entry with a null suppression.
	var rule AlertRule
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &rule))
	require.Nil(t, rule.Suppression, "the cleared entry carries no suppression")

	// The stored entry survives with no suppression; the generation bump is
	// the controller's signal to remove the rendered rules.
	stored, err := mockDB.AlertRuleCatalogEntries(testScope).Get(utils.ContextWithLogger(t.Context(), testr.New(t)), testAlertRuleDocumentName)
	require.NoError(t, err, "the catalog entry survives; the controller owns it")
	require.Nil(t, stored.Suppression, "the suppression is cleared")
	require.Equal(t, existing.Generation+1, stored.Generation, "clearing bumps the generation")

	// Clearing an already-clear entry is an idempotent no-op.
	second := httptest.NewRequest(http.MethodPut, "/admin/v1/alertrules/"+testScope+"/"+testAlertRule, strings.NewReader(string(encoded)))
	second.SetPathValue("scope", testScope)
	second.SetPathValue("alertRuleName", testAlertRule)
	second = second.WithContext(utils.ContextWithLogger(t.Context(), testr.New(t)))
	require.NoError(t, handler.ServeHTTP(httptest.NewRecorder(), second))
}
