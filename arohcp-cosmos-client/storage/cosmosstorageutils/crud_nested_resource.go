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

package cosmosstorageutils

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/coreapihelpers"
)

type ResourceCRUD[InternalAPIType any, InternalAPITypePointer coreapi.CosmosMetadataAccessorPtr[InternalAPIType]] interface {
	ConditionalDeleter
	GetByID(ctx context.Context, cosmosID string) (*InternalAPIType, error)
	Get(ctx context.Context, resourceID string) (*InternalAPIType, error)
	List(ctx context.Context, opts *DBClientListResourceDocsOptions) (DBClientIterator[InternalAPIType], error)
	Create(ctx context.Context, newObj *InternalAPIType, options *azcosmos.ItemOptions) (*InternalAPIType, error)
	Replace(ctx context.Context, newObj *InternalAPIType, options *azcosmos.ItemOptions) (*InternalAPIType, error)
	Delete(ctx context.Context, resourceID string) error

	AddCreateToTransaction(ctx context.Context, transaction DBTransaction, newObj *InternalAPIType, opts *azcosmos.TransactionalBatchItemOptions) (string, error)
	AddReplaceToTransaction(ctx context.Context, transaction DBTransaction, newObj *InternalAPIType, opts *azcosmos.TransactionalBatchItemOptions) (string, error)
}

type ValidatingResourceCRUD[InternalAPIType any, InternalAPITypePointer coreapi.CosmosMetadataAccessorPtr[InternalAPIType]] interface {
	ConditionalDeleter
	GetByID(ctx context.Context, cosmosID string) (*InternalAPIType, error)
	Get(ctx context.Context, resourceID string) (*InternalAPIType, error)
	List(ctx context.Context, opts *DBClientListResourceDocsOptions) (DBClientIterator[InternalAPIType], error)
	Create(ctx context.Context, newObj *InternalAPIType, options *azcosmos.ItemOptions) (*InternalAPIType, error)
	Replace(ctx context.Context, newObj *InternalAPIType, oldObj *InternalAPIType, options *azcosmos.ItemOptions) (*InternalAPIType, error)
	Delete(ctx context.Context, resourceID string) error
}

// ConditionalDeleter soft-deletes only the evaluated version of a resource.
// Missing and already soft-deleted resources succeed regardless of expectedETag.
type ConditionalDeleter interface {
	DeleteWithETag(ctx context.Context, resourceID string, expectedETag azcore.ETag) error
}

// PartitionKeyDeriver computes the Cosmos partition key for documents accessed
// through a CRUD scope. Implementations capture the partitioning policy of a
// container: ARO resource containers partition by subscription ID, the fleet
// container partitions by top-level resource name, the kube-applier container
// partitions by management cluster name. Injecting the deriver lets a single
// CRUD type serve all three schemes.
//
// PartitionKey is the parent-scoped form used by CRUD operations: the two
// arguments cover both list/GetByID (resourceName is "") and per-item
// operations (resourceName is the leaf name). Implementations decide which
// arguments are load-bearing.
//
// PartitionKeyFromObject derives the partition key directly from a fully-formed
// object. It is used by the read-path migration fallback and by the in-memory
// mock CRUD's generic helpers. Implementations return an error when the
// object's shape isn't appropriate for the deriver's policy (so a registry of
// derivers can be tried in order to find the one that applies).
type PartitionKeyDeriver interface {
	PartitionKey(ParentResourceID *azcorearm.ResourceID, resourceName string) (string, error)
	PartitionKeyFromObject(obj any) (string, error)
}

// SubscriptionPartitionKeyDeriver derives the partition key from the
// subscription ID embedded in the resource hierarchy. This is the policy
// used by every ARO resource container. For subscription-scoped resources
// the parent is nil and the resource name *is* the subscription ID.
type SubscriptionPartitionKeyDeriver struct{}

