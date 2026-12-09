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

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/controllerconfig"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	subscriptionTypeInternal = "internal"
	subscriptionTypeCustomer = "customer"
)

var (
	operationLifecycleTerminalLabelNames = []string{"resource_type", "operation_type", "phase", "subscription_type"}
	operationLifecycleStartedLabelNames  = []string{"resource_type", "operation_type", "subscription_type"}

	// Buckets in seconds, from 1 minute to 1 day, with extra resolution
	// around the 45 to 60 minute range where cluster create SLOs sit.
	operationLifecycleDurationBuckets = []float64{60, 120, 300, 600, 900, 1200, 1800, 2700, 3000, 3600, 5400, 7200, 14400, 28800, 86400}

	// operationLifecycleKnownOperations are pre-initialized to zero so that
	// rate() and increase() see a series before the first operation completes.
	operationLifecycleKnownOperations = map[string][]coreapi.OperationRequest{
		strings.ToLower(coreapi.ClusterResourceType.String()): {
			coreapi.OperationRequestCreate,
			coreapi.OperationRequestUpdate,
			coreapi.OperationRequestDelete,
			coreapi.OperationRequestSystemAdminCredentialRequest,
			coreapi.OperationRequestSystemAdminCredentialRevocation,
		},
		strings.ToLower(coreapi.NodePoolResourceType.String()): {
			coreapi.OperationRequestCreate,
			coreapi.OperationRequestUpdate,
			coreapi.OperationRequestDelete,
		},
		strings.ToLower(coreapi.ExternalAuthResourceType.String()): {
			coreapi.OperationRequestCreate,
			coreapi.OperationRequestUpdate,
			coreapi.OperationRequestDelete,
		},
	}
	operationLifecycleTerminalPhases = []coreapi.ProvisioningState{
		coreapi.ProvisioningStateSucceeded,
		coreapi.ProvisioningStateFailed,
		coreapi.ProvisioningStateCanceled,
	}
)

// operationLifecycleMetricsHandler emits counters and a duration histogram for
// operations, aggregated by resource type, operation type, terminal phase and
// subscription type. Unlike the phase gauges, these carry no per-resource
// labels, so they can be summed across backend restarts and leader changes
// with increase().
//
// Each operation is counted at most once per leader term. Operations whose
// start or terminal transition happened before this replica became leader are
// skipped, because the previous leader already counted them and the informer
// relist on startup replays every operation still inside the Cosmos TTL.
type operationLifecycleMetricsHandler struct {
	total    *prometheus.CounterVec
	duration *prometheus.HistogramVec
	started  *prometheus.CounterVec

	subscriptionLister corelisters.SubscriptionLister
	leaderStart        *controllerconfig.LeaderStart
	internalPrefixes   []string

	// Keyed by cosmos doc key, the same key Delete receives. Not guarded by
	// a mutex because Sync and Delete both run on the controller's single
	// worker (Workers: 1 in registerOperationLifecycleMetricsController in
	// registration.go). Raising the worker count needs a mutex here. startedKeys
	// holds the subscription type the start was counted under, so the
	// terminal count uses the same one even if the quotaId changes in between.
	countedKeys map[string]struct{}
	startedKeys map[string]string
}

// NewOperationLifecycleMetricsHandler creates a metrics handler for operation
// lifecycle counters.
func NewOperationLifecycleMetricsHandler(
	r prometheus.Registerer,
	subscriptionLister corelisters.SubscriptionLister,
	leaderStart *controllerconfig.LeaderStart,
	internalSubscriptionQuotaIDPrefixes []string,
) Handler[*coreapi.Operation] {
	prefixes := make([]string, 0, len(internalSubscriptionQuotaIDPrefixes))
	for _, prefix := range internalSubscriptionQuotaIDPrefixes {
		prefix = strings.ToLower(strings.TrimSpace(prefix))
		if len(prefix) > 0 {
			prefixes = append(prefixes, prefix)
		}
	}
	utils.DefaultLogger().Info("configured internal subscription quotaId prefixes for operation metrics",
		"controller_name", OperationLifecycleMetricsControllerName,
		"internal_subscription_quota_id_prefixes", prefixes,
		"dropped_empty_prefixes", len(internalSubscriptionQuotaIDPrefixes)-len(prefixes))

	h := &operationLifecycleMetricsHandler{
		total: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "backend_resource_operation_total",
			Help: "Number of operations that reached a terminal phase, counted by the current leader for operations that finished after it took over. Operations in flight across a leadership change appear here without a matching started count.",
		}, operationLifecycleTerminalLabelNames),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "backend_resource_operation_duration_seconds",
			Help:    "Time from operation start to its terminal phase, observed by the current leader for operations that finished after it took over.",
			Buckets: operationLifecycleDurationBuckets,
		}, operationLifecycleTerminalLabelNames),
		started: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "backend_resource_operation_started_total",
			Help: "Number of operations started, counted by the current leader for operations that started after it took over. Operations in flight across a leadership change appear in the terminal counters without a matching start.",
		}, operationLifecycleStartedLabelNames),
		subscriptionLister: subscriptionLister,
		leaderStart:        leaderStart,
		internalPrefixes:   prefixes,
		countedKeys:        make(map[string]struct{}, 2000),
		startedKeys:        make(map[string]string, 2000),
	}

	for resourceType, requests := range operationLifecycleKnownOperations {
		for _, request := range requests {
			operationType := operationTypeMetricLabel(request)
			for _, subscriptionType := range []string{subscriptionTypeInternal, subscriptionTypeCustomer} {
				h.started.WithLabelValues(resourceType, operationType, subscriptionType)
				for _, phase := range operationLifecycleTerminalPhases {
					h.total.WithLabelValues(resourceType, operationType, phaseMetricLabel(phase), subscriptionType)
					h.duration.WithLabelValues(resourceType, operationType, phaseMetricLabel(phase), subscriptionType)
				}
			}
		}
	}

	r.MustRegister(h.total, h.duration, h.started)
	return h
}

