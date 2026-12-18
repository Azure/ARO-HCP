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

package coreapi

import (
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
)

// NodePool represents a node pool resource for ARO HCP
// OpenShift clusters.
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type NodePool struct {
	// PartitionKey holds the lowercased subscriptionID.
	CosmosMetadata `json:"cosmosMetadata"`

	TrackedResource
	// Written by: Frontend PUT/PATCH NodePool, OperationNodePoolCreate, OperationNodePoolDelete, OperationNodePoolUpdate
	Properties NodePoolProperties `json:"properties,omitempty"`
	// Written by: Frontend PUT/PATCH/DELETE NodePool, NodePoolClusterServiceCreate, NodePoolDeletion* controllers, OperationNodePool* controllers
	ServiceProviderProperties NodePoolServiceProviderProperties `json:"serviceProviderProperties,omitempty"`
	Identity                  *ManagedServiceIdentity           `json:"identity,omitempty"`
	// Written by: NodePoolDegradedAggregator, NodePoolRequirementsValidAggregator
	Status NodePoolStatus `json:"status"`
}

// NodePoolStatus contains the observed state of the node pool.
type NodePoolStatus struct {
	// Conditions are the top-level NodePool status conditions.
	// Each Condition Type represents a condition and it should be unique among all conditions.
	// Written by: NodePoolDegradedAggregator
	// +optional
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// UserFacingConditions is a list of conditions that tracks user-facing node pool
	// conditions. Each Condition Type should be unique among all conditions.
	// The conditions here are exposed to the ARM API. This means that UserFacingConditions
	// must not contain any internal details. This also means the Type and Reason
	// values become part of the public API.
	// Addition of new conditions here should be done only when strictly necessary, sparingly and only done
	// when there is a clear benefit to doing so. We expect the number of conditions at this
	// level to be kept to a minimum.
	// Written by: NodePoolRequirementsValidAggregator
	// +optional
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	UserFacingConditions []metav1.Condition `json:"userFacingConditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// ActiveVersions are the active versions of the node pool, ordered newest first.
	// Written by: NodePoolActiveVersions
	// +optional
	// +listType=set
	ActiveVersions []HCPNodePoolActiveVersion `json:"activeVersions,omitempty"`
}

type HCPNodePoolActiveVersion struct {
	// Version is the user-facing version in x.y.z format (e.g., "4.20.8")
	// Written by: NodePoolActiveVersions
	Version string `json:"version,omitempty"`
}

var _ CosmosPersistable = &NodePool{}

// NodePoolProperties represents the property bag of a
// NodePool resource.
type NodePoolProperties struct {
	// Written by: Frontend PUT/PATCH/DELETE NodePool, OperationNodePoolCreate, OperationNodePoolDelete, OperationNodePoolUpdate
	ProvisioningState ProvisioningState `json:"provisioningState,omitempty"`
	// Written by: Frontend PUT/PATCH NodePool
	Version NodePoolVersionProfile `json:"version,omitempty"`
	// Written by: Frontend PUT/PATCH NodePool
	Platform NodePoolPlatformProfile `json:"platform,omitempty"`
	// Written by: Frontend PUT/PATCH NodePool
	Replicas int32 `json:"replicas,omitempty"`
	// Written by: Frontend PUT/PATCH NodePool
	AutoRepair bool `json:"autoRepair,omitempty"`
	// Written by: Frontend PUT/PATCH NodePool
	AutoScaling *NodePoolAutoScaling `json:"autoScaling,omitempty"`
	// Written by: Frontend PUT/PATCH NodePool
	Labels map[string]string `json:"labels,omitempty"`
	// Written by: Frontend PUT/PATCH NodePool
	Taints []Taint `json:"taints,omitempty"`
	// Written by: Frontend PUT/PATCH NodePool
	NodeDrainTimeoutMinutes *int32 `json:"nodeDrainTimeoutMinutes,omitempty"`
}

type NodePoolServiceProviderProperties struct {
	// Written by: Frontend PUT NodePool (Create), NodePoolClusterServiceCreate, NodePoolDeletionClusterServiceIDClearer
	ClusterServiceID *metadataapi.InternalID `json:"clusterServiceID,omitempty"`
	// Written by: Frontend PUT/PATCH/DELETE NodePool, OperationNodePoolCreate, OperationNodePoolDelete, OperationNodePoolUpdate
	ActiveOperationID string `json:"activeOperationId,omitempty"`
	// DeletionTimestamp is the timestamp at which the NodePool deletion was requested.
	// The timestamp is in UTC.
	// A nil value indicates that the NodePool deletion has not been requested.
	// Written by: Frontend DELETE NodePool
	DeletionTimestamp *metav1.Time `json:"deletionTimestamp,omitempty"`
	// ClusterServiceDeletionTimestamp is written when a dispatch of a Cluster
	// Service Delete NodePool request against Cluster Service for this node
	// pool has been handled.
	// Written by: NodePoolClusterServiceDeleteDispatch
	ClusterServiceDeletionTimestamp *metav1.Time `json:"clusterServiceDeletionTimestamp,omitempty"`

	// CreateOperationCompletionDeadline is the time by which the node pool creation operation must complete.
	// If it is not complete by this time, the operation will be marked as failed with the best message we can give at the time.
	// The default value is 60 minutes after the creation request is received.
	// When the subscription.HasRegisteredFeature(api.FeatureExperimentalReleaseFeatures), this value can be set
	// using the ExperimentalNodePoolTagPrefix + "max-creation-duration" tag, specified as a time.Duration.
	// The operation node pool create controller uses this value to decide about marking the install as failed.
	// The e2e tests set this value to one minute less than the default timeout.
	CreateOperationCompletionDeadline *metav1.Time `json:"createOperationCompletionDeadline,omitempty"`

	// UpdateOperationCompletionDeadline is the time by which the current node pool update must complete.
	// Admission resets it on each update to 90 minutes from the request, unless overridden
	// by the experimental max-update-duration tag (requires ExperimentalReleaseFeatures).
	// The update operation controller fails pending operations after this deadline,
	// including the current pending reasons in the returned error.
	// Written by: Frontend PUT/PATCH NodePool (via admission)
	UpdateOperationCompletionDeadline *metav1.Time `json:"updateOperationCompletionDeadline,omitempty"`

	// DeleteOperationCompletionTimeout is the experimental deletion budget projected
	// from the node pool's max-deletion-duration tag. Nil selects the default budget.
	// Written by: Frontend PUT/PATCH NodePool (via admission)
	DeleteOperationCompletionTimeout *time.Duration `json:"deleteOperationCompletionTimeout,omitempty"`
	// DeleteOperationCompletionDeadline is reset from each accepted deletion attempt,
	// using DeleteOperationCompletionTimeout or the default 50-minute budget.
	// Retries preserve deletion timestamps; a nil deadline leaves an existing operation unbounded.
	// Written by: Frontend DELETE Cluster/Subscription (cascade), Frontend DELETE NodePool
	DeleteOperationCompletionDeadline *metav1.Time `json:"deleteOperationCompletionDeadline,omitempty"`
	// MarketplaceImage overrides the default RHCOS image for node pool VMs with
	// an Azure Marketplace image. Set via the experimental tag
	// "aro-hcp.experimental.nodepool.marketplace-image" as a URN
	// (publisher:offer:sku:version). Immutable after creation.
	// Written by: Frontend PUT NodePool (Create) via admission
	MarketplaceImage *MarketplaceImage `json:"marketplaceImage,omitempty"`
}

// MarketplaceImage identifies an Azure Marketplace VM image by its URN components.
type MarketplaceImage struct {
	// Written by: Frontend PUT NodePool (Create) via admission
	Publisher string `json:"publisher"`
	// Written by: Frontend PUT NodePool (Create) via admission
	Offer string `json:"offer"`
	// Written by: Frontend PUT NodePool (Create) via admission
	SKU string `json:"sku"`
	// Written by: Frontend PUT NodePool (Create) via admission
	Version string `json:"version"`
}

// NodePoolVersionProfile represents the worker node pool version.
// Visbility for the entire struct is "read create update".
type NodePoolVersionProfile struct {
	ID           string `json:"id,omitempty"`
	ChannelGroup string `json:"channelGroup,omitempty"`
}

// NodePoolPlatformProfile represents a worker node pool configuration.
// Visibility for the entire struct is "read create".
type NodePoolPlatformProfile struct {
	// SubnetID is the resource ID of the subnet to use for this Node Pool's virtual machines.
	// * If SubnetID is nil on CREATE, mutation defaults it to the parent cluster's subnet.
	// * SubnetID must belong to the same VNet as the parent cluster's subnet.
	// * The same subnet may be used across Node Pools of the same cluster (and may match
	//   the parent cluster's subnet), but a subnet cannot be reused across different
	//   ARO-HCP Clusters.
	SubnetID               *azcorearm.ResourceID `json:"subnetId,omitempty"`
	VMSize                 string                `json:"vmSize,omitempty"`
	EnableEncryptionAtHost bool                  `json:"enableEncryptionAtHost"`
	OSDisk                 OSDiskProfile         `json:"osDisk"`
	// AvailabilityZone can be empty.
	// * If AvailabilityZone is not specified during creation, then the Node Pool is not part of any Availability Zone and the Node Pool's
	//   virtual machines are included in an Availability Set.
	// * If AvailabilityZone is specified, then the virtual machines are deployed as standalone instances in the specified Availability Zone.
	// * It must not be specified for Node Pools whose parent cluster is in an Azure location that does not support Availability Zones
	// * It is a logical Availability Zone
	// * It is optional during creation and immutable
	AvailabilityZone string `json:"availabilityZone,omitempty"`
	// IPForwarding controls Azure NIC source/destination address checking. Optional, immutable.
	// Written by: Frontend PUT NodePool (Create)
	IPForwarding metadataapi.IPForwarding `json:"ipForwarding,omitempty"`
}

// OSDiskProfile represents a OS Disk configuration.
// Visibility for the entire struct is "read create".
type OSDiskProfile struct {
	SizeGiB                *int32                             `json:"sizeGiB,omitempty"`
	DiskStorageAccountType metadataapi.DiskStorageAccountType `json:"diskStorageAccountType,omitempty"`
	// EncryptionSetID is the resource ID of the DiskEncryptionSet to use to encrypt the OS disk. It is optional.
	EncryptionSetID *azcorearm.ResourceID  `json:"encryptionSetId,omitempty"`
	DiskType        metadataapi.OsDiskType `json:"diskType,omitempty"`
}

// NodePoolAutoScaling represents a node pool autoscaling configuration.
// Visibility for the entire struct is "read create update".
// Min must be >= 1: a node pool cannot scale its replicas to zero, because the
// PodDisruptionBudgets HyperShift/OCP set on core workloads block draining the
// last nodes. Cluster Service rejects min_replica < 1 for that reason.
// TODO(OCPBUGS-85364): drop the floor to 0 once that is resolved.
// max=200 for both Min and Max when the node pool's Platform.AvailabilityZone is unset.
type NodePoolAutoScaling struct {
	Min int32 `json:"min,omitempty"`
	Max int32 `json:"max,omitempty"`
}

// Taint represents a Kubernetes taint for a node.
// Visibility for the entire struct is "read create update".
type Taint struct {
	Effect metadataapi.Effect `json:"effect,omitempty"`
	Key    string             `json:"key,omitempty"`
	Value  string             `json:"value,omitempty"`
}

func NewDefaultNodePool(resourceID *azcorearm.ResourceID, azureLocation string) *NodePool {
	return &NodePool{
		TrackedResource: NewTrackedResource(resourceID, azureLocation),
		Properties: NodePoolProperties{
			Version: NodePoolVersionProfile{
				ChannelGroup: DefaultNodePoolVersionChannelGroup,
			},
			Platform: NodePoolPlatformProfile{
				OSDisk: OSDiskProfile{
					SizeGiB:                ptr.To(DefaultNodePoolOSDiskSizeGiB),
					DiskStorageAccountType: metadataapi.DiskStorageAccountTypePremium_LRS,
					DiskType:               metadataapi.OsDiskTypeManaged,
				},
				IPForwarding: metadataapi.IPForwardingInterfaceAddressesOnly,
			},
			AutoRepair: true,
		},
	}
}

// EnsureDefaults fills in default values for fields that may be absent in
// Cosmos documents created before the field was introduced, or on the create
// and preflight paths where the internal type is constructed from external input.
// Only fields where the zero value is never valid user input are safe to default
// here (string enums). See the DDR at docs/api-version-defaults-and-storage.md.
//
// This method should be treated as append-only. Avoid removing defaulting
// rules until all Cosmos documents have been verified to contain the field.
func (np *NodePool) EnsureDefaults() {
	if len(np.Properties.Platform.OSDisk.DiskStorageAccountType) == 0 {
		np.Properties.Platform.OSDisk.DiskStorageAccountType = metadataapi.DiskStorageAccountTypePremium_LRS
	}
	if len(np.Properties.Platform.OSDisk.DiskType) == 0 {
		np.Properties.Platform.OSDisk.DiskType = metadataapi.OsDiskTypeManaged
	}
	if len(np.Properties.Platform.IPForwarding) == 0 {
		np.Properties.Platform.IPForwarding = metadataapi.IPForwardingInterfaceAddressesOnly
	}
}

func (nodePool *NodePool) validateSubnetID(cluster *Cluster) []CloudErrorBody {
	var errorDetails []CloudErrorBody

	if nodePool.Properties.Platform.SubnetID == nil {
		return nil
	}

	// Cluster and node pool subnet IDs have already passed syntax validation so
	// parsing should not fail. If parsing does somehow fail then skip the validation.

	clusterVNet := cluster.CustomerProperties.Platform.SubnetID.Parent.String()
	nodePoolVNet := nodePool.Properties.Platform.SubnetID.Parent.String()

	if !strings.EqualFold(nodePoolVNet, clusterVNet) {
		errorDetails = append(errorDetails, CloudErrorBody{
			Code:    CloudErrorCodeInvalidRequestContent,
			Message: fmt.Sprintf("Subnet '%s' must belong to the same VNet as the parent cluster VNet '%s'", nodePool.Properties.Platform.SubnetID, clusterVNet),
			Target:  "properties.platform.subnetId",
		})
	}

	return errorDetails
}

func (nodePool *NodePool) Validate(cluster *Cluster) []CloudErrorBody {
	var errorDetails []CloudErrorBody

	if cluster != nil {
		errorDetails = append(errorDetails, nodePool.validateSubnetID(cluster)...)
	}

	return errorDetails
}