func (SubscriptionPartitionKeyDeriver) PartitionKey(ParentResourceID *azcorearm.ResourceID, resourceName string) (string, error) {
	if ParentResourceID == nil {
		return strings.ToLower(resourceName), nil
	}
	if len(ParentResourceID.SubscriptionID) == 0 {
		return "", fmt.Errorf("subscriptionID is required")
	}
	return strings.ToLower(ParentResourceID.SubscriptionID), nil
}

func (SubscriptionPartitionKeyDeriver) PartitionKeyFromObject(obj any) (string, error) {
	md, ok := obj.(coreapi.CosmosMetadataAccessor)
	if !ok {
		return "", fmt.Errorf("subscription partitioning requires an coreapi.CosmosMetadataAccessor, got %T", obj)
	}
	rid := md.GetResourceID()
	if rid == nil {
		return "", fmt.Errorf("subscription partitioning requires a non-nil resourceID")
	}
	if len(rid.SubscriptionID) == 0 {
		return "", fmt.Errorf("subscription partitioning requires a non-empty subscriptionID on the resource")
	}
	return strings.ToLower(rid.SubscriptionID), nil
}

// ResourceIDBuilder constructs a full Azure resource ID from a parent scope, a
// resource type, and an optional leaf name. Implementations capture the
// path-construction policy of a container: ARO resource containers honor the
// Microsoft.Resources → provider-namespace transition; fleet and kube-applier
// containers use a simpler parent/type/name concatenation. resourceName is
// empty when the caller wants the *parent path* of all items (used by List).
type ResourceIDBuilder interface {
	BuildResourceID(ParentResourceID *azcorearm.ResourceID, ResourceType azcorearm.ResourceType, resourceName string) (*azcorearm.ResourceID, error)
}

// FleetPartitionKeyDeriver partitions by the lowercased name of the root
// ancestor of the resource hierarchy — i.e. by stamp name. For top-level
// resources (nil parent) the resource name itself IS the partition key.
// List/GetByID with neither a parent nor a resource name to fall back on
// returns an error. This is the policy used by the fleet container.
type FleetPartitionKeyDeriver struct{}

func (FleetPartitionKeyDeriver) PartitionKey(ParentResourceID *azcorearm.ResourceID, resourceName string) (string, error) {
	if pk := TopLevelResourceName(ParentResourceID); len(pk) > 0 {
		return pk, nil
	}
	if len(resourceName) == 0 {
		return "", fmt.Errorf("partition key cannot be derived: no parent ancestor and no resource name")
	}
	return strings.ToLower(resourceName), nil
}

func (FleetPartitionKeyDeriver) PartitionKeyFromObject(obj any) (string, error) {
	switch obj.(type) {
	case *fleetapi.Stamp, *fleetapi.ManagementCluster, *fleetapi.DNSClaim,
		*fleetapi.AlertRuleCatalogEntry:
		// only the fleet types live in the fleet container
	default:
		return "", fmt.Errorf("fleet partitioning does not apply to %T", obj)
	}
	md, ok := obj.(coreapi.CosmosMetadataAccessor)
	if !ok {
		return "", fmt.Errorf("fleet partitioning requires an coreapi.CosmosMetadataAccessor, got %T", obj)
	}
	if pk := TopLevelResourceName(md.GetResourceID()); len(pk) > 0 {
		return pk, nil
	}
	return "", fmt.Errorf("fleet partitioning could not derive a key from %T's resourceID", obj)
}

// ProviderNamespacePartitionKeyDeriver partitions every document it governs
// into a single shared partition keyed by the lowercased ARO provider namespace
// (coreapi.ProviderNamespace). Fleet-global singletons that have no natural
// sharding dimension — e.g. ControlPlaneVersionRollout, of which there is one
// per y-stream channel and only a handful fleet-wide — use this so they all
// live in one partition and can be read/listed with a single-partition query.
type ProviderNamespacePartitionKeyDeriver struct{}

