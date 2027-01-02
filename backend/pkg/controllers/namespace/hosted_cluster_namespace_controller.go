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
	"context"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/kubeappliercosmosstorage"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/clusterresources"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	unionkubeapplierinformers "github.com/Azure/ARO-HCP/internal/database/unioninformers/kubeapplier"
)

const HostedClusterNamespaceControllerName = "HostedClusterNamespace"

const hostedClusterNamespaceStepName = "hosted-cluster-namespace"

type hostedClusterNamespaceController struct {
	namespaceSyncDeps
}

var _ controllerutils.ClusterSyncer = (*hostedClusterNamespaceController)(nil)

func NewHostedClusterNamespaceController(
	resourcesDBClient corecosmosstorage.ResourcesDBClient,
	kubeApplierDBClients kubeappliercosmosstorage.KubeApplierDBClients,
	informers coreinformers.BackendInformers,
	kubeApplierInformers *unionkubeapplierinformers.UnionKubeApplierInformers,
	envIdentifier string,
) controllerutils.Controller {
	syncer := &hostedClusterNamespaceController{
		namespaceSyncDeps: newNamespaceSyncDeps(kubeApplierDBClients, informers, kubeApplierInformers, envIdentifier),
	}
	return newNamespaceClusterWatchingController(
		HostedClusterNamespaceControllerName,
		syncer,
		resourcesDBClient,
		informers,
		kubeApplierInformers,
	)
}

func (c *hostedClusterNamespaceController) SyncOnce(ctx context.Context, key controllerutils.HCPClusterKey) error {
	return c.syncOnceNamespaceApplyDesire(
		ctx,
		HostedClusterNamespaceControllerName,
		hostedClusterNamespaceStepName,
		clusterresources.DesireNameHostedClusterNamespace,
		key,
	)
}
