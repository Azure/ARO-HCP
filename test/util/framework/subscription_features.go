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

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armfeatures"
)

const (
	// EncryptionAtHostFeatureNamespace and EncryptionAtHostFeatureName identify the
	// Microsoft.Features registration that gates node pools requesting
	// enableEncryptionAtHost. The RP backend fails node pool validation when the
	// customer subscription does not have it registered.
	EncryptionAtHostFeatureNamespace = "Microsoft.Compute"
	EncryptionAtHostFeatureName      = "EncryptionAtHost"

	subscriptionFeatureStateRegistered = "Registered"
)

// VerifySubscriptionFeatureRegistered returns an error unless the given
// Microsoft.Features feature is in the Registered state for the test
// subscription. It is read-only: registering a feature is a subscription-wide
// change that must be done out of band by the subscription owner.
func (tc *perItOrDescribeTestContext) VerifySubscriptionFeatureRegistered(ctx context.Context, namespace, featureName string) error {
	subscriptionID, err := tc.SubscriptionID(ctx)
	if err != nil {
		return fmt.Errorf("failed to get subscription ID: %w", err)
	}
	creds, err := tc.AzureCredential()
	if err != nil {
		return fmt.Errorf("failed to get Azure credentials: %w", err)
	}
	client, err := armfeatures.NewClient(subscriptionID, creds, tc.perBinaryInvocationTestContext.getClientFactoryOptions())
	if err != nil {
		return fmt.Errorf("failed to create features client: %w", err)
	}

	feature, err := client.Get(ctx, namespace, featureName, nil)
	if err != nil {
		return fmt.Errorf("failed to get feature %s/%s for subscription %s: %w", namespace, featureName, subscriptionID, err)
	}
	if feature.Properties == nil || feature.Properties.State == nil {
		return fmt.Errorf("feature %s/%s for subscription %s has no registration state", namespace, featureName, subscriptionID)
	}
	if !strings.EqualFold(*feature.Properties.State, subscriptionFeatureStateRegistered) {
		return fmt.Errorf("feature %s/%s is in state %q for subscription %s, expected %q; register it with "+
			"'az feature register --namespace %s --name %s' and re-register the %s provider",
			namespace, featureName, *feature.Properties.State, subscriptionID, subscriptionFeatureStateRegistered,
			namespace, featureName, namespace)
	}
	return nil
}
