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
	"time"

	utilsclock "k8s.io/utils/clock"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	// revokedGCRetention is how long a credential request doc stays in Cosmos
	// after creation before it is garbage-collected.
	revokedGCRetention = 48 * time.Hour
)

type revokedGC struct {
	clock                   utilsclock.PassiveClock
	resourcesDBClient       corecosmosstorage.ResourcesDBClient
	credentialRequestLister corelisters.SystemAdminCredentialRequestLister
}

var _ controllerutils.SystemAdminCredentialRequestSyncer = (*revokedGC)(nil)

const SystemAdminCredentialRevokedGCControllerName = "SystemAdminCredentialRevokedGC"

// NewRevokedGCController returns a CredentialRequestWatchingController that
// deletes every SystemAdminCredentialRequest document 48 hours after it was
// created, regardless of the request's status.
func NewRevokedGCController(
	clock utilsclock.PassiveClock,
	resourcesDBClient corecosmosstorage.ResourcesDBClient,
	backendInformers coreinformers.BackendInformers,
) controllerutils.Controller {
	_, credentialRequestLister := backendInformers.SystemAdminCredentialRequests()

	syncer := &revokedGC{
		clock:                   clock,
		resourcesDBClient:       resourcesDBClient,
		credentialRequestLister: credentialRequestLister,
	}

	controller := controllerutils.NewSystemAdminCredentialRequestWatchingController(
		SystemAdminCredentialRevokedGCControllerName,
		resourcesDBClient,
		backendInformers,
		nil,
		1*time.Hour,
		syncer,
	)
	controller.AddInterestingResource(coreapi.SystemAdminCredentialRequestResourceType, "*")

	return controller
}

func (c *revokedGC) SyncOnce(ctx context.Context, key controllerutils.SystemAdminCredentialRequestKey) error {
	logger := utils.LoggerFromContext(ctx)

	// Use cached data for the age gate — CreationTimestamp is immutable, and
	// Delete already tolerates NotFound.
	cred, err := c.credentialRequestLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, key.CredentialName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get cached SystemAdminCredentialRequest: %w", err))
	}

	// Delete every credential request once it is older than the retention window,
	// regardless of its status. A missing creation timestamp means we cannot
	// determine the age yet, so leave the document alone.
	if cred.Spec.CreationTimestamp.IsZero() {
		return nil
	}
	age := c.clock.Now().Sub(cred.Spec.CreationTimestamp.Time)
	if age < revokedGCRetention {
		return nil
	}

	credCRUD := c.resourcesDBClient.HCPClusters(key.SubscriptionID, key.ResourceGroupName).SystemAdminCredentialRequests(key.HCPClusterName)
	if err := credCRUD.Delete(ctx, key.CredentialName); err != nil && !cosmosstorageutils.IsNotFoundError(err) {
		return utils.TrackError(fmt.Errorf("failed to delete credential %s: %w", key.CredentialName, err))
	}
	logger.Info("garbage-collected credential request", "credential", key.CredentialName, "age", age.String())

	return nil
}
