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

package pim

import (
	"context"
	"fmt"
	"strings"
	"time"

	"k8s.io/utils/ptr"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/authorization/armauthorization/v2"
)

type armClient struct {
	schedules *armauthorization.RoleEligibilitySchedulesClient
	requests  *armauthorization.RoleEligibilityScheduleRequestsClient
}

// NewARMClient returns a Client backed by the Azure authorization APIs.
func NewARMClient(credential azcore.TokenCredential, options *azcorearm.ClientOptions) (Client, error) {
	schedules, err := armauthorization.NewRoleEligibilitySchedulesClient(credential, options)
	if err != nil {
		return nil, fmt.Errorf("create role eligibility schedules client: %w", err)
	}
	requests, err := armauthorization.NewRoleEligibilityScheduleRequestsClient(credential, options)
	if err != nil {
		return nil, fmt.Errorf("create role eligibility schedule requests client: %w", err)
	}
	return &armClient{schedules: schedules, requests: requests}, nil
}

func (c *armClient) GetEligibility(ctx context.Context, scope, principalID, roleID string) (*Eligibility, error) {
	pager := c.schedules.NewListForScopePager(scope, &armauthorization.RoleEligibilitySchedulesClientListForScopeOptions{
		Filter: to.Ptr(fmt.Sprintf("principalId eq '%s'", principalID)),
	})
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, item := range page.Value {
			p := item.Properties
			if p == nil || p.Status == nil || *p.Status != armauthorization.StatusProvisioned ||
				!strings.EqualFold(ptr.Deref(p.Scope, ""), scope) ||
				!strings.HasSuffix(strings.ToLower(ptr.Deref(p.RoleDefinitionID, "")), strings.ToLower(roleID)) {
				continue
			}
			eligibility := Eligibility{ScheduleName: ptr.Deref(item.Name, ""), Start: p.StartDateTime, End: p.EndDateTime}
			if !eligibility.Effective(time.Now()) {
				// Not eligibility now: report it as missing so the caller
				// requests one instead of accepting a schedule that cannot be
				// used yet.
				continue
			}
			return &eligibility, nil
		}
	}
	return nil, nil
}

func (c *armClient) CreateRequest(ctx context.Context, scope, requestName string, request Request) (string, error) {
	requestType := armauthorization.RequestType(request.Type)
	properties := &armauthorization.RoleEligibilityScheduleRequestProperties{
		PrincipalID:      to.Ptr(request.PrincipalID),
		RoleDefinitionID: to.Ptr(scope + "/providers/Microsoft.Authorization/roleDefinitions/" + request.RoleID),
		RequestType:      &requestType,
		Justification:    to.Ptr(request.Justification),
		ScheduleInfo: &armauthorization.RoleEligibilityScheduleRequestPropertiesScheduleInfo{
			StartDateTime: to.Ptr(request.Start),
			Expiration: &armauthorization.RoleEligibilityScheduleRequestPropertiesScheduleInfoExpiration{
				Type:     to.Ptr(armauthorization.TypeAfterDuration),
				Duration: to.Ptr(request.Duration),
			},
		},
	}
	if request.TargetScheduleID != "" {
		properties.TargetRoleEligibilityScheduleID = to.Ptr(request.TargetScheduleID)
	}
	response, err := c.requests.Create(ctx, scope, requestName, armauthorization.RoleEligibilityScheduleRequest{Properties: properties}, nil)
	if err != nil {
		return "", err
	}
	if response.Properties == nil || response.Properties.Status == nil {
		return "", nil
	}
	return string(*response.Properties.Status), nil
}
