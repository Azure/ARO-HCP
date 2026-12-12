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
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// applyDesireFixture builds an ApplyDesire targeting a NodePool-like object;
// cond (may be nil) is installed as-is on .status.conditions.
func applyDesireFixture(name, namespace string, desireType kubeapplierapi.ApplyDesireType, conds ...metav1.Condition) *kubeapplierapi.ApplyDesire {
	return &kubeapplierapi.ApplyDesire{
		Spec: kubeapplierapi.ApplyDesireSpec{
			Type: desireType,
			TargetItem: kubeapplierapi.ResourceReference{
				Group:     "hypershift.openshift.io",
				Version:   "v1beta1",
				Resource:  "nodepools",
				Namespace: namespace,
				Name:      name,
			},
		},
		Status: kubeapplierapi.ApplyDesireStatus{Conditions: conds},
	}
}

// newCollectorForTest builds a desireCollector over two fresh stores.
// Objects are keyed by their target item's name, which is unique in every
// fixture below.
func newCollectorForTest() (*desireCollector, cache.Store, cache.Store) {
	applyStore := cache.NewStore(cache.KeyFunc(func(obj interface{}) (string, error) {
		return obj.(*kubeapplierapi.ApplyDesire).Spec.TargetItem.Name, nil
	}))
	readStore := cache.NewStore(cache.KeyFunc(func(obj interface{}) (string, error) {
		return obj.(*kubeapplierapi.ReadDesire).Spec.TargetItem.Name, nil
	}))
	return newDesireCollector(applyStore, readStore, prometheus.NewRegistry()), applyStore, readStore
}

