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

package mockfparoleassignments

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/utils/ptr"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/authorization/armauthorization/v2"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeploymentstacks/v2"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/azureresourcesapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/azureresourcesapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/azureresourcescosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/azure/roleassignment"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	controllerutil "github.com/Azure/ARO-HCP/internal/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/azureresourcesinformers"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/azureresourceslisters"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// MockFPARoleAssignmentsControllerName is the single source of truth for this
// controller's name. It is used for the workqueue name (a Prometheus label),
// context/logger controller name, and log fields.
const MockFPARoleAssignmentsControllerName = "MockFPARoleAssignments"

const (
	// mockFPARoleAssignmentsAzureDeploymentStackName is the deployment stack name, stable within
	// each cluster's managed resource group.
	mockFPARoleAssignmentsAzureDeploymentStackName = "mock-fpa-role-assignments-over-mrg"
	// roleAssignmentAPIVersion is the ARM API version embedded in each
	// Microsoft.Authorization/roleAssignments template resource.
	roleAssignmentAPIVersion = "2022-04-01"
)

// mockFPARoleAssignmentsSyncer publishes the mock FPA Owner role assignment over
// the managed resource group as a single StackDesire authenticated as the ARM
// permissions manager identity, so the stack desires controller can apply or
// delete it in Azure. It only runs when the backend has no real FPA.
//
// It does not call Azure itself. It reserves a role assignment resource ID for a
// key that does not have one yet and persists it before use, then renders every
// non-draining key into one ARM template. A key that has started deconfigure
// (DeconfigureTimestamp set) is excluded from the template immediately, which
// lets the stack desires controller delete it from Azure right away rather than
// after a time-based wait.
type mockFPARoleAssignmentsSyncer struct {
	clusterLister                corelisters.ClusterLister
	serviceProviderClusterLister corelisters.ServiceProviderClusterLister
	subscriptionLister           corelisters.SubscriptionLister
	deploymentStackDesireLister  azureresourceslisters.DeploymentStackDesireLister
	resourcesDBClient            corecosmosstorage.ResourcesDBClient
	azureResourcesDBClient       azureresourcescosmosstorage.AzureResourcesDBClient
}

var _ controllerutils.ClusterSyncer = (*mockFPARoleAssignmentsSyncer)(nil)

// NewMockFPARoleAssignmentsController creates a cluster-watching controller that
// publishes ServiceProviderCluster.Status.MockFirstPartyApplicationRoleAssignmentsOverManagedResourceGroup
// as a StackDesire for the stack desires controller to reconcile against Azure.
func NewMockFPARoleAssignmentsController(
	resourcesDBClient corecosmosstorage.ResourcesDBClient,
	azureResourcesDBClient azureresourcescosmosstorage.AzureResourcesDBClient,
	backendInformers coreinformers.BackendInformers,
	azureResourcesInformers azureresourcesinformers.AzureResourcesInformers,
) controllerutils.Controller {
	_, clusterLister := backendInformers.Clusters()
	_, serviceProviderClusterLister := backendInformers.ServiceProviderClusters()
	_, subscriptionLister := backendInformers.Subscriptions()
	deploymentStackDesireInformer, deploymentStackDesireLister := azureResourcesInformers.DeploymentStackDesires()

	syncer := &mockFPARoleAssignmentsSyncer{
		clusterLister:                clusterLister,
		serviceProviderClusterLister: serviceProviderClusterLister,
		subscriptionLister:           subscriptionLister,
		deploymentStackDesireLister:  deploymentStackDesireLister,
		resourcesDBClient:            resourcesDBClient,
		azureResourcesDBClient:       azureResourcesDBClient,
	}

	controller := controllerutils.NewClusterWatchingController(
		MockFPARoleAssignmentsControllerName,
		resourcesDBClient,
		backendInformers,
		nil,
		5*time.Minute,
		syncer,
	)
	controller.AddInterestingResource(coreapi.ClusterResourceType, "*")
	controller.AddInterestingResource(coreapi.ServiceProviderClusterResourceType, coreapi.ServiceProviderClusterResourceName)
	controller.AddInterestingResource(azcorearm.SubscriptionResourceType, "*")

	// AddInterestingResource only filters events, it does not subscribe to them.
	// Wire the DeploymentStackDesire informer as an actual event source so that
	// the stack desires controller writing an observed Azure status back onto the
	// desire re-triggers this controller, which consumes that status to advance its
	// stamp/drop state machine. Resync is 0: the periodic resync is done once on the
	// cluster (key) resource inside NewClusterWatchingController. This watch only
	// needs to fire on actual DeploymentStackDesire changes.
	if err := controller.QueueForChildInformers(0, deploymentStackDesireInformer); err != nil {
		panic(err)
	}
	controller.AddInterestingResource(azureresourcesapi.ClusterScopedDeploymentStackDesireResourceType, azureresourcesapi.MockFPARoleAssignmentsDeploymentStackDesireName)

	return controller
}

