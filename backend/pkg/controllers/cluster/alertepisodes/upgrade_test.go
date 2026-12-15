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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	configv1 "github.com/openshift/api/config/v1"
	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
)

// Every table gives its times as offsets from the start of the upgrade under test. A zero
// completed or resolved offset means that it did not happen.

// When Backend reports on an upgrade. An alert fires from 10 minutes after the start on.
func TestPostUpgradeFindingsReportingWindow(t *testing.T) {
	start := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		completed time.Duration
		now       time.Duration
		want      bool
	}{
		{name: "upgrade of 19 minutes, just before settling and delivery have passed", completed: 19 * time.Minute, now: 36*time.Minute - time.Nanosecond, want: false},
		{name: "upgrade of 19 minutes, 11 minutes of settling and 6 of delivery after completion", completed: 19 * time.Minute, now: 36 * time.Minute, want: true},
		{name: "upgrade that never completes, just before the latest settle point and delivery have passed", now: 66*time.Minute - time.Nanosecond, want: false},
		{name: "upgrade that never completes, 60 minutes and 6 of delivery after the start", now: 66 * time.Minute, want: true},
		{name: "upgrade of 50 minutes, just before the latest settle point and delivery have passed", completed: 50 * time.Minute, now: 66*time.Minute - time.Nanosecond, want: false},
		{name: "upgrade of 50 minutes settles at the latest settle point", completed: 50 * time.Minute, now: 66 * time.Minute, want: true},
		{name: "just before the reporting window closes", completed: 19 * time.Minute, now: 24*time.Hour - time.Nanosecond, want: true},
		{name: "reporting window closes one day after the start", completed: 19 * time.Minute, now: 24 * time.Hour, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upgrade := hyperv1.ControlPlaneUpdateHistory{Version: "4.21.40", State: configv1.PartialUpdate, StartedTime: metav1.NewTime(start)}
			if tc.completed > 0 {
				upgrade.State = configv1.CompletedUpdate
				upgrade.CompletionTime = metav1.NewTime(start.Add(tc.completed))
			}
			installation := hyperv1.ControlPlaneUpdateHistory{Version: "4.21.39", State: configv1.CompletedUpdate, StartedTime: metav1.NewTime(start.Add(-72 * time.Hour)), CompletionTime: metav1.NewTime(start.Add(-71 * time.Hour))}
			firing := episode{alertName: "KubePodNotReady", pendingSince: start.Add(5 * time.Minute), firedAt: start.Add(10 * time.Minute)}

			got := postUpgradeFindings(start.Add(tc.now), []hyperv1.ControlPlaneUpdateHistory{upgrade, installation}, []episode{firing})

			want := map[PostUpgradeFinding]struct{}{}
			if tc.want {
				want[PostUpgradeFinding{Version: "4.21.40", AlertName: "KubePodNotReady"}] = struct{}{}
			}
			require.Equal(t, want, got)
		})
	}
}

