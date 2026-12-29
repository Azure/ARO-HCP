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

package ensure

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"

	"github.com/Azure/ARO-HCP/tooling/subscription-management/pkg/access"
	"github.com/Azure/ARO-HCP/tooling/subscription-management/pkg/pim"
)

const (
	sub      = "22222222-2222-2222-2222-222222222222"
	ownerID  = "33333333-3333-3333-3333-333333333333"
	groupID  = "44444444-4444-4444-4444-444444444444"
	ownerDef = "/subscriptions/" + sub + "/providers/Microsoft.Authorization/roleDefinitions/" + access.OwnerRoleID
)

type fakeAccess struct {
	instances map[string][]access.Instance // by principal
	createErr error
	created   int
}

func (f *fakeAccess) ListInstances(_ context.Context, _, principalID string) ([]access.Instance, error) {
	return f.instances[principalID], nil
}
func (f *fakeAccess) ListAssignments(context.Context, string, string) ([]access.Assignment, error) {
	return nil, nil
}
func (f *fakeAccess) CreateAssignment(context.Context, string, string, access.Grant) error {
	f.created++
	return f.createErr
}

// renewedEnd is when the fake's eligibility ends once a request is applied.
var renewedEnd = time.Date(2027, 12, 22, 0, 0, 0, 0, time.UTC)

type fakePIM struct {
	// current is what exists before any request is applied.
	current  *pim.Eligibility
	requests int
}

func (f *fakePIM) GetEligibility(context.Context, string, string, string) (*pim.Eligibility, error) {
	if f.requests > 0 {
		return &pim.Eligibility{ScheduleName: "s", End: &renewedEnd}, nil
	}
	return f.current, nil
}
func (f *fakePIM) CreateRequest(context.Context, string, string, pim.Request) (string, error) {
	f.requests++
	return pim.StatusProvisioned, nil
}

func run(t *testing.T, a *fakeAccess, p *fakePIM, dryRun, renew bool) (string, error) {
	t.Helper()
	o := &Options{
		ValidatedOptions: &ValidatedOptions{
			subscriptions: []Subscription{{ID: sub, Name: "Test Sub"}},
			grants:        []access.Grant{{Label: "Owner:alice", PrincipalID: ownerID, PrincipalType: access.PrincipalUser, RoleID: access.OwnerRoleID}},
			groupID:       groupID,
			duration:      "P365D",
			dryRun:        dryRun,
			renew:         renew,
		},
		newClients: func(string) (access.Client, pim.Client, error) { return a, p, nil },
	}
	var logs strings.Builder
	ctx := logr.NewContext(context.Background(), funcr.New(func(_, args string) { logs.WriteString(args + "\n") }, funcr.Options{}))
	err := o.Run(ctx)
	return logs.String(), err
}

func directOwner() []access.Instance {
	return []access.Instance{{RoleDefinitionID: ownerDef, Scope: "/subscriptions/" + sub, Assigned: true, Permanent: true}}
}

