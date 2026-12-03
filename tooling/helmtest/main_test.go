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
	"encoding/json"
	"io"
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
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"

	"sigs.k8s.io/yaml"

	"github.com/Azure/ARO-Tools/config"
	"github.com/Azure/ARO-Tools/config/ev2config"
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

func TestAdminReadOnlyIsolation(t *testing.T) {
	raw, err := os.ReadFile("../../config/rendered/dev/dev/westus3.yaml")
	require.NoError(t, err)
	for _, mise := range []bool{false, true} {
		name := "default"
		if mise {
			name = "mise-and-audit"
		}
		t.Run(name, func(t *testing.T) {
			var cfg types.Configuration
			require.NoError(t, yaml.Unmarshal(raw, &cfg))
			cfg = types.MergeConfiguration(cfg, map[string]any{
				"mise": map[string]any{"deploy": mise},
				"adminApi": map[string]any{
					"audit": map[string]any{"connectSocket": mise},
					"image": map[string]any{"digest": "sha256:" + strings.Repeat("a", 64)},
				},
			})
			source, err := config.PreprocessFile("../../admin/values.yaml", cfg)
			require.NoError(t, err)
			var overrides map[string]any
			require.NoError(t, yaml.Unmarshal(source, &overrides))
			chart, err := loader.Load("../../admin/deploy")
			require.NoError(t, err)
			render := func(values map[string]any) (map[string]string, error) {
				renderValues, err := util.ToRenderValues(chart, values, common.ReleaseOptions{
					Name: "admin-api", Namespace: "aro-hcp-admin-api", IsInstall: true,
				}, nil)
				if err != nil {
					return nil, err
				}
				return engine.Render(chart, renderValues)
			}
			manifests, err := render(overrides)
			require.NoError(t, err)
			objects := map[string]*unstructured.Unstructured{}
			for path, manifest := range manifests {
				decoder := utilyaml.NewYAMLOrJSONDecoder(strings.NewReader(manifest), 4096)
				for {
					var object unstructured.Unstructured
					err := decoder.Decode(&object.Object)
					if err == io.EOF {
						break
					}
					require.NoError(t, err, path)
					if len(object.Object) == 0 {
						continue
					}
					key := object.GetKind() + "/" + object.GetName()
					require.NotContains(t, objects, key, "objects must not alias each other")
					objects[key] = &object
				}
			}
			get := func(kind, name string) *unstructured.Unstructured {
				key := kind + "/" + name
				require.Contains(t, objects, key)
				return objects[key]
			}
			var writer, reader appsv1.Deployment
			require.NoError(t, fromUnstructured(get("Deployment", "admin-api"), &writer))
			require.NoError(t, fromUnstructured(get("Deployment", "admin-api-readonly"), &reader))
			require.Equal(t, writer.Spec.Replicas, reader.Spec.Replicas)
			require.Equal(t, writer.Spec.Template.Spec.Containers[0].Image, reader.Spec.Template.Spec.Containers[0].Image)
			require.True(t, strings.HasSuffix(reader.Spec.Template.Spec.Containers[0].Image, "@sha256:"+strings.Repeat("a", 64)))
			require.Equal(t, "admin-api", writer.Spec.Template.Spec.ServiceAccountName)
			require.Equal(t, "admin-api-readonly", reader.Spec.Template.Spec.ServiceAccountName)
			require.NotEmpty(t, writer.Spec.Template.Annotations["checksum/fpa-spc"])
			require.NotContains(t, reader.Spec.Template.Annotations, "checksum/fpa-spc")
			for _, deployment := range []*appsv1.Deployment{&writer, &reader} {
				pod := deployment.Spec.Template.Spec
				require.Len(t, pod.Containers, 1)
				require.Empty(t, pod.InitContainers)
				container := pod.Containers[0]
				mode := "readwrite"
				if deployment == &reader {
					mode = "readonly"
				}
				require.Contains(t, container.Args, "--mode="+mode)
				require.Equal(t, "true", deployment.Spec.Template.Labels["azure.workload.identity/use"])
				require.Equal(t, writer.Spec.Template.Spec.Containers[0].Resources, container.Resources)
				require.Equal(t, "/healthz/live", container.LivenessProbe.HTTPGet.Path)
				require.Equal(t, "/healthz/ready", container.ReadinessProbe.HTTPGet.Path)
				require.Equal(t, int32(8444), container.ReadinessProbe.HTTPGet.Port.IntVal)
				require.False(t, *container.SecurityContext.AllowPrivilegeEscalation)
				require.True(t, *container.SecurityContext.RunAsNonRoot)
				for _, constraint := range pod.TopologySpreadConstraints {
					require.Equal(t, deployment.Spec.Selector.MatchLabels, constraint.LabelSelector.MatchLabels)
				}
				require.Len(t, pod.TopologySpreadConstraints, 2)
				env := map[string]string{}
				for _, variable := range container.Env {
					env[variable.Name] = variable.Value
				}
				require.Equal(t, "WorkloadIdentityCredential", env["AZURE_TOKEN_CREDENTIALS"])
				require.NotEmpty(t, env["COSMOS_URL"])
				require.NotEmpty(t, env["COSMOS_NAME"])
				require.Equal(t, name == "mise-and-audit", env["AUDIT_CONNECT_SOCKET"] == "true")
				require.Contains(t, env, "AUDIT_SERVICE_TREE_ID")
				if deployment == &reader {
					require.ElementsMatch(t, []string{"COSMOS_URL", "COSMOS_NAME", "AUDIT_CONNECT_SOCKET", "AUDIT_SERVICE_TREE_ID", "AZURE_TOKEN_CREDENTIALS"}, mapKeys(env), "reader must not acquire writer-only dependencies")
					for _, volume := range pod.Volumes {
						require.Equal(t, "mdsd-asa-run-vol", volume.Name, "reader may mount only the audit socket")
						require.Nil(t, volume.CSI)
					}
					for _, mount := range container.VolumeMounts {
						require.Equal(t, "/var/run/mdsd", mount.MountPath)
					}
					if mise {
						require.Len(t, pod.Volumes, 1)
						require.Len(t, container.VolumeMounts, 1)
					} else {
						require.Empty(t, pod.Volumes)
						require.Empty(t, container.VolumeMounts)
					}
				}
				var service corev1.Service
				require.NoError(t, fromUnstructured(get("Service", deployment.Name), &service))
				require.Len(t, service.Spec.Ports, 1)
				require.Equal(t, int32(8443), service.Spec.Ports[0].Port)
				require.Equal(t, int32(8443), service.Spec.Ports[0].TargetPort.IntVal)
				require.True(t, labels.SelectorFromSet(service.Spec.Selector).Matches(labels.Set(deployment.Spec.Template.Labels)))
				other := &reader
				if deployment == &reader {
					other = &writer
				}
				require.False(t, labels.SelectorFromSet(service.Spec.Selector).Matches(labels.Set(other.Spec.Template.Labels)), "HTTP services must not cross-select")
				var pdb policyv1.PodDisruptionBudget
				require.NoError(t, fromUnstructured(get("PodDisruptionBudget", deployment.Name), &pdb))
				require.Equal(t, deployment.Spec.Selector.MatchLabels, pdb.Spec.Selector.MatchLabels)
				require.Equal(t, int32(1), pdb.Spec.MinAvailable.IntVal)
				require.Equal(t, policyv1.AlwaysAllow, *pdb.Spec.UnhealthyPodEvictionPolicy)
			}
			writerSA := get("ServiceAccount", writer.Spec.Template.Spec.ServiceAccountName)
			readerSA := get("ServiceAccount", reader.Spec.Template.Spec.ServiceAccountName)
			require.Equal(t, "__adminApiMsiClientId__", writerSA.GetAnnotations()["azure.workload.identity/client-id"])
			require.Equal(t, "__adminApiReadOnlyMsiClientId__", readerSA.GetAnnotations()["azure.workload.identity/client-id"])
			for _, binding := range []struct{ name, sa string }{
				{"pull-binding", writerSA.GetName()}, {"pull-binding-readonly", readerSA.GetName()},
			} {
				object := get("AcrPullBinding", binding.name)
				require.Equal(t, binding.sa, nestedString(t, object, "spec", "serviceAccountName"))
				require.Equal(t, binding.sa, nestedString(t, object, "spec", "auth", "workloadIdentity", "serviceAccountRef"))
				require.Equal(t, "__imagePullerMsiClientId__", nestedString(t, object, "spec", "auth", "workloadIdentity", "clientID"))
			}
			for _, object := range objects {
				if object.GetKind() != "RoleBinding" && object.GetKind() != "ClusterRoleBinding" {
					continue
				}
				var binding rbacv1.ClusterRoleBinding
				require.NoError(t, fromUnstructured(object, &binding))
				for _, subject := range binding.Subjects {
					require.NotEqual(t, readerSA.GetName(), subject.Name, "reader must not gain sessiongate or other Kubernetes privileges")
				}
			}
			var metrics corev1.Service
			require.NoError(t, fromUnstructured(get("Service", "aro-hcp-admin-api-metrics"), &metrics))
			for _, deployment := range []*appsv1.Deployment{&writer, &reader} {
				require.True(t, labels.SelectorFromSet(metrics.Spec.Selector).Matches(labels.Set(deployment.Spec.Template.Labels)), "both modes must preserve the existing metrics job")
				peer, found, err := unstructured.NestedStringMap(get("PeerAuthentication", "aro-hcp-admin-api-metrics").Object, "spec", "selector", "matchLabels")
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, metrics.Spec.Selector, peer)
			}
			monitor, found, err := unstructured.NestedStringMap(get("ServiceMonitor", "aro-hcp-admin-api").Object, "spec", "selector", "matchLabels")
			require.NoError(t, err)
			require.True(t, found)
			require.True(t, labels.SelectorFromSet(monitor).Matches(labels.Set(metrics.Labels)))
			require.Equal(t, "PERMISSIVE", nestedString(t, get("PeerAuthentication", "aro-hcp-admin-api-metrics"), "spec", "portLevelMtls", "8444", "mode"))

			vs := get("VirtualService", "admin-api-vs")
			http := get("HTTPRoute", "admin-api")
			vsHosts, _, err := unstructured.NestedStringSlice(vs.Object, "spec", "hosts")
			require.NoError(t, err)
			httpHosts, _, err := unstructured.NestedStringSlice(http.Object, "spec", "hostnames")
			require.NoError(t, err)
			require.Equal(t, []string{overrides["virtualService"].(map[string]any)["host"].(string)}, vsHosts)
			require.Equal(t, vsHosts, httpHosts, "both ingress definitions must retain the existing hostname")
			vsRules, _, err := unstructured.NestedSlice(vs.Object, "spec", "http")
			require.NoError(t, err)
			httpRules, _, err := unstructured.NestedSlice(http.Object, "spec", "rules")
			require.NoError(t, err)
			require.Len(t, vsRules, 2)
			require.Len(t, httpRules, 2)
			for i, host := range []string{"admin-api-readonly", "admin-api"} {
				vsRule := vsRules[i].(map[string]any)
				httpRule := httpRules[i].(map[string]any)
				require.Len(t, vsRule["match"], 1)
				require.Len(t, httpRule["matches"], 1)
				require.Len(t, vsRule["route"], 1)
				require.Len(t, httpRule["backendRefs"], 1)
				vsMatch := vsRule["match"].([]any)[0].(map[string]any)
				httpMatch := httpRule["matches"].([]any)[0].(map[string]any)
				require.NotContains(t, vsMatch, "method", "query ingress must route every HTTP method to reader")
				require.NotContains(t, httpMatch, "method")
				if i == 0 {
					require.Equal(t, map[string]any{"exact": "/admin/v1/cosmos/query"}, vsMatch["uri"])
					require.Equal(t, map[string]any{"type": "Exact", "value": "/admin/v1/cosmos/query"}, httpMatch["path"])
				} else {
					require.Equal(t, map[string]any{"regex": ".+"}, vsMatch["uri"])
					require.Equal(t, map[string]any{"type": "PathPrefix", "value": "/"}, httpMatch["path"])
				}
				destination := vsRule["route"].([]any)[0].(map[string]any)["destination"].(map[string]any)
				require.Equal(t, host, destination["host"])
				require.Equal(t, host, httpRule["backendRefs"].([]any)[0].(map[string]any)["name"])
				header := vsRule["headers"].(map[string]any)["request"].(map[string]any)["set"].(map[string]any)["mise-inbound-policies-to-filter"]
				require.Equal(t, overrides["mise"].(map[string]any)["policyLabel"], header)
				require.Equal(t, []any{map[string]any{
					"type": "RequestHeaderModifier",
					"requestHeaderModifier": map[string]any{"set": []any{map[string]any{
						"name": "mise-inbound-policies-to-filter", "value": header,
					}}},
				}}, httpRule["filters"])
			}
			if mise {
				policy := get("AuthorizationPolicy", "ext-authz")
				require.Equal(t, "CUSTOM", nestedString(t, policy, "spec", "action"))
				require.Equal(t, "ext-authz", nestedString(t, policy, "spec", "provider", "name"))
				_, selector, err := unstructured.NestedFieldNoCopy(policy.Object, "spec", "selector")
				require.NoError(t, err)
				require.False(t, selector, "MISE must remain namespace-wide")
				rules, _, err := unstructured.NestedSlice(policy.Object, "spec", "rules")
				require.NoError(t, err)
				require.Equal(t, []any{map[string]any{"to": []any{map[string]any{"operation": map[string]any{
					"paths": []any{"/*"}, "notPaths": []any{"/metrics"},
				}}}}}, rules, "query path must not bypass MISE")
			} else {
				require.NotContains(t, objects, "AuthorizationPolicy/ext-authz")
			}
			readerValues := overrides["readOnly"].(map[string]any)["serviceAccount"].(map[string]any)
			for _, key := range []string{"name", "workloadIdentityClientId"} {
				original := readerValues[key]
				readerValues[key] = overrides["serviceAccount"].(map[string]any)[key]
				_, err := render(overrides)
				require.Error(t, err, "reader must reject writer %s", key)
				readerValues[key] = ""
				_, err = render(overrides)
				require.Error(t, err, "reader must not fall back when %s is missing", key)
				readerValues[key] = original
			}
		})
	}
}

