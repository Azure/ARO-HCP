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

package framework

import (
	"testing"

	"github.com/stretchr/testify/require"

	hcpsdk20270201 "github.com/Azure/ARO-HCP/test/sdk/v20270201/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
)

func TestAutoNodeParams20270201(t *testing.T) {
	for _, tt := range []struct {
		name    string
		mode    *hcpsdk20270201.AutoNodeMode
		enabled bool
	}{
		{name: "omitted"},
		{name: "typed mode disabled", mode: new(hcpsdk20270201.AutoNodeModeDisabled)},
		{name: "typed mode enabled", mode: new(hcpsdk20270201.AutoNodeModeEnabled), enabled: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Build params directly: the default constructor resolves the release version over the network.
			params := ClusterParams20270201{AutoNodeMode: tt.mode, Tags: map[string]*string{"env": new("test")}}
			require.Equal(t, tt.enabled, params.autoNodeEnabled(), "unexpected AutoNode identity provisioning decision")
			cluster, err := BuildHCPClusterFromParams20270201(params, "test-location", nil)
			require.NoError(t, err)
			require.Subset(t, cluster.Tags, params.Tags, "cluster request must preserve the supplied tags")
			if tt.mode == nil {
				require.Nil(t, cluster.Properties.AutoNode)
			} else {
				require.NotNil(t, cluster.Properties.AutoNode)
				require.Equal(t, tt.mode, cluster.Properties.AutoNode.Mode)
			}
		})
	}
}
