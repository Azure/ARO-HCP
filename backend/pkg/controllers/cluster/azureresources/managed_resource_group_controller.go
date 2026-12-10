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

package azureresources

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"time"

	"k8s.io/utils/ptr"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/coreapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	azureclient "github.com/Azure/ARO-HCP/backend/pkg/azure/client"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/controllerconfig"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	controllerutil "github.com/Azure/ARO-HCP/internal/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	unionkubeapplierinformers "github.com/Azure/ARO-HCP/internal/database/unioninformers/kubeapplier"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// ManagedResourceGroupControllerName is the single source of truth for this
// controller's name. It is used for the workqueue name (a Prometheus label),
// context/logger controller name, and log fields.
const ManagedResourceGroupControllerName = "EnsureManagedResourceGroup"

// managedResourceGroupProvisioningRequeueInterval is how long to wait before re-checking a
// managed resource group that Azure reports is still provisioning (e.g. Creating/Updating).
// The reconcile schedules an explicit requeue after this delay instead of confirming it or
// treating the in-progress state as an error.
const managedResourceGroupProvisioningRequeueInterval = 10 * time.Second

// managedResourceGroupSyncer ensures the cluster's managed resource group (MRG)
// exists in Azure and reflects its state onto
// ServiceProviderCluster.Status.AzureResources.ManagedResourceGroup.
//
// In the non-deletion path this controller is the actor that CREATES the MRG:
// when the resource group does not exist yet it calls CreateOrUpdate, claiming
// ownership via ManagedBy = cluster ID, and then records it as confirmed so that
// DB-consuming code (for example the cluster child-resources cleanup gate) can
// reason about the MRG without reaching into Azure directly.
//
// Deletion is still owned by Cluster Service: the deletion path is observe-only, unless
// the managed resource group has been orphaned, and merely mirrors the observed state so the
// cluster deletion gate can decide when it is safe to proceed.
type managedResourceGroupSyncer struct {
	ownershipMarker              string
	resourcesDBClient            corecosmosstorage.ResourcesDBClient
	clusterLister                corelisters.ClusterLister
	serviceProviderClusterLister corelisters.ServiceProviderClusterLister
	subscriptionLister           corelisters.SubscriptionLister
	azureFPAClientBuilder        azureclient.FirstPartyApplicationClientBuilder

	// enqueueAfter lets the syncer schedule a delayed re-processing of a cluster key
	// (bypassing the workqueue's rate limiter) when Azure reports the managed resource
	// group is still provisioning. It is wired from the controller in
	// NewManagedResourceGroupController.
	enqueueAfter controllerutils.AfterEnqueuer
}

var _ controllerutils.ClusterSyncer = (*managedResourceGroupSyncer)(nil)

// NewManagedResourceGroupController creates a cluster-watching controller that
// creates the cluster's managed resource group in Azure when it does not exist
// (non-deletion path) and keeps
// ServiceProviderCluster.Status.AzureResources.ManagedResourceGroup in sync with
// its observed state.
func NewManagedResourceGroupController(
	ownershipMarker string,
	resourcesDBClient corecosmosstorage.ResourcesDBClient,
	serviceProviderClusterLister corelisters.ServiceProviderClusterLister,
	subscriptionLister corelisters.SubscriptionLister,
	azureFPAClientBuilder azureclient.FirstPartyApplicationClientBuilder,
	informers coreinformers.BackendInformers,
	kubeApplierInformers *unionkubeapplierinformers.UnionKubeApplierInformers,
) controllerutils.Controller {
	_, clusterLister := informers.Clusters()

	syncer := &managedResourceGroupSyncer{
		ownershipMarker:              ownershipMarker,
		resourcesDBClient:            resourcesDBClient,
		clusterLister:                clusterLister,
		serviceProviderClusterLister: serviceProviderClusterLister,
		subscriptionLister:           subscriptionLister,
		azureFPAClientBuilder:        azureFPAClientBuilder,
	}

	controller := controllerutils.NewClusterWatchingController(
		ManagedResourceGroupControllerName,
		resourcesDBClient,
		informers,
		kubeApplierInformers,
		5*time.Minute,
		syncer,
	)
	controller.AddInterestingResource(coreapi.ClusterResourceType, "*")
	controller.AddInterestingResource(coreapi.ServiceProviderClusterResourceType, coreapi.ServiceProviderClusterResourceName)
	controller.AddInterestingResource(azcorearm.SubscriptionResourceType, "*")

	// The syncer schedules its own fast requeue (via EnqueueAfter) when Azure reports the
	// managed resource group is still provisioning, rather than relying on error-based
	// rate-limited requeue. genericWatchingController implements AfterEnqueuer; assert it here
	// so a wiring regression fails loudly at startup.
	if enqueuer, ok := controller.(controllerutils.AfterEnqueuer); ok {
		syncer.enqueueAfter = enqueuer
	} else {
		panic(fmt.Sprintf("%s controller must implement AfterEnqueuer", ManagedResourceGroupControllerName))
	}

	return controller
}

