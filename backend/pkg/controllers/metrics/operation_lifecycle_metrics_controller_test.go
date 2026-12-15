// Copyright 2026 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package metrics

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
)

const testClusterExternalID = "/subscriptions/sub-1/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster-1"

type stubSubscriptionLister struct {
	subscriptions map[string]*coreapi.Subscription
}

func (s *stubSubscriptionLister) List(_ context.Context) ([]*coreapi.Subscription, error) {
	var out []*coreapi.Subscription
	for _, sub := range s.subscriptions {
		out = append(out, sub)
	}
	return out, nil
}

func (s *stubSubscriptionLister) Get(_ context.Context, subscriptionID string) (*coreapi.Subscription, error) {
	sub, ok := s.subscriptions[subscriptionID]
	if !ok {
		return nil, cosmosstorageutils.NewNotFoundError()
	}
	return sub, nil
}

const (
	testInternalAFEC = "Microsoft.Foo/Internal"
	testOtherAFEC    = "Microsoft.Foo/Other"
)

func subscriptionWithFeatures(features ...coreapi.Feature) *coreapi.Subscription {
	return &coreapi.Subscription{Properties: &coreapi.SubscriptionProperties{RegisteredFeatures: &features}}
}

func feature(name, state string) coreapi.Feature {
	return coreapi.Feature{Name: ptr.To(name), State: ptr.To(state)}
}

func internalSubscription() *coreapi.Subscription {
	return subscriptionWithFeatures(feature(testInternalAFEC, "Registered"))
}

var (
	testLeaderStart = time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	afterLeader     = testLeaderStart.Add(time.Minute)
)

func newTestLifecycleHandler(t *testing.T, subscriptions map[string]*coreapi.Subscription, afecFlags []string) (*operationLifecycleMetricsHandler, *prometheus.Registry) {
	t.Helper()

	reg := prometheus.NewRegistry()
	handler, ok := NewOperationLifecycleMetricsHandler(reg, &stubSubscriptionLister{subscriptions: subscriptions}, afecFlags).(*operationLifecycleMetricsHandler)
	require.True(t, ok)
	handler.RecordRunStart(testLeaderStart)
	return handler, reg
}

func totalValue(h *operationLifecycleMetricsHandler, operationType, phase, subscriptionType string) float64 {
	return testutil.ToFloat64(h.total.WithLabelValues("microsoft.redhatopenshift/hcpopenshiftclusters", operationType, phase, subscriptionType))
}

func startedValue(h *operationLifecycleMetricsHandler, operationType, subscriptionType string) float64 {
	return testutil.ToFloat64(h.started.WithLabelValues("microsoft.redhatopenshift/hcpopenshiftclusters", operationType, subscriptionType))
}

func durationSampleCount(t *testing.T, reg *prometheus.Registry, operationType, phase, subscriptionType string) (uint64, []uint64) {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() != "backend_resource_operation_duration_seconds" {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["resource_type"] == "microsoft.redhatopenshift/hcpopenshiftclusters" &&
				labels["operation_type"] == operationType && labels["phase"] == phase && labels["subscription_type"] == subscriptionType {
				var cumulative []uint64
				for _, bucket := range metric.GetHistogram().GetBucket() {
					cumulative = append(cumulative, bucket.GetCumulativeCount())
				}
				return metric.GetHistogram().GetSampleCount(), cumulative
			}
		}
	}
	t.Fatalf("histogram series not found")
	return 0, nil
}

