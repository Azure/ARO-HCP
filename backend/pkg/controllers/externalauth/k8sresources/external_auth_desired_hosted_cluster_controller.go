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
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	hsv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	controllerutil "github.com/Azure/ARO-HCP/internal/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const ExternalAuthDesiredHostedClusterControllerName = "ExternalAuthDesiredHostedCluster"

type externalAuthDesiredHostedClusterSyncer struct {
	resourcesDBClient            corecosmosstorage.ResourcesDBClient
	externalAuthLister           corelisters.ExternalAuthLister
	serviceProviderClusterLister corelisters.ServiceProviderClusterLister
}

var _ controllerutils.ClusterSyncer = (*externalAuthDesiredHostedClusterSyncer)(nil)

// NewExternalAuthDesiredHostedClusterController writes the cluster's external
// auth configuration onto ServiceProviderCluster.Spec.DesiredHostedCluster as
// OIDC providers. Deleting an external auth removes its provider.
func NewExternalAuthDesiredHostedClusterController(
	resourcesDBClient corecosmosstorage.ResourcesDBClient,
	informers coreinformers.BackendInformers,
) controllerutils.Controller {
	externalAuthInformer, externalAuthLister := informers.ExternalAuths()
	_, serviceProviderClusterLister := informers.ServiceProviderClusters()
	syncer := &externalAuthDesiredHostedClusterSyncer{
		resourcesDBClient:            resourcesDBClient,
		externalAuthLister:           externalAuthLister,
		serviceProviderClusterLister: serviceProviderClusterLister,
	}
	controller := controllerutils.NewClusterWatchingController(
		ExternalAuthDesiredHostedClusterControllerName,
		resourcesDBClient,
		informers,
		nil,
		5*time.Minute,
		syncer,
	)
	if err := controller.QueueForChildInformers(0, externalAuthInformer); err != nil {
		panic(err)
	}
	return controller
}

func (s *externalAuthDesiredHostedClusterSyncer) SyncOnce(ctx context.Context, key controllerutils.HCPClusterKey) error {
	serviceProviderCluster, err := s.serviceProviderClusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(err)
	}
	externalAuths, err := s.externalAuthLister.ListForCluster(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if err != nil {
		return utils.TrackError(fmt.Errorf("list external auths: %w", err))
	}
	providers, err := mapToOpenShiftConfigV1OIDCProviders(externalAuths)
	if err != nil {
		return utils.TrackError(err)
	}
	// ListForCluster order is not stable. Sorting by name keeps the slice
	// identical across reconciles so NeedsUpdate does not rewrite
	// DesiredHostedCluster when only the order changed.
	slices.SortFunc(providers, func(a, b configv1.OIDCProvider) int {
		return cmp.Compare(a.Name, b.Name)
	})
	replacement := serviceProviderCluster.DeepCopy()
	if replacement.Spec.DesiredHostedCluster == nil {
		replacement.Spec.DesiredHostedCluster = &hsv1beta1.HostedCluster{}
	}
	hostedCluster := replacement.Spec.DesiredHostedCluster
	if hostedCluster.Spec.Configuration == nil {
		hostedCluster.Spec.Configuration = &hsv1beta1.ClusterConfiguration{}
	}
	hostedCluster.Spec.Configuration.Authentication = &configv1.AuthenticationSpec{
		Type:          configv1.AuthenticationTypeOIDC,
		OIDCProviders: providers,
	}
	if !controllerutil.NeedsUpdate(serviceProviderCluster, replacement) {
		return nil
	}
	_, err = s.resourcesDBClient.ServiceProviderClusters(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName).Replace(ctx, replacement, nil)
	if cosmosstorageutils.IsPreconditionFailedError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("replace desired hosted cluster external auth: %w", err))
	}
	return nil
}
