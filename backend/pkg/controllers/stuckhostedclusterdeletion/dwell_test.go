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
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"k8s.io/apimachinery/pkg/api/meta"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
	backendcontrollerutils "github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/fleetcosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/kubeappliercosmosstoragetesting"
)

func TestNamespaceDeletionDwellDoesNotWriteRepeatedly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		const (
			stamp         = "stamp"
			namespace     = "ocm-arohcpprod-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			hostedCluster = "hcp1"
			uid           = "namespace-uid"
			minimumDwell  = time.Hour
		)
		key := backendcontrollerutils.NamespaceDeletionKey{StampIdentifier: stamp, Name: namespace}
		id, err := fleetapihelpers.ToNamespaceDeletionResourceID(stamp, namespace)
		require.NoError(t, err)
		request := &fleetapi.NamespaceDeletion{
			CosmosMetadata: coreapi.CosmosMetadata{ResourceID: id, PartitionKey: stamp},
			Spec: fleetapi.NamespaceDeletionSpec{
				ManagementClusterName:      fleetapi.ManagementClusterResourceName,
				HostedClusterNamespaceName: namespace, HostedClusterName: hostedCluster,
				RequestReason: "test minimum dwell",
			},
		}
		fleetDB, err := fleetcosmosstoragetesting.NewMockFleetDBClientWithResources(ctx, []any{request})
		require.NoError(t, err)
		requests := fleetDB.Stamps().ManagementClusters(stamp).NamespaceDeletions()
		stored, err := requests.Get(ctx, namespace)
		require.NoError(t, err)
		pinned := stored.DeepCopy()
		pinned.Status.NamespaceUID = uid
		_, err = requests.Replace(ctx, pinned, stored, nil)
		require.NoError(t, err)

		deletingAt := time.Now().UTC()
		namespaceObject := map[string]any{
			"apiVersion": "v1", "kind": "Namespace",
			"metadata": map[string]any{
				"name": namespace, "uid": uid, "deletionTimestamp": deletingAt.Format(time.RFC3339),
			},
		}
		managementCluster, err := fleetapihelpers.ToManagementClusterResourceID(stamp)
		require.NoError(t, err)
		client, err := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClientWithResources(ctx, []any{
			observedReadDesire(t, stamp, ReadDesireNameFor(namespace), namespaceTargetFor(namespace), namespaceObject),
			observedReadDesire(t, stamp, HostedClusterReadDesireNameFor(namespace), hostedClusterTargetFor(namespace, hostedCluster), nil),
			observedReadDesire(t, stamp, ControlPlaneNamespaceReadDesireNameFor(namespace), namespaceTargetFor(namespace+"-"+hostedCluster), nil),
		})
		require.NoError(t, err)
		clients := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClients()
		clients.Register(managementCluster, client)
		syncer := &stuckHostedClusterDeletionSyncer{
			fleetDBClient:        fleetDB,
			resourcesDBClient:    corecosmosstoragetesting.NewMockResourcesDBClient(),
			kubeApplierDBClients: clients,
			config:               Config{EnvIdentifier: "arohcpprod", MinimumDwell: minimumDwell},
		}

		require.NoError(t, syncer.SyncOnce(ctx, key))
		stored, err = requests.Get(ctx, namespace)
		require.NoError(t, err)
		condition := meta.FindStatusCondition(stored.Status.Conditions, fleetapi.ConditionTypeNamespaceDeletionComplete)
		require.NotNil(t, condition)
		require.Equal(t, reasonDwellNotElapsed, condition.Reason)
		require.Contains(t, condition.Message, "eligibleAt="+deletingAt.Add(minimumDwell).Format(time.RFC3339))

		// Any attempted status write fails while the observations are unchanged.
		syncer.fleetDBClient = failingFleetClient{FleetDBClient: fleetDB}
		time.Sleep(30 * time.Second)
		require.NoError(t, syncer.SyncOnce(ctx, key))

		// The same observations become eligible at the exact dwell threshold.
		syncer.fleetDBClient = fleetDB
		time.Sleep(minimumDwell - 30*time.Second)
		require.NoError(t, syncer.SyncOnce(ctx, key))
		stored, err = requests.Get(ctx, namespace)
		require.NoError(t, err)
		condition = meta.FindStatusCondition(stored.Status.Conditions, fleetapi.ConditionTypeNamespaceDeletionComplete)
		require.NotNil(t, condition)
		require.Equal(t, reasonAwaitingExecutor, condition.Reason)
	})
}
