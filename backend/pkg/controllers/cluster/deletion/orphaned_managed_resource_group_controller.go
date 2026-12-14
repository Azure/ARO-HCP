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
	"net/http"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"k8s.io/component-base/metrics/legacyregistry"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	azureclient "github.com/Azure/ARO-HCP/backend/pkg/azure/client"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/controllerconfig"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/utils"
)

var (
	orphanedMRGsFound = promauto.With(legacyregistry.Registerer()).NewCounterVec(
		prometheus.CounterOpts{
			Name: "aro_hcp_orphaned_managed_resource_groups_found_total",
			Help: "Total number of orphaned cluster managed resource groups found",
		},
		[]string{"location", "subscription_id", "managed_resource_group_name"},
	)

	orphanedMRGsPresent = promauto.With(legacyregistry.Registerer()).NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "aro_hcp_orphaned_managed_resource_groups_present",
			Help: "Whether an orphaned cluster managed resource group still exists in Azure",
		},
		[]string{"location", "subscription_id", "managed_resource_group_name"},
	)

	orphanedMRGsDeletionFailed = promauto.With(legacyregistry.Registerer()).NewCounterVec(
		prometheus.CounterOpts{
			Name: "aro_hcp_orphaned_managed_resource_groups_deletion_failed_total",
			Help: "Total number of orphaned cluster managed resource groups where deletion failed",
		},
		[]string{"location", "subscription_id", "managed_resource_group_name"},
	)
)

const orphanedMRGDeletionRecheckInterval = 15 * time.Minute

// AFECOwnershipMode determines how subscription ownership is checked based on AFEC flags.
type AFECOwnershipMode string

const (
	// AFECOwnershipTargetAFECs requires subscriptions to have a specific AFEC flag (INT/STAGING environment).
	AFECOwnershipTargetAFECs AFECOwnershipMode = "TargetAFECs"
	// AFECOwnershipExcludedAFECs requires subscriptions to NOT have any of the specified AFEC flags (PROD environment).
	AFECOwnershipExcludedAFECs AFECOwnershipMode = "ExcludedAFECs"
)

// AFECOwnershipConfig configures environment-based subscription ownership for orphaned MRG cleanup.
type AFECOwnershipConfig struct {
	Mode AFECOwnershipMode
	// TargetAFECs is the AFEC flag that identifies subscriptions owned by this environment.
	// Used when Mode is AFECOwnershipTargetAFECs.
	TargetAFECs string
	// ExcludedAFECs is a set of AFEC flags that identify subscriptions owned by OTHER environments.
	// Used when Mode is AFECOwnershipExcludedAFECs.
	ExcludedAFECs map[string]struct{}
}

// orphanedManagedResourceGroupController implements ManagedResourceGroupProcessor.
type orphanedManagedResourceGroupController struct {
	ownershipMarker       string
	location              string
	readOnly              bool
	resourcesDBClient     corecosmosstorage.ResourcesDBClient
	subscriptionLister    corelisters.SubscriptionLister
	clusterLister         corelisters.ClusterLister
	azureFPAClientBuilder azureclient.FirstPartyApplicationClientBuilder
	afecOwnership         AFECOwnershipConfig
}