// Which alerts count for an upgrade, judged two hours after its start. An upgrade of 19
// minutes settles after 30 minutes, one that never completes or takes 50 minutes after 60.
func TestPostUpgradeFindingsAlertTiming(t *testing.T) {
	start := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name           string
		completed      time.Duration
		pending        time.Duration
		unknownPending bool
		fired          time.Duration
		resolved       time.Duration
		want           bool
	}{
		{name: "still firing", completed: 19 * time.Minute, pending: 8 * time.Minute, fired: 13 * time.Minute, want: true},
		{name: "resolved exactly at the settle point", completed: 19 * time.Minute, pending: 8 * time.Minute, fired: 13 * time.Minute, resolved: 30 * time.Minute, want: false},
		{name: "resolved just after the settle point", completed: 19 * time.Minute, pending: 8 * time.Minute, fired: 13 * time.Minute, resolved: 30*time.Minute + time.Nanosecond, want: true},
		{name: "started and resolved after the settle point", completed: 19 * time.Minute, pending: 50 * time.Minute, fired: 55 * time.Minute, resolved: 70 * time.Minute, want: true},
		{name: "pending just before the upgrade started", completed: 19 * time.Minute, pending: -time.Nanosecond, fired: 5 * time.Minute, want: false},
		{name: "pending exactly when the upgrade started", completed: 19 * time.Minute, pending: 0, fired: 5 * time.Minute, want: true},
		{name: "unknown pending duration", completed: 19 * time.Minute, unknownPending: true, fired: 13 * time.Minute, want: false},
		{name: "fired after the snapshot was taken", completed: 19 * time.Minute, pending: 116 * time.Minute, fired: 121 * time.Minute, want: false},
		{name: "upgrade that never completes, resolved exactly at the latest settle point", pending: 8 * time.Minute, fired: 13 * time.Minute, resolved: 60 * time.Minute, want: false},
		{name: "upgrade that never completes, resolved just after the latest settle point", pending: 8 * time.Minute, fired: 13 * time.Minute, resolved: 60*time.Minute + time.Nanosecond, want: true},
		{name: "upgrade of 50 minutes, resolved exactly at the latest settle point", completed: 50 * time.Minute, pending: 8 * time.Minute, fired: 13 * time.Minute, resolved: 60 * time.Minute, want: false},
		{name: "upgrade of 50 minutes, resolved just after the latest settle point", completed: 50 * time.Minute, pending: 8 * time.Minute, fired: 13 * time.Minute, resolved: 60*time.Minute + time.Nanosecond, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upgrade := hyperv1.ControlPlaneUpdateHistory{Version: "4.21.40", State: configv1.PartialUpdate, StartedTime: metav1.NewTime(start)}
			if tc.completed > 0 {
				upgrade.State = configv1.CompletedUpdate
				upgrade.CompletionTime = metav1.NewTime(start.Add(tc.completed))
			}
			installation := hyperv1.ControlPlaneUpdateHistory{Version: "4.21.39", State: configv1.CompletedUpdate, StartedTime: metav1.NewTime(start.Add(-72 * time.Hour)), CompletionTime: metav1.NewTime(start.Add(-71 * time.Hour))}
			alert := episode{alertName: "KubePodNotReady", firedAt: start.Add(tc.fired)}
			if !tc.unknownPending {
				alert.pendingSince = start.Add(tc.pending)
			}
			if tc.resolved > 0 {
				alert.resolvedAt = start.Add(tc.resolved)
			}

			got := postUpgradeFindings(start.Add(2*time.Hour), []hyperv1.ControlPlaneUpdateHistory{upgrade, installation}, []episode{alert})

			want := map[PostUpgradeFinding]struct{}{}
			if tc.want {
				want[PostUpgradeFinding{Version: "4.21.40", AlertName: "KubePodNotReady"}] = struct{}{}
			}
			require.Equal(t, want, got)
		})
	}
}

// An alert is not new when its rule was already pending or firing for the same workload before
// the upgrade. The alert under test fires from 13 minutes after the start on. Unless a row says
// otherwise, the earlier one fired ten days before, when the HCP was on no known version yet.
func TestPostUpgradeFindingsAlreadyFiring(t *testing.T) {
	start := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name            string
		workload        string
		earlierWorkload string
		earlierPending  time.Duration
		earlierFired    time.Duration
		earlierResolved time.Duration
		want            bool
	}{
		{name: "same workload, still firing", workload: "kube-apiserver", earlierWorkload: "kube-apiserver", want: false},
		{name: "same workload, pending before the start and firing after it", workload: "kube-apiserver", earlierWorkload: "kube-apiserver", earlierPending: -50 * time.Minute, earlierFired: 10 * time.Minute, want: false},
		{name: "another workload, pending before the start and firing after it", workload: "kube-apiserver", earlierWorkload: "olm-operator", earlierPending: -50 * time.Minute, earlierFired: 10 * time.Minute, want: true},
		{name: "another workload", workload: "kube-apiserver", earlierWorkload: "olm-operator", want: true},
		{name: "neither alert names a workload", want: false},
		{name: "only the earlier alert names no workload", workload: "kube-apiserver", want: true},
		{name: "same workload, resolved just under one day before the start", workload: "kube-apiserver", earlierWorkload: "kube-apiserver", earlierResolved: -24*time.Hour + time.Nanosecond, want: false},
		{name: "same workload, resolved exactly one day before the start", workload: "kube-apiserver", earlierWorkload: "kube-apiserver", earlierResolved: -24 * time.Hour, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upgrade := hyperv1.ControlPlaneUpdateHistory{Version: "4.21.40", State: configv1.CompletedUpdate, StartedTime: metav1.NewTime(start), CompletionTime: metav1.NewTime(start.Add(19 * time.Minute))}
			installation := hyperv1.ControlPlaneUpdateHistory{Version: "4.21.39", State: configv1.CompletedUpdate, StartedTime: metav1.NewTime(start.Add(-72 * time.Hour)), CompletionTime: metav1.NewTime(start.Add(-71 * time.Hour))}
			alert := episode{alertName: "KubePodNotReady", workload: tc.workload, pendingSince: start.Add(8 * time.Minute), firedAt: start.Add(13 * time.Minute)}
			earlier := episode{alertName: "KubePodNotReady", workload: tc.earlierWorkload, firedAt: start.Add(-240 * time.Hour)}
			if tc.earlierFired != 0 {
				earlier.pendingSince, earlier.firedAt = start.Add(tc.earlierPending), start.Add(tc.earlierFired)
			}
			if tc.earlierResolved != 0 {
				earlier.resolvedAt = start.Add(tc.earlierResolved)
			}

			got := postUpgradeFindings(start.Add(2*time.Hour), []hyperv1.ControlPlaneUpdateHistory{upgrade, installation}, []episode{alert, earlier})

			want := map[PostUpgradeFinding]struct{}{}
			if tc.want {
				want[PostUpgradeFinding{Version: "4.21.40", AlertName: "KubePodNotReady"}] = struct{}{}
			}
			require.Equal(t, want, got)
		})
	}
}

