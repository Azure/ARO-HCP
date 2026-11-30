// Copyright 2025 Microsoft Corporation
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

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	yamlv3 "go.yaml.in/yaml/v3"
	"helm.sh/helm/v4/pkg/chart/common"
	"helm.sh/helm/v4/pkg/chart/common/util"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	"helm.sh/helm/v4/pkg/engine"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	"sigs.k8s.io/yaml"

	"github.com/Azure/ARO-Tools/config"
	"github.com/Azure/ARO-Tools/config/types"

	"github.com/Azure/ARO-HCP/tooling/helmtest/testrunner"
)

func TestMgmtScheduling(t *testing.T) {
	raw, err := os.ReadFile("../../config/rendered/dev/dev/westus3.yaml")
	require.NoError(t, err)
	for _, component := range []string{"mgmt-agent", "kube-applier"} {
		t.Run(component, func(t *testing.T) {
			componentDir := filepath.Join("../..", component)
			valuesPath := filepath.Join(componentDir, "values.yaml")
			valuesSource, err := os.ReadFile(valuesPath)
			require.NoError(t, err)
			var rawValues yamlv3.Node
			require.NoError(t, yamlv3.Unmarshal(valuesSource, &rawValues))

			for _, test := range []struct {
				name        string
				role        string
				tolerations []corev1.Toleration
				override    bool
			}{
				{
					name: "default infra", role: "infra",
					tolerations: []corev1.Toleration{{Key: "infra", Operator: corev1.TolerationOpEqual, Value: "true", Effect: corev1.TaintEffectNoSchedule}},
				},
				{
					name: "system override", role: "system", override: true,
					tolerations: []corev1.Toleration{{Key: "CriticalAddonsOnly", Operator: corev1.TolerationOpEqual, Value: "true", Effect: corev1.TaintEffectNoSchedule}},
				},
			} {
				t.Run(test.name, func(t *testing.T) {
					var cfg types.Configuration
					require.NoError(t, yaml.Unmarshal(raw, &cfg))
					if test.override {
						cfg = types.MergeConfiguration(cfg, map[string]any{
							"mgmt": map[string]any{"scheduling": map[string]any{
								"role": test.role,
							}},
						})
					}
					values, err := config.PreprocessFile(valuesPath, cfg)
					require.NoError(t, err)
					var overrides map[string]any
					require.NoError(t, yaml.Unmarshal(values, &overrides))
					chart, err := loader.Load(filepath.Join(componentDir, "deploy"))
					require.NoError(t, err)
					renderValues, err := util.ToRenderValues(chart, overrides, common.ReleaseOptions{
						Name: component, Namespace: component, IsInstall: true,
					}, nil)
					require.NoError(t, err)
					manifests, err := engine.Render(chart, renderValues)
					require.NoError(t, err)
					manifestPath := component + "/templates/deployment.yaml"
					require.Contains(t, manifests, manifestPath)
					var deployment appsv1.Deployment
					require.NoError(t, yaml.Unmarshal([]byte(manifests[manifestPath]), &deployment))
					pod := deployment.Spec.Template.Spec
					require.NotNil(t, pod.Affinity)
					require.NotNil(t, pod.Affinity.NodeAffinity)
					require.Equal(t, &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
						MatchExpressions: []corev1.NodeSelectorRequirement{{
							Key: "aro-hcp.azure.com/role", Operator: corev1.NodeSelectorOpIn, Values: []string{test.role},
						}},
					}}}, pod.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution)
					require.Equal(t, test.tolerations, pod.Tolerations)
					require.Len(t, pod.Tolerations, 1)
					if test.override {
						require.NotEqual(t, "infra", pod.Tolerations[0].Key)
					}
				})
			}
		})
	}
}

func TestHelmTemplate(t *testing.T) {
	testrunner.RunTestHelmTemplate(t, "settings.yaml")
}

