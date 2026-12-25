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
package access

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

type testCredential struct{}

func (testCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "unit-test", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

type recordedRequest struct {
	method, path, query string
	body                map[string]any
}

// transport answers every request with the given status and body and records
// what was sent.
type transport struct {
	status   int
	response string
	requests []recordedRequest
}

func (tr *transport) Do(req *http.Request) (*http.Response, error) {
	recorded := recordedRequest{method: req.Method, path: req.URL.Path, query: req.URL.RawQuery}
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
	client, err := NewARMClient(testSub, testCredential{}, &azcorearm.ClientOptions{
		DisableRPRegistration: true,
		ClientOptions:         azcore.ClientOptions{Retry: policy.RetryOptions{MaxRetries: -1}, Transport: tr},
	})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestCreateAssignmentRequest(t *testing.T) {
	tr := &transport{status: http.StatusCreated, response: "{}"}
	name := AssignmentName(testSub, ownerGrant)
	if err := newTestClient(t, tr).CreateAssignment(context.Background(), testScope, name, ownerGrant); err != nil {
		t.Fatal(err)
	}
	if len(tr.requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(tr.requests))
	}
	got := tr.requests[0]
	if want := testScope + "/providers/Microsoft.Authorization/roleAssignments/" + name; got.method != http.MethodPut || got.path != want {
		t.Errorf("request = %s %s, want PUT %s", got.method, got.path, want)
	}
	properties, _ := got.body["properties"].(map[string]any)
	wantProperties := map[string]any{
		"principalId":      ownerGrant.PrincipalID,
		"principalType":    ownerGrant.PrincipalType,
		"roleDefinitionId": testScope + "/providers/Microsoft.Authorization/roleDefinitions/" + ownerGrant.RoleID,
	}
	for key, want := range wantProperties {
		if properties[key] != want {
			t.Errorf("properties.%s = %v, want %v", key, properties[key], want)
		}
	}
	// Re-PUTting under the conditioned assignment's name without a condition
	// is what removes the condition, so none may be sent.
	if _, ok := properties["condition"]; ok {
		t.Errorf("properties carry a condition: %v", properties)
	}
}

func TestCreateAssignmentConflictsAreTranslated(t *testing.T) {
	tests := map[string]struct {
		status   int
		response string
	}{
		"RoleAssignmentExists": {http.StatusConflict, `{"error":{"code":"RoleAssignmentExists","message":"already exists"}}`},
		"plain 409":            {http.StatusConflict, `{"error":{"code":"Conflict","message":"conflict"}}`},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			tr := &transport{status: tt.status, response: tt.response}
			err := newTestClient(t, tr).CreateAssignment(context.Background(), testScope, "n", ownerGrant)
			if !errors.Is(err, ErrConflict) {
				t.Errorf("err = %v, want ErrConflict", err)
			}
		})
	}
	t.Run("other errors are not conflicts", func(t *testing.T) {
		tr := &transport{status: http.StatusForbidden, response: `{"error":{"code":"AuthorizationFailed","message":"no"}}`}
		err := newTestClient(t, tr).CreateAssignment(context.Background(), testScope, "n", ownerGrant)
		if err == nil || errors.Is(err, ErrConflict) {
			t.Errorf("err = %v, want a non-conflict error", err)
		}
	})
}

func TestListInstancesMapsTheScheduleInstanceFields(t *testing.T) {
	role := testScope + "/providers/Microsoft.Authorization/roleDefinitions/" + OwnerRoleID
	start := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	end := time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)
	instance := func(assignmentType, extra string) string {
		return `{"properties":{"roleDefinitionId":"` + role + `","scope":"` + testScope + `","assignmentType":"` + assignmentType + `"` + extra + `}}`
	}
	tests := []struct {
		name     string
		instance string
		want     Instance
	}{
		{
			"permanent direct assignment",
			instance("Assigned", ""),
			Instance{Assigned: true, Permanent: true},
		},
		{
			"PIM activation is not Assigned",
			instance("Activated", `,"endDateTime":"`+end.Format(time.RFC3339)+`"`),
			Instance{Assigned: false, Permanent: false},
		},
		{
			"time-bound assignment is not permanent",
			instance("Assigned", `,"endDateTime":"`+end.Format(time.RFC3339)+`"`),
			Instance{Assigned: true, Permanent: false},
		},
		{
			"future start is carried",
			instance("Assigned", `,"startDateTime":"`+start.Format(time.RFC3339)+`"`),
			Instance{Assigned: true, Permanent: true, Start: &start},
		},
		{
			"condition is carried",
			instance("Assigned", `,"condition":"(!(ActionMatches...))"`),
			Instance{Assigned: true, Permanent: true, Conditioned: true},
		},
		{
			"empty condition is not a condition",
			instance("Assigned", `,"condition":""`),
			Instance{Assigned: true, Permanent: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := &transport{status: http.StatusOK, response: `{"value":[` + tt.instance + `]}`}
			got, err := newTestClient(t, tr).ListInstances(context.Background(), testScope, ownerGrant.PrincipalID)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 {
				t.Fatalf("got %d instances, want 1", len(got))
			}
			want := tt.want
			want.RoleDefinitionID, want.Scope = role, testScope
			g := got[0]
			if g.RoleDefinitionID != want.RoleDefinitionID || g.Scope != want.Scope || g.Assigned != want.Assigned ||
				g.Permanent != want.Permanent || g.Conditioned != want.Conditioned || (g.Start == nil) != (want.Start == nil) ||
				(g.Start != nil && !g.Start.Equal(*want.Start)) {
				t.Errorf("got %+v, want %+v", g, want)
			}
			if len(tr.requests) != 1 || tr.requests[0].method != http.MethodGet ||
				tr.requests[0].path != testScope+"/providers/Microsoft.Authorization/roleAssignmentScheduleInstances" ||
				!strings.Contains(tr.requests[0].query, ownerGrant.PrincipalID) {
				t.Errorf("requests = %+v, want one GET of the scope's schedule instances filtered by principal", tr.requests)
			}
		})
	}
}

func TestListAssignmentsMapsTheConditionAndName(t *testing.T) {
	role := testScope + "/providers/Microsoft.Authorization/roleDefinitions/" + OwnerRoleID
	tr := &transport{status: http.StatusOK, response: `{"value":[
		{"name":"plain","properties":{"roleDefinitionId":"` + role + `","scope":"` + testScope + `"}},
		{"name":"conditioned","properties":{"roleDefinitionId":"` + role + `","scope":"` + testScope + `","condition":"(!(ActionMatches...))"}}]}`}
	got, err := newTestClient(t, tr).ListAssignments(context.Background(), testScope, ownerGrant.PrincipalID)
	if err != nil {
		t.Fatal(err)
	}
	want := []Assignment{
		{Name: "plain", RoleDefinitionID: role, Scope: testScope},
		{Name: "conditioned", RoleDefinitionID: role, Scope: testScope, Conditioned: true},
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("got %+v, want %+v", got, want)
	}
}
