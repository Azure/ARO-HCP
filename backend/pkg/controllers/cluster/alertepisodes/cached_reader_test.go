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

package alertepisodes

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Azure/ARO-HCP/internal/utils"
)

func TestCachedReaderReplace(t *testing.T) {
	firedAt := time.Date(2026, 1, 1, 12, 0, 0, 123456000, time.UTC)
	for _, tc := range []struct {
		name                string
		rows                []alertEpisodeRow
		wantByNamespace     map[string][]episode
		wantByHCPResourceID map[string][]episode
	}{
		{
			name: "alert in a namespace",
			rows: []alertEpisodeRow{{Labels: `{"alertname":"KubePodNotReady","namespace":"cp","pod":"olm-operator-695ddbf74c-47k8x"}`, FiredAt: firedAt, PendingDuration: "PT5M"}},
			wantByNamespace: map[string][]episode{"cp": {{
				alertName:    "KubePodNotReady",
				workload:     "olm-operator",
				pendingSince: time.Date(2026, 1, 1, 11, 55, 0, 123456000, time.UTC),
				firedAt:      firedAt,
			}}},
			wantByHCPResourceID: map[string][]episode{},
		},
		{
			name: "resolved alert",
			rows: []alertEpisodeRow{{Labels: `{"alertname":"KubePodNotReady","namespace":"cp"}`, FiredAt: firedAt, ResolvedAt: time.Date(2026, 1, 1, 12, 1, 0, 0, time.UTC), PendingDuration: "PT5M"}},
			wantByNamespace: map[string][]episode{"cp": {{
				alertName:    "KubePodNotReady",
				pendingSince: time.Date(2026, 1, 1, 11, 55, 0, 123456000, time.UTC),
				firedAt:      firedAt,
				resolvedAt:   time.Date(2026, 1, 1, 12, 1, 0, 0, time.UTC),
			}}},
			wantByHCPResourceID: map[string][]episode{},
		},
		{
			name:                "alert without a pending duration",
			rows:                []alertEpisodeRow{{Labels: `{"alertname":"KubePodNotReady","namespace":"cp"}`, FiredAt: firedAt}},
			wantByNamespace:     map[string][]episode{"cp": {{alertName: "KubePodNotReady", firedAt: firedAt}}},
			wantByHCPResourceID: map[string][]episode{},
		},
		{
			name:                "alert naming a controller and the pod that reported it",
			rows:                []alertEpisodeRow{{Labels: `{"alertname":"KubeDeploymentReplicasMismatch","namespace":"cp","deployment":"cluster-api","pod":"kube-state-metrics-7c9d8f6b54-x2k9p"}`, FiredAt: firedAt}},
			wantByNamespace:     map[string][]episode{"cp": {{alertName: "KubeDeploymentReplicasMismatch", workload: "cluster-api", firedAt: firedAt}}},
			wantByHCPResourceID: map[string][]episode{},
		},
		{
			name: "alert naming an HCP in a namespace",
			rows: []alertEpisodeRow{{Labels: `{"alertname":"KubePodNotReady","namespace":"cp","resource_id":"/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/customer"}`, FiredAt: firedAt}},
			wantByNamespace: map[string][]episode{"cp": {{
				alertName:     "KubePodNotReady",
				hcpResourceID: "/subscriptions/sub/resourcegroups/rg/providers/microsoft.redhatopenshift/hcpopenshiftclusters/customer",
				firedAt:       firedAt,
			}}},
			wantByHCPResourceID: map[string][]episode{},
		},
		{
			name:            "alert naming an HCP without a namespace",
			rows:            []alertEpisodeRow{{Labels: `{"alertname":"userJourneyIngressAvailabilityErrors1h5m","resource_id":"/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/customer"}`, FiredAt: firedAt}},
			wantByNamespace: map[string][]episode{},
			wantByHCPResourceID: map[string][]episode{"/subscriptions/sub/resourcegroups/rg/providers/microsoft.redhatopenshift/hcpopenshiftclusters/customer": {{
				alertName:     "userJourneyIngressAvailabilityErrors1h5m",
				hcpResourceID: "/subscriptions/sub/resourcegroups/rg/providers/microsoft.redhatopenshift/hcpopenshiftclusters/customer",
				firedAt:       firedAt,
			}}},
		},
		{
			name:                "alert with a hostedcontrolplane label is left out",
			rows:                []alertEpisodeRow{{Labels: `{"alertname":"KubePodNotReady","namespace":"cp","hostedcontrolplane":"customer"}`, FiredAt: firedAt}},
			wantByNamespace:     map[string][]episode{},
			wantByHCPResourceID: map[string][]episode{},
		},
		{
			name:                "alert with neither namespace nor resource ID is skipped",
			rows:                []alertEpisodeRow{{Labels: `{"alertname":"KubeVersionMismatch","cluster":"mgmt-1"}`, FiredAt: firedAt}},
			wantByNamespace:     map[string][]episode{},
			wantByHCPResourceID: map[string][]episode{},
		},
		{
			name:                "alert without a name is skipped",
			rows:                []alertEpisodeRow{{Labels: `{"namespace":"cp"}`, FiredAt: firedAt}},
			wantByNamespace:     map[string][]episode{},
			wantByHCPResourceID: map[string][]episode{},
		},
		{
			name:                "alert without a firing time is skipped",
			rows:                []alertEpisodeRow{{Labels: `{"alertname":"KubePodNotReady","namespace":"cp"}`}},
			wantByNamespace:     map[string][]episode{},
			wantByHCPResourceID: map[string][]episode{},
		},
		{
			name:                "alert without labels is skipped",
			rows:                []alertEpisodeRow{{FiredAt: firedAt}},
			wantByNamespace:     map[string][]episode{},
			wantByHCPResourceID: map[string][]episode{},
		},
		{
			name:                "alert with a label that is not a string is skipped",
			rows:                []alertEpisodeRow{{Labels: `{"alertname":"KubePodNotReady","namespace":5}`, FiredAt: firedAt}},
			wantByNamespace:     map[string][]episode{},
			wantByHCPResourceID: map[string][]episode{},
		},
		{
			name: "an alert that is skipped does not hide the next one",
			rows: []alertEpisodeRow{
				{FiredAt: firedAt},
				{Labels: `{"alertname":"KubePodNotReady","namespace":"cp"}`, FiredAt: firedAt},
			},
			wantByNamespace:     map[string][]episode{"cp": {{alertName: "KubePodNotReady", firedAt: firedAt}}},
			wantByHCPResourceID: map[string][]episode{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := utils.ContextWithLogger(context.Background(), logr.Discard())
			cachedReader := &CachedReader{}

			cachedReader.replace(ctx, tc.rows, time.Date(2026, 1, 1, 13, 0, 0, 0, time.UTC))

			observed := cachedReader.episodes.Load()
			assert.Equal(t, time.Date(2026, 1, 1, 13, 0, 0, 0, time.UTC), observed.refreshedAt)
			assert.Equal(t, tc.wantByNamespace, observed.byNamespace)
			assert.Equal(t, tc.wantByHCPResourceID, observed.byHCPResourceID)
		})
	}
}