func (ProviderNamespacePartitionKeyDeriver) PartitionKey(_ *azcorearm.ResourceID, _ string) (string, error) {
	return strings.ToLower(coreapi.ProviderNamespace), nil
}

func (ProviderNamespacePartitionKeyDeriver) PartitionKeyFromObject(obj any) (string, error) {
	switch obj.(type) {
	case *fleetapi.ControlPlaneVersionRollout:
		return strings.ToLower(coreapi.ProviderNamespace), nil
	default:
		return "", fmt.Errorf("provider-namespace partitioning does not apply to %T", obj)
	}
}

// TopLevelResourceName walks a resource ID to its root ancestor and returns
// its lowercased name. Returns "" if rid is nil or carries no name.
func TopLevelResourceName(rid *azcorearm.ResourceID) string {
	if rid == nil {
		return ""
	}
	curr := rid
	for curr.Parent != nil && len(curr.Parent.Name) > 0 {
		curr = curr.Parent
	}
	return strings.ToLower(curr.Name)
}

// KubeApplierPartitionKeyDeriver derives the partition key used by the
// kube-applier container, which is partitioned by the lowercased management
// cluster resourceID. For CRUD-scope operations the per-container instance
// carries the management cluster's resourceID directly; for per-object
// derivation (read-path migration fallback, mock CRUD) we read the cluster
// off the *Desire's spec.managementCluster.
type KubeApplierPartitionKeyDeriver struct {
	ManagementClusterResourceID *azcorearm.ResourceID
}

func (d KubeApplierPartitionKeyDeriver) PartitionKey(_ *azcorearm.ResourceID, _ string) (string, error) {
	if d.ManagementClusterResourceID == nil {
		return "", fmt.Errorf("kube-applier partitioning requires a non-nil ManagementClusterResourceID")
	}
	return strings.ToLower(d.ManagementClusterResourceID.String()), nil
}

func (KubeApplierPartitionKeyDeriver) PartitionKeyFromObject(obj any) (string, error) {
	mc, ok := obj.(kubeapplierapi.ManagementClusterAccessor)
	if !ok {
		return "", fmt.Errorf("kube-applier partitioning requires a kubeapplierapi.ManagementClusterAccessor, got %T", obj)
	}
	rid := mc.GetManagementCluster()
	if rid == nil {
		return "", fmt.Errorf("kube-applier partitioning requires a non-nil ManagementCluster on the object")
	}
	return strings.ToLower(rid.String()), nil
}

// ClusterNestedResourceIDBuilder is the default ARO-resource path policy: a
// nil parent yields a /subscriptions/<name> path; a parent in the
// Microsoft.Resources namespace transitions via /providers/<namespace>; deeper
// parents (already in the provider namespace, like an HCP cluster or node
// pool) must include a resourceGroup. Use this for any container whose layout
// is rooted in the standard ARM subscriptions/resourceGroups scheme.
type ClusterNestedResourceIDBuilder struct{}

func (ClusterNestedResourceIDBuilder) BuildResourceID(ParentResourceID *azcorearm.ResourceID, ResourceType azcorearm.ResourceType, resourceName string) (*azcorearm.ResourceID, error) {
	if ParentResourceID == nil {
		return coreapihelpers.ToSubscriptionResourceID(resourceName)
	}

	if len(ParentResourceID.SubscriptionID) == 0 {
		return nil, fmt.Errorf("subscriptionID is required")
	}
	parts := []string{ParentResourceID.String()}

	if !strings.EqualFold(ParentResourceID.ResourceType.Namespace, coreapi.ProviderNamespace) {
		if len(resourceName) == 0 {
			// in this case, adding the actual provider type results in an illegal resourceID
			// for instance /subscriptions/0465bc32-c654-41b8-8d87-9815d7abe8f6/resourceGroups/some-resource-group/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters does not parse
			resourcePathString := path.Join(parts...)
			return azcorearm.ParseResourceID(resourcePathString)
		}

		parts = append(parts,
			"providers",
			ResourceType.Namespace,
		)

	} else {
		// for non-top level resources, we must have a resourceGroup
		if len(ParentResourceID.ResourceGroupName) == 0 {
			return nil, fmt.Errorf("resourceGroup is required")
		}
	}
	parts = append(parts, ResourceType.Types[len(ResourceType.Types)-1])

	if len(resourceName) > 0 {
		parts = append(parts, resourceName)
	}

	resourcePathString := path.Join(parts...)
	return azcorearm.ParseResourceID(resourcePathString)
}

