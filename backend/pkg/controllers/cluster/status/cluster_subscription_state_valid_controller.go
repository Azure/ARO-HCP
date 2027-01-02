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
	"errors"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/statusutils"
	controllerutil "github.com/Azure/ARO-HCP/internal/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	// ClusterSubscriptionStateValidControllerName is the controller name used for
	// metrics labels, ctx values, log fields, and the Controller document name.
	ClusterSubscriptionStateValidControllerName = "ClusterSubscriptionStateValidController"

	// clusterSubscriptionStateValidControllerClusterDepth is the number of parent hops from a
	// Cluster resource ID up to its subscription resource ID
	// (cluster -> resource group -> subscription). It lets a cluster event map
	// back onto this controller's subscription key.
	clusterSubscriptionStateValidControllerClusterDepth = 2
)

// clusterSubscriptionStateValidController propagates Azure subscription lifecycle state onto
// every Cluster in that subscription, as a SubscriptionStateValid condition on
// Cluster.Status.UserFacingConditions.
//
// All reads come from listers; writes go through the CRUD layer because that is
// the only way to persist. The lister snapshot used as the basis for a Replace
// carries its own etag, so optimistic concurrency still applies and a stale-etag
// failure just retries on the next sync.
type clusterSubscriptionStateValidController struct {
	subscriptionLister corelisters.SubscriptionLister
	clusterLister      corelisters.ClusterLister
	resourcesDBClient  corecosmosstorage.ResourcesDBClient

	cooldown controllerutil.CooldownChecker
}

var _ controllerutils.SubscriptionSyncer = (*clusterSubscriptionStateValidController)(nil)

// NewClusterSubscriptionStateValidController creates a subscription-watching
// controller that marks every Cluster in a subscription with that subscription's
// lifecycle state.
//
// resyncDuration is both the periodic sweep interval and the cooldown window.
// A genuine subscription state change arrives as an etag change and is queued
// immediately, bypassing the cooldown, so this value bounds how long a missed
// notification can go unnoticed rather than how fast a received one propagates.
func NewClusterSubscriptionStateValidController(
	resourcesDBClient corecosmosstorage.ResourcesDBClient,
	clusterLister corelisters.ClusterLister,
	subscriptionLister corelisters.SubscriptionLister,
	informers coreinformers.BackendInformers,
	resyncDuration time.Duration,
) controllerutils.Controller {
	syncer := &clusterSubscriptionStateValidController{
		subscriptionLister: subscriptionLister,
		clusterLister:      clusterLister,
		resourcesDBClient:  resourcesDBClient,
		cooldown:           controllerutil.NewTimeBasedCooldownChecker(resyncDuration),
	}
	controller := controllerutils.NewSubscriptionWatchingController(
		ClusterSubscriptionStateValidControllerName,
		informers,
		resyncDuration,
		syncer,
	)
	controller.AddInterestingResource(azcorearm.SubscriptionResourceType, "*")
	controller.AddInterestingResource(coreapi.ClusterResourceType, "*")

	// A cluster created after its subscription was last synced must still be
	// marked without waiting for the next sweep, so cluster events are mapped
	// back onto the owning subscription key. These are inputs, not the key
	// resource, so they carry no resync of their own.
	clusterInformer, _ := informers.Clusters()
	if err := controller.QueueForDescendantInformers(0, clusterSubscriptionStateValidControllerClusterDepth, clusterInformer); err != nil {
		panic(err)
	}

	return controller
}

func (c *clusterSubscriptionStateValidController) CooldownChecker() controllerutil.CooldownChecker {
	return c.cooldown
}

func (c *clusterSubscriptionStateValidController) SyncOnce(ctx context.Context, key controllerutils.SubscriptionKey) error {
	subscription, err := c.subscriptionLister.Get(ctx, key.SubscriptionID)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get Subscription from cache: %w", err))
	}

	clusters, err := c.clusterLister.ListForSubscription(ctx, key.SubscriptionID)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to list Clusters for subscription from cache: %w", err))
	}

	condition := statusutils.SubscriptionStateValidCondition(subscription.State)

	// One cluster failing to write must not stop the rest of the subscription
	// from being marked; the failures are joined so the key is retried.
	errs := []error{}
	for _, cluster := range clusters {
		if err := c.syncCluster(ctx, cluster, condition); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// syncCluster writes condition onto one cluster's Status.UserFacingConditions,
// leaving every other condition on that slice unchanged.
func (c *clusterSubscriptionStateValidController) syncCluster(ctx context.Context, existing *coreapi.Cluster, condition metav1.Condition) error {
	if !c.needsWork(existing) {
		return nil
	}

	replacement := existing.DeepCopy()
	apimeta.SetStatusCondition(&replacement.Status.UserFacingConditions, condition)
	if equality.Semantic.DeepEqual(existing.Status.UserFacingConditions, replacement.Status.UserFacingConditions) {
		return nil
	}

	resourceID := existing.GetResourceID()
	clusterCRUD := c.resourcesDBClient.HCPClusters(resourceID.SubscriptionID, resourceID.ResourceGroupName)
	_, err := clusterCRUD.Replace(ctx, replacement, nil)
	if cosmosstorageutils.IsPreconditionFailedError(err) {
		return nil
	}
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to replace Cluster %s: %w", resourceID, err))
	}
	return nil
}

// needsWork reports whether this controller should mark the given cluster.
// Deleting clusters are skipped: they are on their way out and the mark would
// only add write contention with the deletion controllers.
func (c *clusterSubscriptionStateValidController) needsWork(cluster *coreapi.Cluster) bool {
	return cluster.GetResourceID() != nil && cluster.ServiceProviderProperties.DeletionTimestamp == nil
}