func TestCollectStuckApplyDesires(t *testing.T) {
	now := time.Now()
	collector, applyStore, readStore := newCollectorForTest()

	stuckKubeAPI := applyDesireFixture("old-stuck", "ns-a",
		kubeapplierapi.ApplyDesireTypeServerSideApply,
		metav1.Condition{
			Type:               kubeapplierapi.ConditionTypeSuccessfullyApplied,
			Status:             metav1.ConditionFalse,
			Reason:             kubeapplierapi.ConditionReasonKubeAPIError,
			Message:            "namespaces \"ns-a\" not found",
			LastTransitionTime: metav1.NewTime(now.Add(-15 * time.Minute)),
		})
	stuckPreCheck := applyDesireFixture("newer-stuck", "ns-b",
		kubeapplierapi.ApplyDesireTypeServerSideApply,
		metav1.Condition{
			Type:               kubeapplierapi.ConditionTypeSuccessfullyApplied,
			Status:             metav1.ConditionFalse,
			Reason:             kubeapplierapi.ConditionReasonPreCheckFailed,
			Message:            "kubeContent is empty",
			LastTransitionTime: metav1.NewTime(now.Add(-2 * time.Minute)),
		})
	healthy := applyDesireFixture("healthy", "ns-c",
		kubeapplierapi.ApplyDesireTypeServerSideApply,
		metav1.Condition{
			Type:               kubeapplierapi.ConditionTypeSuccessfullyApplied,
			Status:             metav1.ConditionTrue,
			Reason:             kubeapplierapi.ConditionReasonNoErrors,
			Message:            "As expected.",
			LastTransitionTime: metav1.NewTime(now.Add(-1 * time.Hour)),
		})
	// Delete desires report SuccessfullyDeleted, not SuccessfullyApplied, and
	// WaitingForDeletion is an expected in-flight state — must not count as stuck.
	deleting := applyDesireFixture("mid-delete", "ns-d",
		kubeapplierapi.ApplyDesireTypeDelete,
		metav1.Condition{
			Type:               kubeapplierapi.ConditionTypeSuccessfullyDeleted,
			Status:             metav1.ConditionFalse,
			Reason:             kubeapplierapi.ConditionReasonWaitingForDeletion,
			LastTransitionTime: metav1.NewTime(now.Add(-1 * time.Hour)),
		},
		metav1.Condition{
			Type:               kubeapplierapi.ConditionTypeSuccessful,
			Status:             metav1.ConditionFalse,
			Reason:             kubeapplierapi.ConditionReasonWaitingForDeletion,
			LastTransitionTime: metav1.NewTime(now.Add(-1 * time.Hour)),
		})
	neverSynced := applyDesireFixture("no-conditions", "ns-e",
		kubeapplierapi.ApplyDesireTypeServerSideApply)

	for _, d := range []*kubeapplierapi.ApplyDesire{stuckKubeAPI, stuckPreCheck, healthy, deleting, neverSynced} {
		if err := applyStore.Add(d); err != nil {
			t.Fatalf("failed to add ApplyDesire to store: %v", err)
		}
	}

	failingRead := &kubeapplierapi.ReadDesire{
		Spec: kubeapplierapi.ReadDesireSpec{
			TargetItem: kubeapplierapi.ResourceReference{
				Group:    "",
				Resource: "configmaps",
				Name:     "mirrored",
			},
		},
		Status: kubeapplierapi.ReadDesireStatus{
			Conditions: []metav1.Condition{{
				Type:               kubeapplierapi.ConditionTypeSuccessful,
				Status:             metav1.ConditionFalse,
				Reason:             kubeapplierapi.ConditionReasonKubeAPIError,
				LastTransitionTime: metav1.NewTime(now.Add(-1 * time.Hour)),
			}},
		},
	}
	if err := readStore.Add(failingRead); err != nil {
		t.Fatalf("failed to add ReadDesire to store: %v", err)
	}

	stuck := collector.collect()

	if len(stuck) != 2 {
		t.Fatalf("expected 2 stuck desires, got %d: %+v", len(stuck), stuck)
	}
	// Oldest first.
	if stuck[0].Name != "old-stuck" || stuck[1].Name != "newer-stuck" {
		t.Errorf("expected stuck list ordered oldest first, got %q then %q", stuck[0].Name, stuck[1].Name)
	}
	if stuck[0].Namespace != "ns-a" || stuck[0].Reason != kubeapplierapi.ConditionReasonKubeAPIError {
		t.Errorf("unexpected first observation: %+v", stuck[0])
	}

	// Count per reason: only the canonical reasons may appear, so exactly two
	// series exist per gauge.
	if got := testutil.ToFloat64(collector.stuckCount.WithLabelValues(kubeapplierapi.ConditionReasonKubeAPIError)); got != 1 {
		t.Errorf("expected stuckCount{KubeAPIError}=1, got %v", got)
	}
	if got := testutil.ToFloat64(collector.stuckCount.WithLabelValues(kubeapplierapi.ConditionReasonPreCheckFailed)); got != 1 {
		t.Errorf("expected stuckCount{PreCheckFailed}=1, got %v", got)
	}
	if n := testutil.CollectAndCount(collector.stuckCount); n != 2 {
		t.Errorf("expected exactly 2 stuckCount series, got %d", n)
	}
	if n := testutil.CollectAndCount(collector.stuckMaxAge); n != 2 {
		t.Errorf("expected exactly 2 stuckMaxAge series, got %d", n)
	}

	// Max age per reason, with tolerance for the clock advancing into collect().
	tolerance := 5.0
	if got := testutil.ToFloat64(collector.stuckMaxAge.WithLabelValues(kubeapplierapi.ConditionReasonKubeAPIError)); got < 900-tolerance || got > 900+tolerance {
		t.Errorf("expected stuckMaxAge{KubeAPIError}≈900, got %v", got)
	}
	if got := testutil.ToFloat64(collector.stuckMaxAge.WithLabelValues(kubeapplierapi.ConditionReasonPreCheckFailed)); got < 120-tolerance || got > 120+tolerance {
		t.Errorf("expected stuckMaxAge{PreCheckFailed}≈120, got %v", got)
	}
}

