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

package validationutils

import (
	"context"
	"strings"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilsclock "k8s.io/utils/clock"
	"k8s.io/utils/lru"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	azurecheckaccessv2client "github.com/Azure/checkaccess-v2-go-sdk/client"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/internal/azure"
	controllerutil "github.com/Azure/ARO-HCP/internal/controllerutils"
)

// Failed validations recheck after 60-90 seconds. A missed recheck is
// insufficient evidence even if the displayed condition is still False.
const permissionEvidenceLifetime = 2 * nonpassedRetryBase

// ControlPlanePermissionEvidence is shared by the validator and status
// writer on one leader. Eviction and failover deliberately lose proof
// rather than inferring it from a retained validation message.
type ControlPlanePermissionEvidence struct {
	clock    utilsclock.PassiveClock
	mu       sync.Mutex
	checks   *lru.Cache // permissionAttempt -> *permissionCheck
	inFlight map[permissionAttempt]int
	writes   map[permissionAttempt]chan struct{}
}

type permissionAttempt struct {
	clusterID, operationID string
}

type permissionCheck struct {
	attempt     permissionAttempt
	observation *permissionObservation
	conflicted  bool
	interrupted bool
}

type permissionResult struct {
	checkedCCM   bool
	ccmCheckedAt time.Time
	complete     bool
	otherBlocker bool
	observation  *permissionObservation
}

type permissionObservation struct {
	tenantID                     string
	conditionMessage             string
	soleMissingGrant             bool
	identity, subnet, routeTable *azcorearm.ResourceID
	first, last                  time.Time
}

func NewControlPlanePermissionEvidence(clock utilsclock.PassiveClock) *ControlPlanePermissionEvidence {
	return &ControlPlanePermissionEvidence{
		clock:    clock,
		checks:   lru.New(2000),
		inFlight: make(map[permissionAttempt]int),
		writes:   make(map[permissionAttempt]chan struct{}),
	}
}

// waitForWriteLocked returns with mu held. Never hold the cache mutex
// while waiting for Cosmos or block checks for another attempt.
func (e *ControlPlanePermissionEvidence) waitForWriteLocked(ctx context.Context, attempt permissionAttempt) error {
	for e.writes[attempt] != nil {
		done := e.writes[attempt]
		e.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
		}
		e.mu.Lock()
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return nil
}

// LockForWrite prevents a new check on this leader from replacing the
// evidence between the final confirmation and the Cosmos batch result.
// Keep reservations outside the LRU so eviction cannot unblock a retry.
func (e *ControlPlanePermissionEvidence) LockForWrite(ctx context.Context, op *coreapi.Operation) (func(), error) {
	attempt := permissionAttempt{clusterID: strings.ToLower(op.ExternalID.String()), operationID: op.OperationID.Name}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.waitForWriteLocked(ctx, attempt); err != nil {
		return nil, err
	}
	done := make(chan struct{})
	e.writes[attempt] = done
	return func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		delete(e.writes, attempt)
		close(done)
	}, nil
}

// Different workqueue keys can refer to the same cluster. Publish a new
// check before calling Azure, retaining the prior observation only for
// continuity if the latest check confirms the same missing grant.
func (e *ControlPlanePermissionEvidence) begin(ctx context.Context, cluster *coreapi.Cluster) (*permissionCheck, error) {
	if e == nil || cluster.ID == nil || cluster.ServiceProviderProperties.ActiveOperationID == "" {
		return nil, nil
	}
	attempt := permissionAttempt{
		clusterID:   strings.ToLower(cluster.ID.String()),
		operationID: cluster.ServiceProviderProperties.ActiveOperationID,
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.waitForWriteLocked(ctx, attempt); err != nil {
		return nil, err
	}
	// A check can outlive the streak it started in, or start before the
	// first observation. Count it until it finishes even if the LRU evicts it.
	e.inFlight[attempt]++
	check := &permissionCheck{attempt: attempt}
	if previous, ok := e.checks.Get(attempt); ok {
		check.observation = previous.(*permissionCheck).observation
	}
	e.checks.Add(attempt, check)
	return check, nil
}

func (e *ControlPlanePermissionEvidence) finish(current *permissionCheck, cluster *coreapi.Cluster, result permissionResult) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.inFlight[current.attempt]--
	if e.inFlight[current.attempt] == 0 {
		delete(e.inFlight, current.attempt)
	}
	value, ok := e.checks.Get(current.attempt)
	if !ok {
		return
	}
	latest := value.(*permissionCheck)
	previous := latest.observation
	observation := result.observation
	sameGrant := previous != nil && observation != nil && strings.EqualFold(previous.tenantID, observation.tenantID) &&
		previous.matchesCluster(cluster) && controllerutil.ResourceIDsEqual(previous.routeTable, observation.routeTable)
	if latest != current {
		// A late result may invalidate the current streak, never establish it.
		if (result.complete || result.checkedCCM) && !sameGrant {
			latest.observation = nil
			// The latest check may have read the grant before this result
			// did, so it cannot start the new streak either.
			if observation == nil || previous != nil {
				latest.interrupted = true
			}
		} else if result.otherBlocker || (sameGrant && !observation.soleMissingGrant) {
			// The latest check may already have queried the other grant.
			// Only a check started after this conflict can rule it out.
			latest.conflicted = true
		}
		return
	}
	if !result.complete || observation == nil || current.interrupted {
		e.checks.Remove(current.attempt)
		return
	}
	if sameGrant && !observation.last.Before(previous.last) && observation.last.Sub(previous.last) <= permissionEvidenceLifetime {
		observation.first = previous.first
	}
	current.observation = observation
}

