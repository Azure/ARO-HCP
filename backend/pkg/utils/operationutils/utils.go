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

package operationutils

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-logr/logr"

	utilsclock "k8s.io/utils/clock"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"

	arohcpv1alpha1 "github.com/openshift-online/ocm-sdk-go/arohcp/v1alpha1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/validationutils"
	"github.com/Azure/ARO-HCP/internal/ocm"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	InflightChecksFailedProvisionErrorCode = "OCM4001"
)

type PostAsyncNotificationFunc func(ctx context.Context, operation *coreapi.Operation) error

// StatusWriter shares the backend's terminal write policy across operation controllers.
type StatusWriter struct {
	Notify                     PostAsyncNotificationFunc
	WriteFailureClassification bool
	PermissionEvidence         *validationutils.ControlPlanePermissionEvidence
}

// Copied from uhc-clusters-service, because the
// OCM SDK does not define this for some reason.
type NodePoolStateValue string

const (
	NodePoolStateValidating       NodePoolStateValue = "validating"
	NodePoolStatePending          NodePoolStateValue = "pending"
	NodePoolStateInstalling       NodePoolStateValue = "installing"
	NodePoolStateReady            NodePoolStateValue = "ready"
	NodePoolStateUpdating         NodePoolStateValue = "updating"
	NodePoolStateValidatingUpdate NodePoolStateValue = "validating_update"
	NodePoolStatePendingUpdate    NodePoolStateValue = "pending_update"
	NodePoolStateUninstalling     NodePoolStateValue = "uninstalling"
	NodePoolStateRecoverableError NodePoolStateValue = "recoverable_error"
	NodePoolStateError            NodePoolStateValue = "error"
)

// Copied from uhc-clusters-service, because the
// OCM SDK does not define this for some reason.
type ExternalAuthStateValue string

const (
	ExternalAuthStateReady        ExternalAuthStateValue = "ready"
	ExternalAuthStateUninstalling ExternalAuthStateValue = "uninstalling"
	ExternalAuthStateError        ExternalAuthStateValue = "error"
)

// UpdateOperationStatus updates Cosmos DB to reflect an updated resource status.
// If the operation has an associated resource, both documents are updated
// atomically using a transactional batch to prevent a window where the
// operation shows a terminal status but the resource still reflects the
// previous provisioning state.
//
// The resource update is skipped (but the operation is still updated) when:
//   - the operation has no ExternalID (no associated resource)
//   - the resource document was deleted (404 not found)
//   - a different operation now owns the resource (ActiveOperationID mismatch)
//   - the resource is already at the target non-terminal provisioning state
//
// In all of these cases the operation document is still persisted and ARM is
// notified, so the operation reaches its terminal state and does not get stuck.
func (w StatusWriter) UpdateOperationStatus(ctx context.Context, clock utilsclock.PassiveClock, resourcesDBClient corecosmosstorage.ResourcesDBClient, existingOperation *coreapi.Operation, newOperationStatus coreapi.ProvisioningState, newOperationError *coreapi.CloudErrorBody, cause FailureCause) error {
	if existingOperation == nil {
		return nil
	}

	if !NeedToPatchOperation(existingOperation, newOperationStatus, newOperationError) {
		return nil
	}

	updatedOperation := existingOperation.DeepCopy()
	updatedOperation.LastTransitionTime = clock.Now()
	updatedOperation.Status = newOperationStatus
	if newOperationError != nil {
		updatedOperation.Error = newOperationError
	}

	if err := w.persistOperationStatus(ctx, resourcesDBClient, existingOperation, updatedOperation, cause); err != nil {
		return err
	}
	notifyOperationOwner(ctx, resourcesDBClient, updatedOperation, w.Notify)
	return nil
}

