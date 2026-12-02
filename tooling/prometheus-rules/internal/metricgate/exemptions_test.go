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

package metricgate

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseExemptions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		wantErr string
	}{
		{name: "empty file", content: ""},
		{name: "empty list", content: "exemptions: []\n"},
		{
			name: "exact and regex entries",
			content: `exemptions:
- metric: kube_pod_container_status_restarts_total
  reason: Upstream kube-state-metrics metric, already emitted in PROD
  jira: ARO-12345
- regex: 'node_.*_bytes'
  reason: node-exporter metrics are emitted in PROD
`,
		},
		{
			name:    "missing reason",
			content: "exemptions:\n- metric: foo_total\n",
			wantErr: "exemptions[0] (metric foo_total): reason is required",
		},
		{
			name:    "blank reason",
			content: "exemptions:\n- metric: foo_total\n  reason: '  '\n",
			wantErr: "reason is required",
		},
		{
			name:    "unknown key in an entry",
			content: "exemptions:\n- metric: foo_total\n  reason: x\n  owner: me\n",
			wantErr: `unknown field "owner"`,
		},
		{
			name:    "unknown top-level key",
			content: "exemption:\n- metric: foo_total\n  reason: x\n",
			wantErr: `unknown field "exemption"`,
		},
		{
			name:    "neither metric nor regex",
			content: "exemptions:\n- reason: x\n",
			wantErr: "one of metric or regex is required",
		},
		{
			name:    "both metric and regex",
			content: "exemptions:\n- metric: foo_total\n  regex: foo.*\n  reason: x\n",
			wantErr: "set only one of metric or regex",
		},
		{
			name:    "invalid regex",
			content: "exemptions:\n- regex: 'foo_('\n  reason: x\n",
			wantErr: "invalid regex",
		},
		{
			name:    "invalid metric name",
			content: "exemptions:\n- metric: 'foo total'\n  reason: x\n",
			wantErr: "is not a valid metric name",
		},
		{
			name:    "duplicate entry",
			content: "exemptions:\n- metric: foo_total\n  reason: x\n- metric: foo_total\n  reason: y\n",
			wantErr: "exemptions[1]: duplicate exemption for metric foo_total",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseExemptions([]byte(tc.content), "exemptions.yaml")
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
			assert.ErrorContains(t, err, "exemptions.yaml")
		})
	}
}

func TestExemptionsMatch(t *testing.T) {
	exemptions := mustExemptions(t, `exemptions:
- metric: foo_total
  reason: x
- regex: 'node_[a-z]+_bytes'
  reason: y
`)
	assert.NotNil(t, exemptions.Match("foo_total"))
	assert.Nil(t, exemptions.Match("foo_total_extra"))
	assert.NotNil(t, exemptions.Match("node_memory_bytes"))
	assert.Nil(t, exemptions.Match("node_memory_bytes_total"), "regexes must match the whole name")
	assert.Nil(t, exemptions.Match("x_node_memory_bytes"), "regexes must match the whole name")

	var none *Exemptions
	assert.Nil(t, none.Match("foo_total"), "a nil Exemptions matches nothing")
}

// TestRepositoryExemptionsFile validates the exemptions file that the
// observability Makefile passes to the gate.
func TestRepositoryExemptionsFile(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	require.True(t, ok)
	path := filepath.Join(filepath.Dir(thisFile), "..", "..", "..", "..", "observability", "alert-metric-exemptions.yaml")
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	_, err = ParseExemptions(raw, path)
	require.NoError(t, err)
}
