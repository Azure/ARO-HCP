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

package maintenance

import (
	"context"
	"testing"
)

// TestMaintenanceActor covers the trusted writer identity.
func TestMaintenanceActor(t *testing.T) {
	t.Setenv("DEPCTL_MAINTENANCE_ACTOR", "")
	actor, err := maintenanceActor()
	if err != nil || actor != "aro-hcp-robot[bot]" {
		t.Fatalf("actor=%q err=%v", actor, err)
	}
	t.Setenv("DEPCTL_MAINTENANCE_ACTOR", "custom[bot]")
	if actor, err := maintenanceActor(); err != nil || actor != "custom[bot]" {
		t.Fatalf("actor=%q err=%v", actor, err)
	}
	t.Setenv("DEPCTL_MAINTENANCE_ACTOR", "bad actor")
	if _, err := maintenanceActor(); err == nil {
		t.Fatal("invalid actor was accepted")
	}
}

// TestNewHoldReleaserBindsTrustedActor covers construction without /user discovery.
func TestNewHoldReleaserBindsTrustedActor(t *testing.T) {
	t.Setenv("GH_TOKEN", "token")
	t.Setenv("CI_TOKEN", "ci-token")
	t.Setenv("DEPCTL_MAINTENANCE_ACTOR", "aro-hcp-robot[bot]")
	releaser, err := newHoldReleaser(context.Background(), "Azure/ARO-HCP")
	if err != nil || releaser == nil {
		t.Fatalf("releaser=%v err=%v", releaser, err)
	}
}