func (w StatusWriter) persistOperationStatus(ctx context.Context, resourcesDBClient corecosmosstorage.ResourcesDBClient, existingOperation, updatedOperation *coreapi.Operation, cause FailureCause) error {
	logger := utils.LoggerFromContext(ctx)
	newOperationStatus := updatedOperation.Status

	// Create a transaction to atomically update operation and resource documents.
	// All documents in the transaction must share the same partition key. Both
	// operation and resource documents are partitioned by subscription ID. If the
	// partition key scheme changes the transaction creation here must be updated accordingly.
	transaction := resourcesDBClient.NewTransaction(updatedOperation.OperationID.SubscriptionID)

	// Reuse the cluster read to verify ownership before serializing the
	// operation. Keep the operation's ETag check ahead of the cluster's.
	var clusterCRUD corecosmosstorage.HCPClusterCRUD
	var updatedCluster *coreapi.Cluster
	if id := existingOperation.ExternalID; id != nil && strings.EqualFold(id.ResourceType.String(), coreapi.ClusterResourceType.String()) {
		clusterCRUD = resourcesDBClient.HCPClusters(id.SubscriptionID, id.ResourceGroupName)
		var err error
		updatedCluster, err = getClusterForUpdate(ctx, logger, clusterCRUD, existingOperation, newOperationStatus)
		if err != nil {
			return err
		}
	}
	// A notification retry must not reclassify a terminal or legacy record.
	if w.WriteFailureClassification && !existingOperation.Status.IsTerminal() && newOperationStatus == coreapi.ProvisioningStateFailed {
		if cause == FailureMissingRequiredPermissions && updatedCluster != nil && w.PermissionEvidence != nil {
			unlock, err := w.PermissionEvidence.LockForWrite(ctx, existingOperation)
			if err != nil {
				return utils.TrackError(err)
			}
			defer unlock()
			if cause, err = guardPermissionFailure(ctx, resourcesDBClient, transaction, existingOperation, w.PermissionEvidence); err != nil {
				return err
			}
		}
		updatedOperation.Failure = w.classifyFailure(existingOperation, updatedCluster, cause)
	}
	if _, err := resourcesDBClient.Operations(updatedOperation.OperationID.SubscriptionID).AddReplaceToTransaction(ctx, transaction, updatedOperation, nil); err != nil {
		return utils.TrackError(err)
	}

	// Conditionally add a resource document update to the transaction.
	// The resource update is skipped in several edge cases
	// but the operation document is always updated via the transaction below.
	logger.Info("Updating external ID", "externalID", existingOperation.ExternalID)
	switch {
	case existingOperation.ExternalID == nil:
		// No associated resource document to update.
		logger.Info("No external ID, skipping update")

	case clusterCRUD != nil:
		if updatedCluster != nil {
			logger.Info("Updating resource", "activeOperationID", updatedCluster.ServiceProviderProperties.ActiveOperationID, "newStatus", newOperationStatus)
			if _, err := clusterCRUD.AddReplaceToTransaction(ctx, transaction, updatedCluster, nil); err != nil {
				return utils.TrackError(err)
			}
		}

	case strings.EqualFold(existingOperation.ExternalID.ResourceType.String(), coreapi.NodePoolResourceType.String()):
		dbClient := resourcesDBClient.HCPClusters(existingOperation.ExternalID.SubscriptionID, existingOperation.ExternalID.ResourceGroupName).NodePools(existingOperation.ExternalID.Parent.Name)
		updated, err := getNodePoolForUpdate(ctx, logger, dbClient, existingOperation, newOperationStatus)
		if err != nil {
			return err
		}
		if updated != nil {
			logger.Info("Updating resource", "activeOperationID", updated.ServiceProviderProperties.ActiveOperationID, "newStatus", newOperationStatus)
			if _, err := dbClient.AddReplaceToTransaction(ctx, transaction, updated, nil); err != nil {
				return utils.TrackError(err)
			}
		}

	case strings.EqualFold(existingOperation.ExternalID.ResourceType.String(), coreapi.ExternalAuthResourceType.String()):
		dbClient := resourcesDBClient.HCPClusters(existingOperation.ExternalID.SubscriptionID, existingOperation.ExternalID.ResourceGroupName).ExternalAuth(existingOperation.ExternalID.Parent.Name)
		updated, err := getExternalAuthForUpdate(ctx, logger, dbClient, existingOperation, newOperationStatus)
		if err != nil {
			return err
		}
		if updated != nil {
			logger.Info("Updating resource", "activeOperationID", updated.ServiceProviderProperties.ActiveOperationID, "newStatus", newOperationStatus)
			if _, err := dbClient.AddReplaceToTransaction(ctx, transaction, updated, nil); err != nil {
				return utils.TrackError(err)
			}
		}

	default:
		return utils.TrackError(fmt.Errorf("unknown resource type: %s", existingOperation.ExternalID.ResourceType.String()))
	}

	// Execute the transaction atomically.
	logger.Info("Updating operation status", "oldStatus", existingOperation.Status, "newStatus", newOperationStatus, "operationError", updatedOperation.Error)
	if _, err := transaction.Execute(ctx, &azcosmos.TransactionalBatchOptions{}); err != nil {
		return utils.TrackError(err)
	}

	return nil
}

// guardPermissionFailure rechecks a permission failure against the stored
// ServiceProviderCluster, since the cached copy can miss a newer blocker.
// Replacing the document unchanged makes the batch fail if it is modified
// before the commit, and the operation is then reclassified on the next sync.
func guardPermissionFailure(ctx context.Context, resourcesDBClient corecosmosstorage.ResourcesDBClient, transaction cosmosstorageutils.DBTransaction, operation *coreapi.Operation, evidence *validationutils.ControlPlanePermissionEvidence) (FailureCause, error) {
	id := operation.ExternalID
	crud := resourcesDBClient.ServiceProviderClusters(id.SubscriptionID, id.ResourceGroupName, id.Name)
	current, err := crud.Get(ctx, coreapi.ServiceProviderClusterResourceName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return FailureUnknown, nil
	}
	if err != nil {
		return FailureUnknown, utils.TrackError(err)
	}
	if !PermissionFailureConfirmed(current, operation, evidence) {
		return FailureUnknown, nil
	}
	if _, err := crud.AddReplaceToTransaction(ctx, transaction, current, nil); err != nil {
		return FailureUnknown, utils.TrackError(err)
	}
	return FailureMissingRequiredPermissions, nil
}