// An earlier alert only counts as already firing when it arose under another version. The
// upgrade under test is the second attempt at 4.21.40. The first started four hours before
// and never completed, and a rollback to 4.21.39 started three hours before. The alert under
// test fires on kube-apiserver from 13 minutes after the start on.
func TestPostUpgradeFindingsRetriedVersion(t *testing.T) {
	start := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name                  string
		earlierPending        time.Duration
		earlierUnknownPending bool
		earlierFired          time.Duration
		earlierResolved       time.Duration
		wantVersions          []string
	}{
		{
			name:           "earlier alert arose under the first attempt",
			earlierPending: -235 * time.Minute, earlierFired: -230 * time.Minute, earlierResolved: -190 * time.Minute,
			wantVersions: []string{"4.21.40"},
		},
		{
			name:           "earlier alert pending exactly when the first attempt started",
			earlierPending: -240 * time.Minute, earlierFired: -235 * time.Minute, earlierResolved: -190 * time.Minute,
			wantVersions: []string{"4.21.40"},
		},
		{
			name:           "earlier alert pending just before the first attempt started",
			earlierPending: -240*time.Minute - time.Nanosecond, earlierFired: -235 * time.Minute, earlierResolved: -190 * time.Minute,
			wantVersions: nil,
		},
		{
			name:                  "earlier alert with unknown pending duration fired under the first attempt",
			earlierUnknownPending: true, earlierFired: -230 * time.Minute, earlierResolved: -190 * time.Minute,
			wantVersions: []string{"4.21.40"},
		},
		{
			name:           "earlier alert arose under the rollback and is reported for it",
			earlierPending: -120 * time.Minute, earlierFired: -115 * time.Minute, earlierResolved: -60 * time.Minute,
			wantVersions: []string{"4.21.39"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := []hyperv1.ControlPlaneUpdateHistory{
				{Version: "4.21.40", State: configv1.CompletedUpdate, StartedTime: metav1.NewTime(start), CompletionTime: metav1.NewTime(start.Add(19 * time.Minute))},
				{Version: "4.21.39", State: configv1.CompletedUpdate, StartedTime: metav1.NewTime(start.Add(-180 * time.Minute)), CompletionTime: metav1.NewTime(start.Add(-160 * time.Minute))},
				{Version: "4.21.40", State: configv1.PartialUpdate, StartedTime: metav1.NewTime(start.Add(-240 * time.Minute))},
				{Version: "4.21.39", State: configv1.CompletedUpdate, StartedTime: metav1.NewTime(start.Add(-72 * time.Hour)), CompletionTime: metav1.NewTime(start.Add(-71 * time.Hour))},
			}
			alert := episode{alertName: "KubePodNotReady", workload: "kube-apiserver", pendingSince: start.Add(8 * time.Minute), firedAt: start.Add(13 * time.Minute)}
			earlier := episode{alertName: "KubePodNotReady", workload: "kube-apiserver", firedAt: start.Add(tc.earlierFired), resolvedAt: start.Add(tc.earlierResolved)}
			if !tc.earlierUnknownPending {
				earlier.pendingSince = start.Add(tc.earlierPending)
			}

			got := postUpgradeFindings(start.Add(2*time.Hour), history, []episode{alert, earlier})

			want := map[PostUpgradeFinding]struct{}{}
			for _, version := range tc.wantVersions {
				want[PostUpgradeFinding{Version: version, AlertName: "KubePodNotReady"}] = struct{}{}
			}
			require.Equal(t, want, got)
		})
	}
}

