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

package access

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

const testSub = "11111111-1111-1111-1111-111111111111"

var testScope = SubscriptionScope(testSub)

func roleDef(roleID string) string {
	return testScope + "/providers/Microsoft.Authorization/roleDefinitions/" + roleID
}

type created struct {
	name  string
	grant Grant
}

type fakeClient struct {
	instances      []Instance
	assignments    []Assignment
	createErr      error
	listErr        error
	createdByName  []created
	instancesCalls int
}

func (f *fakeClient) ListInstances(context.Context, string, string) ([]Instance, error) {
	f.instancesCalls++
	return f.instances, f.listErr
}

func (f *fakeClient) ListAssignments(context.Context, string, string) ([]Assignment, error) {
	return f.assignments, f.listErr
}

func (f *fakeClient) CreateAssignment(_ context.Context, _, name string, grant Grant) error {
	if f.createErr != nil {
		return f.createErr
	}
	f.createdByName = append(f.createdByName, created{name, grant})
	return nil
}

var ownerGrant = Grant{Label: "Owner:alice", PrincipalID: "p-alice", PrincipalType: PrincipalUser, RoleID: OwnerRoleID}

func directOwner() Instance {
	return Instance{RoleDefinitionID: roleDef(OwnerRoleID), Scope: testScope, Assigned: true, Permanent: true}
}

var (
	future = time.Now().Add(24 * time.Hour)
	past   = time.Now().Add(-24 * time.Hour)
)

