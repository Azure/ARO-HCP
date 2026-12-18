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

package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/Azure/ARO-Tools/config"
	"github.com/Azure/ARO-Tools/pipelines/graph"
	"github.com/Azure/ARO-Tools/pipelines/types"
	"github.com/Azure/ARO-Tools/tools/kustoctl/cmd/cleanpermissions"
)

func TestKustoCleanPermissionsOptions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		step    types.KustoCleanPermissionsStep
		want    cleanpermissions.RawOptions
		wantErr string
	}{
		{name: "defaults", want: cleanpermissions.RawOptions{SubscriptionID: "sub", Cloud: "public", IncludeTypes: []string{"User"}, Timeout: 10 * time.Minute}},
		{name: "explicit dry run", step: types.KustoCleanPermissionsStep{Execute: "false"}, want: cleanpermissions.RawOptions{SubscriptionID: "sub", Cloud: "public", IncludeTypes: []string{"User"}, Timeout: 10 * time.Minute}},
		{
			name: "custom selectors",
			step: types.KustoCleanPermissionsStep{Execute: "true", IncludeTypes: []string{"Group"}, TenantID: "11111111-2222-3333-4444-555555555555", Timeout: "30m"},
			want: cleanpermissions.RawOptions{SubscriptionID: "sub", Cloud: "public", Execute: true, IncludeTypes: []string{"Group"}, TenantID: "11111111-2222-3333-4444-555555555555", Timeout: 30 * time.Minute},
		},
		{name: "invalid execute", step: types.KustoCleanPermissionsStep{Execute: "invalid"}, wantErr: "failed to parse execute"},
		{name: "invalid timeout", step: types.KustoCleanPermissionsStep{Timeout: "invalid"}, wantErr: "failed to parse timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, err := kustoCleanPermissionsOptions(&tc.step, "sub", "public")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(*opts, tc.want) {
				t.Fatalf("options = %+v, want %+v", *opts, tc.want)
			}
		})
	}
}

func TestRunStepDispatchesKustoCleanPermissions(t *testing.T) {
	target := &executionTargetImpl{subscriptionID: "sub"}
	options := &StepRunOptions{BaseRunOptions: BaseRunOptions{Cloud: "public"}}
	_, _, err := RunStep(graph.Identifier{}, &types.KustoCleanPermissionsStep{Execute: "invalid"}, context.Background(), target, options, nil)
	if err == nil || !strings.Contains(err.Error(), "error running Kusto Clean Permissions Step: failed to parse execute") {
		t.Fatalf("expected native cleanup dispatch, got %v", err)
	}
}

func TestGeographyCleansPermissionsAfterKustoMutations(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "dev-infrastructure", "geography-pipeline.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := types.ValidatePipelineSchema(content); err != nil {
		t.Fatal(err)
	}
	var pipeline types.Pipeline
	if err := yaml.Unmarshal(content, &pipeline); err != nil {
		t.Fatal(err)
	}
	for _, rg := range pipeline.ResourceGroups {
		for _, step := range rg.Steps {
			cleanup, ok := step.(*types.KustoCleanPermissionsStep)
			if !ok {
				continue
			}
			if rg.Name != "kusto-infra" || rg.Subscription != "{{ .global.subscription.key }}" || cleanup.Execute != "{{ .kusto.cleanPermissionsExecute }}" || !slices.Equal(cleanup.IncludeTypes, []string{"User"}) {
				t.Fatal("cleanup must use the configured execute flag and target users in the global Kusto subscription")
			}
			for _, execute := range []bool{false, true} {
				rendered, err := config.PreprocessContent([]byte(cleanup.Execute), map[string]any{"kusto": map[string]any{"cleanPermissionsExecute": execute}})
				if err != nil {
					t.Fatal(err)
				}
				opts, err := kustoCleanPermissionsOptions(&types.KustoCleanPermissionsStep{Execute: string(rendered)}, "sub", "public")
				if err != nil {
					t.Fatal(err)
				}
				if opts.Execute != execute {
					t.Fatalf("rendered execute = %v, want %v", opts.Execute, execute)
				}
			}
			wantIdentity := types.Input{StepDependency: types.StepDependency{ResourceGroup: "global", Step: "output"}, Name: "globalMSIId"}
			if !reflect.DeepEqual(cleanup.IdentityFrom, wantIdentity) || cleanup.EmailDomain != "" || cleanup.TenantID != "" || cleanup.TenantName != "" {
				t.Fatal("cleanup must use the deployment identity and AME preset")
			}
			for _, dependency := range []string{"entity-groups", "kusto-cost-reporter-access", "kusto-monitoring"} {
				if !slices.Contains(cleanup.DependsOn, types.StepDependency{ResourceGroup: "kusto-infra", Step: dependency}) {
					t.Fatalf("cleanup must wait for %s", dependency)
				}
			}
			return
		}
	}
	t.Fatal("geography pipeline has no Kusto permission cleanup step")
}
