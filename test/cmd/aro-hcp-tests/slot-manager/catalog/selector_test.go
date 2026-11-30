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

package catalog

import (
	"slices"
	"strings"
	"testing"
)

const selectorCatalogYAML = `version: 2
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
          slots.aro-hcp.azure.com/capz: "true"
        slot_assets:
          e2e_identities: {allocation: dedicated, resource_group_prefix: msi-a, resource_group_count: 1}
      - name: dev-b
        subscriptions: {e2e: dev-sub-b}
        region: eastus2
        resource_type: dev-b
        slot_count: 1
        labels:
          slots.aro-hcp.azure.com/tier: silver
        slot_assets:
          e2e_identities: {allocation: dedicated, resource_group_prefix: msi-b, resource_group_count: 1}
      - name: dev-c
        subscriptions: {e2e: dev-sub-c}
        region: westus3
        resource_type: dev-c
        slot_count: 1
        slot_assets:
          e2e_identities: {allocation: dedicated, resource_group_prefix: msi-c, resource_group_count: 1}
  prod:
    deployment_environment: {name: prod}
    pools:
      - name: prod-a
        subscriptions: {e2e: prod-sub-a}
        region: uksouth
        region_mode: runtime-selected
        resource_type: prod-a
        slot_count: 1
        slot_assets:
          e2e_identities: {allocation: dedicated, resource_group_prefix: msi-pa, resource_group_count: 1}
      - name: prod-b
        subscriptions: {e2e: prod-sub-b}
        region: westus3
        region_mode: runtime-selected
        resource_type: prod-b
        slot_count: 1
        slot_assets:
          e2e_identities: {allocation: dedicated, resource_group_prefix: msi-pb, resource_group_count: 1}
`

func poolNames(pools []Pool) []string {
	names := make([]string, 0, len(pools))
	for _, pool := range pools {
		names = append(names, pool.Name)
	}
	return names
}

func TestSelectPools(t *testing.T) {
	t.Parallel()
	catalog := loadCatalogFromYAML(t, selectorCatalogYAML)

	for _, test := range []struct {
		name        string
		environment string
		expression  string
		placement   string
		want        []string
		wantErr     string
	}{
		{name: "empty selector selects all in catalog order", environment: "dev", want: []string{"dev-a", "dev-b", "dev-c"}},
		{name: "pool name", environment: "dev", expression: "pool.name=dev-b", want: []string{"dev-b"}},
		{name: "custom label", environment: "dev", expression: "slots.aro-hcp.azure.com/tier=gold", want: []string{"dev-a"}},
		{name: "existence is not supported", environment: "dev", expression: "slots.aro-hcp.azure.com/tier", wantErr: `only key=value equality is supported`},
		{name: "existence negation is not supported", environment: "dev", expression: "!slots.aro-hcp.azure.com/tier", wantErr: `only key=value equality is supported`},
		{name: "not equals is not supported", environment: "dev", expression: "slots.aro-hcp.azure.com/tier!=gold", wantErr: `only key=value equality is supported`},
		{name: "requirements are ANDed", environment: "dev", expression: "slots.aro-hcp.azure.com/tier=gold,slots.aro-hcp.azure.com/capz=true", want: []string{"dev-a"}},
		{name: "requirement order does not matter", environment: "dev", expression: "pool.name=dev-a,slots.aro-hcp.azure.com/tier=gold", want: []string{"dev-a"}},
		{name: "placement filters fixed environment", environment: "dev", placement: "westus3", want: []string{"dev-a", "dev-c"}},
		{name: "placement combines with selector", environment: "dev", expression: "pool.name=dev-b", placement: "eastus2", want: []string{"dev-b"}},
		{name: "placement ignored for runtime-selected pool regions", environment: "prod", placement: "eastus2", want: []string{"prod-a", "prod-b"}},
		{name: "selector is scoped to the environment", environment: "prod", expression: "pool.name=dev-a", wantErr: "no pool found"},
		{name: "unknown key", environment: "dev", expression: "slots.aro-hcp.azure.com/nope=1", wantErr: `unknown key "slots.aro-hcp.azure.com/nope"`},
		{name: "unknown environment", environment: "nope", wantErr: `unknown environment "nope"`},
		{name: "malformed expression", environment: "dev", expression: "pool.name in (", wantErr: "pool selector"},
		{name: "set membership is not supported", environment: "dev", expression: "pool.name in (dev-a,dev-b)", wantErr: `only key=value equality is supported`},
		{name: "greater than is not supported", environment: "dev", expression: "slots.aro-hcp.azure.com/tier>1", wantErr: `only key=value equality is supported`},
		{name: "no match", environment: "dev", expression: "pool.name=dev-z", wantErr: "no pool found"},
		{name: "placement without pool", environment: "dev", expression: "pool.name=dev-b", placement: "westus3", wantErr: `is placed in "westus3"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			pools, err := catalog.SelectPools(test.environment, test.expression, test.placement)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("SelectPools error = %v, want containing %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("SelectPools: %v", err)
			}
			if got := poolNames(pools); !slices.Equal(got, test.want) {
				t.Fatalf("SelectPools = %v, want %v", got, test.want)
			}
		})
	}
}

func TestPoolLabelValidation(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		label   string
		wantErr string
	}{
		{name: "missing prefix", label: "tier: gold", wantErr: "must use prefix"},
		{name: "cannot override pool.name", label: "pool.name: x", wantErr: "must use prefix"},
		{name: "invalid value", label: "slots.aro-hcp.azure.com/tier: not valid!", wantErr: "slots.aro-hcp.azure.com/tier"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			input := strings.Replace(selectorCatalogYAML, "slots.aro-hcp.azure.com/tier: silver", test.label, 1)
			_, err := loadCatalogFromYAMLWithError(t, input)
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("load error = %v, want containing %q", err, test.wantErr)
			}
		})
	}
}

// Every shipped pool names its consumer: callers select pools by this label.
func TestShippedCatalogPoolsDeclareConsumer(t *testing.T) {
	t.Parallel()
	catalog, err := LoadCatalog("")
	if err != nil {
		t.Fatalf("loading shipped catalog: %v", err)
	}
	for environment, config := range catalog.Environments {
		for _, pool := range config.Pools {
			if pool.Labels["slots.aro-hcp.azure.com/consumer"] == "" {
				t.Errorf("environment %q pool %q has no consumer label", environment, pool.Name)
			}
		}
	}
}
