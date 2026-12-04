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
	"net/http"
	"strings"
	"testing"
	"time"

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
// (the attempt tracker policy and fast SDK retries).
func newFakeDeploymentClients(t *testing.T,
	begin func(ctx context.Context, resourceGroupName string, deploymentName string, parameters armresources.Deployment, options *armresources.DeploymentsClientBeginCreateOrUpdateOptions) (resp azfake.PollerResponder[armresources.DeploymentsClientCreateOrUpdateResponse], errResp azfake.ErrorResponder),
	operations func() []*armresources.DeploymentOperation,
) (*armresources.DeploymentsClient, *armresources.DeploymentOperationsClient) {
	t.Helper()
	deploymentsServer := &armresourcesfake.DeploymentsServer{
		BeginCreateOrUpdate: begin,
		Get: func(ctx context.Context, resourceGroupName string, deploymentName string, options *armresources.DeploymentsClientGetOptions) (resp azfake.Responder[armresources.DeploymentsClientGetResponse], errResp azfake.ErrorResponder) {
			resp.SetResponse(http.StatusOK, armresources.DeploymentsClientGetResponse{
				DeploymentExtended: armresources.DeploymentExtended{
					Name:       to.Ptr(deploymentName),
					Properties: &armresources.DeploymentPropertiesExtended{ProvisioningState: to.Ptr(armresources.ProvisioningStateFailed)},
				},
			}, nil)
			return
		},
	}
	operationsServer := &armresourcesfake.DeploymentOperationsServer{
		NewListPager: func(resourceGroupName string, deploymentName string, options *armresources.DeploymentOperationsClientListOptions) (resp azfake.PagerResponder[armresources.DeploymentOperationsClientListResponse]) {
			resp.AddPage(http.StatusOK, armresources.DeploymentOperationsClientListResponse{
				DeploymentOperationsListResult: armresources.DeploymentOperationsListResult{Value: operations()},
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
func submitThroughRetry(ctx context.Context, deploymentsClient *armresources.DeploymentsClient, operationsClient *armresources.DeploymentOperationsClient) (armresources.DeploymentsClientCreateOrUpdateResponse, error) {
	// The azfake transports track poller responders by request path and
	// never forget one that a polled terminal error exhausted, so a re-PUT
	// of the same deployment name would reuse the spent responder instead
	// of consulting the fake server again. Giving each submission its own
	// deployment name sidesteps the fake's tracker; ARM itself accepts
	// re-PUTs of a failed deployment name, which beginDeploymentWithResubmit
	// already relies on.
	attempt := 0
	return submitDeploymentWithRetry(ctx, `"dep" in resourcegroup="rg"`,
		func(ctx context.Context) (*runtime.Poller[armresources.DeploymentsClientCreateOrUpdateResponse], error) {
			attempt++
			return deploymentsClient.BeginCreateOrUpdate(ctx, "rg", fmt.Sprintf("dep-%d", attempt), armresources.Deployment{}, nil)
		},
		func(ctx context.Context) (string, error) { return "Failed", nil },
		func(ctx context.Context) ([]*armresources.DeploymentOperation, error) {
			return failedResourceGroupDeploymentOperations(ctx, operationsClient, "rg", "dep")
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
		func() []*armresources.DeploymentOperation {
			return []*armresources.DeploymentOperation{realFailedVNetOperation()}
		},
	)

	deployment, err := submitThroughRetry(context.Background(), deploymentsClient, operationsClient)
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
		func() []*armresources.DeploymentOperation {
			return []*armresources.DeploymentOperation{vaultAlreadyExistsOperation()}
		},
	)

	_, err := submitThroughRetry(context.Background(), deploymentsClient, operationsClient)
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
		func() []*armresources.DeploymentOperation {
			return []*armresources.DeploymentOperation{realFailedKeyVaultOperation()}
		},
	)

	_, err := submitThroughRetry(context.Background(), deploymentsClient, operationsClient)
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