func TestCollectStuckResetsWhenDesireRecovers(t *testing.T) {
	now := time.Now()
	collector, applyStore, _ := newCollectorForTest()

	d := applyDesireFixture("recovers", "ns-a",
		kubeapplierapi.ApplyDesireTypeServerSideApply,
		metav1.Condition{
			Type:               kubeapplierapi.ConditionTypeSuccessfullyApplied,
			Status:             metav1.ConditionFalse,
			Reason:             kubeapplierapi.ConditionReasonKubeAPIError,
			Message:            "namespaces \"ns-a\" not found",
			LastTransitionTime: metav1.NewTime(now.Add(-7 * time.Minute)),
		})
	if err := applyStore.Add(d); err != nil {
		t.Fatalf("failed to add ApplyDesire to store: %v", err)
	}

	if stuck := collector.collect(); len(stuck) != 1 {
		t.Fatalf("expected 1 stuck desire before recovery, got %d", len(stuck))
	}

	// The desire converges: same document, condition flipped to True.
	d.Status.Conditions = []metav1.Condition{{
		Type:               kubeapplierapi.ConditionTypeSuccessfullyApplied,
		Status:             metav1.ConditionTrue,
		Reason:             kubeapplierapi.ConditionReasonNoErrors,
		LastTransitionTime: metav1.NewTime(now),
	}}
	if err := applyStore.Update(d); err != nil {
		t.Fatalf("failed to update ApplyDesire in store: %v", err)
	}

	if stuck := collector.collect(); len(stuck) != 0 {
		t.Errorf("expected no stuck desires after recovery, got %d: %+v", len(stuck), stuck)
	}
	for _, reason := range []string{kubeapplierapi.ConditionReasonKubeAPIError, kubeapplierapi.ConditionReasonPreCheckFailed} {
		if got := testutil.ToFloat64(collector.stuckCount.WithLabelValues(reason)); got != 0 {
			t.Errorf("expected stuckCount{%s}=0 after recovery, got %v", reason, got)
		}
		if got := testutil.ToFloat64(collector.stuckMaxAge.WithLabelValues(reason)); got != 0 {
			t.Errorf("expected stuckMaxAge{%s}=0 after recovery, got %v", reason, got)
		}
	}
}

func TestCollectStuckWithoutTransitionTime(t *testing.T) {
	collector, applyStore, _ := newCollectorForTest()

	// A False SuccessfullyApplied condition with no LastTransitionTime cannot
	// be aged, but the failure must still be visible in the count.
	d := applyDesireFixture("no-timestamp", "ns-a",
		kubeapplierapi.ApplyDesireTypeServerSideApply,
		metav1.Condition{
			Type:    kubeapplierapi.ConditionTypeSuccessfullyApplied,
			Status:  metav1.ConditionFalse,
			Reason:  kubeapplierapi.ConditionReasonKubeAPIError,
			Message: "namespaces \"ns-a\" not found",
		})
	if err := applyStore.Add(d); err != nil {
		t.Fatalf("failed to add ApplyDesire to store: %v", err)
	}

	stuck := collector.collect()
	if len(stuck) != 1 {
		t.Fatalf("expected 1 stuck desire, got %d", len(stuck))
	}
	if stuck[0].Age != 0 {
		t.Errorf("expected age 0 for a condition without LastTransitionTime, got %v", stuck[0].Age)
	}
	if got := testutil.ToFloat64(collector.stuckCount.WithLabelValues(kubeapplierapi.ConditionReasonKubeAPIError)); got != 1 {
		t.Errorf("expected stuckCount{KubeAPIError}=1, got %v", got)
	}
	if got := testutil.ToFloat64(collector.stuckMaxAge.WithLabelValues(kubeapplierapi.ConditionReasonKubeAPIError)); got != 0 {
		t.Errorf("expected stuckMaxAge{KubeAPIError}=0, got %v", got)
	}
}

// capturingSink is a minimal logr.LogSink that records Info and Error calls so
// tests can assert on what — and whether — the collector logged.
type capturingSink struct {
	entries []capturedLog
}

type capturedLog struct {
	msg string
	kv  []any
}

func (s *capturingSink) Init(logr.RuntimeInfo) {}
func (s *capturingSink) Enabled(int) bool      { return true }
func (s *capturingSink) Info(_ int, msg string, kv ...any) {
	s.entries = append(s.entries, capturedLog{msg: msg, kv: kv})
}
func (s *capturingSink) Error(_ error, msg string, kv ...any) {
	s.entries = append(s.entries, capturedLog{msg: msg, kv: kv})
}

