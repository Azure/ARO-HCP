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

package prometheus_test

import (
	"os"
	"testing"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/relabel"
	"github.com/stretchr/testify/require"

	"k8s.io/utils/ptr"

	"sigs.k8s.io/yaml"

	"github.com/Azure/ARO-Tools/config"
	"github.com/Azure/ARO-Tools/config/types"
)

// Run the management ServiceMonitor rules with Prometheus's relabel engine.
// These are the labels on the raw KSM sample, before ingestion.
func TestHostedClusterInstallMetric(t *testing.T) {
	raw, err := os.ReadFile("../../config/rendered/dev/dev/westus3.yaml")
	require.NoError(t, err)
	var cfg types.Configuration
	require.NoError(t, yaml.Unmarshal(raw, &cfg))
	values, err := config.PreprocessFile("values-mgmt.yaml", cfg)
	require.NoError(t, err)
	var chart struct {
		Stack struct {
			KSM struct {
				Prometheus struct{ Monitor monitoringv1.Endpoint }
			} `json:"kube-state-metrics"`
		} `json:"kube-prometheus-stack"`
	}
	require.NoError(t, yaml.Unmarshal(values, &chart))
	var rules []*relabel.Config
	for _, rule := range chart.Stack.KSM.Prometheus.Monitor.MetricRelabelConfigs {
		r := relabel.DefaultRelabelConfig
		r.Action = relabel.Action(rule.Action)
		r.Regex = relabel.MustNewRegexp(rule.Regex)
		r.TargetLabel = rule.TargetLabel
		r.Replacement = ptr.Deref(rule.Replacement, r.Replacement)
		r.Separator = ptr.Deref(rule.Separator, r.Separator)
		for _, label := range rule.SourceLabels {
			r.SourceLabels = append(r.SourceLabels, model.LabelName(label))
		}
		require.NoError(t, r.Validate(model.LegacyValidation))
		rules = append(rules, &r)
	}

	const metric = "hostedClusterAPI_install_completed_time_seconds"
	const completed = "2026-01-02T00:00:00Z"
	for _, tc := range []struct {
		name, oldestState, oldestVersion, cpCompleted, guestCompleted, completionTime string
		publish                                                                       bool
	}{
		{"missing or empty history", "", "", "", "", "", false},
		{"legacy first version", "Partial", "4.20.14", "", "", "", false},
		{"legacy 4.21", "Partial", "4.21.0", "", "", "", false},
		{"first supported 4.20", "Partial", "4.20.15", "", "", "", true},
		{"first supported 4.21", "Partial", "4.21.1", "", "", "", true},
		{"partial first install", "Partial", "4.22.0", "", "", "", true},
		{"unknown version", "Partial", "", "", "", "", false},
		{"prerelease", "Partial", "4.22.0-rc.1", "", "", "", false},
		{"guest already installed", "Partial", "4.23.0", "", "Completed", "", false},
		{"missing completion time", "Partial", "4.23.0", "Completed", "", "", false},
		{"epoch placeholder", "Completed", "4.23.0", "Completed", "", "1970-01-01T00:00:00Z", false},
		{"completed without workers", "Completed", "4.22.0", "Completed", "", completed, true},
		{"prior completion during upgrade", "Partial", "4.20.14", "Completed", "Completed", completed, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sample := labels.NewBuilder(labels.FromStrings("__name__", metric+"_raw", "name", "example"))
			sample.Set("aro_install_oldest_state", tc.oldestState)
			sample.Set("aro_install_oldest_version", tc.oldestVersion)
			sample.Set("aro_install_cp_completed", tc.cpCompleted)
			sample.Set("aro_install_guest_completed", tc.guestCompleted)
			sample.Set("aro_install_completion_time", tc.completionTime)
			require.Equal(t, tc.publish, relabel.ProcessBuilder(sample, rules...))
			if tc.publish {
				require.Equal(t, map[string]string{"__name__": metric, "name": "example"}, sample.Labels().Map())
			}
		})
	}
	deletion := labels.FromStrings("__name__", "hostedClusterAPI_deletion_timestamp_seconds", "name", "example")
	sample := labels.NewBuilder(deletion)
	require.True(t, relabel.ProcessBuilder(sample, rules...))
	require.Equal(t, deletion.Map(), sample.Labels().Map())
}
