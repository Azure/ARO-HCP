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

package framework

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"

	"k8s.io/utils/ptr"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"
)

// maxTerminalFailureResubmissions bounds how many times
// submitDeploymentWithRetry re-submits a deployment that reached a terminal
// Failed state in which every failed operation reports an Azure-internal
// error (see isAzureInternalErrorOperation).
const maxTerminalFailureResubmissions = 2

// terminalFailureResubmitDelay is how long submitDeploymentWithRetry waits
// before re-submitting a terminally failed deployment. The Azure-internal
// error episodes observed in CI last seconds, so a short delay outlives
// them; tests shrink it.
var terminalFailureResubmitDelay = 30 * time.Second

// listDeploymentOperationsTimeout bounds each deployment-operations listing
// done to classify a terminal deployment failure.
const listDeploymentOperationsTimeout = 5 * time.Minute

// submitDeploymentWithRetry submits an ARM deployment through begin and
// waits for it to finish. When the deployment reaches a terminal Failed
// state in which every failed operation reports an Azure-internal error —
// the transient regional Azure service failures behind ARO-31078, where a
// VNet, Key Vault or NSG create hangs for a minute and then fails with an
// InternalServerError — it re-submits the deployment, at most
// maxTerminalFailureResubmissions times, on the theory that the episode is
// over by then. Every other failure is returned as-is, but with the failed
// operations folded into the error text: ARM's own failure message says
// "Please list deployment operations for details", and the operations are
// what names the resource that failed.
func submitDeploymentWithRetry[T any](
	ctx context.Context,
	deploymentDescription string,
	begin func(ctx context.Context) (*runtime.Poller[T], error),
	getProvisioningState func(ctx context.Context) (string, error),
	listFailedOperations func(ctx context.Context) ([]*armresources.DeploymentOperation, error),
) (T, error) {
	var zero T
	for resubmission := 0; ; resubmission++ {
		poller, err := beginDeploymentWithResubmit(ctx, deploymentDescription, begin, getProvisioningState)
		if err != nil {
			return zero, fmt.Errorf("failed creating deployment %s: %w", deploymentDescription, err)
		}
		resp, err := poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: StandardPollInterval})
		if err == nil {
			return resp, nil
		}

		waitErr := fmt.Errorf("failed waiting for deployment %s to finish: %w", deploymentDescription, err)

		// The wait budget expired or the caller gave up; retrying cannot help.
		if ctx.Err() != nil {
			return zero, waitErr
		}

		// A failed wait does not by itself mean the deployment failed:
		// PollUntilDone also returns polling and transport errors while the
		// deployment is still running, and re-submitting a running deployment
		// would only collide with it (DeploymentActive), replacing this wait
		// error with a creation conflict. Only a deployment that actually
		// reached a terminal Failed state is a resubmission candidate.
		state, stateErr := getProvisioningState(ctx)
		if stateErr != nil {
			return zero, fmt.Errorf("%w; getting the deployment's provisioning state to classify the failure failed: %v", waitErr, stateErr)
		}
		if state != string(armresources.ProvisioningStateFailed) {
			return zero, fmt.Errorf("%w (deployment provisioning state is %q)", waitErr, state)
		}

		failedOperations, listErr := listFailedOperations(ctx)
		if listErr != nil {
			return zero, fmt.Errorf("%w; listing the failed operations of the deployment to classify the failure failed: %v", waitErr, listErr)
		}
		if len(failedOperations) == 0 {
			// Not a terminal deployment failure that can be classified
			// from its operations.
			return zero, waitErr
		}
		waitErr = fmt.Errorf("%w; failed operations: %s", waitErr, failedOperationsSummary(failedOperations))

		if !allAzureInternalErrorOperations(failedOperations) {
			return zero, waitErr
		}
		if resubmission >= maxTerminalFailureResubmissions {
			return zero, fmt.Errorf("%w; still failing with only Azure-internal errors after %d resubmissions", waitErr, resubmission)
		}
		ginkgo.GinkgoLogr.Info("deployment failed terminally with only Azure-internal errors; resubmitting",
			"deployment", deploymentDescription,
			"resubmission", resubmission+1, "max", maxTerminalFailureResubmissions,
			"failedOperations", failedOperationsSummary(failedOperations))
		select {
		case <-ctx.Done():
			return zero, waitErr
		case <-time.After(terminalFailureResubmitDelay):
		}
	}
}

