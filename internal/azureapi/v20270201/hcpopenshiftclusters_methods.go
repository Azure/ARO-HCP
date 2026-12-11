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

package v20270201

import (
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/metadataapihelpers"
	"github.com/Azure/ARO-HCP/internal/azureapi/v20270201/generated"
)

type HcpOpenShiftCluster struct {
	generated.HcpOpenShiftCluster
}

var _ coreapi.VersionedCreatableResource[coreapi.Cluster] = &HcpOpenShiftCluster{}

func (h *HcpOpenShiftCluster) NewExternal() any {
	return &HcpOpenShiftCluster{}
}

func (h *HcpOpenShiftCluster) ClearReadOnlyFields() {
	if h == nil {
		return
	}
	// Keep Name for path mismatch validation and preflight routing.
	h.ID = nil
	h.Type = nil
	h.SystemData = nil
	clearReadOnlyIdentityFields(h.Identity)
	if h.Properties != nil {
		h.Properties.ProvisioningState = nil
		h.Properties.Console = nil
		h.Properties.Status = nil
		if h.Properties.DNS != nil {
			h.Properties.DNS.BaseDomain = nil
		}
		if h.Properties.API != nil {
			h.Properties.API.URL = nil
		}
		if h.Properties.Platform != nil {
			h.Properties.Platform.IssuerURL = nil
		}
	}
}

func clearReadOnlyIdentityFields(identity *generated.ManagedServiceIdentity) {
	if identity == nil {
		return
	}
	identity.PrincipalID = nil
	identity.TenantID = nil
	for _, assigned := range identity.UserAssignedIdentities {
		if assigned != nil {
			assigned.ClientID = nil
			assigned.PrincipalID = nil
		}
	}
}

func SetDefaultValuesCluster(obj *HcpOpenShiftCluster) {
	if obj.Properties == nil {
		obj.Properties = &generated.HcpOpenShiftClusterProperties{}
	}
	if obj.Properties.Version == nil {
		obj.Properties.Version = &generated.VersionProfile{}
	}
	if obj.Properties.Version.ChannelGroup == nil {
		obj.Properties.Version.ChannelGroup = ptr.To(coreapi.DefaultClusterVersionChannelGroup)
	}
	if obj.Properties.Network == nil {
		obj.Properties.Network = &generated.NetworkProfile{}
	}
	if obj.Properties.Network.NetworkType == nil {
		obj.Properties.Network.NetworkType = ptr.To(generated.NetworkTypeOVNKubernetes)
	}
	if obj.Properties.Network.PodCIDR == nil {
		obj.Properties.Network.PodCIDR = ptr.To(coreapi.DefaultClusterNetworkPodCIDR)
	}
	if obj.Properties.Network.ServiceCIDR == nil {
		obj.Properties.Network.ServiceCIDR = ptr.To(coreapi.DefaultClusterNetworkServiceCIDR)
	}
	if obj.Properties.Network.MachineCIDR == nil {
		obj.Properties.Network.MachineCIDR = ptr.To(coreapi.DefaultClusterNetworkMachineCIDR)
	}
	if obj.Properties.Network.HostPrefix == nil {
		obj.Properties.Network.HostPrefix = ptr.To(coreapi.DefaultClusterNetworkHostPrefix)
	}
	if obj.Properties.API == nil {
		obj.Properties.API = &generated.APIProfile{}
	}
	if obj.Properties.API.Visibility == nil {
		obj.Properties.API.Visibility = ptr.To(generated.VisibilityPublic)
	}
	if obj.Properties.Ingress == nil {
		obj.Properties.Ingress = &generated.IngressProfile{}
	}
	if obj.Properties.Ingress.Type == nil {
		obj.Properties.Ingress.Type = ptr.To(generated.IngressTypePublic)
	}
	if obj.Properties.Platform == nil {
		obj.Properties.Platform = &generated.PlatformProfile{}
	}
	if obj.Properties.Platform.OutboundType == nil {
		obj.Properties.Platform.OutboundType = ptr.To(generated.OutboundTypeLoadBalancer)
	}
	if obj.Properties.Platform.ManagedResourceGroup == nil || len(*obj.Properties.Platform.ManagedResourceGroup) == 0 {
		clusterName := ptr.Deref(obj.Name, "")
		if len(clusterName) >= 45 {
			clusterName = clusterName[:45]
		}
		obj.Properties.Platform.ManagedResourceGroup = ptr.To("arohcp-" + clusterName + "-" + uuid.New().String())
	}
	if obj.Properties.Autoscaling == nil {
		obj.Properties.Autoscaling = &generated.ClusterAutoscalingProfile{}
	}
	if obj.Properties.Autoscaling.MaxPodGracePeriodSeconds == nil {
		obj.Properties.Autoscaling.MaxPodGracePeriodSeconds = ptr.To(coreapi.DefaultClusterMaxPodGracePeriodSeconds)
	}
	if obj.Properties.Autoscaling.MaxNodeProvisionTimeSeconds == nil {
		obj.Properties.Autoscaling.MaxNodeProvisionTimeSeconds = ptr.To(coreapi.DefaultClusterMaxNodeProvisionTimeSeconds)
	}
	if obj.Properties.Autoscaling.PodPriorityThreshold == nil {
		obj.Properties.Autoscaling.PodPriorityThreshold = ptr.To(coreapi.DefaultClusterPodPriorityThreshold)
	}
	if obj.Properties.Etcd == nil {
		obj.Properties.Etcd = &generated.EtcdProfile{}
	}
	if obj.Properties.Etcd.DataEncryption == nil {
		obj.Properties.Etcd.DataEncryption = &generated.EtcdDataEncryptionProfile{}
	}
	if obj.Properties.ClusterImageRegistry == nil {
		obj.Properties.ClusterImageRegistry = &generated.ClusterImageRegistryProfile{}
	}
	if obj.Properties.ClusterImageRegistry.State == nil {
		obj.Properties.ClusterImageRegistry.State = ptr.To(generated.ClusterImageRegistryStateEnabled)
	}
	if obj.Properties.CryptoRestrictions == nil {
		obj.Properties.CryptoRestrictions = ptr.To(generated.CryptoRestrictionsNone)
	}
}

