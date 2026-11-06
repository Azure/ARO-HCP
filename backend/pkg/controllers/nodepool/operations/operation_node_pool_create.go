// Copyright 2025 Microsoft Corporation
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

package operations

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"k8s.io/client-go/tools/cache"
	utilsclock "k8s.io/utils/clock"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	operationbase "github.com/Azure/ARO-HCP/backend/pkg/utils/operationutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/database/listers/kubeapplierlisters"
	"github.com/Azure/ARO-HCP/internal/ocm"
	"github.com/Azure/ARO-HCP/internal/utils"
)

type operationNodePoolCreate struct {
	statusCalculators             operationbase.OperationStatusCalculators[struct{}]
	clock                         utilsclock.PassiveClock
	resourcesDBClient             corecosmosstorage.ResourcesDBClient
	activeOperationsLister        corelisters.ActiveOperationLister
	nodePoolLister                corelisters.NodePoolLister
	subscriptionLister            corelisters.SubscriptionLister
	serviceProviderNodePoolLister corelisters.ServiceProviderNodePoolLister
	readDesireLister              kubeapplierlisters.ReadDesireLister
	clusterServiceClient          ocm.ClusterServiceClientSpec
	notificationClient            *http.Client
}

const OperationNodePoolCreateControllerName = "OperationNodePoolCreate"

// NewOperationNodePoolCreateController returns a new Controller instance that
// follows an asynchronous node pool creation operation to completion and updates
// the corresponding operation document in Cosmos DB.
//
// Operation documents relevant to this controller will have the following values:
//
//	ResourceType: Microsoft.RedHatOpenShift/hcpOpenShiftClusters/nodePools
//	     Request: Create
//	      Status: any non-terminal value
//
// Note that "to completion" does not imply success. An operation is considered
// complete when its status field reaches what Azure defines as a terminal value;
// any of "Succeeded", "Failed", or "Canceled". Once the operation status reaches
// a terminal value, there will be no further updates to the operation document.
func NewOperationNodePoolCreateController(
	clock utilsclock.PassiveClock,
	resourcesDBClient corecosmosstorage.ResourcesDBClient,
	clusterServiceClient ocm.ClusterServiceClientSpec,
	readDesireLister kubeapplierlisters.ReadDesireLister,
	notificationClient *http.Client,
	activeOperationInformer cache.SharedIndexInformer,
	backendInformers coreinformers.BackendInformers,
) controllerutils.Controller {
	_, nodePoolLister := backendInformers.NodePools()
	_, subscriptionLister := backendInformers.Subscriptions()
	_, serviceProviderNodePoolLister := backendInformers.ServiceProviderNodePools()
	_, activeOperationsLister := backendInformers.ActiveOperations()

	syncer := &operationNodePoolCreate{
		clock:                         clock,
		resourcesDBClient:             resourcesDBClient,
		nodePoolLister:                nodePoolLister,
		subscriptionLister:            subscriptionLister,
		serviceProviderNodePoolLister: serviceProviderNodePoolLister,
		readDesireLister:              readDesireLister,
		activeOperationsLister:        activeOperationsLister,
		clusterServiceClient:          clusterServiceClient,
		notificationClient:            notificationClient,
	}

	// The registry is fixed in code; invalid source registrations are startup errors.
	syncer.statusCalculators = metadataapi.Must(syncer.newStatusCalculators())

	controller := controllerutils.NewGenericOperationController(
		OperationNodePoolCreateControllerName,
		syncer,
		10*time.Second,
		activeOperationInformer,
		resourcesDBClient,
	)

	return controller
}

