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

package dependabot

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
)

type fakeAlertForge struct {
	alerts    map[int]string
	present   map[string]bool
	probeErr  error
	dismissed []int
	openErr   error
}

func (f *fakeAlertForge) OpenAlerts(context.Context) (map[int]string, error) {
	if f.openErr != nil {
		return nil, f.openErr
	}
	return f.alerts, nil
}

func (f *fakeAlertForge) ManifestPresent(_ context.Context, path, _ string) (bool, error) {
	if f.probeErr != nil {
		return false, f.probeErr
	}
	return f.present[path], nil
}

func (f *fakeAlertForge) Dismiss(_ context.Context, number int) error {
	f.dismissed = append(f.dismissed, number)
	return nil
}

// TestDismissStaleManifestAlerts covers the stale-manifest sweep and its guards.
func TestDismissStaleManifestAlerts(t *testing.T) {
	cases := []struct {
		name      string
		forge     *fakeAlertForge
		apply     bool
		expected  []int
		dismissed []int
		fails     bool
	}{
		{
			name:      "dismisses an alert whose manifest left",
			forge:     &fakeAlertForge{alerts: map[int]string{800: "tooling/image-updater/go.mod"}},
			apply:     true,
			expected:  []int{800},
			dismissed: []int{800},
		},
		{
			name:     "reports without dismissing when not applying",
			forge:    &fakeAlertForge{alerts: map[int]string{800: "tooling/image-updater/go.mod"}},
			expected: []int{800},
		},
		{
			name:     "keeps an alert whose manifest exists",
			forge:    &fakeAlertForge{alerts: map[int]string{792: "tooling/imgctl/go.mod"}, present: map[string]bool{"tooling/imgctl/go.mod": true}},
			apply:    true,
			expected: []int{},
		},
		{
			name:     "skips an alert without a manifest",
			forge:    &fakeAlertForge{alerts: map[int]string{801: ""}},
			apply:    true,
			expected: []int{},
		},
		{
			name:  "refuses a probe failure",
			forge: &fakeAlertForge{alerts: map[int]string{800: "tooling/image-updater/go.mod"}, probeErr: errors.New("probe denied")},
			fails: true,
		},
		{
			name:  "refuses a listing failure",
			forge: &fakeAlertForge{openErr: errors.New("alerts denied")},
			fails: true,
		},
		{
			name:      "returns stale alerts in number order",
			forge:     &fakeAlertForge{alerts: map[int]string{802: "gone/a/go.mod", 800: "gone/b/go.mod", 801: "gone/c/go.mod"}},
			apply:     true,
			expected:  []int{800, 801, 802},
			dismissed: []int{800, 801, 802},
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			stale, err := DismissStaleManifestAlerts(context.Background(), test.forge, "main", test.apply)
			if (err != nil) != test.fails {
				t.Fatalf("error = %v, fails = %t", err, test.fails)
			}
			if test.fails {
				return
			}
			if !reflect.DeepEqual(stale, test.expected) {
				t.Fatalf("stale = %v, want %v", stale, test.expected)
			}
			if !reflect.DeepEqual(test.forge.dismissed, test.dismissed) {
				t.Fatalf("dismissed = %v, want %v", test.forge.dismissed, test.dismissed)
			}
		})
	}
}

// TestDismissStaleManifestAlertsStopsAtTheFirstFailure keeps a failed dismissal fatal.
func TestDismissStaleManifestAlertsStopsAtTheFirstFailure(t *testing.T) {
	forge := &failingDismissForge{alerts: map[int]string{800: "gone/go.mod", 801: "gone/other/go.mod"}}
	if _, err := DismissStaleManifestAlerts(context.Background(), forge, "main", true); err == nil {
		t.Fatal("expected a dismissal failure")
	}
}

type failingDismissForge struct{ alerts map[int]string }

func (f *failingDismissForge) OpenAlerts(context.Context) (map[int]string, error) {
	return f.alerts, nil
}

func (f *failingDismissForge) ManifestPresent(context.Context, string, string) (bool, error) {
	return false, nil
}

func (f *failingDismissForge) Dismiss(_ context.Context, number int) error {
	return fmt.Errorf("cannot dismiss %d", number)
}