func TestAuthenticationPolicyHeaders(t *testing.T) {
	for _, test := range []struct {
		component string
		template  string
		policy    string
	}{
		{component: "admin", template: "admin.httproute.yaml", policy: "Geneva Actions"},
		{component: "admin", template: "admin.virtualservice.yaml", policy: "Geneva Actions"},
		{component: "frontend", template: "frontend.virtualservice.yaml", policy: "ARM Policy"},
		{component: "sessiongate", template: "sessiongate.httproute.yaml", policy: "Session Gate"},
	} {
		t.Run(test.template, func(t *testing.T) {
			manifests, err := renderAuthenticationChart(t, test.component, true, "geneva-actions-app")
			require.NoError(t, err)
			var route struct {
				Kind string
				Spec struct {
					HTTP []struct {
						Headers struct {
							Request struct {
								Set map[string]string
								Add map[string]string
							}
						}
					}
					Rules []struct {
						Filters []struct {
							Type                  string
							RequestHeaderModifier struct {
								Set []struct{ Name, Value string }
								Add []struct{ Name, Value string }
							}
						}
					}
				}
			}
			require.NoError(t, yaml.Unmarshal([]byte(authenticationManifest(t, manifests, test.template)), &route))
			if route.Kind == "HTTPRoute" {
				require.Len(t, route.Spec.Rules, 1)
				require.Len(t, route.Spec.Rules[0].Filters, 1)
				filter := route.Spec.Rules[0].Filters[0]
				require.Equal(t, "RequestHeaderModifier", filter.Type)
				require.Empty(t, filter.RequestHeaderModifier.Add, "caller-controlled authentication policies must not survive routing")
				require.Len(t, filter.RequestHeaderModifier.Set, 1)
				require.Equal(t, "mise-inbound-policies-to-filter", filter.RequestHeaderModifier.Set[0].Name)
				require.Equal(t, test.policy, filter.RequestHeaderModifier.Set[0].Value)
			} else {
				require.Equal(t, "VirtualService", route.Kind)
				require.Len(t, route.Spec.HTTP, 1)
				headers := route.Spec.HTTP[0].Headers.Request
				require.Empty(t, headers.Add, "caller-controlled authentication policies must not survive routing")
				require.Equal(t, map[string]string{"mise-inbound-policies-to-filter": test.policy}, headers.Set)
			}
		})
	}
}

func TestAdminAuthentication(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		name := "MISE disabled"
		if enabled {
			name = "MISE enabled"
		}
		t.Run(name, func(t *testing.T) {
			manifests, err := renderAuthenticationChart(t, "admin", enabled, "geneva-actions-app")
			require.NoError(t, err)
			requestAuth := authenticationManifest(t, manifests, "admin.requestauthentication.yaml")
			authorization := authenticationManifest(t, manifests, "admin.authorizationpolicy.yaml")
			extAuth := authenticationManifest(t, manifests, "ext-authz.authorizationpolicy.yaml")
			if !enabled {
				require.Empty(t, strings.TrimSpace(requestAuth))
				require.Empty(t, strings.TrimSpace(authorization))
				require.Empty(t, strings.TrimSpace(extAuth))
				return
			}

			selector := map[string]any{"matchLabels": map[string]any{"app": "admin-api"}}
			var authentication struct{ Spec map[string]any }
			require.NoError(t, yaml.Unmarshal([]byte(requestAuth), &authentication))
			require.Equal(t, map[string]any{
				"selector": selector,
				"jwtRules": []any{map[string]any{
					"issuer":               "https://sts.windows.net/geneva-actions-tenant/",
					"jwksUri":              "https://login.microsoftonline.com/geneva-actions-tenant/discovery/v2.0/keys",
					"audiences":            []any{"https://management.azure.com"},
					"forwardOriginalToken": true,
				}},
			}, authentication.Spec)

			var policy struct{ Spec map[string]any }
			require.NoError(t, yaml.Unmarshal([]byte(authorization), &policy))
			require.Equal(t, map[string]any{
				"selector": selector,
				"action":   "ALLOW",
				"rules": []any{
					map[string]any{
						"from": []any{map[string]any{"source": map[string]any{
							"namespaces":        []any{"aks-istio-ingress"},
							"requestPrincipals": []any{"https://sts.windows.net/geneva-actions-tenant/*"},
						}}},
						"to": []any{map[string]any{"operation": map[string]any{"ports": []any{"8443"}}}},
						"when": []any{map[string]any{
							"key":    "request.auth.claims[appid]",
							"values": []any{"geneva-actions-app"},
						}},
					},
					map[string]any{"to": []any{map[string]any{"operation": map[string]any{
						"ports":   []any{"8444"},
						"methods": []any{"GET"},
						"paths":   []any{"/metrics", "/healthz/live", "/healthz/ready"},
					}}}},
				},
			}, policy.Spec, "administrative access must require a verified Geneva Actions caller; probe access must stay on the metrics port")
			require.NoError(t, yaml.Unmarshal([]byte(extAuth), &policy))
			require.Equal(t, map[string]any{
				"selector": selector,
				"action":   "CUSTOM",
				"provider": map[string]any{"name": "ext-authz"},
				"rules": []any{map[string]any{"to": []any{map[string]any{"operation": map[string]any{
					"ports":    []any{"8443"},
					"paths":    []any{"/*"},
					"notPaths": []any{"/metrics"},
				}}}}},
			}, policy.Spec, "MISE must still validate administrative traffic without blocking health probes")
		})
	}

	t.Run("missing Geneva Actions application ID", func(t *testing.T) {
		_, err := renderAuthenticationChart(t, "admin", true, "")
		require.ErrorContains(t, err, "Geneva Actions application ID is required when MISE is enabled")
	})
}