func newVersionProfile(from *coreapi.VersionProfile) generated.VersionProfile {
	if from == nil {
		return generated.VersionProfile{}
	}
	return generated.VersionProfile{
		ID:           metadataapihelpers.PtrOrNil(from.ID),
		ChannelGroup: metadataapihelpers.PtrOrNil(from.ChannelGroup),
	}
}

func newDNSProfile(from *coreapi.CustomerDNSProfile, from2 *coreapi.ServiceProviderDNSProfile) generated.DNSProfile {
	if from == nil {
		return generated.DNSProfile{}
	}
	return generated.DNSProfile{
		BaseDomain:       metadataapihelpers.PtrOrNil(from2.BaseDomain),
		BaseDomainPrefix: metadataapihelpers.PtrOrNil(from.BaseDomainPrefix),
	}
}

func newNetworkProfile(from *coreapi.NetworkProfile) generated.NetworkProfile {
	if from == nil {
		return generated.NetworkProfile{}
	}
	return generated.NetworkProfile{
		NetworkType: metadataapihelpers.PtrOrNil(generated.NetworkType(from.NetworkType)),
		PodCIDR:     metadataapihelpers.PtrOrNil(from.PodCIDR),
		ServiceCIDR: metadataapihelpers.PtrOrNil(from.ServiceCIDR),
		MachineCIDR: metadataapihelpers.PtrOrNil(from.MachineCIDR),
		// Use Ptr (not PtrOrNil) to ensure int32 zero value is preserved in JSON response.
		HostPrefix: metadataapihelpers.Ptr(from.HostPrefix),
	}
}

func newConsoleProfile(from *coreapi.ServiceProviderConsoleProfile) generated.ConsoleProfile {
	if from == nil {
		return generated.ConsoleProfile{}
	}
	return generated.ConsoleProfile{
		URL: metadataapihelpers.PtrOrNil(from.URL),
	}
}

func newAPIProfile(from *coreapi.CustomerAPIProfile, from2 *coreapi.ServiceProviderAPIProfile) generated.APIProfile {
	if from == nil {
		return generated.APIProfile{}
	}
	return generated.APIProfile{
		URL:             metadataapihelpers.PtrOrNil(from2.URL),
		Visibility:      metadataapihelpers.PtrOrNil(generated.Visibility(from.Visibility)),
		AuthorizedCIDRs: metadataapihelpers.StringSliceToStringPtrSlice(from.AuthorizedCIDRs),
	}
}

func newIngressProfile(from *coreapi.CustomerIngressProfile) generated.IngressProfile {
	if from == nil {
		return generated.IngressProfile{}
	}
	return generated.IngressProfile{
		Type: metadataapihelpers.PtrOrNil(generated.IngressType(from.Type)),
	}
}

func newPlatformProfile(from *coreapi.CustomerPlatformProfile, from2 *coreapi.ServiceProviderPlatformProfile) generated.PlatformProfile {
	if from == nil {
		return generated.PlatformProfile{}
	}
	return generated.PlatformProfile{
		ManagedResourceGroup:    metadataapihelpers.PtrOrNil(from.ManagedResourceGroup),
		SubnetID:                metadataapihelpers.ResourceIDToStringPtr(from.SubnetID),
		VnetIntegrationSubnetID: metadataapihelpers.ResourceIDToStringPtr(from.VnetIntegrationSubnetID),
		OutboundType:            metadataapihelpers.PtrOrNil(generated.OutboundType(from.OutboundType)),
		NetworkSecurityGroupID:  metadataapihelpers.ResourceIDToStringPtr(from.NetworkSecurityGroupID),
		OperatorsAuthentication: metadataapihelpers.PtrOrNil(newOperatorsAuthenticationProfile(&from.OperatorsAuthentication)),
		ContainerRegistry:       newContainerRegistryProfile(from.ContainerRegistry.PullManagedIdentity),
		IssuerURL:               metadataapihelpers.PtrOrNil(from2.IssuerURL),
	}
}

func newContainerRegistryProfile(from *azcorearm.ResourceID) *generated.ContainerRegistryProfile {
	if from == nil {
		return nil
	}
	return &generated.ContainerRegistryProfile{
		ManagedIdentity: metadataapihelpers.ResourceIDToStringPtr(from),
	}
}

func newClusterAutoscalingProfile(from *coreapi.ClusterAutoscalingProfile) generated.ClusterAutoscalingProfile {
	if from == nil {
		return generated.ClusterAutoscalingProfile{}
	}
	return generated.ClusterAutoscalingProfile{
		// Use Ptr (not PtrOrNil) for int32 fields where zero is a valid user value,
		// ensuring explicit zeros are preserved in JSON responses.
		MaxNodeProvisionTimeSeconds: metadataapihelpers.Ptr(from.MaxNodeProvisionTimeSeconds),
		MaxNodesTotal:               metadataapihelpers.PtrOrNil(from.MaxNodesTotal),
		MaxPodGracePeriodSeconds:    metadataapihelpers.Ptr(from.MaxPodGracePeriodSeconds),
		PodPriorityThreshold:        metadataapihelpers.Ptr(from.PodPriorityThreshold),
	}
}

