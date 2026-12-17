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
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"k8s.io/utils/ptr"

	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"
	armresourcesfake "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources/fake"
)

// The fixtures below are the failing deployment operations captured in the
// Prow artifacts of the runs cited by ARO-31078 (operation
// 217FF5F637CFF961 &c.); see that ticket's analysis for provenance.

// realFailedVNetOperation is the shape ARM used for the 19 failing VNet
// creates (dev runs 2123158378896166912 and 2123771993948950528): HTTP
// Conflict wrapping an InternalServerError error code.
func realFailedVNetOperation() *armresources.DeploymentOperation {
	return &armresources.DeploymentOperation{
		OperationID: ptr.To("217FF5F637CFF961"),
		Properties: &armresources.DeploymentOperationProperties{
			ProvisioningOperation: to.Ptr(armresources.ProvisioningOperationCreate),
			ProvisioningState:     ptr.To("Failed"),
			StatusCode:            ptr.To("Conflict"),
			StatusMessage: &armresources.StatusMessage{
				Status: ptr.To("Failed"),
				Error: &armresources.ErrorResponse{
					Code:    ptr.To("InternalServerError"),
					Message: ptr.To("An error occurred."),
				},
			},
			TargetResource: &armresources.TargetResource{
				ID:           ptr.To("/subscriptions/fake/resourceGroups/rg-1/providers/Microsoft.Network/virtualNetworks/customer-vnet"),
				ResourceType: ptr.To("Microsoft.Network/virtualNetworks"),
				ResourceName: ptr.To("customer-vnet"),
			},
		},
	}
}

// realFailedKeyVaultOperation is the shape ARM used for the failing Key
// Vault creates (dev runs 2124762017611911168 and 2123458358336819200):
// HTTP InternalServerError with a ResourceDeploymentFailure body.
func realFailedKeyVaultOperation() *armresources.DeploymentOperation {
	return &armresources.DeploymentOperation{
		OperationID: ptr.To("106EA9944A96DDB6"),
		Properties: &armresources.DeploymentOperationProperties{
			ProvisioningOperation: to.Ptr(armresources.ProvisioningOperationCreate),
			ProvisioningState:     ptr.To("Failed"),
			StatusCode:            ptr.To("InternalServerError"),
			StatusMessage: &armresources.StatusMessage{
				Error: &armresources.ErrorResponse{
					Code:    ptr.To("ResourceDeploymentFailure"),
					Message: ptr.To("Encountered internal server error. Diagnostic information: timestamp '20261123T080435Z', tracking id '20ad2b57-4252-49a7-9f99-70fb9b99eff9'."),
				},
			},
			TargetResource: &armresources.TargetResource{
				ResourceType: ptr.To("Microsoft.KeyVault/vaults"),
				ResourceName: ptr.To("cust-kv-cqc7eltmfoa26"),
			},
		},
	}
}

// vaultAlreadyExistsOperation is the ARO-30683 failure family: a conflict a
// resubmission cannot fix.
func vaultAlreadyExistsOperation() *armresources.DeploymentOperation {
	return &armresources.DeploymentOperation{
		Properties: &armresources.DeploymentOperationProperties{
			ProvisioningOperation: to.Ptr(armresources.ProvisioningOperationCreate),
			ProvisioningState:     ptr.To("Failed"),
			StatusCode:            ptr.To("Conflict"),
			StatusMessage: &armresources.StatusMessage{
				Error: &armresources.ErrorResponse{
					Code:    ptr.To("VaultAlreadyExists"),
					Message: ptr.To("The vault name 'cust-kv-wj6q6yhws5nsg' is already in use. Vault names are globally unique."),
				},
			},
			TargetResource: &armresources.TargetResource{
				ResourceType: ptr.To("Microsoft.KeyVault/vaults"),
				ResourceName: ptr.To("cust-kv-wj6q6yhws5nsg"),
			},
		},
	}
}

// keyVaultConflictErrorOperation is the AROSLSRE-2829 failure: a Key Vault
// plane conflict, not an Azure-internal error.
func keyVaultConflictErrorOperation() *armresources.DeploymentOperation {
	return &armresources.DeploymentOperation{
		Properties: &armresources.DeploymentOperationProperties{
			ProvisioningOperation: to.Ptr(armresources.ProvisioningOperationCreate),
			ProvisioningState:     ptr.To("Failed"),
			StatusCode:            ptr.To("Conflict"),
			StatusMessage: &armresources.StatusMessage{
				Error: &armresources.ErrorResponse{
					Code:    ptr.To("ConflictError"),
					Message: ptr.To("A conflict occurred that prevented the operation from completing."),
				},
			},
			TargetResource: &armresources.TargetResource{
				ResourceType: ptr.To("Microsoft.KeyVault/vaults"),
				ResourceName: ptr.To("cust-kv-cff5zqeb4ygbw"),
			},
		},
	}
}

func succeededKeyVaultOperation() *armresources.DeploymentOperation {
	return &armresources.DeploymentOperation{
		Properties: &armresources.DeploymentOperationProperties{
			ProvisioningOperation: to.Ptr(armresources.ProvisioningOperationCreate),
			ProvisioningState:     ptr.To("Succeeded"),
			StatusCode:            ptr.To("OK"),
			TargetResource: &armresources.TargetResource{
				ResourceType: ptr.To("Microsoft.KeyVault/vaults"),
				ResourceName: ptr.To("cust-kv-tykfimhupd5sk"),
			},
		},
	}
}