func TestOperationLifecycleMetricsHandler_ZeroInitializedSeries(t *testing.T) {
	handler, _ := newTestLifecycleHandler(t, nil, nil)

	// 11 known operations (cluster 5, nodepool 3, externalauth 3) times 2
	// subscription types gives 22 started series, and times 3 terminal
	// phases gives 66 total and duration series.
	require.Equal(t, 66, testutil.CollectAndCount(handler.total))
	require.Equal(t, 66, testutil.CollectAndCount(handler.duration))
	require.Equal(t, 22, testutil.CollectAndCount(handler.started))
	require.Equal(t, 0.0, totalValue(handler, "requestcredential", "failed", "customer"))
	require.Equal(t, 0.0, testutil.ToFloat64(handler.total.WithLabelValues("microsoft.redhatopenshift/hcpopenshiftclusters/nodepools", "delete", "canceled", "internal")))
	require.Equal(t, 0.0, testutil.ToFloat64(handler.started.WithLabelValues("microsoft.redhatopenshift/hcpopenshiftclusters/externalauths", "update", "internal")))
}

func TestOperationLifecycleMetricsHandler_TerminalPhases(t *testing.T) {
	tests := []struct {
		status coreapi.ProvisioningState
		phase  string
	}{
		{coreapi.ProvisioningStateSucceeded, "succeeded"},
		{coreapi.ProvisioningStateFailed, "failed"},
		{coreapi.ProvisioningStateCanceled, "canceled"},
	}
	for _, tt := range tests {
		t.Run(tt.phase, func(t *testing.T) {
			handler, reg := newTestLifecycleHandler(t, nil, nil)
			op := newTestOperation(t, "op-1", coreapi.OperationRequestCreate, tt.status, testClusterExternalID, afterLeader, afterLeader.Add(25*time.Minute))

			handler.Sync(context.Background(), op)

			require.Equal(t, 1.0, totalValue(handler, "create", tt.phase, "customer"))
			require.Equal(t, 1.0, startedValue(handler, "create", "customer"))
			count, buckets := durationSampleCount(t, reg, "create", tt.phase, "customer")
			require.Equal(t, uint64(1), count)
			// 25 minutes lands in the 1800s bucket (index 6) and not in 1200s (index 5).
			require.Equal(t, uint64(0), buckets[5])
			require.Equal(t, uint64(1), buckets[6])
		})
	}
}

func TestOperationLifecycleMetricsHandler_NonTerminalOnlyCountsStarted(t *testing.T) {
	handler, reg := newTestLifecycleHandler(t, nil, nil)
	op := newTestOperation(t, "op-1", coreapi.OperationRequestDelete, coreapi.ProvisioningStateDeleting, testClusterExternalID, afterLeader, afterLeader)

	handler.Sync(context.Background(), op)

	require.Equal(t, 1.0, startedValue(handler, "delete", "customer"))
	for _, phase := range []string{"succeeded", "failed", "canceled"} {
		require.Equal(t, 0.0, totalValue(handler, "delete", phase, "customer"))
		count, _ := durationSampleCount(t, reg, "delete", phase, "customer")
		require.Equal(t, uint64(0), count)
	}
}

func TestOperationLifecycleMetricsHandler_CountsOncePerOperation(t *testing.T) {
	handler, reg := newTestLifecycleHandler(t, nil, nil)
	op := newTestOperation(t, "op-1", coreapi.OperationRequestCreate, coreapi.ProvisioningStateProvisioning, testClusterExternalID, afterLeader, afterLeader)

	handler.Sync(context.Background(), op)
	handler.Sync(context.Background(), op)
	op.Status = coreapi.ProvisioningStateSucceeded
	op.LastTransitionTime = afterLeader.Add(10 * time.Minute)
	handler.Sync(context.Background(), op)
	handler.Sync(context.Background(), op)

	require.Equal(t, 1.0, startedValue(handler, "create", "customer"))
	require.Equal(t, 1.0, totalValue(handler, "create", "succeeded", "customer"))
	count, _ := durationSampleCount(t, reg, "create", "succeeded", "customer")
	require.Equal(t, uint64(1), count)
}