func renderAuthenticationChart(t *testing.T, component string, enabled bool, applicationID string) (map[string]string, error) {
	t.Helper()
	raw, err := os.ReadFile("../../config/rendered/dev/dev/westus3.yaml")
	require.NoError(t, err)
	var cfg types.Configuration
	require.NoError(t, yaml.Unmarshal(raw, &cfg))
	cfg = types.MergeConfiguration(cfg, map[string]any{"mise": map[string]any{"deploy": enabled}})
	componentDir := filepath.Join("../..", component)
	values, err := config.PreprocessFile(filepath.Join(componentDir, "values.yaml"), cfg)
	require.NoError(t, err)
	values = []byte(strings.ReplaceAll(string(values), "__genevaActionsAppId__", applicationID))
	values = []byte(strings.ReplaceAll(string(values), "__genevaActionsTenantId__", "geneva-actions-tenant"))
	var overrides map[string]any
	require.NoError(t, yaml.Unmarshal(values, &overrides))
	chart, err := loader.Load(filepath.Join(componentDir, "deploy"))
	require.NoError(t, err)
	renderValues, err := util.ToRenderValues(chart, overrides, common.ReleaseOptions{
		Name: component, Namespace: component, IsInstall: true,
	}, nil)
	require.NoError(t, err)
	return engine.Render(chart, renderValues)
}

func authenticationManifest(t *testing.T, manifests map[string]string, template string) string {
	t.Helper()
	for path, manifest := range manifests {
		if strings.HasSuffix(path, "/templates/"+template) {
			return manifest
		}
	}
	t.Fatalf("rendered chart is missing template %s", template)
	return ""
}

func TestACRValues(t *testing.T) {
	testrunner.RunTestACRValues(t, "settings.yaml")
}

func TestNodeRolloutConfig(t *testing.T) {
	testrunner.RunTestNodeRolloutConfig(t, "settings.yaml")
}

func TestShoeboxForwardUsesMDSDCompatibleTimestamp(t *testing.T) {
	fixture, err := os.ReadFile("../../observability/arobit/testdata/zz_fixture_TestHelmTemplate_helmtest_mdsd_and_kusto_enabled_mgmt.yaml")
	if err != nil {
		t.Fatalf("failed to read Arobit management fixture: %v", err)
	}

	output := string(fixture)
	aliasIndex := strings.Index(output, "Alias           forward.shoebox")
	if aliasIndex == -1 {
		t.Fatal("Arobit management fixture does not contain the Shoebox Forward output")
	}

	output = output[aliasIndex:]
	blockEnd := strings.Index(output, "\n\n")
	if blockEnd != -1 {
		output = output[:blockEnd]
	}

	if !strings.Contains(output, "Retain_Metadata_In_Forward_Mode false") {
		t.Fatal("Shoebox Forward output must disable metadata retention for MDSD timestamp compatibility")
	}
}

func TestArobitWatsonMDSDSocketConfiguration(t *testing.T) {
	for _, test := range []struct {
		name           string
		fixture        string
		mdsdRolePrefix string
	}{
		{
			name:           "management",
			fixture:        "../../observability/arobit/testdata/zz_fixture_TestHelmTemplate_helmtest_mdsd_and_kusto_enabled_mgmt.yaml",
			mdsdRolePrefix: "/var/run/mdsd/",
		},
		{
			name:           "service",
			fixture:        "../../observability/arobit/testdata/zz_fixture_TestHelmTemplate_helmtest_mdsd_and_kusto_enabled_svc.yaml",
			mdsdRolePrefix: "/var/run/mdsd/asa/",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture, err := os.ReadFile(test.fixture)
			require.NoError(t, err)

			output := string(fixture)
			require.Contains(t, output, "MDSD_ROLE_PREFIX\n              value: \""+test.mdsdRolePrefix+"\"")
			require.NotContains(t, output, "MDSD_OPTION")
		})
	}
}
