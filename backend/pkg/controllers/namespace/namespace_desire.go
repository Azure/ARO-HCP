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

package namespace

import (
	"encoding/json"
	"fmt"
	"strings"

	ocmv1 "open-cluster-management.io/api/work/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/kubeapplierapihelpers"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/clusterresources"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const controlPlaneNamespaceManagedBy = "aro-hcp-clusters-service"

func buildNamespaceDesires(
	key controllerutils.HCPClusterKey,
	managementCluster *azcorearm.ResourceID,
	controllerName, desireName, envIdentifier, csClusterID, domainPrefix, clusterName string,
) (*kubeapplierapi.ApplyDesire, *kubeapplierapi.ReadDesire, error) {
	// Name and labels come from the cluster record, not from a Cluster Service fetch.
	namespaceName, labels, err := namespaceObject(desireName, envIdentifier, csClusterID, domainPrefix, clusterName)
	if err != nil {
		return nil, nil, err
	}
	// encoding/json emits struct fields in declaration order. metav1.ObjectMeta declares Name
	// before Labels, so the bytes have "name" before "labels". A map would sort labels first.
	// TestBuildNamespaceDesiresUsesClusterServiceObjectOrder asserts that order on these bytes.
	raw, err := json.Marshal(&corev1.Namespace{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Namespace",
			APIVersion: corev1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:   namespaceName,
			Labels: labels,
		},
	})
	if err != nil {
		return nil, nil, utils.TrackError(fmt.Errorf("marshal namespace %s: %w", desireName, err))
	}

	// The kube-applier target is the cluster-scoped v1 Namespace.
	target := kubeapplierapi.ResourceReference{
		Version:  "v1",
		Resource: "namespaces",
		Name:     namespaceName,
	}
	tags := map[string]string{kubeapplierapi.TagControllerName: controllerName}

	// Desire documents are cluster-scoped and partitioned by the management cluster.
	applyID, err := azcorearm.ParseResourceID(kubeapplierapihelpers.ToClusterScopedApplyDesireResourceIDString(
		key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, desireName,
	))
	if err != nil {
		return nil, nil, utils.TrackError(fmt.Errorf("parse ApplyDesire resource ID for %s: %w", desireName, err))
	}
	readID, err := azcorearm.ParseResourceID(kubeapplierapihelpers.ToClusterScopedReadDesireResourceIDString(
		key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, desireName,
	))
	if err != nil {
		return nil, nil, utils.TrackError(fmt.Errorf("parse ReadDesire resource ID for %s: %w", desireName, err))
	}
	partitionKey := strings.ToLower(managementCluster.String())

	// The ApplyDesire carries the SSA body. The ReadDesire names the same target and has no payload.
	apply := &kubeapplierapi.ApplyDesire{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   applyID,
			PartitionKey: partitionKey,
		},
		Spec: kubeapplierapi.ApplyDesireSpec{
			ManagementCluster: managementCluster,
			Type:              kubeapplierapi.ApplyDesireTypeServerSideApply,
			TargetItem:        target,
			ServerSideApply: &kubeapplierapi.ServerSideApplyConfig{
				KubeContent: &runtime.RawExtension{Raw: raw},
				// Same field manager Cluster Service's work-agent still uses, until ACM is removed.
				FieldManager: ptr.To(ocmv1.DefaultFieldManager),
			},
		},
		Tags: tags,
	}
	read := &kubeapplierapi.ReadDesire{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   readID,
			PartitionKey: partitionKey,
		},
		Spec: kubeapplierapi.ReadDesireSpec{
			ManagementCluster: managementCluster,
			TargetItem:        target,
		},
		Tags: tags,
	}
	return apply, read, nil
}

func namespaceObject(desireName, envIdentifier, csClusterID, domainPrefix, clusterName string) (string, map[string]string, error) {
	switch desireName {
	case clusterresources.DesireNameHostedClusterNamespace:
		return controllerutils.HostedClusterNamespace(envIdentifier, csClusterID), map[string]string{
			"api.openshift.com/environment": envIdentifier,
			"api.openshift.com/id":          csClusterID,
			// Cluster Service stores strings.ToLower(cluster.Name). The work-agent
			// still applies that value with the same field manager.
			"api.openshift.com/name": strings.ToLower(clusterName),
		}, nil
	case clusterresources.DesireNameControlPlaneNamespace:
		return controllerutils.HostedControlPlaneNamespace(envIdentifier, csClusterID, domainPrefix), map[string]string{
			"app.kubernetes.io/managed-by":    controlPlaneNamespaceManagedBy,
			"hypershift.openshift.io/cluster": csClusterID,
		}, nil
	default:
		return "", nil, fmt.Errorf("unsupported namespace desire %q", desireName)
	}
}

// OwnsDesire reports whether a desire tag belongs to one of the namespace controllers.
func OwnsDesire(tags map[string]string) bool {
	if tags == nil {
		return false
	}
	switch tags[kubeapplierapi.TagControllerName] {
	case HostedClusterNamespaceControllerName, ControlPlaneNamespaceControllerName:
		return true
	default:
		return false
	}
}
