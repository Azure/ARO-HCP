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

package config

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"

	apisconfigv1 "github.com/Azure/ARO-HCP/backend/pkg/apis/config/v1"
	"github.com/Azure/ARO-HCP/internal/azsdk"
)

func TestThrottlingEventsByClientOptions(t *testing.T) {
	env, err := NewAzureCloudEnvironment(apisconfigv1.AzurePublicCloud, nil)
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(server.Close)

	for _, tc := range []struct {
		name, method, path string
		options            policy.ClientOptions
		armEvents          int
	}{
		{"first ARM client", "GET", "/subscriptions/sub", env.ARMClientOptions().ClientOptions, 1},
		{"second ARM client", "GET", "/subscriptions/sub", env.ARMClientOptions().ClientOptions, 1},
		{"credential client", "POST", "/tenant/oauth2/v2.0/token", *env.AZCoreClientOptions(), 0},
		{"data-plane client", "GET", "/resource", *env.PolicyClientOptions(), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			ctx := logr.NewContext(t.Context(), logr.FromSlogHandler(slog.NewJSONHandler(&logs, nil)))
			req, err := runtime.NewRequest(ctx, tc.method, server.URL+tc.path)
			require.NoError(t, err)
			tc.options.Transport = server.Client()
			tc.options.Retry.MaxRetries = -1
			pipeline := runtime.NewPipeline("factory-test", "v1.0.0", runtime.PipelineOptions{}, &tc.options)
			resp, err := pipeline.Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
			require.Equal(t, tc.armEvents, strings.Count(logs.String(), azsdk.ARMThrottlingEventName))
		})
	}
}
