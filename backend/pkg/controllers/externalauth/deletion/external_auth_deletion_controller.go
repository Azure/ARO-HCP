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

package deletion

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/kubeappliercosmosstorage"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	unionkubeapplierinformers "github.com/Azure/ARO-HCP/internal/database/unioninformers/kubeapplier"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// externalAuthDeletionController issues a Cosmos external auth delete
// for ExternalAuths that have their DeletionTimestamp and
// ClusterServiceDeletionTimestamp set and their ClusterServiceID
// cleared, once external-auth-scoped apply and read desires and all
// child resources have been cleaned up.
type externalAuthDeletionController struct {
	externalAuthLister           corelisters.ExternalAuthLister
	serviceProviderClusterLister corelisters.ServiceProviderClusterLister
	resourcesDBClient            corecosmosstorage.ResourcesDBClient
	kubeApplierDBClients         kubeappliercosmosstorage.KubeApplierDBClients
}

var _ controllerutils.ExternalAuthSyncer = (*externalAuthDeletionController)(nil)

const ExternalAuthDeletionControllerControllerName = "ExternalAuthDeletionController"

func NewExternalAuthDeletionController(
	resourcesDBClient corecosmosstorage.ResourcesDBClient,
	informers coreinformers.BackendInformers,
	kubeApplierInformers *unionkubeapplierinformers.UnionKubeApplierInformers,
	kubeApplierDBClients kubeappliercosmosstorage.KubeApplierDBClients,
) controllerutils.Controller {
	_, externalAuthLister := informers.ExternalAuths()
	_, serviceProviderClusterLister := informers.ServiceProviderClusters()
	syncer := &externalAuthDeletionController{
		externalAuthLister:           externalAuthLister,
		serviceProviderClusterLister: serviceProviderClusterLister,
		resourcesDBClient:            resourcesDBClient,
		kubeApplierDBClients:         kubeApplierDBClients,
	}

	controller := controllerutils.NewExternalAuthWatchingController(
		ExternalAuthDeletionControllerControllerName,
		resourcesDBClient,
		informers,
		time.Minute,
		syncer,
	)
	controller.AddInterestingResource(coreapi.ExternalAuthResourceType, "*")
	controller.AddInterestingResource(kubeapplierapi.ExternalAuthScopedApplyDesireResourceType, "*")
	controller.AddInterestingResource(kubeapplierapi.ExternalAuthScopedReadDesireResourceType, "*")

	// External-auth-scoped desires sit directly under the external auth, so the
	// parent walk resolves them to this controller's key. Desire removal has to
	// wake the controller or the ExternalAuth stays until the next resync.
	if kubeApplierInformers != nil {
		readDesireInformer, _ := kubeApplierInformers.ReadDesires()
		applyDesireInformer, _ := kubeApplierInformers.ApplyDesires()
		if err := controller.QueueForInformers(0, readDesireInformer, applyDesireInformer); err != nil {
			panic(err) // coding error
		}
	}

	return controller
}

// NeedsWork reports whether the deleter has unfinished business for the
// given ExternalAuth. All the following conditions must be met:
// - DeletionTimestamp must be set
// - ClusterServiceDeletionTimestamp must be set
// - ClusterServiceID must be nil
func (c *externalAuthDeletionController) NeedsWork(externalAuth *coreapi.ExternalAuth) bool {
	return externalAuth.ServiceProviderProperties.DeletionTimestamp != nil &&
		externalAuth.ServiceProviderProperties.ClusterServiceDeletionTimestamp != nil &&
		externalAuth.ServiceProviderProperties.ClusterServiceID == nil
}

// SyncOnce calls Cosmos to delete the ExternalAuth when the NeedsWork
// condition is met and all the delete preconditions are met:
//  1. All external-auth-scoped apply and read desires are gone.
//  2. All other Cosmos child resources are deleted.
func (c *externalAuthDeletionController) SyncOnce(ctx context.Context, key controllerutils.HCPExternalAuthKey) error {
	logger := utils.LoggerFromContext(ctx)

	cachedExternalAuth, err := c.externalAuthLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, key.HCPExternalAuthName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get external auth from cache: %w", err))
	}
	if !c.NeedsWork(cachedExternalAuth) {
		return nil
	}

	externalAuthCRUD := c.resourcesDBClient.HCPClusters(key.SubscriptionID, key.ResourceGroupName).ExternalAuth(key.HCPClusterName)
	externalAuth, err := externalAuthCRUD.Get(ctx, key.HCPExternalAuthName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get external auth: %w", err))
	}
	if !c.NeedsWork(externalAuth) {
		return nil
	}

	preconditionMet, err := c.deletePreconditionExternalAuthScopedDesiresGone(ctx, key)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to check external-auth-scoped desire precondition: %w", err))
	}
	if !preconditionMet {
		return nil
	}

	preconditionMet, err = c.deletePreconditionCosmosChildResourcesDeleted(ctx, key)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to check precondition: %w", err))
	}
	if !preconditionMet {
		return nil
	}

	logger.Info("deleting external auth from Cosmos")
	err = externalAuthCRUD.Delete(ctx, key.HCPExternalAuthName)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to delete external auth from Cosmos: %w", err))
	}
	logger.Info("external auth deleted from Cosmos")

	return nil
}

