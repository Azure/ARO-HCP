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

package k8sresources

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/runtime"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/kubeapplierapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/kubeappliercosmosstorage"
	"github.com/Azure/ARO-HCP/backend/pkg/kubeapplierhelpers"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/database/listers/kubeapplierlisters"
	unionkubeapplierinformers "github.com/Azure/ARO-HCP/internal/database/unioninformers/kubeapplier"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// desiredK8sManifestBuilder builds the Kubernetes manifest this controller applies.
// clusterServiceClusterID and clusterName are its labels. namespace is the hosted
// cluster namespace. name is Spec.TargetItem.Name. A nil manifest means the external
// auth does not currently need it.
type desiredK8sManifestBuilder func(externalAuth *coreapi.ExternalAuth, clusterServiceClusterID, clusterName, namespace string) (k8sManifest runtime.Object, name string, err error)

type externalAuthApplySyncer struct {
	// controllerName names this controller and is stored on the ApplyDesire.
	controllerName string
	// desireName is the external-auth-scoped ApplyDesire name for this object.
	desireName string
	// targetItemResource is Spec.TargetItem.Resource, the plural resource name such as "secrets".
	targetItemResource   string
	kubeApplierDBClients kubeappliercosmosstorage.KubeApplierDBClients
	// desiredK8sManifestBuilder builds the Kubernetes manifest this controller applies.
	desiredK8sManifestBuilder    desiredK8sManifestBuilder
	externalAuthLister           corelisters.ExternalAuthLister
	clusterLister                corelisters.ClusterLister
	serviceProviderClusterLister corelisters.ServiceProviderClusterLister
	applyDesireLister            kubeapplierlisters.ApplyDesireLister
}

func newExternalAuthApplyController(
	controllerName, desireName, targetItemResource string,
	resourcesDBClient corecosmosstorage.ResourcesDBClient,
	kubeApplierDBClients kubeappliercosmosstorage.KubeApplierDBClients,
	informers coreinformers.BackendInformers,
	kubeApplierInformers *unionkubeapplierinformers.UnionKubeApplierInformers,
	desiredK8sManifestBuilder desiredK8sManifestBuilder,
) controllerutils.Controller {
	_, externalAuthLister := informers.ExternalAuths()
	_, clusterLister := informers.Clusters()
	_, serviceProviderClusterLister := informers.ServiceProviderClusters()
	_, applyDesireLister := kubeApplierInformers.ApplyDesires()
	syncer := &externalAuthApplySyncer{
		controllerName:               controllerName,
		desireName:                   desireName,
		targetItemResource:           targetItemResource,
		kubeApplierDBClients:         kubeApplierDBClients,
		desiredK8sManifestBuilder:    desiredK8sManifestBuilder,
		externalAuthLister:           externalAuthLister,
		clusterLister:                clusterLister,
		serviceProviderClusterLister: serviceProviderClusterLister,
		applyDesireLister:            applyDesireLister,
	}
	controller := controllerutils.NewExternalAuthWatchingController(
		controllerName,
		resourcesDBClient,
		informers,
		5*time.Minute,
		syncer,
	)
	// Interests replace the default accept-all filter, so the external auth
	// itself has to stay interesting or the primary watch is dropped.
	controller.AddInterestingResource(coreapi.ExternalAuthResourceType, "*")
	controller.AddInterestingResource(kubeapplierapi.ExternalAuthScopedApplyDesireResourceType, desireName)
	applyDesireInformer, _ := kubeApplierInformers.ApplyDesires()
	if err := controller.QueueForChildInformers(0, applyDesireInformer); err != nil {
		panic(err) // coding error
	}
	return controller
}

