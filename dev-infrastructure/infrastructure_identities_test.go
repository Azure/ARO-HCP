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

package infrastructure_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Run with: BICEP=/path/to/bicep go test infrastructure_identities_test.go
func TestInfrastructureIdentityDeclarations(t *testing.T) {
	for _, file := range []string{
		"templates/svc-cluster.bicep",
		"templates/svc-cluster-infra.bicep",
		"templates/mgmt-infra.bicep",
		"modules/aks-cluster-base.bicep",
		"modules/aks-cluster-post.bicep",
		"modules/managed-identities.bicep",
	} {
		t.Run(file, func(t *testing.T) {
			var template identityTemplate
			compileIdentityTemplate(t, file, &template)
			checkIdentityDeclarations(t, template, file)
		})
	}
}

func compileIdentityTemplate(t *testing.T, file string, result any) {
	t.Helper()
	bicep := os.Getenv("BICEP")
	if bicep == "" {
		var err error
		bicep, err = exec.LookPath("bicep")
		if err != nil {
			t.Fatal("set BICEP or install bicep to run compiled identity regression tests")
		}
	}
	cmd := exec.Command(bicep, "build", file, "--stdout")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	data, err := cmd.Output()
	if err != nil {
		t.Fatalf("compile: %v\n%s", err, stderr.String())
	}
	if err := json.Unmarshal(data, result); err != nil {
		t.Fatal(err)
	}
}

func TestManagementIdentityMappingIsGuarded(t *testing.T) {
	for _, file := range []string{
		"modules/mgmt-agent/mgmt-agent-lookup.bicep",
		"templates/kube-applier-lookup.bicep",
		"templates/image-puller-lookup.bicep",
		"templates/output-mgmt-cluster.bicep",
		"templates/output-mgmt.bicep",
	} {
		t.Run(file, func(t *testing.T) {
			var template struct {
				Variables map[string]json.RawMessage `json:"variables"`
			}
			compileIdentityTemplate(t, file, &template)
			var expression string
			if err := json.Unmarshal(template.Variables["identityResourceGroup"], &expression); err != nil {
				t.Fatal(err)
			}
			// Guard the function call itself, not just the resource scope:
			// ARM evaluates this variable even when the scope selects the default RG.
			want := "[if(parameters('useLeasedInfrastructureIdentities'), _1.getManagementIdentityResourceGroup(parameters('managementIdentityResourceGroups'), parameters('stampIdentifier')), resourceGroup().name)]"
			if expression != want {
				t.Errorf("mapping must only be evaluated in leased mode: got %q, want %q", expression, want)
			}
		})
	}
}

type identityTemplate struct {
	Resources map[string]struct {
		Type      string `json:"type"`
		Name      string `json:"name"`
		Existing  bool   `json:"existing"`
		Condition string `json:"condition"`
	} `json:"resources"`
	Outputs map[string]struct {
		Value json.RawMessage `json:"value"`
	} `json:"outputs"`
}

func checkIdentityDeclarations(t *testing.T, template identityTemplate, path string) {
	t.Helper()
	names := map[string]string{}
	for symbol, resource := range template.Resources {
		if resource.Type == "Microsoft.ManagedIdentity/userAssignedIdentities" {
			// Even an existing resource aliases the created resource when its
			// resourceGroup parameter defaults to empty. ARM rejects that template.
			name := strings.ReplaceAll(resource.Name, "copyIndex('"+symbol+"')", "copyIndex()")
			if previous, found := names[name]; found {
				t.Errorf("%s: duplicate identity name %s in %s and %s", path, resource.Name, previous, symbol)
			}
			names[name] = symbol
			if !resource.Existing {
				want := "[not(parameters('useLeasedInfrastructureIdentities'))]"
				if symbol == "uami" {
					want = "[not(parameters('useLeasedIdentities'))]"
				}
				if resource.Condition != want {
					t.Errorf("%s/%s: identity creation must be disabled in leased mode, got %q", path, symbol, resource.Condition)
				}
			}
		}
	}
}

func TestPostgresUsesSelectedIdentityResourceGroup(t *testing.T) {
	var template identityTemplate
	compileIdentityTemplate(t, "templates/output-svc-cluster.bicep", &template)
	want := "[if(parameters('useLeasedInfrastructureIdentities'), parameters('infrastructureIdentityResourceGroup'), resourceGroup().name)]"
	var got string
	if err := json.Unmarshal(template.Outputs["identityResourceGroup"].Value, &got); err != nil {
		t.Fatal(err)
	}

	if got != want {
		t.Errorf("Postgres identity RG selection: got %q, want %q", got, want)
	}
	for name, resource := range template.Resources {
		if !resource.Existing {
			t.Errorf("output-only lookup must not deploy resource %s", name)
		}
	}

	data, err := os.ReadFile("svc-pipeline.yaml")
	if err != nil {
		t.Fatal(err)
	}
	steps := strings.Split(string(data), "\n  - name: ")
	for _, name := range []string{"cluster-output", "cs-postgres-access"} {
		found := false
		for _, step := range steps {
			if !strings.HasPrefix(step, name+"\n") {
				continue
			}
			found = true
			if name == "cluster-output" {
				if !strings.Contains(step, "    outputOnly: true\n") ||
					!strings.Contains(step, "    template: templates/output-svc-cluster.bicep\n") {
					t.Error("cluster-output must provide the identity RG through an output-only lookup")
				}
				continue
			}
			want := "- name: MI_RESOURCE_GROUP\n      input:\n        resourceGroup: service\n        step: cluster-output\n        name: identityResourceGroup"
			if !strings.Contains(step, want) {
				t.Errorf("%s must consume the service cluster's selected identity RG", name)
			}
			if !strings.Contains(step, "dependsOn:\n    - resourceGroup: service\n      step: cluster-output\n") {
				t.Errorf("%s must wait for the identity RG output", name)
			}
		}
		if !found {
			t.Errorf("missing step %s", name)
		}
	}
}