// FleetResourceIDBuilder builds resource IDs for the fleet container, which
// lives outside the ARM subscriptions/resourceGroups hierarchy. A nil parent
// yields a top-level path "/providers/<full-type>/<name>" (e.g. a stamp); a
// non-nil parent extends with "/<leaf-type>/<name>". The whole path is
// lowercased.
type FleetResourceIDBuilder struct{}

func (FleetResourceIDBuilder) BuildResourceID(ParentResourceID *azcorearm.ResourceID, ResourceType azcorearm.ResourceType, resourceName string) (*azcorearm.ResourceID, error) {
	var base string
	if ParentResourceID != nil {
		base = ParentResourceID.String() + "/" + ResourceType.Types[len(ResourceType.Types)-1]
	} else {
		base = "/providers/" + ResourceType.String()
	}
	if len(resourceName) > 0 {
		base += "/" + resourceName
	}
	return azcorearm.ParseResourceID(strings.ToLower(base))
}

type NestedCosmosResourceCRUD[InternalAPIType any, InternalAPITypePointer coreapi.CosmosMetadataAccessorPtr[InternalAPIType], CosmosAPIType any] struct {
	ContainerClient *azcosmos.ContainerClient

	// ParentResourceID is relative to the storage we're using.  it can be as high as a subscription and as low as we go.
	// resources directly under a subscription or resourcegroup are handled a little specially when computing a resourceIDPath.
	ParentResourceID    *azcorearm.ResourceID
	ResourceType        azcorearm.ResourceType
	partitionKeyDeriver PartitionKeyDeriver
	resourceIDBuilder   ResourceIDBuilder
}

var _ ResourceCRUD[coreapi.NodePool, *coreapi.NodePool] = &NestedCosmosResourceCRUD[coreapi.NodePool, *coreapi.NodePool, GenericDocument[coreapi.NodePool]]{}

// NewCosmosResourceCRUD constructs a CRUD using the subscription-ID partition
// key policy and the standard ARM-style path builder. For containers that
// partition or build paths differently use NewCosmosResourceCRUDWithPartitionKey
// or NewCosmosResourceCRUDWithStrategies.
func NewCosmosResourceCRUD[InternalAPIType any, InternalAPITypePointer coreapi.CosmosMetadataAccessorPtr[InternalAPIType], CosmosAPIType any](
	ContainerClient *azcosmos.ContainerClient, ParentResourceID *azcorearm.ResourceID, ResourceType azcorearm.ResourceType) *NestedCosmosResourceCRUD[InternalAPIType, InternalAPITypePointer, CosmosAPIType] {

	return NewCosmosResourceCRUDWithStrategies[InternalAPIType, InternalAPITypePointer, CosmosAPIType](
		ContainerClient, ParentResourceID, ResourceType, SubscriptionPartitionKeyDeriver{}, ClusterNestedResourceIDBuilder{})
}