// NeedsWork reports whether SyncOnce has anything to do.
//
//   - While the cluster is being deleted there is work only while a reference is
//     still set: we re-check Azure until the managed resource group is gone, then
//     clear the references (opening the deletion gate) and have nothing more to do.
//   - While the cluster is not being deleted, an unconfirmed resource group needs
//     reconciliation. Confirmed groups need ownership tag reconciliation only
//     when an ownership marker is configured.
func (c *managedResourceGroupSyncer) NeedsWork(cluster *coreapi.Cluster, serviceProviderCluster *coreapi.ServiceProviderCluster) bool {
	managedResourceGroup := serviceProviderCluster.Status.AzureResources.ManagedResourceGroup
	if cluster.ServiceProviderProperties.DeletionTimestamp != nil {
		return managedResourceGroup.PendingAzureResource != nil || managedResourceGroup.AzureResource != nil
	}
	return managedResourceGroup.AzureResource == nil || c.ownershipMarker != ""
}

// SyncOnce reads the cluster and ServiceProviderCluster from the informer caches,
// short-circuits via NeedsWork, and then dispatches to the deletion or
// non-deletion (reconcile) path. The non-deletion path creates the resource group
// when it is missing; deletion remains observe-only (Cluster Service owns it), unless the managed
// resource group has been orphaned.
func (c *managedResourceGroupSyncer) SyncOnce(ctx context.Context, key controllerutils.HCPClusterKey) error {
	cluster, err := c.clusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get Cluster: %w", err))
	}

	existingServiceProviderCluster, err := c.serviceProviderClusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		// CreateServiceProviderCluster will populate it; we'll be re-enqueued via
		// the ServiceProviderCluster informer.
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get ServiceProviderCluster: %w", err))
	}

	// Short-circuit on the cheap lister reads before doing anything fallible.
	if !c.NeedsWork(cluster, existingServiceProviderCluster) {
		return nil
	}

	if cluster.ServiceProviderProperties.DeletionTimestamp != nil {
		return c.deleteManagedResourceGroup(ctx, cluster, existingServiceProviderCluster)
	}
	if existingServiceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource != nil {
		return c.backfillManagedResourceGroup(ctx, cluster)
	}
	return c.reconcileManagedResourceGroup(ctx, key, cluster, existingServiceProviderCluster)
}

