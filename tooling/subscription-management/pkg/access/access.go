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

// Package access ensures direct (non-PIM) role assignments at subscription
// scope. Only an open-ended, non-activated, unconditioned assignment at the
// subscription itself counts as present: a PIM activation expires, and an
// ABAC-conditioned Owner cannot hand out Owner.
package access

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	// OwnerRoleID is the built-in Owner role definition GUID.
	OwnerRoleID = "8e3af657-a8ff-443c-a75c-2fe8c4bcb635"
	// ReaderRoleID is the built-in Reader role definition GUID.
	ReaderRoleID = "acdd72a7-3385-48ef-bd42-f606fba81ae7"

	PrincipalUser  = "User"
	PrincipalGroup = "Group"
)

// ErrConflict is returned by Client.CreateAssignment when Azure refuses the
// assignment because the principal already holds the role at that scope, for
// example as a PIM activation or a conditioned assignment.
var ErrConflict = errors.New("role assignment conflicts with an existing one")

// Grant is one desired direct assignment at subscription scope.
type Grant struct {
	Label         string
	PrincipalID   string
	PrincipalType string
	RoleID        string
}

// Instance is a role assignment schedule instance, which covers both direct
// assignments and PIM activations.
type Instance struct {
	RoleDefinitionID string
	Scope            string
	// Assigned is false for a PIM activation.
	Assigned    bool
	Permanent   bool
	Conditioned bool
	// Start is when the assignment takes effect; nil means it already has.
	Start *time.Time
}

// Assignment is a plain role assignment.
type Assignment struct {
	Name             string
	RoleDefinitionID string
	Scope            string
	Conditioned      bool
}

// Client is the ARM surface Ensure needs.
type Client interface {
	ListInstances(ctx context.Context, scope, principalID string) ([]Instance, error)
	ListAssignments(ctx context.Context, scope, principalID string) ([]Assignment, error)
	// CreateAssignment PUTs an unconditioned assignment for the grant under the
	// given name. Reusing the name of an existing assignment updates it in place.
	CreateAssignment(ctx context.Context, scope, name string, grant Grant) error
}

// State is what a principal holds for a role at subscription scope.
type State int

const (
	StateNone State = iota
	// StateScheduled is an assignment that has not started yet. It is not
	// access now, yet it already occupies the principal's one assignment of
	// the role at the scope, so it blocks a direct one.
	StateScheduled
	// StateActivated is a PIM activation or a time-bound assignment.
	StateActivated
	// StateConditioned is a permanent assignment carrying an ABAC condition.
	StateConditioned
	// StateDirect is a permanent, unconditioned, non-activated assignment.
	StateDirect
)

func (s State) String() string {
	switch s {
	case StateScheduled:
		return "scheduled"
	case StateActivated:
		return "activated"
	case StateConditioned:
		return "conditioned"
	case StateDirect:
		return "direct"
	default:
		return "none"
	}
}

// Action is what Ensure did, or would do in a dry run.
type Action int

const (
	ActionNone Action = iota
	ActionAdd
	ActionUncondition
	// ActionBlocked means Azure refused the add because of a conflicting assignment.
	ActionBlocked
)

// Outcome reports one grant.
type Outcome struct {
	Grant  Grant
	State  State
	Action Action
}

// SubscriptionScope returns the ARM scope of a subscription.
func SubscriptionScope(subscriptionID string) string {
	return "/subscriptions/" + subscriptionID
}

// now is replaced in tests.
var now = time.Now

