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
	"time"

	"k8s.io/apimachinery/pkg/util/sets"

	configv1 "github.com/openshift/api/config/v1"
	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
)

// The durations below decide when an alert counts as new since an upgrade.
// docs/controllers/post-upgrade-alert-evidence.md has the measurements behind them.

// reportingWindow is how long after its start Backend reports on an upgrade, so that an
// incident does not stay open for an old upgrade. The value is a policy choice and was not
// measured.
const reportingWindow = 24 * time.Hour

// alreadyFiringLookback is how far before the start of an upgrade an alert that was pending or
// firing under another version counts as already firing. The value is a policy choice and was not measured.
const alreadyFiringLookback = 24 * time.Hour

// settlingTime is how long after an upgrade completed an alert has to keep firing to count.
// A rollout raises alerts that clear on their own. In historical data none of them was still
// firing 11 minutes after completion. The slowest resolved after 10 minutes, and Azure takes
// about 5 of those minutes to resolve an alert whose condition has cleared. A shorter value
// opens incidents for healthy upgrades; a longer one only delays the report.
const settlingTime = 11 * time.Minute

// latestSettlePoint is how long after its start an upgrade settles at the latest, completed
// or not. It makes an upgrade that never completes reportable. No measured upgrade that
// completed took longer than 35 minutes, and with this value an upgrade of up to 49 minutes
// keeps its full settling time. A shorter value cuts the settling time of slow upgrades; a
// longer one delays the report on a stuck upgrade.
const latestSettlePoint = 60 * time.Minute

// deliveryDelay is how long after its settle point an upgrade is first reported on. In
// historical data a resolution reached Kusto 3m28s after it happened in the median, and
// 5m34s at most. Until it arrives, its alert looks as if it still fires, so judging at the
// settle point itself would report alerts that resolved in time.
const deliveryDelay = 6 * time.Minute

// PostUpgradeFinding identifies an alert rule that started firing during or after a
// control-plane upgrade, was not pending or firing for the same workload under another version
// before it, and was still firing when the upgrade settled. It records that the two coincided, not that the upgrade caused the alert.
type PostUpgradeFinding struct {
	// Version is the exact version the control plane upgraded to.
	Version string
	// AlertName is the name of the alert rule.
	AlertName string
}

// PostUpgradeFindings returns the findings for the upgrades of one HCP whose reporting window
// is open. An upgrade settles 11 minutes after it completed, at the latest 60 minutes after it
// started, and is reported on from 6 minutes later until 24 hours after it started. Windows are evaluated
// as of the snapshot's refresh, so a failing refresh leaves the result unchanged. Call it only
// after HasSynced.
//
// spc is the ServiceProviderCluster of the HCP. Its status holds the version history and the
// two namespaces of the HCP.
func (c *CachedReader) PostUpgradeFindings(spc *coreapi.ServiceProviderCluster) []PostUpgradeFinding {
	if spc.Status.ControlPlaneVersionHistory == nil {
		return nil
	}
	observed := c.episodes.Load()
	findings := postUpgradeFindings(observed.refreshedAt, *spc.Status.ControlPlaneVersionHistory, observed.episodesOf(spc))
	result := make([]PostUpgradeFinding, 0, len(findings))
	for finding := range findings {
		result = append(result, finding)
	}
	return result
}

// postUpgradeFindings returns the findings of one HCP as a set.
//
//   - now is the time of the snapshot that the episodes come from. The reporting windows are
//     judged against it.
//   - history is the control-plane version history of the HCP. Its order does not matter.
//   - episodes are the alerts of the HCP.
//
// The attempt that completed first is the installation. Every attempt that started after that
// completion is an upgrade, whether it completed or not.
func postUpgradeFindings(now time.Time, history []hyperv1.ControlPlaneUpdateHistory, episodes []episode) map[PostUpgradeFinding]struct{} {
	// firstCompletion is when the installation completed.
	var firstCompletion time.Time
	for _, attempt := range history {
		if !completedAttempt(attempt) {
			continue
		}
		completion := attempt.CompletionTime.Time
		if firstCompletion.IsZero() || completion.Before(firstCompletion) {
			firstCompletion = completion
		}
	}
	findings := make(map[PostUpgradeFinding]struct{})
	for _, attempt := range history {
		start := attempt.StartedTime.Time
		// The installation, and everything before it completed, is not an upgrade.
		if len(attempt.Version) == 0 || start.IsZero() || firstCompletion.IsZero() || !firstCompletion.Before(start) {
			continue
		}
		// The upgrade settles settlingTime after it completed, at the latest latestSettlePoint
		// after it started.
		settled := start.Add(latestSettlePoint)
		if completedAttempt(attempt) && attempt.CompletionTime.Add(settlingTime).Before(settled) {
			settled = attempt.CompletionTime.Add(settlingTime)
		}
		// Nothing is reported outside the reporting window.
		if now.Before(settled.Add(deliveryDelay)) || !now.Before(start.Add(reportingWindow)) {
			continue
		}
		// next is the start of the attempt that followed this one. It is zero for the latest
		// attempt. An alert belongs to the latest attempt that started at or before it became
		// pending.
		var next time.Time
		for _, later := range history {
			if s := later.StartedTime.Time; s.After(start) && (next.IsZero() || s.Before(next)) {
				next = s
			}
		}
		collectNewAlerts(findings, history, attempt.Version, start, settled, next, now, episodes)
	}
	return findings
}

