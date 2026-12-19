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

package app

import (
	"context"
	"sort"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const desireCollectInterval = 30 * time.Second

// stuckDesireLogThreshold is how long an ApplyDesire may stay not successfully
// applied before the collector starts logging about it. It sits well above the
// observed ceiling of the benign namespace-creation race (~53 s on dev,
// n=2110) and far below the 60-minute default create-operation deadline
// (internal/admission: defaultCreateOperationCompletionDeadlineDuration), so
// only genuinely stuck desires ever produce log lines.
const stuckDesireLogThreshold = 5 * time.Minute

// maxStuckDesiresLoggedPerPass caps how many stuck desires one collector pass
// names individually. A management cluster hosts many HCPs and a cluster-wide
// fault stalls their desires together — ARO-30527's own morning had 78
// namespaces failing at once — so logging every stuck desire every 30 s scales
// the log volume with the size of the incident, exactly when the logging
// pipeline is least able to absorb it. The list is sorted oldest-first, so the
// capped lines are the ones worth reading; the overflow is reported as a count
// rather than dropped silently.
const maxStuckDesiresLoggedPerPass = 10

// stuckApplyDesire is the collector's bookkeeping for one ApplyDesire whose
// SuccessfullyApplied condition is False: enough to log the identity of the
// stuck target and why it last failed.
//
// The condition's free-form Message is deliberately not carried here. It can
// echo values from the rejected manifest, nothing outside Cosmos needs it, and
// keeping it off this struct means a future log line cannot pick it up by
// accident. Operators read it from status.conditions (see the runbook).
type stuckApplyDesire struct {
	Name      string
	Namespace string
	Reason    string
	Age       time.Duration
}

type stuckReasonStats struct {
	count      float64
	maxAgeSecs float64
}

type desireCollector struct {
	applyStore       cache.Store
	readStore        cache.Store
	total            *prometheus.GaugeVec
	stuckCount       *prometheus.GaugeVec
	stuckMaxAge      *prometheus.GaugeVec
	lastStuckReasons map[string]struct{}
	operationMetrics *desireOperationMetrics
}

func newDesireCollector(
	applyStore, readStore cache.Store,
	registerer prometheus.Registerer,
) *desireCollector {
	return &desireCollector{
		applyStore:       applyStore,
		readStore:        readStore,
		lastStuckReasons: map[string]struct{}{},
		total: promauto.With(registerer).NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "kube_applier_desires",
				Help: "Number of desire objects where the given condition is True, by type and condition.",
			},
			[]string{"type", "condition"},
		),
		stuckCount: promauto.With(registerer).NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "kube_applier_apply_desires_stuck",
				Help: "Number of ApplyDesires whose SuccessfullyApplied condition is False, by condition reason.",
			},
			[]string{"reason"},
		),
		stuckMaxAge: promauto.With(registerer).NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "kube_applier_apply_desire_stuck_max_age_seconds",
				Help: "Seconds since the oldest ApplyDesire flipped its SuccessfullyApplied condition to False, by condition reason. The age comes from the condition's LastTransitionTime, which only moves when the status flips, so seconds-long apply races do not inflate it.",
			},
			[]string{"reason"},
		),
		operationMetrics: newDesireOperationMetrics(registerer),
	}
}

func (c *desireCollector) Run(ctx context.Context) {
	defer utilruntime.HandleCrash()
	wait.UntilWithContext(ctx, c.logStuckDesires, desireCollectInterval)
}

// logStuckDesires is the collector's per-pass side effect on top of the gauge
// recompute in collect: it logs every currently stuck ApplyDesire old enough
// to warrant it, oldest first.
func (c *desireCollector) logStuckDesires(ctx context.Context) {
	logger := utils.LoggerFromContext(ctx)
	stuck := filterStuckApplyDesires(c.collect(), stuckDesireLogThreshold)
	for i, sd := range stuck {
		if i == maxStuckDesiresLoggedPerPass {
			logger.Info("apply desires stuck, further targets not listed",
				"logged", maxStuckDesiresLoggedPerPass,
				"total", len(stuck),
			)
			break
		}
		logStuckApplyDesire(logger, sd)
	}
}