// A rollback returns to a version that ran before. The upgrade under test rolls back to
// 4.21.39, the version of the installation, after two hours on 4.21.40. The alert under test
// fires on kube-apiserver from three hours after the rollback started.
func TestPostUpgradeFindingsRollback(t *testing.T) {
	start := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name            string
		earlierPending  time.Duration
		earlierFired    time.Duration
		earlierResolved time.Duration
		wantVersions    []string
	}{
		{
			// The earlier alert is itself new since the upgrade to 4.21.40.
			name:           "rule fired under 4.21.40, the version rolled back from",
			earlierPending: -65 * time.Minute, earlierFired: -60 * time.Minute, earlierResolved: -30 * time.Minute,
			wantVersions: []string{"4.21.40"},
		},
		{
			name:           "rule fired under 4.21.39 before the upgrade away from it",
			earlierPending: -305 * time.Minute, earlierFired: -300 * time.Minute, earlierResolved: -280 * time.Minute,
			wantVersions: []string{"4.21.39"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := []hyperv1.ControlPlaneUpdateHistory{
				{Version: "4.21.39", State: configv1.CompletedUpdate, StartedTime: metav1.NewTime(start), CompletionTime: metav1.NewTime(start.Add(19 * time.Minute))},
				{Version: "4.21.40", State: configv1.CompletedUpdate, StartedTime: metav1.NewTime(start.Add(-120 * time.Minute)), CompletionTime: metav1.NewTime(start.Add(-100 * time.Minute))},
				{Version: "4.21.39", State: configv1.CompletedUpdate, StartedTime: metav1.NewTime(start.Add(-72 * time.Hour)), CompletionTime: metav1.NewTime(start.Add(-71 * time.Hour))},
			}
			alert := episode{alertName: "KubePodNotReady", workload: "kube-apiserver", pendingSince: start.Add(175 * time.Minute), firedAt: start.Add(180 * time.Minute)}
			earlier := episode{alertName: "KubePodNotReady", workload: "kube-apiserver", pendingSince: start.Add(tc.earlierPending), firedAt: start.Add(tc.earlierFired), resolvedAt: start.Add(tc.earlierResolved)}

			got := postUpgradeFindings(start.Add(4*time.Hour), history, []episode{alert, earlier})

			want := map[PostUpgradeFinding]struct{}{}
			for _, version := range tc.wantVersions {
				want[PostUpgradeFinding{Version: version, AlertName: "KubePodNotReady"}] = struct{}{}
			}
			require.Equal(t, want, got)
		})
	}
}

// An alert belongs to the upgrade that was running when it became pending. 4.21.40 started
// four hours and 4.21.41 two hours before the snapshot. A completed upgrade took one hour.
func TestPostUpgradeFindingsAlertBelongsToOneUpgrade(t *testing.T) {
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name            string
		firstCompleted  bool
		secondCompleted bool
		pending         time.Duration
		wantVersion     string
	}{
		{name: "alert after the second upgrade started", firstCompleted: true, secondCompleted: true, pending: -5 * time.Minute, wantVersion: "4.21.41"},
		{name: "alert pending exactly when the second upgrade started", firstCompleted: true, secondCompleted: true, pending: -2 * time.Hour, wantVersion: "4.21.41"},
		{name: "alert between the two upgrades", firstCompleted: true, secondCompleted: true, pending: -155 * time.Minute, wantVersion: "4.21.40"},
		{name: "alert after a second upgrade that never completes started", firstCompleted: true, pending: -5 * time.Minute, wantVersion: "4.21.41"},
		{name: "alert under a first upgrade that never completed", secondCompleted: true, pending: -155 * time.Minute, wantVersion: "4.21.40"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			second := hyperv1.ControlPlaneUpdateHistory{Version: "4.21.41", State: configv1.PartialUpdate, StartedTime: metav1.NewTime(now.Add(-2 * time.Hour))}
			if tc.secondCompleted {
				second.State = configv1.CompletedUpdate
				second.CompletionTime = metav1.NewTime(now.Add(-1 * time.Hour))
			}
			first := hyperv1.ControlPlaneUpdateHistory{Version: "4.21.40", State: configv1.PartialUpdate, StartedTime: metav1.NewTime(now.Add(-4 * time.Hour))}
			if tc.firstCompleted {
				first.State = configv1.CompletedUpdate
				first.CompletionTime = metav1.NewTime(now.Add(-3 * time.Hour))
			}
			installation := hyperv1.ControlPlaneUpdateHistory{Version: "4.21.39", State: configv1.CompletedUpdate, StartedTime: metav1.NewTime(now.Add(-72 * time.Hour)), CompletionTime: metav1.NewTime(now.Add(-71 * time.Hour))}
			alert := episode{alertName: "KubePodNotReady", pendingSince: now.Add(tc.pending), firedAt: now.Add(tc.pending + 4*time.Minute)}

			got := postUpgradeFindings(now, []hyperv1.ControlPlaneUpdateHistory{second, first, installation}, []episode{alert})

			require.Equal(t, map[PostUpgradeFinding]struct{}{{Version: tc.wantVersion, AlertName: "KubePodNotReady"}: {}}, got)
		})
	}
}