// WithName and WithValues are not exercised by the collector under test;
// returning the same sink keeps the recorded entries in one place.
func (s *capturingSink) WithName(string) logr.LogSink   { return s }
func (s *capturingSink) WithValues(...any) logr.LogSink { return s }

// find returns the recorded entry whose message and "name" field match.
func (s *capturingSink) find(msg, name string) *capturedLog {
	for i := range s.entries {
		e := &s.entries[i]
		if e.msg != msg {
			continue
		}
		for j := 0; j+1 < len(e.kv); j += 2 {
			if e.kv[j] == "name" && e.kv[j+1] == name {
				return e
			}
		}
	}
	return nil
}

// TestLogStuckDesires pins the collector's filter->log wiring end to end: the
// runbook's first investigation step greps kube-applier logs for the "apply
// desire stuck" line, so a silently broken wiring would strand the alert.
// It also covers the inclusive threshold boundary (Age == threshold logs).
func TestLogStuckDesires(t *testing.T) {
	now := time.Now()
	collector, applyStore, _ := newCollectorForTest()

	fixtures := []*kubeapplierapi.ApplyDesire{
		applyDesireFixture("truly-stuck", "ns-a",
			kubeapplierapi.ApplyDesireTypeServerSideApply,
			metav1.Condition{
				Type:               kubeapplierapi.ConditionTypeSuccessfullyApplied,
				Status:             metav1.ConditionFalse,
				Reason:             kubeapplierapi.ConditionReasonKubeAPIError,
				Message:            "namespaces \"ns-a\" not found",
				LastTransitionTime: metav1.NewTime(now.Add(-12 * time.Minute)),
			}),
		applyDesireFixture("at-threshold", "ns-b",
			kubeapplierapi.ApplyDesireTypeServerSideApply,
			metav1.Condition{
				Type:               kubeapplierapi.ConditionTypeSuccessfullyApplied,
				Status:             metav1.ConditionFalse,
				Reason:             kubeapplierapi.ConditionReasonKubeAPIError,
				Message:            "namespaces \"ns-b\" not found",
				LastTransitionTime: metav1.NewTime(now.Add(-stuckDesireLogThreshold)),
			}),
		applyDesireFixture("young-stuck", "ns-c",
			kubeapplierapi.ApplyDesireTypeServerSideApply,
			metav1.Condition{
				Type:               kubeapplierapi.ConditionTypeSuccessfullyApplied,
				Status:             metav1.ConditionFalse,
				Reason:             kubeapplierapi.ConditionReasonKubeAPIError,
				Message:            "namespaces \"ns-c\" not found",
				LastTransitionTime: metav1.NewTime(now.Add(-90 * time.Second)),
			}),
	}
	for _, d := range fixtures {
		if err := applyStore.Add(d); err != nil {
			t.Fatalf("failed to add ApplyDesire to store: %v", err)
		}
	}

	sink := &capturingSink{}
	ctx := utils.ContextWithLogger(t.Context(), logr.New(sink))
	collector.logStuckDesires(ctx)

	logged := sink.find("apply desire stuck", "truly-stuck")
	if logged == nil {
		t.Fatalf("expected a log line for the 12-minute-stuck desire, got %v", sink.entries)
	}
	if got := field(logged, "namespace"); got != "ns-a" {
		t.Errorf("expected namespace ns-a in stuck-desire log, got %v", got)
	}
	if got := field(logged, "reason"); got != kubeapplierapi.ConditionReasonKubeAPIError {
		t.Errorf("expected reason KubeAPIError in stuck-desire log, got %v", got)
	}
	if field(logged, "message") != nil {
		t.Errorf("stuck-desire log must not carry free-form message (redaction), got %v", field(logged, "message"))
	}
	if age, ok := field(logged, "age_seconds").(int); !ok || age < int((12*time.Minute).Seconds()) {
		t.Errorf("expected age_seconds >= 720 in stuck-desire log, got %v", field(logged, "age_seconds"))
	}

	// The threshold is inclusive: a desire exactly at it is logged.
	if sink.find("apply desire stuck", "at-threshold") == nil {
		t.Errorf("expected a log line for the desire exactly at the threshold")
	}
	// Below the threshold: visible in the gauge, never logged.
	if sink.find("apply desire stuck", "young-stuck") != nil {
		t.Errorf("did not expect a log line for the 90-second-stuck desire")
	}
	if got := testutil.ToFloat64(collector.stuckCount.WithLabelValues(kubeapplierapi.ConditionReasonKubeAPIError)); got != 3 {
		t.Errorf("expected stuckCount{KubeAPIError}=3 including the young desire, got %v", got)
	}
}

