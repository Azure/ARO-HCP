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

package capacityreporting

import (
	"context"
	"errors"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/containerservice/armcontainerservice/v9"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/fleetcosmosstorage"
	"github.com/Azure/ARO-HCP/fleet/pkg/azure/agentpools"
	"github.com/Azure/ARO-HCP/fleet/pkg/azure/skucache"
	fleetcontrollers "github.com/Azure/ARO-HCP/fleet/pkg/controllers/base"
	"github.com/Azure/ARO-HCP/internal/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/listers/kubeapplierlisters"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	ManagementClusterScaleCeilingReportingControllerName = "ManagementClusterScaleCeilingReportingController"

	scaleCeilingResyncPeriod = 2 * time.Minute
)

type scaleCeilingReportingSyncer struct {
	fleetDBClient          fleetcosmosstorage.FleetDBClient
	readDesireLister       kubeapplierlisters.ReadDesireLister
	agentPoolClientFactory func(subscriptionID string) (*armcontainerservice.AgentPoolsClient, error)
	skuCache               *skucache.SKUCache
}

func NewManagementClusterScaleCeilingReportingController(
	managementClusterInformer cache.SharedIndexInformer,
	stampInformer cache.SharedIndexInformer,
	fleetDBClient fleetcosmosstorage.FleetDBClient,
	readDesireLister kubeapplierlisters.ReadDesireLister,
	region string,
	credential azcore.TokenCredential,
	clientOptions *policy.ClientOptions,
	cfg fleetcontrollers.StampWatchingControllerConfig,
) fleetcontrollers.Controller {
	if clientOptions == nil {
		clientOptions = &policy.ClientOptions{}
	}
	armClientOptions := &azcorearm.ClientOptions{ClientOptions: *clientOptions}

	agentPoolClientFactory := func(subscriptionID string) (*armcontainerservice.AgentPoolsClient, error) {
		return armcontainerservice.NewAgentPoolsClient(subscriptionID, credential, armClientOptions)
	}

	syncer := &scaleCeilingReportingSyncer{
		fleetDBClient:          fleetDBClient,
		readDesireLister:       readDesireLister,
		agentPoolClientFactory: agentPoolClientFactory,
		skuCache:               skucache.NewSKUCache(region, credential, clientOptions, nil),
	}

	controller := fleetcontrollers.NewStampWatchingController(
		ManagementClusterScaleCeilingReportingControllerName,
		stampInformer,
		scaleCeilingResyncPeriod,
		syncer,
		cfg,
	)

	// Stamp keys already resync once; other inputs only enqueue on changes.
	if err := controller.QueueForInformers(0, managementClusterInformer); err != nil {
		panic(err) // coding error
	}

	return controller
}