func newEtcdProfile(from *coreapi.EtcdProfile) generated.EtcdProfile {
	if from == nil {
		return generated.EtcdProfile{}
	}
	return generated.EtcdProfile{
		DataEncryption: metadataapihelpers.PtrOrNil(newEtcdDataEncryptionProfile(&from.DataEncryption)),
	}
}
func newEtcdDataEncryptionProfile(from *coreapi.EtcdDataEncryptionProfile) generated.EtcdDataEncryptionProfile {
	if from == nil {
		return generated.EtcdDataEncryptionProfile{}
	}
	return generated.EtcdDataEncryptionProfile{
		CustomerManaged:   newCustomerManagedEncryptionProfile(from.CustomerManaged),
		KeyManagementMode: metadataapihelpers.PtrOrNil(generated.EtcdDataEncryptionKeyManagementModeType(from.KeyManagementMode)),
	}
}
func newCustomerManagedEncryptionProfile(from *coreapi.CustomerManagedEncryptionProfile) *generated.CustomerManagedEncryptionProfile {
	if from == nil {
		return nil
	}
	return &generated.CustomerManagedEncryptionProfile{
		Kms:            metadataapihelpers.PtrOrNil(newKmsEncryptionProfile(from.Kms)),
		EncryptionType: metadataapihelpers.PtrOrNil(generated.CustomerManagedEncryptionType(from.EncryptionType)),
	}
}
func newKmsEncryptionProfile(from *coreapi.KmsEncryptionProfile) generated.KmsEncryptionProfile {
	if from == nil {
		return generated.KmsEncryptionProfile{}
	}
	return generated.KmsEncryptionProfile{
		ActiveKey:    metadataapihelpers.PtrOrNil(newKmsKey(&from.ActiveKey)),
		KeyVaultType: metadataapihelpers.PtrOrNil(generated.KmsKeyVaultType(from.KeyVaultType)),
		VaultName:    metadataapihelpers.PtrOrNil(from.ActiveKey.VaultName),
		Visibility:   metadataapihelpers.PtrOrNil(generated.KeyVaultVisibility(from.Visibility)),
	}
}
func newKmsKey(from *coreapi.KmsKey) generated.KmsKey {
	if from == nil {
		return generated.KmsKey{}
	}
	return generated.KmsKey{
		Name:    metadataapihelpers.PtrOrNil(from.Name),
		Version: metadataapihelpers.PtrOrNil(from.Version),
	}
}

func newConditions(from []metav1.Condition) []*generated.Condition {
	if from == nil {
		return nil
	}

	out := make([]*generated.Condition, 0, len(from))
	for i := range from {
		c := from[i]
		cond := &generated.Condition{
			Type:    metadataapihelpers.Ptr(generated.ConditionType(c.Type)),
			Status:  metadataapihelpers.Ptr(generated.StatusType(c.Status)),
			Reason:  metadataapihelpers.Ptr(c.Reason),
			Message: metadataapihelpers.Ptr(c.Message),
		}
		if !c.LastTransitionTime.IsZero() {
			t := c.LastTransitionTime.Time
			cond.LastTransitionTime = &t
		}
		out = append(out, cond)
	}

	return out
}

func newActiveVersions(from []coreapi.HCPClusterActiveVersion) []*generated.ClusterActiveVersion {
	if len(from) == 0 {
		return nil
	}
	out := make([]*generated.ClusterActiveVersion, 0, len(from))
	for _, av := range from {
		if av.Version == "" {
			continue
		}
		out = append(out, &generated.ClusterActiveVersion{
			Version: metadataapihelpers.PtrOrNil(av.Version),
		})
	}
	return out
}

func newClusterResourceStatus(from *coreapi.ClusterStatus) *generated.ClusterResourceStatus {
	if from == nil {
		return nil
	}
	conditions := newConditions(from.UserFacingConditions)
	activeVersions := newActiveVersions(from.ActiveVersions)
	if conditions == nil && activeVersions == nil {
		return nil
	}
	return &generated.ClusterResourceStatus{
		Conditions:     conditions,
		ActiveVersions: activeVersions,
	}
}

func newClusterImageRegistryProfile(from *coreapi.ClusterImageRegistryProfile) generated.ClusterImageRegistryProfile {
	if from == nil {
		return generated.ClusterImageRegistryProfile{}
	}
	return generated.ClusterImageRegistryProfile{
		State: metadataapihelpers.PtrOrNil(generated.ClusterImageRegistryState(from.State)),
	}
}

func newImageDigestMirrors(from []coreapi.ImageDigestMirror) []*generated.ImageDigestMirror {
	if from == nil {
		return nil
	}
	out := make([]*generated.ImageDigestMirror, 0, len(from))
	for _, item := range from {
		out = append(out, &generated.ImageDigestMirror{
			Source:  metadataapihelpers.PtrOrNil(item.Source),
			Mirrors: metadataapihelpers.StringSliceToStringPtrSlice(item.Mirrors),
		})
	}
	return out
}

// newAutoNodeProfile omits inactive AutoNode state from responses.
func newAutoNodeProfile(autoNode coreapi.AutoNodeMode) *generated.AutoNodeProfile {
	if autoNode != coreapi.AutoNodeKarpenter {
		return nil
	}
	return &generated.AutoNodeProfile{Mode: ptr.To(generated.AutoNodeModeEnabled)}
}

func newOperatorsAuthenticationProfile(from *coreapi.OperatorsAuthenticationProfile) generated.OperatorsAuthenticationProfile {
	if from == nil {
		return generated.OperatorsAuthenticationProfile{}
	}
	return generated.OperatorsAuthenticationProfile{
		UserAssignedIdentities: metadataapihelpers.PtrOrNil(newUserAssignedIdentitiesProfile(&from.UserAssignedIdentities)),
	}
}

