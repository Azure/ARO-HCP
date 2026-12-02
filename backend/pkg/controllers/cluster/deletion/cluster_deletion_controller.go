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
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	utilsclock "k8s.io/utils/clock"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/azureresourcescosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/billingcosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/kubeappliercosmosstorage"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	unionkubeapplierinformers "github.com/Azure/ARO-HCP/internal/database/unioninformers/kubeapplier"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// clusterDeletionController issues a Cosmos cluster delete
// for the Clusters that have their DeletionTimestamp and ClusterServiceDeletionTimestamp set,
// their ClusterServiceID has been cleared, and all child NodePool and
// ExternalAuth Cosmos documents have been deleted.
type clusterDeletionController struct {
	clusterLister                corelisters.ClusterLister
	serviceProviderClusterLister corelisters.ServiceProviderClusterLister
	resourcesDBClient            corecosmosstorage.ResourcesDBClient
	azureResourcesDBClient       azureresourcescosmosstorage.AzureResourcesDBClient
	billingDBClient              billingcosmosstorage.BillingDBClient
	kubeApplierDBClients         kubeappliercosmosstorage.KubeApplierDBClients
	passiveClock                 utilsclock.PassiveClock
}

var _ controllerutils.ClusterSyncer = (*clusterDeletionController)(nil)

const ClusterDeletionControllerControllerName = "ClusterDeletionController"

func NewClusterDeletionController(
	clock utilsclock.PassiveClock,
	resourcesDBClient corecosmosstorage.ResourcesDBClient,
	azureResourcesDBClient azureresourcescosmosstorage.AzureResourcesDBClient,
	billingDBClient billingcosmosstorage.BillingDBClient,
	informers coreinformers.BackendInformers,
	kubeApplierDBClients kubeappliercosmosstorage.KubeApplierDBClients,
	kubeApplierInformers *unionkubeapplierinformers.UnionKubeApplierInformers,
) controllerutils.Controller {
	_, clusterLister := informers.Clusters()
	_, serviceProviderClusterLister := informers.ServiceProviderClusters()
	syncer := &clusterDeletionController{
		clusterLister:                clusterLister,
		serviceProviderClusterLister: serviceProviderClusterLister,
		resourcesDBClient:            resourcesDBClient,
		azureResourcesDBClient:       azureResourcesDBClient,
		billingDBClient:              billingDBClient,
		kubeApplierDBClients:         kubeApplierDBClients,
		passiveClock:                 clock,
	}

	controller := controllerutils.NewClusterWatchingController(
		ClusterDeletionControllerControllerName,
		resourcesDBClient,
		informers,
		kubeApplierInformers,
		time.Minute,
		syncer,
	)
	// Cleanup must include every remaining child, including legacy desire names.
	controller.AddInterestingResource(coreapi.ClusterResourceType, "*")
	controller.AddInterestingResource(coreapi.ServiceProviderClusterResourceType, coreapi.ServiceProviderClusterResourceName)
	controller.AddInterestingResource(coreapi.NodePoolResourceType, "*")
	controller.AddInterestingResource(coreapi.ExternalAuthResourceType, "*")
	controller.AddInterestingResource(coreapi.SystemAdminCredentialRequestResourceType, "*")
	controller.AddInterestingResource(coreapi.SystemAdminCredentialRevocationResourceType, "*")
	controller.AddInterestingResource(coreapi.ClusterScopedManagementClusterContentResourceType, "*")
	controller.AddInterestingResource(kubeapplierapi.ClusterScopedApplyDesireResourceType, "*")
	nodePoolInformer, _ := informers.NodePools()
	externalAuthInformer, _ := informers.ExternalAuths()
	requestInformer, _ := informers.SystemAdminCredentialRequests()
	revocationInformer, _ := informers.SystemAdminCredentialRevocations()
	if err := controller.QueueForChildInformers(0, nodePoolInformer, externalAuthInformer, requestInformer, revocationInformer); err != nil {
		panic(err)
	}

	return controller
}