// getClusterForUpdate returns a deep copy of the cluster with updated provisioning
// state, or nil if the resource update should be skipped.
func getClusterForUpdate(ctx context.Context, logger logr.Logger, dbClient corecosmosstorage.HCPClusterCRUD, existingOperation *coreapi.Operation, newOperationStatus coreapi.ProvisioningState) (*coreapi.Cluster, error) {
	curr, err := dbClient.Get(ctx, existingOperation.ExternalID.Name)
	var responseErr *azcore.ResponseError
	if errors.As(err, &responseErr) && responseErr.StatusCode == http.StatusNotFound {
		logger.Info("Resource not found, skipping resource update")
		return nil, nil
	}
	if err != nil {
		return nil, utils.TrackError(err)
	}
	if existingOperation.OperationID == nil {
		return nil, utils.TrackError(fmt.Errorf("missing operation ID"))
	}
	if curr.ServiceProviderProperties.ActiveOperationID != existingOperation.OperationID.Name {
		logger.Info("Resource has a different active operation, skipping resource update",
			"resourceActiveOperationID", curr.ServiceProviderProperties.ActiveOperationID,
			"thisOperationID", existingOperation.OperationID.Name)
		return nil, nil
	}
	if curr.ServiceProviderProperties.ProvisioningState == newOperationStatus && !newOperationStatus.IsTerminal() {
		logger.Info("No update needed", "activeOperationID", curr.ServiceProviderProperties.ActiveOperationID, "oldStatus", curr.ServiceProviderProperties.ProvisioningState, "newStatus", newOperationStatus)
		return nil, nil
	}

	updated := curr.DeepCopy()
	updated.ServiceProviderProperties.ProvisioningState = newOperationStatus
	if newOperationStatus.IsTerminal() {
		updated.ServiceProviderProperties.ActiveOperationID = ""
	}
	return updated, nil
}

// getNodePoolForUpdate returns a deep copy of the node pool with updated provisioning
// state, or nil if the resource update should be skipped.
func getNodePoolForUpdate(ctx context.Context, logger logr.Logger, dbClient corecosmosstorage.NodePoolsCRUD, existingOperation *coreapi.Operation, newOperationStatus coreapi.ProvisioningState) (*coreapi.NodePool, error) {
	curr, err := dbClient.Get(ctx, existingOperation.ExternalID.Name)
	var responseErr *azcore.ResponseError
	if errors.As(err, &responseErr) && responseErr.StatusCode == http.StatusNotFound {
		logger.Info("Resource not found, skipping resource update")
		return nil, nil
	}
	if err != nil {
		return nil, utils.TrackError(err)
	}
	if existingOperation.OperationID == nil {
		return nil, utils.TrackError(fmt.Errorf("missing operation ID"))
	}
	if curr.ServiceProviderProperties.ActiveOperationID != existingOperation.OperationID.Name {
		logger.Info("Resource has a different active operation, skipping resource update",
			"resourceActiveOperationID", curr.ServiceProviderProperties.ActiveOperationID,
			"thisOperationID", existingOperation.OperationID.Name)
		return nil, nil
	}
	if curr.Properties.ProvisioningState == newOperationStatus && !newOperationStatus.IsTerminal() {
		logger.Info("No update needed", "activeOperationID", curr.ServiceProviderProperties.ActiveOperationID, "oldStatus", curr.Properties.ProvisioningState, "newStatus", newOperationStatus)
		return nil, nil
	}

	updated := curr.DeepCopy()
	updated.Properties.ProvisioningState = newOperationStatus
	if newOperationStatus.IsTerminal() {
		updated.ServiceProviderProperties.ActiveOperationID = ""
	}
	return updated, nil
}