// reconcileManagedResourceGroup ensures the managed resource group exists for a
// cluster that is not being deleted and reflects its state onto the
// ServiceProviderCluster.
//
// It first records the resource group as PendingAzureResource and persists that
// intent BEFORE querying Azure, so that a Get failure - or a resource group that
// does not exist yet - still leaves a durable pending marker (keeping the deletion
// gate closed) rather than an empty reference. It then queries Azure and:
//
//   - not found: creates the resource group via CreateOrUpdate, claiming ownership via
//     ManagedBy = this cluster's ID. A create failure returns an error so the sync retries
//     with the pending marker still in place.
//   - other error: returns the error so the sync retries.
//   - exists: proceeds with the resource group returned by Get.
//
// In both the not-found (post-create) and exists cases the resource group is handled by two
// separate, inline calls: validateManagedResourceGroup classifies ownership and provisioning
// state without side effects, then — based on its result — this function itself either schedules
// a requeue (in-progress state), returns an error (owned by another cluster, or a
// failed/terminal state), or calls persistManagedResourceGroup to record it as AzureResource
// (Succeeded). The requeue (EnqueueAfter) happens here, not inside a helper.
func (c *managedResourceGroupSyncer) reconcileManagedResourceGroup(ctx context.Context, key controllerutils.HCPClusterKey, cluster *coreapi.Cluster, existingServiceProviderCluster *coreapi.ServiceProviderCluster) error {
	// A cluster should always have a managed resource group name recorded on its
	// CustomerProperties. If it is empty, something is wrong upstream; return a hard
	// error so the syncer retries rather than silently skipping.
	managedResourceGroupName := cluster.CustomerProperties.Platform.ManagedResourceGroup
	if len(managedResourceGroupName) == 0 {
		return utils.TrackError(fmt.Errorf("managed resource group name is empty for cluster %q", cluster.ID.String()))
	}

	managedResourceGroupID, err := coreapihelpers.ToResourceGroupResourceID(cluster.ID.SubscriptionID, managedResourceGroupName)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to build managed resource group resource ID: %w", err))
	}

	// Set pending before Get: persist the intent so a subsequent Get failure or a
	// not-yet-created resource group still leaves a durable pending marker.
	if existingServiceProviderCluster.Status.AzureResources.ManagedResourceGroup.PendingAzureResource == nil {
		replacement := existingServiceProviderCluster.DeepCopy()
		replacement.Status.AzureResources.ManagedResourceGroup.PendingAzureResource = managedResourceGroupID
		existingServiceProviderCluster, err = c.persistIfChanged(ctx, cluster, existingServiceProviderCluster, replacement)
		if err != nil {
			return utils.TrackError(err)
		}
	}

	rgClient, err := c.resourceGroupsClient(ctx, cluster.ID.SubscriptionID)
	if err != nil {
		return utils.TrackError(err)
	}

	getResponse, getErr := rgClient.Get(ctx, managedResourceGroupID.Name, nil)
	switch {
	case isNotFound(getErr):
		// The managed resource group does not exist yet. Create it in Azure, claiming
		// ownership via ManagedBy = this cluster's ID. A create failure returns an error so
		// a later pass retries with the pending marker still in place.
		created, createErr := c.createManagedResourceGroup(ctx, cluster, managedResourceGroupID.Name, rgClient)
		if createErr != nil {
			return utils.TrackError(fmt.Errorf("failed to create managed resource group %q: %w", managedResourceGroupID.Name, createErr))
		}
		requeue, err := validateManagedResourceGroup(cluster, managedResourceGroupID, created)
		if err != nil {
			return err
		}
		if requeue {
			c.enqueueAfter.EnqueueAfter(key, managedResourceGroupProvisioningRequeueInterval)
			return nil
		}
		return c.persistManagedResourceGroup(ctx, cluster, existingServiceProviderCluster, managedResourceGroupID)
	case getErr != nil:
		return utils.TrackError(fmt.Errorf("failed to get managed resource group %q: %w", managedResourceGroupID.Name, getErr))
	default:
		// The managed resource group already exists. getResponse is a value type; its fields
		// are only meaningful here, where the Get succeeded.
		requeue, err := validateManagedResourceGroup(cluster, managedResourceGroupID, getResponse.ResourceGroup)
		if err != nil {
			return err
		}
		if requeue {
			c.enqueueAfter.EnqueueAfter(key, managedResourceGroupProvisioningRequeueInterval)
			return nil
		}
		// Check for conflicting ownership before confirming. The confirmed-group path
		// retries any tag write independently of controllers waiting on this reference.
		if _, err := c.ownershipTagToBackfill(cluster, managedResourceGroupID.Name, getResponse.ResourceGroup); err != nil {
			return err
		}
		return c.persistManagedResourceGroup(ctx, cluster, existingServiceProviderCluster, managedResourceGroupID)
	}
}