func TestWorkload(t *testing.T) {
	for _, tc := range []struct {
		name   string
		labels map[string]string
		want   string
	}{
		{name: "Deployment", labels: map[string]string{"deployment": "cluster-api"}, want: "cluster-api"},
		{name: "StatefulSet", labels: map[string]string{"statefulset": "etcd"}, want: "etcd"},
		{name: "DaemonSet", labels: map[string]string{"daemonset": "konnectivity-agent"}, want: "konnectivity-agent"},
		{name: "Job", labels: map[string]string{"job_name": "etcd-backup"}, want: "etcd-backup"},
		{name: "controller wins over pod", labels: map[string]string{"deployment": "cluster-api", "pod": "kube-state-metrics-7c9d8f6b54-x2k9p"}, want: "cluster-api"},
		{name: "pod of a Deployment", labels: map[string]string{"pod": "olm-operator-695ddbf74c-47k8x"}, want: "olm-operator"},
		{name: "pod of a Deployment with a short hash", labels: map[string]string{"pod": "packageserver-5f8d9-zx2k9"}, want: "packageserver"},
		{name: "pod of a Deployment with a multi-part name", labels: map[string]string{"pod": "kube-apiserver-proxy-6c9d5b7f8-vq2z4"}, want: "kube-apiserver-proxy"},
		{name: "pod of a StatefulSet", labels: map[string]string{"pod": "etcd-0"}, want: "etcd"},
		{name: "pod of a StatefulSet with a two-digit ordinal", labels: map[string]string{"pod": "etcd-12"}, want: "etcd"},
		{name: "pod of a DaemonSet", labels: map[string]string{"pod": "konnectivity-agent-x7k2p"}, want: "konnectivity-agent"},
		{name: "pod with a low number before its suffix", labels: map[string]string{"pod": "migration-0-bcdfg"}, want: "migration-0"},
		{name: "pod with a number that could start a hash before its suffix", labels: map[string]string{"pod": "migration-4-bcdfg"}, want: "migration-4"},
		{name: "pod without a generated suffix", labels: map[string]string{"pod": "kube-apiserver"}, want: "kube-apiserver"},
		{name: "pod whose last segment is not a generated suffix", labels: map[string]string{"pod": "cluster-version-operator"}, want: "cluster-version-operator"},
		{name: "neither controller nor pod", labels: map[string]string{"namespace": "cp"}, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, workload(tc.labels))
		})
	}
}

func TestPendingSince(t *testing.T) {
	fired := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name            string
		pendingDuration string
		want            time.Time
	}{
		{name: "minutes", pendingDuration: "PT5M", want: time.Date(2026, 1, 1, 11, 55, 0, 0, time.UTC)},
		{name: "hours and minutes", pendingDuration: "PT1H30M", want: time.Date(2026, 1, 1, 10, 30, 0, 0, time.UTC)},
		{name: "fractional seconds", pendingDuration: "PT1M30.5S", want: time.Date(2026, 1, 1, 11, 58, 29, 500000000, time.UTC)},
		{name: "no pending duration", pendingDuration: "PT0S", want: fired},
		{name: "missing", pendingDuration: "", want: time.Time{}},
		{name: "empty duration", pendingDuration: "PT", want: time.Time{}},
		{name: "days are not a time duration", pendingDuration: "P1D", want: time.Time{}},
		{name: "not a duration", pendingDuration: "unknown", want: time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, pendingSince(fired, tc.pendingDuration))
		})
	}
}