// TestLogStuckDesiresCapsPerPass pins the per-pass log cap. A management
// cluster hosts many HCPs and a cluster-wide fault stalls their desires
// together (ARO-30527's morning: 78 namespaces at once), so an uncapped pass
// would scale log volume with the size of the incident. The cap keeps the
// oldest offenders — the list is sorted oldest-first — and reports the rest as
// a count.
func TestLogStuckDesiresCapsPerPass(t *testing.T) {
	now := time.Now()
	collector, applyStore, _ := newCollectorForTest()

	const stuckCount = maxStuckDesiresLoggedPerPass + 5
	for i := range stuckCount {
		// Ages descend with i, so desire-0 is oldest and must survive the cap
		// while the last one must not.
		age := time.Duration(stuckCount-i)*time.Minute + stuckDesireLogThreshold
		d := applyDesireFixture(fmt.Sprintf("stuck-%02d", i), "ns-a",
			kubeapplierapi.ApplyDesireTypeServerSideApply,
			metav1.Condition{
				Type:               kubeapplierapi.ConditionTypeSuccessfullyApplied,
				Status:             metav1.ConditionFalse,
				Reason:             kubeapplierapi.ConditionReasonKubeAPIError,
				LastTransitionTime: metav1.NewTime(now.Add(-age)),
			})
		if err := applyStore.Add(d); err != nil {
			t.Fatalf("failed to add ApplyDesire to store: %v", err)
		}
	}

	sink := &capturingSink{}
	collector.logStuckDesires(utils.ContextWithLogger(t.Context(), logr.New(sink)))

	var named int
	for _, e := range sink.entries {
		if e.msg == "apply desire stuck" {
			named++
		}
	}
	if named != maxStuckDesiresLoggedPerPass {
		t.Errorf("expected exactly %d desires named per pass, got %d", maxStuckDesiresLoggedPerPass, named)
	}
	// Oldest-first ordering decides which ones survive the cap.
	if sink.find("apply desire stuck", "stuck-00") == nil {
		t.Errorf("expected the oldest desire to be named")
	}
	if sink.find("apply desire stuck", fmt.Sprintf("stuck-%02d", stuckCount-1)) != nil {
		t.Errorf("expected the youngest desire to be dropped by the cap")
	}
	// The overflow is reported, not silently dropped. It carries no "name"
	// field, so match on the message alone rather than via sink.find.
	var overflow *capturedLog
	for i := range sink.entries {
		if sink.entries[i].msg == "apply desires stuck, further targets not listed" {
			overflow = &sink.entries[i]
			break
		}
	}
	if overflow == nil {
		t.Fatalf("expected an overflow summary line, got %v", sink.entries)
	}
	if got := field(overflow, "total"); got != stuckCount {
		t.Errorf("expected overflow total=%d, got %v", stuckCount, got)
	}
	if got := field(overflow, "logged"); got != maxStuckDesiresLoggedPerPass {
		t.Errorf("expected overflow logged=%d, got %v", maxStuckDesiresLoggedPerPass, got)
	}
}

// field returns the value recorded under key in a captured entry.
func field(e *capturedLog, key string) any {
	for j := 0; j+1 < len(e.kv); j += 2 {
		if e.kv[j] == key {
			return e.kv[j+1]
		}
	}
	return nil
}
