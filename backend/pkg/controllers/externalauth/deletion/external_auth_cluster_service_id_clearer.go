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
	"time"

	"github.com/go-logr/logr"

	utilsclock "k8s.io/utils/clock"

	arohcpv1alpha1 "github.com/openshift-online/ocm-sdk-go/arohcp/v1alpha1"
	ocmerrors "github.com/openshift-online/ocm-sdk-go/errors"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	operationbase "github.com/Azure/ARO-HCP/backend/pkg/utils/operationutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/ocm"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// readyExternalAuthDeletionGracePeriod is how long a Ready Cluster Service
// ExternalAuth may remain after delete dispatch before that Ready is treated
// as stuck (ARO-28935). Dispatch will not re-issue DELETE while
// ClusterServiceDeletionTimestamp is set, so past this grace we clear that
// stamp (so dispatch resends) and keep ClusterServiceID until CS returns 404.
const readyExternalAuthDeletionGracePeriod = 2 * time.Minute

// externalAuthClusterServiceIDClearer clears ClusterServiceID only on CS 404.
// On Ready past grace (accepted / pre-field DELETE), it clears
// ClusterServiceDeletionTimestamp so ExternalAuthClusterServiceDeleteDispatch
// resends DELETE—until DeleteOperationCompletionDeadline, after which
// redispatches stop and the operation controller fails the ARM delete.
// Explicitly rejected DELETE (parent uninstall 400) waits for 404 only.
type externalAuthClusterServiceIDClearer struct {
	clock                utilsclock.PassiveClock
	externalAuthLister   corelisters.ExternalAuthLister
	resourcesDBClient    corecosmosstorage.ResourcesDBClient
	clusterServiceClient ocm.ClusterServiceClientSpec
}

var _ controllerutils.ExternalAuthSyncer = (*externalAuthClusterServiceIDClearer)(nil)

const ExternalAuthDeletionClusterServiceIDClearerControllerName = "ExternalAuthDeletionClusterServiceIDClearer"

func NewExternalAuthClusterServiceIDClearerController(
	clock utilsclock.PassiveClock,
	resourcesDBClient corecosmosstorage.ResourcesDBClient,
	clusterServiceClient ocm.ClusterServiceClientSpec,
	informers coreinformers.BackendInformers,
) controllerutils.Controller {
	_, externalAuthLister := informers.ExternalAuths()
	syncer := &externalAuthClusterServiceIDClearer{
		clock:                clock,
		externalAuthLister:   externalAuthLister,
		resourcesDBClient:    resourcesDBClient,
		clusterServiceClient: clusterServiceClient,
	}

	controller := controllerutils.NewExternalAuthWatchingController(
		ExternalAuthDeletionClusterServiceIDClearerControllerName,
		resourcesDBClient,
		informers,
		time.Minute,
		syncer,
	)
	controller.AddInterestingResource(coreapi.ExternalAuthResourceType, "*")

	return controller
}

func (c *externalAuthClusterServiceIDClearer) NeedsWork(externalAuth *coreapi.ExternalAuth) bool {
	return externalAuth.ServiceProviderProperties.DeletionTimestamp != nil &&
		externalAuth.ServiceProviderProperties.ClusterServiceDeletionTimestamp != nil &&
		externalAuth.ServiceProviderProperties.ClusterServiceID != nil && len(externalAuth.ServiceProviderProperties.ClusterServiceID.String()) > 0
}

func (c *externalAuthClusterServiceIDClearer) SyncOnce(ctx context.Context, key controllerutils.HCPExternalAuthKey) error {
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

	csID := externalAuth.ServiceProviderProperties.ClusterServiceID
	csCtx, cancel := context.WithTimeout(ctx, controllerutils.CSReadTimeout)
	defer cancel()

	csExternalAuth, err := c.clusterServiceClient.GetExternalAuth(csCtx, *csID)
	if err != nil {
		var ocmError *ocmerrors.Error
		if !errors.As(err, &ocmError) || ocmError.Status() != http.StatusNotFound {
			return utils.TrackError(fmt.Errorf("failed to get cluster-service ExternalAuth: %w", err))
		}
		logger.Info("cluster-service ExternalAuth gone. Clearing ClusterServiceID", "clusterServiceID", csID.String())
		return c.replaceExternalAuth(ctx, externalAuthCRUD, externalAuth, func(ea *coreapi.ExternalAuth) {
			ea.ServiceProviderProperties.ClusterServiceID = nil
		}, "failed to clear ClusterServiceID")
	}

	if !clusterServiceExternalAuthIsReady(csExternalAuth) {
		// Still present in a non-Ready state (typically uninstalling).
		return nil
	}
	return c.handleReadyExternalAuth(ctx, logger, externalAuthCRUD, externalAuth, csID.String())
}