// getExternalAuthForUpdate returns a deep copy of the external auth with updated
// provisioning state, or nil if the resource update should be skipped.
func getExternalAuthForUpdate(ctx context.Context, logger logr.Logger, dbClient corecosmosstorage.ExternalAuthsCRUD, existingOperation *coreapi.Operation, newOperationStatus coreapi.ProvisioningState) (*coreapi.ExternalAuth, error) {
	curr, err := dbClient.Get(ctx, existingOperation.ExternalID.Name)
	var responseErr *azcore.ResponseError
	if errors.As(err, &responseErr) && responseErr.StatusCode == http.StatusNotFound {
		logger.Info("Resource not found, skipping resource update")
		return nil, nil
	}
	if err != nil {
		return nil, utils.TrackError(err)
	}
	if existingOperation.OperationID == nil {
		return nil, utils.TrackError(fmt.Errorf("missing operation ID"))
	}
	if curr.ServiceProviderProperties.ActiveOperationID != existingOperation.OperationID.Name {
		logger.Info("Resource has a different active operation, skipping resource update",
			"resourceActiveOperationID", curr.ServiceProviderProperties.ActiveOperationID,
			"thisOperationID", existingOperation.OperationID.Name)
		return nil, nil
	}
	if curr.Properties.ProvisioningState == newOperationStatus && !newOperationStatus.IsTerminal() {
		logger.Info("No update needed", "activeOperationID", curr.ServiceProviderProperties.ActiveOperationID, "oldStatus", curr.Properties.ProvisioningState, "newStatus", newOperationStatus)
		return nil, nil
	}

	updated := curr.DeepCopy()
	updated.Properties.ProvisioningState = newOperationStatus
	if newOperationStatus.IsTerminal() {
		updated.ServiceProviderProperties.ActiveOperationID = ""
	}
	return updated, nil
}

func NeedToPatchOperation(oldOperation *coreapi.Operation, newOperationStatus coreapi.ProvisioningState, newOperationError *coreapi.CloudErrorBody) bool {
	statusChanged := oldOperation.Status != newOperationStatus
	errorChanged := oldOperation.Error != newOperationError
	needsNotification := len(oldOperation.NotificationURI) > 0 && newOperationStatus.IsTerminal()
	if statusChanged || errorChanged || needsNotification {
		return true
	}

	return false
}

// PatchOperation patches the status and error fields of an OperationDocument.
func PatchOperation(ctx context.Context, clock utilsclock.PassiveClock, resourcesDBClient corecosmosstorage.ResourcesDBClient, oldOperation *coreapi.Operation, newOperationStatus coreapi.ProvisioningState, newOperationError *coreapi.CloudErrorBody, postAsyncNotificationFn PostAsyncNotificationFunc) error {
	return PatchOperationAt(ctx, clock.Now(), resourcesDBClient, oldOperation, newOperationStatus, newOperationError, postAsyncNotificationFn)
}

// PatchOperationAt publishes a state transition at an already persisted time.
// Callers coordinating multiple documents must reuse that time across retries.
func PatchOperationAt(ctx context.Context, transitionTime time.Time, resourcesDBClient corecosmosstorage.ResourcesDBClient, oldOperation *coreapi.Operation, newOperationStatus coreapi.ProvisioningState, newOperationError *coreapi.CloudErrorBody, postAsyncNotificationFn PostAsyncNotificationFunc) error {
	logger := utils.LoggerFromContext(ctx)

	if !NeedToPatchOperation(oldOperation, newOperationStatus, newOperationError) {
		// we rewrite the status when we missed a notification
		// if we have nothing to write, we simply return without error
		return nil
	}

	operationToWrite := oldOperation.DeepCopy()
	operationToWrite.LastTransitionTime = transitionTime
	operationToWrite.Status = newOperationStatus
	if newOperationError != nil {
		operationToWrite.Error = newOperationError
	}

	// TODO see if we want to plumb etags through to prevent stomping.  Right now this will stomp a concurrent write.
	// we don't expect concurrent writes and the last one winning is ok.
	logger.Info("Updating operation status", "oldStatus", oldOperation.Status, "newStatus", newOperationStatus, "operationError", newOperationError)
	latestOperation, err := resourcesDBClient.Operations(operationToWrite.OperationID.SubscriptionID).Replace(ctx, operationToWrite, nil)
	if err != nil {
		return utils.TrackError(err)
	}

	notifyOperationOwner(ctx, resourcesDBClient, latestOperation, postAsyncNotificationFn)

	return nil
}