func TestOperationLifecycleMetricsHandler_SkipsWorkFromPreviousLeader(t *testing.T) {
	handler, _ := newTestLifecycleHandler(t, nil, nil)
	beforeLeader := testLeaderStart.Add(-time.Hour)

	finishedEarlier := newTestOperation(t, "op-1", coreapi.OperationRequestCreate, coreapi.ProvisioningStateSucceeded, testClusterExternalID, beforeLeader, beforeLeader.Add(30*time.Minute))
	handler.Sync(context.Background(), finishedEarlier)
	require.Equal(t, 0.0, startedValue(handler, "create", "customer"))
	require.Equal(t, 0.0, totalValue(handler, "create", "succeeded", "customer"))

	// Started under the previous leader, finished under this one.
	finishedNow := newTestOperation(t, "op-2", coreapi.OperationRequestCreate, coreapi.ProvisioningStateFailed, testClusterExternalID, beforeLeader, afterLeader)
	handler.Sync(context.Background(), finishedNow)
	require.Equal(t, 0.0, startedValue(handler, "create", "customer"))
	require.Equal(t, 1.0, totalValue(handler, "create", "failed", "customer"))
}

func TestOperationLifecycleMetricsHandler_SkipsMissingIDs(t *testing.T) {
	handler, _ := newTestLifecycleHandler(t, nil, nil)

	noExternalID := newTestOperation(t, "op-1", coreapi.OperationRequestCreate, coreapi.ProvisioningStateSucceeded, "", afterLeader, afterLeader)
	handler.Sync(context.Background(), noExternalID)

	noOperationID := newTestOperation(t, "op-2", coreapi.OperationRequestCreate, coreapi.ProvisioningStateSucceeded, testClusterExternalID, afterLeader, afterLeader)
	noOperationID.OperationID = nil
	handler.Sync(context.Background(), noOperationID)

	implicit := newTestOperation(t, "op-3", coreapi.OperationRequestDelete, coreapi.ProvisioningStateSucceeded, testClusterExternalID, afterLeader, afterLeader)
	implicit.TenantID = ""
	handler.Sync(context.Background(), implicit)

	require.Equal(t, 0.0, startedValue(handler, "create", "customer"))
	require.Equal(t, 0.0, totalValue(handler, "create", "succeeded", "customer"))
	require.Equal(t, 0.0, startedValue(handler, "delete", "customer"))
	require.Equal(t, 0.0, totalValue(handler, "delete", "succeeded", "customer"))
	require.Empty(t, handler.countedKeys)
	require.Empty(t, handler.startedKeys)
}

func TestOperationLifecycleMetricsHandler_ZeroStartTimeSkipsHistogram(t *testing.T) {
	handler, reg := newTestLifecycleHandler(t, nil, nil)
	op := newTestOperation(t, "op-1", coreapi.OperationRequestUpdate, coreapi.ProvisioningStateSucceeded, testClusterExternalID, time.Time{}, afterLeader)

	handler.Sync(context.Background(), op)

	require.Equal(t, 1.0, totalValue(handler, "update", "succeeded", "customer"))
	require.Equal(t, 0.0, startedValue(handler, "update", "customer"))
	count, _ := durationSampleCount(t, reg, "update", "succeeded", "customer")
	require.Equal(t, uint64(0), count)
}