func (s *mockFPARoleAssignmentsSyncer) SyncOnce(ctx context.Context, key controllerutils.HCPClusterKey) error {
	logger := utils.LoggerFromContext(ctx)

	existingCluster, err := s.clusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get Cluster from cache: %w", err))
	}

	existingServiceProviderCluster, err := s.serviceProviderClusterLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get ServiceProviderCluster: %w", err))
	}

	scope := confirmedManagedResourceGroupID(existingServiceProviderCluster.Status.AzureResources.ManagedResourceGroup)
	// Deletion must NOT short-circuit while the managed resource group still exists.
	// The mock FPA deletes the MRG using exactly this Owner assignment (its base
	// subscription role grants resourceGroups read/write but NOT delete), so tearing
	// the assignment down at the start of deletion - or never creating it because the
	// controller only now caught up - would leave the MRG undeletable and orphaned.
	// We therefore keep the assignment published for as long as the MRG is confirmed as
	// ours (AzureResource set), even during cluster teardown, and only clean up the
	// bookkeeping StackDesire once that confirmed reference is cleared by the managed
	// resource group controller (the MRG is gone, or was found to be owned by another
	// cluster). The assignment itself is MRG-scoped, so Azure removes it in cascade with
	// the MRG.
	if existingCluster.ServiceProviderProperties.DeletionTimestamp != nil && scope == nil {
		err := s.deleteDeploymentStackDesireDatabaseEntry(ctx, key)
		if err != nil {
			return fmt.Errorf("failed to delete mock FPA role assignments DeploymentStackDesire from the database: %w", err)
		}
		return nil
	}

	if scope == nil {
		// Role assignment names and the stack target are both scoped to the managed
		// resource group. Nothing can be published yet.
		return nil
	}

	// Publishing an empty template rather than deleting the whole stack keeps the
	// stack (which lives in and cascades away with the managed resource group anyway) and
	// avoids create/delete churn if a key is later re-added.

	// Reserve the mock FPA role assignment resource IDs onto the ServiceProviderCluster as a first step. This ensures
	// that the role assignments references are not lost if the DeploymentStackDesire is not published yet. In the future
	// the references will be generated randomly and non deterministically.
	desiredServiceProviderCluster, err := s.serviceProviderClusterWithReservedAzureResourceIDs(existingServiceProviderCluster, scope)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to reserve mock FPA role assignment resource IDs: %w", err))
	}
	if controllerutil.NeedsUpdate(existingServiceProviderCluster, desiredServiceProviderCluster) {
		logger.Info("reserving mock FPA role assignment resource IDs onto ServiceProviderCluster")
		persisted, err := s.resourcesDBClient.ServiceProviderClusters(existingCluster.ID.SubscriptionID, existingCluster.ID.ResourceGroupName, existingCluster.ID.Name).Replace(ctx, desiredServiceProviderCluster, nil)
		if cosmosstorageutils.IsPreconditionFailedError(err) {
			return nil
		}
		if err != nil {
			return utils.TrackError(fmt.Errorf("failed to replace ServiceProviderCluster: %w", err))
		}
		desiredServiceProviderCluster = persisted
	}

	desiredSpec, err := s.desiredDeploymentStackDesireSpec(desiredServiceProviderCluster, scope)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to build desired mock FPA role assignments DeploymentStackDesire spec: %w", err))
	}

	err = s.publishDeploymentStackDesire(ctx, key, desiredSpec)
	if err != nil {
		return fmt.Errorf("failed to publish mock FPA role assignments DeploymentStackDesire: %w", err)
	}

	return nil
}

// confirmedManagedResourceGroupID returns the resource ID of the managed resource group
// once it has been confirmed as owned by this cluster, or nil otherwise. It is the single
// definition of "which reference the mock FPA may act on", shared by the publishing
// controller (which needs the ID) and the intent controller (which needs its presence).
//
// It uses only the confirmed AzureResource, never the PendingAzureResource marker. The
// managed resource group controller persists the pending marker BEFORE it queries Azure
// and validates ownership, so a pending-only reference may point at a resource group that
// is owned by another cluster. Publishing an Owner grant against such a group would be
// orphaned: this cluster's teardown never deletes a foreign group, so the MRG-scoped
// assignment never cascades away, and teardown only deletes the bookkeeping desire.
// AzureResource is set only after the managed resource group controller has validated
// ManagedBy == this cluster - including the promotion it performs on the deletion path for
// a managed resource group whose creation was confirmed in Azure but never persisted - so
// gating on it means we only ever publish against a group we own, while still covering the
// pending-only-at-delete-time case.
func confirmedManagedResourceGroupID(ref coreapi.AzureReference) *azcorearm.ResourceID {
	return ref.AzureResource
}

