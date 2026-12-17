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

package deploymentstackdesire

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/azureresourcesapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/azureresourcescosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
)

// selectorType names a variant of deploymentStackDesireSelector.
type selectorType string

const (
	// selectorTypeResourceID selects exactly one DeploymentStackDesire by its resource ID.
	selectorTypeResourceID selectorType = "ResourceID"
	// selectorTypeResourceTypeAndName selects every existing DeploymentStackDesire with a given
	// resource type and name in the region, for example the desire with that name under every
	// cluster.
	selectorTypeResourceTypeAndName selectorType = "ResourceTypeAndName"
	// selectorTypeAncestorTypeAndName selects every existing DeploymentStackDesire with a given
	// resource type and name below an ancestor, for example the desire with that name under every
	// cluster of a subscription or resource group.
	selectorTypeAncestorTypeAndName selectorType = "AncestorTypeAndName"
)

// deploymentStackDesireSelector selects the DeploymentStackDesires a request applies to. It is a
// discriminated union: Type names the variant, and exactly the member with that name is set.
type deploymentStackDesireSelector struct {
	Type                selectorType                 `json:"type"`
	ResourceID          *resourceIDSelector          `json:"resourceID,omitempty"`
	ResourceTypeAndName *resourceTypeAndNameSelector `json:"resourceTypeAndName,omitempty"`
	AncestorTypeAndName *ancestorTypeAndNameSelector `json:"ancestorTypeAndName,omitempty"`
}

// resourceIDSelector is the ResourceID member of deploymentStackDesireSelector.
type resourceIDSelector struct {
	// ID is the full resource ID of one DeploymentStackDesire.
	ID string `json:"id"`
}

// resourceTypeAndNameSelector is the ResourceTypeAndName member of deploymentStackDesireSelector.
type resourceTypeAndNameSelector struct {
	// ResourceType is the DeploymentStackDesire resource type, which encodes its scope, for
	// example Microsoft.RedHatOpenShift/hcpOpenShiftClusters/azureDeploymentStackDesires.
	ResourceType string `json:"resourceType"`
	// Name is the DeploymentStackDesire name.
	Name string `json:"name"`
}

// ancestorTypeAndNameSelector is the AncestorTypeAndName member of deploymentStackDesireSelector.
type ancestorTypeAndNameSelector struct {
	// AncestorID is a resource any number of levels above the desires' direct parent: a
	// subscription or resource group, or a resource of the desires' provider higher in their path
	// (for example a cluster, for desires nested under node pools). Every desire below it, at any
	// depth, is considered. Only the direct parent itself is rejected, because it holds at most
	// one desire per name; use the ResourceID selector for that.
	AncestorID string `json:"ancestorID"`
	// ResourceType is the DeploymentStackDesire resource type, which encodes its scope.
	ResourceType string `json:"resourceType"`
	// Name is the DeploymentStackDesire name.
	Name string `json:"name"`
}

// desireMatcher is a validated selector. The unexported isDesireMatcher method seals it: only
// the variants in this package implement it.
type desireMatcher interface {
	// matchingDesires returns the desires the selector matches.
	matchingDesires(ctx context.Context, db azureresourcescosmosstorage.AzureResourcesDBClient) ([]*azureresourcesapi.DeploymentStackDesire, error)
	isDesireMatcher()
}

type resourceIDMatcher struct {
	id *azcorearm.ResourceID
}

type resourceTypeAndNameMatcher struct {
	resourceType azcorearm.ResourceType
	name         string
}

type ancestorTypeAndNameMatcher struct {
	ancestorID   *azcorearm.ResourceID
	resourceType azcorearm.ResourceType
	name         string
}

func (resourceIDMatcher) isDesireMatcher()          {}
func (resourceTypeAndNameMatcher) isDesireMatcher() {}
func (ancestorTypeAndNameMatcher) isDesireMatcher() {}

// supportedDesireResourceType reports whether resourceType is a DeploymentStackDesire resource
// type the Admin API can address. Only cluster-scoped desires exist today.
func supportedDesireResourceType(resourceType azcorearm.ResourceType) bool {
	return metadataapi.ResourceTypeEqual(resourceType, azureresourcesapi.ClusterScopedDeploymentStackDesireResourceType)
}

func invalidSelector(format string, args ...any) error {
	return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "selector", format, args...)
}

