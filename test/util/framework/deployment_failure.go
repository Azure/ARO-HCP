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
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"

	"k8s.io/utils/ptr"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"
)

// maxTerminalFailureResubmissions is the retry bound for terminal
// Azure-internal failures (see isAzureInternalErrorOperation).
const maxTerminalFailureResubmissions = 2

// terminalFailureResubmitDelay is the pause before a retry. The episodes
// last seconds, so 30s outlives them; tests override it.
var terminalFailureResubmitDelay = 30 * time.Second

// listDeploymentOperationsTimeout caps each operations listing.
const listDeploymentOperationsTimeout = 5 * time.Minute

// maxNestedDeploymentDepth bounds how deep resolveFailedLeafOperations
// expands failed nested deployments, so a malformed or self-referential
// deployment tree cannot drive unbounded recursion. Real nesting is shallow
// (ARO-HCP bicep modules nest at most twice), so 64 is far beyond anything
// real.
const maxNestedDeploymentDepth = 64

// submitDeploymentWithRetry waits for a deployment and, when
// resubmitOnAzureInternalError is set, re-submits a terminally Failed
// deployment whose failed operations are all Azure-internal errors
// (ARO-31078), at most maxTerminalFailureResubmissions times. Callers that
// did not opt in, and failures outside that class, are returned enriched
// with the failed operations that name the broken resource.
func submitDeploymentWithRetry[T any](
	ctx context.Context,
	deploymentDescription string,
	resubmitOnAzureInternalError bool,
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

		if ctx.Err() != nil {
			return zero, waitErr
		}

		// PollUntilDone can return transport errors while still running. Only
		// a terminal Failed provisioning state is retryable; otherwise preserve
		// the wait error and avoid a DeploymentActive collision.
		state, stateErr := getProvisioningState(ctx)
		if stateErr != nil {
			return zero, fmt.Errorf("%w; getting the deployment's provisioning state to classify the failure failed: %w", waitErr, stateErr)
		}
		if state != string(armresources.ProvisioningStateFailed) {
			return zero, fmt.Errorf("%w (deployment provisioning state is %q)", waitErr, state)
		}

		failedOperations, listErr := listFailedOperations(ctx)
		if listErr != nil {
			return zero, fmt.Errorf("%w; listing the failed operations of the deployment to classify the failure failed: %w", waitErr, listErr)
		}
		if len(failedOperations) == 0 {
			return zero, waitErr
		}
		summary := failedOperationsSummary(failedOperations)
		waitErr = fmt.Errorf("%w; failed operations: %s", waitErr, summary)

		if !resubmitOnAzureInternalError || !allAzureInternalErrorOperations(failedOperations) {
			return zero, waitErr
		}
		if resubmission >= maxTerminalFailureResubmissions {
			return zero, fmt.Errorf("%w; still failing with only Azure-internal errors after %d resubmissions", waitErr, resubmission)
		}
		ginkgo.GinkgoLogr.Info("deployment failed terminally with only Azure-internal errors; resubmitting",
			"deployment", deploymentDescription,
			"resubmission", resubmission+1, "max", maxTerminalFailureResubmissions,
			"failedOperations", summary)
		select {
		case <-ctx.Done():
			return zero, waitErr
		case <-time.After(terminalFailureResubmitDelay):
		}
	}
}

// failedResourceGroupDeploymentOperations returns the failed leaf operations
// for a resource-group-scoped deployment.
func failedResourceGroupDeploymentOperations(ctx context.Context, client *armresources.DeploymentOperationsClient, subscriptionID, resourceGroupName, deploymentName string) ([]*armresources.DeploymentOperation, error) {
	operations, err := ListAllOperations(ctx, client, resourceGroupName, deploymentName, listDeploymentOperationsTimeout)
	if err != nil {
		return nil, err
	}
	return resolveFailedLeafOperations(ctx, client, subscriptionID, failedOperations(operations), 0)
}