// serviceProviderClusterWithReservedAzureResourceIDs returns a copy of existing with a
// ReservedAzureResourceID assigned to every non-draining role assignment key that does not
// have one yet. Draining keys keep whatever reserved ID they already had; naming is a
// one-time reservation, never recomputed.
//
// It is pure (no I/O): the caller persists the result, so the reserved ID is recorded
// durably before it is rendered into the deployment stack. An error is returned only for
// an internal failure building the deterministic resource ID.
func (s *mockFPARoleAssignmentsSyncer) serviceProviderClusterWithReservedAzureResourceIDs(existing *coreapi.ServiceProviderCluster, scope *azcorearm.ResourceID) (*coreapi.ServiceProviderCluster, error) {
	replacement := existing.DeepCopy()

	keys := make([]coreapi.RoleAssignmentKey, 0, len(replacement.Status.MockFirstPartyApplicationRoleAssignmentsOverManagedResourceGroup))
	for key := range replacement.Status.MockFirstPartyApplicationRoleAssignmentsOverManagedResourceGroup {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, compareRoleAssignmentKeyByPrincipalAndResourceID)

	for _, key := range keys {
		status := replacement.Status.MockFirstPartyApplicationRoleAssignmentsOverManagedResourceGroup[key]
		if status.DeconfigureTimestamp != nil {
			continue
		}

		// If the resource id has been reserved we don't recalculate it. The reason for this is that Azure
		// does not allow setting two role assignments with the same principal, scope and role so if one already exists that
		// is originally set using that information we must keep it as otherwise if the name generation logic changes we would end up
		// with two role assignments with the same principal, scope and role.
		if status.ReservedAzureResourceID != nil {
			continue
		}

		// The map key is the lowercased identity: the Azure role assignment name must be
		// generated from the ORIGINAL casing (it must match what Cluster Service generates),
		// which is preserved on the status.
		if status.CasePreservedPrincipalID == "" || status.CasePreservedRoleDefinitionResourceID == "" {
			return nil, utils.TrackError(fmt.Errorf("mock FPA role assignment with map key %+v has no case-preserved principal/role definition casing", key))
		}
		reservedID, err := azcorearm.ParseResourceID(roleassignment.ManagedResourceGroupScopedRoleAssignmentResourceID(scope.String(), status.CasePreservedPrincipalID, status.CasePreservedRoleDefinitionResourceID))
		if err != nil {
			return nil, utils.TrackError(fmt.Errorf("failed to parse reserved role assignment resource ID: %w", err))
		}
		status.ReservedAzureResourceID = reservedID
	}

	return replacement, nil
}

// desiredDeploymentStackDesireSpec builds the StackDesire spec that applies every
// non-draining key as one ARM template, authenticated as the ARM permissions
// manager identity.
func (s *mockFPARoleAssignmentsSyncer) desiredDeploymentStackDesireSpec(
	serviceProviderCluster *coreapi.ServiceProviderCluster,
	scope *azcorearm.ResourceID,
) (azureresourcesapi.DeploymentStackDesireSpec, error) {
	target, err := azcorearm.ParseResourceID(scope.String() + "/providers/Microsoft.Resources/deploymentStacks/" + mockFPARoleAssignmentsAzureDeploymentStackName)
	if err != nil {
		return azureresourcesapi.DeploymentStackDesireSpec{}, utils.TrackError(fmt.Errorf("failed to parse mock FPA role assignments stack resource ID: %w", err))
	}

	resources, err := roleAssignmentTemplateResources(serviceProviderCluster.Status.MockFirstPartyApplicationRoleAssignmentsOverManagedResourceGroup)
	if err != nil {
		return azureresourcesapi.DeploymentStackDesireSpec{}, utils.TrackError(fmt.Errorf("failed to build role assignment template resources: %w", err))
	}

	return azureresourcesapi.DeploymentStackDesireSpec{
		TargetResourceID: target,
		Authentication: azureresourcesapi.DeploymentStackDesireAuthentication{
			Type: azureresourcesapi.DeploymentStackDesireAuthenticationTypeInsecureARMPermissionsManager,
		},
		Action:            azureresourcesapi.DeploymentStackDesireActionTypeApply,
		ReconcileBehavior: azureresourcesapi.DeploymentStackDesireReconcileBehaviorUnrestricted,
		Stack: &armdeploymentstacks.DeploymentStack{
			Properties: &armdeploymentstacks.DeploymentStackProperties{
				Template: map[string]any{
					"$schema":        "https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#",
					"contentVersion": "1.0.0.0",
					"resources":      resources,
				},
				ActionOnUnmanage: &armdeploymentstacks.ActionOnUnmanage{
					Resources:        ptr.To(armdeploymentstacks.UnmanageActionResourceModeDelete),
					ResourceGroups:   ptr.To(armdeploymentstacks.UnmanageActionResourceGroupModeDetach),
					ManagementGroups: ptr.To(armdeploymentstacks.UnmanageActionManagementGroupModeDetach),
				},
				DenySettings: &armdeploymentstacks.DenySettings{
					Mode: ptr.To(armdeploymentstacks.DenySettingsModeNone),
				},
			},
		},
	}, nil
}