// toMatcher validates the union and returns the matching variant.
func (s *deploymentStackDesireSelector) toMatcher() (desireMatcher, error) {
	if s == nil {
		return nil, invalidSelector("selector is required")
	}
	members := 0
	if s.ResourceID != nil {
		members++
	}
	if s.ResourceTypeAndName != nil {
		members++
	}
	if s.AncestorTypeAndName != nil {
		members++
	}
	if members != 1 {
		return nil, invalidSelector("selector must set exactly one member, got %d", members)
	}

	switch s.Type {
	case selectorTypeResourceID:
		if s.ResourceID == nil {
			return nil, invalidSelector("selector type %q requires the resourceID member", s.Type)
		}
		id, err := azcorearm.ParseResourceID(s.ResourceID.ID)
		if err != nil {
			return nil, invalidSelector("selector resourceID.id %q is not a valid resource ID: %v", s.ResourceID.ID, err)
		}
		if !supportedDesireResourceType(id.ResourceType) || id.Parent == nil {
			return nil, invalidSelector("selector resourceID.id must identify a %s, got resource type %q", azureresourcesapi.ClusterScopedDeploymentStackDesireResourceType, id.ResourceType)
		}
		return resourceIDMatcher{id: id}, nil

	case selectorTypeResourceTypeAndName:
		if s.ResourceTypeAndName == nil {
			return nil, invalidSelector("selector type %q requires the resourceTypeAndName member", s.Type)
		}
		resourceType, err := azcorearm.ParseResourceType(s.ResourceTypeAndName.ResourceType)
		if err != nil {
			return nil, invalidSelector("selector resourceTypeAndName.resourceType %q is not a valid resource type: %v", s.ResourceTypeAndName.ResourceType, err)
		}
		if !supportedDesireResourceType(resourceType) {
			return nil, invalidSelector("selector resourceTypeAndName.resourceType must be %s, got %q", azureresourcesapi.ClusterScopedDeploymentStackDesireResourceType, resourceType)
		}
		if strings.TrimSpace(s.ResourceTypeAndName.Name) == "" {
			return nil, invalidSelector("selector resourceTypeAndName.name is required")
		}
		return resourceTypeAndNameMatcher{resourceType: resourceType, name: s.ResourceTypeAndName.Name}, nil

	case selectorTypeAncestorTypeAndName:
		if s.AncestorTypeAndName == nil {
			return nil, invalidSelector("selector type %q requires the ancestorTypeAndName member", s.Type)
		}
		ancestorID, err := azcorearm.ParseResourceID(s.AncestorTypeAndName.AncestorID)
		if err != nil {
			return nil, invalidSelector("selector ancestorTypeAndName.ancestorID %q is not a valid resource ID: %v", s.AncestorTypeAndName.AncestorID, err)
		}
		resourceType, err := azcorearm.ParseResourceType(s.AncestorTypeAndName.ResourceType)
		if err != nil {
			return nil, invalidSelector("selector ancestorTypeAndName.resourceType %q is not a valid resource type: %v", s.AncestorTypeAndName.ResourceType, err)
		}
		if !supportedDesireResourceType(resourceType) {
			return nil, invalidSelector("selector ancestorTypeAndName.resourceType must be %s, got %q", azureresourcesapi.ClusterScopedDeploymentStackDesireResourceType, resourceType)
		}
		if strings.TrimSpace(s.AncestorTypeAndName.Name) == "" {
			return nil, invalidSelector("selector ancestorTypeAndName.name is required")
		}
		if err := validateAncestor(ancestorID, resourceType); err != nil {
			return nil, err
		}
		return ancestorTypeAndNameMatcher{ancestorID: ancestorID, resourceType: resourceType, name: s.AncestorTypeAndName.Name}, nil

	default:
		return nil, invalidSelector("unknown selector type %q, expected %q, %q or %q", s.Type, selectorTypeResourceID, selectorTypeResourceTypeAndName, selectorTypeAncestorTypeAndName)
	}
}

// validateAncestor checks that ancestorID is strictly above the direct parent of desires of
// desireType, at any depth: it need not be the parent's own parent. Subscriptions and resource
// groups always qualify, and so does a resource of the desires' provider whose type is any strict
// prefix of the direct parent's type (for example a cluster for desires nested under node pools).
// The direct parent itself is rejected, because it identifies a single desire per name, which is
// what the ResourceID selector is for.
func validateAncestor(ancestorID *azcorearm.ResourceID, desireType azcorearm.ResourceType) error {
	ancestorType := ancestorID.ResourceType
	if metadataapi.ResourceTypeEqual(ancestorType, azcorearm.SubscriptionResourceType) || metadataapi.ResourceTypeEqual(ancestorType, azcorearm.ResourceGroupResourceType) {
		return nil
	}
	// The direct parent's type is the desire type without its last segment, for example
	// ["hcpOpenShiftClusters"] for ["hcpOpenShiftClusters", "azureDeploymentStackDesires"].
	parentTypes := desireType.Types[:len(desireType.Types)-1]
	if strings.EqualFold(ancestorType.Namespace, desireType.Namespace) && len(ancestorType.Types) <= len(parentTypes) &&
		slices.EqualFunc(ancestorType.Types, parentTypes[:len(ancestorType.Types)], strings.EqualFold) {
		if len(ancestorType.Types) == len(parentTypes) {
			return invalidSelector("selector ancestorTypeAndName.ancestorID %s is the direct parent of %s desires, so it selects at most one desire per name; use the %q selector instead", ancestorID, desireType, selectorTypeResourceID)
		}
		return nil
	}
	return invalidSelector("selector ancestorTypeAndName.ancestorID %s is not an ancestor of %s desires; expected a subscription, a resource group, or a %s resource above their parent", ancestorID, desireType, desireType.Namespace)
}

