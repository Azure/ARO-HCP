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

package acquire

import (
	"slices"
	"strings"
	"testing"

	"github.com/Azure/ARO-HCP/test/cmd/aro-hcp-tests/slot-manager/catalog"
)

func TestResolveLeasedSlot(t *testing.T) {
	t.Parallel()

	opts := &Plan{PoolEnvironment: "dev"}
	pool := catalog.Pool{
		Name:          "dev",
		Subscriptions: catalog.PoolSubscriptions{E2E: "dev-subscription"},
		Region:        "westus3",
		ResourceType:  "aro-hcp-dev-westus3-slot",
		SlotCount:     2,
		SlotAssets: catalog.SlotAssets{E2EIdentities: &catalog.E2EIdentitiesAsset{
			Allocation: catalog.AllocationDedicated, ResourceGroupPrefix: "aro-hcp-msi-container-dev", ResourceGroupCount: 1,
		}},
	}

	slot, err := opts.ResolveLeasedSlot(pool, "aro-hcp-dev-westus3-slot-01")
	if err != nil {
		t.Fatalf("expected leased slot resolution to succeed: %v", err)
	}
	if slot.SlotIndex != 1 {
		t.Fatalf("expected slot index 1, got %d", slot.SlotIndex)
	}
}

func TestResolveLeasedSlotRejectsResourceOutsideSelectedPool(t *testing.T) {
	t.Parallel()

	opts := &Plan{PoolEnvironment: "dev"}
	pool := catalog.Pool{
		Name:          "dev",
		Subscriptions: catalog.PoolSubscriptions{E2E: "dev-subscription"},
		Region:        "westus3",
		ResourceType:  "aro-hcp-dev-westus3-slot",
		SlotCount:     2,
		SlotAssets: catalog.SlotAssets{E2EIdentities: &catalog.E2EIdentitiesAsset{
			Allocation: catalog.AllocationDedicated, ResourceGroupPrefix: "aro-hcp-msi-container-dev", ResourceGroupCount: 1,
		}},
	}

	_, err := opts.ResolveLeasedSlot(pool, "aro-hcp-prod-uksouth-slot-00")
	if err == nil {
		t.Fatal("expected leased slot resolution to fail for a resource outside the selected pool")
	}
	if !strings.Contains(err.Error(), "not part of selected pool") {
		t.Fatalf("expected selected pool mismatch error, got %v", err)
	}
}

const selectorPlanCatalogYAML = `version: 2
environments:
  dev:
    deployment_environment: {name: ci01}
    pools:
      - name: dev-a
        subscriptions: {e2e: dev-sub-a}
        region: westus3
        resource_type: dev-a
        slot_count: 1
        labels:
          slots.aro-hcp.azure.com/tier: gold
        slot_assets:
          e2e_identities: {allocation: dedicated, resource_group_prefix: msi-a, resource_group_count: 1}
      - name: dev-b
        subscriptions: {e2e: dev-sub-b}
        region: eastus2
        resource_type: dev-b
        slot_count: 1
        slot_assets:
          e2e_identities: {allocation: dedicated, resource_group_prefix: msi-b, resource_group_count: 1}
`

const selectorPlanRegionModeCatalogYAML = `version: 2
environments:
  weighted:
    deployment_environment: {name: ci02}
    pools:
      - name: weighted-a
        subscriptions: {e2e: weighted-sub-a}
        region_mode: weighted
        regions: [westus3, centralus]
        resource_type: weighted-a
        slot_count: 1
        slot_assets:
          e2e_identities: {allocation: dedicated, provisioning_region: westus3, resource_group_prefix: msi-wa, resource_group_count: 1}
      - name: weighted-b
        subscriptions: {e2e: weighted-sub-b}
        region_mode: weighted
        regions: [westus3, centralus]
        resource_type: weighted-b
        slot_count: 1
        slot_assets:
          e2e_identities: {allocation: dedicated, provisioning_region: westus3, resource_group_prefix: msi-wb, resource_group_count: 1}
  runtime:
    deployment_environment: {name: prod}
    pools:
      - name: runtime-a
        subscriptions: {e2e: runtime-sub}
        region: uksouth
        region_mode: runtime-selected
        resource_type: runtime-a
        slot_count: 1
        slot_assets:
          e2e_identities: {allocation: dedicated, resource_group_prefix: msi-ra, resource_group_count: 1}
`