// deletePreconditionCosmosChildResourcesDeleted checks if the cosmos
// child resources have been deleted. It ignores external auth
// controllers, as there might be controllers still running for the
// ExternalAuth until the very end of the deletion process.
func (c *externalAuthDeletionController) deletePreconditionCosmosChildResourcesDeleted(ctx context.Context, key controllerutils.HCPExternalAuthKey) (bool, error) {
	logger := utils.LoggerFromContext(ctx)

	externalAuthResourceID := key.GetResourceID()
	untypedCRUD, err := c.resourcesDBClient.UntypedCRUD(*externalAuthResourceID)
	if err != nil {
		return false, utils.TrackError(fmt.Errorf("failed to create untyped CRUD for child check: %w", err))
	}
	childIterator, err := untypedCRUD.ListRecursive(ctx, nil)
	if err != nil {
		return false, utils.TrackError(fmt.Errorf("failed to list child resources: %w", err))
	}
	for _, childResource := range childIterator.Items(ctx) {
		// We ignore external auth controllers here, as there might be controllers still running for the ExternalAuth until the very
		// end of the deletion process
		if strings.EqualFold(childResource.ResourceType, coreapi.ExternalAuthControllerResourceType.String()) {
			continue
		}
		logger.Info("child resource still exists, waiting for cleanup", "childResourceID", childResource.ResourceID)
		return false, nil
	}
	if err := childIterator.GetError(); err != nil {
		return false, utils.TrackError(fmt.Errorf("error iterating child resources: %w", err))
	}

	return true, nil
}

// deletePreconditionExternalAuthScopedDesiresGone reports whether every
// external-auth-scoped apply and read desire has been removed. The ExternalAuth
// document stays until they are gone. The management cluster that holds those
// documents is recorded on the cluster's ServiceProviderCluster.
func (c *externalAuthDeletionController) deletePreconditionExternalAuthScopedDesiresGone(ctx context.Context, key controllerutils.HCPExternalAuthKey) (bool, error) {
	logger := utils.LoggerFromContext(ctx)

	serviceProviderCluster, err := c.serviceProviderClusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return true, nil
	}
	if err != nil {
		return false, utils.TrackError(fmt.Errorf("failed to get ServiceProviderCluster from cache: %w", err))
	}
	if serviceProviderCluster.Status.ManagementClusterResourceID == nil {
		return true, nil
	}

	managementClusterID := serviceProviderCluster.Status.ManagementClusterResourceID
	kubeApplierDBClient, err := c.kubeApplierDBClients.For(ctx, managementClusterID)
	if err != nil {
		return false, err
	}
	if kubeApplierDBClient == nil {
		logger.Info("waiting for kube-applier DB client to be available for external auth desire precondition", "managementCluster", managementClusterID.String())
		return false, nil
	}

	applyDesireCRUD, err := kubeApplierDBClient.ApplyDesiresForExternalAuth(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, key.HCPExternalAuthName)
	if err != nil {
		return false, fmt.Errorf("failed to get kube-applier CRUD for ApplyDesire precondition: %w", err)
	}
	applyDesireIterator, err := applyDesireCRUD.List(ctx, &cosmosstorageutils.DBClientListResourceDocsOptions{})
	if err != nil {
		return false, fmt.Errorf("failed to list ApplyDesire documents for precondition check: %w", err)
	}
	applyCounts := map[string]int{}
	for _, desire := range applyDesireIterator.Items(ctx) {
		applyCounts[desireControllerName(desire.Tags)]++
	}
	if err := applyDesireIterator.GetError(); err != nil {
		return false, fmt.Errorf("error iterating ApplyDesires for precondition check: %w", err)
	}

	readDesireCRUD, err := kubeApplierDBClient.ReadDesiresForExternalAuth(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, key.HCPExternalAuthName)
	if err != nil {
		return false, fmt.Errorf("failed to get kube-applier CRUD for ReadDesire precondition: %w", err)
	}
	readDesireIterator, err := readDesireCRUD.List(ctx, &cosmosstorageutils.DBClientListResourceDocsOptions{})
	if err != nil {
		return false, fmt.Errorf("failed to list ReadDesire documents for precondition check: %w", err)
	}
	readCounts := map[string]int{}
	for _, desire := range readDesireIterator.Items(ctx) {
		readCounts[desireControllerName(desire.Tags)]++
	}
	if err := readDesireIterator.GetError(); err != nil {
		return false, fmt.Errorf("error iterating ReadDesires for precondition check: %w", err)
	}

	if len(applyCounts) == 0 && len(readCounts) == 0 {
		return true, nil
	}

	logger.Info("waiting for external-auth-scoped apply and read desires to be deleted",
		"applyDesires", formatDesireCounts(applyCounts),
		"readDesires", formatDesireCounts(readCounts))
	return false, nil
}

func desireControllerName(tags map[string]string) string {
	if len(tags) == 0 {
		return "unknown"
	}
	name := tags[kubeapplierapi.TagControllerName]
	if len(name) == 0 {
		return "unknown"
	}
	return name
}

func formatDesireCounts(counts map[string]int) string {
	if len(counts) == 0 {
		return "0"
	}
	parts := make([]string, 0, len(counts))
	for controller, count := range counts {
		parts = append(parts, fmt.Sprintf("%d from %s", count, controller))
	}
	slices.Sort(parts)
	return strings.Join(parts, ", ")
}
