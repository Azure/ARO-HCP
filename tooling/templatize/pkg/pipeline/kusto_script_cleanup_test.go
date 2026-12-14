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
	"strings"
	"testing"
	"time"

	"github.com/Azure/ARO-Tools/pipelines/types"
	"github.com/Azure/ARO-Tools/tools/kustoctl/cmd/scripts"
)

func TestKustoScriptCleanupOptions(t *testing.T) {
	target := &executionTargetImpl{subscriptionID: "sub", resourceGroup: "rg", region: "westus3"}
	defaultTimeout := scripts.DefaultCleanupOptions().Timeout
	tests := []struct {
		name        string
		enabled     string
		timeout     string
		wantEnabled bool
		wantTimeout time.Duration
		wantError   string
	}{
		{
			name:        "enabled",
			enabled:     "true",
			timeout:     "20m",
			wantEnabled: true,
			wantTimeout: 20 * time.Minute,
		},
		{
			name:        "disabled",
			enabled:     "false",
			wantEnabled: false,
			wantTimeout: defaultTimeout,
		},
		{
			name:      "invalid enabled",
			enabled:   "__kusto.legacyViewScriptCleanup__",
			wantError: "failed to parse enabled",
		},
		{
			name:      "invalid timeout",
			enabled:   "true",
			timeout:   "notaduration",
			wantError: "failed to parse timeout",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			step := &types.KustoScriptCleanupStep{
				ClusterName:  "cluster",
				DatabaseName: "database",
				Scripts:      []string{"a-script", "b-script"},
				Enabled:      tt.enabled,
				Timeout:      tt.timeout,
			}

			opts, err := kustoScriptCleanupOptions(step, target)
			if tt.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantError) {
					t.Fatalf("kustoScriptCleanupOptions() error = %v, want error containing %q", err, tt.wantError)
				}
				return
			}
			if err != nil {
				t.Fatalf("kustoScriptCleanupOptions() error = %v", err)
			}
			if opts.Enabled != tt.wantEnabled {
				t.Errorf("Enabled = %v, want %v", opts.Enabled, tt.wantEnabled)
			}
			if opts.Timeout != tt.wantTimeout {
				t.Errorf("Timeout = %v, want %v", opts.Timeout, tt.wantTimeout)
			}
			if opts.SubscriptionID != "sub" || opts.ResourceGroup != "rg" {
				t.Errorf("scope = %s/%s, want sub/rg", opts.SubscriptionID, opts.ResourceGroup)
			}
			if opts.ClusterName != "cluster" || opts.DatabaseName != "database" {
				t.Errorf("target = %s/%s, want cluster/database", opts.ClusterName, opts.DatabaseName)
			}
			if strings.Join(opts.Scripts, ",") != "a-script,b-script" {
				t.Errorf("Scripts = %v, want [a-script b-script]", opts.Scripts)
			}
		})
	}
}

func TestRunKustoScriptCleanupStepDisabled(t *testing.T) {
	target := &executionTargetImpl{subscriptionID: "sub", resourceGroup: "rg", region: "westus3"}
	step := &types.KustoScriptCleanupStep{
		ClusterName:  "cluster",
		DatabaseName: "database",
		Scripts:      []string{"a-script"},
		Enabled:      "false",
	}
	// A disabled step must return before creating Azure credentials or clients.
	t.Setenv("AZURE_TOKEN_CREDENTIALS", "deliberately-invalid")
	if err := runKustoScriptCleanupStep(step, context.Background(), target); err != nil {
		t.Fatalf("runKustoScriptCleanupStep() error = %v", err)
	}
}
