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
	"testing"
	"time"
)

// TestPlanNPMPins covers a failed lookup alongside a scoped development pin.
func TestPlanNPMPins(t *testing.T) {
	lock := []byte(`{"packages":{
		"":{"dependencies":{"a":"^1"},"devDependencies":{"@typespec/compiler":"^1"}},
		"node_modules/a":{"version":"1.0.0"},
		"node_modules/@typespec/compiler":{"version":"1.1.0"},
		"node_modules/transitive":{"version":"1.0.0"}
	}}`)
	published := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	lookup := func(_ context.Context, name string) (npmMetadata, error) {
		if name == "a" {
			return npmMetadata{}, errors.New("registry unavailable")
		}
		var m npmMetadata
		m.Tags.Latest = "1.10.0"
		m.Time = map[string]time.Time{
			"1.2.0": published, "1.10.0": published.Add(24 * time.Hour),
			"1.9.0-beta": published, "2.0.0": published,
		}
		return m, nil
	}
	for _, tc := range []struct {
		age            int
		status, target string
	}{
		{6, "blocked", ""},
		{7, "outdated", "1.2.0"},
		{8, "outdated", "1.10.0"},
	} {
		rows, err := planNPMPins(t.Context(), lock, published.AddDate(0, 0, tc.age), 7, lookup)
		if err != nil || len(rows) != 2 || rows[1].Status != "error" || rows[1].Reason != "registry unavailable" {
			t.Fatalf("age %d: rows=%+v err=%v", tc.age, rows, err)
		}
		if tc.status == "blocked" && rows[0].Reason != "cooldown until 2026-01-08T00:00:00Z" {
			t.Fatalf("wrong first eligible date: %s", rows[0].Reason)
		}
		if got := rows[0]; got.Package != "@typespec/compiler" || got.Consumers[0].Current != "1.1.0" || got.Status != tc.status || got.Target != tc.target {
			t.Errorf("age %d: %+v", tc.age, got)
		}
	}
}
