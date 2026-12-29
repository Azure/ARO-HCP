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

package e2e

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeploymentstacks/v2"
)

// Generic, resource-agnostic plumbing for the Azure Deployment Stack learning tests,
// at resource-group scope. These helpers add the context timeout, begin+poll boilerplate, and
// surface begin/poll errors; they bake no behavior. The caller builds the DeploymentStack
// (template, DenySettings, ActionOnUnmanage, BypassStackOutOfSyncError) and passes the SDK
// options struct through (nil for defaults), so every choice is explicit at the call site.
// Anything resource-specific (building the NSG, its template, snapshots) is built per test.

const (
	// azureDeploymentStackApplyTimeout bounds the total wall-clock for a create-or-update plus
	// polling the long-running operation to a terminal state.
	azureDeploymentStackApplyTimeout = 15 * time.Minute
	// azureDeploymentStackDeleteTimeout bounds the total wall-clock for a delete plus polling
	// the long-running operation to completion.
	azureDeploymentStackDeleteTimeout = 15 * time.Minute
	// azureDeploymentStackPollFrequency is how often the Azure Go SDK poller checks the long-running
	// operation's status while waiting for it to reach a terminal state.
	azureDeploymentStackPollFrequency = 10 * time.Second
)

// createOrUpdateAzureDeploymentStackAtResourceGroup creates or updates an Azure Deployment Stack at
// resource-group scope and polls to terminal state. opts is passed through to the SDK and may
// be nil (defaults). It returns the resulting stack (for managed-resource inspection) and any
// error; begin and poll errors are both surfaced so callers can assert on expected failures.
func createOrUpdateAzureDeploymentStackAtResourceGroup(ctx context.Context, client *armdeploymentstacks.Client, rgName string, azureDeploymentStackName string, azureDeploymentStack armdeploymentstacks.DeploymentStack, opts *armdeploymentstacks.ClientBeginCreateOrUpdateAtResourceGroupOptions) (*armdeploymentstacks.DeploymentStack, error) {
	applyCtx, cancel := context.WithTimeout(ctx, azureDeploymentStackApplyTimeout)
	defer cancel()
	poller, err := client.BeginCreateOrUpdateAtResourceGroup(applyCtx, rgName, azureDeploymentStackName, azureDeploymentStack, opts)
	if err != nil {
		return nil, err
	}
	resp, err := poller.PollUntilDone(applyCtx, &runtime.PollUntilDoneOptions{Frequency: azureDeploymentStackPollFrequency})
	if err != nil {
		return nil, err
	}
	return &resp.DeploymentStack, nil
}

// getAzureDeploymentStackAtResourceGroup reads an Azure Deployment Stack at resource-group scope. opts is
// passed through to the SDK and may be nil (defaults).
func getAzureDeploymentStackAtResourceGroup(ctx context.Context, client *armdeploymentstacks.Client, rgName string, azureDeploymentStackName string, opts *armdeploymentstacks.ClientGetAtResourceGroupOptions) (*armdeploymentstacks.DeploymentStack, error) {
	resp, err := client.GetAtResourceGroup(ctx, rgName, azureDeploymentStackName, opts)
	if err != nil {
		return nil, err
	}
	return &resp.DeploymentStack, nil
}

// deleteAzureDeploymentStackAtResourceGroup deletes an Azure Deployment Stack at resource-group scope,
// polling to completion. opts is passed through to the SDK and may be nil (defaults); the
// caller supplies the unmanage actions and BypassStackOutOfSyncError there.
func deleteAzureDeploymentStackAtResourceGroup(ctx context.Context, client *armdeploymentstacks.Client, rgName string, azureDeploymentStackName string, opts *armdeploymentstacks.ClientBeginDeleteAtResourceGroupOptions) error {
	delCtx, cancel := context.WithTimeout(ctx, azureDeploymentStackDeleteTimeout)
	defer cancel()
	poller, err := client.BeginDeleteAtResourceGroup(delCtx, rgName, azureDeploymentStackName, opts)
	if err != nil {
		return err
	}
	_, err = poller.PollUntilDone(delCtx, &runtime.PollUntilDoneOptions{Frequency: azureDeploymentStackPollFrequency})
	return err
}

// findAzureDeploymentStackManagedResource returns the Azure Deployment Stack's managed-resource
// reference whose ID matches resourceID (case-insensitive), or nil if the resource is not
// managed by the stack. It assumes a well-formed stack as returned by
// createOrUpdateAzureDeploymentStackAtResourceGroup / getAzureDeploymentStackAtResourceGroup:
// a non-nil stack with non-nil Properties. Passing nil or a stack without Properties panics,
// by design, so a malformed result fails loudly rather than being masked as "not managed".
func findAzureDeploymentStackManagedResource(azureDeploymentStack *armdeploymentstacks.DeploymentStack, resourceID string) *armdeploymentstacks.ManagedResourceReference {
	for _, r := range azureDeploymentStack.Properties.Resources {
		if r != nil && r.ID != nil && strings.EqualFold(*r.ID, resourceID) {
			return r
		}
	}
	return nil
}

// isAzureCoreResponseErrorHTTP404 reports whether err is an azcore.ResponseError carrying an
// HTTP 404 status
func isAzureCoreResponseErrorHTTP404(err error) bool {
	var respErr *azcore.ResponseError
	return errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound
}