// notifyOperationOwner logs the operation result and, if applicable, sends an async
// notification to ARM and clears the notification URI.
//
// The notification URI is cleared in a separate write after the notification is
// sent successfully. If the process crashes between sending the notification and
// clearing the URI, the notification may be sent again on the next reconcile.
func notifyOperationOwner(ctx context.Context, resourcesDBClient corecosmosstorage.ResourcesDBClient, operation *coreapi.Operation, postAsyncNotificationFn PostAsyncNotificationFunc) {
	logger := utils.LoggerFromContext(ctx)

	message := fmt.Sprintf("Updated status to '%s'", operation.Status)
	switch operation.Status {
	case coreapi.ProvisioningStateSucceeded:
		switch operation.Request {
		case cosmosstorageutils.OperationRequestCreate:
			message = "Resource creation succeeded"
		case cosmosstorageutils.OperationRequestUpdate:
			message = "Resource update succeeded"
		case cosmosstorageutils.OperationRequestDelete:
			message = "Resource deletion succeeded"
		case cosmosstorageutils.OperationRequestSystemAdminCredentialRequest:
			message = "Credential request succeeded"
		case cosmosstorageutils.OperationRequestSystemAdminCredentialRevocation:
			message = "Credential revocation succeeded"
		}
	case coreapi.ProvisioningStateFailed:
		switch operation.Request {
		case cosmosstorageutils.OperationRequestCreate:
			message = "Resource creation failed"
		case cosmosstorageutils.OperationRequestUpdate:
			message = "Resource update failed"
		case cosmosstorageutils.OperationRequestDelete:
			message = "Resource deletion failed"
		case cosmosstorageutils.OperationRequestSystemAdminCredentialRequest:
			message = "Credential request failed"
		case cosmosstorageutils.OperationRequestSystemAdminCredentialRevocation:
			message = "Credential revocation failed"
		}
	}
	if operation.Error != nil {
		logger.WithValues(
			utils.LogValues{}.
				AddCloudErrorCode(operation.Error.Code).
				AddCloudErrorMessage(operation.Error.Message)...).
			Error(nil, message)
	} else {
		logger.Info(message)
	}

	if postAsyncNotificationFn != nil && operation.Status.IsTerminal() && len(operation.NotificationURI) > 0 {
		err := postAsyncNotificationFn(ctx, operation)
		if err == nil {
			logger.Info("Posted async notification")

			// Remove the notification URI from the document
			// so the ARM notification is only sent once.
			// Re-read the operation to get the current ETag,
			// since the in-memory copy may have a stale ETag
			// from before a transactional batch commit.
			operationsCRUD := resourcesDBClient.Operations(operation.OperationID.SubscriptionID)
			currentOperation, err := operationsCRUD.Get(ctx, operation.OperationID.Name)
			if err != nil {
				logger.Error(err, "Failed to re-read operation to clear notification URI")
			} else {
				replacement := currentOperation.DeepCopy()
				replacement.NotificationURI = ""
				_, err = operationsCRUD.Replace(ctx, replacement, nil)
				if err != nil {
					logger.Error(err, "Failed to clear notification URI")
				}
			}
		} else {
			logger.Error(err, "Failed to post async notification")
		}
	}
}

func PostAsyncNotificationFn(notificationClient *http.Client) PostAsyncNotificationFunc {
	return func(ctx context.Context, operation *coreapi.Operation) error {
		return PostAsyncNotification(ctx, notificationClient, operation)
	}
}

func PostAsyncNotification(ctx context.Context, notificationClient *http.Client, operation *coreapi.Operation) error {
	data, err := coreapi.MarshalJSON(cosmosstorageutils.ToStatus(operation))
	if err != nil {
		return err
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, operation.NotificationURI, bytes.NewBuffer(data))
	if err != nil {
		return err
	}

	request.Header.Set("Content-Type", "application/json")

	response, err := notificationClient.Do(request)
	if err != nil {
		return err
	}

	defer response.Body.Close()
	if response.StatusCode >= 400 {
		return errors.New(response.Status)
	}

	return nil
}