// collect recomputes the desire gauges from the informer stores and returns
// every currently stuck ApplyDesire, oldest first, for its caller to log.
func (c *desireCollector) collect() []stuckApplyDesire {
	counts := initCounts()

	// One clock read for the whole pass keeps the per-reason ages consistent
	// with each other and with the returned observations.
	now := time.Now()
	stuck := initStuckReasonStats()
	var stuckList []stuckApplyDesire

	for _, obj := range c.applyStore.List() {
		if d, ok := obj.(*kubeapplierapi.ApplyDesire); ok {
			countTrueConditions(counts["apply"], d.Status.Conditions)
			// Record operation-level metrics for ApplyDesires
			c.operationMetrics.recordApplyDesireOperation(d)
			if sd, ok := stuckApplyDesireFrom(d, now); ok {
				stuckList = append(stuckList, sd)
				stats := stuck[sd.Reason]
				stats.count++
				stats.maxAgeSecs = max(stats.maxAgeSecs, sd.Age.Seconds())
				stuck[sd.Reason] = stats
			}
		}
	}
	for _, obj := range c.readStore.List() {
		if d, ok := obj.(*kubeapplierapi.ReadDesire); ok {
			countTrueConditions(counts["read"], d.Status.Conditions)
			// Record operation-level metrics for ReadDesires
			c.operationMetrics.recordReadDesireOperation(d)
		}
	}

	for desireType, condMap := range counts {
		for condType, n := range condMap {
			c.total.With(prometheus.Labels{
				"type":      desireType,
				"condition": condType,
			}).Set(n)
		}
	}

	// Export per-reason gauges. Everything observed this pass is Set to its
	// current value; a reason that carried a value last pass but is gone now
	// (desire recovered or torn down with its cluster) is Set to zero
	// explicitly. Reset() is deliberately not used: it drops every series and
	// recreates them microseconds later, so a Prometheus scrape — or a ctx
	// cancellation — interleaving in that window would see no stuck series at
	// all, and with a deliberately for-less alert one such gap can resolve and
	// re-fire an incident. initStuckReasonStats pre-seeds the canonical
	// failure reasons, so the series an alert evaluates are always present,
	// mirroring how the total gauge handles its fixed label domain.
	for reason, stats := range stuck {
		c.stuckCount.WithLabelValues(reason).Set(stats.count)
		c.stuckMaxAge.WithLabelValues(reason).Set(stats.maxAgeSecs)
		c.lastStuckReasons[reason] = struct{}{}
	}
	for reason := range c.lastStuckReasons {
		if _, ok := stuck[reason]; !ok {
			c.stuckCount.WithLabelValues(reason).Set(0)
			c.stuckMaxAge.WithLabelValues(reason).Set(0)
			delete(c.lastStuckReasons, reason)
		}
	}

	sort.Slice(stuckList, func(i, j int) bool {
		return stuckList[i].Age > stuckList[j].Age
	})
	return stuckList
}

