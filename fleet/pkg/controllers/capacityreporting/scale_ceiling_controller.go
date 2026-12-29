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
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/component-base/metrics/legacyregistry"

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

	scaleCeilingResyncPeriod = 5 * time.Minute
)

var scaleCeilingLastSuccess = promauto.With(legacyregistry.Registerer()).NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "fleet_scale_ceiling_last_success_timestamp_seconds",
		Help: "Unix timestamp of the last successful scale-ceiling collection for this management cluster, or 0 before the first success on this Fleet replica.",
	},
	[]string{"stamp"},
)

type scaleCeilingReportingSyncer struct {
	fleetDBClient          fleetcosmosstorage.FleetDBClient
	readDesireLister       kubeapplierlisters.ReadDesireLister
	agentPoolClientFactory func(subscriptionID string) (*armcontainerservice.AgentPoolsClient, error)
	skuCache               *skucache.SKUCache
}

type scaleCeilingClusterWatch struct {
	cache.SharedIndexInformer
}

func (w scaleCeilingClusterWatch) AddEventHandlerWithOptions(handler cache.ResourceEventHandler, options cache.HandlerOptions) (cache.ResourceEventHandlerRegistration, error) {
	return w.SharedIndexInformer.AddEventHandlerWithOptions(cache.ResourceEventHandlerDetailedFuncs{
		AddFunc: func(obj any, isInInitialList bool) {
			// Create the series before enqueueing the cluster. The first Cosmos
			// read can fail, and a later deletion must still remove the series.
			if stamp := obj.(*fleetapi.ManagementCluster).GetStampIdentifier(); stamp != "" {
				scaleCeilingLastSuccess.WithLabelValues(strings.ToLower(stamp))
			}
			handler.OnAdd(obj, isInInitialList)
		},
		UpdateFunc: handler.OnUpdate,
		DeleteFunc: handler.OnDelete,
	}, options)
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
	if err := controller.QueueForInformers(0, scaleCeilingClusterWatch{managementClusterInformer}); err != nil {
		panic(err) // coding error
	}

	return controller
}

func (s *scaleCeilingReportingSyncer) SyncOnce(ctx context.Context, key fleetcontrollers.StampKey) error {
	logger := utils.LoggerFromContext(ctx)

	stamp := strings.ToLower(key.StampIdentifier)
	managementCluster, err := s.fleetDBClient.Stamps().ManagementClusters(key.StampIdentifier).Get(ctx, fleetapi.ManagementClusterResourceName)
	if err != nil {
		if cosmosstorageutils.IsNotFoundError(err) {
			scaleCeilingLastSuccess.DeleteLabelValues(stamp)
		}
		return utils.TrackError(err)
	}
	// Expose known clusters even while they are waiting for their first collection.
	lastSuccess := scaleCeilingLastSuccess.WithLabelValues(stamp)

	aksResourceID := managementCluster.Status.AKSResourceID
	if aksResourceID == nil {
		logger.V(1).Info("management cluster has no AKS resource ID yet, will retry on next resync")
		return nil
	}

	report, err := GetCapacityReport(ctx, s.readDesireLister, key.StampIdentifier)
	if cosmosstorageutils.IsNotFoundError(err) {
		logger.V(1).Info("capacity ReadDesire not found, will retry on next resync")
		return nil
	}
	if err != nil {
		return utils.TrackError(err)
	}

	pools, err := agentpools.ListAgentPools(ctx, s.agentPoolClientFactory, aksResourceID)
	if err != nil {
		return utils.TrackError(err)
	}

	skuMetadata, err := s.skuCache.SKUMetadataByVMSize(ctx, aksResourceID.SubscriptionID)
	if err != nil {
		return utils.TrackError(err)
	}

	max := computeMaxCapacity(report, pools, skuMetadata)

	now := metav1.Now()
	if err := s.persistMaxCapacity(ctx, key.StampIdentifier, max, &now); err != nil {
		return err
	}
	if len(max) > 0 {
		lastSuccess.Set(float64(now.Unix()))
	}
	return nil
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
	// Compare before advancing the publication timestamp: an unchanged
	// computation must not produce another Cosmos event and wake us again.
	if existing.Status.ScaleCeiling.LastReportedAt != nil && !controllerutils.NeedsUpdate(existing, updated) {
		return nil
	}
	updated.Status.ScaleCeiling.LastReportedAt = now
	if _, err := schedulingCRUD.Replace(ctx, updated, nil); err != nil {
		return utils.TrackError(err)
	}
	return nil
}