func (c *externalAuthClusterServiceIDClearer) handleReadyExternalAuth(
	ctx context.Context,
	logger logr.Logger,
	externalAuthCRUD corecosmosstorage.ExternalAuthsCRUD,
	externalAuth *coreapi.ExternalAuth,
	csID string,
) error {
	if clusterServiceExternalAuthDeleteExplicitlyRejected(externalAuth) {
		logger.Info("cluster-service ExternalAuth still Ready, DELETE was not accepted. Waiting for 404",
			"clusterServiceID", csID)
		return nil
	}
	if !c.readyExternalAuthDeletionGraceElapsed(externalAuth) {
		logger.Info("cluster-service ExternalAuth still Ready after delete dispatch. Waiting for async deletion to leave Ready",
			"clusterServiceID", csID,
			"clusterServiceDeletionTimestamp", externalAuth.ServiceProviderProperties.ClusterServiceDeletionTimestamp.Time)
		return nil
	}
	if c.deleteOperationDeadlineElapsed(externalAuth) {
		logger.Info("cluster-service ExternalAuth still Ready after delete deadline. Stopping DELETE redispatches",
			"clusterServiceID", csID)
		return nil
	}
	logger.Info("cluster-service ExternalAuth still Ready after delete grace. Clearing ClusterServiceDeletionTimestamp for DELETE redispatch",
		"clusterServiceID", csID)
	return c.replaceExternalAuth(ctx, externalAuthCRUD, externalAuth, func(ea *coreapi.ExternalAuth) {
		ea.ServiceProviderProperties.ClusterServiceDeletionTimestamp = nil
		ea.ServiceProviderProperties.ClusterServiceExternalAuthDeleteAccepted = nil
	}, "failed to clear ClusterServiceDeletionTimestamp")
}

func (c *externalAuthClusterServiceIDClearer) replaceExternalAuth(
	ctx context.Context,
	externalAuthCRUD corecosmosstorage.ExternalAuthsCRUD,
	externalAuth *coreapi.ExternalAuth,
	mutate func(*coreapi.ExternalAuth),
	errMsg string,
) error {
	replacement := externalAuth.DeepCopy()
	mutate(replacement)
	_, err := externalAuthCRUD.Replace(ctx, replacement, nil)
	if cosmosstorageutils.IsPreconditionFailedError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("%s: %w", errMsg, err))
	}
	return nil
}

func clusterServiceExternalAuthIsReady(csExternalAuth *arohcpv1alpha1.ExternalAuth) bool {
	return csExternalAuth != nil &&
		csExternalAuth.Status().State().Value() == string(operationbase.ExternalAuthStateReady)
}

func (c *externalAuthClusterServiceIDClearer) readyExternalAuthDeletionGraceElapsed(externalAuth *coreapi.ExternalAuth) bool {
	dispatchedAt := externalAuth.ServiceProviderProperties.ClusterServiceDeletionTimestamp
	return dispatchedAt != nil && c.clock.Since(dispatchedAt.Time) >= readyExternalAuthDeletionGracePeriod
}

func (c *externalAuthClusterServiceIDClearer) deleteOperationDeadlineElapsed(externalAuth *coreapi.ExternalAuth) bool {
	deadline := externalAuth.ServiceProviderProperties.DeleteOperationCompletionDeadline
	return deadline != nil && !c.clock.Now().Before(deadline.Time)
}

// clusterServiceExternalAuthDeleteExplicitlyRejected is true only for explicit
// false (parent-uninstall 400). nil is pre-field / cleared-for-redispatch and
// uses the Ready-past-grace redispatch path.
func clusterServiceExternalAuthDeleteExplicitlyRejected(externalAuth *coreapi.ExternalAuth) bool {
	accepted := externalAuth.ServiceProviderProperties.ClusterServiceExternalAuthDeleteAccepted
	return accepted != nil && !*accepted
}