func (h *operationLifecycleMetricsHandler) Sync(ctx context.Context, op *coreapi.Operation) {
	logger := utils.LoggerFromContext(ctx)
	if op.ExternalID == nil {
		logger.Info("operation has no ExternalID; skipping metric emission",
			"missing_external_id", true,
			"cosmos_doc_id", resourceIDMetricLabel(op.GetResourceID()))
		return
	}
	if op.OperationID == nil || len(op.TenantID) == 0 {
		// Implicit operations are not customer requests. The frontend creates
		// child deletions during a cluster delete, and every deletion during
		// subscription cleanup, without the triggering request, so they have
		// no tenant ID. Requests through ARM always carry one.
		logger.V(1).Info("implicit operation; skipping metric emission",
			"cosmos_doc_id", resourceIDMetricLabel(op.GetResourceID()),
			"has_operation_id", op.OperationID != nil,
			"has_tenant_id", len(op.TenantID) > 0)
		return
	}

	leaderStart := h.leaderStart.Get()
	if leaderStart.IsZero() {
		return
	}

	key, err := resourceIDStoreKey(op)
	if err != nil {
		logger.Error(err, "failed to compute operation key; skipping metric emission")
		return
	}

	startedSubscriptionType, startedSeen := h.startedKeys[key]
	_, countedSeen := h.countedKeys[key]
	countStarted := !startedSeen && !op.StartTime.Before(leaderStart)
	countTerminal := !countedSeen && op.Status.IsTerminal() && !op.LastTransitionTime.Before(leaderStart)
	if !countStarted && !countTerminal {
		return
	}

	resourceType := resourceIDToTypeMetricLabel(op.ExternalID)
	operationType := operationTypeMetricLabel(op.Request)
	subscriptionType, subscriptionKnown := startedSubscriptionType, true
	if !startedSeen {
		subscriptionType, subscriptionKnown = h.subscriptionTypeMetricLabel(ctx, op.ExternalID.SubscriptionID)
	}
	if !subscriptionKnown && !op.Status.IsTerminal() {
		// Informers are not ordered, so the operation can arrive before its
		// subscription. Leave the keys unmarked so a later update counts it
		// once the subscription is cached.
		return
	}

	if countStarted {
		h.started.WithLabelValues(resourceType, operationType, subscriptionType).Inc()
		h.startedKeys[key] = subscriptionType
	}

	if countTerminal {
		phase := phaseMetricLabel(op.Status)
		h.total.WithLabelValues(resourceType, operationType, phase, subscriptionType).Inc()
		if !op.StartTime.IsZero() && !op.LastTransitionTime.IsZero() && !op.LastTransitionTime.Before(op.StartTime) {
			h.duration.WithLabelValues(resourceType, operationType, phase, subscriptionType).
				Observe(op.LastTransitionTime.Sub(op.StartTime).Seconds())
		} else {
			logger.Info("operation has invalid start or transition time; skipping duration observation",
				"cosmos_doc_id", key,
				"start_time", op.StartTime,
				"last_transition_time", op.LastTransitionTime)
		}
		h.countedKeys[key] = struct{}{}
	}
}

// Delete drops the dedup keys once the operation leaves the informer cache.
// This assumes a deleted operation is not delivered again, which holds for
// Cosmos TTL deletes. A redelivery after Delete would count it a second time.
func (h *operationLifecycleMetricsHandler) Delete(key string) {
	delete(h.countedKeys, key)
	delete(h.startedKeys, key)
}

// subscriptionTypeMetricLabel returns internal when the subscription's quotaId
// starts with one of the configured prefixes, and customer otherwise. The
// second return value is false when the subscription is not in the cache, in
// which case the label falls back to customer.
func (h *operationLifecycleMetricsHandler) subscriptionTypeMetricLabel(ctx context.Context, subscriptionID string) (string, bool) {
	if len(h.internalPrefixes) == 0 || h.subscriptionLister == nil {
		return subscriptionTypeCustomer, true
	}
	subscription, err := h.subscriptionLister.Get(ctx, subscriptionID)
	if err != nil || subscription == nil {
		return subscriptionTypeCustomer, false
	}
	if subscription.Properties == nil || subscription.Properties.QuotaId == nil {
		return subscriptionTypeCustomer, true
	}
	quotaID := strings.ToLower(*subscription.Properties.QuotaId)
	for _, prefix := range h.internalPrefixes {
		if strings.HasPrefix(quotaID, prefix) {
			return subscriptionTypeInternal, true
		}
	}
	return subscriptionTypeCustomer, true
}
