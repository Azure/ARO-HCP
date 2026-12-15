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

package internal

import (
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Azure/ARO-Tools/config"
	"github.com/Azure/ARO-Tools/config/ev2config"
	configtypes "github.com/Azure/ARO-Tools/config/types"
)

func TestInfrastructureIdentityResourceGroupSchema(t *testing.T) {
	provider, err := config.NewConfigProvider(filepath.Join(repoRootDir, "config/config.yaml"))
	require.NoError(t, err)
	ev2, err := ev2config.ResolveConfig("public", "westus3")
	require.NoError(t, err)
	resolver, err := provider.GetResolver(&config.ConfigReplacements{
		CloudReplacement:       "dev",
		EnvironmentReplacement: "pers",
		RegionReplacement:      "westus3",
		RegionShortReplacement: "usw3",
		StampReplacement:       "1",
		Ev2Config:              ev2,
	})
	require.NoError(t, err)
	baseline, err := resolver.GetRegionConfiguration("westus3")
	require.NoError(t, err)
	require.NoError(t, resolver.ValidateSchema(baseline))
	encoded, err := json.Marshal(baseline)
	require.NoError(t, err)

	for _, field := range []string{"serviceResourceGroup", "managementResourceGroups"} {
		for _, test := range []struct {
			name  string
			value any
			valid bool
		}{
			{name: "one character", value: "a", valid: true},
			{name: "allowed punctuation", value: "AZaz09_rg.(bundle)-", valid: true},
			{name: "maximum length", value: strings.Repeat("a", 90), valid: true},
			{name: "empty leased name", value: ""},
			{name: "too long", value: strings.Repeat("a", 91)},
			{name: "trailing period", value: "rg."},
			{name: "only period", value: "."},
			{name: "quote", value: "bad'rg"},
			{name: "backslash", value: `bad\rg`},
			{name: "slash", value: "bad/rg"},
			{name: "space", value: "bad rg"},
			{name: "newline", value: "rg\n"},
			{name: "mapping delimiter", value: "rg,other"},
			{name: "non-string", value: 123},
		} {
			t.Run(field+"/"+test.name, func(t *testing.T) {
				var mutated configtypes.Configuration
				require.NoError(t, json.Unmarshal(encoded, &mutated))
				identities := map[string]any{
					"useLeased":                  true,
					"serviceResourceGroup":       "service-rg",
					"serviceAksIdentityName":     "service-aks",
					"managementResourceGroups":   "1=management-rg",
					"managementAksIdentityNames": "1=management-aks,2=management-aks-two",
				}
				value := test.value
				if field == "managementResourceGroups" {
					if name, ok := value.(string); ok {
						value = "1=management-rg,2=" + name
					}
				}
				identities[field] = value
				mutated["infrastructureIdentities"] = identities
				err := resolver.ValidateSchema(mutated)
				if test.valid {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
			})
		}
	}
}

func loadBillingSchemaTestConfig(t *testing.T) (config.ConfigResolver, configtypes.Configuration) {
	t.Helper()

	provider, err := config.NewConfigProvider(filepath.Join(repoRootDir, "config/config.yaml"))
	require.NoError(t, err)
	ev2, err := ev2config.ResolveConfig("public", "westus3")
	require.NoError(t, err)
	resolver, err := provider.GetResolver(&config.ConfigReplacements{
		CloudReplacement:       "dev",
		EnvironmentReplacement: "pers",
		RegionReplacement:      "westus3",
		RegionShortReplacement: "usw3",
		StampReplacement:       "1",
		Ev2Config:              ev2,
	})
	require.NoError(t, err)
	baseline, err := resolver.GetRegionConfiguration("westus3")
	require.NoError(t, err)
	return resolver, baseline
}

func TestBillingKustoLocationSchema(t *testing.T) {
	resolver, baseline := loadBillingSchemaTestConfig(t)
	kusto, err := baseline.GetByPath("billing.kusto")
	require.NoError(t, err)
	billingKusto := kusto.(map[string]any)

	delete(billingKusto, "location")
	require.NoError(t, resolver.ValidateSchema(baseline), "billing Kusto location must remain optional")

	billingKusto["location"] = "uksouth"
	require.NoError(t, resolver.ValidateSchema(baseline), "billing Kusto location can differ from the rollout region")

	billingKusto["location"] = ""
	require.ErrorContains(t, resolver.ValidateSchema(baseline), "/billing/kusto/location", "billing Kusto location cannot be empty")

	billingKusto["location"] = 123
	require.ErrorContains(t, resolver.ValidateSchema(baseline), "/billing/kusto/location", "billing Kusto location must be a string")
}

func TestBillingBCDRSchema(t *testing.T) {
	resolver, baseline := loadBillingSchemaTestConfig(t)
	billing, ok := baseline["billing"].(map[string]any)
	require.True(t, ok, "resolved config must contain billing settings")
	delete(billing, "bcdr")
	require.NoError(t, resolver.ValidateSchema(baseline), "billing.bcdr may be omitted")

	validate := func(block any) error {
		cfg := maps.Clone(baseline)
		settings := maps.Clone(billing)
		settings["bcdr"] = block
		cfg["billing"] = settings
		return resolver.ValidateSchema(cfg)
	}
	valid := map[string]any{
		"clusterName":           "examplebcdr",
		"resourceGroup":         "example-kusto-rg",
		"location":              "eastus2",
		"eventHubNamespace":     "example-events",
		"eventHubResourceGroup": "example-events-rg",
	}
	require.NoError(t, validate(valid), "a complete billing.bcdr block must be valid")
	for _, invalid := range []any{nil, "not an object", map[string]any{}} {
		require.ErrorContains(t, validate(invalid), "/billing/bcdr", "invalid billing.bcdr block: %#v", invalid)
	}

	t.Run("unknown key", func(t *testing.T) {
		block := maps.Clone(valid)
		block["locaton"] = block["location"]
		require.ErrorContains(t, validate(block), "locaton")
	})
	for field := range valid {
		t.Run(field, func(t *testing.T) {
			block := maps.Clone(valid)
			delete(block, field)
			require.ErrorContains(t, validate(block), field, "field must be required")

			for _, invalid := range []any{"", 123, nil} {
				block[field] = invalid
				require.ErrorContains(t, validate(block), "/billing/bcdr/"+field, "invalid field value: %#v", invalid)
			}
		})
	}
}

func TestKustoClusterIdentity(t *testing.T) {
	configDir := filepath.Join(repoRootDir, "config")
	data, err := configtypes.MergeRawConfigurationFiles(configDir, []string{
		filepath.Join(configDir, "config.yaml"),
		filepath.Join(configDir, "config.msft.clouds-overlay.yaml"),
	})
	require.NoError(t, err)
	provider, err := config.NewConfigProviderFromData(data, configDir)
	require.NoError(t, err)

	for _, test := range []struct {
		cloud       string
		environment string
		region      string
		kustoName   string
	}{
		{cloud: "public", environment: "int", region: "westus3", kustoName: "hcp-int-us"},
		{cloud: "public", environment: "prod", region: "uksouth", kustoName: "hcp-prod-uk"},
		{cloud: "public", environment: "prod", region: "westeurope", kustoName: "hcp-prod-eu"},
		{cloud: "public", environment: "prod", region: "eastus2", kustoName: "hcp-prod-us"},
		{cloud: "public", environment: "prod", region: "eastus2euap", kustoName: "hcp-prod-usc"},
		{cloud: "public", environment: "prod", region: "australiaeast", kustoName: "hcp-prod-au"},
		{cloud: "public", environment: "prod", region: "brazilsouth", kustoName: "hcp-prod-br"},
		{cloud: "public", environment: "prod", region: "canadacentral", kustoName: "hcp-prod-ca"},
		{cloud: "public", environment: "prod", region: "centralindia", kustoName: "hcp-prod-in"},
		{cloud: "public", environment: "prod", region: "switzerlandnorth", kustoName: "hcp-prod-ch-2"},
		{cloud: "public", environment: "stg", region: "uksouth", kustoName: "hcp-stg-uk-2"},
		{cloud: "public", environment: "stg", region: "westus3", kustoName: "hcp-stg-us-1"},
		{cloud: "dev", environment: "pers", region: "westus3", kustoName: "hcp-dev-us-2"},
	} {
		t.Run(test.cloud+"/"+test.environment+"/"+test.region, func(t *testing.T) {
			ev2, err := ev2config.ResolveConfig("public", test.region)
			require.NoError(t, err)
			value, err := ev2.GetByPath("regionShortName")
			require.NoError(t, err)
			regionShort, ok := value.(string)
			require.True(t, ok, "EV2 regionShortName must be a string")
			resolver, err := provider.GetResolver(&config.ConfigReplacements{
				CloudReplacement:       test.cloud,
				EnvironmentReplacement: test.environment,
				RegionReplacement:      test.region,
				RegionShortReplacement: regionShort,
				StampReplacement:       "1",
				Ev2Config:              ev2,
			})
			require.NoError(t, err)
			resolved, err := resolver.GetRegionConfiguration(test.region)
			require.NoError(t, err)

			for path, want := range map[string]string{
				"kusto.kustoName":                      test.kustoName,
				"kusto.serviceLogsDatabase":            "ServiceLogs",
				"kusto.hostedControlPlaneLogsDatabase": "HostedControlPlaneLogs",
				"kusto.allAroHcpLogsDatabase":          "AllAroHcpLogs",
				"kusto.monitoringEventsDatabase":       "MonitoringEvents",
			} {
				got, err := resolved.GetByPath(path)
				require.NoError(t, err)
				require.Equal(t, want, got, path)
			}
		})
	}
}

func TestSystemPoolOnlyConfigSchema(t *testing.T) {
	provider, err := config.NewConfigProvider(filepath.Join(repoRootDir, "config/config.yaml"))
	require.NoError(t, err)

	for _, environment := range []string{"ci00", "ci01", "ci02", "pers"} {
		t.Run(environment, func(t *testing.T) {
			region, regionShort := "centralus", "cus"
			if environment == "pers" {
				region, regionShort = "westus3", "usw3"
			}
			ev2, err := ev2config.ResolveConfig("public", region)
			require.NoError(t, err)
			resolver, err := provider.GetResolver(&config.ConfigReplacements{
				CloudReplacement:       "dev",
				EnvironmentReplacement: environment,
				RegionReplacement:      region,
				RegionShortReplacement: regionShort,
				StampReplacement:       "1",
				Ev2Config:              ev2,
			})
			require.NoError(t, err)
			baseline, err := resolver.GetRegionConfiguration(region)
			require.NoError(t, err)
			require.NoError(t, resolver.ValidateSchema(baseline), "resolved baseline must pass before mutations")
			require.Equal(t, "Public", baseline["cloud"], "CEL sees the Azure cloud, not the dev config context")
			require.Equal(t, environment, baseline["environmentName"])

			value, err := baseline.GetByPath("svc.aks.systemPoolOnly")
			require.NoError(t, err)
			require.Equal(t, true, value)
			provenance, err := resolver.ValueProvenance(region, "svc.aks.systemPoolOnly")
			require.NoError(t, err)
			require.True(t, provenance.DefaultSet)
			require.Equal(t, false, provenance.Default, "system-pool-only must be opt-in")
			wantSystemPool := map[string]string{
				"svc.aks.systemAgentPool.minCount": "3",
				"svc.aks.systemAgentPool.maxCount": "5",
				"svc.aks.systemAgentPool.vmSize":   "Standard_D4ds_v6",
			}
			if environment == "pers" {
				wantSystemPool["svc.aks.systemAgentPool.vmSize"] = "Standard_D4ds_v5"
				wantSystemPool["svc.aks.systemAgentPool.osDiskSizeGB"] = "64"
			}
			for path, want := range wantSystemPool {
				value, err := baseline.GetByPath(path)
				require.NoError(t, err)
				require.Equal(t, want, fmt.Sprint(value), path)
			}

			encoded, err := json.Marshal(baseline)
			require.NoError(t, err)
			for _, test := range []struct {
				name        string
				cluster     string
				value       any
				remove      bool
				environment string
				wantError   string
			}{
				{name: "service disabled", cluster: "svc", value: false},
				{name: "service omitted", cluster: "svc", remove: true},
				{name: "service enabled ci00", cluster: "svc", value: true, environment: "ci00"},
				{name: "service enabled ci01", cluster: "svc", value: true, environment: "ci01"},
				{name: "service enabled pers", cluster: "svc", value: true, environment: "pers"},
				{name: "service enabled ci02", cluster: "svc", value: true, environment: "ci02"},
				{name: "service enabled ci03", cluster: "svc", value: true, environment: "ci03", wantError: "svc.aks.systemPoolOnly is supported only in ci00, ci01, ci02 and pers"},
				{name: "service enabled prod", cluster: "svc", value: true, environment: "prod", wantError: "svc.aks.systemPoolOnly is supported only in ci00, ci01, ci02 and pers"},
				{name: "service string rejected", cluster: "svc", value: "true", wantError: "at '/svc/aks/systemPoolOnly': got string, want boolean"},
				{name: "management disabled", cluster: "mgmt", value: false},
				{name: "management omitted", cluster: "mgmt", remove: true},
				{name: "management enabled", cluster: "mgmt", value: true, wantError: "systemPoolOnly is not supported for management clusters"},
			} {
				t.Run(test.name, func(t *testing.T) {
					// Deep-copy so mutations cannot change another case's baseline.
					var mutated configtypes.Configuration
					require.NoError(t, json.Unmarshal(encoded, &mutated))
					aks, err := mutated.GetByPath(test.cluster + ".aks")
					require.NoError(t, err)
					if test.remove {
						delete(aks.(map[string]any), "systemPoolOnly")
					} else {
						aks.(map[string]any)["systemPoolOnly"] = test.value
					}
					if test.environment != "" {
						mutated["environmentName"] = test.environment
					}
					err = resolver.ValidateSchema(mutated)
					if test.wantError == "" {
						require.NoError(t, err)
					} else {
						require.ErrorContains(t, err, test.wantError)
					}
				})
			}
		})
	}
}

func TestMgmtSchedulingConfigSchema(t *testing.T) {
	provider, err := config.NewConfigProvider(filepath.Join(repoRootDir, "config/config.yaml"))
	require.NoError(t, err)
	ev2, err := ev2config.ResolveConfig("public", "westus3")
	require.NoError(t, err)
	resolver, err := provider.GetResolver(&config.ConfigReplacements{
		CloudReplacement:       "dev",
		EnvironmentReplacement: "pers",
		RegionReplacement:      "westus3",
		RegionShortReplacement: "usw3",
		StampReplacement:       "1",
		Ev2Config:              ev2,
	})
	require.NoError(t, err)
	baseline, err := resolver.GetRegionConfiguration("westus3")
	require.NoError(t, err)
	require.NoError(t, resolver.ValidateSchema(baseline))
	baselineJSON, err := json.Marshal(baseline)
	require.NoError(t, err)

	for _, test := range []struct {
		name      string
		mutate    func(map[string]any)
		wantError bool
	}{
		{name: "default infra", mutate: func(scheduling map[string]any) {
			require.Equal(t, "infra", scheduling["role"])
			require.Len(t, scheduling, 1)
		}},
		{name: "system override", mutate: func(scheduling map[string]any) {
			scheduling["role"] = "system"
		}},
		{name: "missing role", wantError: true, mutate: func(scheduling map[string]any) { delete(scheduling, "role") }},
		{name: "empty role", wantError: true, mutate: func(scheduling map[string]any) { scheduling["role"] = "" }},
		{name: "invalid role", wantError: true, mutate: func(scheduling map[string]any) { scheduling["role"] = "worker" }},
		{name: "invalid role type", wantError: true, mutate: func(scheduling map[string]any) { scheduling["role"] = true }},
		{name: "unknown scheduling field", wantError: true, mutate: func(scheduling map[string]any) { scheduling["unknown"] = true }},
		{name: "legacy tolerations list", wantError: true, mutate: func(scheduling map[string]any) { scheduling["tolerations"] = []any{} }},
		{name: "removed operator", wantError: true, mutate: func(scheduling map[string]any) { scheduling["tolerationOperator"] = "Equal" }},
		{name: "removed value", wantError: true, mutate: func(scheduling map[string]any) {
			scheduling["tolerationValue"] = "true"
		}},
		{name: "removed effect", wantError: true, mutate: func(scheduling map[string]any) {
			scheduling["tolerationEffect"] = "NoSchedule"
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var mutated configtypes.Configuration
			require.NoError(t, json.Unmarshal(baselineJSON, &mutated))
			test.mutate(mutated["mgmt"].(map[string]any)["scheduling"].(map[string]any))
			err := resolver.ValidateSchema(mutated)
			if test.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestAdditionalIngressRulesSchema(t *testing.T) {
	provider, err := config.NewConfigProvider(filepath.Join(repoRootDir, "config/config.yaml"))
	require.NoError(t, err)
	replacements, err := ev2config.ResolveConfig("public", "westus3")
	require.NoError(t, err)
	resolver, err := provider.GetResolver(&config.ConfigReplacements{
		CloudReplacement: "dev", EnvironmentReplacement: "pers",
		RegionReplacement: "westus3", RegionShortReplacement: "usw3",
		StampReplacement: "1", Ev2Config: replacements,
	})
	require.NoError(t, err)
	baseline, err := resolver.GetRegionConfiguration("westus3")
	require.NoError(t, err)
	encoded, err := json.Marshal(baseline)
	require.NoError(t, err)
	for _, tc := range []struct {
		name  string
		value string
		valid bool
	}{
		{"empty", "", true},
		{"CI worker", "allow-istio-ingress=1000:Tcp:192.0.2.37:*:443", true},
		{"multiple", "https=1000:Tcp:192.0.2.0/24:*:443,dns=1001:Udp:VirtualNetwork:10.0.0.4:53", true},
		{"port range", "workers=1010:Tcp:10.0.0.0/8:*:8000-8080", true},
		{"apostrophe", "developer's-access=1000:Tcp:192.0.2.37:*:443", false},
		{"backslash", `developer\access=1000:Tcp:192.0.2.37:*:443`, false},
		{"missing field", "https=1000:Tcp:192.0.2.37:443", false},
		{"trailing comma", "https=1000:Tcp:192.0.2.37:*:443,", false},
		{"IPv6 delimiter", "https=1000:Tcp:2001:db8::1:*:443", false},
		{"newline", "https=1000:Tcp:192.0.2.37:*:443\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mutated configtypes.Configuration
			require.NoError(t, json.Unmarshal(encoded, &mutated))
			svc := mutated["svc"].(map[string]any)
			svc["aks"].(map[string]any)["additionalIngressRules"] = tc.value
			err := resolver.ValidateSchema(mutated)
			if tc.valid {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
		})
	}
}
