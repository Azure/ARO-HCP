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

package namespace

import (
	"context"
	"fmt"
	"strings"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/kubeappliercosmosstorage"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/clusterresources"
	"github.com/Azure/ARO-HCP/backend/pkg/kubeapplierhelpers"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/listers/kubeapplierlisters"
	"github.com/Azure/ARO-HCP/internal/utils"
)

func findClusterScopedApplyDesire(
	desires []*kubeapplierapi.ApplyDesire,
	desireName string,
) *kubeapplierapi.ApplyDesire {
	for _, desire := range desires {
		if strings.EqualFold(desire.ResourceID.Name, desireName) {
			return desire
		}
	}
	return nil
}

// hostedClusterApplyDesireRemoved reports whether namespace deletion may start.
// A cache hit means the HostedCluster ApplyDesire is still present, so the gate waits
// and does not read Cosmos. A cache miss is not stored: the live Get decides.
// NotFound opens the gate. A returned document keeps it closed. It does not delete that desire.
func hostedClusterApplyDesireRemoved(
	ctx context.Context,
	applyDesireLister kubeapplierlisters.ApplyDesireLister,
	kubeApplierDBClient kubeappliercosmosstorage.KubeApplierDBClient,
	key controllerutils.HCPClusterKey,
) (bool, error) {
	desires, err := applyDesireLister.ListForCluster(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if err != nil {
		return false, utils.TrackError(fmt.Errorf("list ApplyDesires for HostedCluster deletion gate: %w", err))
	}
	if findClusterScopedApplyDesire(desires, clusterresources.DesireNameHostedCluster) != nil {
		return false, nil
	}

	crud, err := kubeApplierDBClient.ApplyDesiresForCluster(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	if err != nil {
		return false, utils.TrackError(fmt.Errorf("get CRUD for HostedCluster ApplyDesire: %w", err))
	}
	_, err = crud.Get(ctx, clusterresources.DesireNameHostedCluster)
	if cosmosstorageutils.IsNotFoundError(err) {
		return true, nil
	}
	if err != nil {
		return false, utils.TrackError(fmt.Errorf("get HostedCluster ApplyDesire for deletion gate: %w", err))
	}
	return false, nil
}

// ensureClusterScopedApplyDesireRemoved removes only the ApplyDesire it is passed,
// and that desire's paired ReadDesire, using EnsureApplyDesireRemoved.
func ensureClusterScopedApplyDesireRemoved(
	ctx context.Context,
	kubeApplierDBClient kubeappliercosmosstorage.KubeApplierDBClient,
	stepName string,
	desire *kubeapplierapi.ApplyDesire,
) (done bool, err error) {
	logger := utils.LoggerFromContext(ctx)
	desireName := desire.ResourceID.Name

	// Resolve scope and open a CRUD handle for the desire document.
	scope, err := kubeappliercosmosstorage.ParseDesireScope(desire.ResourceID.Parent)
	if err != nil {
		return false, utils.TrackError(fmt.Errorf("parse scope for ApplyDesire %s: %w", desireName, err))
	}
	crud, err := kubeApplierDBClient.ApplyDesiresFor(scope)
	if err != nil {
		return false, utils.TrackError(fmt.Errorf("get CRUD for ApplyDesire %s: %w", desireName, err))
	}

	// Flip to Delete, wait for kube-applier, purge apply document.
	removed, err := kubeapplierhelpers.EnsureApplyDesireRemoved(ctx, desireName, crud)
	if err != nil {
		return false, err
	}
	// Delete still in progress; reconcile again later.
	if !removed {
		logger.Info("ApplyDesire teardown in progress", "step", stepName, "waitingFor", desireName)
		return false, nil
	}
	logger.Info("deleted ApplyDesire", "step", stepName, "desireName", desireName)

	// Drop the paired read desire document (same name, same scope).
	readCRUD, readErr := kubeApplierDBClient.ReadDesiresFor(scope)
	if readErr != nil {
		return false, readErr
	}
	if delErr := readCRUD.Delete(ctx, desireName); delErr != nil && !cosmosstorageutils.IsNotFoundError(delErr) {
		return false, utils.TrackError(fmt.Errorf("delete ReadDesire %s: %w", desireName, delErr))
	}
	logger.Info("deleted ReadDesire", "step", stepName, "desireName", desireName)

	// Apply and read documents cleared for this desire.
	return true, nil
}