func newUserAssignedIdentitiesProfile(from *coreapi.UserAssignedIdentitiesProfile) generated.UserAssignedIdentitiesProfile {
	if from == nil {
		return generated.UserAssignedIdentitiesProfile{}
	}
	return generated.UserAssignedIdentitiesProfile{
		ControlPlaneOperators:  metadataapihelpers.ResourceIDMapToStringPtrMap(from.ControlPlaneOperators),
		DataPlaneOperators:     metadataapihelpers.ResourceIDMapToStringPtrMap(from.DataPlaneOperators),
		ServiceManagedIdentity: metadataapihelpers.ResourceIDToStringPtr(from.ServiceManagedIdentity),
	}
}

func newSystemData(from *coreapi.SystemData) generated.SystemData {
	if from == nil {
		return generated.SystemData{}
	}
	return generated.SystemData{
		CreatedBy:          metadataapihelpers.PtrOrNil(from.CreatedBy),
		CreatedByType:      metadataapihelpers.PtrOrNil(generated.CreatedByType(from.CreatedByType)),
		CreatedAt:          from.CreatedAt,
		LastModifiedBy:     metadataapihelpers.PtrOrNil(from.LastModifiedBy),
		LastModifiedByType: metadataapihelpers.PtrOrNil(generated.CreatedByType(from.LastModifiedByType)),
		LastModifiedAt:     from.LastModifiedAt,
	}
}

func newManagedServiceIdentity(from *coreapi.ManagedServiceIdentity) *generated.ManagedServiceIdentity {
	if from == nil {
		return nil
	}
	return &generated.ManagedServiceIdentity{
		Type:                   metadataapihelpers.PtrOrNil(generated.ManagedServiceIdentityType(from.Type)),
		PrincipalID:            metadataapihelpers.PtrOrNil(from.PrincipalID),
		TenantID:               metadataapihelpers.PtrOrNil(from.TenantID),
		UserAssignedIdentities: convertUserAssignedIdentities(from.UserAssignedIdentities),
	}
}

// NewCluster converts an internal representation to this API version.
// If from is nil, returns a defaulted external object for use on the write path
// where defaults are applied before unmarshaling the request body.
func (v version) NewCluster(from *coreapi.Cluster) coreapi.VersionedCluster {
	if from == nil {
		ret := &HcpOpenShiftCluster{}
		SetDefaultValuesCluster(ret)
		return ret
	}

	idString := ""
	if from.ResourceID != nil {
		idString = from.ResourceID.String()
	}

	out := &HcpOpenShiftCluster{
		generated.HcpOpenShiftCluster{
			ID:         metadataapihelpers.PtrOrNil(idString),
			Name:       metadataapihelpers.PtrOrNil(from.Name),
			Type:       metadataapihelpers.PtrOrNil(from.Type),
			SystemData: metadataapihelpers.PtrOrNil(newSystemData(from.SystemData)),
			Location:   metadataapihelpers.PtrOrNil(from.Location),
			Tags:       metadataapihelpers.StringMapToStringPtrMap(from.Tags),
			Properties: &generated.HcpOpenShiftClusterProperties{
				ProvisioningState: metadataapihelpers.PtrOrNil(generated.ProvisioningState(from.ServiceProviderProperties.ProvisioningState)),
				Version:           metadataapihelpers.PtrOrNil(newVersionProfile(&from.CustomerProperties.Version)),
				DNS:               metadataapihelpers.PtrOrNil(newDNSProfile(&from.CustomerProperties.DNS, &from.ServiceProviderProperties.DNS)),
				Network:           metadataapihelpers.PtrOrNil(newNetworkProfile(&from.CustomerProperties.Network)),
				Console:           metadataapihelpers.PtrOrNil(newConsoleProfile(&from.ServiceProviderProperties.Console)),
				API:               metadataapihelpers.PtrOrNil(newAPIProfile(&from.CustomerProperties.API, &from.ServiceProviderProperties.API)),
				Ingress:           metadataapihelpers.PtrOrNil(newIngressProfile(&from.CustomerProperties.Ingress)),
				Platform:          metadataapihelpers.PtrOrNil(newPlatformProfile(&from.CustomerProperties.Platform, &from.ServiceProviderProperties.Platform)),
				Autoscaling:       metadataapihelpers.PtrOrNil(newClusterAutoscalingProfile(&from.CustomerProperties.Autoscaling)),
				// Use Ptr (not PtrOrNil) to ensure int32 zero value is preserved in JSON response.
				NodeDrainTimeoutMinutes: metadataapihelpers.Ptr(from.CustomerProperties.NodeDrainTimeoutMinutes),
				ClusterImageRegistry:    metadataapihelpers.PtrOrNil(newClusterImageRegistryProfile(&from.CustomerProperties.ClusterImageRegistry)),
				Etcd:                    metadataapihelpers.PtrOrNil(newEtcdProfile(&from.CustomerProperties.Etcd)),
				ImageDigestMirrors:      newImageDigestMirrors(from.CustomerProperties.ImageDigestMirrors),
				Status:                  newClusterResourceStatus(&from.Status),
				CryptoRestrictions:      metadataapihelpers.PtrOrNil(generated.CryptoRestrictions(from.CustomerProperties.CryptoRestrictions)),
				AutoNode:                newAutoNodeProfile(from.ServiceProviderProperties.ExperimentalFeatures.AutoNode),
			},
			Identity: newManagedServiceIdentity(from.Identity),
		},
	}

	return out
}

func (c *HcpOpenShiftCluster) GetVersion() coreapi.Version {
	return versionedInterface
}

