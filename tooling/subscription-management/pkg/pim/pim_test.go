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

package pim

import (
	"context"
	"errors"
	"testing"
	"time"
)

// grantedEnd is when the fake's eligibility ends once a request is applied.
var grantedEnd = time.Date(2027, 12, 22, 0, 0, 0, 0, time.UTC)

type fakeClient struct {
	// current is what exists before any request is applied.
	current   *Eligibility
	getErr    error
	createErr error
	// status is what CreateRequest reports; empty means Provisioned.
	status   string
	requests []Request
	// afterRequest replaces the read-back once a request was applied; by
	// default the eligibility then ends at grantedEnd.
	afterRequest    *Eligibility
	afterRequestNil bool
	afterRequestErr error
}

func (f *fakeClient) GetEligibility(context.Context, string, string, string) (*Eligibility, error) {
	if len(f.requests) > 0 {
		switch {
		case f.afterRequestErr != nil:
			return nil, f.afterRequestErr
		case f.afterRequestNil:
			return nil, nil
		case f.afterRequest != nil:
			return f.afterRequest, nil
		}
		return &Eligibility{ScheduleName: "sched-1", End: &grantedEnd}, nil
	}
	return f.current, f.getErr
}

func (f *fakeClient) CreateRequest(_ context.Context, _, _ string, r Request) (string, error) {
	if f.createErr != nil {
		return "", f.createErr
	}
	f.requests = append(f.requests, r)
	if f.status != "" {
		return f.status, nil
	}
	return StatusProvisioned, nil
}

func TestEnsure(t *testing.T) {
	end := time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)
	existing := &Eligibility{ScheduleName: "sched-1", End: &end}

	tests := []struct {
		name         string
		client       *fakeClient
		renew, dry   bool
		wantAction   Action
		wantApplied  bool
		wantRequests []RequestType
		wantTarget   string
		wantErr      bool
	}{
		{name: "already eligible is left alone", client: &fakeClient{current: existing}},
		{
			name: "missing is assigned", client: &fakeClient{},
			wantAction: ActionAssign, wantApplied: true, wantRequests: []RequestType{RequestAssign},
		},
		{
			name: "missing in dry run is not requested", client: &fakeClient{}, dry: true,
			wantAction: ActionAssign,
		},
		{
			name: "renew extends the existing schedule", client: &fakeClient{current: existing}, renew: true,
			wantAction: ActionExtend, wantApplied: true, wantRequests: []RequestType{RequestExtend}, wantTarget: "sched-1",
		},
		{
			name: "renew in dry run is not requested", client: &fakeClient{current: existing}, renew: true, dry: true,
			wantAction: ActionExtend,
		},
		{
			name: "renew without eligibility assigns", client: &fakeClient{}, renew: true,
			wantAction: ActionAssign, wantApplied: true, wantRequests: []RequestType{RequestAssign},
		},
		{name: "lookup error", client: &fakeClient{getErr: errors.New("boom")}, wantErr: true},
		{name: "request error", client: &fakeClient{createErr: errors.New("boom")}, wantErr: true},
		{name: "pending request is not reported as granted", client: &fakeClient{status: "PendingProvisioning"}, wantErr: true},
		{name: "failed request is an error", client: &fakeClient{current: existing, status: "Failed"}, renew: true, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Ensure(context.Background(), tt.client, "sub", Options{
				GroupID: "g", RoleID: "r", Duration: "P365D", Renew: tt.renew, DryRun: tt.dry,
			})
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if result.Action != tt.wantAction || result.Applied != tt.wantApplied {
				t.Fatalf("result = %+v, want action %v applied %v", result, tt.wantAction, tt.wantApplied)
			}
			if len(tt.client.requests) != len(tt.wantRequests) {
				t.Fatalf("requests = %+v, want types %v", tt.client.requests, tt.wantRequests)
			}
			for i, want := range tt.wantRequests {
				if got := tt.client.requests[i]; got.Type != want || got.TargetScheduleID != tt.wantTarget {
					t.Errorf("request = %+v, want type %v target %q", got, want, tt.wantTarget)
				}
			}
		})
	}
}

func TestValidateDuration(t *testing.T) {
	for _, ok := range []string{"P365D", "P1Y", "P4W"} {
		if err := ValidateDuration(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "365D", "P", "PT8H", "P1.5D", "p365d"} {
		if err := ValidateDuration(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestEligibilityEffective(t *testing.T) {
	at := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	before, after := at.Add(-time.Hour), at.Add(time.Hour)
	tests := []struct {
		name       string
		start, end *time.Time
		want       bool
	}{
		{"open-ended and started", nil, nil, true},
		{"started, ends later", &before, &after, true},
		{"not started yet", &after, nil, false},
		{"already ended", &before, &before, false},
		{"ends exactly now", nil, &at, false},
		{"starts exactly now", &at, &after, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := (Eligibility{Start: tt.start, End: tt.end}).Effective(at); got != tt.want {
				t.Errorf("Effective = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestEnsureReportsTheGrantedWindow(t *testing.T) {
	old := time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)
	existing := &Eligibility{ScheduleName: "sched-1", End: &old}
	opts := Options{GroupID: "g", RoleID: "r", Duration: "P365D", Renew: true}

	t.Run("renewal reads the new end back; Current keeps the old one", func(t *testing.T) {
		result, err := Ensure(context.Background(), &fakeClient{current: existing}, "sub", opts)
		if err != nil {
			t.Fatal(err)
		}
		if result.Current == nil || !result.Current.End.Equal(old) {
			t.Errorf("Current = %+v, want the pre-renewal end %v", result.Current, old)
		}
		if result.Granted == nil || !result.Granted.End.Equal(grantedEnd) {
			t.Errorf("Granted = %+v, want end %v", result.Granted, grantedEnd)
		}
	})
	t.Run("nothing is granted when no request is applied", func(t *testing.T) {
		result, err := Ensure(context.Background(), &fakeClient{current: existing}, "sub", Options{GroupID: "g", RoleID: "r", Duration: "P365D"})
		if err != nil {
			t.Fatal(err)
		}
		if result.Granted != nil {
			t.Errorf("Granted = %+v, want nil", result.Granted)
		}
	})
	t.Run("provisioned but not visible afterwards is an error", func(t *testing.T) {
		result, err := Ensure(context.Background(), &fakeClient{current: existing, afterRequestNil: true}, "sub", opts)
		if err == nil || !result.Applied {
			t.Errorf("err = %v applied = %v, want an error on an applied request", err, result.Applied)
		}
	})
	t.Run("read-back error is an error", func(t *testing.T) {
		_, err := Ensure(context.Background(), &fakeClient{current: existing, afterRequestErr: errors.New("boom")}, "sub", opts)
		if err == nil {
			t.Error("want an error")
		}
	})
}