// NeedsWork reports whether the deleter has unfinished business for the given
// Cluster. All the following conditions must be met:
// - DeletionTimestamp must be set
// - ClusterServiceDeletionTimestamp must be set
// - ClusterServiceID must be nil
func (c *clusterDeletionController) NeedsWork(cluster *coreapi.Cluster) bool {
	return cluster.ServiceProviderProperties.DeletionTimestamp != nil &&
		cluster.ServiceProviderProperties.ClusterServiceDeletionTimestamp != nil &&
		cluster.ServiceProviderProperties.ClusterServiceID == nil
}

// SyncOnce deletes a Cluster document from Cosmos after verifying that all
// deletion preconditions are satisfied:
//  1. All node pool documents are deleted.
//  2. All external auth documents are deleted.
//  3. All other Cosmos child resources are deleted.
//
// Before removing the cluster document, its billing identity is retained on the
// active DELETE operation, which records the cutoff when completing. Cleanup
// without an active operation records a fallback cutoff directly. Returns nil
// without acting when NeedsWork is false or any precondition is not yet met.
func (c *clusterDeletionController) SyncOnce(ctx context.Context, key controllerutils.HCPClusterKey) error {
	logger := utils.LoggerFromContext(ctx)

	cachedCluster, err := c.clusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get cluster from cache: %w", err))
	}
	if !c.NeedsWork(cachedCluster) {
		return nil
	}

	cachedSPC, _ := c.serviceProviderClusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)

	// Confirm against the live document.
	clusterCRUD := c.resourcesDBClient.HCPClusters(key.SubscriptionID, key.ResourceGroupName)
	cluster, err := clusterCRUD.Get(ctx, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get cluster: %w", err))
	}
	if !c.NeedsWork(cluster) {
		return nil
	}

	preconditionMet, err := c.deletePreconditionTLSCertificatesCleared(ctx, key)
	if err != nil {
		return utils.TrackError(err)
	}
	if !preconditionMet {
		return nil
	}
	// Precondition: all cluster-scoped ApplyDesires for this cluster must be gone.
	// Node-pool-scoped desires are handled by the node pool deletion pipeline.
	preconditionMet, err = c.deletePreconditionAllApplyDesiresGone(ctx, key, cachedSPC)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to check ApplyDesire precondition: %w", err))
	}
	if !preconditionMet {
		return nil
	}

	// Precondition: all node pool Cosmos docs must be deleted
	preconditionMet, err = deletePreconditionAllNodePoolsDeleted(ctx, c.resourcesDBClient, key)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to check precondition: %w", err))
	}
	if !preconditionMet {
		return nil
	}

	// Precondition: all external auth Cosmos docs must be deleted
	preconditionMet, err = deletePreconditionAllExternalAuthsDeleted(ctx, c.resourcesDBClient, key)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to check precondition: %w", err))
	}
	if !preconditionMet {
		return nil
	}

	// Precondition: all credential request Cosmos docs must be deleted
	preconditionMet, err = deletePreconditionAllCredentialRequestsDeleted(ctx, c.resourcesDBClient, key)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to check precondition: %w", err))
	}
	if !preconditionMet {
		return nil
	}

	// Precondition: all credential revocation Cosmos docs must be deleted
	preconditionMet, err = deletePreconditionAllCredentialRevocationsDeleted(ctx, c.resourcesDBClient, key)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to check precondition: %w", err))
	}
	if !preconditionMet {
		return nil
	}

	// Precondition: all Cosmos child resources must be deleted (except controllers)
	preconditionMet, err = c.deletePreconditionCosmosChildResourcesDeleted(ctx, key)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to check precondition: %w", err))
	}
	if !preconditionMet {
		return nil
	}

	// Precondition: all Cosmos documents in the AzureResources container for this cluster
	// must be deleted (today only DeploymentStackDesire). They live in a separate Cosmos
	// container, which deletePreconditionCosmosChildResourcesDeleted does not walk, so
	// without this gate the cluster document (and therefore the delete operation) could
	// complete while one of those Cosmos documents is left orphaned.
	preconditionMet, err = c.deletePreconditionCosmosChildAzureResourcesDeleted(ctx, key)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to check azure resources container precondition: %w", err))
	}
	if !preconditionMet {
		return nil
	}

	// Preserve the billing identity before removing the cluster. The operation
	// controller owns the common endTime/cutoff and must not rediscover a newer
	// cluster incarnation by ARM ID after this document is gone.
	err = c.prepareBillingCompletion(ctx, cluster)
	if errors.Is(err, cosmosstorageutils.ErrAmbiguousResult) {
		logger.Error(err, "Failed to mark CosmosDB billing record for deletion")
	} else if err != nil {
		return utils.TrackError(err)
	}

	logger.Info("deleting cluster from Cosmos")
	err = clusterCRUD.Delete(ctx, key.HCPClusterName)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to delete cluster from Cosmos: %w", err))
	}
	logger.Info("cluster deleted from Cosmos")

	return nil
}