func (c *HcpOpenShiftCluster) ConvertToInternal(existing *coreapi.Cluster) (*coreapi.Cluster, error) {
	out := &coreapi.Cluster{}
	errs := field.ErrorList{}

	// Reject null on required fields. On the PATCH path, JSON merge-patch
	// converts explicit null to a nil pointer. On the PUT path, defaults
	// are applied before the request body so nil here means the user
	// explicitly sent null (mergo does not override with nil).
	if c.Properties != nil {
		if c.Properties.Network != nil && c.Properties.Network.HostPrefix == nil {
			errs = append(errs, field.Required(field.NewPath("properties", "network", "hostPrefix"), "field cannot be null"))
		}
		if c.Properties.Autoscaling != nil {
			if c.Properties.Autoscaling.MaxPodGracePeriodSeconds == nil {
				errs = append(errs, field.Required(field.NewPath("properties", "autoscaling", "maxPodGracePeriodSeconds"), "field cannot be null"))
			}
			if c.Properties.Autoscaling.MaxNodeProvisionTimeSeconds == nil {
				errs = append(errs, field.Required(field.NewPath("properties", "autoscaling", "maxNodeProvisionTimeSeconds"), "field cannot be null"))
			}
			if c.Properties.Autoscaling.PodPriorityThreshold == nil {
				errs = append(errs, field.Required(field.NewPath("properties", "autoscaling", "podPriorityThreshold"), "field cannot be null"))
			}
		}
		if c.Properties.Etcd != nil && c.Properties.Etcd.DataEncryption != nil && c.Properties.Etcd.DataEncryption.CustomerManaged != nil && c.Properties.Etcd.DataEncryption.CustomerManaged.Kms != nil {
			if c.Properties.Etcd.DataEncryption.CustomerManaged.Kms.Visibility == nil {
				errs = append(errs, field.Required(field.NewPath("properties", "etcd", "dataEncryption", "customerManaged", "kms", "visibility"), "field cannot be null"))
			}
		}
		if c.Properties.Platform != nil {
			// Nil requiredness is feature-aware and checked by cluster validation.
			if c.Properties.Platform.VnetIntegrationSubnetID != nil && len(*c.Properties.Platform.VnetIntegrationSubnetID) == 0 {
				errs = append(errs, field.Invalid(field.NewPath("properties", "platform", "vnetIntegrationSubnetId"), "", "field cannot be empty string"))
			}
		}
	}

	if c.ID != nil {
		out.ID = metadataapi.Must(azcorearm.ParseResourceID(strings.ToLower(*c.ID)))
		out.ResourceID = metadataapi.Must(azcorearm.ParseResourceID(strings.ToLower(*c.ID)))
	}
	if c.Name != nil {
		out.Name = *c.Name
	}
	if c.Type != nil {
		out.Type = *c.Type
	}
	if c.SystemData != nil {
		out.SystemData = &coreapi.SystemData{
			CreatedAt:      c.SystemData.CreatedAt,
			LastModifiedAt: c.SystemData.LastModifiedAt,
		}
		if c.SystemData.CreatedBy != nil {
			out.SystemData.CreatedBy = *c.SystemData.CreatedBy
		}
		if c.SystemData.CreatedByType != nil {
			out.SystemData.CreatedByType = coreapi.CreatedByType(*c.SystemData.CreatedByType)
		}
		if c.SystemData.LastModifiedBy != nil {
			out.SystemData.LastModifiedBy = *c.SystemData.LastModifiedBy
		}
		if c.SystemData.LastModifiedByType != nil {
			out.SystemData.LastModifiedByType = coreapi.CreatedByType(*c.SystemData.LastModifiedByType)
		}
	}
	if c.Location != nil {
		out.Location = *c.Location
	}
	out.Identity = normalizeManagedIdentity(c.Identity)
	// Per RPC-Patch-V1-04, the Tags field does NOT follow
	// JSON merge-patch (RFC 7396) semantics:
	//
	//   When Tags are patched, the tags from the request
	//   replace all existing tags for the resource
	//
	out.Tags = metadataapihelpers.StringPtrMapToStringMap(c.Tags)
	if c.Properties != nil {
		if c.Properties.ProvisioningState != nil {
			out.ServiceProviderProperties.ProvisioningState = coreapi.ProvisioningState(*c.Properties.ProvisioningState)
		}
		if c.Properties.Version != nil {
			normalizeVersion(c.Properties.Version, &out.CustomerProperties.Version)
		}
		if c.Properties.DNS != nil {
			normalizeDNS(c.Properties.DNS, &out.CustomerProperties.DNS, &out.ServiceProviderProperties.DNS)
		}
		if c.Properties.Network != nil {
			normalizeNetwork(c.Properties.Network, &out.CustomerProperties.Network)
		}
		if c.Properties.Console != nil {
			normalizeConsole(c.Properties.Console, &out.ServiceProviderProperties.Console)
		}
		if c.Properties.API != nil {
			normalizeAPI(c.Properties.API, &out.CustomerProperties.API, &out.ServiceProviderProperties.API)
		}
		if c.Properties.Ingress != nil {
			normalizeIngress(c.Properties.Ingress, &out.CustomerProperties.Ingress)
		}
		if c.Properties.Platform != nil {
			errs = append(errs, normalizePlatform(field.NewPath("properties", "platform"), c.Properties.Platform, &out.CustomerProperties.Platform, &out.ServiceProviderProperties.Platform)...)
			errs = append(errs, normalizeContainerRegistry(field.NewPath("properties", "platform", "containerRegistry"), c.Properties.Platform.ContainerRegistry, &out.CustomerProperties.Platform.ContainerRegistry.PullManagedIdentity)...)

		}
		if c.Properties.Autoscaling != nil {
			normalizeAutoscaling(c.Properties.Autoscaling, &out.CustomerProperties.Autoscaling)
		}
		out.CustomerProperties.NodeDrainTimeoutMinutes = metadataapihelpers.Deref(c.Properties.NodeDrainTimeoutMinutes)
		if c.Properties.ClusterImageRegistry != nil {
			normalizeClusterImageRegistry(c.Properties.ClusterImageRegistry, &out.CustomerProperties.ClusterImageRegistry)
		}
		if c.Properties.Etcd != nil {
			normalizeEtcd(c.Properties.Etcd, &out.CustomerProperties.Etcd)
		}
		if c.Properties.ImageDigestMirrors != nil {
			normalizeImageDigestMirrors(c.Properties.ImageDigestMirrors, &out.CustomerProperties.ImageDigestMirrors)
		}
		if c.Properties.CryptoRestrictions != nil {
			normalizeCryptoRestrictions(c.Properties.CryptoRestrictions, &out.CustomerProperties.CryptoRestrictions)
		}
		if c.Properties.AutoNode != nil {
			errs = append(errs, normalizeAutoNode(c.Properties.AutoNode, existing, out)...)
		}
	}

	if existing != nil {
		preserveUnknownClusterFields(existing, out)
	}

	return out, coreapi.CloudErrorFromFieldErrors(errs)
}

