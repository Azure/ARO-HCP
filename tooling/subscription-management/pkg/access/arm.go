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

package access

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"k8s.io/utils/ptr"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/authorization/armauthorization/v2"
)

type armClient struct {
	assignments *armauthorization.RoleAssignmentsClient
	instances   *armauthorization.RoleAssignmentScheduleInstancesClient
}

// NewARMClient returns a Client backed by the Azure authorization APIs.
func NewARMClient(subscriptionID string, credential azcore.TokenCredential, options *azcorearm.ClientOptions) (Client, error) {
	assignments, err := armauthorization.NewRoleAssignmentsClient(subscriptionID, credential, options)
	if err != nil {
		return nil, fmt.Errorf("create role assignments client: %w", err)
	}
	instances, err := armauthorization.NewRoleAssignmentScheduleInstancesClient(credential, options)
	if err != nil {
		return nil, fmt.Errorf("create role assignment schedule instances client: %w", err)
	}
	return &armClient{assignments: assignments, instances: instances}, nil
}

func principalFilter(principalID string) *string {
	return to.Ptr(fmt.Sprintf("principalId eq '%s'", principalID))
}

// assignmentPrincipalFilter is escaped by hand: unlike the schedule clients,
// RoleAssignmentsClient appends $filter to the query unencoded, and a raw space
// truncates the filter to "principalId" server-side.
func assignmentPrincipalFilter(principalID string) *string {
	return to.Ptr(strings.ReplaceAll(url.QueryEscape(*principalFilter(principalID)), "+", "%20"))
}

func (c *armClient) ListInstances(ctx context.Context, scope, principalID string) ([]Instance, error) {
	pager := c.instances.NewListForScopePager(scope, &armauthorization.RoleAssignmentScheduleInstancesClientListForScopeOptions{
		Filter: principalFilter(principalID),
	})
	var result []Instance
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, item := range page.Value {
			if item.Properties == nil {
				continue
			}
			p := item.Properties
			result = append(result, Instance{
				RoleDefinitionID: ptr.Deref(p.RoleDefinitionID, ""),
				Scope:            ptr.Deref(p.Scope, ""),
				Assigned:         p.AssignmentType != nil && *p.AssignmentType == armauthorization.AssignmentTypeAssigned,
				Permanent:        p.EndDateTime == nil,
				Conditioned:      p.Condition != nil && *p.Condition != "",
				Start:            p.StartDateTime,
			})
		}
	}
	return result, nil
}

func (c *armClient) ListAssignments(ctx context.Context, scope, principalID string) ([]Assignment, error) {
	pager := c.assignments.NewListForScopePager(scope, &armauthorization.RoleAssignmentsClientListForScopeOptions{
		Filter: assignmentPrincipalFilter(principalID),
	})
	var result []Assignment
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, item := range page.Value {
			if item.Properties == nil {
				continue
			}
			result = append(result, Assignment{
				Name:             ptr.Deref(item.Name, ""),
				RoleDefinitionID: ptr.Deref(item.Properties.RoleDefinitionID, ""),
				Scope:            ptr.Deref(item.Properties.Scope, ""),
				Conditioned:      item.Properties.Condition != nil && *item.Properties.Condition != "",
			})
		}
	}
	return result, nil
}

func (c *armClient) CreateAssignment(ctx context.Context, scope, name string, grant Grant) error {
	principalType := armauthorization.PrincipalType(grant.PrincipalType)
	_, err := c.assignments.Create(ctx, scope, name, armauthorization.RoleAssignmentCreateParameters{
		Properties: &armauthorization.RoleAssignmentProperties{
			PrincipalID:      to.Ptr(grant.PrincipalID),
			PrincipalType:    &principalType,
			RoleDefinitionID: to.Ptr(scope + "/providers/Microsoft.Authorization/roleDefinitions/" + grant.RoleID),
		},
	}, nil)
	var respErr *azcore.ResponseError
	if errors.As(err, &respErr) && (respErr.ErrorCode == "RoleAssignmentExists" || respErr.StatusCode == http.StatusConflict) {
		return fmt.Errorf("%w: %s", ErrConflict, respErr.ErrorCode)
	}
	return err
}