// NewOrphanedManagedResourceGroupController creates a controller that processes managed resource groups
// and deletes them if they are orphaned.
//
// Environment-based cleanup is controlled by controllerconfig.OrphanedMRGCleanupConfig:
// - TargetSubscriptionAFECFlags identifies subscriptions owned by this environment.
// - ExcludedSubscriptionAFECFlags identifies subscriptions owned by other environments.
// - RunningMode is "delete" to delete orphaned MRGs or "dry-run" for read-only mode.
//
// PROD: Set ExcludedSubscriptionAFECFlags to skip INT/STAGING subscriptions.
// STAGING/INT: Set TargetSubscriptionAFECFlags to only clean subscriptions with that AFEC.
// DEV: Leave both ownership fields empty to disable the controller.
func NewOrphanedManagedResourceGroupController(
	location string,
	resourcesDBClient corecosmosstorage.ResourcesDBClient,
	subscriptionLister corelisters.SubscriptionLister,
	clusterLister corelisters.ClusterLister,
	azureFPAClientBuilder azureclient.FirstPartyApplicationClientBuilder,
	config *controllerconfig.OrphanedMRGCleanupConfig,
) *orphanedManagedResourceGroupController {
	afecOwnership := parseAFECOwnership(config.TargetSubscriptionAFECFlags, config.ExcludedSubscriptionAFECFlags)

	return &orphanedManagedResourceGroupController{
		ownershipMarker:       config.OwnershipMarker,
		location:              location,
		readOnly:              config.RunningMode != "delete",
		resourcesDBClient:     resourcesDBClient,
		subscriptionLister:    subscriptionLister,
		clusterLister:         clusterLister,
		azureFPAClientBuilder: azureFPAClientBuilder,
		afecOwnership:         afecOwnership,
	}
}

// parseAFECOwnership constructs AFECOwnershipConfig from the provided AFEC configuration.
// The caller must ensure that targetAFECs and excludedAFECs are not both set (mutually exclusive).
func parseAFECOwnership(targetAFECs string, excludedAFECs []string) AFECOwnershipConfig {
	excludedAFECSet := make(map[string]struct{}, len(excludedAFECs))
	for _, afec := range excludedAFECs {
		trimmed := strings.TrimSpace(afec)
		if len(trimmed) != 0 {
			excludedAFECSet[trimmed] = struct{}{}
		}
	}

	// Determine mode
	if len(targetAFECs) == 0 && len(excludedAFECSet) == 0 {
		// No ownership is configured; the ownership check rejects this zero-value config.
		return AFECOwnershipConfig{}
	}
	if len(targetAFECs) != 0 {
		return AFECOwnershipConfig{
			Mode:        AFECOwnershipTargetAFECs,
			TargetAFECs: targetAFECs,
		}
	}
	return AFECOwnershipConfig{
		Mode:          AFECOwnershipExcludedAFECs,
		ExcludedAFECs: excludedAFECSet,
	}
}

// isSubscriptionOwnedByThisEnvironment checks if a subscription should be processed by this environment's controller.
//
// Ownership rules:
// - Mode TargetAFECs: subscription MUST have the specified AFEC flag (INT/STAGING)
// - Mode ExcludedAFECs: subscription MUST NOT have any of the specified AFEC flags (PROD)
//
// Fail-closed: if no ownership AFECs are configured or the subscription's AFEC data is missing
// (nil Properties or RegisteredFeatures), the subscription is treated as not owned.
func (c *orphanedManagedResourceGroupController) isSubscriptionOwnedByThisEnvironment(subscription *coreapi.Subscription) bool {
	if subscription.Properties == nil || subscription.Properties.RegisteredFeatures == nil {
		return false
	}
	if len(c.afecOwnership.TargetAFECs) == 0 && len(c.afecOwnership.ExcludedAFECs) == 0 {
		return false
	}

	switch c.afecOwnership.Mode {
	case AFECOwnershipTargetAFECs:
		return subscription.HasRegisteredFeature(c.afecOwnership.TargetAFECs)
	case AFECOwnershipExcludedAFECs:
		for excludedAFEC := range c.afecOwnership.ExcludedAFECs {
			if subscription.HasRegisteredFeature(excludedAFEC) {
				return false // Belongs to another environment
			}
		}
		return true
	default:
		return false
	}
}

