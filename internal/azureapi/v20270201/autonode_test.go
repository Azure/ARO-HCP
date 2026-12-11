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
	"maps"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/internal/azureapi/v20270201/generated"
)

func TestNewAutoNodeProfile(t *testing.T) {
	require.Nil(t, newAutoNodeProfile(coreapi.DefaultAutoNodeMode))
	require.Equal(t, &generated.AutoNodeProfile{Mode: ptr.To(generated.AutoNodeModeEnabled)}, newAutoNodeProfile(coreapi.AutoNodeKarpenter))
	cluster := &HcpOpenShiftCluster{}
	SetDefaultValuesCluster(cluster)
	require.Nil(t, cluster.Properties.AutoNode, "defaults must not add an AutoNode profile")
}

func TestNormalizeAutoNode(t *testing.T) {
	enabledCluster := &coreapi.Cluster{}
	enabledCluster.ServiceProviderProperties.ExperimentalFeatures.AutoNode = coreapi.AutoNodeKarpenter
	tests := []struct {
		name           string
		mode           *generated.AutoNodeMode
		existing       *coreapi.Cluster
		tags           map[string]string
		wantTags       map[string]string
		wantAutoNode   coreapi.AutoNodeMode
		wantError      string
		wantErrDetails []string
	}{
		{name: "omitted mode"},
		{name: "create enabled", mode: ptr.To(generated.AutoNodeModeEnabled), wantAutoNode: coreapi.AutoNodeKarpenter},
		{name: "create disabled", mode: ptr.To(generated.AutoNodeModeDisabled)},
		{name: "invalid mode", mode: ptr.To(generated.AutoNodeMode("invalid")), wantError: "must be"},
		{name: "replace tags on enabled cluster", mode: ptr.To(generated.AutoNodeModeEnabled), existing: enabledCluster, tags: map[string]string{"foo": "bar"}, wantTags: map[string]string{"foo": "bar"}, wantAutoNode: coreapi.AutoNodeKarpenter},
		{name: "omit tags on enabled cluster", mode: ptr.To(generated.AutoNodeModeEnabled), existing: enabledCluster, wantAutoNode: coreapi.AutoNodeKarpenter},
		{name: "reject disabling enabled cluster", mode: ptr.To(generated.AutoNodeModeDisabled), existing: enabledCluster, tags: map[string]string{"foo": "bar"}, wantError: "cannot be changed"},
		{name: "disabled remains disabled", mode: ptr.To(generated.AutoNodeModeDisabled), existing: &coreapi.Cluster{}, tags: map[string]string{"foo": "bar"}, wantTags: map[string]string{"foo": "bar"}},
		{name: "enable on update reaches admission", mode: ptr.To(generated.AutoNodeModeEnabled), existing: &coreapi.Cluster{}, wantAutoNode: coreapi.AutoNodeKarpenter},
		{name: "create disabled with legacy enabled tag", mode: ptr.To(generated.AutoNodeModeDisabled), tags: map[string]string{metadataapi.TagClusterAutoNode: string(coreapi.AutoNodeKarpenter)}, wantError: "conflicts with tags"},
		{name: "create disabled with upper-case legacy enabled tag", mode: ptr.To(generated.AutoNodeModeDisabled), tags: map[string]string{strings.ToUpper(metadataapi.TagClusterAutoNode): string(coreapi.AutoNodeKarpenter)}, wantError: "conflicts with tags"},
		{name: "create disabled with empty legacy tag", mode: ptr.To(generated.AutoNodeModeDisabled), tags: map[string]string{metadataapi.TagClusterAutoNode: ""}, wantTags: map[string]string{metadataapi.TagClusterAutoNode: ""}},
		{name: "create enabled preserves an upper-case empty tag", mode: ptr.To(generated.AutoNodeModeEnabled), tags: map[string]string{strings.ToUpper(metadataapi.TagClusterAutoNode): ""}, wantTags: map[string]string{strings.ToUpper(metadataapi.TagClusterAutoNode): ""}, wantAutoNode: coreapi.AutoNodeKarpenter},
		{name: "update enabled preserves an upper-case enabled tag", mode: ptr.To(generated.AutoNodeModeEnabled), existing: enabledCluster, tags: map[string]string{strings.ToUpper(metadataapi.TagClusterAutoNode): string(coreapi.AutoNodeKarpenter), "foo": "bar"}, wantTags: map[string]string{strings.ToUpper(metadataapi.TagClusterAutoNode): string(coreapi.AutoNodeKarpenter), "foo": "bar"}, wantAutoNode: coreapi.AutoNodeKarpenter},
		{name: "create enabled with conflicting tag value", mode: ptr.To(generated.AutoNodeModeEnabled), tags: map[string]string{metadataapi.TagClusterAutoNode: "foo"}, wantError: "conflicts with tags"},
		{name: "invalid mode on enabled cluster with tags", mode: ptr.To(generated.AutoNodeMode("invalid")), existing: enabledCluster, tags: map[string]string{"foo": "bar"}, wantErrDetails: []string{`must be "Enabled" or "Disabled"`}},
		{name: "enabled preserves simultaneous case variants", mode: ptr.To(generated.AutoNodeModeEnabled), tags: map[string]string{metadataapi.TagClusterAutoNode: string(coreapi.AutoNodeKarpenter), strings.ToUpper(metadataapi.TagClusterAutoNode): string(coreapi.AutoNodeKarpenter)}, wantTags: map[string]string{metadataapi.TagClusterAutoNode: string(coreapi.AutoNodeKarpenter), strings.ToUpper(metadataapi.TagClusterAutoNode): string(coreapi.AutoNodeKarpenter)}, wantAutoNode: coreapi.AutoNodeKarpenter},
		{name: "disabled rejects two conflicting tag keys in sorted order", mode: ptr.To(generated.AutoNodeModeDisabled), existing: &coreapi.Cluster{}, tags: map[string]string{metadataapi.TagClusterAutoNode: "foo", strings.ToUpper(metadataapi.TagClusterAutoNode): "bar"}, wantErrDetails: []string{"conflicts with tags[" + strings.ToUpper(metadataapi.TagClusterAutoNode) + "]=bar", "conflicts with tags[" + metadataapi.TagClusterAutoNode + "]=foo"}},
		{name: "enable with an empty replacement tags map", mode: ptr.To(generated.AutoNodeModeEnabled), existing: &coreapi.Cluster{}, tags: map[string]string{}, wantTags: map[string]string{}, wantAutoNode: coreapi.AutoNodeKarpenter},
		{name: "enabled with an empty replacement map records the intent", mode: ptr.To(generated.AutoNodeModeEnabled), existing: enabledCluster, tags: map[string]string{}, wantTags: map[string]string{}, wantAutoNode: coreapi.AutoNodeKarpenter},
		{name: "disabled preserves an empty replacement tags map", mode: ptr.To(generated.AutoNodeModeDisabled), existing: &coreapi.Cluster{}, tags: map[string]string{}, wantTags: map[string]string{}},
		{name: "omitted mode preserves request tags", tags: map[string]string{"foo": "bar"}, wantTags: map[string]string{"foo": "bar"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := &coreapi.Cluster{}
			// Use a copy, so that the check for unchanged tags can find a mutation.
			out.Tags = maps.Clone(tt.tags)
			errs := normalizeAutoNode(&generated.AutoNodeProfile{Mode: tt.mode}, tt.existing, out)
			if len(tt.wantErrDetails) > 0 {
				require.NotNil(t, tt.mode)
				require.Len(t, errs, len(tt.wantErrDetails))
				for i, want := range tt.wantErrDetails {
					require.Equal(t, field.ErrorTypeInvalid, errs[i].Type, "error %d type", i)
					require.Equal(t, "properties.autoNode.mode", errs[i].Field, "error %d field", i)
					require.Equal(t, *tt.mode, errs[i].BadValue, "error %d bad value", i)
					require.Equal(t, want, errs[i].Detail, "error %d detail", i)
				}
				require.Equal(t, tt.tags, out.Tags, "rejected requests must not change tags")
				return
			}
			if tt.wantError != "" {
				require.NotEmpty(t, errs)
				require.Contains(t, errs.ToAggregate().Error(), tt.wantError)
				require.Equal(t, tt.tags, out.Tags, "rejected requests must not change tags")
				return
			}
			require.Empty(t, errs)
			require.Equal(t, tt.wantTags, out.Tags)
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
			require.NotContains(t, internal.Tags, metadataapi.TagClusterAutoNode)
			response := versionedInterface.NewCluster(internal).(*HcpOpenShiftCluster)
			require.Nil(t, response.Properties.AutoNode)
		})
	}
	internal := &coreapi.Cluster{}
	internal.ServiceProviderProperties.ExperimentalFeatures.AutoNode = coreapi.AutoNodeKarpenter
	internal.Tags = map[string]string{metadataapi.TagClusterAutoNode: string(coreapi.AutoNodeKarpenter)}
	external := versionedInterface.NewCluster(internal).(*HcpOpenShiftCluster)
	require.Equal(t, generated.AutoNodeModeEnabled, *external.Properties.AutoNode.Mode)
	converted, err := external.ConvertToInternal(internal)
	require.NoError(t, err)
	require.Equal(t, string(coreapi.AutoNodeKarpenter), converted.Tags[metadataapi.TagClusterAutoNode])
	require.Equal(t, coreapi.AutoNodeKarpenter, converted.ServiceProviderProperties.ExperimentalFeatures.AutoNode, "the typed intent must be recorded")
}
