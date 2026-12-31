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

package serverutils

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/kubeappliercosmosstorage"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/kubeappliercosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/fleetlistertesting"
	"github.com/Azure/ARO-HCP/internal/utils"
)

func TestDumpKubeApplierRedactsAndSkipsMalformedDocuments(t *testing.T) {
	var logs bytes.Buffer
	ctx := utils.ContextWithLogger(t.Context(), logr.FromSlogHandler(slog.NewJSONHandler(&logs, nil)))
	mcID := metadataapi.Must(azcorearm.ParseResourceID("/providers/Microsoft.RedHatOpenShift/stamps/1/managementClusters/default"))
	resourceID := metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster"))
	lister := &fleetlistertesting.SliceManagementClusterLister{ManagementClusters: []*fleetapi.ManagementCluster{{CosmosMetadata: coreapi.CosmosMetadata{ResourceID: mcID}}}}
	clients := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClients()
	client := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClient()
	clients.Register(mcID, client)
	for name, props := range map[string]string{
		"invalid": `{"status":{"kubeContent":"private"}}`,
		"valid": `{"systemData":{"createdBy":"private-user","lastModifiedBy":"private-modifier"},
			"spec":{"serverSideApply":{"kubeContent":{"apiVersion":"v1","kind":"Secret","data":{"password":"private"}}}}}`,
	} {
		id := metadataapi.Must(azcorearm.ParseResourceID(resourceID.String() + "/applyDesires/" + name))
		data, err := json.Marshal(cosmosstorageutils.TypedDocument{
			BaseDocument: cosmosstorageutils.BaseDocument{ID: name},
			ResourceID:   id,
			ResourceType: id.ResourceType.String(),
			Properties:   json.RawMessage(props),
		})
		require.NoError(t, err)
		client.StoreDocument(name, data)
	}

	err := dumpKubeApplierData(ctx, clients, lister, resourceID)
	require.ErrorContains(t, err, "applyDesires/invalid")
	require.NotContains(t, err.Error(), "private")
	require.NotContains(t, logs.String(), "private")
	var entry struct {
		Content cosmosstorageutils.TypedDocument `json:"content"`
	}
	require.NoError(t, json.Unmarshal(logs.Bytes(), &entry), "expected exactly one snapshot")
	require.Equal(t, "valid", entry.Content.ID)
}

type unavailableDumpClients struct{ err error }

func (clients unavailableDumpClients) For(context.Context, *azcorearm.ResourceID) (kubeappliercosmosstorage.KubeApplierDBClient, error) {
	return nil, clients.err
}

func TestDumpKubeApplierInventoryUnavailable(t *testing.T) {
	mcID := metadataapi.Must(azcorearm.ParseResourceID("/providers/Microsoft.RedHatOpenShift/stamps/1/managementClusters/default"))
	resourceID := metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster"))
	lister := &fleetlistertesting.SliceManagementClusterLister{ManagementClusters: []*fleetapi.ManagementCluster{{CosmosMetadata: coreapi.CosmosMetadata{ResourceID: mcID}}}}
	injected := errors.New("management cluster lookup failed")
	for _, failure := range []error{nil, injected} {
		require.NotPanics(t, func() {
			err := dumpKubeApplierData(t.Context(), unavailableDumpClients{err: failure}, lister, resourceID)
			if failure != nil {
				require.ErrorIs(t, err, failure)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