func TestObserve(t *testing.T) {
	tests := []struct {
		name      string
		instances []Instance
		want      State
	}{
		{"none", nil, StateNone},
		{"direct", []Instance{directOwner()}, StateDirect},
		{"conditioned", []Instance{{RoleDefinitionID: roleDef(OwnerRoleID), Scope: testScope, Assigned: true, Permanent: true, Conditioned: true}}, StateConditioned},
		{"pim activation", []Instance{{RoleDefinitionID: roleDef(OwnerRoleID), Scope: testScope, Assigned: false}}, StateActivated},
		{"time-bound assignment", []Instance{{RoleDefinitionID: roleDef(OwnerRoleID), Scope: testScope, Assigned: true, Permanent: false}}, StateActivated},
		{"other role", []Instance{{RoleDefinitionID: roleDef(ReaderRoleID), Scope: testScope, Assigned: true, Permanent: true}}, StateNone},
		{"inherited from management group", []Instance{{RoleDefinitionID: roleDef(OwnerRoleID), Scope: "/providers/Microsoft.Management/managementGroups/mg", Assigned: true, Permanent: true}}, StateNone},
		{"scope returned in different casing", []Instance{{RoleDefinitionID: roleDef(OwnerRoleID), Scope: strings.ToUpper(testScope), Assigned: true, Permanent: true}}, StateDirect},
		{"permanent but starts in the future", []Instance{{RoleDefinitionID: roleDef(OwnerRoleID), Scope: testScope, Assigned: true, Permanent: true, Start: &future}}, StateScheduled},
		{"permanent and already started", []Instance{{RoleDefinitionID: roleDef(OwnerRoleID), Scope: testScope, Assigned: true, Permanent: true, Start: &past}}, StateDirect},
		{"below subscription", []Instance{{RoleDefinitionID: roleDef(OwnerRoleID), Scope: testScope + "/resourceGroups/rg", Assigned: true, Permanent: true}}, StateNone},
		{"direct wins over activation", []Instance{{RoleDefinitionID: roleDef(OwnerRoleID), Scope: testScope, Assigned: false}, directOwner()}, StateDirect},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Observe(context.Background(), &fakeClient{instances: tt.instances}, testSub, ownerGrant)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("state = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestEnsure(t *testing.T) {
	conditionedAssignment := Assignment{Name: "cond-name", RoleDefinitionID: roleDef(OwnerRoleID), Scope: testScope, Conditioned: true}
	conditionedPermanent := Instance{RoleDefinitionID: roleDef(OwnerRoleID), Scope: testScope, Assigned: true, Permanent: true, Conditioned: true}
	conditionedTimeBound := Instance{RoleDefinitionID: roleDef(OwnerRoleID), Scope: testScope, Assigned: true, Permanent: false, Conditioned: true}

	tests := []struct {
		name        string
		client      *fakeClient
		dryRun      bool
		wantAction  Action
		wantState   State
		wantCreated []string
		wantErr     bool
	}{
		{
			name:       "already direct is left alone",
			client:     &fakeClient{instances: []Instance{directOwner()}},
			wantAction: ActionNone, wantState: StateDirect,
		},
		{
			name:       "missing is added under the deterministic name",
			client:     &fakeClient{},
			wantAction: ActionAdd, wantState: StateNone,
			wantCreated: []string{AssignmentName(testSub, ownerGrant)},
		},
		{
			name:       "missing in dry run is not created",
			client:     &fakeClient{},
			dryRun:     true,
			wantAction: ActionAdd, wantState: StateNone,
		},
		{
			name:       "conditioned is updated in place under its own name",
			client:     &fakeClient{instances: []Instance{conditionedPermanent}, assignments: []Assignment{conditionedAssignment}},
			wantAction: ActionUncondition, wantState: StateConditioned,
			wantCreated: []string{"cond-name"},
		},
		{
			name:       "conditioned in dry run is not updated",
			client:     &fakeClient{instances: []Instance{conditionedPermanent}, assignments: []Assignment{conditionedAssignment}},
			dryRun:     true,
			wantAction: ActionUncondition, wantState: StateConditioned,
		},
		{
			name:       "conditioned but time-bound is not made permanent by dropping the condition",
			client:     &fakeClient{instances: []Instance{conditionedTimeBound}, assignments: []Assignment{conditionedAssignment}, createErr: ErrConflict},
			wantAction: ActionBlocked, wantState: StateActivated,
		},
		{
			name:       "conditioned but time-bound in dry run is predicted blocked, not unconditioned",
			client:     &fakeClient{instances: []Instance{conditionedTimeBound}, assignments: []Assignment{conditionedAssignment}},
			dryRun:     true,
			wantAction: ActionBlocked, wantState: StateActivated,
		},
		{
			name:       "conditioned assignment of another role is ignored",
			client:     &fakeClient{assignments: []Assignment{{Name: "x", RoleDefinitionID: roleDef(ReaderRoleID), Scope: testScope, Conditioned: true}}},
			wantAction: ActionAdd, wantState: StateNone,
			wantCreated: []string{AssignmentName(testSub, ownerGrant)},
		},
		{
			name:       "activation does not count as present; conflict is blocked, not an error",
			client:     &fakeClient{instances: []Instance{{RoleDefinitionID: roleDef(OwnerRoleID), Scope: testScope}}, createErr: ErrConflict},
			wantAction: ActionBlocked, wantState: StateActivated,
		},
		{
			name:       "activation in dry run is predicted blocked",
			client:     &fakeClient{instances: []Instance{{RoleDefinitionID: roleDef(OwnerRoleID), Scope: testScope}}},
			dryRun:     true,
			wantAction: ActionBlocked, wantState: StateActivated,
		},
		{
			name:       "future-starting Owner is not fallback access; dry run predicts blocked",
			client:     &fakeClient{instances: []Instance{{RoleDefinitionID: roleDef(OwnerRoleID), Scope: testScope, Assigned: true, Permanent: true, Start: &future}}},
			dryRun:     true,
			wantAction: ActionBlocked, wantState: StateScheduled,
		},
		{
			name:    "other create errors fail",
			client:  &fakeClient{createErr: errors.New("boom")},
			wantErr: true,
		},
		{
			name:    "list errors fail",
			client:  &fakeClient{listErr: errors.New("boom")},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			outcomes, err := Ensure(context.Background(), tt.client, testSub, []Grant{ownerGrant}, tt.dryRun)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if len(outcomes) != 1 || outcomes[0].Action != tt.wantAction || outcomes[0].State != tt.wantState {
				t.Fatalf("outcomes = %+v, want action %v state %v", outcomes, tt.wantAction, tt.wantState)
			}
			var names []string
			for _, c := range tt.client.createdByName {
				names = append(names, c.name)
			}
			if fmt.Sprint(names) != fmt.Sprint(tt.wantCreated) {
				t.Errorf("created %v, want %v", names, tt.wantCreated)
			}
		})
	}
}

func TestEnsureStopsAtFirstError(t *testing.T) {
	grants := []Grant{ownerGrant, {Label: "Owner:bob", PrincipalID: "p-bob", PrincipalType: PrincipalUser, RoleID: OwnerRoleID}}
	client := &fakeClient{createErr: errors.New("boom")}
	outcomes, err := Ensure(context.Background(), client, testSub, grants, false)
	if err == nil {
		t.Fatal("expected error")
	}
	if len(outcomes) != 0 {
		t.Errorf("outcomes = %+v, want none before the failing grant", outcomes)
	}
	if client.instancesCalls != 1 {
		t.Errorf("second grant was evaluated after a failure (%d instance listings)", client.instancesCalls)
	}
}

// The name must equal `uuidgen --sha1 --namespace @oid --name
// "<sub>/<principal>/<role>"`, so assignments created under that name are
// found by name.
func TestAssignmentNameMatchesUuidgen(t *testing.T) {
	if got, want := AssignmentName(testSub, ownerGrant), "0fee679c-52bb-58a0-951b-bde28cd4d25a"; got != want {
		t.Fatalf("name = %s, want %s", got, want)
	}
}