// preserveUnknownClusterFields copies customer-facing fields from existing that
// this API version doesn't know about. Currently empty — v20270201 is
// the latest version.
func preserveUnknownClusterFields(from, to *coreapi.Cluster) {
}

func normalizeManagedIdentity(identity *generated.ManagedServiceIdentity) *coreapi.ManagedServiceIdentity {
	if identity == nil {
		return nil
	}

	ret := &coreapi.ManagedServiceIdentity{}
	if identity.PrincipalID != nil {
		ret.PrincipalID = *identity.PrincipalID
	}
	if identity.TenantID != nil {
		ret.TenantID = *identity.TenantID
	}
	if identity.Type != nil {
		ret.Type = (coreapi.ManagedServiceIdentityType)(*identity.Type)
	}
	if identity.UserAssignedIdentities != nil {
		normalizeIdentityUserAssignedIdentities(identity.UserAssignedIdentities, &ret.UserAssignedIdentities)
	}

	return ret
}

func normalizeVersion(p *generated.VersionProfile, out *coreapi.VersionProfile) {
	out.ID = metadataapihelpers.Deref(p.ID)
	out.ChannelGroup = metadataapihelpers.Deref(p.ChannelGroup)
}

func normalizeDNS(p *generated.DNSProfile, out *coreapi.CustomerDNSProfile, out2 *coreapi.ServiceProviderDNSProfile) {
	out2.BaseDomain = metadataapihelpers.Deref(p.BaseDomain)
	out.BaseDomainPrefix = metadataapihelpers.Deref(p.BaseDomainPrefix)
}

func normalizeNetwork(p *generated.NetworkProfile, out *coreapi.NetworkProfile) {
	out.NetworkType = metadataapi.NetworkType(metadataapihelpers.Deref(p.NetworkType))
	out.PodCIDR = metadataapihelpers.Deref(p.PodCIDR)
	out.ServiceCIDR = metadataapihelpers.Deref(p.ServiceCIDR)
	out.MachineCIDR = metadataapihelpers.Deref(p.MachineCIDR)
	out.HostPrefix = metadataapihelpers.Deref(p.HostPrefix)
}

func normalizeConsole(p *generated.ConsoleProfile, out *coreapi.ServiceProviderConsoleProfile) {
	out.URL = metadataapihelpers.Deref(p.URL)
}

func normalizeAPI(p *generated.APIProfile, out *coreapi.CustomerAPIProfile, out2 *coreapi.ServiceProviderAPIProfile) {
	out2.URL = metadataapihelpers.Deref(p.URL)
	out.Visibility = metadataapi.Visibility(metadataapihelpers.Deref(p.Visibility))
	out.AuthorizedCIDRs = metadataapihelpers.StringPtrSliceToStringSlice(p.AuthorizedCIDRs)
}

func normalizeIngress(p *generated.IngressProfile, out *coreapi.CustomerIngressProfile) {
	out.Type = metadataapi.IngressType(metadataapihelpers.Deref(p.Type))
}

func normalizeCryptoRestrictions(p *generated.CryptoRestrictions, out *metadataapi.CryptoRestrictions) {
	*out = metadataapi.CryptoRestrictions(metadataapihelpers.Deref(p))
}

// normalizeAutoNode records a typed AutoNode request on the stored mode.
// Admission applies feature gating and rejects changes after creation.
//
// The typed mode is one input vocabulary. The legacy experimental tag is the
// other. This function records the typed intent on
// ExperimentalFeatures.AutoNode and never writes a tag. Admission reads the
// final request, typed intent or legacy tag, and enforces one contract for
// both vocabularies. A request that omits the typed field leaves the intent
// untouched. Admission then inherits the stored mode. The create-only
// stickiness matches BuildCSCluster's create-only AutoNode delivery.
func normalizeAutoNode(p *generated.AutoNodeProfile, existing *coreapi.Cluster, out *coreapi.Cluster) field.ErrorList {
	if p.Mode == nil {
		return nil
	}
	mode := *p.Mode
	if mode != generated.AutoNodeModeEnabled && mode != generated.AutoNodeModeDisabled {
		return field.ErrorList{field.Invalid(
			field.NewPath("properties", "autoNode", "mode"), mode,
			fmt.Sprintf("must be %q or %q", generated.AutoNodeModeEnabled, generated.AutoNodeModeDisabled),
		)}
	}

	var inherited coreapi.AutoNodeMode
	if existing != nil {
		inherited = existing.ServiceProviderProperties.ExperimentalFeatures.AutoNode
	}
	if mode == generated.AutoNodeModeDisabled {
		if inherited != coreapi.DefaultAutoNodeMode {
			return field.ErrorList{field.Invalid(
				field.NewPath("properties", "autoNode", "mode"), mode,
				"AutoNode cannot be changed after cluster creation",
			)}
		}
		// Disabled must not agree with a legacy tag that enables AutoNode.
		// Only an empty value does not conflict.
		return autoNodeTagConflicts(mode, out.Tags, func(v string) bool { return v == "" })
	}

	// Check for conflicts before the intent is recorded. An empty value or
	// the enabled value does not conflict.
	if errs := autoNodeTagConflicts(mode, out.Tags, func(v string) bool {
		return v == "" || v == string(coreapi.AutoNodeKarpenter)
	}); len(errs) > 0 {
		return errs
	}

	out.ServiceProviderProperties.ExperimentalFeatures.AutoNode = coreapi.AutoNodeKarpenter
	return nil
}

