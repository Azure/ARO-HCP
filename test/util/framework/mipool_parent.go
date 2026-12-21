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

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armsubscriptions"

	hcpsdk "github.com/Azure/ARO-HCP/test/sdk/v20261001/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
)

// ParentAzureAccess returns the Azure credential and subscription ID that the
// parent (run-suite) process uses for MI container pool cleanup. It shares the
// same credential and subscription resolution as the tests themselves.
func ParentAzureAccess(ctx context.Context) (azcore.TokenCredential, string, error) {
	invocation := invocationContext()
	creds, err := invocation.getAzureCredentials()
	if err != nil {
		return nil, "", err
	}
	clientFactory, err := armsubscriptions.NewClientFactory(creds, invocation.getClientFactoryOptions())
	if err != nil {
		return nil, "", fmt.Errorf("failed to create ARM subscriptions client factory: %w", err)
	}
	subscriptionID, err := invocation.getSubscriptionID(ctx, clientFactory.NewClient())
	if err != nil {
		return nil, "", err
	}
	return creds, subscriptionID, nil
}

// ParentHCPClientFactory constructs the v20261001 HCP client factory used by
// the run-suite parent for teardown identity consumer scans, honoring the same
// endpoint and development overrides as test specs.
func ParentHCPClientFactory(creds azcore.TokenCredential, subscriptionID string) (*hcpsdk.ClientFactory, error) {
	return hcpsdk.NewClientFactory(subscriptionID, creds, invocationContext().getHCPClientFactoryOptions())
}