// needsWork determines if a managed resource group should be deleted.
// It returns true if the MRG is orphaned (cluster doesn't exist in Cosmos).
func (c *orphanedManagedResourceGroupController) needsWork(ctx context.Context, key controllerutils.ManagedResourceGroupKey) (bool, *coreapi.Subscription, error) {
	logger := utils.LoggerFromContext(ctx)

	// Load subscription from the informer cache.
	// If subscription doesn't exist yet, we skip processing to avoid
	// deleting MRGs before cluster data has been fully synced.
	subscription, err := c.subscriptionLister.Get(ctx, key.SubscriptionID)
	if cosmosstorageutils.IsNotFoundError(err) {
		logger.Info("Subscription not found, skipping MRG (race protection)")
		return false, nil, nil
	}
	if err != nil {
		return false, nil, utils.TrackError(fmt.Errorf("failed to get subscription: %w", err))
	}

	// Check if this subscription is owned by this environment based on AFEC flags
	if !c.isSubscriptionOwnedByThisEnvironment(subscription) {
		logger.V(1).Info("Subscription not owned by this environment, skipping MRG",
			"afecMode", c.afecOwnership.Mode,
			"targetAFECs", c.afecOwnership.TargetAFECs)
		return false, nil, nil
	}

	// Parse the managedBy resource ID to extract cluster details
	managedByID, err := azcorearm.ParseResourceID(key.ManagedBy)
	if err != nil {
		logger.Error(err, "Failed to parse managedBy resource ID")
		return false, nil, nil // Invalid managedBy, skip
	}
	if !strings.EqualFold(managedByID.SubscriptionID, key.SubscriptionID) {
		logger.Info("ManagedBy cluster is in another subscription, skipping MRG",
			"clusterSubscriptionID", managedByID.SubscriptionID)
		return false, nil, nil
	}

	// Check if cluster exists - first via the lister (cache), then via Cosmos.
	// If the lister has the cluster, we know it exists and avoid a Cosmos read.
	// If the lister cache is cold, we double-verify via Cosmos before declaring orphaned.
	_, err = c.clusterLister.Get(ctx, managedByID.SubscriptionID, managedByID.ResourceGroupName, managedByID.Name)
	if err == nil {
		// Cluster found in cache - MRG is not orphaned
		logger.V(1).Info("Cluster exists (lister) - MRG is not orphaned")
		return false, subscription, nil
	}

	// Cluster not in cache - verify via Cosmos
	_, err = c.resourcesDBClient.HCPClusters(
		managedByID.SubscriptionID,
		managedByID.ResourceGroupName,
	).Get(ctx, managedByID.Name)

	if cosmosstorageutils.IsNotFoundError(err) {
		// Cluster not found - this MRG is orphaned
		logger.Info("Cluster not found in Cosmos - MRG is orphaned",
			"clusterResourceID", key.ManagedBy)
		return true, subscription, nil
	}
	if err != nil {
		return false, nil, utils.TrackError(fmt.Errorf("failed to get cluster from database: %w", err))
	}

	// Cluster exists in Cosmos - MRG is not orphaned
	logger.V(1).Info("Cluster exists (Cosmos) - MRG is not orphaned")
	return false, subscription, nil
}

// SyncOnce implements ManagedResourceGroupSyncer.
// It checks if the MRG is orphaned and deletes it if necessary.
func (c *orphanedManagedResourceGroupController) SyncOnce(ctx context.Context, key controllerutils.ManagedResourceGroupKey) (time.Duration, error) {
	if c.ownershipMarker == "" {
		return 0, nil
	}
	logger := utils.LoggerFromContext(ctx)

	// Check if this MRG needs cleanup
	shouldCleanup, subscription, err := c.needsWork(ctx, key)
	if err != nil {
		return 0, err
	}
	if !shouldCleanup {
		return 0, nil
	}

	// Get resource group client
	if subscription.Properties == nil || subscription.Properties.TenantId == nil {
		return 0, utils.TrackError(fmt.Errorf("subscription %s has no tenantId", key.SubscriptionID))
	}
	tenantID := *subscription.Properties.TenantId
	rgClient, err := c.azureFPAClientBuilder.ResourceGroupsClient(tenantID, key.SubscriptionID)
	if err != nil {
		logger.Error(err, "Failed to create resource groups client")
		return 0, utils.TrackError(err)
	}

	return c.deleteOrphanedManagedResourceGroup(ctx, rgClient, key, tenantID, c.readOnly)
}

// OnStopped removes observations from a backend replica that is no longer the controller leader.
func (c *orphanedManagedResourceGroupController) OnStopped() {
	orphanedMRGsPresent.Reset()
}