// failedResourceGroupDeploymentOperations lists the operations of a
// resource-group-scoped deployment and returns its failed leaf operations:
// the operations in the Failed state, with failed nested deployments (bicep
// modules) expanded into the failed operations of the nested deployment,
// recursively.
func failedResourceGroupDeploymentOperations(ctx context.Context, client *armresources.DeploymentOperationsClient, subscriptionID, resourceGroupName, deploymentName string) ([]*armresources.DeploymentOperation, error) {
	operations, err := ListAllOperations(ctx, client, resourceGroupName, deploymentName, listDeploymentOperationsTimeout)
	if err != nil {
		return nil, err
	}
	return resolveFailedLeafOperations(ctx, client, subscriptionID, failedOperations(operations))
}

// failedSubscriptionDeploymentOperations lists the operations of a
// subscription-scoped deployment and returns its failed leaf operations: the
// operations in the Failed state, with failed nested deployments (bicep
// modules) expanded into the failed operations of the nested deployment,
// recursively.
func failedSubscriptionDeploymentOperations(ctx context.Context, client *armresources.DeploymentOperationsClient, subscriptionID, deploymentName string) ([]*armresources.DeploymentOperation, error) {
	operations, err := listDeploymentOperationsAtSubscriptionScope(ctx, client, deploymentName)
	if err != nil {
		return nil, err
	}
	return resolveFailedLeafOperations(ctx, client, subscriptionID, failedOperations(operations))
}

// listDeploymentOperationsAtSubscriptionScope lists all operations of a
// subscription-scoped deployment.
func listDeploymentOperationsAtSubscriptionScope(ctx context.Context, client *armresources.DeploymentOperationsClient, deploymentName string) ([]*armresources.DeploymentOperation, error) {
	pager := client.NewListAtSubscriptionScopePager(deploymentName, nil)
	var operations []*armresources.DeploymentOperation
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed listing operations of deployment %q at subscription scope: %w", deploymentName, err)
		}
		operations = append(operations, page.Value...)
	}
	return operations, nil
}

// deploymentScope identifies a deployment whose operations can be listed.
// resourceGroup is empty for subscription-scoped deployments.
type deploymentScope struct {
	resourceGroup  string
	deploymentName string
}

// nestedDeploymentOf reports whether operation targets a nested deployment
// (a bicep module, e.g. demo.bicep's customerInfra and managedIdentities
// modules, or managed-identities.bicep itself) whose operations client,
// which is bound to subscriptionID, can list, and if so returns its scope.
// Nested deployments in another subscription cannot be listed by this
// client; they stay unexpanded, and classification treats them as
// non-internal errors.
func nestedDeploymentOf(subscriptionID string, operation *armresources.DeploymentOperation) (deploymentScope, bool) {
	if operation == nil || operation.Properties == nil || operation.Properties.TargetResource == nil {
		return deploymentScope{}, false
	}
	target := operation.Properties.TargetResource
	if !strings.EqualFold(ptr.Deref(target.ResourceType, ""), "Microsoft.Resources/deployments") {
		return deploymentScope{}, false
	}
	resourceID, err := azcorearm.ParseResourceID(ptr.Deref(target.ID, ""))
	if err != nil || !strings.EqualFold(resourceID.SubscriptionID, subscriptionID) {
		return deploymentScope{}, false
	}
	return deploymentScope{resourceGroup: resourceID.ResourceGroupName, deploymentName: resourceID.Name}, true
}

// resolveFailedLeafOperations expands every failed operation that targets a
// nested deployment into the failed operations of that nested deployment,
// recursively. A failed nested-deployment operation only carries a generic
// wrapper error (DeploymentFailed or ResourceDeploymentFailure); the
// resource that actually failed — and whether its error is Azure-internal,
// see isAzureInternalErrorOperation — only shows in the nested deployment's
// own operations, so classification and the failed-operations summary must
// see the leaves. A failed nested deployment without failed operations of
// its own (a validation or cancellation failure) is kept as-is, so the
// failure is not lost. Operations that do not target nested deployments are
// leaves and pass through unchanged.
func resolveFailedLeafOperations(ctx context.Context, client *armresources.DeploymentOperationsClient, subscriptionID string, failed []*armresources.DeploymentOperation) ([]*armresources.DeploymentOperation, error) {
	var leaves []*armresources.DeploymentOperation
	for _, operation := range failed {
		nested, ok := nestedDeploymentOf(subscriptionID, operation)
		if !ok {
			leaves = append(leaves, operation)
			continue
		}
		var operations []*armresources.DeploymentOperation
		var err error
		if nested.resourceGroup != "" {
			operations, err = ListAllOperations(ctx, client, nested.resourceGroup, nested.deploymentName, listDeploymentOperationsTimeout)
		} else {
			operations, err = listDeploymentOperationsAtSubscriptionScope(ctx, client, nested.deploymentName)
		}
		if err != nil {
			return nil, fmt.Errorf("failed listing the operations of nested deployment %q: %w", nested.deploymentName, err)
		}
		nestedFailed := failedOperations(operations)
		if len(nestedFailed) == 0 {
			leaves = append(leaves, operation)
			continue
		}
		resolved, err := resolveFailedLeafOperations(ctx, client, subscriptionID, nestedFailed)
		if err != nil {
			return nil, err
		}
		leaves = append(leaves, resolved...)
	}
	return leaves, nil
}