// NewCosmosResourceCRUDWithPartitionKey constructs a CRUD with a caller-chosen
// partition key policy and the standard ARM-style path builder.
func NewCosmosResourceCRUDWithPartitionKey[InternalAPIType any, InternalAPITypePointer coreapi.CosmosMetadataAccessorPtr[InternalAPIType], CosmosAPIType any](
	ContainerClient *azcosmos.ContainerClient, ParentResourceID *azcorearm.ResourceID, ResourceType azcorearm.ResourceType, partitionKeyDeriver PartitionKeyDeriver) *NestedCosmosResourceCRUD[InternalAPIType, InternalAPITypePointer, CosmosAPIType] {

	return NewCosmosResourceCRUDWithStrategies[InternalAPIType, InternalAPITypePointer, CosmosAPIType](
		ContainerClient, ParentResourceID, ResourceType, partitionKeyDeriver, ClusterNestedResourceIDBuilder{})
}

// NewCosmosResourceCRUDWithStrategies constructs a CRUD with caller-chosen
// partition-key and resource-ID-path policies. Use this to back containers
// whose layout deviates from the standard ARO scheme (fleet, kube-applier).
func NewCosmosResourceCRUDWithStrategies[InternalAPIType any, InternalAPITypePointer coreapi.CosmosMetadataAccessorPtr[InternalAPIType], CosmosAPIType any](
	ContainerClient *azcosmos.ContainerClient, ParentResourceID *azcorearm.ResourceID, ResourceType azcorearm.ResourceType, partitionKeyDeriver PartitionKeyDeriver, resourceIDBuilder ResourceIDBuilder) *NestedCosmosResourceCRUD[InternalAPIType, InternalAPITypePointer, CosmosAPIType] {

	if ParentResourceID != nil {
		if lowerParentResourceID, err := azcorearm.ParseResourceID(strings.ToLower(ParentResourceID.String())); err == nil {
			ParentResourceID = lowerParentResourceID
		}
	}
	return &NestedCosmosResourceCRUD[InternalAPIType, InternalAPITypePointer, CosmosAPIType]{
		ContainerClient:     ContainerClient,
		ParentResourceID:    ParentResourceID,
		ResourceType:        ResourceType,
		partitionKeyDeriver: partitionKeyDeriver,
		resourceIDBuilder:   resourceIDBuilder,
	}
}

func (d *NestedCosmosResourceCRUD[InternalAPIType, InternalAPITypePointer, CosmosAPIType]) makeResourceIDPath(resourceName string) (*azcorearm.ResourceID, error) {
	return d.resourceIDBuilder.BuildResourceID(d.ParentResourceID, d.ResourceType, resourceName)
}

func (d *NestedCosmosResourceCRUD[InternalAPIType, InternalAPITypePointer, CosmosAPIType]) GetByID(ctx context.Context, cosmosID string) (*InternalAPIType, error) {
	if strings.ToLower(cosmosID) != cosmosID {
		return nil, fmt.Errorf("cosmosID must be lowercase, not: %q", cosmosID)
	}
	partitionKey, err := d.partitionKeyDeriver.PartitionKey(d.ParentResourceID, "")
	if err != nil {
		return nil, err
	}

	return getByItemID[InternalAPIType, CosmosAPIType](ctx, d.ContainerClient, partitionKey, cosmosID)
}

func (d *NestedCosmosResourceCRUD[InternalAPIType, InternalAPITypePointer, CosmosAPIType]) Get(ctx context.Context, resourceID string) (*InternalAPIType, error) {
	completeResourceID, err := d.makeResourceIDPath(resourceID)
	if err != nil {
		return nil, fmt.Errorf("failed to make ResourceID path for '%s': %w", resourceID, err)
	}
	partitionKey, err := d.partitionKeyDeriver.PartitionKey(d.ParentResourceID, resourceID)
	if err != nil {
		return nil, err
	}

	return get[InternalAPIType, CosmosAPIType](ctx, d.ContainerClient, partitionKey, completeResourceID)
}