// createManagedResourceGroup creates (or updates) the managed resource group in Azure with
// the desired Location and ManagedBy = this cluster's ID, and returns the resulting resource
// group. The caller is responsible for validating it (ownership + provisioning state) before
// persisting it (see validateManagedResourceGroup / persistManagedResourceGroup).
//
// CreateOrUpdate is idempotent: if the resource group was created concurrently with a matching
// ManagedBy, Azure returns it unchanged. A conflicting ManagedBy or Location (for example a
// foreign or pre-existing resource group that appeared between the Get and this call) makes
// Azure return an error, which is surfaced to the caller so the sync retries rather than
// recording someone else's resource group as ours.
func (c *managedResourceGroupSyncer) createManagedResourceGroup(ctx context.Context, cluster *coreapi.Cluster, managedResourceGroupName string, rgClient azureclient.ResourceGroupsClient) (armresources.ResourceGroup, error) {
	logger := utils.LoggerFromContext(ctx)
	logger.Info("creating managed resource group", "managedResourceGroup", managedResourceGroupName)

	desired := buildDesiredManagedResourceGroup(cluster, managedResourceGroupName)
	if c.ownershipMarker != "" {
		desired.Tags = map[string]*string{controllerconfig.ManagedResourceGroupOwnershipTag: ptr.To(c.ownershipMarker)}
	}
	response, err := rgClient.CreateOrUpdate(ctx, managedResourceGroupName, desired, nil)
	if err != nil {
		return armresources.ResourceGroup{}, err
	}
	logger.Info("created managed resource group", "managedResourceGroup", managedResourceGroupName)
	return response.ResourceGroup, nil
}

// validateManagedResourceGroup checks that an observed resource group (returned by Get or
// CreateOrUpdate) is owned by this cluster and classifies its Azure provisioning state. It has
// NO side effects: it never persists and never schedules a requeue. The caller
// (reconcileManagedResourceGroup) acts on the returned values inline:
//
//   - Succeeded and owned by this cluster (ManagedBy == this cluster): returns (false, nil) —
//     the caller persists the resource group as AzureResource.
//   - in-progress (Accepted/Creating/Updating/Deleting): returns (true, nil) — the caller
//     schedules a requeue and leaves the pending marker in place.
//   - not owned by this cluster (ManagedBy unset, unparseable, or a different cluster), or a
//     failed/terminal/unrecognized/absent provisioning state: returns (false, err) — the caller
//     returns the error so the sync retries.
//
// Ownership is checked positively: only a resource group whose ManagedBy equals this cluster is
// adopted. An unset/unparseable ManagedBy (unclaimed) is NOT treated as ours - both this
// controller's creates and Cluster Service stamp ManagedBy, so an unstamped resource group was
// never created for this cluster, and confirming it would adopt a resource group we do not own
// (for example a pre-existing group whose name collides with the configured managed resource
// group name).
func validateManagedResourceGroup(cluster *coreapi.Cluster, managedResourceGroupID *azcorearm.ResourceID, resourceGroup armresources.ResourceGroup) (bool, error) {
	if !ownedByThisCluster(resourceGroup.ManagedBy, cluster.ID) {
		return false, utils.TrackError(fmt.Errorf("managed resource group %q is not owned by this cluster (ManagedBy=%q, want %q)",
			managedResourceGroupID.Name, managedByValue(resourceGroup.ManagedBy), cluster.ID.String()))
	}

	if resourceGroup.Properties == nil || resourceGroup.Properties.ProvisioningState == nil {
		return false, utils.TrackError(fmt.Errorf("managed resource group %q has no provisioning state", managedResourceGroupID.Name))
	}

	switch state := *resourceGroup.Properties.ProvisioningState; state {
	case string(armresources.ProvisioningStateSucceeded):
		return false, nil
	case string(armresources.ProvisioningStateAccepted),
		string(armresources.ProvisioningStateCreating),
		string(armresources.ProvisioningStateUpdating),
		string(armresources.ProvisioningStateDeleting):
		// Another actor (for example Cluster Service) is mid-flight. Signal the caller to
		// requeue rather than confirming; this is not an error.
		return true, nil
	default:
		// Failed, Canceled, or any unrecognized/terminal state: surface an error so the sync
		// retries rather than confirming a resource group that is not healthy.
		return false, utils.TrackError(fmt.Errorf("managed resource group %q is in provisioning state %q, want %q",
			managedResourceGroupID.Name, state, string(armresources.ProvisioningStateSucceeded)))
	}
}