// The installation is not an upgrade. An alert fires from 13 minutes after its start on.
func TestPostUpgradeFindingsInstallation(t *testing.T) {
	start := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name         string
		installation hyperv1.ControlPlaneUpdateHistory
	}{
		{name: "completed installation", installation: hyperv1.ControlPlaneUpdateHistory{Version: "4.21.40", State: configv1.CompletedUpdate, StartedTime: metav1.NewTime(start), CompletionTime: metav1.NewTime(start.Add(19 * time.Minute))}},
		{name: "installation that never completed", installation: hyperv1.ControlPlaneUpdateHistory{Version: "4.21.40", State: configv1.PartialUpdate, StartedTime: metav1.NewTime(start)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alert := episode{alertName: "KubePodNotReady", pendingSince: start.Add(8 * time.Minute), firedAt: start.Add(13 * time.Minute)}

			got := postUpgradeFindings(start.Add(2*time.Hour), []hyperv1.ControlPlaneUpdateHistory{tc.installation}, []episode{alert})

			require.Empty(t, got)
		})
	}
}

// Which alerts of the snapshot belong to an HCP. The HCP has the namespaces "hosted" and
// "control-plane" and upgraded to 4.21.40 two hours before the snapshot. An alert fires since
// one minute before the snapshot, or since ten days before it.
func TestCachedReaderPostUpgradeFindings(t *testing.T) {
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	const (
		thisHCP    = "/subscriptions/sub/resourcegroups/rg/providers/microsoft.redhatopenshift/hcpopenshiftclusters/customer"
		anotherHCP = "/subscriptions/sub/resourcegroups/rg/providers/microsoft.redhatopenshift/hcpopenshiftclusters/other"
	)
	type alert struct {
		namespace       string
		hcpResourceID   string
		alertName       string
		sinceTenDaysAgo bool
	}
	for _, tc := range []struct {
		name        string
		alerts      []alert
		noHistory   bool
		refreshedAt time.Time
		want        []PostUpgradeFinding
	}{
		{
			name:   "alert in the control-plane namespace",
			alerts: []alert{{namespace: "control-plane", alertName: "KubePodNotReady"}}, refreshedAt: now,
			want: []PostUpgradeFinding{{Version: "4.21.40", AlertName: "KubePodNotReady"}},
		},
		{
			name:   "alert in the hosted-cluster namespace",
			alerts: []alert{{namespace: "hosted", alertName: "KubePodNotReady"}}, refreshedAt: now,
			want: []PostUpgradeFinding{{Version: "4.21.40", AlertName: "KubePodNotReady"}},
		},
		{
			name:   "alert in the namespace of another HCP",
			alerts: []alert{{namespace: "another-control-plane", alertName: "KubePodNotReady"}}, refreshedAt: now,
			want: []PostUpgradeFinding{},
		},
		{
			name: "one finding per rule across namespaces",
			alerts: []alert{
				{namespace: "hosted", alertName: "KubePodNotReady"},
				{namespace: "control-plane", alertName: "KubePodNotReady"},
				{namespace: "control-plane", alertName: "KubeDeploymentRolloutStuck"},
			}, refreshedAt: now,
			want: []PostUpgradeFinding{{Version: "4.21.40", AlertName: "KubeDeploymentRolloutStuck"}, {Version: "4.21.40", AlertName: "KubePodNotReady"}},
		},
		{
			name: "rule already firing in the other namespace",
			alerts: []alert{
				{namespace: "hosted", alertName: "KubePodNotReady", sinceTenDaysAgo: true},
				{namespace: "control-plane", alertName: "KubePodNotReady"},
			}, refreshedAt: now,
			want: []PostUpgradeFinding{},
		},
		{
			name:   "alert naming the HCP without a namespace",
			alerts: []alert{{hcpResourceID: thisHCP, alertName: "KubePodNotReady"}}, refreshedAt: now,
			want: []PostUpgradeFinding{{Version: "4.21.40", AlertName: "KubePodNotReady"}},
		},
		{
			name:   "alert naming the HCP in its namespace",
			alerts: []alert{{namespace: "control-plane", hcpResourceID: thisHCP, alertName: "KubePodNotReady"}}, refreshedAt: now,
			want: []PostUpgradeFinding{{Version: "4.21.40", AlertName: "KubePodNotReady"}},
		},
		{
			name:   "alert naming the HCP in the namespace of another HCP",
			alerts: []alert{{namespace: "another-control-plane", hcpResourceID: thisHCP, alertName: "KubePodNotReady"}}, refreshedAt: now,
			want: []PostUpgradeFinding{},
		},
		{
			name:   "alert naming another HCP in this namespace",
			alerts: []alert{{namespace: "control-plane", hcpResourceID: anotherHCP, alertName: "KubePodNotReady"}}, refreshedAt: now,
			want: []PostUpgradeFinding{},
		},
		{
			name: "rule already firing for another HCP in this namespace does not count",
			alerts: []alert{
				{namespace: "control-plane", hcpResourceID: anotherHCP, alertName: "KubePodNotReady", sinceTenDaysAgo: true},
				{namespace: "control-plane", alertName: "KubePodNotReady"},
			}, refreshedAt: now,
			want: []PostUpgradeFinding{{Version: "4.21.40", AlertName: "KubePodNotReady"}},
		},
		{
			name:   "reporting window is judged as of the snapshot",
			alerts: []alert{{namespace: "control-plane", alertName: "KubePodNotReady"}}, refreshedAt: now.Add(22 * time.Hour),
			want: []PostUpgradeFinding{},
		},
		{
			name:   "no version history",
			alerts: []alert{{namespace: "control-plane", alertName: "KubePodNotReady"}}, noHistory: true, refreshedAt: now,
			want: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spc := &coreapi.ServiceProviderCluster{}
			var err error
			spc.ResourceID, err = azcorearm.ParseResourceID("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/customer/serviceProviderClusters/default")
			require.NoError(t, err)
			spc.Status.HostedClusterNamespace = "hosted"
			spc.Status.ControlPlaneNamespace = "control-plane"
			if !tc.noHistory {
				spc.Status.ControlPlaneVersionHistory = &[]hyperv1.ControlPlaneUpdateHistory{
					{Version: "4.21.40", State: configv1.CompletedUpdate, StartedTime: metav1.NewTime(now.Add(-2 * time.Hour)), CompletionTime: metav1.NewTime(now.Add(-1 * time.Hour))},
					{Version: "4.21.39", State: configv1.CompletedUpdate, StartedTime: metav1.NewTime(now.Add(-72 * time.Hour)), CompletionTime: metav1.NewTime(now.Add(-71 * time.Hour))},
				}
			}
			observed := &snapshot{refreshedAt: tc.refreshedAt, byNamespace: map[string][]episode{}, byHCPResourceID: map[string][]episode{}}
			for _, a := range tc.alerts {
				e := episode{alertName: a.alertName, hcpResourceID: a.hcpResourceID, pendingSince: now.Add(-5 * time.Minute), firedAt: now.Add(-time.Minute)}
				if a.sinceTenDaysAgo {
					e = episode{alertName: a.alertName, hcpResourceID: a.hcpResourceID, firedAt: now.Add(-240 * time.Hour)}
				}
				if len(a.namespace) == 0 {
					observed.byHCPResourceID[a.hcpResourceID] = append(observed.byHCPResourceID[a.hcpResourceID], e)
				} else {
					observed.byNamespace[a.namespace] = append(observed.byNamespace[a.namespace], e)
				}
			}
			cachedReader := &CachedReader{}
			cachedReader.episodes.Store(observed)

			got := cachedReader.PostUpgradeFindings(spc)

			slices.SortFunc(got, func(a, b PostUpgradeFinding) int { return strings.Compare(a.AlertName, b.AlertName) })
			require.Equal(t, tc.want, got)
		})
	}
}