func (d *NestedCosmosResourceCRUD[InternalAPIType, InternalAPITypePointer, CosmosAPIType]) List(ctx context.Context, options *DBClientListResourceDocsOptions) (DBClientIterator[InternalAPIType], error) {
	partitionKey, err := d.partitionKeyDeriver.PartitionKey(d.ParentResourceID, "")
	if err != nil {
		return nil, err
	}

	if d.ParentResourceID == nil {
		// Top-level list: no path prefix to scope by, only the resource type
		// filter. The deriver returned whatever partition key (typically "")
		// makes this a cross-partition query on its container.
		return list[InternalAPIType, CosmosAPIType](ctx, d.ContainerClient, partitionKey, &d.ResourceType, nil, options, false)
	}

	prefix, err := d.makeResourceIDPath("")
	if err != nil {
		return nil, fmt.Errorf("failed to make ResourceID path for '%s': %w", d.ParentResourceID.ResourceGroupName, err)
	}

	return list[InternalAPIType, CosmosAPIType](ctx, d.ContainerClient, partitionKey, &d.ResourceType, prefix, options, false)
}

func (d *NestedCosmosResourceCRUD[InternalAPIType, InternalAPITypePointer, CosmosAPIType]) AddCreateToTransaction(ctx context.Context, transaction DBTransaction, newObj *InternalAPIType, opts *azcosmos.TransactionalBatchItemOptions) (string, error) {
	return addCreateToTransaction[InternalAPIType, CosmosAPIType, InternalAPITypePointer](ctx, transaction, newObj, opts)
}

func (d *NestedCosmosResourceCRUD[InternalAPIType, InternalAPITypePointer, CosmosAPIType]) AddReplaceToTransaction(ctx context.Context, transaction DBTransaction, newObj *InternalAPIType, opts *azcosmos.TransactionalBatchItemOptions) (string, error) {
	return addReplaceToTransaction[InternalAPIType, CosmosAPIType, InternalAPITypePointer](ctx, transaction, newObj, opts)
}

func (d *NestedCosmosResourceCRUD[InternalAPIType, InternalAPITypePointer, CosmosAPIType]) Create(ctx context.Context, newObj *InternalAPIType, options *azcosmos.ItemOptions) (*InternalAPIType, error) {
	return create[InternalAPIType, CosmosAPIType, InternalAPITypePointer](ctx, d.ContainerClient, newObj, options)
}

func (d *NestedCosmosResourceCRUD[InternalAPIType, InternalAPITypePointer, CosmosAPIType]) Replace(ctx context.Context, newObj *InternalAPIType, options *azcosmos.ItemOptions) (*InternalAPIType, error) {
	return replace[InternalAPIType, CosmosAPIType, InternalAPITypePointer](ctx, d.ContainerClient, newObj, options)
}

func (d *NestedCosmosResourceCRUD[InternalAPIType, InternalAPITypePointer, CosmosAPIType]) Delete(ctx context.Context, resourceName string) error {
	return d.delete(ctx, resourceName, nil)
}

func (d *NestedCosmosResourceCRUD[InternalAPIType, InternalAPITypePointer, CosmosAPIType]) DeleteWithETag(ctx context.Context, resourceName string, expectedETag azcore.ETag) error {
	return d.delete(ctx, resourceName, &expectedETag)
}

func (d *NestedCosmosResourceCRUD[InternalAPIType, InternalAPITypePointer, CosmosAPIType]) delete(ctx context.Context, resourceName string, expectedETag *azcore.ETag) error {
	completeResourceID, err := d.makeResourceIDPath(resourceName)
	if err != nil {
		return fmt.Errorf("failed to make ResourceID path for '%s': %w", resourceName, err)
	}
	partitionKey, err := d.partitionKeyDeriver.PartitionKey(d.ParentResourceID, resourceName)
	if err != nil {
		return err
	}

	cosmosID, err := coreapi.ResourceIDToCosmosID(completeResourceID)
	if err != nil {
		return err
	}
	return softDeleteByCosmosID(ctx, d.ContainerClient, partitionKey, cosmosID, expectedETag)
}