// failedNestedDeploymentOperation is the wrapper shape ARM reports in a
// parent deployment when one of its bicep modules fails: the operation
// targets the module's nested deployment and carries only a generic
// ResourceDeploymentFailure; the resource that actually failed only shows in
// the nested deployment's own operations.
func failedNestedDeploymentOperation(id, name string) *armresources.DeploymentOperation {
	return &armresources.DeploymentOperation{
		Properties: &armresources.DeploymentOperationProperties{
			ProvisioningOperation: to.Ptr(armresources.ProvisioningOperationCreate),
			ProvisioningState:     ptr.To("Failed"),
			StatusCode:            ptr.To("Conflict"),
			StatusMessage: &armresources.StatusMessage{
				Error: &armresources.ErrorResponse{
					Code:    ptr.To("ResourceDeploymentFailure"),
					Message: ptr.To("The resource write operation failed to complete successfully, because it reached terminal provisioning state 'Failed'."),
				},
			},
			TargetResource: &armresources.TargetResource{
				ID:           ptr.To(id),
				ResourceType: ptr.To("Microsoft.Resources/deployments"),
				ResourceName: ptr.To(name),
			},
		},
	}
}

// failedResourceGroupNestedDeploymentOperation targets a resource-group
// scoped nested deployment in the test subscription, like demo.bicep's
// customerInfra module deployed into the parent's resource group.
func failedResourceGroupNestedDeploymentOperation() *armresources.DeploymentOperation {
	return failedNestedDeploymentOperation("/subscriptions/"+fakeSubscriptionID+"/resourceGroups/rg/providers/Microsoft.Resources/deployments/customerInfra", "customerInfra")
}

// failedSubscriptionNestedDeploymentOperation targets a subscription-scoped
// nested deployment in the test subscription, like demo.bicep's
// managedIdentities module (scope: subscription()).
func failedSubscriptionNestedDeploymentOperation() *armresources.DeploymentOperation {
	return failedNestedDeploymentOperation("/subscriptions/"+fakeSubscriptionID+"/providers/Microsoft.Resources/deployments/mi-rg", "mi-rg")
}

// failedForeignSubscriptionNestedDeploymentOperation targets a nested
// deployment in another subscription, which the test subscription's
// operations client cannot list: it must stay an unexpanded leaf, and a
// failure behind it must not be resubmitted.
func failedForeignSubscriptionNestedDeploymentOperation() *armresources.DeploymentOperation {
	return failedNestedDeploymentOperation("/subscriptions/11111111-1111-1111-1111-111111111111/resourceGroups/rg/providers/Microsoft.Resources/deployments/mod", "mod")
}

func succeededNestedDeploymentOperation() *armresources.DeploymentOperation {
	return &armresources.DeploymentOperation{
		Properties: &armresources.DeploymentOperationProperties{
			ProvisioningOperation: to.Ptr(armresources.ProvisioningOperationCreate),
			ProvisioningState:     ptr.To("Succeeded"),
			StatusCode:            ptr.To("OK"),
			TargetResource: &armresources.TargetResource{
				ID:           ptr.To("/subscriptions/" + fakeSubscriptionID + "/resourceGroups/rg/providers/Microsoft.Resources/deployments/cluster"),
				ResourceType: ptr.To("Microsoft.Resources/deployments"),
				ResourceName: ptr.To("cluster"),
			},
		},
	}
}

