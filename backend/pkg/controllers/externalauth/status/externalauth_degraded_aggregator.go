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

package status

import (
	"context"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilsclock "k8s.io/utils/clock"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/statusutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/database/listers/kubeapplierlisters"
	unionkubeapplierinformers "github.com/Azure/ARO-HCP/internal/database/unioninformers/kubeapplier"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// externalAuthDegradedAggregator rolls per-controller and external-auth-scoped
// kube-applier desire Degraded conditions up onto ExternalAuth.Status.Conditions.
// See the package and clusterDegradedAggregator docs for the overall design.
type externalAuthDegradedAggregator struct {
	externalAuthLister corelisters.ExternalAuthLister
	controllerLister   corelisters.ControllerLister
	resourcesDBClient  corecosmosstorage.ResourcesDBClient
	inertia            statusutils.Inertia
	clock              utilsclock.PassiveClock
	firstObservedBad   *statusutils.FirstObservedBadCache
	// applyDesireLister and readDesireLister expose the external auth's
	// kube-applier ApplyDesires/ReadDesires so their Degraded conditions can be
	// folded into the same aggregate Degraded condition.
	applyDesireLister kubeapplierlisters.ApplyDesireLister
	readDesireLister  kubeapplierlisters.ReadDesireLister
}

var _ controllerutils.ExternalAuthSyncer = (*externalAuthDegradedAggregator)(nil)

const ExternalAuthDegradedAggregatorControllerName = "ExternalAuthDegradedAggregator"

// externalAuthDegradedAggregatorInertia is the inertia config used by the
// external-auth aggregator. Kept independent of the cluster / node-pool
// variants so external-auth-specific controllers can be tuned in
// isolation.
func externalAuthDegradedAggregatorInertia() statusutils.Inertia {
	return statusutils.MustNewInertia(statusutils.DefaultInertia).Inertia
}

// NewExternalAuthDegradedAggregatorController creates a controller that
// aggregates the Degraded condition from every api.Controller and every
// external-auth-scoped kube-applier ApplyDesire/ReadDesire under a given
// ExternalAuth onto the external auth's Status.Conditions.
//
// See NewClusterDegradedAggregatorController for the clock semantics —
// they are identical across the three aggregators.
func NewExternalAuthDegradedAggregatorController(
	resourcesDBClient corecosmosstorage.ResourcesDBClient,
	externalAuthLister corelisters.ExternalAuthLister,
	controllerLister corelisters.ControllerLister,
	informers coreinformers.BackendInformers,
	kubeApplierInformers *unionkubeapplierinformers.UnionKubeApplierInformers,
	clock utilsclock.PassiveClock,
) controllerutils.Controller {
	if clock == nil {
		clock = utilsclock.RealClock{}
	}
	// The per-external-auth desire listers are already reachable from the union
	// kube-applier informers handed to this constructor, so no additional
	// wiring in the caller is needed.
	applyDesireInformer, applyDesireLister := kubeApplierInformers.ApplyDesires()
	readDesireInformer, readDesireLister := kubeApplierInformers.ReadDesires()
	syncer := &externalAuthDegradedAggregator{
		externalAuthLister: externalAuthLister,
		controllerLister:   controllerLister,
		resourcesDBClient:  resourcesDBClient,
		inertia:            externalAuthDegradedAggregatorInertia(),
		clock:              clock,
		firstObservedBad:   statusutils.NewFirstObservedBadCache(clock),
		applyDesireLister:  applyDesireLister,
		readDesireLister:   readDesireLister,
	}
	controller := controllerutils.NewExternalAuthWatchingController(
		ExternalAuthDegradedAggregatorControllerName,
		resourcesDBClient,
		informers,
		1*time.Minute,
		syncer,
	)
	// Aggregate all conditions; controller and desire names are not a fixed set.
	controller.AddInterestingResource(coreapi.ExternalAuthResourceType, "*")
	controller.AddInterestingResource(coreapi.ExternalAuthControllerResourceType, "*")
	controllerInformer, _ := informers.Controllers()
	if err := controller.QueueForChildInformers(0, controllerInformer); err != nil {
		panic(err)
	}
	// The kube-applier writes per-desire status (including a Degraded
	// condition) back onto these desires, so a desire event is how this
	// controller learns that the kube-applier reported something new about an
	// external auth. External-auth-scoped desires sit directly under the
	// external auth (.../externalAuths/<name>/{apply,read}Desires/<desire>), so
	// a child watch resolves them to this controller's key. Desires of any
	// other scope (cluster, node pool, ...) are not interesting and are dropped.
	controller.AddInterestingResource(kubeapplierapi.ExternalAuthScopedApplyDesireResourceType, "*")
	controller.AddInterestingResource(kubeapplierapi.ExternalAuthScopedReadDesireResourceType, "*")
	if err := controller.QueueForChildInformers(0, applyDesireInformer, readDesireInformer); err != nil {
		panic(err)
	}

	return controller
}

func (c *externalAuthDegradedAggregator) SyncOnce(ctx context.Context, key controllerutils.HCPExternalAuthKey) error {
	existing, err := c.externalAuthLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, key.HCPExternalAuthName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get ExternalAuth from cache: %w", err))
	}

	controllers, err := c.controllerLister.ListForExternalAuth(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, key.HCPExternalAuthName)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to list Controllers from cache: %w", err))
	}

	applyDesires, err := c.applyDesireLister.ListForExternalAuth(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, key.HCPExternalAuthName)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to list ApplyDesires from cache: %w", err))
	}

	readDesires, err := c.readDesireLister.ListForExternalAuth(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, key.HCPExternalAuthName)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to list ReadDesires from cache: %w", err))
	}

	// The external auth aggregator only folds in desires whose immediate parent
	// is the ExternalAuth, matching the child (maxDepth-1) desire watch above:
	// a desire nested any deeper would never requeue this external auth, so it
	// must not influence the aggregate either.
	externalAuthApplyDesires := externalAuthScopedDesires(applyDesires, kubeapplierapi.ExternalAuthScopedApplyDesireResourceType)
	externalAuthReadDesires := externalAuthScopedDesires(readDesires, kubeapplierapi.ExternalAuthScopedReadDesireResourceType)

	// Fold the external auth's controllers together with its external-auth-scoped
	// ApplyDesires/ReadDesires into a single "Degraded" condition using the same
	// collector for every item type: only degraded items are emitted, healthy
	// items are dropped, and missing conditions are synthesized as degraded (see
	// statusutils.CollectDegradedConditions). Without the desires, an apply the
	// kube-applier keeps failing would leave the external auth non-degraded:
	// desire writers such as kubeapplierhelpers.EnsureApplyDesire reconcile only
	// the desire spec and never report its status. Controllers and desires share
	// the firstObservedBad cache — their resource IDs (and thus cache keys) are
	// distinct.
	sources := statusutils.CollectDegradedConditions(
		controllers, statusutils.ConditionsOfKnown, "", c.firstObservedBad)
	sources = append(sources, statusutils.CollectDegradedConditions(
		externalAuthApplyDesires, statusutils.ConditionsOfKnown, statusutils.ApplyDesireSourcePrefix, c.firstObservedBad)...)
	sources = append(sources, statusutils.CollectDegradedConditions(
		externalAuthReadDesires, statusutils.ConditionsOfKnown, statusutils.ReadDesireSourcePrefix, c.firstObservedBad)...)

	// With report-only-degraded collection an all-healthy external auth produces
	// zero sources and UnionCondition returns the good default (Degraded=False/AsExpected).
	aggregated := statusutils.UnionCondition(
		statusutils.DegradedConditionType,
		metav1.ConditionFalse,
		c.inertia,
		c.clock.Now(),
		sources...,
	)

	replacement := existing.DeepCopy()
	apimeta.SetStatusCondition(&replacement.Status.Conditions, aggregated)
	if equality.Semantic.DeepEqual(existing.Status.Conditions, replacement.Status.Conditions) {
		return nil
	}

	externalAuthCRUD := c.resourcesDBClient.HCPClusters(key.SubscriptionID, key.ResourceGroupName).ExternalAuth(key.HCPClusterName)
	_, err = externalAuthCRUD.Replace(ctx, replacement, nil)
	if cosmosstorageutils.IsPreconditionFailedError(err) {
		return nil
	}
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to replace ExternalAuth: %w", err))
	}
	return nil
}

// externalAuthScopedDesires returns only the desires whose resource ID is
// directly external-auth-scoped — its resource type equals
// externalAuthScopedType, i.e. the desire is nested immediately under the
// ExternalAuth and NOT under any deeper segment. Combined with
// ListForExternalAuth, which only returns desires under this external auth,
// that makes the ExternalAuth the desire's immediate parent. It mirrors
// clusterScopedDesires in the cluster status package. Desires with a nil
// resource ID are dropped.
func externalAuthScopedDesires[T coreapi.CosmosMetadataAccessor](desires []T, externalAuthScopedType azcorearm.ResourceType) []T {
	out := make([]T, 0, len(desires))
	for _, desire := range desires {
		resourceID := desire.GetResourceID()
		if resourceID != nil && metadataapi.ResourceTypeEqual(resourceID.ResourceType, externalAuthScopedType) {
			out = append(out, desire)
		}
	}
	return out
}