// ConvertClusterStatus attempts to translate a ClusterStatus object from
// Cluster Service into an ARM provisioning state and, if necessary, a
// structured OData error.
func ConvertClusterStatus(ctx context.Context, clusterServiceClient ocm.ClusterServiceClientSpec, operation *coreapi.Operation, clusterStatus *arohcpv1alpha1.ClusterStatus, clusterServiceID metadataapi.InternalID) (coreapi.ProvisioningState, *coreapi.CloudErrorBody, error) {
	var newOperationStatus = operation.Status
	var opError *coreapi.CloudErrorBody
	var err error

	switch state := clusterStatus.State(); state {
	case arohcpv1alpha1.ClusterStateError:
		newOperationStatus = coreapi.ProvisioningStateFailed
		// Provision error codes are defined in the CS repo:
		// https://gitlab.cee.redhat.com/service/uhc-clusters-service/-/blob/master/pkg/api/cluster_errors.go
		code := clusterStatus.ProvisionErrorCode()
		if code == "" {
			code = coreapi.CloudErrorCodeInternalServerError
		}
		message := clusterStatus.ProvisionErrorMessage()
		if message == "" {
			message = clusterStatus.Description()
		}
		// Construct the cloud error code depending on the provision error code.
		switch code {
		case InflightChecksFailedProvisionErrorCode:
			opError, err = convertInflightChecks(ctx, clusterServiceClient, clusterServiceID)
			if err != nil {
				return newOperationStatus, opError, err
			}
		default:
			opError = &coreapi.CloudErrorBody{Code: code, Message: message}
		}
	case arohcpv1alpha1.ClusterStateInstalling:
		newOperationStatus = coreapi.ProvisioningStateProvisioning
	case arohcpv1alpha1.ClusterStateUpdating:
		newOperationStatus = coreapi.ProvisioningStateUpdating
	case arohcpv1alpha1.ClusterStateReady:
		// Resource deletion is successful when fetching its state
		// from Cluster Service returns a "404 Not Found" error. If
		// we see the resource in a "Ready" state during a deletion
		// operation, leave the current provisioning state as is.
		if operation.Request != cosmosstorageutils.OperationRequestDelete {
			newOperationStatus = coreapi.ProvisioningStateSucceeded
		}
	case arohcpv1alpha1.ClusterStateUninstalling:
		newOperationStatus = coreapi.ProvisioningStateDeleting
	case arohcpv1alpha1.ClusterStatePending, arohcpv1alpha1.ClusterStateValidating:
		// These are valid cluster states for ARO-HCP but there are
		// no unique ProvisioningState values for them. They should
		// only occur when the set of ProvisioningStates matches the expected
		// ones that can be set for the operation request. If they don't match, we
		// error. If they match we leave the current provisioning state as is.
		switch operation.Request {
		case coreapi.OperationRequestCreate:
			if newOperationStatus != coreapi.ProvisioningStateAccepted && newOperationStatus != coreapi.ProvisioningStateProvisioning {
				err = fmt.Errorf("got ClusterState '%s' (description: %q) while ProvisioningState was '%s' instead of '%s' or '%s'", state, clusterStatus.Description(), newOperationStatus, coreapi.ProvisioningStateAccepted, coreapi.ProvisioningStateProvisioning)
			}
		case coreapi.OperationRequestUpdate:
			if newOperationStatus != coreapi.ProvisioningStateAccepted && newOperationStatus != coreapi.ProvisioningStateUpdating {
				err = fmt.Errorf("got ClusterState '%s' (description: %q) while ProvisioningState was '%s' instead of '%s' or '%s'", state, clusterStatus.Description(), newOperationStatus, coreapi.ProvisioningStateAccepted, coreapi.ProvisioningStateUpdating)
			}
		case coreapi.OperationRequestDelete:
			if newOperationStatus != coreapi.ProvisioningStateDeleting {
				err = fmt.Errorf("got ClusterState '%s' (description: %q) while ProvisioningState was '%s' instead of '%s'", state, clusterStatus.Description(), newOperationStatus, coreapi.ProvisioningStateDeleting)
			}
		default:
			err = fmt.Errorf("unrecognized operation request: %s", operation.Request)
		}
	default:
		err = fmt.Errorf("unhandled ClusterState '%s' (description: %q)", state, clusterStatus.Description())
	}

	return newOperationStatus, opError, err
}

// ClusterServiceInProgressMessage returns a short description of a non-terminal
// Cluster Service cluster state, or empty for terminal states.
func ClusterServiceInProgressMessage(state arohcpv1alpha1.ClusterState) string {
	switch state {
	case arohcpv1alpha1.ClusterStateInstalling,
		arohcpv1alpha1.ClusterStatePending,
		arohcpv1alpha1.ClusterStateValidating,
		arohcpv1alpha1.ClusterStateUpdating,
		arohcpv1alpha1.ClusterStateUninstalling:
		return fmt.Sprintf("cluster service is %s", state)
	default:
		return ""
	}
}

// ClusterServiceOperationMessage is the OperationState message for a converted
// ClusterStatus: opError.Message if set, otherwise the in-progress CS state.
func ClusterServiceOperationMessage(clusterStatus *arohcpv1alpha1.ClusterStatus, opError *coreapi.CloudErrorBody) string {
	if opError != nil && opError.Message != "" {
		return opError.Message
	}
	if clusterStatus == nil {
		return ""
	}
	return ClusterServiceInProgressMessage(clusterStatus.State())
}

// ConvertNodePoolStatus attempts to translate a NodePoolStatus object
// from Cluster Service into an ARM provisioning state and, if necessary,
// a structured OData error.
func ConvertNodePoolStatus(operation *coreapi.Operation, nodePoolStatus *arohcpv1alpha1.NodePoolStatus) (coreapi.ProvisioningState, *coreapi.CloudErrorBody, error) {
	var newOperationStatus = operation.Status
	var opError *coreapi.CloudErrorBody
	var err error

	switch state := NodePoolStateValue(nodePoolStatus.State().NodePoolStateValue()); state {
	case NodePoolStateValidating, NodePoolStatePending, NodePoolStateValidatingUpdate, NodePoolStatePendingUpdate:
		// These are valid node pool states for ARO-HCP but there are
		// no unique ProvisioningState values for them. They should
		// only occur when ProvisioningState is Accepted.
		if operation.Status != coreapi.ProvisioningStateAccepted {
			msg, _ := nodePoolStatus.GetMessage()
			err = fmt.Errorf("got NodePoolStatusValue '%s' (message: %q) while ProvisioningState was '%s' instead of '%s'", state, msg, operation.Status, coreapi.ProvisioningStateAccepted)
		}
	case NodePoolStateInstalling:
		newOperationStatus = coreapi.ProvisioningStateProvisioning
	case NodePoolStateReady:
		// Resource deletion is successful when fetching its state
		// from Cluster Service returns a "404 Not Found" error. If
		// we see the resource in a "Ready" state during a deletion
		// operation, leave the current provisioning state as is.
		if operation.Request != cosmosstorageutils.OperationRequestDelete {
			newOperationStatus = coreapi.ProvisioningStateSucceeded
		}
	case NodePoolStateUpdating:
		newOperationStatus = coreapi.ProvisioningStateUpdating
	case NodePoolStateUninstalling:
		newOperationStatus = coreapi.ProvisioningStateDeleting
	case NodePoolStateRecoverableError, NodePoolStateError:
		// XXX OCM SDK offers no error code or message for failed node pool
		//     operations so "Internal Server Error" is all we can do for now.
		//     https://issues.redhat.com/browse/ARO-14969
		newOperationStatus = coreapi.ProvisioningStateFailed
		opError = coreapi.NewInternalServerError().CloudErrorBody
		if msg, ok := nodePoolStatus.GetMessage(); ok {
			opError.Message = msg
		}
	default:
		msg, _ := nodePoolStatus.GetMessage()
		err = fmt.Errorf("unhandled NodePoolState '%s' (message: %q)", state, msg)
	}

	return newOperationStatus, opError, err
}