// persistManagedResourceGroup records the managed resource group as the confirmed AzureResource:
// it clears the PendingAzureResource marker, sets AzureResource, and persists the change (a
// no-op write when nothing changed). It performs no validation and no requeuing; callers must
// validate with validateManagedResourceGroup first.
func (c *managedResourceGroupSyncer) persistManagedResourceGroup(ctx context.Context, cluster *coreapi.Cluster, existingServiceProviderCluster *coreapi.ServiceProviderCluster, managedResourceGroupID *azcorearm.ResourceID) error {
	replacement := existingServiceProviderCluster.DeepCopy()
	reference := &replacement.Status.AzureResources.ManagedResourceGroup
	reference.PendingAzureResource = nil
	reference.AzureResource = managedResourceGroupID
	_, err := c.persistIfChanged(ctx, cluster, existingServiceProviderCluster, replacement)
	return utils.TrackError(err)
}

// deleteManagedResourceGroup observes the managed resource group, unless orphaned, while the cluster
// is being deleted and reflects its state so the cluster child-resources cleanup
// gate can decide when it is safe to remove the ServiceProviderCluster document.
//
// NeedsWork guarantees a reference is still set when we reach here, so we derive the
// managed resource group ID from that reference, query Azure and:
//
//   - not found: clear both references so the deletion gate opens.
//   - other error: return the error so the gate stays closed until we can positively
//     determine the resource group state.
//   - exists but not owned by this cluster (owned by another cluster, or unclaimed/unstamped):
//     a foreign / pre-existing resource group we must not delete on our behalf, so clear both
//     references to open the deletion gate rather than blocking cluster deletion forever.
//   - exists and owned by this cluster: promote a pending-only reference to the confirmed
//     AzureResource (ownership is already established on this path), then leave the reference
//     in place so the gate stays closed. If Cluster Service deletion has completed and left the
//     group orphaned, begin deleting it; otherwise Cluster Service owns the resource group's
//     deletion. TODO: begin deletion.
func (c *managedResourceGroupSyncer) deleteManagedResourceGroup(ctx context.Context, cluster *coreapi.Cluster, existingServiceProviderCluster *coreapi.ServiceProviderCluster) error {
	logger := utils.LoggerFromContext(ctx)

	// A reference is guaranteed set here (see NeedsWork). Prefer the confirmed
	// AzureResource, falling back to the PendingAzureResource marker.
	currentReference := existingServiceProviderCluster.Status.AzureResources.ManagedResourceGroup
	managedResourceGroupID := currentReference.AzureResource
	if managedResourceGroupID == nil {
		managedResourceGroupID = currentReference.PendingAzureResource
	}

	rgClient, err := c.resourceGroupsClient(ctx, cluster.ID.SubscriptionID)
	if err != nil {
		return utils.TrackError(err)
	}

	getResponse, getErr := rgClient.Get(ctx, managedResourceGroupID.Name, nil)
	switch {
	case isNotFound(getErr):
		// The managed resource group is gone: clear both references so the deletion
		// gate opens and the ServiceProviderCluster document can be removed.
		return utils.TrackError(c.clearManagedResourceGroupReferences(ctx, cluster, existingServiceProviderCluster))
	case getErr != nil:
		return utils.TrackError(getErr)
	case !ownedByThisCluster(getResponse.ManagedBy, cluster.ID):
		// The managed resource group exists but is not owned by this cluster - either
		// owned by another cluster or unclaimed (empty/unstamped ManagedBy). Both this
		// controller and Cluster Service stamp ManagedBy, so an unclaimed group was never
		// ours; we must not delete a resource group we do not own. It is not ours to wait
		// on either, so clear both references to open the deletion gate rather than blocking
		// cluster deletion forever.
		return utils.TrackError(c.clearManagedResourceGroupReferences(ctx, cluster, existingServiceProviderCluster))
	default:
		// The managed resource group exists and is owned by this cluster (the
		// !ownedByThisCluster case above already handled every other outcome, so
		// ownership is positively established here).
		//
		// If only PendingAzureResource is set: its creation was confirmed in Azure but AzureResource was
		// never persisted (a failed confirm-persist, or a crash) and deletion began before
		// reconcile could promote it - promote it to the confirmed AzureResource now as a first step. The
		// confirmed reference is what ownership-gated consumers (for example the mock FPA role assignment
		// controllers) act on, so without this a genuinely-owned managed resource group would
		// go unrecognized as ours during teardown and its Owner grant would never be kept
		// alive. Promotion is safe on the deletion path: consumers that gate creation work on
		// AzureResource no-op while the cluster is deleting, and the deletion gate treats
		// pending and confirmed references identically.
		if currentReference.AzureResource == nil {
			if err := c.promoteManagedResourceGroupReferenceToConfirmed(ctx, cluster, existingServiceProviderCluster, managedResourceGroupID); err != nil {
				return utils.TrackError(err)
			}
		}

		if getResponse.Properties == nil || getResponse.Properties.ProvisioningState == nil {
			return utils.TrackError(fmt.Errorf("managed resource group %q has no provisioning state", managedResourceGroupID.Name))
		}
		provisioningState := *getResponse.Properties.ProvisioningState

		// If Cluster Service deletion has completed and the managed resource group
		// is still not in a deleting state, it has been orphaned and therefore we
		// should delete it.
		if cluster.ServiceProviderProperties.DeletionTimestamp != nil &&
			cluster.ServiceProviderProperties.ClusterServiceDeletionTimestamp != nil &&
			(cluster.ServiceProviderProperties.ClusterServiceID == nil || cluster.ServiceProviderProperties.ClusterServiceID.String() == "") &&
			provisioningState != string(armresources.ProvisioningStateDeleting) {
			logger.Info("deleting orphaned managed resource group", "managedResourceGroup", managedResourceGroupID.Name,
				"managedBy", getResponse.ManagedBy, "provisioningState", provisioningState)
			_, err := rgClient.BeginDelete(ctx, managedResourceGroupID.Name, nil)
			if err != nil {
				if isNotFound(err) {
					// The managed resource group was deleted between the Get and BeginDelete calls
					// (race with Cluster Service or external deletion). Treat this as success.
					logger.Info("managed resource group already deleted", "managedResourceGroup", managedResourceGroupID.Name)
					return utils.TrackError(c.clearManagedResourceGroupReferences(ctx, cluster, existingServiceProviderCluster))
				}
				return utils.TrackError(fmt.Errorf("failed to delete managed resource group %q: %w", managedResourceGroupID.Name, err))
			}
			// do not poll for deletion completion here which will block this thread.
			// on the next sync(s) the reference will be cleared once the MRG no longer exists.
		}

		// TODO: The above logic is only to remove orphaned managed resource groups
		// while Cluster Service is still responsible for processing the deletion.
		// Changes here are still required to move the responsibility of deleting the
		// managed resource group to the RP.
		return nil
	}
}