func (s *externalAuthApplySyncer) SyncOnce(ctx context.Context, key controllerutils.HCPExternalAuthKey) error {
	externalAuth, err := s.externalAuthLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, key.HCPExternalAuthName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("get ExternalAuth: %w", err))
	}
	cluster, err := s.clusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("get Cluster: %w", err))
	}
	serviceProviderCluster, err := s.serviceProviderClusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("get ServiceProviderCluster: %w", err))
	}
	if !s.needsWork(externalAuth, cluster, serviceProviderCluster) {
		return nil
	}
	managementClusterID := serviceProviderCluster.Status.ManagementClusterResourceID
	client, err := s.kubeApplierDBClients.For(ctx, managementClusterID)
	if err != nil {
		return utils.TrackError(fmt.Errorf("resolve kube-applier client: %w", err))
	}
	if client == nil {
		return nil
	}
	applyCRUD, err := client.ApplyDesiresForExternalAuth(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, key.HCPExternalAuthName)
	if err != nil {
		return utils.TrackError(err)
	}

	shouldDelete := externalAuth.ServiceProviderProperties.DeletionTimestamp != nil ||
		cluster.ServiceProviderProperties.DeletionTimestamp != nil
	if !shouldDelete {
		k8sManifest, targetItemName, err := s.desiredK8sManifestBuilder(
			externalAuth,
			controllerutils.ClusterServiceIDForCluster(cluster),
			key.HCPClusterName,
			serviceProviderCluster.Status.HostedClusterNamespace,
		)
		if err != nil {
			return utils.TrackError(err)
		}
		if k8sManifest != nil {
			desire, err := newExternalAuthApplyDesire(key, s.controllerName, s.desireName, managementClusterID, serviceProviderCluster.Status.HostedClusterNamespace, s.targetItemResource, targetItemName, k8sManifest)
			if err != nil {
				return utils.TrackError(err)
			}
			return utils.TrackError(kubeapplierhelpers.EnsureApplyDesire(ctx, applyCRUD, s.applyDesireLister, desire))
		}
		// The manifest is not desired. Skip deletion when the cache has no
		// ApplyDesire, because there is nothing to remove. A stale cache that
		// later observes the ApplyDesire requeues this reconcile, and the
		// deletion below then runs if the ApplyDesire is still present and no longer desired.
		_, err = s.applyDesireLister.GetByResourceID(ctx, kubeapplierapihelpers.ToExternalAuthScopedApplyDesireResourceIDString(
			key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, key.HCPExternalAuthName, s.desireName,
		))
		if cosmosstorageutils.IsNotFoundError(err) {
			return nil
		}
		if err != nil {
			return utils.TrackError(fmt.Errorf("get %s ApplyDesire from cache: %w", s.desireName, err))
		}
	}
	if _, err := kubeapplierhelpers.EnsureApplyDesireRemoved(ctx, s.desireName, applyCRUD); err != nil {
		return utils.TrackError(err)
	}
	return nil
}

// needsWork reports whether this sync can apply or remove the Kubernetes object.
// The management cluster is always required. While the external auth or cluster is
// being deleted, that is enough. Otherwise the Cluster Service ID and hosted cluster
// namespace must be set as well.
func (s *externalAuthApplySyncer) needsWork(externalAuth *coreapi.ExternalAuth, cluster *coreapi.Cluster, serviceProviderCluster *coreapi.ServiceProviderCluster) bool {
	if serviceProviderCluster.Status.ManagementClusterResourceID == nil {
		return false
	}
	if externalAuth.ServiceProviderProperties.DeletionTimestamp != nil || cluster.ServiceProviderProperties.DeletionTimestamp != nil {
		return true
	}
	return len(controllerutils.ClusterServiceIDForCluster(cluster)) != 0 && len(serviceProviderCluster.Status.HostedClusterNamespace) != 0
}

func newExternalAuthApplyDesire(
	key controllerutils.HCPExternalAuthKey,
	controllerName, desireName string,
	managementClusterID *azcorearm.ResourceID,
	targetItemNamespace, targetItemResource, targetItemName string,
	k8sManifest runtime.Object,
) (*kubeapplierapi.ApplyDesire, error) {
	resourceID, err := azcorearm.ParseResourceID(kubeapplierapihelpers.ToExternalAuthScopedApplyDesireResourceIDString(
		key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, key.HCPExternalAuthName, desireName,
	))
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("parse ApplyDesire resource ID: %w", err))
	}
	content, err := json.Marshal(k8sManifest)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("marshal %s: %w", targetItemName, err))
	}
	return &kubeapplierapi.ApplyDesire{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   resourceID,
			PartitionKey: strings.ToLower(managementClusterID.String()),
		},
		Spec: kubeapplierapi.ApplyDesireSpec{
			ManagementCluster: managementClusterID,
			Type:              kubeapplierapi.ApplyDesireTypeServerSideApply,
			TargetItem: kubeapplierapi.ResourceReference{
				Version:   "v1",
				Resource:  targetItemResource,
				Namespace: targetItemNamespace,
				Name:      targetItemName,
			},
			ServerSideApply: &kubeapplierapi.ServerSideApplyConfig{
				KubeContent: &runtime.RawExtension{Raw: content},
			},
		},
		Tags: map[string]string{kubeapplierapi.TagControllerName: controllerName},
	}, nil
}
