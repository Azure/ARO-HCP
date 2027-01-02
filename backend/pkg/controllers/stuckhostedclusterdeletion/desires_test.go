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

package stuckhostedclusterdeletion

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/client-go/tools/cache"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
	backendcontrollerutils "github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/kubeappliercosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listers/kubeapplierlisters"
)

func TestNamespaceDeletionReadDesiresHaveManagementClusterPartitionKey(t *testing.T) {
	ctx := context.Background()
	key := backendcontrollerutils.NamespaceDeletionKey{StampIdentifier: "stamp", Name: "ocm-arohcpprod-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	managementCluster, err := fleetapihelpers.ToManagementClusterResourceID(key.StampIdentifier)
	require.NoError(t, err)
	client := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClient()
	clients := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClients()
	clients.Register(managementCluster, client)
	indexer := cache.NewIndexer(func(obj any) (string, error) {
		return strings.ToLower(obj.(*kubeapplierapi.ReadDesire).ResourceID.String()), nil
	}, cache.Indexers{})
	syncer := &stuckHostedClusterDeletionSyncer{
		kubeApplierDBClients: clients,
		readDesireLister:     kubeapplierlisters.NewReadDesireLister(indexer),
	}
	crud, err := client.ReadDesiresForManagementCluster(key.StampIdentifier)
	require.NoError(t, err)
	for _, item := range []struct {
		name   string
		target kubeapplierapi.ResourceReference
	}{
		{ReadDesireNameFor(key.Name), namespaceTargetFor(key.Name)},
		{HostedClusterReadDesireNameFor(key.Name), hostedClusterTargetFor(key.Name, "hcp1")},
		{ControlPlaneNamespaceReadDesireNameFor(key.Name), namespaceTargetFor(key.Name + "-hcp1")},
	} {
		_, state, err := syncer.ensureReadDesire(ctx, key, item.name, item.target)
		require.NoError(t, err)
		require.Equal(t, observationPending, state)
		desire, err := crud.Get(ctx, item.name)
		require.NoError(t, err)
		require.Equal(t, strings.ToLower(managementCluster.String()), desire.PartitionKey)
		require.Equal(t, item.target, desire.Spec.TargetItem)
	}
	requireNoApplyDesires(t, ctx, client)
}