func fromUnstructured(object *unstructured.Unstructured, result any) error {
	data, err := yaml.Marshal(object.Object)
	if err != nil {
		return err
	}
	return yaml.Unmarshal(data, result)
}

func nestedString(t *testing.T, object *unstructured.Unstructured, fields ...string) string {
	t.Helper()
	value, found, err := unstructured.NestedString(object.Object, fields...)
	require.NoError(t, err)
	require.True(t, found, "%s/%s %v", object.GetKind(), object.GetName(), fields)
	return value
}

func mapKeys(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	return keys
}

func TestAdminReadOnlyIdentitySchema(t *testing.T) {
	provider, err := config.NewConfigProvider("../../config/config.yaml")
	require.NoError(t, err)
	ev2, err := ev2config.ResolveConfig("public", "westus3")
	require.NoError(t, err)
	resolver, err := provider.GetResolver(&config.ConfigReplacements{
		CloudReplacement: "dev", EnvironmentReplacement: "pers",
		RegionReplacement: "westus3", RegionShortReplacement: "usw3",
		StampReplacement: "1", Ev2Config: ev2,
	})
	require.NoError(t, err)
	baseline, err := resolver.GetRegionConfiguration("westus3")
	require.NoError(t, err)
	require.NoError(t, resolver.ValidateSchema(baseline))
	encoded, err := json.Marshal(baseline)
	require.NoError(t, err)
	for _, field := range []string{"managedIdentityName", "serviceAccountName"} {
		for _, invalid := range []string{"missing", "empty", "writer"} {
			t.Run(field+"/"+invalid, func(t *testing.T) {
				var mutated types.Configuration
				require.NoError(t, json.Unmarshal(encoded, &mutated))
				admin := mutated["adminApi"].(map[string]any)
				reader := admin["readOnly"].(map[string]any)
				switch invalid {
				case "missing":
					delete(reader, field)
				case "empty":
					reader[field] = ""
				case "writer":
					writer := admin
					if field == "serviceAccountName" {
						writer = admin["k8s"].(map[string]any)
					}
					reader[field] = writer[field]
				}
				require.Error(t, resolver.ValidateSchema(mutated), "reader identity must be explicit and separate")
			})
		}
	}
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