func failedOperations(operations []*armresources.DeploymentOperation) []*armresources.DeploymentOperation {
	var failed []*armresources.DeploymentOperation
	for _, operation := range operations {
		if operation != nil && operation.Properties != nil && ptr.Deref(operation.Properties.ProvisioningState, "") == "Failed" {
			failed = append(failed, operation)
		}
	}
	return failed
}

// isAzureInternalErrorOperation reports whether operation is a failed
// deployment operation whose error is an Azure service-internal error worth
// a bounded resubmission: an InternalServerError HTTP status (ARM surfaces
// Key Vault and NSG failures this way) or an InternalServerError error code
// in the status message (ARM surfaces VNet failures this way, wrapped in a
// Conflict status). Deliberately excludes conflict-shaped errors a
// resubmission cannot fix, like VaultAlreadyExists (ARO-30683) or the Key
// Vault ConflictError from AROSLSRE-2829.
func isAzureInternalErrorOperation(operation *armresources.DeploymentOperation) bool {
	if operation == nil || operation.Properties == nil {
		return false
	}
	properties := operation.Properties
	if ptr.Deref(properties.ProvisioningState, "") != "Failed" {
		return false
	}
	if ptr.Deref(properties.StatusCode, "") == "InternalServerError" {
		return true
	}
	return properties.StatusMessage != nil &&
		properties.StatusMessage.Error != nil &&
		ptr.Deref(properties.StatusMessage.Error.Code, "") == "InternalServerError"
}

// allAzureInternalErrorOperations reports whether operations is non-empty
// and every operation failed with an Azure-internal error. A single
// non-internal failed operation makes the whole deployment non-retryable.
func allAzureInternalErrorOperations(operations []*armresources.DeploymentOperation) bool {
	if len(operations) == 0 {
		return false
	}
	for _, operation := range operations {
		if !isAzureInternalErrorOperation(operation) {
			return false
		}
	}
	return true
}

// failedOperationsSummary renders the failed operations of a deployment for
// error text and logs: the provisioning operation, the resource, and the
// error it returned.
func failedOperationsSummary(operations []*armresources.DeploymentOperation) string {
	parts := make([]string, 0, len(operations))
	for _, operation := range operations {
		parts = append(parts, describeFailedOperation(operation))
	}
	return strings.Join(parts, "; ")
}

func describeFailedOperation(operation *armresources.DeploymentOperation) string {
	if operation == nil || operation.Properties == nil {
		return "<unknown operation>"
	}
	properties := operation.Properties
	target := ptr.Deref(properties.TargetResource, armresources.TargetResource{})

	code := ptr.Deref(properties.StatusCode, "")
	message := ""
	if properties.StatusMessage != nil && properties.StatusMessage.Error != nil {
		errorResponse := properties.StatusMessage.Error
		if errorCode := ptr.Deref(errorResponse.Code, ""); errorCode != "" {
			if code == "" {
				code = errorCode
			} else if code != errorCode {
				code = fmt.Sprintf("%s/%s", code, errorCode)
			}
		}
		message = truncateForError(ptr.Deref(errorResponse.Message, ""))
	}

	summary := fmt.Sprintf("%s %s/%s returned %s",
		provisioningStateString(properties.ProvisioningOperation),
		ptr.Deref(target.ResourceType, ""),
		ptr.Deref(target.ResourceName, ""),
		code)
	if message != "" {
		summary = fmt.Sprintf("%s: %s", summary, message)
	}
	return summary
}

// truncateForError keeps error text single-line and bounded.
func truncateForError(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	const maxLength = 200
	if len(s) > maxLength {
		return s[:maxLength] + "..."
	}
	return s
}
