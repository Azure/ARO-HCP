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
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	hcpsdk20240610preview "github.com/Azure/ARO-HCP/test/sdk/v20240610preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	hcpsdk20251223preview "github.com/Azure/ARO-HCP/test/sdk/v20251223preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	hcpsdk20260630preview "github.com/Azure/ARO-HCP/test/sdk/v20260630preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
)

func TestAPIVersionAvailable(t *testing.T) {
	for _, tt := range []struct {
		name      string
		status    int
		body      string
		available bool
		wantErr   bool
	}{
		{name: "available", status: http.StatusOK, body: `{"value":[]}`, available: true},
		{name: "missing route", status: http.StatusNotFound},
		{name: "unsupported version at ARM", status: http.StatusBadRequest, body: `{"error":{"code":"NoRegisteredProviderFound"}}`},
		{name: "unsupported version at the RP", status: http.StatusBadRequest, body: `{"error":{"code":"InvalidResourceType"}}`},
		{name: "missing resource group", status: http.StatusNotFound, body: `{"error":{"code":"ResourceGroupNotFound"}}`, wantErr: true},
		{name: "unexpected error", status: http.StatusBadRequest, body: `{"error":{"code":"InvalidRequest"}}`, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var requestedVersion string
			options := fakeClientOptions(&fakeTransport{do: func(req *http.Request) (*http.Response, error) {
				requestedVersion = req.URL.Query().Get("api-version")
				return azureBundleResponse(req, tt.status, tt.body)
			}})
			tc := &perItOrDescribeTestContext{}
			credential := &azfake.TokenCredential{}
			var err error
			tc.clientFactory20240610, err = hcpsdk20240610preview.NewClientFactory(fakeSubscriptionID, credential, options)
			require.NoError(t, err)
			tc.clientFactory20251223, err = hcpsdk20251223preview.NewClientFactory(fakeSubscriptionID, credential, options)
			require.NoError(t, err)
			tc.clientFactory20260630, err = hcpsdk20260630preview.NewClientFactory(fakeSubscriptionID, credential, options)
			require.NoError(t, err)

			for _, version := range []metadataapi.APIVersion{
				metadataapi.APIVersionV20240610Preview,
				metadataapi.APIVersionV20251223Preview,
				metadataapi.APIVersionV20260630Preview,
			} {
				t.Run(string(version), func(t *testing.T) {
					available, err := tc.APIVersionAvailable(t.Context(), "rg", version)
					require.Equal(t, string(version), requestedVersion)
					require.Equal(t, tt.available, available)
					if tt.wantErr {
						require.Error(t, err)
					} else {
						require.NoError(t, err)
					}
				})
			}
		})
	}
}