func (s *scaleCeilingReportingSyncer) SyncOnce(ctx context.Context, key fleetcontrollers.StampKey) error {
	logger := utils.LoggerFromContext(ctx)

	managementCluster, err := s.fleetDBClient.Stamps().ManagementClusters(key.StampIdentifier).Get(ctx, fleetapi.ManagementClusterResourceName)
	if err != nil {
		return utils.TrackError(err)
	}

	aksResourceID := managementCluster.Status.AKSResourceID
	if aksResourceID == nil {
		logger.V(1).Info("management cluster has no AKS resource ID yet, will retry on next resync")
		return s.persistScalingCondition(ctx, key.StampIdentifier, metav1.Condition{Type: fleetapi.ConditionTypeScalingDataCurrent, Status: metav1.ConditionUnknown, Reason: "MissingAKSResourceID", Message: "management cluster has no AKS resource ID"})
	}

	report, err := GetCapacityReport(ctx, s.readDesireLister, key.StampIdentifier)
	if cosmosstorageutils.IsNotFoundError(err) {
		logger.V(1).Info("capacity ReadDesire not found, will retry on next resync")
		return s.persistScalingCondition(ctx, key.StampIdentifier, metav1.Condition{Type: fleetapi.ConditionTypeScalingDataCurrent, Status: metav1.ConditionUnknown, Reason: "MissingCapacityReadDesire", Message: "capacity ReadDesire is missing"})
	}
	if err != nil {
		return s.scalingCollectionFailed(ctx, key.StampIdentifier, err)
	}

	pools, err := agentpools.ListAgentPools(ctx, s.agentPoolClientFactory, aksResourceID)
	if err != nil {
		return s.scalingCollectionFailed(ctx, key.StampIdentifier, err)
	}

	skuMetadata, err := s.skuCache.SKUMetadataByVMSize(ctx, aksResourceID.SubscriptionID)
	if err != nil {
		return s.scalingCollectionFailed(ctx, key.StampIdentifier, err)
	}

	if err := validateScaleCeilingInputs(report, pools, skuMetadata); err != nil {
		return s.persistScalingCondition(ctx, key.StampIdentifier, metav1.Condition{
			Type: fleetapi.ConditionTypeScalingDataCurrent, Status: metav1.ConditionUnknown,
			Reason: "IncompleteScaleCeiling", Message: err.Error(),
		})
	}
	max := computeMaxCapacity(report, pools, skuMetadata)

	now := metav1.Now()
	return s.persistMaxCapacity(ctx, key.StampIdentifier, max, &now)
}

func (s *scaleCeilingReportingSyncer) scalingCollectionFailed(ctx context.Context, stampIdentifier string, collectionErr error) error {
	return errors.Join(utils.TrackError(collectionErr), s.persistScalingCondition(ctx, stampIdentifier, metav1.Condition{
		Type: fleetapi.ConditionTypeScalingDataCurrent, Status: metav1.ConditionFalse,
		Reason: "CollectionFailed", Message: collectionErr.Error(),
	}))
}

func (s *scaleCeilingReportingSyncer) persistMaxCapacity(ctx context.Context, stampIdentifier string, max corev1.ResourceList, now *metav1.Time) error {
	existing, err := fleetcosmosstorage.GetOrCreateManagementClusterScheduling(ctx, s.fleetDBClient, stampIdentifier)
	if err != nil {
		return err
	}

	schedulingCRUD := s.fleetDBClient.Stamps().ManagementClusters(stampIdentifier).Scheduling()

	condition := metav1.Condition{
		Type:   fleetapi.ConditionTypeScalingDataCurrent,
		Status: metav1.ConditionTrue,
		Reason: "DataCollected",
	}

	updated := existing.DeepCopy()
	condition.LastTransitionTime = *now
	meta.SetStatusCondition(&updated.Status.Conditions, condition)
	updated.Status.ScaleCeiling.Capacity = max
	// Compare before advancing the publication timestamp so an unchanged poll
	// does not wake controllers watching the scheduling document.
	if existing.Status.ScaleCeiling.LastReportedAt != nil && !controllerutils.NeedsUpdate(existing, updated) {
		return nil
	}
	updated.Status.ScaleCeiling.LastReportedAt = now
	if _, err := schedulingCRUD.Replace(ctx, updated, nil); err != nil {
		return utils.TrackError(err)
	}
	return nil
}

// Failed collections retain the last successful capacity and its timestamp,
// while publishing health immediately so recent retained values are not trusted.
func (s *scaleCeilingReportingSyncer) persistScalingCondition(ctx context.Context, stampIdentifier string, condition metav1.Condition) error {
	existing, err := fleetcosmosstorage.GetOrCreateManagementClusterScheduling(ctx, s.fleetDBClient, stampIdentifier)
	if err != nil {
		return err
	}
	updated := existing.DeepCopy()
	meta.SetStatusCondition(&updated.Status.Conditions, condition)
	if !controllerutils.NeedsUpdate(existing, updated) {
		return nil
	}
	_, err = s.fleetDBClient.Stamps().ManagementClusters(stampIdentifier).Scheduling().Replace(ctx, updated, nil)
	return utils.TrackError(err)
}