// promoteManagedResourceGroupReferenceToConfirmed moves a pending managed resource group
// reference to the confirmed AzureResource (clearing the pending marker) and persists the
// change. Unlike persistManagedResourceGroup it makes no claim about the Azure provisioning
// state; callers must have validated ownership (ManagedBy == this cluster) first. It is used
// on the deletion path to record ownership for a resource group whose creation was confirmed
// in Azure but never persisted as confirmed. persistIfChanged makes this a no-op write when
// the reference is already confirmed.
func (c *managedResourceGroupSyncer) promoteManagedResourceGroupReferenceToConfirmed(ctx context.Context, cluster *coreapi.Cluster, existingServiceProviderCluster *coreapi.ServiceProviderCluster, managedResourceGroupID *azcorearm.ResourceID) error {
	replacement := existingServiceProviderCluster.DeepCopy()
	reference := &replacement.Status.AzureResources.ManagedResourceGroup
	reference.PendingAzureResource = nil
	reference.AzureResource = managedResourceGroupID
	_, err := c.persistIfChanged(ctx, cluster, existingServiceProviderCluster, replacement)
	return utils.TrackError(err)
}

// clearManagedResourceGroupReferences clears both the pending and confirmed managed
// resource group references on the ServiceProviderCluster and persists the change,
// opening the cluster deletion gate. persistIfChanged makes this a no-op write when the
// references are already clear.
func (c *managedResourceGroupSyncer) clearManagedResourceGroupReferences(ctx context.Context, cluster *coreapi.Cluster, existingServiceProviderCluster *coreapi.ServiceProviderCluster) error {
	replacement := existingServiceProviderCluster.DeepCopy()
	reference := &replacement.Status.AzureResources.ManagedResourceGroup
	reference.PendingAzureResource = nil
	reference.AzureResource = nil
	_, err := c.persistIfChanged(ctx, cluster, existingServiceProviderCluster, replacement)
	return err
}