func TestOperationLifecycleMetricsHandler_SubscriptionType(t *testing.T) {
	subscriptions := map[string]*coreapi.Subscription{
		"sub-lowercase":    subscriptionWithFeatures(feature("microsoft.foo/internal", "Registered")),
		"sub-second-flag":  subscriptionWithFeatures(feature("Microsoft.Bar/Test", "Registered")),
		"sub-other-afec":   subscriptionWithFeatures(feature(testOtherAFEC, "Registered")),
		"sub-unregistered": subscriptionWithFeatures(feature(testInternalAFEC, "Unregistered")),
		"sub-nofeatures":   subscriptionWithFeatures(),
		"sub-nilprops":     {},
	}
	afecFlags := []string{"Microsoft.Bar/Test", " " + testInternalAFEC + " ", ""}

	tests := []struct {
		subscriptionID string
		afecFlags      []string
		expected       string
		expectedKnown  bool
	}{
		{"sub-lowercase", afecFlags, "internal", true},
		{"sub-second-flag", afecFlags, "internal", true},
		{"sub-other-afec", afecFlags, "customer", true},
		{"sub-unregistered", afecFlags, "customer", true},
		{"sub-nofeatures", afecFlags, "customer", true},
		{"sub-nilprops", afecFlags, "customer", true},
		{"sub-missing", afecFlags, "customer", false},
		{"sub-lowercase", nil, "customer", true},
		{"sub-missing", nil, "customer", true},
	}
	for _, tt := range tests {
		t.Run(tt.subscriptionID+"/"+tt.expected, func(t *testing.T) {
			handler, _ := newTestLifecycleHandler(t, subscriptions, tt.afecFlags)
			label, known := handler.subscriptionTypeMetricLabel(context.Background(), tt.subscriptionID)
			require.Equal(t, tt.expected, label)
			require.Equal(t, tt.expectedKnown, known)
		})
	}
}

func TestOperationLifecycleMetricsHandler_DefersUntilSubscriptionCached(t *testing.T) {
	subscriptions := map[string]*coreapi.Subscription{}
	handler, _ := newTestLifecycleHandler(t, subscriptions, []string{testInternalAFEC})

	accepted := newTestOperation(t, "op-1", coreapi.OperationRequestCreate, coreapi.ProvisioningStateAccepted, testClusterExternalID, afterLeader, afterLeader)
	handler.Sync(context.Background(), accepted)
	require.Equal(t, 0.0, startedValue(handler, "create", "internal"))
	require.Equal(t, 0.0, startedValue(handler, "create", "customer"))

	subscriptions["sub-1"] = internalSubscription()
	handler.Sync(context.Background(), accepted)
	require.Equal(t, 1.0, startedValue(handler, "create", "internal"))
	require.Equal(t, 0.0, startedValue(handler, "create", "customer"))
}

func TestOperationLifecycleMetricsHandler_TerminalFallsBackWhenSubscriptionMissing(t *testing.T) {
	handler, _ := newTestLifecycleHandler(t, nil, []string{testInternalAFEC})
	op := newTestOperation(t, "op-1", coreapi.OperationRequestCreate, coreapi.ProvisioningStateFailed, testClusterExternalID, afterLeader, afterLeader.Add(time.Minute))

	handler.Sync(context.Background(), op)

	require.Equal(t, 1.0, startedValue(handler, "create", "customer"))
	require.Equal(t, 1.0, totalValue(handler, "create", "failed", "customer"))
}

func TestOperationLifecycleMetricsHandler_SubscriptionTypeFixedAtStart(t *testing.T) {
	tests := []struct {
		name               string
		changeSubscription func(subscriptions map[string]*coreapi.Subscription)
	}{
		{
			name: "AFEC unregistered",
			changeSubscription: func(subscriptions map[string]*coreapi.Subscription) {
				subscriptions["sub-1"] = subscriptionWithFeatures(feature(testInternalAFEC, "Unregistered"))
			},
		},
		{
			name: "subscription dropped from cache",
			changeSubscription: func(subscriptions map[string]*coreapi.Subscription) {
				delete(subscriptions, "sub-1")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			subscriptions := map[string]*coreapi.Subscription{
				"sub-1": internalSubscription(),
			}
			handler, reg := newTestLifecycleHandler(t, subscriptions, []string{testInternalAFEC})

			accepted := newTestOperation(t, "op-1", coreapi.OperationRequestCreate, coreapi.ProvisioningStateAccepted, testClusterExternalID, afterLeader, afterLeader)
			handler.Sync(context.Background(), accepted)

			tt.changeSubscription(subscriptions)
			succeeded := newTestOperation(t, "op-1", coreapi.OperationRequestCreate, coreapi.ProvisioningStateSucceeded, testClusterExternalID, afterLeader, afterLeader.Add(time.Minute))
			handler.Sync(context.Background(), succeeded)

			require.Equal(t, 1.0, startedValue(handler, "create", "internal"))
			require.Equal(t, 1.0, totalValue(handler, "create", "succeeded", "internal"))
			require.Equal(t, 0.0, startedValue(handler, "create", "customer"))
			require.Equal(t, 0.0, totalValue(handler, "create", "succeeded", "customer"))
			count, _ := durationSampleCount(t, reg, "create", "succeeded", "internal")
			require.Equal(t, uint64(1), count)
		})
	}
}

