// Copyright 2026 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package pim

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

const (
	testSub   = "11111111-1111-1111-1111-111111111111"
	testScope = "/subscriptions/" + testSub
)

type testCredential struct{}

func (testCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "unit-test", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

type recordedRequest struct {
	method, path string
	body         map[string]any
}

// transport answers every request with the given status and body and records
// what was sent.
type transport struct {
	status   int
	response string
	requests []recordedRequest
}

func (tr *transport) Do(req *http.Request) (*http.Response, error) {
	recorded := recordedRequest{method: req.Method, path: req.URL.Path}
	if req.Body != nil {
		data, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		if len(data) > 0 {
			if err := json.Unmarshal(data, &recorded.body); err != nil {
				return nil, err
			}
		}
	}
	tr.requests = append(tr.requests, recorded)
	return &http.Response{
		StatusCode: tr.status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(tr.response)),
		Request:    req,
	}, nil
}

func newTestClient(t *testing.T, tr *transport) Client {
	t.Helper()
	client, err := NewARMClient(testCredential{}, &azcorearm.ClientOptions{
		DisableRPRegistration: true,
		ClientOptions:         azcore.ClientOptions{Retry: policy.RetryOptions{MaxRetries: -1}, Transport: tr},
	})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestCreateRequestSendsTheEligibilityRequest(t *testing.T) {
	start := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	base := Request{
		PrincipalID: "group-id", RoleID: "role-id", Justification: "because",
		Start: start, Duration: "P365D",
	}
	tests := []struct {
		name       string
		requestFor func(Request) Request
		wantType   string
		wantTarget string
	}{
		{"assign", func(r Request) Request { r.Type = RequestAssign; return r }, "AdminAssign", ""},
		{"extend targets the existing schedule", func(r Request) Request {
			r.Type, r.TargetScheduleID = RequestExtend, "sched-1"
			return r
		}, "AdminExtend", "sched-1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := &transport{status: http.StatusCreated, response: `{"properties":{"status":"Provisioned"}}`}
			status, err := newTestClient(t, tr).CreateRequest(context.Background(), testScope, "request-name", tt.requestFor(base))
			if err != nil {
				t.Fatal(err)
			}
			if status != StatusProvisioned {
				t.Errorf("status = %q, want %q", status, StatusProvisioned)
			}
			if len(tr.requests) != 1 {
				t.Fatalf("requests = %d, want 1", len(tr.requests))
			}
			got := tr.requests[0]
			if want := testScope + "/providers/Microsoft.Authorization/roleEligibilityScheduleRequests/request-name"; got.method != http.MethodPut || got.path != want {
				t.Errorf("request = %s %s, want PUT %s", got.method, got.path, want)
			}
			properties, _ := got.body["properties"].(map[string]any)
			for key, want := range map[string]any{
				"principalId":      "group-id",
				"roleDefinitionId": testScope + "/providers/Microsoft.Authorization/roleDefinitions/role-id",
				"requestType":      tt.wantType,
				"justification":    "because",
			} {
				if properties[key] != want {
					t.Errorf("properties.%s = %v, want %v", key, properties[key], want)
				}
			}
			if target, _ := properties["targetRoleEligibilityScheduleId"].(string); target != tt.wantTarget {
				t.Errorf("targetRoleEligibilityScheduleId = %q, want %q", target, tt.wantTarget)
			}
			schedule, _ := properties["scheduleInfo"].(map[string]any)
			expiration, _ := schedule["expiration"].(map[string]any)
			if expiration["type"] != "AfterDuration" || expiration["duration"] != "P365D" {
				t.Errorf("expiration = %v, want AfterDuration P365D", expiration)
			}
			if got, _ := schedule["startDateTime"].(string); got != start.Format(time.RFC3339) {
				t.Errorf("startDateTime = %q, want %q", got, start.Format(time.RFC3339))
			}
		})
	}
}

func TestCreateRequestReportsTheResponseStatus(t *testing.T) {
	tests := map[string]struct{ response, want string }{
		"provisioned":       {`{"properties":{"status":"Provisioned"}}`, "Provisioned"},
		"pending":           {`{"properties":{"status":"PendingProvisioning"}}`, "PendingProvisioning"},
		"no status in body": {`{"properties":{}}`, ""},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			tr := &transport{status: http.StatusCreated, response: tt.response}
			got, err := newTestClient(t, tr).CreateRequest(context.Background(), testScope, "n", Request{Type: RequestAssign, Duration: "P365D"})
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("status = %q, want %q", got, tt.want)
			}
		})
	}
	t.Run("HTTP error", func(t *testing.T) {
		tr := &transport{status: http.StatusForbidden, response: `{"error":{"code":"AuthorizationFailed","message":"no"}}`}
		if _, err := newTestClient(t, tr).CreateRequest(context.Background(), testScope, "n", Request{Type: RequestAssign, Duration: "P365D"}); err == nil {
			t.Error("want an error")
		}
	})
}

func TestGetEligibilityFiltersSchedules(t *testing.T) {
	list := func(schedules ...string) string { return `{"value":[` + strings.Join(schedules, ",") + `]}` }
	schedule := func(name, status, scope, role, extra string) string {
		return `{"name":"` + name + `","properties":{"status":"` + status + `","scope":"` + scope + `","roleDefinitionId":"` + role + `"` + extra + `}}`
	}
	role := testScope + "/providers/Microsoft.Authorization/roleDefinitions/ROLE-ID"
	past := time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339)
	future := time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)
	tests := []struct {
		name     string
		response string
		want     string // schedule name, empty for none
	}{
		{"matches, whatever the casing of the scope", list(schedule("s1", "Provisioned", strings.ToUpper(testScope), role, "")), "s1"},
		{"scope above the subscription is ignored", list(schedule("s1", "Provisioned", "/providers/Microsoft.Management/managementGroups/mg", role, "")), ""},
		{"scope below the subscription is ignored", list(schedule("s1", "Provisioned", testScope+"/resourceGroups/rg", role, "")), ""},
		{"other role is ignored", list(schedule("s1", "Provisioned", testScope, testScope+"/providers/Microsoft.Authorization/roleDefinitions/other", "")), ""},
		{"not provisioned is ignored", list(schedule("s1", "PendingApproval", testScope, role, "")), ""},
		{"ended is ignored", list(schedule("s1", "Provisioned", testScope, role, `,"endDateTime":"`+past+`"`)), ""},
		{"not started is ignored", list(schedule("s1", "Provisioned", testScope, role, `,"startDateTime":"`+future+`"`)), ""},
		{"first effective one wins", list(
			schedule("old", "Provisioned", testScope, role, `,"endDateTime":"`+past+`"`),
			schedule("s2", "Provisioned", testScope, role, ""),
		), "s2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := &transport{status: http.StatusOK, response: tt.response}
			got, err := newTestClient(t, tr).GetEligibility(context.Background(), testScope, "group-id", "role-id")
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case tt.want == "" && got != nil:
				t.Errorf("got %+v, want none", got)
			case tt.want != "" && (got == nil || got.ScheduleName != tt.want):
				t.Errorf("got %+v, want schedule %q", got, tt.want)
			}
		})
	}
}