// persistIfChanged replaces the ServiceProviderCluster when replacement differs
// from existing and returns the object to use for any subsequent write (the freshly
// persisted document on success, or existing when nothing changed). A Cosmos
// precondition conflict is treated as success (another writer updated the document
// first; we'll be re-enqueued and retry).
func (c *managedResourceGroupSyncer) persistIfChanged(ctx context.Context, cluster *coreapi.Cluster, existing, replacement *coreapi.ServiceProviderCluster) (*coreapi.ServiceProviderCluster, error) {
	if !controllerutil.NeedsUpdate(existing, replacement) {
		return existing, nil
	}

	logger := utils.LoggerFromContext(ctx)
	managedResourceGroup := replacement.Status.AzureResources.ManagedResourceGroup
	logger.Info("reflecting managed resource group state onto ServiceProviderCluster",
		"azureResource", resourceIDString(managedResourceGroup.AzureResource),
		"pendingAzureResource", resourceIDString(managedResourceGroup.PendingAzureResource))

	updated, err := c.resourcesDBClient.ServiceProviderClusters(cluster.ID.SubscriptionID, cluster.ID.ResourceGroupName, cluster.ID.Name).Replace(ctx, replacement, nil)
	if cosmosstorageutils.IsPreconditionFailedError(err) {
		return existing, nil
	}
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to replace ServiceProviderCluster: %w", err))
	}
	return updated, nil
}

// isNotFound reports whether err indicates the managed resource group does not
// exist in Azure.
func isNotFound(err error) bool {
	return azureclient.IsResourceGroupNotFoundErr(err)
}

// ownedByThisCluster reports whether a resource group's ManagedBy value positively
// identifies clusterID as its owner: ManagedBy must be set, parse as a resource ID, and
// equal clusterID. An empty or unparseable ManagedBy returns false - "unclaimed" is not
// "ours". Both this controller's creates and Cluster Service stamp ManagedBy, so a group
// with no stamp was never created for this cluster; treating it as ours would adopt or
// delete a resource group we do not own. Ownership checks (confirming on create, and
// deciding whether to delete/wait on teardown) therefore all gate on this positive check.
func ownedByThisCluster(managedBy *string, clusterID *azcorearm.ResourceID) bool {
	if managedBy == nil || len(*managedBy) == 0 {
		return false
	}
	managedByID, err := azcorearm.ParseResourceID(*managedBy)
	if err != nil {
		return false
	}
	return controllerutil.ResourceIDsEqual(managedByID, clusterID)
}

// managedByValue safely dereferences a resource group's ManagedBy for logging.
func managedByValue(managedBy *string) string {
	if managedBy == nil {
		return ""
	}
	return *managedBy
}

// buildDesiredManagedResourceGroup builds the Azure resource group this controller
// wants to create for the cluster: the Location is taken from the cluster and
// ManagedBy is set to the cluster's resource ID so the resource group is claimed as
// ours (and recognized as such by ownedByThisCluster on later observations). No
// tags are set.
func buildDesiredManagedResourceGroup(cluster *coreapi.Cluster, managedResourceGroupName string) armresources.ResourceGroup {
	return armresources.ResourceGroup{
		// Name is read-only per the SDK type, but the API accepts it on CreateOrUpdate
		// as long as it matches the name argument; set it for clarity.
		Name:      ptr.To(managedResourceGroupName),
		Location:  ptr.To(cluster.Location),
		ManagedBy: ptr.To(cluster.ID.String()),
	}
}