// roleAssignmentTemplateResources renders one Microsoft.Authorization/roleAssignments
// template resource per non-draining key, named with that key's
// ReservedAzureResourceID. Draining keys (DeconfigureTimestamp set) are excluded so
// the stack desires controller deletes them from Azure. Keys are sorted so the
// generated template (and therefore its spec hash) is stable across syncs.
func roleAssignmentTemplateResources(assignments map[coreapi.RoleAssignmentKey]*coreapi.MockFPARoleAssignmentStatus) ([]map[string]any, error) {
	keys := make([]coreapi.RoleAssignmentKey, 0, len(assignments))
	for key := range assignments {
		if assignments[key] == nil || assignments[key].DeconfigureTimestamp != nil {
			continue
		}
		keys = append(keys, key)
	}
	slices.SortFunc(keys, compareRoleAssignmentKeyByPrincipalAndResourceID)

	resources := make([]map[string]any, 0, len(keys))
	for _, key := range keys {
		status := assignments[key]
		if status.ReservedAzureResourceID == nil {
			return nil, utils.TrackError(fmt.Errorf("mock FPA role assignment %+v has no reserved AzureResourceID", key))
		}
		// Render the ARM properties from the map key. Azure treats principalId and
		// roleDefinitionId case-insensitively, so lowercased values are equivalent to the
		// original casing; the original casing is only required for the role assignment NAME,
		// which is already reserved in ReservedAzureResourceID. The key is expected to be
		// lowercase already (built via coreapihelpers.NewRoleAssignmentKey). ToLower is a
		// defensive guarantee in case a non-canonical key ever reaches here.
		resources = append(resources, map[string]any{
			"type":       "Microsoft.Authorization/roleAssignments",
			"apiVersion": roleAssignmentAPIVersion,
			"name":       status.ReservedAzureResourceID.Name,
			"properties": map[string]any{
				"principalId":      strings.ToLower(string(key.PrincipalID)),
				"roleDefinitionId": strings.ToLower(string(key.RoleDefinitionResourceID)),
				"principalType":    armauthorization.PrincipalTypeServicePrincipal,
			},
		})
	}
	return resources, nil
}

// compareRoleAssignmentKeyByPrincipalAndResourceID compares two role assignment keys by principal ID and then role definition resource ID.
// It returns a negative value if a < b, 0 if a == b, and a positive value if a > b.
// It can be used with slices.SortFunc to sort a slice of role assignment keys by principal ID and then role definition resource ID.
func compareRoleAssignmentKeyByPrincipalAndResourceID(a, b coreapi.RoleAssignmentKey) int {
	c := cmp.Compare(a.PrincipalID, b.PrincipalID)
	if c != 0 {
		return c
	}

	return cmp.Compare(a.RoleDefinitionResourceID, b.RoleDefinitionResourceID)
}