func TestNewPlanPoolSelector(t *testing.T) {
	t.Parallel()
	slotCatalog := loadCatalogFromYAML(t, selectorPlanCatalogYAML)

	for _, test := range []struct {
		name        string
		catalogYAML string
		environment string
		mutate      func(*PlanInput)
		wantPools   []string
		wantRegion  string
		wantErr     string
	}{
		{
			name:      "explicit empty selector selects every pool",
			mutate:    func(in *PlanInput) { in.PoolSelectorSet = true },
			wantPools: []string{"dev-a", "dev-b"},
		},
		{
			name:      "selector by label",
			mutate:    func(in *PlanInput) { in.PoolSelector = "slots.aro-hcp.azure.com/tier=gold" },
			wantPools: []string{"dev-a"},
		},
		{
			name:       "placement region alone keeps the legacy route and filters fixed pools",
			mutate:     func(in *PlanInput) { in.PlacementRegion = "eastus2" },
			wantPools:  []string{"dev-b"},
			wantRegion: "eastus2",
		},
		{
			name: "placement region and selector combine",
			mutate: func(in *PlanInput) {
				in.PoolSelector = "pool.name=dev-a"
				in.PlacementRegion = "eastus2"
			},
			wantErr: "no pool matching selector",
		},
		{
			name:      "legacy route is unchanged without selector inputs",
			mutate:    func(in *PlanInput) { in.AllowedLocations = []string{"eastus2"} },
			wantPools: []string{"dev-b"},
		},
		{
			name:    "explicit empty placement region",
			mutate:  func(in *PlanInput) { in.PlacementRegionSet = true },
			wantErr: "--placement-region must not be empty",
		},
		{
			name: "allowed subscriptions narrow the selector result",
			mutate: func(in *PlanInput) {
				in.PoolSelectorSet = true
				in.AllowedSubscriptions = []string{"dev-sub-b"}
			},
			wantPools: []string{"dev-b"},
		},
		{
			name: "allowed subscriptions with no matching pool",
			mutate: func(in *PlanInput) {
				in.PoolSelectorSet = true
				in.AllowedSubscriptions = []string{"prod-sub"}
			},
			wantErr: "has an allowed subscription",
		},
		{
			name: "allowed locations flag conflict even when empty",
			mutate: func(in *PlanInput) {
				in.PoolSelector = "pool.name=dev-a"
				in.AllowedLocationsSet = true
			},
			wantErr: "cannot be combined with --allowed-locations",
		},
		{
			name: "placement region conflicts with the location override",
			mutate: func(in *PlanInput) {
				in.PlacementRegion = "westus3"
				in.SelectedLocation = "eastus2"
			},
			wantErr: "conflicts with MULTISTAGE_PARAM_OVERRIDE_LOCATION",
		},
		{
			name: "placement region agreeing with the location override is accepted",
			mutate: func(in *PlanInput) {
				in.PoolSelectorSet = true
				in.PlacementRegion = "eastus2"
				in.SelectedLocation = "eastus2"
			},
			wantPools:  []string{"dev-b"},
			wantRegion: "eastus2",
		},
		{
			name: "location override still applies to the selector route",
			mutate: func(in *PlanInput) {
				in.PoolSelectorSet = true
				in.SelectedLocation = "eastus2"
			},
			wantPools:  []string{"dev-b"},
			wantRegion: "eastus2",
		},
		{
			name:        "weighted placement must be a declared region and bypasses the weights",
			catalogYAML: selectorPlanRegionModeCatalogYAML,
			environment: "weighted",
			mutate:      func(in *PlanInput) { in.PlacementRegion = "centralus" },
			wantPools:   []string{"weighted-a", "weighted-b"},
			wantRegion:  "centralus",
		},
		{
			name:        "weighted placement through the selector route",
			catalogYAML: selectorPlanRegionModeCatalogYAML,
			environment: "weighted",
			mutate: func(in *PlanInput) {
				in.PoolSelectorSet = true
				in.PlacementRegion = "centralus"
			},
			wantPools:  []string{"weighted-a", "weighted-b"},
			wantRegion: "centralus",
		},
		{
			name:        "weighted placement outside the declared regions",
			catalogYAML: selectorPlanRegionModeCatalogYAML,
			environment: "weighted",
			mutate:      func(in *PlanInput) { in.PlacementRegion = "australiaeast" },
			wantErr:     "is not allowed for weighted environment",
		},
		{
			name:        "runtime-selected placement is accepted as given",
			catalogYAML: selectorPlanRegionModeCatalogYAML,
			environment: "runtime",
			mutate:      func(in *PlanInput) { in.PlacementRegion = "eastus2" },
			wantPools:   []string{"runtime-a"},
			wantRegion:  "eastus2",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			testCatalog := slotCatalog
			if test.catalogYAML != "" {
				testCatalog = loadCatalogFromYAML(t, test.catalogYAML)
			}
			environment := test.environment
			if environment == "" {
				environment = "dev"
			}
			in := PlanInput{Catalog: testCatalog, Environment: environment}
			test.mutate(&in)
			plan, err := NewPlan(in)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("NewPlan error = %v, want containing %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("NewPlan: %v", err)
			}
			var got []string
			for _, pool := range plan.CandidatePools {
				got = append(got, pool.Name)
			}
			if !slices.Equal(got, test.wantPools) {
				t.Fatalf("candidate pools = %v, want %v", got, test.wantPools)
			}
			if plan.RegionSelection.RuntimeRegion != test.wantRegion {
				t.Fatalf("runtime region = %q, want %q", plan.RegionSelection.RuntimeRegion, test.wantRegion)
			}
		})
	}
}