// Observe returns what the grant's principal holds for the grant's role at the
// subscription scope. The best state wins when several coexist.
func Observe(ctx context.Context, client Client, subscriptionID string, grant Grant) (State, error) {
	scope := SubscriptionScope(subscriptionID)
	instances, err := client.ListInstances(ctx, scope, grant.PrincipalID)
	if err != nil {
		return StateNone, err
	}
	state := StateNone
	for _, instance := range instances {
		// ARM resource IDs are case-insensitive and Azure does not promise the
		// casing it returns.
		if !strings.EqualFold(instance.Scope, scope) || !hasRole(instance.RoleDefinitionID, grant.RoleID) {
			continue
		}
		var s State
		switch {
		case instance.Start != nil && instance.Start.After(now()):
			s = StateScheduled
		case !instance.Assigned || !instance.Permanent:
			s = StateActivated
		case instance.Conditioned:
			s = StateConditioned
		default:
			s = StateDirect
		}
		state = max(state, s)
	}
	return state, nil
}

// Ensure makes sure every grant holds as a direct assignment. It is idempotent
// and never deletes anything. A permanent conditioned assignment is updated in
// place to drop its condition, since a second unconditioned assignment would
// conflict with it; a conditioned assignment that is an activation or
// time-bound is not permanent, so removing the condition would not help and it
// is reported like any other blocked grant. A conflict does not fail the call:
// the grant is reported as ActionBlocked and the caller decides (a principal
// that is PIM-activated cannot also get a direct Owner). Any other error stops
// at that grant; the outcomes so far are returned with it.
func Ensure(ctx context.Context, client Client, subscriptionID string, grants []Grant, dryRun bool) ([]Outcome, error) {
	scope := SubscriptionScope(subscriptionID)
	outcomes := make([]Outcome, 0, len(grants))
	for _, grant := range grants {
		outcome := Outcome{Grant: grant}

		state, err := Observe(ctx, client, subscriptionID, grant)
		if err != nil {
			return outcomes, fmt.Errorf("list assignments for %s: %w", grant.Label, err)
		}
		outcome.State = state
		if state == StateDirect {
			outcomes = append(outcomes, outcome)
			continue
		}

		if state == StateConditioned {
			assignments, err := client.ListAssignments(ctx, scope, grant.PrincipalID)
			if err != nil {
				return outcomes, fmt.Errorf("list assignments for %s: %w", grant.Label, err)
			}
			if name := conditionedAssignment(assignments, scope, grant.RoleID); name != "" {
				outcome.Action = ActionUncondition
				if !dryRun {
					if err := client.CreateAssignment(ctx, scope, name, grant); err != nil {
						return outcomes, fmt.Errorf("remove condition for %s: %w", grant.Label, err)
					}
				}
				outcomes = append(outcomes, outcome)
				continue
			}
		}

		outcome.Action = ActionAdd
		switch {
		case dryRun && (state == StateActivated || state == StateScheduled):
			// Azure allows one assignment per principal, role and scope, so the
			// activation (or time-bound assignment) will block the direct one.
			outcome.Action = ActionBlocked
		case !dryRun:
			err := client.CreateAssignment(ctx, scope, AssignmentName(subscriptionID, grant), grant)
			switch {
			case errors.Is(err, ErrConflict):
				outcome.Action = ActionBlocked
			case err != nil:
				return outcomes, fmt.Errorf("add %s: %w", grant.Label, err)
			}
		}
		outcomes = append(outcomes, outcome)
	}
	return outcomes, nil
}

// AssignmentName is the deterministic assignment name for a grant: a SHA-1
// UUID in the OID namespace of "<subscription>/<principal>/<role>", the same
// as `uuidgen --sha1 --namespace @oid`. Existing assignments created under
// that name are therefore found, and a rerun never creates a second one.
func AssignmentName(subscriptionID string, grant Grant) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(subscriptionID+"/"+grant.PrincipalID+"/"+grant.RoleID)).String()
}

func conditionedAssignment(assignments []Assignment, scope, roleID string) string {
	for _, assignment := range assignments {
		if assignment.Conditioned && strings.EqualFold(assignment.Scope, scope) && hasRole(assignment.RoleDefinitionID, roleID) {
			return assignment.Name
		}
	}
	return ""
}

func hasRole(roleDefinitionID, roleID string) bool {
	return strings.HasSuffix(strings.ToLower(roleDefinitionID), strings.ToLower(roleID))
}
