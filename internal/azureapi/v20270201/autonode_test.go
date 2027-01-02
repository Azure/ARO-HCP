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
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/internal/azureapi/v20270201/generated"
)

func TestNewAutoNodeProfile(t *testing.T) {
	require.Nil(t, newAutoNodeProfile(coreapi.DefaultAutoNodeMode))
	require.Equal(t, &generated.AutoNodeProfile{Mode: new(generated.AutoNodeModeEnabled)}, newAutoNodeProfile(coreapi.AutoNodeKarpenter))
	cluster := &HcpOpenShiftCluster{}
	SetDefaultValuesCluster(cluster)
	require.Nil(t, cluster.Properties.AutoNode, "defaults must not add an AutoNode profile")
}

func TestNormalizeAutoNode(t *testing.T) {
	enabledCluster := &coreapi.Cluster{}
	enabledCluster.ServiceProviderProperties.ExperimentalFeatures.AutoNode = coreapi.AutoNodeKarpenter
	tests := []struct {
		name         string
		mode         *generated.AutoNodeMode
		existing     *coreapi.Cluster
		wantAutoNode coreapi.AutoNodeMode
		wantError    string
	}{
		{name: "omitted mode"},
		{name: "create enabled", mode: new(generated.AutoNodeModeEnabled), wantAutoNode: coreapi.AutoNodeKarpenter},
		{name: "create disabled", mode: new(generated.AutoNodeModeDisabled)},
		{name: "invalid mode", mode: new(generated.AutoNodeMode("invalid")), wantError: "must be"},
		{name: "echo enabled mode", mode: new(generated.AutoNodeModeEnabled), existing: enabledCluster, wantAutoNode: coreapi.AutoNodeKarpenter},
		{name: "reject disabling enabled cluster", mode: new(generated.AutoNodeModeDisabled), existing: enabledCluster, wantError: "cannot be changed"},
		{name: "disabled remains disabled", mode: new(generated.AutoNodeModeDisabled), existing: &coreapi.Cluster{}},
		{name: "record enable on update for admission to reject", mode: new(generated.AutoNodeModeEnabled), existing: &coreapi.Cluster{}, wantAutoNode: coreapi.AutoNodeKarpenter},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := &coreapi.Cluster{}
			errs := normalizeAutoNode(&generated.AutoNodeProfile{Mode: tt.mode}, tt.existing, out)
			if tt.wantError != "" {
				require.Len(t, errs, 1)
				require.Equal(t, field.ErrorTypeInvalid, errs[0].Type)
				require.Equal(t, "properties.autoNode.mode", errs[0].Field)
				require.Contains(t, errs.ToAggregate().Error(), tt.wantError)
				return
			}
			require.Empty(t, errs)
			require.Equal(t, tt.wantAutoNode, out.ServiceProviderProperties.ExperimentalFeatures.AutoNode, "typed intent")
		})
	}
}

func TestAutoNodeConversion(t *testing.T) {
	for _, payload := range []string{
		`{"properties":{}}`,
		`{"properties":{"autoNode":null}}`,
		`{"properties":{"autoNode":{}}}`,
		`{"properties":{"autoNode":{"mode":null}}}`,
		`{"properties":{"autoNode":{"mode":"Disabled"}}}`,
	} {
		t.Run(payload, func(t *testing.T) {
			external := versionedInterface.NewCluster(nil).(*HcpOpenShiftCluster)
			require.NoError(t, json.Unmarshal([]byte(payload), external))
			internal, err := external.ConvertToInternal(nil)
			require.NoError(t, err)
			response := versionedInterface.NewCluster(internal).(*HcpOpenShiftCluster)
			require.Nil(t, response.Properties.AutoNode)
		})
	}
	internal := &coreapi.Cluster{}
	internal.ServiceProviderProperties.ExperimentalFeatures.AutoNode = coreapi.AutoNodeKarpenter
	external := versionedInterface.NewCluster(internal).(*HcpOpenShiftCluster)
	require.Equal(t, generated.AutoNodeModeEnabled, *external.Properties.AutoNode.Mode)
	converted, err := external.ConvertToInternal(internal)
	require.NoError(t, err)
	require.Equal(t, coreapi.AutoNodeKarpenter, converted.ServiceProviderProperties.ExperimentalFeatures.AutoNode, "the typed intent must be recorded")
}
