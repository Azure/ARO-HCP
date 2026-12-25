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

package client

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

func TestIdentityClientOptionsWithCappedRetries(t *testing.T) {
	scenarios := []struct {
		name        string
		maxRetries  int32
		wantRetries int32
	}{
		{
			name:        "a zero value is capped because azcore treats it as the default of three",
			maxRetries:  0,
			wantRetries: identityClientMaxRetries,
		},
		{
			name:        "a value above the cap is lowered to the cap",
			maxRetries:  3,
			wantRetries: identityClientMaxRetries,
		},
		{
			name:        "a value at the cap is unchanged",
			maxRetries:  identityClientMaxRetries,
			wantRetries: identityClientMaxRetries,
		},
		{
			name:        "a negative value means one try and no retries, stricter than the cap, and is preserved",
			maxRetries:  -1,
			wantRetries: -1,
		},
	}

	for _, s := range scenarios {
		t.Run(s.name, func(t *testing.T) {
			options := &azcorearm.ClientOptions{
				ClientOptions: policy.ClientOptions{
					Cloud: cloud.AzurePublic,
					Retry: policy.RetryOptions{MaxRetries: s.maxRetries},
				},
			}

			capped := identityClientOptionsWithCappedRetries(options)

			assert.Equal(t, s.wantRetries, capped.Retry.MaxRetries, "capped MaxRetries mismatch")
			assert.Equal(t, s.maxRetries, options.Retry.MaxRetries, "the original options must not be mutated")
		})
	}

	t.Run("all other client options are preserved on the copy", func(t *testing.T) {
		options := &azcorearm.ClientOptions{
			ClientOptions: policy.ClientOptions{
				Cloud:     cloud.AzureGovernment,
				Telemetry: policy.TelemetryOptions{ApplicationID: "app-id"},
			},
		}

		capped := identityClientOptionsWithCappedRetries(options)

		require.NotNil(t, capped, "capped options must never be nil")
		assert.NotSame(t, options, capped, "a copy must be returned, not the original")
		assert.Equal(t, options.Cloud, capped.Cloud, "cloud configuration must be preserved")
		assert.Equal(t, options.Telemetry, capped.Telemetry, "telemetry options must be preserved")
		assert.Equal(t, identityClientMaxRetries, capped.Retry.MaxRetries, "MaxRetries must be capped")
	})
}