// NodePoolServiceInProgressMessage returns a short description of a non-terminal
// Cluster Service node pool state, or empty for terminal states.
func NodePoolServiceInProgressMessage(state NodePoolStateValue) string {
	switch state {
	case NodePoolStateValidating, NodePoolStatePending, NodePoolStateInstalling,
		NodePoolStateUpdating, NodePoolStateValidatingUpdate, NodePoolStatePendingUpdate,
		NodePoolStateUninstalling:
		return fmt.Sprintf("cluster service node pool is %s", state)
	default:
		return ""
	}
}

// NodePoolServiceOperationMessage is the OperationState message for a converted
// NodePoolStatus: opError.Message if set, else the CS message, else the in-progress state.
func NodePoolServiceOperationMessage(nodePoolStatus *arohcpv1alpha1.NodePoolStatus, opError *coreapi.CloudErrorBody) string {
	if opError != nil && opError.Message != "" {
		return opError.Message
	}
	if nodePoolStatus == nil {
		return ""
	}
	if msg, ok := nodePoolStatus.GetMessage(); ok && msg != "" {
		return msg
	}
	return NodePoolServiceInProgressMessage(NodePoolStateValue(nodePoolStatus.State().NodePoolStateValue()))
}

func ConvertExternalAuthStatus(operation *coreapi.Operation, externalAuthStatus *arohcpv1alpha1.ExternalAuthStatus) (coreapi.ProvisioningState, *coreapi.CloudErrorBody, error) {
	var newOperationStatus = operation.Status
	var opError *coreapi.CloudErrorBody
	var err error

	switch state := ExternalAuthStateValue(externalAuthStatus.State().Value()); state {
	case ExternalAuthStateReady:
		if operation.Request != cosmosstorageutils.OperationRequestDelete {
			newOperationStatus = coreapi.ProvisioningStateSucceeded
		}
	case ExternalAuthStateError:
		// XXX OCM SDK offers no error code or message for failed externalauth
		//     operations so "Internal Server Error" is all we can do for now.
		newOperationStatus = coreapi.ProvisioningStateFailed
		opError = coreapi.NewInternalServerError().CloudErrorBody
		if msg, ok := externalAuthStatus.GetMessage(); ok {
			opError.Message = msg
		}
	case ExternalAuthStateUninstalling:
		newOperationStatus = coreapi.ProvisioningStateDeleting
	default:
		msg, _ := externalAuthStatus.GetMessage()
		err = fmt.Errorf("unhandled ExternalAuthState '%s' (message: %q)", state, msg)
	}
	return newOperationStatus, opError, err
}

// convertInflightChecks gets a cluster internal ID, fetches inflight check errors from CS endpoint, and converts them
// to coreapi.CloudErrorBody type.
// The function should be triggered only if inflight errors occurred with provision error code OCM4001.
func convertInflightChecks(ctx context.Context, clusterServiceClient ocm.ClusterServiceClientSpec, internalId ocm.InternalID) (*coreapi.CloudErrorBody, error) {
	logger := utils.LoggerFromContext(ctx)

	inflightChecks, err := clusterServiceClient.GetClusterInflightChecks(ctx, internalId)
	if err != nil {
		return &coreapi.CloudErrorBody{}, err
	}

	var cloudErrors []coreapi.CloudErrorBody
	for _, inflightCheck := range inflightChecks.Items() {
		if inflightCheck.State() == arohcpv1alpha1.InflightCheckStateFailed {
			cloudErrors = append(cloudErrors, convertInflightCheck(inflightCheck, logger))
		}
	}

	// This is a fallback case and should not normally occur. If the provision error code is OCM4001,
	// there should be at least one inflight failure.
	if len(cloudErrors) == 0 {
		logger.Info("Cluster returned error code OCM4001, but no inflight failures were found", "internalId", internalId)
		return &coreapi.CloudErrorBody{
			Code: coreapi.CloudErrorCodeInternalServerError,
		}, nil
	}

	return coreapi.NewCloudErrorBodyFromSlice(cloudErrors, "Cluster provisioning failed due to multiple errors"), nil
}

