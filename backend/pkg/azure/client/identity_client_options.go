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

import azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

// identityClientMaxRetries caps the azcore retry attempts for requests issued
// by the Managed Identity resource provider (MI RP) clients built by the SMI
// client builder: User Assigned Identities and Federated Identity Credentials.
const identityClientMaxRetries int32 = 1

// identityClientOptionsWithCappedRetries returns a copy of options with the
// azcore retry attempts capped at identityClientMaxRetries.
//
// MI RP applies its own request throttling (HTTP 429), separate from the ARM
// read budget. The controllers that issue these requests (cluster validation,
// identity fetch and OIDC federation) own their retry cadence — validation
// results carry an EarliestRetryAfter cooldown, the fetch and federation
// controllers requeue through rate-limited workqueues — so azcore's default
// of three retries only turns one throttled logical request into up to four
// wire requests inside a single call that no cooldown can interrupt,
// amplifying the throttling that triggered it. One retry is kept so transient
// throttles that publish a short Retry-After can still succeed without
// waiting for the controller cadence.
func identityClientOptionsWithCappedRetries(options *azcorearm.ClientOptions) *azcorearm.ClientOptions {
	capped := *options
	// A zero MaxRetries means "use azcore's default of three", so it must be
	// capped as well; negative values (one try, no retries) are already
	// stricter than the cap and are preserved.
	if capped.Retry.MaxRetries == 0 || capped.Retry.MaxRetries > identityClientMaxRetries {
		capped.Retry.MaxRetries = identityClientMaxRetries
	}
	return &capped
}