// publishDeploymentStackDesire creates the mock FPA role assignments DeploymentStackDesire if it does
// not exist yet, or replaces it only when desiredSpec actually differs from what
// is already published.
func (s *mockFPARoleAssignmentsSyncer) publishDeploymentStackDesire(ctx context.Context, key controllerutils.HCPClusterKey, desiredSpec azureresourcesapi.DeploymentStackDesireSpec) error {
	logger := utils.LoggerFromContext(ctx)

	resourceID, err := azureresourcesapihelpers.ToClusterScopedDeploymentStackDesireResourceID(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, azureresourcesapi.MockFPARoleAssignmentsDeploymentStackDesireName)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to build mock FPA role assignments DeploymentStackDesire resource ID: %w", err))
	}
	existing, err := s.deploymentStackDesireLister.GetForCluster(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, azureresourcesapi.MockFPARoleAssignmentsDeploymentStackDesireName)
	if cosmosstorageutils.IsNotFoundError(err) {
		newDesire := &azureresourcesapi.DeploymentStackDesire{
			CosmosMetadata: coreapi.CosmosMetadata{
				ResourceID:   resourceID,
				PartitionKey: key.SubscriptionID,
			},
			Spec: desiredSpec,
		}
		logger.Info("creating mock FPA role assignments DeploymentStackDesire")
		clusterScopedStackDesiresCRUD, err := s.azureResourcesDBClient.DeploymentStackDesiresForCluster(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
		if err != nil {
			return utils.TrackError(fmt.Errorf("failed to get cluster scoped stack desires CRUD: %w", err))
		}
		_, err = clusterScopedStackDesiresCRUD.Create(ctx, newDesire, nil)
		if cosmosstorageutils.IsConflictError(err) {
			logger.Info("mock FPA role assignments DeploymentStackDesire already exists", "deploymentStackDesireResourceID", resourceID)
			return nil
		}
		if err != nil {
			return utils.TrackError(fmt.Errorf("failed to create mock FPA role assignments DeploymentStackDesire: %w", err))
		}
		logger.Info("created mock FPA role assignments DeploymentStackDesire", "deploymentStackDesireResourceID", resourceID)
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get mock FPA role assignments DeploymentStackDesire: %w", err))
	}

	// Spec.AdminOverrides is owned by the Admin API, not by this controller: carry the
	// stored value forward unchanged. Without this, an admin override would make the hashes
	// differ and the replace below would erase it. Because the stored overrides are part of
	// both hashes, an unchanged intent still compares equal and is not rewritten.
	existing.Spec.AdminOverrides.DeepCopyInto(&desiredSpec.AdminOverrides)

	existingHash, err := azureresourcesapihelpers.DeploymentStackDesireSpecHash(existing.Spec)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to hash existing mock FPA role assignments DeploymentStackDesire spec: %w", err))
	}
	desiredHash, err := azureresourcesapihelpers.DeploymentStackDesireSpecHash(desiredSpec)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to hash desired mock FPA role assignments DeploymentStackDesire spec: %w", err))
	}
	if existingHash == desiredHash {
		return nil
	}

	logger.Info("updating mock FPA role assignments DeploymentStackDesire", "deploymentStackDesireResourceID", existing.ResourceID, "existingHash", existingHash, "desiredHash", desiredHash)
	replacement := existing.DeepCopy()
	replacement.Spec = desiredSpec
	clusterScopedStackDesiresCRUD, err := s.azureResourcesDBClient.DeploymentStackDesiresForCluster(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get cluster scoped stack desires CRUD: %w", err))
	}
	_, err = clusterScopedStackDesiresCRUD.Replace(ctx, replacement, nil)
	if cosmosstorageutils.IsPreconditionFailedError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to replace mock FPA role assignments DeploymentStackDesire: %w", err))
	}
	return nil
}

func (s *mockFPARoleAssignmentsSyncer) deleteDeploymentStackDesireDatabaseEntry(ctx context.Context, key controllerutils.HCPClusterKey) error {
	logger := utils.LoggerFromContext(ctx)

	_, err := s.deploymentStackDesireLister.GetForCluster(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, azureresourcesapi.MockFPARoleAssignmentsDeploymentStackDesireName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get mock FPA role assignments DeploymentStackDesire: %w", err))
	}

	resourceID, err := azureresourcesapihelpers.ToClusterScopedDeploymentStackDesireResourceID(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, azureresourcesapi.MockFPARoleAssignmentsDeploymentStackDesireName)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to build mock FPA role assignments DeploymentStackDesire resource ID: %w", err))
	}
	clusterScopedStackDesiresCRUD, err := s.azureResourcesDBClient.DeploymentStackDesiresForCluster(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get cluster scoped stack desires CRUD: %w", err))
	}

	logger.Info("deleting mock FPA role assignments DeploymentStackDesire", "deploymentStackDesireResourceID", resourceID.String())
	err = clusterScopedStackDesiresCRUD.Delete(ctx, azureresourcesapi.MockFPARoleAssignmentsDeploymentStackDesireName)
	if cosmosstorageutils.IsNotFoundError(err) {
		logger.Info("mock FPA role assignments DeploymentStackDesire already deleted", "deploymentStackDesireResourceID", resourceID.String())
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to delete mock FPA role assignments DeploymentStackDesire: %w", err))
	}
	logger.Info("deleted mock FPA role assignments DeploymentStackDesire", "deploymentStackDesireResourceID", resourceID.String())
	return nil
}
