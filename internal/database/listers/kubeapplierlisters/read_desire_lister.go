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

package kubeapplierlisters

import (
	"context"
	"strings"

	"k8s.io/client-go/tools/cache"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/kubeapplierapihelpers"
	"github.com/Azure/ARO-HCP/internal/database/listers/listerutils"
)

// ReadDesireLister lists and gets ReadDesires from an informer's indexer.
type ReadDesireLister interface {
	List(ctx context.Context) ([]*kubeapplierapi.ReadDesire, error)
	GetForCluster(ctx context.Context, subscriptionID, resourceGroupName, clusterName, name string) (*kubeapplierapi.ReadDesire, error)
	GetForNodePool(ctx context.Context, subscriptionID, resourceGroupName, clusterName, nodePoolName, name string) (*kubeapplierapi.ReadDesire, error)
	GetForSystemAdminCredentialRequest(ctx context.Context, subscriptionID, resourceGroupName, clusterName, credentialRequestName, name string) (*kubeapplierapi.ReadDesire, error)
	GetForSystemAdminCredentialRevocation(ctx context.Context, subscriptionID, resourceGroupName, clusterName, revocationName, name string) (*kubeapplierapi.ReadDesire, error)
	GetForManagementCluster(ctx context.Context, stampIdentifier, name string) (*kubeapplierapi.ReadDesire, error)
	// GetByResourceID fetches a single ReadDesire by its full resource ID
	// string — the same lower-cased key the informer stores under. Callers that
	// derive the key generically (e.g. from a scope/parent resource ID) use this
	// parent-kind-agnostic accessor instead of the GetFor* helpers.
	GetByResourceID(ctx context.Context, resourceID string) (*kubeapplierapi.ReadDesire, error)
	ListForManagementCluster(ctx context.Context, managementClusterResourceID *azcorearm.ResourceID) ([]*kubeapplierapi.ReadDesire, error)
	ListForCluster(ctx context.Context, subscriptionID, resourceGroupName, clusterName string) ([]*kubeapplierapi.ReadDesire, error)
	ListForNodePool(ctx context.Context, subscriptionID, resourceGroupName, clusterName, nodePoolName string) ([]*kubeapplierapi.ReadDesire, error)
	ListForExternalAuth(ctx context.Context, subscriptionID, resourceGroupName, clusterName, externalAuthName string) ([]*kubeapplierapi.ReadDesire, error)
}

type readDesireLister struct {
	indexer cache.Indexer
}

func (l *readDesireLister) List(ctx context.Context) ([]*kubeapplierapi.ReadDesire, error) {
	return listerutils.ListAll[kubeapplierapi.ReadDesire](l.indexer)
}

// NewReadDesireLister creates a ReadDesireLister from a SharedIndexInformer's indexer.
func NewReadDesireLister(indexer cache.Indexer) ReadDesireLister {
	return &readDesireLister{indexer: indexer}
}

func (l *readDesireLister) GetForCluster(
	ctx context.Context, subscriptionID, resourceGroupName, clusterName, name string,
) (*kubeapplierapi.ReadDesire, error) {
	key := kubeapplierapihelpers.ToClusterScopedReadDesireResourceIDString(subscriptionID, resourceGroupName, clusterName, name)
	return listerutils.GetByKey[kubeapplierapi.ReadDesire](l.indexer, key)
}

func (l *readDesireLister) GetForNodePool(
	ctx context.Context, subscriptionID, resourceGroupName, clusterName, nodePoolName, name string,
) (*kubeapplierapi.ReadDesire, error) {
	key := kubeapplierapihelpers.ToNodePoolScopedReadDesireResourceIDString(
		subscriptionID, resourceGroupName, clusterName, nodePoolName, name,
	)
	return listerutils.GetByKey[kubeapplierapi.ReadDesire](l.indexer, key)
}

func (l *readDesireLister) GetForSystemAdminCredentialRequest(
	ctx context.Context, subscriptionID, resourceGroupName, clusterName, credentialRequestName, name string,
) (*kubeapplierapi.ReadDesire, error) {
	key := kubeapplierapihelpers.ToSystemAdminCredentialRequestScopedReadDesireResourceIDString(
		subscriptionID, resourceGroupName, clusterName, credentialRequestName, name,
	)
	return listerutils.GetByKey[kubeapplierapi.ReadDesire](l.indexer, key)
}

func (l *readDesireLister) GetForSystemAdminCredentialRevocation(
	ctx context.Context, subscriptionID, resourceGroupName, clusterName, revocationName, name string,
) (*kubeapplierapi.ReadDesire, error) {
	key := kubeapplierapihelpers.ToSystemAdminCredentialRevocationScopedReadDesireResourceIDString(
		subscriptionID, resourceGroupName, clusterName, revocationName, name,
	)
	return listerutils.GetByKey[kubeapplierapi.ReadDesire](l.indexer, key)
}

func (l *readDesireLister) GetForManagementCluster(
	ctx context.Context, stampIdentifier, name string,
) (*kubeapplierapi.ReadDesire, error) {
	key := kubeapplierapihelpers.ToManagementClusterScopedReadDesireResourceIDString(stampIdentifier, name)
	return listerutils.GetByKey[kubeapplierapi.ReadDesire](l.indexer, key)
}

func (l *readDesireLister) GetByResourceID(
	ctx context.Context, resourceID string,
) (*kubeapplierapi.ReadDesire, error) {
	return listerutils.GetByKey[kubeapplierapi.ReadDesire](l.indexer, strings.ToLower(resourceID))
}

func (l *readDesireLister) ListForManagementCluster(
	ctx context.Context, managementClusterResourceID *azcorearm.ResourceID,
) ([]*kubeapplierapi.ReadDesire, error) {
	if managementClusterResourceID == nil {
		return nil, nil
	}
	return listerutils.ListFromIndex[kubeapplierapi.ReadDesire](l.indexer, ByManagementCluster, strings.ToLower(managementClusterResourceID.String()))
}

func (l *readDesireLister) ListForCluster(
	ctx context.Context, subscriptionID, resourceGroupName, clusterName string,
) ([]*kubeapplierapi.ReadDesire, error) {
	return listerutils.ListFromIndex[kubeapplierapi.ReadDesire](
		l.indexer, ByCluster, listerutils.ClusterIndexKey(subscriptionID, resourceGroupName, clusterName),
	)
}

func (l *readDesireLister) ListForNodePool(
	ctx context.Context, subscriptionID, resourceGroupName, clusterName, nodePoolName string,
) ([]*kubeapplierapi.ReadDesire, error) {
	return listerutils.ListFromIndex[kubeapplierapi.ReadDesire](
		l.indexer, ByNodePool, listerutils.NodePoolIndexKey(subscriptionID, resourceGroupName, clusterName, nodePoolName),
	)
}

func (l *readDesireLister) ListForExternalAuth(
	ctx context.Context, subscriptionID, resourceGroupName, clusterName, externalAuthName string,
) ([]*kubeapplierapi.ReadDesire, error) {
	return listerutils.ListFromIndex[kubeapplierapi.ReadDesire](
		l.indexer, ByExternalAuth, listerutils.ExternalAuthIndexKey(subscriptionID, resourceGroupName, clusterName, externalAuthName),
	)
}
