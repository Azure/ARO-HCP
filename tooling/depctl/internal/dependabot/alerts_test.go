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
	alerts     map[int]string
	paths      map[string]bool
	openErr    error
	treeErr    error
	dismissErr int
	dismissed  []int
}

func (f *fakeAlertForge) OpenAlerts(context.Context) (map[int]string, error) {
	if f.openErr != nil {
		return nil, f.openErr
	}
	return f.alerts, nil
}

func (f *fakeAlertForge) TreePaths(context.Context, string) (map[string]bool, error) {
	if f.treeErr != nil {
		return nil, f.treeErr
	}
	return f.paths, nil
}

func (f *fakeAlertForge) Dismiss(_ context.Context, number int) error {
	if number == f.dismissErr {
		return fmt.Errorf("cannot dismiss %d", number)
	}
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
			name:      "dismisses an alert whose manifest left a readable tree",
			forge:     &fakeAlertForge{alerts: map[int]string{800: "tooling/image-updater/go.mod"}, paths: map[string]bool{"go.mod": true}},
			apply:     true,
			expected:  []int{800},
			dismissed: []int{800},
		},
		{
			name:     "reports without dismissing when not applying",
			forge:    &fakeAlertForge{alerts: map[int]string{800: "tooling/image-updater/go.mod"}, paths: map[string]bool{}},
			expected: []int{800},
		},
		{
			name:     "keeps an alert whose manifest exists",
			forge:    &fakeAlertForge{alerts: map[int]string{792: "tooling/imgctl/go.mod"}, paths: map[string]bool{"tooling/imgctl/go.mod": true}},
			apply:    true,
			expected: []int{},
		},
		{
			name:     "skips an alert without a manifest",
			forge:    &fakeAlertForge{alerts: map[int]string{801: ""}, paths: map[string]bool{}},
			apply:    true,
			expected: []int{},
		},
		{
			name:  "refuses an unreadable ref instead of dismissing",
			forge: &fakeAlertForge{alerts: map[int]string{800: "tooling/image-updater/go.mod"}, treeErr: errors.New("ref does not resolve")},
			apply: true,
			fails: true,
		},
		{
			name:  "refuses a listing failure",
			forge: &fakeAlertForge{openErr: errors.New("alerts denied")},
			fails: true,
		},
		{
			name:      "returns stale alerts in number order",
			forge:     &fakeAlertForge{alerts: map[int]string{802: "gone/a/go.mod", 800: "gone/b/go.mod", 801: "gone/c/go.mod"}, paths: map[string]bool{}},
			apply:     true,
			expected:  []int{800, 801, 802},
			dismissed: []int{800, 801, 802},
		},
		{
			name:      "returns completed dismissals when a later one fails",
			forge:     &fakeAlertForge{alerts: map[int]string{800: "gone/a/go.mod", 801: "gone/b/go.mod"}, paths: map[string]bool{}, dismissErr: 801},
			apply:     true,
			expected:  []int{800},
			dismissed: []int{800},
			fails:     true,
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			stale, err := DismissStaleManifestAlerts(context.Background(), test.forge, "main", test.apply)
			if (err != nil) != test.fails {
				t.Fatalf("error = %v, fails = %t", err, test.fails)
			}
			if test.fails && test.expected == nil {
				if len(test.forge.dismissed) != 0 {
					t.Fatalf("dismissed = %v, want none", test.forge.dismissed)
				}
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