func (result *permissionResult) observe(cluster *coreapi.Cluster, tenantID string, missing []*identityResourceMissingPermissions, conditionMessage string) *permissionObservation {
	if !result.checkedCCM || tenantID == "" {
		return nil
	}
	// Other grants can be fixed during retries. Keep the join grant's own
	// start time only while every check still reports it as NotAllowed.
	var grant *identityResourceMissingPermissions
	ccm := cluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.ControlPlaneOperators[string(azure.ClusterOperatorIdentifierCloudControllerManager)]
	for _, candidate := range missing {
		if candidate == nil || !controllerutil.ResourceIDsEqual(candidate.Identity, ccm) {
			continue
		}
		for _, decision := range candidate.Decisions {
			if decision == nil || decision.IsDataAction || !strings.EqualFold(decision.ActionID, routeTableJoinAction) {
				continue
			}
			if decision.AccessDecision != azurecheckaccessv2client.NotAllowed || grant != nil {
				return nil
			}
			grant = candidate
		}
	}
	if grant == nil {
		return nil
	}
	check := permissionObservation{
		tenantID:         tenantID,
		conditionMessage: conditionMessage,
		soleMissingGrant: len(missing) == 1 && len(grant.Decisions) == 1,
		identity:         coreapi.DeepCopyResourceID(grant.Identity),
		subnet:           coreapi.DeepCopyResourceID(cluster.CustomerProperties.Platform.SubnetID),
		routeTable:       coreapi.DeepCopyResourceID(grant.Resource),
		// Match the persisted condition's precision for the grace period only.
		first: result.ccmCheckedAt.Truncate(time.Second),
		last:  result.ccmCheckedAt,
	}
	if !check.matchesCluster(cluster) {
		return nil
	}
	return &check
}

// Check the inputs again against the cluster covered by the transaction's
// ETag. The cached condition can outlive a change in identity or subnet.
func (check permissionObservation) matchesCluster(cluster *coreapi.Cluster) bool {
	platform := cluster.CustomerProperties.Platform
	identities := platform.OperatorsAuthentication.UserAssignedIdentities
	ccm := identities.ControlPlaneOperators[string(azure.ClusterOperatorIdentifierCloudControllerManager)]
	customerScope := func(id *azcorearm.ResourceID, resourceType string) bool {
		return id != nil && id.ResourceGroupName != "" && strings.EqualFold(id.ResourceType.String(), resourceType) &&
			strings.EqualFold(id.SubscriptionID, cluster.ID.SubscriptionID) && !strings.EqualFold(id.ResourceGroupName, platform.ManagedResourceGroup)
	}
	return platform.ManagedResourceGroup != "" && identities.ServiceManagedIdentity != nil &&
		customerScope(check.identity, "Microsoft.ManagedIdentity/userAssignedIdentities") &&
		customerScope(check.subnet, "Microsoft.Network/virtualNetworks/subnets") &&
		customerScope(check.routeTable, "Microsoft.Network/routeTables") &&
		controllerutil.ResourceIDsEqual(check.identity, ccm) && !controllerutil.ResourceIDsEqual(ccm, identities.ServiceManagedIdentity) &&
		controllerutil.ResourceIDsEqual(check.subnet, platform.SubnetID)
}

func (e *ControlPlanePermissionEvidence) latestSoleGrant(op *coreapi.Operation) *permissionObservation {
	if e == nil || op == nil || op.OperationID == nil || op.OperationID.Name == "" || op.ExternalID == nil {
		return nil
	}
	attempt := permissionAttempt{clusterID: strings.ToLower(op.ExternalID.String()), operationID: op.OperationID.Name}
	e.mu.Lock()
	defer e.mu.Unlock()
	value, ok := e.checks.Get(attempt)
	if !ok {
		return nil
	}
	current := value.(*permissionCheck)
	// Mixed results count toward continuity but cannot explain a failure
	// on their own, even if they arrive between classification and commit.
	if e.inFlight[attempt] != 0 || current.conflicted || current.observation == nil || !current.observation.soleMissingGrant {
		return nil
	}
	return current.observation
}

// MatchesCondition rejects an older result published after a newer no-op
// check. Denied and NotAllowed share a reason, so compare the exact diagnostic
// emitted by the typed observation without parsing it for attribution.
func (e *ControlPlanePermissionEvidence) MatchesCondition(op *coreapi.Operation, condition metav1.Condition) bool {
	if condition.Type != ControlPlanePermissionsValidationName || condition.Status != metav1.ConditionFalse || condition.Reason != MissingRequiredPermissions {
		return false
	}
	check := e.latestSoleGrant(op)
	return check != nil && check.conditionMessage == condition.Message
}

// Confirmed rechecks the latest observation against the cluster covered by
// the transaction and requires the same grant throughout the grace period.
func (e *ControlPlanePermissionEvidence) Confirmed(op *coreapi.Operation, cluster *coreapi.Cluster, grace time.Duration) bool {
	check := e.latestSoleGrant(op)
	if check == nil || cluster == nil || !controllerutil.ResourceIDsEqual(op.ExternalID, cluster.ID) || cluster.ServiceProviderProperties.DeletionTimestamp != nil {
		return false
	}
	now := e.clock.Now()
	return strings.EqualFold(check.tenantID, op.TenantID) && check.matchesCluster(cluster) &&
		now.Sub(check.first) >= grace && !now.Before(check.last) && now.Sub(check.last) <= permissionEvidenceLifetime
}