// deleteOrphanedManagedResourceGroup attempts to delete an orphaned managed resource group.
func (c *orphanedManagedResourceGroupController) deleteOrphanedManagedResourceGroup(
	ctx context.Context,
	rgClient azureclient.ResourceGroupsClient,
	key controllerutils.ManagedResourceGroupKey,
	tenantID string,
	readOnly bool,
) (time.Duration, error) {
	logger := utils.LoggerFromContext(ctx)
	labels := []string{c.location, strings.ToLower(key.SubscriptionID), strings.ToLower(key.ResourceGroupName)}

	// Check current state
	rg, err := rgClient.Get(ctx, key.ResourceGroupName, nil)
	if err != nil {
		var respErr *azcore.ResponseError
		if errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound {
			logger.Info("Orphaned cluster managed resource group already deleted")
			// A scheduled recheck reaches this path after deletion and resolves the alert.
			orphanedMRGsPresent.WithLabelValues(labels...).Set(0)
			return 0, nil
		}
		logger.Error(err, "Failed to get resource group state")
		orphanedMRGsDeletionFailed.WithLabelValues(c.location, strings.ToLower(key.SubscriptionID), strings.ToLower(key.ResourceGroupName)).Inc()
		return 0, err
	}
	// Discovery and the Cosmos check used the queued owner. Revalidate the live RG
	// before deleting it: another cluster may have claimed it in the meantime.
	if rg.ManagedBy == nil || rg.Location == nil ||
		!strings.EqualFold(*rg.ManagedBy, key.ManagedBy) ||
		!strings.EqualFold(*rg.Location, c.location) {
		logger.Info("Managed resource group changed since discovery, skipping deletion",
			"currentManagedBy", rg.ManagedBy, "currentLocation", rg.Location)
		return orphanedMRGDeletionRecheckInterval, nil
	}
	if !controllerutils.ManagedResourceGroupOwnershipMatches(rg.Tags, c.ownershipMarker) {
		orphanedMRGsPresent.DeleteLabelValues(labels...)
		logger.Info("Managed resource group is not marked for this RP instance, skipping", "ownershipMarker", c.ownershipMarker)
		return 0, nil
	}
	orphanedMRGsPresent.WithLabelValues(labels...).Set(1)

	// Check if already being deleted
	if rg.Properties != nil && rg.Properties.ProvisioningState != nil {
		provisioningState := *rg.Properties.ProvisioningState
		if provisioningState == "Deleting" {
			logger.Info("Orphaned cluster managed resource group deletion already in progress",
				"provisioningState", provisioningState)
			return orphanedMRGDeletionRecheckInterval, nil
		}
		if provisioningState == "Failed" {
			c.logFailedMRGDeletion(ctx, tenantID, key, rg.ID)
		}
	}

	// Count only MRGs that still exist and are not already being deleted.
	// Scheduled state checks must not count a completed or in-progress deletion as a new detection.
	orphanedMRGsFound.WithLabelValues(labels...).Inc()

	if readOnly {
		logger.Info("Would delete orphaned cluster managed resource group (read-only mode, skipping actual deletion)")
		return orphanedMRGDeletionRecheckInterval, nil
	}

	logger.Info("Initiating deletion of orphaned cluster managed resource group")

	// Initiate deletion
	_, err = rgClient.BeginDelete(ctx, key.ResourceGroupName, nil)
	if err != nil {
		var respErr *azcore.ResponseError
		if errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound {
			logger.Info("Orphaned cluster managed resource group deleted before deletion could be initiated")
			orphanedMRGsPresent.WithLabelValues(labels...).Set(0)
			return 0, nil
		}

		logger.Error(err, "Failed to initiate deletion of orphaned cluster managed resource group")
		orphanedMRGsDeletionFailed.WithLabelValues(c.location, strings.ToLower(key.SubscriptionID), strings.ToLower(key.ResourceGroupName)).Inc()
		return 0, err
	}

	logger.Info("Successfully initiated deletion of orphaned cluster managed resource group; scheduling state check")
	return orphanedMRGDeletionRecheckInterval, nil
}
