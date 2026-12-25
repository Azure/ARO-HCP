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

// Package pim manages PIM role eligibility at subscription scope.
package pim

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

// RequestType is the eligibility schedule request type.
type RequestType string

const (
	// RequestAssign creates an eligibility.
	RequestAssign RequestType = "AdminAssign"
	// RequestExtend gives an existing eligibility a fresh window. PIM then
	// deletes the principal's permanent assignment of the same role on that
	// subscription (observed on dev, ARO-28101), so callers must have the
	// fallback access in place first.
	RequestExtend RequestType = "AdminExtend"
)

var durationPattern = regexp.MustCompile(`^P\d+[DWMY]$`)

// Eligibility is an existing, provisioned eligibility.
type Eligibility struct {
	ScheduleName string
	// Start is when the eligibility takes effect; nil means it already has.
	Start *time.Time
	// End is nil for a permanent eligibility.
	End *time.Time
}

// Effective reports whether the group can activate through this eligibility
// at the given time: it has started and has not ended. A provisioned schedule
// outside its window is not eligibility yet (or any more).
func (e Eligibility) Effective(at time.Time) bool {
	return (e.Start == nil || !e.Start.After(at)) && (e.End == nil || e.End.After(at))
}

// Request is an eligibility schedule request.
type Request struct {
	Type             RequestType
	PrincipalID      string
	RoleID           string
	Justification    string
	Start            time.Time
	Duration         string
	TargetScheduleID string
}

// StatusProvisioned is the status of a request Azure has applied.
const StatusProvisioned = "Provisioned"

// Client is the ARM surface Ensure needs.
type Client interface {
	// GetEligibility returns the provisioned eligibility of the principal for
	// the role at exactly the scope, or nil when there is none.
	GetEligibility(ctx context.Context, scope, principalID, roleID string) (*Eligibility, error)
	// CreateRequest returns the status Azure reports for the request. An admin
	// request normally completes synchronously as "Provisioned".
	CreateRequest(ctx context.Context, scope, requestName string, request Request) (status string, err error)
}

// Action is what Ensure did, or would do in a dry run.
type Action int

const (
	// ActionNone: already eligible and no renewal requested.
	ActionNone Action = iota
	ActionAssign
	ActionExtend
)

func (a Action) String() string {
	switch a {
	case ActionAssign:
		return "Assign"
	case ActionExtend:
		return "Extend"
	default:
		return "none"
	}
}

// Options configure Ensure.
type Options struct {
	GroupID  string
	RoleID   string
	Reason   string
	Duration string
	Start    time.Time
	// Renew requests a fresh window even when the group is already eligible.
	Renew  bool
	DryRun bool
}

// ValidateDuration checks an ISO 8601 day/week/month/year duration such as P365D.
func ValidateDuration(duration string) error {
	if !durationPattern.MatchString(duration) {
		return fmt.Errorf("invalid duration %q: want an ISO 8601 duration such as P365D", duration)
	}
	return nil
}

// Result reports what Ensure found and did.
type Result struct {
	Action Action
	// Current is the eligibility found before the call, nil when none. After
	// a renewal its end date is the old one: read Granted for the new end.
	Current *Eligibility
	// Granted is the eligibility read back after the request was provisioned,
	// nil when no request was applied.
	Granted *Eligibility
	// Applied is true when a request was sent and Azure provisioned it.
	Applied bool
}

// Ensure makes the group eligible for the role at the subscription. It does
// nothing when an eligibility exists and Renew is unset.
func Ensure(ctx context.Context, client Client, subscriptionID string, options Options) (Result, error) {
	scope := "/subscriptions/" + subscriptionID
	current, err := client.GetEligibility(ctx, scope, options.GroupID, options.RoleID)
	if err != nil {
		return Result{}, fmt.Errorf("list eligibility: %w", err)
	}
	result := Result{Current: current}
	if current != nil && !options.Renew {
		return result, nil
	}
	request := Request{
		Type:          RequestAssign,
		PrincipalID:   options.GroupID,
		RoleID:        options.RoleID,
		Justification: options.Reason,
		Start:         options.Start,
		Duration:      options.Duration,
	}
	result.Action = ActionAssign
	if current != nil {
		request.Type, request.TargetScheduleID = RequestExtend, current.ScheduleName
		result.Action = ActionExtend
	}
	if options.DryRun {
		return result, nil
	}
	status, err := client.CreateRequest(ctx, scope, uuid.NewString(), request)
	if err != nil {
		return result, fmt.Errorf("request eligibility %s: %w", strings.TrimPrefix(string(request.Type), "Admin"), err)
	}
	// A request can be accepted yet still be pending or have failed, so do not
	// report the eligibility as granted before Azure says it is provisioned.
	if status != StatusProvisioned {
		return result, fmt.Errorf("eligibility request %s ended with status %q, not %q", strings.TrimPrefix(string(request.Type), "Admin"), status, StatusProvisioned)
	}
	result.Applied = true
	// Read the eligibility back rather than predict its end: the policy can
	// cap the requested duration, and Current still holds the old window.
	granted, err := client.GetEligibility(ctx, scope, options.GroupID, options.RoleID)
	if err != nil {
		return result, fmt.Errorf("eligibility request %s was provisioned, but reading it back failed: %w", strings.TrimPrefix(string(request.Type), "Admin"), err)
	}
	if granted == nil {
		return result, fmt.Errorf("eligibility request %s was provisioned, but no effective eligibility is visible afterwards", strings.TrimPrefix(string(request.Type), "Admin"))
	}
	result.Granted = granted
	return result, nil
}