func convertInflightCheck(inflightCheck *arohcpv1alpha1.InflightCheck, logger logr.Logger) coreapi.CloudErrorBody {
	message, succeeded := convertInflightCheckDetails(inflightCheck)
	if !succeeded {
		logger.Error(nil, "error converting inflight check details", "name", inflightCheck.Name())
	}

	return coreapi.CloudErrorBody{
		Code:    coreapi.CloudErrorCodeInternalServerError,
		Message: message,
	}
}

// convertInflightCheckDetails gets an inflight check object and extracts the error message.
func convertInflightCheckDetails(inflightCheck *arohcpv1alpha1.InflightCheck) (string, bool) {
	details, ok := inflightCheck.GetDetails()
	if !ok {
		return "", false
	}

	detailsMap, ok := details.(map[string]interface{})
	if !ok {
		return "", false
	}

	// Retrieve "error" key safely
	if errMsg, exists := detailsMap["error"]; exists {
		if errStr, ok := errMsg.(string); ok {
			return errStr, true
		}
	}

	return "", false
}

// SetDeleteOperationAsCompleted updates Cosmos DB to reflect a completed resource deletion.
func SetDeleteOperationAsCompleted(ctx context.Context, clock utilsclock.PassiveClock, resourcesDBClient corecosmosstorage.ResourcesDBClient, operation *coreapi.Operation, postAsyncNotificationFn PostAsyncNotificationFunc) error {
	return setDeleteOperationAsCompleted(ctx, clock.Now(), resourcesDBClient, operation, postAsyncNotificationFn)
}

// SetDeleteOperationAsCompletedAt exposes an established billing cutoff as the
// successful DELETE endTime without changing the billing document.
func SetDeleteOperationAsCompletedAt(ctx context.Context, resourcesDBClient corecosmosstorage.ResourcesDBClient, operation *coreapi.Operation, postAsyncNotificationFn PostAsyncNotificationFunc, completedAt time.Time) error {
	return setDeleteOperationAsCompleted(ctx, completedAt, resourcesDBClient, operation, postAsyncNotificationFn)
}

func setDeleteOperationAsCompleted(ctx context.Context, completionTime time.Time, resourcesDBClient corecosmosstorage.ResourcesDBClient, operation *coreapi.Operation, postAsyncNotificationFn PostAsyncNotificationFunc) error {
	// Delete the resource document first. If it fails the backend will retry
	// by virtue of the operation document still having a non-terminal status.
	untypedCRUD, err := resourcesDBClient.UntypedCRUD(*operation.ExternalID)
	if err != nil {
		return utils.TrackError(err)
	}
	if err := untypedCRUD.Delete(ctx, operation.ExternalID); err != nil {
		return utils.TrackError(err)
	}

	// TODO once we rekey based on resourceID, consider doing this all in a transaction.
	// If any fail, we re-enter because the operation still exists
	// If a controller starts working the first time and the cluster is deleted in that timeframe, then the controller
	// may create an instance of its controller status.  We can create a controller to periodically scrape orphans
	// and either delete them or call them out.
	childIterator, err := untypedCRUD.List(ctx, nil)
	if err != nil {
		return utils.TrackError(err)
	}
	for _, childResource := range childIterator.Items(ctx) {
		// clusters, nodepools, and externalauths have special deletion handling, so don't delete them from here.
		switch strings.ToLower(childResource.ResourceType) {
		case strings.ToLower(coreapi.ClusterControllerResourceType.String()),
			strings.ToLower(coreapi.NodePoolControllerResourceType.String()),
			strings.ToLower(coreapi.ExternalAuthControllerResourceType.String()):
			continue
		}

		// Use childResource.ResourceID directly. Earlier code parsed childResource.Properties
		// into a ResourceDocument and used its ResourceID, but that field is no longer present
		// at properties' top level (it lives inside intermediateResourceDoc, or only in
		// CosmosMetadata). The TypedDocument-level ResourceID is preserved across that
		// migration and is the authoritative ARM ID for the document.
		if childResource.ResourceID == nil {
			return utils.TrackError(fmt.Errorf("child resource at cosmosID %q has no resourceID; refusing to delete", childResource.ID))
		}
		if err := untypedCRUD.Delete(ctx, childResource.ResourceID); err != nil {
			return utils.TrackError(err)
		}
	}
	if err := childIterator.GetError(); err != nil {
		return utils.TrackError(err)
	}

	// Save a final "succeeded" operation status until TTL expires.
	err = PatchOperationAt(ctx, completionTime, resourcesDBClient, operation, coreapi.ProvisioningStateSucceeded, nil, postAsyncNotificationFn)
	if err != nil {
		return utils.TrackError(err)
	}

	return nil
}