func TestAdminReadOnlyCosmosIdentity(t *testing.T) {
	var template struct {
		Variables map[string]json.RawMessage `json:"variables"`
		Resources map[string]json.RawMessage `json:"resources"`
	}
	compileIdentityTemplate(t, "templates/svc-cluster.bicep", &template)
	var workloadIdentities string
	if err := json.Unmarshal(template.Variables["workloadIdentities"], &workloadIdentities); err != nil {
		t.Fatal(err)
	}
	want := "'admin_api_readonly_wi', createObject('uamiName', parameters('adminApiReadOnlyMIName'), 'namespace', parameters('adminApiNamespace'), 'serviceAccountName', parameters('adminApiReadOnlyServiceAccountName'))"
	if !strings.Contains(workloadIdentities, want) {
		t.Fatalf("reader must have its own identity and federation subject: %s", workloadIdentities)
	}
	cosmos := decodeIdentityModule(t, template.Resources["rpCosmosDb"]).Properties
	var cosmosTemplate struct {
		Parameters map[string]struct {
			DefaultValue json.RawMessage `json:"defaultValue"`
		} `json:"parameters"`
		Resources []json.RawMessage `json:"resources"`
	}
	if err := json.Unmarshal(cosmos.Template, &cosmosTemplate); err != nil {
		t.Fatal(err)
	}
	readerValue := identityParameter(t, cosmos.Parameters["readOnlyUserAssignedMIs"])
	reader := string(readerValue)
	if !strings.Contains(reader, "parameters('adminApiReadOnlyMIName')") || strings.Contains(reader, "parameters('adminApiMIName')") {
		t.Fatalf("Cosmos Reader list must contain the dedicated reader only: %s", reader)
	}
	var readerIdentities []string
	if err := json.Unmarshal(readerValue, &readerIdentities); err != nil || len(readerIdentities) != 1 {
		t.Fatalf("expected exactly one Cosmos Reader identity, got %s: %v", reader, err)
	}
	contributors := string(cosmos.Parameters["userAssignedMIs"])
	if !strings.Contains(contributors, "parameters('adminApiMIName')") || strings.Contains(contributors, "adminApiReadOnly") {
		t.Fatalf("writer must retain contributor access without the reader: %s", contributors)
	}
	for name, resource := range template.Resources {
		var kind struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(resource, &kind); err != nil {
			t.Fatal(err)
		}
		if kind.Type != "Microsoft.Resources/deployments" {
			continue
		}
		for param, value := range decodeIdentityModule(t, resource).Properties.Parameters {
			if name == "rpCosmosDb" && param == "readOnlyUserAssignedMIs" {
				continue
			}
			if strings.Contains(string(value), "adminApiReadOnly") {
				t.Errorf("reader must not receive other grants: %s/%s = %s", name, param, value)
			}
		}
	}
	if got := string(identityParameter(t, decodeIdentityModule(t, template.Resources["svcCluster"]).Properties.Parameters["workloadIdentities"])); got != `"[variables('workloadIdentities')]"` {
		t.Errorf("AKS must receive reader workload federation: %s", got)
	}
	if got := string(cosmosTemplate.Parameters["cosmosReadOnlyRoleDefinitionId"].DefaultValue); got != `"00000000-0000-0000-0000-000000000001"` {
		t.Errorf("expected built-in Cosmos Data Reader role, got %q", got)
	}
	roles := map[string]json.RawMessage{}
	for _, resource := range cosmosTemplate.Resources {
		var identity struct {
			Copy struct {
				Name string `json:"name"`
			} `json:"copy"`
		}
		if err := json.Unmarshal(resource, &identity); err != nil {
			t.Fatal(err)
		}
		roles[identity.Copy.Name] = resource
	}
	for name, list := range map[string]string{"sqlRoleAssignmentReadOnly": "readOnlyUserAssignedMIs", "sqlRoleAssignment": "userAssignedMIs"} {
		var role struct {
			Copy struct {
				Count string `json:"count"`
			} `json:"copy"`
			Properties struct {
				RoleDefinitionID string `json:"roleDefinitionId"`
				PrincipalID      string `json:"principalId"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(roles[name], &role); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(role.Copy.Count, "parameters('"+list+"')") || !strings.Contains(role.Properties.PrincipalID, "parameters('"+list+"')") {
			t.Errorf("%s must assign only its selected identity list: %+v", name, role)
		}
		if name == "sqlRoleAssignmentReadOnly" && !strings.Contains(role.Properties.RoleDefinitionID, "parameters('cosmosReadOnlyRoleDefinitionId')") {
			t.Errorf("reader assignment must use the Reader role: %+v", role)
		}
	}
}

func TestAdminReadOnlyFederation(t *testing.T) {
	for _, file := range []string{"modules/aks-cluster-base.bicep", "modules/aks-cluster-post.bicep"} {
		t.Run(file, func(t *testing.T) {
			var template struct {
				Resources map[string]json.RawMessage `json:"resources"`
			}
			compileIdentityTemplate(t, file, &template)
			for _, name := range []string{"uami_fedcred", "puller_fedcred"} {
				var fic struct {
					Condition  string `json:"condition"`
					Properties struct {
						Subject   string   `json:"subject"`
						Audiences []string `json:"audiences"`
					} `json:"properties"`
				}
				if err := json.Unmarshal(template.Resources[name], &fic); err != nil {
					t.Fatal(err)
				}
				if fic.Condition != "[not(parameters('useLeasedInfrastructureIdentities'))]" {
					t.Errorf("%s must use direct federation only for directly created identities", name)
				}
				for _, field := range []string{"system:serviceaccount:", ".value.namespace", ".value.serviceAccountName"} {
					if !strings.Contains(fic.Properties.Subject, field) {
						t.Errorf("%s must federate each workload's own subject: %s", name, fic.Properties.Subject)
					}
				}
				wantAudience := "api://AzureADTokenExchange"
				if name == "puller_fedcred" {
					wantAudience = "api://AzureCRTokenExchange"
				}
				if len(fic.Properties.Audiences) != 1 || fic.Properties.Audiences[0] != wantAudience {
					t.Errorf("%s audience: %v", name, fic.Properties.Audiences)
				}
			}
			leased := decodeIdentityModule(t, template.Resources["leasedFederatedCredentials"])
			if leased.Condition != "[parameters('useLeasedInfrastructureIdentities')]" ||
				string(identityParameter(t, leased.Properties.Parameters["workloadIdentities"])) != `"[parameters('workloadIdentities')]"` {
				t.Fatal("leased identities must receive the same complete workload federation set")
			}

			var leasedTemplate struct {
				Resources []struct {
					Properties struct {
						Subject string `json:"subject"`
					} `json:"properties"`
				} `json:"resources"`
			}
			if err := json.Unmarshal(leased.Properties.Template, &leasedTemplate); err != nil {
				t.Fatal(err)
			}
			if len(leasedTemplate.Resources) != 2 {
				t.Fatal("leased workloads require both identity and image-puller federation")
			}
			for _, fic := range leasedTemplate.Resources {
				if !strings.Contains(fic.Properties.Subject, ".value.namespace") || !strings.Contains(fic.Properties.Subject, ".value.serviceAccountName") {
					t.Errorf("leased federation must use each workload's own subject: %s", fic.Properties.Subject)
				}
			}
		})
	}
}

func TestAdminReadOnlyIdentityLookup(t *testing.T) {
	var template struct {
		Resources []json.RawMessage `json:"resources"`
		Outputs   map[string]struct {
			Value string `json:"value"`
		} `json:"outputs"`
	}
	compileIdentityTemplate(t, "modules/adminapi/adminapi-lookup.bicep", &template)
	if len(template.Resources) != 0 {
		t.Fatal("admin output-only lookup must not deploy resources")
	}
	reader := template.Outputs["adminApiReadOnlyMsiClientId"].Value
	for _, expression := range []string{
		"parameters('adminApiReadOnlyMsiName')",
		"if(parameters('useLeasedInfrastructureIdentities'), parameters('infrastructureIdentityResourceGroup'), resourceGroup().name)",
		".clientId",
	} {
		if !strings.Contains(reader, expression) {
			t.Errorf("reader lookup must resolve its own identity in the selected RG: %s", reader)
		}
	}
	if strings.Contains(reader, "parameters('adminApiMsiName')") || reader == template.Outputs["adminApiMsiClientId"].Value {
		t.Fatal("reader lookup must never fall back to writer identity")
	}
}

type compiledIdentityModule struct {
	Condition  string `json:"condition"`
	Properties struct {
		Parameters map[string]json.RawMessage `json:"parameters"`
		Template   json.RawMessage            `json:"template"`
	} `json:"properties"`
}

func decodeIdentityModule(t *testing.T, data json.RawMessage) compiledIdentityModule {
	t.Helper()
	var module compiledIdentityModule
	if err := json.Unmarshal(data, &module); err != nil {
		t.Fatal(err)
	}
	return module
}

func identityParameter(t *testing.T, data json.RawMessage) json.RawMessage {
	t.Helper()
	var parameter struct {
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(data, &parameter); err != nil {
		t.Fatal(err)
	}
	return parameter.Value
}