// stuckApplyDesireFrom extracts the stuck view of an ApplyDesire. The second
// return value reports whether the desire is stuck at all. A desire is stuck
// when its SuccessfullyApplied condition is False. Delete desires report
// SuccessfullyDeleted instead — and waiting-for-deletion is an expected
// in-flight state, not a stuck apply — so they never register here.
func stuckApplyDesireFrom(d *kubeapplierapi.ApplyDesire, now time.Time) (stuckApplyDesire, bool) {
	cond := meta.FindStatusCondition(d.Status.Conditions, kubeapplierapi.ConditionTypeSuccessfullyApplied)
	if cond == nil || cond.Status != metav1.ConditionFalse {
		return stuckApplyDesire{}, false
	}

	// LastTransitionTime, by meta.SetStatusCondition's contract, only moves
	// when the condition status flips. now - LastTransitionTime therefore
	// measures how long the desire has been *continuously* not successfully
	// applied, rather than how long since its (possibly rewriting on every
	// retry) failure message was last observed — which is what distinguishes a
	// stuck desire from one that is actively retrying.
	age := time.Duration(0)
	if !cond.LastTransitionTime.IsZero() {
		age = now.Sub(cond.LastTransitionTime.Time)
	}

	return stuckApplyDesire{
		Name:      d.Spec.TargetItem.Name,
		Namespace: d.Spec.TargetItem.Namespace,
		Reason:    cond.Reason,
		Age:       age,
	}, true
}

// filterStuckApplyDesires keeps only the observations old enough to log.
func filterStuckApplyDesires(stuck []stuckApplyDesire, threshold time.Duration) []stuckApplyDesire {
	var pastThreshold []stuckApplyDesire
	for _, sd := range stuck {
		if sd.Age >= threshold {
			pastThreshold = append(pastThreshold, sd)
		}
	}
	return pastThreshold
}

// logStuckApplyDesire records one stuck desire where an operator will find it.
// The ARO-30527 reproducer failed silently — the desire's condition carried the
// apiserver's rejection but no sync-error line was ever logged — so this log is
// the place the rejection finally becomes discoverable outside Cosmos. The free-
// form apiserver message is intentionally omitted (it can echo user-supplied
// values and is already persisted in the desire's status.conditions in Cosmos);
// the log carries only the target identity, reason, and age — enough to locate
// the desire, not to leak its payload.
func logStuckApplyDesire(logger logr.Logger, sd stuckApplyDesire) {
	logger.Info("apply desire stuck",
		"name", sd.Name,
		"namespace", sd.Namespace,
		"reason", sd.Reason,
		"age_seconds", int(sd.Age.Truncate(time.Second).Seconds()),
	)
}

// initCounts pre-seeds all label combinations to 0 so gauges go to zero when
// desires disappear. Condition types are per desire type: ApplyDesires report the
// operation-specific SuccessfullyApplied / SuccessfullyDeleted conditions (plus
// the legacy Successful) while ReadDesires only report Successful.
func initCounts() map[string]map[string]float64 {
	condTypesByDesireType := map[string][]string{
		"apply": {
			kubeapplierapi.ConditionTypeSuccessful,
			kubeapplierapi.ConditionTypeSuccessfullyApplied,
			kubeapplierapi.ConditionTypeSuccessfullyDeleted,
			kubeapplierapi.ConditionTypeDegraded,
		},
		"read": {
			kubeapplierapi.ConditionTypeSuccessful,
			kubeapplierapi.ConditionTypeDegraded,
		},
	}
	counts := map[string]map[string]float64{}
	for desireType, condTypes := range condTypesByDesireType {
		counts[desireType] = map[string]float64{}
		for _, cond := range condTypes {
			counts[desireType][cond] = 0
		}
	}
	return counts
}

// initStuckReasonStats pre-seeds the canonical SuccessfullyApplied=False
// reasons so their gauge series exist (at zero) even when nothing is stuck.
// Any other reason observed on a stuck desire is added dynamically by collect.
func initStuckReasonStats() map[string]stuckReasonStats {
	return map[string]stuckReasonStats{
		kubeapplierapi.ConditionReasonKubeAPIError:   {},
		kubeapplierapi.ConditionReasonPreCheckFailed: {},
	}
}

func countTrueConditions(counts map[string]float64, conditions []metav1.Condition) {
	for _, cond := range conditions {
		if cond.Status == metav1.ConditionTrue {
			if _, ok := counts[cond.Type]; ok {
				counts[cond.Type]++
			}
		}
	}
}