// completedAttempt reports whether a history entry is an attempt that completed: it has a
// version, and a completion time that is not before its start time.
func completedAttempt(attempt hyperv1.ControlPlaneUpdateHistory) bool {
	return attempt.State == configv1.CompletedUpdate && len(attempt.Version) > 0 && !attempt.StartedTime.IsZero() && !attempt.CompletionTime.IsZero() && !attempt.CompletionTime.Before(&attempt.StartedTime)
}

// versionAt returns the version of the attempt in history that was running at t. It is empty
// before the first attempt.
func versionAt(history []hyperv1.ControlPlaneUpdateHistory, t time.Time) string {
	var version string
	var latest time.Time
	for _, attempt := range history {
		if s := attempt.StartedTime.Time; !s.IsZero() && !s.After(t) && s.After(latest) {
			version, latest = attempt.Version, s
		}
	}
	return version
}

// ruleAndWorkload is what an alert is about: its rule and the workload it names. The workload
// is empty for an alert that names none.
type ruleAndWorkload struct {
	alertName string
	workload  string
}

// collectNewAlerts adds a finding for every alert that is new since one upgrade attempt.
//
//   - findings receives the result.
//   - history is the control-plane version history of the HCP. It tells which version was
//     running when an earlier alert arose.
//   - version is the version of the attempt.
//   - start is when the attempt started.
//   - settled is the settle point of the attempt.
//   - next is when the following attempt started, or zero for the latest attempt.
//   - now is the time of the snapshot that the episodes come from.
//   - episodes are the alerts of the HCP.
func collectNewAlerts(findings map[PostUpgradeFinding]struct{}, history []hyperv1.ControlPlaneUpdateHistory, version string, start, settled, next, now time.Time, episodes []episode) {
	// Phase 1 finds what was already there before the upgrade. It produces the rule and workload
	// of every alert that arose before the start, was not resolved before the lookback, and arose
	// under another version. An alert that arose under an earlier attempt at this version says
	// nothing about the time before it, so it does not count. An alert that names no workload
	// only matches alerts of its rule that name none either.
	alreadyFiring := sets.New[ruleAndWorkload]()
	lookbackStart := start.Add(-alreadyFiringLookback)
	for _, e := range episodes {
		// arose is when the alert became pending, or when it fired if that is unknown. An alert
		// that was pending before the start counts even if it only fired after it.
		arose := e.pendingSince
		if arose.IsZero() {
			arose = e.firedAt
		}
		aroseBeforeStart := arose.Before(start)
		unresolvedInLookback := e.resolvedAt.IsZero() || e.resolvedAt.After(lookbackStart)
		if !aroseBeforeStart || !unresolvedInLookback {
			continue
		}
		if versionAt(history, arose) != version {
			alreadyFiring.Insert(ruleAndWorkload{alertName: e.alertName, workload: e.workload})
		}
	}

	// Phase 2 reports the alerts that are new. It adds a finding for every alert whose rule and
	// workload were not already firing, that became pending during this attempt, and that still
	// fired after the settle point.
	for _, e := range episodes {
		if alreadyFiring.Has(ruleAndWorkload{alertName: e.alertName, workload: e.workload}) {
			continue
		}
		// An alert with an unknown pending time cannot be placed in an attempt.
		if e.pendingSince.IsZero() {
			continue
		}
		// The alert belongs to this attempt when it became pending at or after its start and
		// before the next attempt started.
		pendingInAttempt := !e.pendingSince.Before(start) && (next.IsZero() || e.pendingSince.Before(next))
		// An alert that fired after the snapshot time is left to the next snapshot.
		firedBySnapshot := !e.firedAt.After(now)
		// The alert counts when it is still firing, or resolved only after the settle point.
		firingAfterSettlePoint := e.resolvedAt.IsZero() || e.resolvedAt.After(settled)
		if pendingInAttempt && firedBySnapshot && firingAfterSettlePoint {
			findings[PostUpgradeFinding{Version: version, AlertName: e.alertName}] = struct{}{}
		}
	}
}
