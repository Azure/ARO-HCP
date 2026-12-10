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

package version

import (
	"testing"

	"github.com/blang/semver/v4"
	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	hsv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
)

func TestValidateControlPlaneMinorUpgrade(t *testing.T) {
	for _, tc := range []struct {
		name, source, target string
		wantErr              string
	}{
		{name: "patch", source: "4.19.1", target: "4.19.2"},
		{name: "equal", source: "4.19.1", target: "4.19.1"},
		{name: "minor", source: "4.19.1", target: "4.20.2"},
		{name: "single major", source: "4.99.1", target: "5.0.0"},
		{name: "prerelease target", source: "4.22.11", target: "5.0.0-ec.6"},
		// Same release line, so the minor gate does not apply and classification
		// stops here. A nightly sorts below a stable release of the same minor
		// even when its content is ahead; whether the target is genuinely newer
		// is admission's and the version selector's call, not this classifier's.
		{name: "same minor with prerelease target", source: "4.22.5", target: "4.22.0-0.nightly-2026-10-20"},
		{name: "lower patch", source: "4.19.2", target: "4.19.1"},
		{name: "lower minor", source: "4.20.1", target: "4.19.1", wantErr: "downgrade"},
		{name: "lower major", source: "5.0.0", target: "4.20.0", wantErr: "downgrade"},
		{name: "major jump", source: "4.19.1", target: "6.0.0", wantErr: "only single major"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateControlPlaneMinorUpgrade(semver.MustParse(tc.source), semver.MustParse(tc.target))
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestControlPlaneUpgradeConditions(t *testing.T) {
	condition := func(kind string, status metav1.ConditionStatus, reason string) metav1.Condition {
		return metav1.Condition{Type: kind, Status: status, Reason: reason, Message: "original diagnostic"}
	}
	reconciliation := string(hsv1beta1.ReconciliationActive)
	upgradeable := string(hsv1beta1.ClusterVersionUpgradeable)
	active := condition(reconciliation, metav1.ConditionTrue, "AsExpected")
	for _, tc := range []struct {
		name       string
		conditions []metav1.Condition
		eligible   bool
		wantErr    string
	}{
		{name: "missing reconciliation takes precedence", wantErr: reconciliation},
		{name: "missing minor condition", conditions: []metav1.Condition{active}, wantErr: upgradeable},
		{name: "minor true", conditions: []metav1.Condition{active, condition(upgradeable, metav1.ConditionTrue, "")}, eligible: true},
		{name: "admin ack permits forced upgrade", conditions: []metav1.Condition{active, condition(upgradeable, metav1.ConditionFalse, "AdminAckRequired")}, eligible: true},
		{name: "old updating reason", conditions: []metav1.Condition{active, condition(upgradeable, metav1.ConditionFalse, "UpdateInProgress")}, eligible: true},
		{name: "new updating reason", conditions: []metav1.Condition{active, condition(upgradeable, metav1.ConditionFalse, "ClusterVersionUpdating")}, eligible: true},
		{name: "unknown passes", conditions: []metav1.Condition{active, condition(upgradeable, metav1.ConditionUnknown, "Blocked")}, eligible: true},
		{name: "empty status passes", conditions: []metav1.Condition{active, condition(upgradeable, "", "Blocked")}, eligible: true},
		{name: "unexpected status passes", conditions: []metav1.Condition{active, condition(upgradeable, "Unexpected", "Blocked")}, eligible: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decision, err := evaluateControlPlaneMinorUpgradeDecision(tc.conditions)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.False(t, decision.eligible)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.eligible, decision.eligible)
		})
	}
	for _, status := range []metav1.ConditionStatus{metav1.ConditionFalse, metav1.ConditionUnknown, "", "Unexpected"} {
		t.Run("reconciliation blocks "+string(status), func(t *testing.T) {
			blocked := condition(reconciliation, status, "Paused")
			// A missing minor condition must not replace the reconciliation decision.
			decision, err := evaluateControlPlaneMinorUpgradeDecision([]metav1.Condition{blocked})
			require.NoError(t, err)
			require.Equal(t, controlPlaneMinorUpgradeDecision{conditionType: reconciliation, reason: "Paused", message: "original diagnostic"}, decision)
		})
	}
	for _, reason := range []string{"Blocked", "", "adminackrequired", "updateinprogress", "clusterversionupdating"} {
		t.Run("minor blocks reason "+reason, func(t *testing.T) {
			blocked := condition(upgradeable, metav1.ConditionFalse, reason)
			decision, err := evaluateControlPlaneMinorUpgradeDecision([]metav1.Condition{active, blocked})
			require.NoError(t, err)
			require.Equal(t, controlPlaneMinorUpgradeDecision{conditionType: upgradeable, reason: reason, message: "original diagnostic"}, decision)
		})
	}
}
