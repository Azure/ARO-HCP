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

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/msi/armmsi"
)

// MSIClientFactory returns a managed identity client factory scoped to the
// test subscription. It uses getClientFactoryOptions so the client inherits the
// suite's throttle-tolerant retry policy: specs share MSI container resource
// groups, so Microsoft.ManagedIdentity routinely answers 429 with a Retry-After
// beyond the SDK default MaxRetryDelay, which makes the default policy give up
// instead of waiting (ARO-31079).
func (tc *perItOrDescribeTestContext) MSIClientFactory(ctx context.Context) (*armmsi.ClientFactory, error) {
	creds, err := tc.AzureCredential()
	if err != nil {
		return nil, fmt.Errorf("failed to get Azure credentials: %w", err)
	}
	subscriptionID, err := tc.SubscriptionID(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get subscription ID: %w", err)
	}
	factory, err := armmsi.NewClientFactory(subscriptionID, creds, tc.perBinaryInvocationTestContext.getClientFactoryOptions())
	if err != nil {
		return nil, fmt.Errorf("failed to create managed identity client factory: %w", err)
	}
	return factory, nil
}

// ListFederatedIdentityCredentials returns every federated identity credential
// defined on a user-assigned managed identity.
func ListFederatedIdentityCredentials(
	ctx context.Context,
	client *armmsi.FederatedIdentityCredentialsClient,
	resourceGroup string,
	identityName string,
) ([]*armmsi.FederatedIdentityCredential, error) {
	var credentials []*armmsi.FederatedIdentityCredential
	pager := client.NewListPager(resourceGroup, identityName, nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to list federated identity credentials for identity %q in resource group %q: %w",
				identityName, resourceGroup, err)
		}
		for _, credential := range page.Value {
			if credential == nil || credential.Name == nil || *credential.Name == "" {
				return nil, fmt.Errorf("federated identity credential list for identity %q in resource group %q returned an entry without a name",
					identityName, resourceGroup)
			}
			credentials = append(credentials, credential)
		}
	}
	return credentials, nil
}

// DataPlaneOperatorIdentityIDs returns the resource IDs of the data plane
// operator identities declared in the cluster payload, keyed by operator name.
func DataPlaneOperatorIdentityIDs(params ClusterParams20240610) (map[string]*azcorearm.ResourceID, error) {
	if params.UserAssignedIdentitiesProfile == nil {
		return nil, fmt.Errorf("cluster parameters have no user assigned identities profile")
	}
	identityIDs := make(map[string]*azcorearm.ResourceID, len(params.UserAssignedIdentitiesProfile.DataPlaneOperators))
	for operatorName, rawResourceID := range params.UserAssignedIdentitiesProfile.DataPlaneOperators {
		if rawResourceID == nil || *rawResourceID == "" {
			return nil, fmt.Errorf("data plane operator %q has an empty managed identity resource ID", operatorName)
		}
		resourceID, err := azcorearm.ParseResourceID(*rawResourceID)
		if err != nil {
			return nil, fmt.Errorf("data plane operator %q has an invalid managed identity resource ID %q: %w",
				operatorName, *rawResourceID, err)
		}
		identityIDs[operatorName] = resourceID
	}
	if len(identityIDs) == 0 {
		return nil, fmt.Errorf("cluster parameters declare no data plane operator identities")
	}
	return identityIDs, nil
}