// matchingDesires returns the one desire with the selected resource ID. The desire must exist:
// the Admin API never creates desires.
func (m resourceIDMatcher) matchingDesires(ctx context.Context, db azureresourcescosmosstorage.AzureResourcesDBClient) ([]*azureresourcesapi.DeploymentStackDesire, error) {
	scope, err := azureresourcescosmosstorage.ParseDeploymentStackDesireScope(m.id.Parent)
	if err != nil {
		return nil, invalidSelector("selector resourceID.id has an unsupported parent: %v", err)
	}
	crud, err := db.DeploymentStackDesiresFor(scope)
	if err != nil {
		return nil, fmt.Errorf("failed to get the DeploymentStackDesire CRUD for %s: %w", m.id.Parent, err)
	}
	desire, err := crud.Get(ctx, m.id.Name)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil, coreapi.NewCloudError(http.StatusNotFound, coreapi.CloudErrorCodeResourceNotFound, "selector", "DeploymentStackDesire %s not found", m.id)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get DeploymentStackDesire %s: %w", m.id, err)
	}
	return []*azureresourcesapi.DeploymentStackDesire{desire}, nil
}

// matchingDesires returns every existing desire in the region with the selected resource type
// and name. Matching no desire is not an error.
func (m resourceTypeAndNameMatcher) matchingDesires(ctx context.Context, db azureresourcescosmosstorage.AzureResourcesDBClient) ([]*azureresourcesapi.DeploymentStackDesire, error) {
	iterator, err := db.GlobalListers().DeploymentStackDesires().List(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to list DeploymentStackDesires: %w", err)
	}
	var desires []*azureresourcesapi.DeploymentStackDesire
	for _, desire := range iterator.Items(ctx) {
		if desire.ResourceID == nil || !metadataapi.ResourceTypeEqual(desire.ResourceID.ResourceType, m.resourceType) || !strings.EqualFold(desire.ResourceID.Name, m.name) {
			continue
		}
		desires = append(desires, desire)
	}
	if err := iterator.GetError(); err != nil {
		return nil, fmt.Errorf("failed to iterate DeploymentStackDesires: %w", err)
	}
	return desires, nil
}

// matchingDesires returns every existing desire below the selected ancestor, at any depth, with
// the selected resource type and name. It recursively lists the documents below the ancestor in
// their partition, keeps
// the matching resource IDs, and then reads each matching desire, so that the desires carry the
// ETags their writes are guarded by. Matching no desire is not an error.
func (m ancestorTypeAndNameMatcher) matchingDesires(ctx context.Context, db azureresourcescosmosstorage.AzureResourcesDBClient) ([]*azureresourcesapi.DeploymentStackDesire, error) {
	untyped, err := db.UntypedCRUD(*m.ancestorID)
	if err != nil {
		return nil, fmt.Errorf("failed to get the documents below %s: %w", m.ancestorID, err)
	}
	iterator, err := untyped.ListRecursive(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to list the documents below %s: %w", m.ancestorID, err)
	}
	var matchingIDs []*azcorearm.ResourceID
	for _, document := range iterator.Items(ctx) {
		if document.ResourceID == nil || !metadataapi.ResourceTypeEqual(document.ResourceID.ResourceType, m.resourceType) || !strings.EqualFold(document.ResourceID.Name, m.name) {
			continue
		}
		matchingIDs = append(matchingIDs, document.ResourceID)
	}
	if err := iterator.GetError(); err != nil {
		return nil, fmt.Errorf("failed to iterate the documents below %s: %w", m.ancestorID, err)
	}

	desires := make([]*azureresourcesapi.DeploymentStackDesire, 0, len(matchingIDs))
	for _, id := range matchingIDs {
		desire, err := resourceIDMatcher{id: id}.matchingDesires(ctx, db)
		var cloudErr *coreapi.CloudError
		if errors.As(err, &cloudErr) && cloudErr.StatusCode == http.StatusNotFound {
			// Deleted after it was listed: nothing to override.
			continue
		}
		if err != nil {
			return nil, err
		}
		desires = append(desires, desire...)
	}
	return desires, nil
}
