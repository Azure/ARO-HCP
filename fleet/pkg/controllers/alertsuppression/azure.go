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

package alertsuppression

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/alertprocessingrules/armalertprocessingrules"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/prometheusrulegroups/armprometheusrulegroups"
)

type armAPRClient struct {
	client *armalertprocessingrules.Client
}

func newArmAPRClient(subscriptionID string, credential azcore.TokenCredential, clientOptions *policy.ClientOptions) (*armAPRClient, error) {
	client, err := armalertprocessingrules.NewClient(subscriptionID, credential, withAPIRequestPolicy(clientOptions))
	if err != nil {
		return nil, fmt.Errorf("creating alert processing rules client: %w", err)
	}
	return &armAPRClient{client: client}, nil
}

func (c *armAPRClient) createOrUpdate(ctx context.Context, resourceGroupName string, rule armalertprocessingrules.AlertProcessingRule) (armalertprocessingrules.AlertProcessingRule, error) {
	if rule.Name == nil {
		return armalertprocessingrules.AlertProcessingRule{}, errors.New("rule has no name")
	}
	resp, err := c.client.CreateOrUpdate(ctx, resourceGroupName, *rule.Name, rule, nil)
	return resp.AlertProcessingRule, err
}

func (c *armAPRClient) delete(ctx context.Context, resourceGroupName, ruleName string) error {
	_, err := c.client.Delete(ctx, resourceGroupName, ruleName, nil)
	if isNotFound(err) {
		// An absent rule is the desired state; treat as success.
		return nil
	}
	return err
}

func (c *armAPRClient) listByResourceGroup(ctx context.Context, resourceGroupName string) ([]armalertprocessingrules.AlertProcessingRule, error) {
	pager := c.client.NewListByResourceGroupPager(resourceGroupName, nil)
	var rules []*armalertprocessingrules.AlertProcessingRule
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		rules = append(rules, page.Value...)
	}
	result := make([]armalertprocessingrules.AlertProcessingRule, 0, len(rules))
	for _, rule := range rules {
		if rule != nil {
			result = append(result, *rule)
		}
	}
	return result, nil
}

// promRuleGroupLister lists the region's Prometheus rule groups.
type promRuleGroupLister interface {
	// listByResourceGroup returns every rule group in the resource group.
	listByResourceGroup(ctx context.Context, resourceGroupName string) ([]armprometheusrulegroups.PrometheusRuleGroupResource, error)
}

type armPromRuleGroupLister struct {
	client *armprometheusrulegroups.Client
}

var _ promRuleGroupLister = &armPromRuleGroupLister{}

func newArmPromRuleGroupLister(subscriptionID string, credential azcore.TokenCredential, clientOptions *policy.ClientOptions) (*armPromRuleGroupLister, error) {
	client, err := armprometheusrulegroups.NewClient(subscriptionID, credential, withAPIRequestPolicy(clientOptions))
	if err != nil {
		return nil, fmt.Errorf("creating prometheus rule groups client: %w", err)
	}
	return &armPromRuleGroupLister{client: client}, nil
}

func (c *armPromRuleGroupLister) listByResourceGroup(ctx context.Context, resourceGroupName string) ([]armprometheusrulegroups.PrometheusRuleGroupResource, error) {
	pager := c.client.NewListByResourceGroupPager(resourceGroupName, nil)
	var groups []armprometheusrulegroups.PrometheusRuleGroupResource
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, group := range page.Value {
			if group != nil {
				groups = append(groups, *group)
			}
		}
	}
	return groups, nil
}

func isNotFound(err error) bool {
	var respErr *azcore.ResponseError
	return errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound
}
