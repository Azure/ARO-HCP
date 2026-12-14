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

package controllerutils

import "testing"

func TestManagedResourceGroupOwnershipMatches(t *testing.T) {
	local, foreign := "rp-local", "rp-other"
	for _, tt := range []struct {
		name   string
		tags   map[string]*string
		marker string
		want   bool
	}{
		{name: "unconfigured"},
		{name: "missing", marker: local},
		{name: "nil value", marker: local, tags: map[string]*string{ManagedResourceGroupOwnershipTag: nil}},
		{name: "another RP", marker: local, tags: map[string]*string{ManagedResourceGroupOwnershipTag: &foreign}},
		{name: "local RP", marker: local, tags: map[string]*string{ManagedResourceGroupOwnershipTag: &local}, want: true},
		{name: "Azure tag key casing", marker: local, tags: map[string]*string{"AROHCPRPINSTANCE": &local}, want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := ManagedResourceGroupOwnershipMatches(tt.tags, tt.marker); got != tt.want {
				t.Fatalf("ownership match = %t, want %t", got, tt.want)
			}
		})
	}
}
