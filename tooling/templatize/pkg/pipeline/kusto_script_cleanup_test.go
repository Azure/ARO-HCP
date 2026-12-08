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
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configtypes "github.com/Azure/ARO-Tools/config/types"
	"github.com/Azure/ARO-Tools/pipelines/graph"
	"github.com/Azure/ARO-Tools/pipelines/types"
)

func TestKustoScriptCleanupOptions(t *testing.T) {
	step := &types.KustoScriptCleanupStep{
		ClusterName:  "test-cluster",
		DatabaseName: "AllAroHcpLogs",
		Scripts:      []string{"legacy-one", "legacy-two"},
		Enabled:      "true",
		Timeout:      "15m",
	}
	target := &executionTargetImpl{
		subscriptionID: "11111111-1111-1111-1111-111111111111",
		resourceGroup:  "test-kusto-rg",
	}

	opts, err := kustoScriptCleanupOptions(step, target)
	require.NoError(t, err)
	assert.Equal(t, target.subscriptionID, opts.SubscriptionID)
	assert.Equal(t, target.resourceGroup, opts.ResourceGroup)
	assert.Equal(t, step.ClusterName, opts.ClusterName)
	assert.Equal(t, step.DatabaseName, opts.DatabaseName)
	assert.Equal(t, step.Scripts, opts.Scripts)
	assert.True(t, opts.Enabled)
	assert.Equal(t, 15*time.Minute, opts.Timeout)
}

func TestRunStepKustoScriptCleanup(t *testing.T) {
	t.Setenv("AZURE_TOKEN_CREDENTIALS", "not-a-valid-credential")
	for _, tc := range []struct {
		name      string
		step      *types.KustoScriptCleanupStep
		target    ExecutionTarget
		wantError string
	}{
		{
			name: "disabled cleanup needs no scope or credentials",
			step: &types.KustoScriptCleanupStep{Enabled: "false"},
		},
		{
			name:      "invalid enabled flag fails before Azure access",
			step:      &types.KustoScriptCleanupStep{Enabled: "invalid"},
			wantError: "failed to parse enabled flag",
		},
		{
			name:      "invalid timeout fails before Azure access",
			step:      &types.KustoScriptCleanupStep{Enabled: "true", Timeout: "invalid"},
			target:    &executionTargetImpl{},
			wantError: "failed to parse timeout",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output, details, err := RunStep(graph.Identifier{}, tc.step, t.Context(), tc.target, nil, nil)
			if tc.wantError != "" {
				require.ErrorContains(t, err, "error running Kusto Script Cleanup Step: "+tc.wantError)
			} else {
				require.NoError(t, err)
			}
			assert.Nil(t, output)
			assert.Nil(t, details)
		})
	}
}

func TestGeographyKustoScriptCleanup(t *testing.T) {
	for _, tc := range []struct {
		environment string
		managed     bool
		enabled     bool
	}{
		{environment: "int", managed: true, enabled: true},
		{environment: "stg", managed: true, enabled: true},
		{environment: "prod", managed: true},
		{environment: "dev", managed: true},
		{environment: "int"},
	} {
		t.Run(tc.environment+"/managed="+strconv.FormatBool(tc.managed), func(t *testing.T) {
			cfg := configtypes.Configuration{
				"environmentName": tc.environment,
				"regionRG":        "test-svc-rg",
				"global": map[string]any{
					"rg":           "test-global-rg",
					"subscription": map[string]any{"key": "test-subscription"},
				},
				"svc": map[string]any{
					"subscription": map[string]any{"key": "test-subscription"},
				},
				"kusto": map[string]any{
					"rg":                    "test-kusto-rg",
					"kustoName":             "test-cluster",
					"allAroHcpLogsDatabase": "AllAroHcpLogs",
					"manageInstance":        tc.managed,
				},
			}
			path := filepath.Join("..", "..", "..", "..", "dev-infrastructure", "geography-pipeline.yaml")
			p, err := types.NewPipelineFromFile(path, cfg)
			require.NoError(t, err)

			var cleanup *types.KustoScriptCleanupStep
			var deploy types.Step
			for _, rg := range p.ResourceGroups {
				if rg.Name != "kusto-infra" {
					continue
				}
				for _, step := range rg.Steps {
					if typed, ok := step.(*types.KustoScriptCleanupStep); ok {
						cleanup = typed
					}
					if step.StepName() == "deploy" {
						deploy = step
					}
				}
			}
			require.NotNil(t, cleanup)
			require.NotNil(t, deploy)
			assert.Equal(t, strconv.FormatBool(tc.enabled), cleanup.Enabled)
			assert.Equal(t, "test-cluster", cleanup.ClusterName)
			assert.Equal(t, "AllAroHcpLogs", cleanup.DatabaseName)
			assert.Len(t, cleanup.Scripts, 12)
			assert.NotContains(t, cleanup.Scripts, "routingViews-script")
			assert.Contains(t, cleanup.RequiredInputs(), types.StepDependency{ResourceGroup: "global", Step: "output"})
			assert.Contains(t, deploy.Dependencies(), types.StepDependency{ResourceGroup: "kusto-infra", Step: cleanup.StepName()})
			assert.Contains(t, deploy.Dependencies(), types.StepDependency{ResourceGroup: "global", Step: "output"})
		})
	}
}