// resourceIDString renders an optional resource ID for structured logging without
// panicking on a nil pointer (azcorearm.ResourceID.String has a pointer receiver).
func resourceIDString(id *azcorearm.ResourceID) string {
	if id == nil {
		return ""
	}
	return id.String()
}

// resourceGroupsClient builds an FPA-credentialed Azure ResourceGroups client for
// the given subscription, resolving the tenant ID from the subscription document.
func (c *managedResourceGroupSyncer) resourceGroupsClient(ctx context.Context, subscriptionID string) (azureclient.ResourceGroupsClient, error) {
	subscription, err := c.subscriptionLister.Get(ctx, subscriptionID)
	if err != nil {
		return nil, fmt.Errorf("failed to get subscription %q: %w", subscriptionID, err)
	}
	if subscription.Properties == nil || subscription.Properties.TenantId == nil {
		return nil, fmt.Errorf("subscription %q has no tenant ID", subscriptionID)
	}

	rgClient, err := c.azureFPAClientBuilder.ResourceGroupsClient(*subscription.Properties.TenantId, subscriptionID)
	if err != nil {
		return nil, fmt.Errorf("failed to build resource groups client: %w", err)
	}
	return rgClient, nil
}

// backfillManagedResourceGroup visits only groups referenced by a live local cluster.
func (c *managedResourceGroupSyncer) backfillManagedResourceGroup(ctx context.Context, cluster *coreapi.Cluster) error {
	name := cluster.CustomerProperties.Platform.ManagedResourceGroup
	if name == "" {
		return utils.TrackError(fmt.Errorf("managed resource group name is empty for cluster %q", cluster.ID.String()))
	}
	client, err := c.resourceGroupsClient(ctx, cluster.ID.SubscriptionID)
	if err != nil {
		return utils.TrackError(err)
	}
	rg, err := client.Get(ctx, name, nil)
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get managed resource group %q for ownership backfill: %w", name, err))
	}
	tagName, err := c.ownershipTagToBackfill(cluster, name, rg.ResourceGroup)
	if err != nil || tagName == "" {
		return err
	}
	tags := maps.Clone(rg.Tags)
	if tags == nil {
		tags = map[string]*string{}
	}
	tags[tagName] = ptr.To(c.ownershipMarker)
	// Update only tags, preserving the group's location, ManagedBy and existing tags.
	_, err = client.Update(ctx, name, armresources.ResourceGroupPatchable{Tags: tags}, nil)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to backfill ownership marker on managed resource group %q: %w", name, err))
	}
	utils.LoggerFromContext(ctx).Info("Backfilled managed resource group ownership marker", "managedResourceGroup", name, "ownershipMarker", c.ownershipMarker)
	return nil
}

// ownershipTagToBackfill returns the Azure tag key to write, preserving its existing casing.
// An empty key means no write is needed. A conflicting owner or region is an error.
func (c *managedResourceGroupSyncer) ownershipTagToBackfill(cluster *coreapi.Cluster, name string, rg armresources.ResourceGroup) (string, error) {
	if c.ownershipMarker == "" {
		return "", nil
	}
	if !ownedByThisCluster(rg.ManagedBy, cluster.ID) || !strings.EqualFold(ptr.Deref(rg.Location, ""), cluster.Location) {
		return "", utils.TrackError(fmt.Errorf("refusing to tag managed resource group %q: ManagedBy or location does not match the local cluster", name))
	}
	if rg.Properties != nil && ptr.Deref(rg.Properties.ProvisioningState, "") == "Deleting" {
		return "", nil
	}
	tagName := controllerconfig.ManagedResourceGroupOwnershipTag
	for key, value := range rg.Tags {
		if !strings.EqualFold(key, tagName) {
			continue
		}
		if ptr.Deref(value, "") == c.ownershipMarker {
			return "", nil
		}
		if ptr.Deref(value, "") != "" {
			return "", utils.TrackError(fmt.Errorf("managed resource group %q already belongs to RP instance %q", name, *value))
		}
		tagName = key
	}
	return tagName, nil
}