// failedSubscriptionDeploymentOperations is the subscription-scoped counterpart
// of failedResourceGroupDeploymentOperations.
func failedSubscriptionDeploymentOperations(ctx context.Context, client *armresources.DeploymentOperationsClient, subscriptionID, deploymentName string) ([]*armresources.DeploymentOperation, error) {
	operations, err := listDeploymentOperationsAtSubscriptionScope(ctx, client, deploymentName)
	if err != nil {
		return nil, err
	}
	return resolveFailedLeafOperations(ctx, client, subscriptionID, failedOperations(operations), 0)
}

// listDeploymentOperationsAtSubscriptionScope lists all operations of a
// subscription-scoped deployment, time-boxed like ListAllOperations so a
// hung listing cannot eat the caller's remaining deployment budget.
func listDeploymentOperationsAtSubscriptionScope(ctx context.Context, client *armresources.DeploymentOperationsClient, deploymentName string) ([]*armresources.DeploymentOperation, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, listDeploymentOperationsTimeout, fmt.Errorf("timeout '%f' minutes exceeded during listDeploymentOperationsAtSubscriptionScope for deployment %s", listDeploymentOperationsTimeout.Minutes(), deploymentName))
	defer cancel()

	pager := client.NewListAtSubscriptionScopePager(deploymentName, nil)
	var operations []*armresources.DeploymentOperation
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, fmt.Errorf("failed listing operations of deployment %q at subscription scope, caused by: %w, error: %w", deploymentName, context.Cause(ctx), err)
			}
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

// nestedDeploymentOf reports whether operation is a nested deployment in
// subscriptionID whose operations can be listed. Foreign-subscription
// deployments are not listable and are treated as non-retryable.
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

// resolveFailedLeafOperations expands failed nested deployments into their
// leaf operations. A failed module only carries a generic wrapper error; the
// actual resource and whether it is Azure-internal is in its own operations.
// Nested deployments that cannot be expanded — empty ones, foreign-subscription
// ones, and ones at maxNestedDeploymentDepth — are kept as-is, which leaves
// the generic wrapper in play and makes the failure non-retryable.
func resolveFailedLeafOperations(ctx context.Context, client *armresources.DeploymentOperationsClient, subscriptionID string, failed []*armresources.DeploymentOperation, depth int) ([]*armresources.DeploymentOperation, error) {
	leaves := make([]*armresources.DeploymentOperation, 0, len(failed))
	for _, operation := range failed {
		nested, ok := nestedDeploymentOf(subscriptionID, operation)
		if !ok {
			leaves = append(leaves, operation)
			continue
		}
		if depth >= maxNestedDeploymentDepth {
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
		resolved, err := resolveFailedLeafOperations(ctx, client, subscriptionID, nestedFailed, depth+1)
		if err != nil {
			return nil, err
		}
		leaves = append(leaves, resolved...)
	}
	return leaves, nil
}

func failedOperations(operations []*armresources.DeploymentOperation) []*armresources.DeploymentOperation {
	failed := make([]*armresources.DeploymentOperation, 0, len(operations))
	for _, operation := range operations {
		if operation != nil && operation.Properties != nil && ptr.Deref(operation.Properties.ProvisioningState, "") == "Failed" {
			failed = append(failed, operation)
		}
	}
	return failed
}

// isAzureInternalErrorOperation reports whether a Failed operation is a
// transient Azure-internal error worth retrying (InternalServerError status
// or error code). Excludes VaultAlreadyExists and ConflictError which never
// heal on retry.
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

// allAzureInternalErrorOperations reports whether every operation is an
// Azure-internal error. A single non-internal failure makes the deployment
// non-retryable.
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

// failedOperationsSummary renders failed operations for error text and logs.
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

// truncateForError keeps error text single-line and bounded at 200 runes,
// truncating on a rune boundary so a multi-byte character is never split.
func truncateForError(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	const maxLength = 200
	if runes := []rune(s); len(runes) > maxLength {
		return string(runes[:maxLength]) + "..."
	}
	return s
}