// newStatusCalculators builds the fixed registry of create-operation status
// sources from the syncer's dependencies. Production and tests share this single
// construction so the two cannot drift: a source added here is exercised by both
// the controller and every test that builds a registry.
func (c *operationNodePoolCreate) newStatusCalculators() (operationbase.OperationStatusCalculators[struct{}], error) {
	return operationbase.NewOperationStatusCalculators[struct{}](
		&nodePoolCreateClusterServiceCheck{nodePoolLister: c.nodePoolLister, clusterServiceClient: c.clusterServiceClient},
		&nodePoolCreateHypershiftCheck{nodePoolLister: c.nodePoolLister, readDesireLister: c.readDesireLister},
		&nodePoolCreateValidationCheck{clock: c.clock, nodePoolLister: c.nodePoolLister, subscriptionLister: c.subscriptionLister, serviceProviderNodePoolLister: c.serviceProviderNodePoolLister},
		&nodePoolCreateDesiredVersionResolutionCheck{
			nodePoolLister:                c.nodePoolLister,
			serviceProviderNodePoolLister: c.serviceProviderNodePoolLister,
			resourcesDBClient:             c.resourcesDBClient,
		},
	)
}

func (c *operationNodePoolCreate) ShouldProcess(ctx context.Context, operation *coreapi.Operation) bool {
	if operation.Status.IsTerminal() {
		return false
	}
	if operation.Request != cosmosstorageutils.OperationRequestCreate {
		return false
	}
	if operation.ExternalID == nil || !strings.EqualFold(operation.ExternalID.ResourceType.String(), coreapi.NodePoolResourceType.String()) {
		return false
	}

	return true
}

func (c *operationNodePoolCreate) SynchronizeOperation(ctx context.Context, key controllerutils.OperationKey) error {
	logger := utils.LoggerFromContext(ctx)
	logger.Info("checking operation")

	operation, err := c.activeOperationsLister.Get(ctx, key.SubscriptionID, key.OperationName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil // no work to do
	}
	if err != nil {
		return fmt.Errorf("failed to get active operation: %w", err)
	}

	if !c.ShouldProcess(ctx, operation) {
		return nil // no work to do
	}

	nodePool, err := c.nodePoolLister.Get(ctx, operation.ExternalID.SubscriptionID, operation.ExternalID.ResourceGroupName, operation.ExternalID.Parent.Name, operation.ExternalID.Name)
	if cosmosstorageutils.IsNotFoundError(err) {
		logger.Info("node pool not found in cache, waiting")
		return nil // no work to do
	}
	if err != nil {
		return fmt.Errorf("failed to get node pool: %w", err)
	}

	if operation.ResourceID.Name != nodePool.ServiceProviderProperties.ActiveOperationID {
		logger.Info("node pool active operation id mismatch, returning early", "synchronizedActiveOperationID", operation.ResourceID.Name, "nodePoolActiveOperationID", nodePool.ServiceProviderProperties.ActiveOperationID)
		return nil
	}

	if !c.shouldReconcileOperationAndResourceStatus(nodePool) {
		return nil
	}

	operationalState, observationErr := c.statusCalculators.CalculateOperationStatus(ctx, operation, struct{}{})
	operationalState, err = operationbase.ApplyOperationDeadline(operationalState, observationErr, nodePool.ServiceProviderProperties.CreateOperationCompletionDeadline, c.clock.Now(), "node pool creation did not complete before the deadline")
	if err != nil {
		return utils.TrackError(err)
	}

	var persistErr *coreapi.CloudErrorBody
	if operationalState.ProvisioningState == coreapi.ProvisioningStateFailed {
		persistErr = &coreapi.CloudErrorBody{
			Code:    operationalState.CloudErrorCode,
			Message: operationalState.Message,
		}
	}

	logger.Info("updating status")
	err = operationbase.UpdateOperationStatus(ctx, c.clock, c.resourcesDBClient, operation, operationalState.ProvisioningState, persistErr, operationbase.PostAsyncNotificationFn(c.notificationClient))
	if cosmosstorageutils.IsPreconditionFailedError(err) {
		// if we have a conflict error, then we're guaranteed that our informer will eventually see an update and trigger us again.
		return nil
	}
	if err != nil {
		return utils.TrackError(err)
	}

	return nil
}

func (c *operationNodePoolCreate) shouldReconcileOperationAndResourceStatus(nodePool *coreapi.NodePool) bool {
	return nodePool.ServiceProviderProperties.DeletionTimestamp == nil
}