func TestRun(t *testing.T) {
	end := time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)
	eligible := &pim.Eligibility{ScheduleName: "s", End: &end}

	tests := []struct {
		name         string
		access       *fakeAccess
		pim          *fakePIM
		dryRun       bool
		renew        bool
		wantErr      bool
		wantContains []string
		wantCreated  int
		wantRequests int
	}{
		{
			name:         "converged is a no-op",
			access:       &fakeAccess{instances: map[string][]access.Instance{ownerID: directOwner()}},
			pim:          &fakePIM{current: eligible},
			wantContains: []string{`"access"="ok"`, `"eligibility"="already eligible"`, `"eligibleUntil"="2027-01-31"`, `"ok"=1 "failed"=0 "incomplete"=0 "pending"=0`},
		},
		{
			name:         "converged dry run succeeds",
			access:       &fakeAccess{instances: map[string][]access.Instance{ownerID: directOwner()}},
			pim:          &fakePIM{current: eligible},
			dryRun:       true,
			wantContains: []string{`"ok"=1 "failed"=0 "incomplete"=0 "pending"=0 "dryRun"=true`},
		},
		{
			name:         "missing everything is created",
			access:       &fakeAccess{},
			pim:          &fakePIM{},
			wantContains: []string{`"access"="ok"`, `"changes"=["+Owner:alice"]`, `"eligibility"="granted (Assign)"`},
			wantCreated:  1, wantRequests: 1,
		},
		{
			name:         "dry run reports pending changes and fails without changing anything",
			access:       &fakeAccess{},
			pim:          &fakePIM{},
			dryRun:       true,
			wantErr:      true,
			wantContains: []string{`"+Owner:alice(would add)"`, `"eligibility"="would Assign"`, `"ok"=0 "failed"=0 "incomplete"=0 "pending"=1`},
		},
		{
			name:         "dry run with only direct access pending is pending, not ok",
			access:       &fakeAccess{},
			pim:          &fakePIM{current: eligible},
			dryRun:       true,
			wantErr:      true,
			wantContains: []string{`"+Owner:alice(would add)"`, `"eligibility"="already eligible"`, `"ok"=0 "failed"=0 "incomplete"=0 "pending"=1`},
		},
		{
			name:         "activated principal is incomplete; eligibility is left alone",
			access:       &fakeAccess{instances: map[string][]access.Instance{ownerID: {{RoleDefinitionID: ownerDef, Scope: "/subscriptions/" + sub}}}, createErr: access.ErrConflict},
			pim:          &fakePIM{},
			wantErr:      true,
			wantContains: []string{`"access"="incomplete"`, `"blocked"=["Owner:alice(activated)"]`, `"eligibility"="skipped: direct access incomplete"`, `"incomplete"=1`},
			wantCreated:  1,
		},
		{
			name:         "renewal is not attempted while a fallback Owner is only activated",
			access:       &fakeAccess{instances: map[string][]access.Instance{ownerID: {{RoleDefinitionID: ownerDef, Scope: "/subscriptions/" + sub}}, groupID: directOwner()}, createErr: access.ErrConflict},
			pim:          &fakePIM{current: &pim.Eligibility{ScheduleName: "s"}},
			renew:        true,
			wantErr:      true,
			wantContains: []string{`"eligibility"="skipped: direct access incomplete"`},
			wantCreated:  1,
		},
		{
			name:         "direct access failure skips eligibility",
			access:       &fakeAccess{createErr: errors.New("forbidden")},
			pim:          &fakePIM{},
			wantErr:      true,
			wantContains: []string{`"stage"="direct access"`, `"error"="add Owner:alice: forbidden"`},
			wantCreated:  1,
		},
		{
			name:         "renew extends and warns about the group's permanent Owner",
			access:       &fakeAccess{instances: map[string][]access.Instance{ownerID: directOwner(), groupID: directOwner()}},
			pim:          &fakePIM{current: eligible},
			renew:        true,
			wantContains: []string{`"eligibility"="granted (Extend)"`, `"eligibleUntil"="2027-12-22"`, `"note"="group has a permanent Owner, which this renewal removes"`},
			wantRequests: 1,
		},
		{
			name:         "group permanent Owner is reported without renew",
			access:       &fakeAccess{instances: map[string][]access.Instance{ownerID: directOwner(), groupID: directOwner()}},
			pim:          &fakePIM{current: eligible},
			wantContains: []string{`"note"="group still has a permanent Owner"`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := run(t, tt.access, tt.pim, tt.dryRun, tt.renew)
			if (err != nil) != tt.wantErr {
				t.Errorf("err = %v, wantErr %v\n%s", err, tt.wantErr, out)
			}
			for _, want := range tt.wantContains {
				if !strings.Contains(out, want) {
					t.Errorf("output lacks %q:\n%s", want, out)
				}
			}
			if tt.access.created != tt.wantCreated || tt.pim.requests != tt.wantRequests {
				t.Errorf("created %d assignments and %d eligibility requests, want %d and %d", tt.access.created, tt.pim.requests, tt.wantCreated, tt.wantRequests)
			}
		})
	}
}

func TestValidate(t *testing.T) {
	valid := func() *RawOptions {
		o := DefaultOptions()
		o.Subscriptions = "a=A"
		return o
	}
	if _, err := valid().Validate(); err != nil {
		t.Fatalf("defaults with --subscriptions: %v", err)
	}

	tests := map[string]func(*RawOptions){
		"no subscriptions": func(o *RawOptions) { o.Subscriptions = "" },
		"bad owner":        func(o *RawOptions) { o.Owners = []string{"alice"} },
		"owner not a UUID": func(o *RawOptions) { o.Owners = []string{"alice=alice@example.com"} },
		"no direct access": func(o *RawOptions) { o.Owners, o.ReaderGroups = nil, nil },
		"bad group":        func(o *RawOptions) { o.GroupID = "aro-hcp-owners" },
		"bad duration":     func(o *RawOptions) { o.Duration = "365 days" },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			o := valid()
			mutate(o)
			if _, err := o.Validate(); err == nil {
				t.Error("expected error")
			}
		})
	}
}
