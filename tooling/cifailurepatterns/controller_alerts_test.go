// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://www.apache.org/licenses/LICENSE-2.0
// Unless required by applicable law or agreed to in writing, software distributed
// under the License is distributed on an "AS IS" BASIS, WITHOUT WARRANTIES OR
// CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package cifailurepatterns

import (
	"slices"
	"strings"
	"testing"
)

func TestControllerAlertSubjects(t *testing.T) {
	for _, alert := range []string{"FleetControllerRetryHotLoop", "BackendControllerQueueDepthHigh", "BackendControllerRetryHotLoop"} {
		t.Run(alert, func(t *testing.T) {
			extract := func(labels string) Finding {
				return Extract(Input{Source: "observability", TestName: "[svc] alert " + alert + " does not fire", Text: alertFixture(labels)})[0]
			}
			first := extract(`name="clusterresources", cluster="ci-one", region="eastus2"`)
			same := extract(`name="clusterresources", cluster="ci-two", region="westus3"`)
			other := extract(`name="csstatedump", cluster="ci-one"`)
			if first.Key != same.Key || first.Key == other.Key {
				t.Fatalf("controller identity lost: %+v / %+v / %+v", first, same, other)
			}
			if first.Subject == nil || first.Subject.Kind != "controller" || first.Subject.Name != "clusterresources" || !slices.Equal(first.Subject.ObservedNames, []string{"clusterresources"}) || first.Outcome != "matched" {
				t.Fatalf("controller evidence lost: %+v", first)
			}
		})
	}
}

func TestControllerAlertMixedFirings(t *testing.T) {
	first := alertFixture(`alertname="FleetControllerRetryHotLoop", name="nodepoolcontroller"`)
	second := alertFixture(`alertname="FleetControllerRetryHotLoop", name="managementclusterpressurecontroller"`)
	prefix := "diagnostic π\n"
	text := prefix + first + second + first
	got := Extract(Input{Source: "observability", TestName: "[svc] alert FleetControllerRetryHotLoop does not fire", Text: text})
	if len(got) != 2 || got[0].Subject.Name != "nodepoolcontroller" || got[1].Subject.Name != "managementclusterpressurecontroller" {
		t.Fatalf("mixed subjects consolidated: %+v", got)
	}
	want := []Location{{Start: len(prefix), End: len(prefix) + len(first)}, {Start: len(prefix) + len(first) + len(second), End: len(text)}}
	if !slices.Equal(got[0].Locations, want) || !slices.Equal(got[1].Locations, []Location{{Start: len(prefix) + len(first), End: len(prefix) + len(first) + len(second)}}) {
		t.Fatalf("raw byte evidence lost: %+v", got)
	}
	alone := Extract(Input{Source: "observability", TestName: "[svc] alert FleetControllerRetryHotLoop does not fire", Text: first})
	if alone[0].Key != got[0].Key {
		t.Fatal("neighbor changes controller identity")
	}
}

func TestControllerAlertWeakSubjects(t *testing.T) {
	for _, tc := range []struct{ labels, reason string }{
		{`cluster="ci-one"`, "missing_subject_evidence"},
		{`name="bad name"`, "malformed_subject_evidence"},
		{`name="first", name="second"`, "ambiguous_subject_evidence"},
		{`name="first" garbage`, "malformed_subject_evidence"},
		{`name="first`, "malformed_subject_evidence"},
	} {
		t.Run(tc.labels, func(t *testing.T) {
			got := Extract(Input{Source: "observability", TestName: "[svc] alert FleetControllerRetryHotLoop does not fire", Text: alertFixture(tc.labels)})
			if len(got) != 1 || got[0].Outcome != "fallback" || got[0].Subject.Name != "unknown" || !slices.Contains(got[0].QualityReasons, tc.reason) {
				t.Fatalf("weak evidence attributed to a controller: %+v", got)
			}
		})
	}
}

func TestControllerAlertScopeAndFamilyBoundaries(t *testing.T) {
	input := Input{Source: "observability", TestName: "[svc] alert FleetControllerRetryHotLoop does not fire", Text: alertFixture(`name="controller"`)}
	first := Extract(input)[0]
	for _, name := range []string{"[hcp] alert FleetControllerRetryHotLoop does not fire", "[svc] alert BackendControllerRetryHotLoop does not fire", "[svc] alert BackendControllerQueueDepthHigh does not fire"} {
		input.TestName = name
		if got := Extract(input)[0]; got.Key == first.Key {
			t.Fatalf("scope or family merged: %+v", got)
		}
	}
	input.TestName = "[svc] alert UnknownAlert does not fire"
	if got := Extract(input)[0]; got.Subject != nil || got.Outcome != "fallback" {
		t.Fatalf("arbitrary label became subject: %+v", got)
	}
	input.TestName = "[svc] alert FleetControllerRetryHotLoop does not fire"
	for _, source := range []string{"", "e2e", "rp-provision", "rp-upgrade"} {
		input.Source = source
		if got := Extract(input)[0]; strings.HasPrefix(got.RuleID, "alert.") || got.Subject != nil {
			t.Fatalf("source guessed: %+v", got)
		}
	}
}

func TestControllerAlertMixedCaseNames(t *testing.T) {
	for _, alert := range []string{"FleetControllerRetryHotLoop", "BackendControllerQueueDepthHigh", "BackendControllerRetryHotLoop"} {
		t.Run(alert, func(t *testing.T) {
			keys := map[string]string{}
			for _, name := range []string{"ClustersServiceRegistrationController", "HCPResourceRequirementsController", "clustersserviceregistrationcontroller"} {
				input := Input{Source: "observability", TestName: "[svc] alert " + alert + " does not fire", Text: alertFixture(`name="` + name + `"`)}
				got := Extract(input)[0]
				if got.Outcome != "matched" || got.Subject == nil || got.Subject.Name != name || !slices.Equal(got.Subject.ObservedNames, []string{name}) {
					t.Fatalf("valid workqueue name lost: %+v", got)
				}
				for other, key := range keys {
					if got.Key == key {
						t.Fatalf("different workqueue names merged: %q and %q", name, other)
					}
				}
				keys[name] = got.Key
			}
		})
	}
}