func TestOperationLifecycleMetricsHandler_LabelsAreLowercase(t *testing.T) {
	handler, reg := newTestLifecycleHandler(t, map[string]*coreapi.Subscription{
		"SUB-1": internalSubscription(),
	}, []string{testInternalAFEC})
	op := newTestOperation(t, "op-1", coreapi.OperationRequestSystemAdminCredentialRevocation, coreapi.ProvisioningStateSucceeded,
		"/subscriptions/SUB-1/resourceGroups/RG/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/Cluster-1", afterLeader, afterLeader.Add(time.Minute))

	handler.Sync(context.Background(), op)

	families, err := reg.Gather()
	require.NoError(t, err)
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				require.Equal(t, strings.ToLower(label.GetValue()), label.GetValue())
			}
		}
	}
	require.Equal(t, 1.0, totalValue(handler, "revokecredentials", "succeeded", "internal"))
	require.Equal(t, 1.0, startedValue(handler, "revokecredentials", "internal"))
}

func TestOperationLifecycleControllerSyncResource_DeleteClearsKeys(t *testing.T) {
	op := newTestOperation(t, "op-1", coreapi.OperationRequestCreate, coreapi.ProvisioningStateSucceeded, testClusterExternalID, afterLeader, afterLeader.Add(time.Minute))
	indexer := cache.NewIndexer(resourceIDStoreKeyForObject, cache.Indexers{})
	require.NoError(t, indexer.Add(op))

	handler, _ := newTestLifecycleHandler(t, nil, nil)
	controller := &Controller[*coreapi.Operation]{
		name:    OperationLifecycleMetricsControllerName,
		indexer: indexer,
		handler: handler,
	}

	key, err := resourceIDStoreKeyForObject(op)
	require.NoError(t, err)
	require.NoError(t, controller.syncResource(context.Background(), key))
	require.Contains(t, handler.countedKeys, key)
	require.Contains(t, handler.startedKeys, key)

	require.NoError(t, indexer.Delete(op))
	require.NoError(t, controller.syncResource(context.Background(), key))
	require.Empty(t, handler.countedKeys)
	require.Empty(t, handler.startedKeys)
	// Counters are cumulative and are not decremented when the operation ages out.
	require.Equal(t, 1.0, totalValue(handler, "create", "succeeded", "customer"))
}

func TestController_RunRecordsRunStartBeforeWorkers(t *testing.T) {
	handler, _ := newTestLifecycleHandler(t, nil, nil)
	handler.runStart = time.Time{}
	c := &Controller[*coreapi.Operation]{
		name:    OperationLifecycleMetricsControllerName,
		handler: handler,
		queue:   workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]()),
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	before := time.Now()
	c.Run(ctx, 1)
	require.False(t, handler.runStart.Before(before))
}

func TestOperationLifecycleMetricsHandler_CountsTerminalWithCutoffBeforeLeader(t *testing.T) {
	handler, _ := newTestLifecycleHandler(t, nil, nil)
	cutoff := testLeaderStart.Add(-time.Minute)

	op := newTestOperation(t, "op-1", coreapi.OperationRequestDelete, coreapi.ProvisioningStateSucceeded, testClusterExternalID, afterLeader, cutoff)
	handler.Sync(context.Background(), op)
	require.Equal(t, 1.0, startedValue(handler, "delete", "customer"))
	require.Equal(t, 1.0, totalValue(handler, "delete", "succeeded", "customer"))
}