func (c *clusterDeletionController) prepareBillingCompletion(ctx context.Context, cluster *coreapi.Cluster) error {
	if name := cluster.ServiceProviderProperties.ActiveOperationID; name != "" {
		crud := c.resourcesDBClient.Operations(cluster.ID.SubscriptionID)
		op, err := crud.Get(ctx, name)
		if err != nil && !cosmosstorageutils.IsNotFoundError(err) {
			return err
		}
		if err == nil && !op.Status.IsTerminal() && op.Request == cosmosstorageutils.OperationRequestDelete &&
			op.ExternalID != nil && strings.EqualFold(op.ExternalID.String(), cluster.ID.String()) {
			id := cluster.ServiceProviderProperties.BillingDocumentCosmosID
			if id == "" {
				// Failed creates need not have billing. Preserve the existing cleanup
				// behavior for legacy clusters without a billing-document link.
				return controllerutils.MarkBillingDocumentDeleted(ctx, c.billingDBClient, cluster.ID, c.passiveClock.Now())
			}
			if op.ClusterDeletionBillingDocumentID == id {
				return nil
			}
			if op.ClusterDeletionBillingDocumentID != "" {
				return fmt.Errorf("delete operation has a different billing document identity")
			}
			replacement := op.DeepCopy()
			replacement.ClusterDeletionBillingDocumentID = id
			_, err = crud.Replace(ctx, replacement, nil)
			return err
		}
	}
	// Cleanup can continue after a DELETE has failed or its operation has
	// expired. There is no successful user-visible endTime in that case.
	return controllerutils.MarkBillingDocumentDeleted(ctx, c.billingDBClient, cluster.ID, c.passiveClock.Now())
}

func (c *clusterDeletionController) deletePreconditionTLSCertificatesCleared(ctx context.Context, key controllerutils.HCPClusterKey) (bool, error) {
	spc, err := c.resourcesDBClient.ServiceProviderClusters(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return true, nil
	}
	if err != nil {
		return false, utils.TrackError(fmt.Errorf("failed to get ServiceProviderCluster for TLS certificate deletion gate: %w", err))
	}
	if spc.Status.AzureResources.KubeAPIServerCertificate != nil || spc.Status.AzureResources.IngressCertificate != nil {
		utils.LoggerFromContext(ctx).Info("waiting for TLS certificate references to be cleared before deleting the cluster")
		return false, nil
	}
	return true, nil
}

