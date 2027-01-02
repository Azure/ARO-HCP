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
	"testing"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/clusterresources"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// TestControlPlaneNamespace checks the control-plane delete path: it waits for the
// HostedCluster ApplyDesire, then flips its own desire to Delete.
func TestControlPlaneNamespace(t *testing.T) {
	t.Parallel()

	t.Run("stays server-side apply while the HostedCluster desire exists", func(t *testing.T) {
		t.Parallel()
		ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

		fixture := newNamespaceFixture(t, ctx, []*kubeapplierapi.ApplyDesire{
			newOwnedClusterDesire(clusterresources.DesireNameHostedCluster),
			newOwnedClusterDesire(clusterresources.DesireNameControlPlaneNamespace),
		})

		require.NoError(t, fixture.cpController.SyncOnce(ctx, testKey()))

		// The HostedCluster desire is still present, so the namespace delete does not start.
		ns, err := fixture.clusterCRUD.Get(ctx, clusterresources.DesireNameControlPlaneNamespace)
		require.NoError(t, err)
		assert.Equal(t, kubeapplierapi.ApplyDesireTypeServerSideApply, ns.Spec.Type)
	})

	t.Run("flips to Delete while a PodNetworkInstance desire still exists", func(t *testing.T) {
		t.Parallel()
		ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

		fixture := newNamespaceFixture(t, ctx, []*kubeapplierapi.ApplyDesire{
			newOwnedClusterDesire(clusterresources.DesireNamePodNetworkInstance),
			newOwnedClusterDesire(clusterresources.DesireNameControlPlaneNamespace),
		})

		require.NoError(t, fixture.cpController.SyncOnce(ctx, testKey()))

		// Only the HostedCluster ApplyDesire blocks this delete.
		ns, err := fixture.clusterCRUD.Get(ctx, clusterresources.DesireNameControlPlaneNamespace)
		require.NoError(t, err)
		assert.Equal(t, kubeapplierapi.ApplyDesireTypeDelete, ns.Spec.Type)
	})

	t.Run("flip to Delete clears the server-side apply payload", func(t *testing.T) {
		t.Parallel()
		ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

		controlPlaneNamespace := newOwnedClusterDesire(clusterresources.DesireNameControlPlaneNamespace)
		controlPlaneNamespace.Spec.ServerSideApply = &kubeapplierapi.ServerSideApplyConfig{}

		fixture := newNamespaceFixture(t, ctx, []*kubeapplierapi.ApplyDesire{controlPlaneNamespace})

		require.NoError(t, fixture.cpController.SyncOnce(ctx, testKey()))

		// The HostedCluster gate is open, so the first pass flips the desire to Delete and clears the SSA body.
		ns, err := fixture.clusterCRUD.Get(ctx, clusterresources.DesireNameControlPlaneNamespace)
		require.NoError(t, err)
		assert.Equal(t, kubeapplierapi.ApplyDesireTypeDelete, ns.Spec.Type)
		assert.Nil(t, ns.Spec.ServerSideApply)
	})
}

// TestControlPlaneNamespaceCreate checks that a live cluster with a Cluster Service id
// and a DNS prefix publishes the control-plane namespace ApplyDesire.
func TestControlPlaneNamespaceCreate(t *testing.T) {
	t.Parallel()
	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

	fixture := newConfiguredNamespaceFixture(t, ctx, nil, namespaceFixtureConfig{
		clusterServiceID: "/api/clusters_mgmt/v1/clusters/abc123",
		domainPrefix:     "j7h3t4w0",
		envIdentifier:    "int",
	})

	require.NoError(t, fixture.cpController.SyncOnce(ctx, testKey()))

	// A live cluster with a Cluster Service id and a DNS prefix publishes the control-plane namespace.
	cp, err := fixture.clusterCRUD.Get(ctx, clusterresources.DesireNameControlPlaneNamespace)
	require.NoError(t, err)
	assert.Equal(t, kubeapplierapi.ApplyDesireTypeServerSideApply, cp.Spec.Type)
	assert.Equal(t, ControlPlaneNamespaceControllerName, cp.Tags[kubeapplierapi.TagControllerName])
	assert.Equal(t, controllerutils.HostedControlPlaneNamespace("int", "abc123", "j7h3t4w0"), cp.Spec.TargetItem.Name)
}
