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

package ensure

import (
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"

	"github.com/Azure/ARO-HCP/internal/azsdk"
)

// armClientOptions returns the options every ARM client of this command is
// created with, so its requests can be traced in the Activity Log:
//
//   - the telemetry application ID, which azcore puts in the User-Agent as
//     "sub-mgmt/<commit>" (set at build time, see the Makefile);
//   - a client request ID on every call (x-ms-client-request-id), as the
//     cleanup-sweeper does for its audited deletes;
//   - the ARM 429 logging policy the backend uses, so throttling shows in the
//     logs instead of as unexplained slowness.
func armClientOptions() *azcorearm.ClientOptions {
	clientOptions := azsdk.NewClientOptions(azsdk.ComponentSubscriptionManagement)
	clientOptions.PerCallPolicies = []policy.Policy{runtime.NewRequestIDPolicy()}
	clientOptions.PerRetryPolicies = []policy.Policy{azsdk.ARMThrottlingPolicy{}}
	return &azcorearm.ClientOptions{ClientOptions: clientOptions}
}
