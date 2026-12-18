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

package azsdk

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseResourceID(t *testing.T) {
	t.Parallel()

	const sub = "00000000-0000-0000-0000-000000000001"
	resource := "/subscriptions/" + sub + "/resourceGroups/rg/providers/Microsoft.ManagedIdentity/userAssignedIdentities/mi"
	collection := "/subscriptions/" + sub + "/resourceGroups/rg/providers/Microsoft.ManagedIdentity/userAssignedIdentities"
	nestedResource := "/subscriptions/" + sub + "/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet/subnets/subnet"
	// Nested collections already parse with azcore (empty name); still covered for stability.
	nestedCollection := "/subscriptions/" + sub + "/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet/subnets"

	for _, tc := range []struct {
		name         string
		path         string
		wantErr      bool
		wantSub      string
		wantType     string
		wantName     string
		errSubstring string
	}{
		{
			name:     "resource id",
			path:     resource,
			wantSub:  sub,
			wantType: "Microsoft.ManagedIdentity/userAssignedIdentities",
			wantName: "mi",
		},
		{
			name:     "collection path uses synthetic name",
			path:     collection,
			wantSub:  sub,
			wantType: "Microsoft.ManagedIdentity/userAssignedIdentities",
			wantName: "-",
		},
		{
			name:     "collection path with trailing slash",
			path:     collection + "/",
			wantSub:  sub,
			wantType: "Microsoft.ManagedIdentity/userAssignedIdentities",
			wantName: "-",
		},
		{
			name:     "subscription-scoped collection",
			path:     "/subscriptions/" + sub + "/providers/Microsoft.Compute/virtualMachines",
			wantSub:  sub,
			wantType: "Microsoft.Compute/virtualMachines",
			wantName: "-",
		},
		{
			name:     "nested resource id",
			path:     nestedResource,
			wantSub:  sub,
			wantType: "Microsoft.Network/virtualNetworks/subnets",
			wantName: "subnet",
		},
		{
			name:     "nested collection already parsed by azcore",
			path:     nestedCollection,
			wantSub:  sub,
			wantType: "Microsoft.Network/virtualNetworks/subnets",
			wantName: "",
		},
		{
			name:     "resource groups collection",
			path:     "/subscriptions/" + sub + "/resourceGroups",
			wantSub:  sub,
			wantType: "Microsoft.Resources/resourceGroups",
			wantName: "-",
		},
		{
			name:     "subscription id",
			path:     "/subscriptions/" + sub,
			wantSub:  sub,
			wantType: "Microsoft.Resources/subscriptions",
			wantName: sub,
		},
		{
			name:         "empty path",
			path:         "",
			wantErr:      true,
			errSubstring: "cannot be empty",
		},
		{
			name:         "missing leading slash",
			path:         "subscriptions/" + sub,
			wantErr:      true,
			errSubstring: "must start with '/'",
		},
		{
			name:         "garbage path",
			path:         "/not-a-resource-id",
			wantErr:      true,
			errSubstring: "invalid resource ID",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			id, err := ParseResourceIDAllowCollection(tc.path)
			if tc.wantErr {
				require.Error(t, err)
				require.Nil(t, id)
				require.Contains(t, err.Error(), tc.errSubstring)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, id)
			require.Equal(t, tc.wantSub, id.SubscriptionID)
			require.Equal(t, tc.wantType, id.ResourceType.String())
			require.Equal(t, tc.wantName, id.Name)
		})
	}
}
