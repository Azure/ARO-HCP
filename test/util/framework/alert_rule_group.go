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

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/prometheusrulegroups/armprometheusrulegroups"
)

func (tc *perItOrDescribeTestContext) CreatePrometheusRuleGroupAlertRule(ctx context.Context, amwResourceID, ruleGroupName, alertName, expression string, labels map[string]string, actionGroupIDs []string) error {
	amw, err := azcorearm.ParseResourceID(amwResourceID)
	if err != nil {
		return fmt.Errorf("failed to parse AMW resource ID %q: %w", amwResourceID, err)
	}

	creds, err := tc.perBinaryInvocationTestContext.getAzureCredentials()
	if err != nil {
		return fmt.Errorf("failed to get Azure credentials: %w", err)
	}
	client, err := armprometheusrulegroups.NewClient(amw.SubscriptionID, creds, tc.perBinaryInvocationTestContext.getClientFactoryOptions())
	if err != nil {
		return fmt.Errorf("failed to create prometheus rule groups client: %w", err)
	}

	ruleLabels := make(map[string]*string, len(labels))
	for k, v := range labels {
		ruleLabels[k] = to.Ptr(v)
	}
	actions := make([]*armprometheusrulegroups.PrometheusRuleGroupAction, 0, len(actionGroupIDs))
	for _, id := range actionGroupIDs {
		actions = append(actions, &armprometheusrulegroups.PrometheusRuleGroupAction{
			ActionGroupID: to.Ptr(id),
		})
	}

	ruleGroup := armprometheusrulegroups.PrometheusRuleGroupResource{
		Location: to.Ptr(tc.Location()),
		Properties: &armprometheusrulegroups.PrometheusRuleGroupProperties{
			Scopes:   []*string{to.Ptr(amwResourceID)},
			Enabled:  to.Ptr(true),
			Interval: to.Ptr("PT1M"),
			Rules: []*armprometheusrulegroups.PrometheusRule{
				{
					Alert:      to.Ptr(alertName),
					Expression: to.Ptr(expression),
					Enabled:    to.Ptr(true),
					Labels:     ruleLabels,
					Actions:    actions,
					ResolveConfiguration: &armprometheusrulegroups.PrometheusRuleResolveConfiguration{
						AutoResolved:  to.Ptr(true),
						TimeToResolve: to.Ptr("PT1M"),
					},
				},
			},
		},
	}
	if _, err := client.CreateOrUpdate(ctx, amw.ResourceGroupName, ruleGroupName, ruleGroup, nil); err != nil {
		return fmt.Errorf("failed to create prometheus rule group %q: %w", ruleGroupName, err)
	}
	return nil
}

func (tc *perItOrDescribeTestContext) DeletePrometheusRuleGroup(ctx context.Context, amwResourceID, ruleGroupName string) error {
	amw, err := azcorearm.ParseResourceID(amwResourceID)
	if err != nil {
		return fmt.Errorf("failed to parse AMW resource ID %q: %w", amwResourceID, err)
	}

	creds, err := tc.perBinaryInvocationTestContext.getAzureCredentials()
	if err != nil {
		return fmt.Errorf("failed to get Azure credentials: %w", err)
	}
	client, err := armprometheusrulegroups.NewClient(amw.SubscriptionID, creds, tc.perBinaryInvocationTestContext.getClientFactoryOptions())
	if err != nil {
		return fmt.Errorf("failed to create prometheus rule groups client: %w", err)
	}

	if _, err := client.Delete(ctx, amw.ResourceGroupName, ruleGroupName, nil); err != nil {
		var responseErr *azcore.ResponseError
		if errors.As(err, &responseErr) && responseErr.StatusCode == http.StatusNotFound {
			return nil
		}
		return fmt.Errorf("failed to delete prometheus rule group %q: %w", ruleGroupName, err)
	}
	return nil
}