func TestIsAzureInternalErrorOperation(t *testing.T) {
	for name, tc := range map[string]struct {
		operation *armresources.DeploymentOperation
		want      bool
	}{
		"vnet create, Conflict wrapping InternalServerError (ARO-31078 V2)": {realFailedVNetOperation(), true},
		"key vault create, InternalServerError (ARO-31078 V1)":              {realFailedKeyVaultOperation(), true},
		"vault already exists (ARO-30683)":                                  {vaultAlreadyExistsOperation(), false},
		"key vault ConflictError (AROSLSRE-2829)":                           {keyVaultConflictErrorOperation(), false},
		"succeeded operation":                                               {succeededKeyVaultOperation(), false},
		"failed without status message": {
			&armresources.DeploymentOperation{Properties: &armresources.DeploymentOperationProperties{
				ProvisioningState: ptr.To("Failed"),
				StatusCode:        ptr.To("Conflict"),
			}}, false,
		},
		"nil properties": {&armresources.DeploymentOperation{OperationID: ptr.To("x")}, false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := isAzureInternalErrorOperation(tc.operation); got != tc.want {
				t.Errorf("isAzureInternalErrorOperation() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAllAzureInternalErrorOperations(t *testing.T) {
	for name, tc := range map[string]struct {
		operations []*armresources.DeploymentOperation
		want       bool
	}{
		"empty":                      {nil, false},
		"single internal error":      {[]*armresources.DeploymentOperation{realFailedVNetOperation()}, true},
		"mixed internal flavors":     {[]*armresources.DeploymentOperation{realFailedVNetOperation(), realFailedKeyVaultOperation()}, true},
		"one fixable conflict ruins": {[]*armresources.DeploymentOperation{realFailedVNetOperation(), vaultAlreadyExistsOperation()}, false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := allAzureInternalErrorOperations(tc.operations); got != tc.want {
				t.Errorf("allAzureInternalErrorOperations() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestFailedOperationsSummary(t *testing.T) {
	summary := failedOperationsSummary([]*armresources.DeploymentOperation{realFailedVNetOperation()})
	for _, want := range []string{
		"Create Microsoft.Network/virtualNetworks/customer-vnet",
		"Conflict/InternalServerError",
		"An error occurred.",
	} {
		if !strings.Contains(summary, want) {
			t.Errorf("failedOperationsSummary() = %q, want it to contain %q", summary, want)
		}
	}
}

// shortTerminalFailureResubmitDelay shrinks the resubmission delay for the
// duration of the test.
func shortTerminalFailureResubmitDelay(t *testing.T) {
	original := terminalFailureResubmitDelay
	terminalFailureResubmitDelay = time.Millisecond
	t.Cleanup(func() { terminalFailureResubmitDelay = original })
}

// newFakeDeploymentClients builds deployments and deployment-operations
// clients against azfake servers, reusing the E2E client options that matter
// (the attempt tracker policy and fast SDK retries). getProvisioningState
// drives the fake deployments Get. operations is asked for the operations of
// every listed deployment — including nested deployments resolved while
// classifying a failure — so tests can serve different operations per
// deployment by switching on the deployment name.
func newFakeDeploymentClients(t *testing.T,
	begin func(ctx context.Context, resourceGroupName string, deploymentName string, parameters armresources.Deployment, options *armresources.DeploymentsClientBeginCreateOrUpdateOptions) (resp azfake.PollerResponder[armresources.DeploymentsClientCreateOrUpdateResponse], errResp azfake.ErrorResponder),
	getProvisioningState func() armresources.ProvisioningState,
	operations func(resourceGroupName, deploymentName string) []*armresources.DeploymentOperation,
) (*armresources.DeploymentsClient, *armresources.DeploymentOperationsClient) {
	t.Helper()
	deploymentsServer := &armresourcesfake.DeploymentsServer{
		BeginCreateOrUpdate: begin,
		Get: func(ctx context.Context, resourceGroupName string, deploymentName string, options *armresources.DeploymentsClientGetOptions) (resp azfake.Responder[armresources.DeploymentsClientGetResponse], errResp azfake.ErrorResponder) {
			resp.SetResponse(http.StatusOK, armresources.DeploymentsClientGetResponse{
				DeploymentExtended: armresources.DeploymentExtended{
					Name:       to.Ptr(deploymentName),
					Properties: &armresources.DeploymentPropertiesExtended{ProvisioningState: to.Ptr(getProvisioningState())},
				},
			}, nil)
			return
		},
	}
	operationsServer := &armresourcesfake.DeploymentOperationsServer{
		NewListPager: func(resourceGroupName string, deploymentName string, options *armresources.DeploymentOperationsClientListOptions) (resp azfake.PagerResponder[armresources.DeploymentOperationsClientListResponse]) {
			resp.AddPage(http.StatusOK, armresources.DeploymentOperationsClientListResponse{
				DeploymentOperationsListResult: armresources.DeploymentOperationsListResult{Value: operations(resourceGroupName, deploymentName)},
			}, nil)
			return
		},
		NewListAtSubscriptionScopePager: func(deploymentName string, options *armresources.DeploymentOperationsClientListAtSubscriptionScopeOptions) (resp azfake.PagerResponder[armresources.DeploymentOperationsClientListAtSubscriptionScopeResponse]) {
			resp.AddPage(http.StatusOK, armresources.DeploymentOperationsClientListAtSubscriptionScopeResponse{
				DeploymentOperationsListResult: armresources.DeploymentOperationsListResult{Value: operations("", deploymentName)},
			}, nil)
			return
		},
	}
	deploymentsClient, err := armresources.NewDeploymentsClient(fakeSubscriptionID, &azfake.TokenCredential{}, fakeClientOptions(armresourcesfake.NewDeploymentsServerTransport(deploymentsServer)))
	if err != nil {
		t.Fatalf("failed to create fake deployments client: %v", err)
	}
	operationsClient, err := armresources.NewDeploymentOperationsClient(fakeSubscriptionID, &azfake.TokenCredential{}, fakeClientOptions(armresourcesfake.NewDeploymentOperationsServerTransport(operationsServer)))
	if err != nil {
		t.Fatalf("failed to create fake deployment operations client: %v", err)
	}
	return deploymentsClient, operationsClient
}

// submitThroughRetry wires the fake clients into submitDeploymentWithRetry
// the way CreateBicepTemplateAndWait does for resource-group-scoped
// deployments.
func submitThroughRetry(ctx context.Context, deploymentsClient *armresources.DeploymentsClient, operationsClient *armresources.DeploymentOperationsClient, resubmitOnAzureInternalError bool) (armresources.DeploymentsClientCreateOrUpdateResponse, error) {
	// The azfake transports track poller responders by request path and
	// never forget one that a polled terminal error exhausted, so a re-PUT
	// of the same deployment name would reuse the spent responder instead
	// of consulting the fake server again. Giving each submission its own
	// deployment name sidesteps the fake's tracker; ARM itself accepts
	// re-PUTs of a failed deployment name, which beginDeploymentWithResubmit
	// already relies on.
	attempt := 0
	return submitDeploymentWithRetry(ctx, `"dep" in resourcegroup="rg"`, resubmitOnAzureInternalError,
		func(ctx context.Context) (*runtime.Poller[armresources.DeploymentsClientCreateOrUpdateResponse], error) {
			attempt++
			return deploymentsClient.BeginCreateOrUpdate(ctx, "rg", fmt.Sprintf("dep-%d", attempt), armresources.Deployment{}, nil)
		},
		func(ctx context.Context) (string, error) { return "Failed", nil },
		func(ctx context.Context) ([]*armresources.DeploymentOperation, error) {
			return failedResourceGroupDeploymentOperations(ctx, operationsClient, fakeSubscriptionID, "rg", "dep")
		},
	)
}

func TestSubmitDeploymentWithRetryResubmitsAfterAzureInternalError(t *testing.T) {
	shortTerminalFailureResubmitDelay(t)

	beginCalls := 0
	deploymentsClient, operationsClient := newFakeDeploymentClients(t,
		func(ctx context.Context, resourceGroupName string, deploymentName string, parameters armresources.Deployment, options *armresources.DeploymentsClientBeginCreateOrUpdateOptions) (resp azfake.PollerResponder[armresources.DeploymentsClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
			beginCalls++
			if beginCalls == 1 {
				// The terminal failure shape from ARO-31078: the
				// deployment is accepted, then fails while polling, and
				// its only failed operation is an Azure-internal error.
				resp.AddNonTerminalResponse(http.StatusOK, nil)
				resp.SetTerminalError(http.StatusOK, "DeploymentFailed")
			} else {
				resp.AddNonTerminalResponse(http.StatusOK, nil)
				resp.SetTerminalResponse(http.StatusOK, armresources.DeploymentsClientCreateOrUpdateResponse{
					DeploymentExtended: armresources.DeploymentExtended{
						Name:       to.Ptr(deploymentName),
						Properties: &armresources.DeploymentPropertiesExtended{ProvisioningState: to.Ptr(armresources.ProvisioningStateSucceeded)},
					},
				}, nil)
			}
			return
		},
		func() armresources.ProvisioningState { return armresources.ProvisioningStateFailed },
		func(resourceGroupName, deploymentName string) []*armresources.DeploymentOperation {
			return []*armresources.DeploymentOperation{realFailedVNetOperation()}
		},
	)

	deployment, err := submitThroughRetry(context.Background(), deploymentsClient, operationsClient, true)
	if err != nil {
		t.Fatalf("submitDeploymentWithRetry() unexpected error: %v", err)
	}
	// The resubmission is the attempt that succeeded, so its deployment
	// (named dep-2 by the per-attempt naming above) is what comes back.
	if ptr.Deref(deployment.Name, "") != "dep-2" {
		t.Errorf("submitDeploymentWithRetry() = %+v, want the deployment from the resubmission", deployment)
	}
	if beginCalls != 2 {
		t.Errorf("deployment submitted %d times, want 2 (initial submission + 1 resubmission)", beginCalls)
	}
}

// TestSubmitDeploymentWithRetryDisabledDoesNotResubmit covers call sites that
// did not opt into resubmission (managed identity deployments, integration
// setup): even a terminal failure whose operations are all Azure-internal
// errors is returned as-is, enriched with the failed operations, without any
// resubmission.
func TestSubmitDeploymentWithRetryDisabledDoesNotResubmit(t *testing.T) {
	beginCalls := 0
	deploymentsClient, operationsClient := newFakeDeploymentClients(t,
		func(ctx context.Context, resourceGroupName string, deploymentName string, parameters armresources.Deployment, options *armresources.DeploymentsClientBeginCreateOrUpdateOptions) (resp azfake.PollerResponder[armresources.DeploymentsClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
			beginCalls++
			resp.AddNonTerminalResponse(http.StatusOK, nil)
			resp.SetTerminalError(http.StatusOK, "DeploymentFailed")
			return
		},
		func() armresources.ProvisioningState { return armresources.ProvisioningStateFailed },
		func(resourceGroupName, deploymentName string) []*armresources.DeploymentOperation {
			return []*armresources.DeploymentOperation{realFailedVNetOperation()}
		},
	)

	_, err := submitThroughRetry(context.Background(), deploymentsClient, operationsClient, false)
	if err == nil {
		t.Fatal("submitDeploymentWithRetry() = nil error, want the deployment failure")
	}
	if beginCalls != 1 {
		t.Errorf("deployment submitted %d times, want 1 (resubmission is opt-in; a call site that did not enable it must not have its failure masked)", beginCalls)
	}
	for _, want := range []string{
		`failed waiting for deployment "dep" in resourcegroup="rg" to finish`,
		"Microsoft.Network/virtualNetworks/customer-vnet",
		"InternalServerError",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("submitDeploymentWithRetry() error = %q, want it to contain %q", err.Error(), want)
		}
	}
}

func TestSubmitDeploymentWithRetryDoesNotResubmitFixableConflicts(t *testing.T) {
	shortTerminalFailureResubmitDelay(t)

	beginCalls := 0
	deploymentsClient, operationsClient := newFakeDeploymentClients(t,
		func(ctx context.Context, resourceGroupName string, deploymentName string, parameters armresources.Deployment, options *armresources.DeploymentsClientBeginCreateOrUpdateOptions) (resp azfake.PollerResponder[armresources.DeploymentsClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
			beginCalls++
			resp.AddNonTerminalResponse(http.StatusOK, nil)
			resp.SetTerminalError(http.StatusOK, "DeploymentFailed")
			return
		},
		func() armresources.ProvisioningState { return armresources.ProvisioningStateFailed },
		func(resourceGroupName, deploymentName string) []*armresources.DeploymentOperation {
			return []*armresources.DeploymentOperation{vaultAlreadyExistsOperation()}
		},
	)

	_, err := submitThroughRetry(context.Background(), deploymentsClient, operationsClient, true)
	if err == nil {
		t.Fatal("submitDeploymentWithRetry() = nil error, want the deployment failure")
	}
	if beginCalls != 1 {
		t.Errorf("deployment submitted %d times, want 1 (a fixable conflict must not be resubmitted)", beginCalls)
	}
	for _, want := range []string{
		`failed waiting for deployment "dep" in resourcegroup="rg" to finish`,
		"Microsoft.KeyVault/vaults/cust-kv-wj6q6yhws5nsg",
		"VaultAlreadyExists",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("submitDeploymentWithRetry() error = %q, want it to contain %q", err.Error(), want)
		}
	}
}

func TestSubmitDeploymentWithRetryGivesUpAfterBoundedResubmissions(t *testing.T) {
	shortTerminalFailureResubmitDelay(t)

	beginCalls := 0
	deploymentsClient, operationsClient := newFakeDeploymentClients(t,
		func(ctx context.Context, resourceGroupName string, deploymentName string, parameters armresources.Deployment, options *armresources.DeploymentsClientBeginCreateOrUpdateOptions) (resp azfake.PollerResponder[armresources.DeploymentsClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
			beginCalls++
			resp.AddNonTerminalResponse(http.StatusOK, nil)
			resp.SetTerminalError(http.StatusOK, "DeploymentFailed")
			return
		},
		func() armresources.ProvisioningState { return armresources.ProvisioningStateFailed },
		func(resourceGroupName, deploymentName string) []*armresources.DeploymentOperation {
			return []*armresources.DeploymentOperation{realFailedKeyVaultOperation()}
		},
	)

	_, err := submitThroughRetry(context.Background(), deploymentsClient, operationsClient, true)
	if err == nil {
		t.Fatal("submitDeploymentWithRetry() = nil error, want the deployment failure")
	}
	if want := 1 + maxTerminalFailureResubmissions; beginCalls != want {
		t.Errorf("deployment submitted %d times, want %d (initial submission + %d resubmissions)", beginCalls, want, maxTerminalFailureResubmissions)
	}
	if !strings.Contains(err.Error(), "after 2 resubmissions") {
		t.Errorf("submitDeploymentWithRetry() error = %q, want it to mention giving up after 2 resubmissions", err.Error())
	}
}

// TestSubmitDeploymentWithRetryDoesNotResubmitWhileDeploymentStillRunning
// covers a wait that fails without the deployment reaching a terminal Failed
// state: PollUntilDone also returns polling and transport errors while the
// deployment is still running, and re-submitting it would only collide with
// it (DeploymentActive), replacing the wait error with a creation conflict.
func TestSubmitDeploymentWithRetryDoesNotResubmitWhileDeploymentStillRunning(t *testing.T) {
	shortTerminalFailureResubmitDelay(t)

	beginCalls := 0
	deploymentsClient, operationsClient := newFakeDeploymentClients(t,
		func(ctx context.Context, resourceGroupName string, deploymentName string, parameters armresources.Deployment, options *armresources.DeploymentsClientBeginCreateOrUpdateOptions) (resp azfake.PollerResponder[armresources.DeploymentsClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
			beginCalls++
			resp.AddNonTerminalResponse(http.StatusOK, nil)
			resp.SetTerminalError(http.StatusInternalServerError, "InternalServerError")
			return
		},
		func() armresources.ProvisioningState { return armresources.ProvisioningStateRunning },
		func(resourceGroupName, deploymentName string) []*armresources.DeploymentOperation {
			return []*armresources.DeploymentOperation{realFailedVNetOperation()}
		},
	)

	attempt := 0
	_, err := submitDeploymentWithRetry(context.Background(), `"dep" in resourcegroup="rg"`, true,
		func(ctx context.Context) (*runtime.Poller[armresources.DeploymentsClientCreateOrUpdateResponse], error) {
			attempt++
			return deploymentsClient.BeginCreateOrUpdate(ctx, "rg", fmt.Sprintf("dep-%d", attempt), armresources.Deployment{}, nil)
		},
		// Wired the way CreateBicepTemplateAndWait wires it, through the
		// deployments client's Get, which reports the deployment as still
		// running.
		func(ctx context.Context) (string, error) {
			resp, err := deploymentsClient.Get(ctx, "rg", "dep", nil)
			if err != nil {
				return "", err
			}
			return deploymentProvisioningState(&resp.DeploymentExtended), nil
		},
		func(ctx context.Context) ([]*armresources.DeploymentOperation, error) {
			return failedResourceGroupDeploymentOperations(ctx, operationsClient, fakeSubscriptionID, "rg", "dep")
		},
	)
	if err == nil {
		t.Fatal("submitDeploymentWithRetry() = nil error, want the wait failure")
	}
	if beginCalls != 1 {
		t.Errorf("deployment submitted %d times, want 1 (a deployment that did not terminally fail must not be resubmitted)", beginCalls)
	}
	if want := `failed waiting for deployment "dep" in resourcegroup="rg" to finish`; !strings.Contains(err.Error(), want) {
		t.Errorf("submitDeploymentWithRetry() error = %q, want it to keep the wait error %q", err.Error(), want)
	}
	if want := `(deployment provisioning state is "Running")`; !strings.Contains(err.Error(), want) {
		t.Errorf("submitDeploymentWithRetry() error = %q, want it to name the observed provisioning state", err.Error())
	}
	if unwanted := "failed creating deployment"; strings.Contains(err.Error(), unwanted) {
		t.Errorf("submitDeploymentWithRetry() error = %q, want the wait error preserved, not replaced by %q", err.Error(), unwanted)
	}
}

// TestSubmitDeploymentWithRetryResubmitsAfterAzureInternalErrorInNestedDeployment
// covers a bicep module failing with an Azure-internal error: the parent
// deployment only reports a generic wrapper for the nested deployment, and
// the resubmission decision must come from the nested deployment's own
// failed operations.
func TestSubmitDeploymentWithRetryResubmitsAfterAzureInternalErrorInNestedDeployment(t *testing.T) {
	shortTerminalFailureResubmitDelay(t)

	beginCalls := 0
	deploymentsClient, operationsClient := newFakeDeploymentClients(t,
		func(ctx context.Context, resourceGroupName string, deploymentName string, parameters armresources.Deployment, options *armresources.DeploymentsClientBeginCreateOrUpdateOptions) (resp azfake.PollerResponder[armresources.DeploymentsClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
			beginCalls++
			if beginCalls == 1 {
				resp.AddNonTerminalResponse(http.StatusOK, nil)
				resp.SetTerminalError(http.StatusOK, "DeploymentFailed")
			} else {
				resp.AddNonTerminalResponse(http.StatusOK, nil)
				resp.SetTerminalResponse(http.StatusOK, armresources.DeploymentsClientCreateOrUpdateResponse{
					DeploymentExtended: armresources.DeploymentExtended{
						Name:       to.Ptr(deploymentName),
						Properties: &armresources.DeploymentPropertiesExtended{ProvisioningState: to.Ptr(armresources.ProvisioningStateSucceeded)},
					},
				}, nil)
			}
			return
		},
		func() armresources.ProvisioningState { return armresources.ProvisioningStateFailed },
		func(resourceGroupName, deploymentName string) []*armresources.DeploymentOperation {
			switch deploymentName {
			case "dep":
				// The module that failed, and one that did not.
				return []*armresources.DeploymentOperation{succeededNestedDeploymentOperation(), failedResourceGroupNestedDeploymentOperation()}
			case "customerInfra":
				return []*armresources.DeploymentOperation{realFailedVNetOperation()}
			default:
				return nil
			}
		},
	)

	deployment, err := submitThroughRetry(context.Background(), deploymentsClient, operationsClient, true)
	if err != nil {
		t.Fatalf("submitDeploymentWithRetry() unexpected error: %v", err)
	}
	if ptr.Deref(deployment.Name, "") != "dep-2" {
		t.Errorf("submitDeploymentWithRetry() = %+v, want the deployment from the resubmission", deployment)
	}
	if beginCalls != 2 {
		t.Errorf("deployment submitted %d times, want 2 (initial submission + 1 resubmission)", beginCalls)
	}
}

// TestSubmitDeploymentWithRetryDoesNotResubmitFixableConflictInNestedDeployment
// checks that a fixable conflict behind a nested deployment is not
// resubmitted, and that the failure names the leaf resource, not just the
// module.
func TestSubmitDeploymentWithRetryDoesNotResubmitFixableConflictInNestedDeployment(t *testing.T) {
	shortTerminalFailureResubmitDelay(t)

	beginCalls := 0
	deploymentsClient, operationsClient := newFakeDeploymentClients(t,
		func(ctx context.Context, resourceGroupName string, deploymentName string, parameters armresources.Deployment, options *armresources.DeploymentsClientBeginCreateOrUpdateOptions) (resp azfake.PollerResponder[armresources.DeploymentsClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
			beginCalls++
			resp.AddNonTerminalResponse(http.StatusOK, nil)
			resp.SetTerminalError(http.StatusOK, "DeploymentFailed")
			return
		},
		func() armresources.ProvisioningState { return armresources.ProvisioningStateFailed },
		func(resourceGroupName, deploymentName string) []*armresources.DeploymentOperation {
			switch deploymentName {
			case "dep":
				return []*armresources.DeploymentOperation{failedResourceGroupNestedDeploymentOperation()}
			case "customerInfra":
				return []*armresources.DeploymentOperation{vaultAlreadyExistsOperation()}
			default:
				return nil
			}
		},
	)

	_, err := submitThroughRetry(context.Background(), deploymentsClient, operationsClient, true)
	if err == nil {
		t.Fatal("submitDeploymentWithRetry() = nil error, want the deployment failure")
	}
	if beginCalls != 1 {
		t.Errorf("deployment submitted %d times, want 1 (a fixable conflict behind a nested deployment must not be resubmitted)", beginCalls)
	}
	for _, want := range []string{
		`failed waiting for deployment "dep" in resourcegroup="rg" to finish`,
		"Microsoft.KeyVault/vaults/cust-kv-wj6q6yhws5nsg",
		"VaultAlreadyExists",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("submitDeploymentWithRetry() error = %q, want it to contain %q", err.Error(), want)
		}
	}
}

// TestSubmitDeploymentWithRetryResubmitsAfterAzureInternalErrorInSubscriptionScopedNestedDeployment
// covers a subscription-scoped nested deployment (demo.bicep's
// managedIdentities module) failing with an Azure-internal error.
func TestSubmitDeploymentWithRetryResubmitsAfterAzureInternalErrorInSubscriptionScopedNestedDeployment(t *testing.T) {
	shortTerminalFailureResubmitDelay(t)

	beginCalls := 0
	deploymentsClient, operationsClient := newFakeDeploymentClients(t,
		func(ctx context.Context, resourceGroupName string, deploymentName string, parameters armresources.Deployment, options *armresources.DeploymentsClientBeginCreateOrUpdateOptions) (resp azfake.PollerResponder[armresources.DeploymentsClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
			beginCalls++
			if beginCalls == 1 {
				resp.AddNonTerminalResponse(http.StatusOK, nil)
				resp.SetTerminalError(http.StatusOK, "DeploymentFailed")
			} else {
				resp.AddNonTerminalResponse(http.StatusOK, nil)
				resp.SetTerminalResponse(http.StatusOK, armresources.DeploymentsClientCreateOrUpdateResponse{
					DeploymentExtended: armresources.DeploymentExtended{
						Name:       to.Ptr(deploymentName),
						Properties: &armresources.DeploymentPropertiesExtended{ProvisioningState: to.Ptr(armresources.ProvisioningStateSucceeded)},
					},
				}, nil)
			}
			return
		},
		func() armresources.ProvisioningState { return armresources.ProvisioningStateFailed },
		func(resourceGroupName, deploymentName string) []*armresources.DeploymentOperation {
			switch deploymentName {
			case "dep":
				return []*armresources.DeploymentOperation{failedSubscriptionNestedDeploymentOperation()}
			case "mi-rg":
				return []*armresources.DeploymentOperation{realFailedKeyVaultOperation()}
			default:
				return nil
			}
		},
	)

	_, err := submitThroughRetry(context.Background(), deploymentsClient, operationsClient, true)
	if err != nil {
		t.Fatalf("submitDeploymentWithRetry() unexpected error: %v", err)
	}
	if beginCalls != 2 {
		t.Errorf("deployment submitted %d times, want 2 (initial submission + 1 resubmission)", beginCalls)
	}
}

// TestSubmitDeploymentWithRetryDoesNotResubmitNestedDeploymentInAnotherSubscription
// checks that a nested deployment in a subscription the operations client
// cannot list is not expanded: the wrapper stays a leaf, classifies as
// non-internal, and is not resubmitted.
func TestSubmitDeploymentWithRetryDoesNotResubmitNestedDeploymentInAnotherSubscription(t *testing.T) {
	shortTerminalFailureResubmitDelay(t)

	beginCalls := 0
	deploymentsClient, operationsClient := newFakeDeploymentClients(t,
		func(ctx context.Context, resourceGroupName string, deploymentName string, parameters armresources.Deployment, options *armresources.DeploymentsClientBeginCreateOrUpdateOptions) (resp azfake.PollerResponder[armresources.DeploymentsClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
			beginCalls++
			resp.AddNonTerminalResponse(http.StatusOK, nil)
			resp.SetTerminalError(http.StatusOK, "DeploymentFailed")
			return
		},
		func() armresources.ProvisioningState { return armresources.ProvisioningStateFailed },
		func(resourceGroupName, deploymentName string) []*armresources.DeploymentOperation {
			if deploymentName != "dep" {
				t.Errorf("operations of deployment %q listed, want only the parent deployment's (the nested deployment is in another subscription)", deploymentName)
			}
			return []*armresources.DeploymentOperation{failedForeignSubscriptionNestedDeploymentOperation()}
		},
	)

	_, err := submitThroughRetry(context.Background(), deploymentsClient, operationsClient, true)
	if err == nil {
		t.Fatal("submitDeploymentWithRetry() = nil error, want the deployment failure")
	}
	if beginCalls != 1 {
		t.Errorf("deployment submitted %d times, want 1 (a failure behind a foreign-subscription nested deployment must not be resubmitted)", beginCalls)
	}
	if want := "Microsoft.Resources/deployments/mod"; !strings.Contains(err.Error(), want) {
		t.Errorf("submitDeploymentWithRetry() error = %q, want it to contain %q", err.Error(), want)
	}
}

// TestResolveFailedLeafOperationsKeepsUnexplainedNestedDeploymentFailure
// checks that a nested deployment that failed without any failed operation
// of its own (a validation or cancellation failure) is kept as a leaf, so
// the failure is not lost and is not resubmitted.
func TestResolveFailedLeafOperationsKeepsUnexplainedNestedDeploymentFailure(t *testing.T) {
	_, operationsClient := newFakeDeploymentClients(t,
		nil,
		func() armresources.ProvisioningState { return armresources.ProvisioningStateFailed },
		func(resourceGroupName, deploymentName string) []*armresources.DeploymentOperation {
			switch deploymentName {
			case "dep":
				return []*armresources.DeploymentOperation{failedResourceGroupNestedDeploymentOperation()}
			case "customerInfra":
				return []*armresources.DeploymentOperation{succeededKeyVaultOperation()}
			default:
				return nil
			}
		},
	)

	leaves, err := failedResourceGroupDeploymentOperations(context.Background(), operationsClient, fakeSubscriptionID, "rg", "dep")
	if err != nil {
		t.Fatalf("failedResourceGroupDeploymentOperations() unexpected error: %v", err)
	}
	if len(leaves) != 1 {
		t.Fatalf("failedResourceGroupDeploymentOperations() = %d leaves, want 1 (the unexplained nested deployment failure)", len(leaves))
	}
	if allAzureInternalErrorOperations(leaves) {
		t.Error("allAzureInternalErrorOperations() = true, want false (an unexplained nested deployment failure is not an Azure-internal error)")
	}
}

// TestResolveFailedLeafOperationsBoundsSelfReferentialDeployment checks the
// recursion bound: a deployment whose failed operations point back at itself
// must not be expanded forever. At maxNestedDeploymentDepth the generic
// wrapper is kept as a leaf, so the failure stays visible and non-retryable.
func TestResolveFailedLeafOperationsBoundsSelfReferentialDeployment(t *testing.T) {
	listCalls := 0
	_, operationsClient := newFakeDeploymentClients(t,
		nil,
		func() armresources.ProvisioningState { return armresources.ProvisioningStateFailed },
		func(resourceGroupName, deploymentName string) []*armresources.DeploymentOperation {
			listCalls++
			// Every listing, the deployment's own included, reports one
			// failed operation that targets the same deployment again.
			return []*armresources.DeploymentOperation{
				failedNestedDeploymentOperation("/subscriptions/"+fakeSubscriptionID+"/resourceGroups/rg/providers/Microsoft.Resources/deployments/dep", "dep"),
			}
		},
	)

	leaves, err := failedResourceGroupDeploymentOperations(context.Background(), operationsClient, fakeSubscriptionID, "rg", "dep")
	if err != nil {
		t.Fatalf("failedResourceGroupDeploymentOperations() unexpected error: %v", err)
	}
	if len(leaves) != 1 {
		t.Fatalf("failedResourceGroupDeploymentOperations() = %d leaves, want 1 (the unexpandable wrapper)", len(leaves))
	}
	if allAzureInternalErrorOperations(leaves) {
		t.Error("allAzureInternalErrorOperations() = true, want false (a wrapper kept at the depth bound is not an Azure-internal error)")
	}
	if want := maxNestedDeploymentDepth + 1; listCalls != want {
		t.Errorf("operations listed %d times, want %d (the initial listing plus one per level down to maxNestedDeploymentDepth)", listCalls, want)
	}
}

// TestSubmitDeploymentWithRetryKeepsClassificationErrorsUnwrapgable checks
// that when classifying a wait failure fails — reading the deployment's
// provisioning state or listing its failed operations — both the wait error
// and the classification error are wrapped with %w, so errors.Is can reach
// either through the returned chain. Nothing is resubmitted, so a
// classification failure cannot mask the wait failure.
func TestSubmitDeploymentWithRetryKeepsClassificationErrorsUnwrapgable(t *testing.T) {
	errStateRead := errors.New("the deployments client is unavailable")
	errListing := errors.New("the operations client is unavailable")

	for name, tc := range map[string]struct {
		getProvisioningState func(context.Context) (string, error)
		listFailedOperations func(context.Context) ([]*armresources.DeploymentOperation, error)
		wantErr              error
	}{
		"reading the provisioning state fails": {
			getProvisioningState: func(context.Context) (string, error) { return "", errStateRead },
			listFailedOperations: func(context.Context) ([]*armresources.DeploymentOperation, error) {
				t.Error("failed operations listed, want classification to stop at the failed state read")
				return nil, nil
			},
			wantErr: errStateRead,
		},
		"listing the failed operations fails": {
			getProvisioningState: func(context.Context) (string, error) {
				return string(armresources.ProvisioningStateFailed), nil
			},
			listFailedOperations: func(context.Context) ([]*armresources.DeploymentOperation, error) { return nil, errListing },
			wantErr:              errListing,
		},
	} {
		t.Run(name, func(t *testing.T) {
			beginCalls := 0
			deploymentsClient, _ := newFakeDeploymentClients(t,
				func(ctx context.Context, resourceGroupName string, deploymentName string, parameters armresources.Deployment, options *armresources.DeploymentsClientBeginCreateOrUpdateOptions) (resp azfake.PollerResponder[armresources.DeploymentsClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
					beginCalls++
					resp.AddNonTerminalResponse(http.StatusOK, nil)
					resp.SetTerminalError(http.StatusOK, "DeploymentFailed")
					return
				},
				func() armresources.ProvisioningState { return armresources.ProvisioningStateFailed },
				func(resourceGroupName, deploymentName string) []*armresources.DeploymentOperation { return nil },
			)

			attempt := 0
			_, err := submitDeploymentWithRetry(context.Background(), `"dep" in resourcegroup="rg"`, true,
				func(ctx context.Context) (*runtime.Poller[armresources.DeploymentsClientCreateOrUpdateResponse], error) {
					attempt++
					return deploymentsClient.BeginCreateOrUpdate(ctx, "rg", fmt.Sprintf("dep-%d", attempt), armresources.Deployment{}, nil)
				},
				tc.getProvisioningState,
				tc.listFailedOperations,
			)
			if err == nil {
				t.Fatal("submitDeploymentWithRetry() = nil error, want the wait failure")
			}
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("errors.Is() = false for the classification error, want it unwrappable from %q", err)
			}
			if want := `failed waiting for deployment "dep" in resourcegroup="rg" to finish`; !strings.Contains(err.Error(), want) {
				t.Errorf("submitDeploymentWithRetry() error = %q, want it to keep the wait error %q", err.Error(), want)
			}
			if beginCalls != 1 {
				t.Errorf("deployment submitted %d times, want 1 (a classification failure must not be resubmitted past)", beginCalls)
			}
		})
	}
}

// TestTruncateForError covers the truncation contract: error text stays
// single-line, bounded, and valid UTF-8, with the cut on a rune boundary so
// a multi-byte character is never split.
func TestTruncateForError(t *testing.T) {
	for name, tc := range map[string]struct {
		message string
		want    string
	}{
		"short message is unchanged":          {"An error occurred.", "An error occurred."},
		"newlines collapse to a single line":  {"line one\nline two", "line one line two"},
		"message at the limit is kept":        {strings.Repeat("a", 200), strings.Repeat("a", 200)},
		"ASCII message past the limit is cut": {strings.Repeat("a", 201), strings.Repeat("a", 200) + "..."},
		"multi-byte message is cut on a rune boundary": {
			strings.Repeat("€", 201),
			strings.Repeat("€", 200) + "...",
		},
		"multi-byte tail is never split": {
			strings.Repeat("a", 199) + "éé",
			strings.Repeat("a", 199) + "é" + "...",
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := truncateForError(tc.message)
			if got != tc.want {
				t.Errorf("truncateForError() = %q, want %q", got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Errorf("truncateForError() = %q, want valid UTF-8 (a cut must never split a rune)", got)
			}
		})
	}
}