// deletePreconditionCosmosChildResourcesDeleted checks if the cosmos child resources
// have been deleted, ignoring cluster controllers and orphaned nodepool/externalauth
// controller status documents (which are left behind by the nodepool/externalauth
// deletion pipelines and cleaned up by the orphan scraper).
func (c *clusterDeletionController) deletePreconditionCosmosChildResourcesDeleted(ctx context.Context, key controllerutils.HCPClusterKey) (bool, error) {
	logger := utils.LoggerFromContext(ctx)

	clusterCRUD := c.resourcesDBClient.HCPClusters(key.SubscriptionID, key.ResourceGroupName)
	cluster, err := clusterCRUD.Get(ctx, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return false, nil
	}
	if err != nil {
		return false, utils.TrackError(fmt.Errorf("failed to get cluster: %w", err))
	}

	// Orphaned controller status documents may linger under nodepools and
	// externalauths after their parent documents have been deleted. We skip
	// those here because the orphan scraper handles them.
	skipSubtreeTypes := []azcorearm.ResourceType{
		coreapi.NodePoolResourceType,
		coreapi.ExternalAuthResourceType,
		coreapi.SystemAdminCredentialRequestResourceType,
		coreapi.SystemAdminCredentialRevocationResourceType,
	}

	clusterResourceID := cluster.ID
	untypedCRUD, err := c.resourcesDBClient.UntypedCRUD(*clusterResourceID)
	if err != nil {
		return false, utils.TrackError(fmt.Errorf("failed to create untyped CRUD for child check: %w", err))
	}
	childIterator, err := untypedCRUD.ListRecursive(ctx, nil)
	if err != nil {
		return false, utils.TrackError(fmt.Errorf("failed to list child resources: %w", err))
	}
	for _, childResource := range childIterator.Items(ctx) {
		if strings.EqualFold(childResource.ResourceType, coreapi.ClusterControllerResourceType.String()) {
			continue
		}
		if hasSkippedResourceTypePrefix(childResource.ResourceID, skipSubtreeTypes) {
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

// deletePreconditionCosmosChildAzureResourcesDeleted reports whether every Cosmos
// document in the AzureResources container scoped under this cluster (today only
// DeploymentStackDesire) has been deleted. This precondition reads Cosmos only; it
// does not touch the Azure ARM API. Those documents live in a separate Cosmos
// container, which deletePreconditionCosmosChildResourcesDeleted does not walk, and
// the cluster child-resources cleanup controller removes them during teardown.
// Gating the cluster document deletion on them keeps the cluster (and therefore the
// delete operation, which completes only once the cluster document is gone) from
// finalizing while one of those Cosmos documents would otherwise be left orphaned.
//
// The walk is an untyped resourceID-prefix recursion over the container rather than a
// typed per-type List, so it blocks on any document type the container may hold (not
// just DeploymentStackDesire) and cannot be defeated by a resourceType mismatch that a
// typed List might silently skip. Whatever writes a cluster-scoped document into this
// container must therefore also delete it during cluster teardown, or this precondition
// will block the cluster deletion.
//
// Documents under subtrees with their own deletion pipelines (nodepools, external auths,
// system-admin credential requests/revocations) are skipped, mirroring
// deletePreconditionCosmosChildResourcesDeleted: those pipelines own their own
// AzureResources container documents, and cluster deletion already waits for those
// resources to be gone via dedicated preconditions.
func (c *clusterDeletionController) deletePreconditionCosmosChildAzureResourcesDeleted(ctx context.Context, key controllerutils.HCPClusterKey) (bool, error) {
	logger := utils.LoggerFromContext(ctx)

	clusterCRUD := c.resourcesDBClient.HCPClusters(key.SubscriptionID, key.ResourceGroupName)
	cluster, err := clusterCRUD.Get(ctx, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return false, nil
	}
	if err != nil {
		return false, utils.TrackError(fmt.Errorf("failed to get cluster: %w", err))
	}

	// Subtrees with their own deletion pipelines are skipped here, mirroring
	// deletePreconditionCosmosChildResourcesDeleted. Cluster deletion already waits for all
	// nodepools and external auths to be deleted via their own preconditions, and their
	// cleanup controllers own any AzureResources container documents scoped under them
	// (for example future nodepool-scoped DeploymentStackDesires). Gating on those here
	// would duplicate that ownership and risk blocking on documents this controller does
	// not clean up.
	skipSubtreeTypes := []azcorearm.ResourceType{
		coreapi.NodePoolResourceType,
		coreapi.ExternalAuthResourceType,
		coreapi.SystemAdminCredentialRequestResourceType,
		coreapi.SystemAdminCredentialRevocationResourceType,
	}

	untypedCRUD, err := c.azureResourcesDBClient.UntypedCRUD(*cluster.ID)
	if err != nil {
		return false, utils.TrackError(fmt.Errorf("failed to create untyped CRUD for azure resources container check: %w", err))
	}
	childIterator, err := untypedCRUD.ListRecursive(ctx, nil)
	if err != nil {
		return false, utils.TrackError(fmt.Errorf("failed to list azure resources container documents: %w", err))
	}
	for _, childResource := range childIterator.Items(ctx) {
		if hasSkippedResourceTypePrefix(childResource.ResourceID, skipSubtreeTypes) {
			continue
		}
		logger.Info("azure resources container Cosmos document still exists, waiting for cleanup",
			"childResourceID", childResource.ResourceID)
		return false, nil
	}
	if err := childIterator.GetError(); err != nil {
		return false, utils.TrackError(fmt.Errorf("error iterating azure resources container documents: %w", err))
	}

	return true, nil
}

// deletePreconditionAllApplyDesiresGone checks that no ApplyDesires remain for
// this cluster. Each controller that creates ApplyDesires is responsible for
// cleaning up its own; this method only verifies they are all gone before
// proceeding. The log message reports remaining counts per controller so
// operators can see which controller is lagging.
func (c *clusterDeletionController) deletePreconditionAllApplyDesiresGone(ctx context.Context, key controllerutils.HCPClusterKey, spc *coreapi.ServiceProviderCluster) (bool, error) {
	logger := utils.LoggerFromContext(ctx)

	if spc == nil || spc.Status.ManagementClusterResourceID == nil {
		return true, nil
	}

	managementClusterID := spc.Status.ManagementClusterResourceID
	kubeApplierDBClient, err := c.kubeApplierDBClients.For(ctx, managementClusterID)
	if err != nil {
		return false, err
	}
	if kubeApplierDBClient == nil {
		logger.Info("waiting for kube-applier DB client to be available for ApplyDesire precondition", "managementCluster", managementClusterID.String())
		return false, nil
	}

	kubeApplierCRUD, err := kubeApplierDBClient.ApplyDesiresForCluster(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if err != nil {
		return false, fmt.Errorf("failed to get kube-applier CRUD for ApplyDesire precondition: %w", err)
	}

	applyDesireIterator, err := kubeApplierCRUD.List(ctx, &cosmosstorageutils.DBClientListResourceDocsOptions{})
	if err != nil {
		return false, fmt.Errorf("failed to list ApplyDesire documents for precondition check: %w", err)
	}

	controllerCounts := map[string]int{}
	for _, desire := range applyDesireIterator.Items(ctx) {
		controller := "unknown"
		if desire.Tags != nil {
			if name := desire.Tags[kubeapplierapi.TagControllerName]; name != "" {
				controller = name
			}
		}
		controllerCounts[controller]++
	}
	if err := applyDesireIterator.GetError(); err != nil {
		return false, fmt.Errorf("error iterating ApplyDesires for precondition check: %w", err)
	}

	if len(controllerCounts) > 0 {
		var parts []string
		for controller, count := range controllerCounts {
			parts = append(parts, fmt.Sprintf("%d from %s", count, controller))
		}
		slices.Sort(parts)
		logger.Info("waiting for all ApplyDesires to be deleted",
			"remaining", strings.Join(parts, ", "))
		return false, nil
	}
	return true, nil
}
