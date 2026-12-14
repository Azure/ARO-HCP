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

package controllerutils

import (
	"context"
	"fmt"
	"time"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/billingcosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// MarkBillingDocumentDeleted records the supplied hosting billing cutoff on active
// billing documents for the cluster, preserving any existing cutoff.
func MarkBillingDocumentDeleted(ctx context.Context, billingDBClient billingcosmosstorage.BillingDBClient, resourceID *azcorearm.ResourceID, deletionTime time.Time) error {
	logger := utils.LoggerFromContext(ctx)

	var patchOperations billingcosmosstorage.BillingDocumentPatchOperations
	patchOperations.SetDeletionTime(deletionTime)
	err := billingDBClient.BillingDocs(resourceID.SubscriptionID).PatchByClusterID(ctx, resourceID, patchOperations)
	if err == nil {
		logger.Info("Updated billing for cluster deletion")
	} else if cosmosstorageutils.IsNotFoundError(err) {
		// Log the error but proceed with normal processing.
		logger.Info("No billing document found")
		err = nil
	}

	return err
}

func DeleteRecursively(ctx context.Context, resourcesDBClient corecosmosstorage.ResourcesDBClient, rootResourceID *azcorearm.ResourceID) error {
	// now delete everything related to this item.  Operations will be cleaned up when ttl expires.
	// this does not do any advanced cleanup of content.  As we migrate more to cosmos, this will become more and more
	// stale.  Feel free to refactor if we can do a better job of cleanup at some point.
	untypedClient, err := resourcesDBClient.UntypedCRUD(*rootResourceID)
	if err != nil {
		return utils.TrackError(err)
	}
	nestedContentIterator, err := untypedClient.ListRecursive(ctx, nil)
	if err != nil {
		return utils.TrackError(err)
	}
	for _, nestedContent := range nestedContentIterator.Items(ctx) {
		if err := untypedClient.Delete(ctx, nestedContent.ResourceID); err != nil {
			return utils.TrackError(fmt.Errorf("failed to delete resourceID %q: %w", nestedContent.ResourceID, err))
		}
	}
	if err := untypedClient.Delete(ctx, rootResourceID); err != nil {
		return utils.TrackError(err)
	}

	return nil
}