// autoNodeTagConflicts returns one error for each AutoNode tag key, in any
// letter case, that has a value that allowed does not accept. It does not
// change tags.
func autoNodeTagConflicts(mode generated.AutoNodeMode, tags map[string]string, allowed func(string) bool) field.ErrorList {
	var keys []string
	for k := range tags {
		if strings.EqualFold(k, metadataapi.TagClusterAutoNode) && !allowed(tags[k]) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	var errs field.ErrorList
	for _, k := range keys {
		errs = append(errs, field.Invalid(
			field.NewPath("properties", "autoNode", "mode"), mode,
			fmt.Sprintf("conflicts with tags[%s]=%s", k, tags[k]),
		))
	}
	return errs
}

func normalizePlatform(fldPath *field.Path, p *generated.PlatformProfile, out *coreapi.CustomerPlatformProfile, out2 *coreapi.ServiceProviderPlatformProfile) field.ErrorList {
	errs := field.ErrorList{}

	out.ManagedResourceGroup = metadataapihelpers.Deref(p.ManagedResourceGroup)
	if p.SubnetID != nil && len(*p.SubnetID) > 0 {
		if resourceID, err := azcorearm.ParseResourceID(*p.SubnetID); err != nil {
			errs = append(errs, field.Invalid(fldPath.Child("subnetID"), *p.SubnetID, err.Error()))
		} else {
			out.SubnetID = resourceID
		}
	} else {
		out.SubnetID = nil
	}
	out.OutboundType = metadataapi.OutboundType(metadataapihelpers.Deref(p.OutboundType))
	if p.VnetIntegrationSubnetID != nil && len(*p.VnetIntegrationSubnetID) > 0 {
		if resourceID, err := azcorearm.ParseResourceID(*p.VnetIntegrationSubnetID); err != nil {
			errs = append(errs, field.Invalid(fldPath.Child("vnetIntegrationSubnetId"), *p.VnetIntegrationSubnetID, err.Error()))
		} else {
			out.VnetIntegrationSubnetID = resourceID
		}
	}
	if p.NetworkSecurityGroupID != nil && len(*p.NetworkSecurityGroupID) > 0 {
		if resourceID, err := azcorearm.ParseResourceID(*p.NetworkSecurityGroupID); err != nil {
			errs = append(errs, field.Invalid(fldPath.Child("networkSecurityGroupID"), *p.NetworkSecurityGroupID, err.Error()))
		} else {
			out.NetworkSecurityGroupID = resourceID
		}
	} else {
		out.NetworkSecurityGroupID = nil
	}
	if p.OperatorsAuthentication != nil {
		errs = append(errs, normalizeOperatorsAuthentication(fldPath.Child("operatorsAuthentication"), p.OperatorsAuthentication, &out.OperatorsAuthentication)...)
	} else {
		out.OperatorsAuthentication = coreapi.OperatorsAuthenticationProfile{}
	}
	out2.IssuerURL = metadataapihelpers.Deref(p.IssuerURL)

	return errs
}

func normalizeContainerRegistry(fldPath *field.Path, p *generated.ContainerRegistryProfile, out **azcorearm.ResourceID) field.ErrorList {
	errs := field.ErrorList{}

	if p == nil || p.ManagedIdentity == nil {
		*out = nil
		return errs
	}

	mi := strings.TrimSpace(*p.ManagedIdentity)
	if mi == "" {
		errs = append(errs, field.Invalid(fldPath.Child("managedIdentity"), *p.ManagedIdentity, "must be a non-empty resource ID or null to clear"))
		return errs
	}

	resourceID, err := azcorearm.ParseResourceID(mi)
	if err != nil {
		errs = append(errs, field.Invalid(fldPath.Child("managedIdentity"), *p.ManagedIdentity, err.Error()))
	} else {
		*out = resourceID
	}

	return errs
}

func normalizeAutoscaling(p *generated.ClusterAutoscalingProfile, out *coreapi.ClusterAutoscalingProfile) {
	out.MaxNodeProvisionTimeSeconds = metadataapihelpers.Deref(p.MaxNodeProvisionTimeSeconds)
	out.MaxNodesTotal = metadataapihelpers.Deref(p.MaxNodesTotal)
	out.MaxPodGracePeriodSeconds = metadataapihelpers.Deref(p.MaxPodGracePeriodSeconds)
	out.PodPriorityThreshold = metadataapihelpers.Deref(p.PodPriorityThreshold)
}

func normalizeEtcd(p *generated.EtcdProfile, out *coreapi.EtcdProfile) {
	if p.DataEncryption != nil {
		normalizeEtcdDataEncryptionProfile(p.DataEncryption, &out.DataEncryption)
	} else {
		out.DataEncryption = coreapi.EtcdDataEncryptionProfile{}
	}
}

func normalizeEtcdDataEncryptionProfile(p *generated.EtcdDataEncryptionProfile, out *coreapi.EtcdDataEncryptionProfile) {
	if p.CustomerManaged != nil {
		if out.CustomerManaged == nil {
			out.CustomerManaged = &coreapi.CustomerManagedEncryptionProfile{}
		}
		normalizeCustomerManaged(p.CustomerManaged, out.CustomerManaged)
	} else {
		out.CustomerManaged = nil
	}
	out.KeyManagementMode = metadataapi.EtcdDataEncryptionKeyManagementModeType(metadataapihelpers.Deref(p.KeyManagementMode))
}

func normalizeCustomerManaged(p *generated.CustomerManagedEncryptionProfile, out *coreapi.CustomerManagedEncryptionProfile) {
	out.EncryptionType = metadataapi.CustomerManagedEncryptionType(metadataapihelpers.Deref(p.EncryptionType))
	if p.Kms != nil && p.Kms.ActiveKey != nil && (p.Kms.ActiveKey.Name != nil || p.Kms.ActiveKey.Version != nil) {
		if out.Kms == nil {
			out.Kms = &coreapi.KmsEncryptionProfile{}
		}

		normalizeActiveKey(p.Kms.ActiveKey, &out.Kms.ActiveKey)
		out.Kms.ActiveKey.VaultName = metadataapihelpers.Deref(p.Kms.VaultName)
		out.Kms.Visibility = metadataapi.KeyVaultVisibility(metadataapihelpers.Deref(p.Kms.Visibility))
		out.Kms.KeyVaultType = string(metadataapihelpers.Deref(p.Kms.KeyVaultType))
	} else {
		out.Kms = nil
	}
}

func normalizeActiveKey(p *generated.KmsKey, out *coreapi.KmsKey) {
	out.Name = metadataapihelpers.Deref(p.Name)
	out.Version = metadataapihelpers.Deref(p.Version)
}

func normalizeClusterImageRegistry(p *generated.ClusterImageRegistryProfile, out *coreapi.ClusterImageRegistryProfile) {
	out.State = metadataapi.ClusterImageRegistryState(metadataapihelpers.Deref(p.State))
}

func normalizeImageDigestMirror(p *generated.ImageDigestMirror, out *coreapi.ImageDigestMirror) {
	if p == nil {
		return
	}
	if p.Source != nil {
		out.Source = *p.Source
	}
	out.Mirrors = metadataapihelpers.StringPtrSliceToStringSlice(p.Mirrors)
	out.MirrorSourcePolicy = metadataapi.MirrorSourcePolicyAllowContactingSource
}

func normalizeImageDigestMirrors(p []*generated.ImageDigestMirror, out *[]coreapi.ImageDigestMirror) {
	slice := make([]coreapi.ImageDigestMirror, len(p))
	for i := range p {
		if p[i] != nil {
			normalizeImageDigestMirror(p[i], &slice[i])
		}
	}
	*out = slice
}

func normalizeOperatorsAuthentication(fldPath *field.Path, p *generated.OperatorsAuthenticationProfile, out *coreapi.OperatorsAuthenticationProfile) field.ErrorList {
	errs := field.ErrorList{}

	if p.UserAssignedIdentities != nil {
		errs = append(errs, normalizeUserAssignedIdentities(fldPath.Child("userAssignedIdentities"), p.UserAssignedIdentities, &out.UserAssignedIdentities)...)
	}
	return errs
}

func normalizeUserAssignedIdentities(fldPath *field.Path, p *generated.UserAssignedIdentitiesProfile, out *coreapi.UserAssignedIdentitiesProfile) field.ErrorList {
	errs := field.ErrorList{}

	switch {
	case p.ControlPlaneOperators != nil && out.ControlPlaneOperators == nil:
		out.ControlPlaneOperators = make(map[string]*azcorearm.ResourceID)
	case p.ControlPlaneOperators == nil && out.ControlPlaneOperators != nil:
		out.ControlPlaneOperators = nil
	}
	switch {
	case p.DataPlaneOperators != nil && out.DataPlaneOperators == nil:
		out.DataPlaneOperators = make(map[string]*azcorearm.ResourceID)
	case p.DataPlaneOperators == nil && out.DataPlaneOperators != nil:
		out.DataPlaneOperators = nil
	}

	errs = append(errs, metadataapihelpers.MergeStringPtrMapIntoResourceIDMap(fldPath.Child("controlPlaneOperators"), p.ControlPlaneOperators, &out.ControlPlaneOperators)...)
	errs = append(errs, metadataapihelpers.MergeStringPtrMapIntoResourceIDMap(fldPath.Child("dataPlaneOperators"), p.DataPlaneOperators, &out.DataPlaneOperators)...)
	if p.ServiceManagedIdentity != nil && len(*p.ServiceManagedIdentity) > 0 {
		if resourceID, err := azcorearm.ParseResourceID(*p.ServiceManagedIdentity); err != nil {
			errs = append(errs, field.Invalid(fldPath.Child("serviceManagedIdentity"), *p.ServiceManagedIdentity, err.Error()))
		} else {
			out.ServiceManagedIdentity = resourceID
		}
	}
	return errs
}

func normalizeIdentityUserAssignedIdentities(p map[string]*generated.UserAssignedIdentity, out *map[string]*coreapi.UserAssignedIdentity) {
	if *out == nil {
		*out = make(map[string]*coreapi.UserAssignedIdentity)
	}
	for key, value := range p {
		if value != nil {
			(*out)[key] = &coreapi.UserAssignedIdentity{
				ClientID:    value.ClientID,
				PrincipalID: value.PrincipalID,
			}
		} else {
			(*out)[key] = nil
		}
	}
}

func convertUserAssignedIdentities(from map[string]*coreapi.UserAssignedIdentity) map[string]*generated.UserAssignedIdentity {
	if from == nil {
		return nil
	}

	converted := make(map[string]*generated.UserAssignedIdentity)
	for key, value := range from {
		if value != nil {
			converted[key] = &generated.UserAssignedIdentity{
				ClientID:    value.ClientID,
				PrincipalID: value.PrincipalID,
			}
		} else {
			converted[key] = nil
		}
	}
	return converted
}
