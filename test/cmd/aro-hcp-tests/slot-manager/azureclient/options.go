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

// Package azureclient holds the Azure SDK client options shared by every
// slot-manager client.
package azureclient

import (
	"os"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"

	"github.com/Azure/ARO-HCP/internal/azsdk"
	"github.com/Azure/ARO-HCP/tooling/templatize/pkg/azclient"
)

// ClientOptions returns the options every slot-manager Azure SDK client must be
// created with, the same ones the E2E framework applies to its own clients: the
// telemetry application ID, and the retry of the transient poll responses that
// ARM returns while a deployment becomes visible. The retry policy only acts on
// ARM deployment requests and passes everything else through.
func ClientOptions() azcore.ClientOptions {
	options := azsdk.NewClientOptions(azsdk.ComponentE2E)
	options.PerCallPolicies = []policy.Policy{azclient.NewLROPollerRetryPolicy(nil)}
	return options
}

// ARMClientOptions is ClientOptions for ARM clients. It honors the same endpoint configuration as the E2E framework's ARM clients: RESOURCE_MANAGER_ENDPOINT retargets ARM (for canary regions). Development routing lives in HCPClientOptions because the RP frontend does not implement ARM-only APIs such as subscriptions or Microsoft Graph.
func ARMClientOptions() *azcorearm.ClientOptions {
	options := ClientOptions()
	if endpoint := strings.TrimSpace(os.Getenv("RESOURCE_MANAGER_ENDPOINT")); endpoint != "" {
		options.Cloud = armCloudConfiguration(endpoint)
	}
	return &azcorearm.ClientOptions{ClientOptions: options}
}

// HCPClientOptions is ARMClientOptions plus the development override the E2E framework applies to HCP SDK clients: with AROHCP_ENV=development the clients talk to FRONTEND_ADDRESS (default http://localhost:8443) over HTTP instead of ARM. Use it only for HCP resource-provider APIs.
func HCPClientOptions() *azcorearm.ClientOptions {
	options := ARMClientOptions()
	if IsDevelopmentEnvironment() {
		options.Cloud = armCloudConfiguration(frontendAddress())
		options.InsecureAllowCredentialWithHTTP = true
	}
	return options
}

// armCloudConfiguration routes the Resource Manager service to the given endpoint while keeping the public cloud's authority host and audience.
func armCloudConfiguration(endpoint string) cloud.Configuration {
	return cloud.Configuration{
		ActiveDirectoryAuthorityHost: cloud.AzurePublic.ActiveDirectoryAuthorityHost,
		Services: map[cloud.ServiceName]cloud.ServiceConfiguration{
			cloud.ResourceManager: {
				Audience: cloud.AzurePublic.Services[cloud.ResourceManager].Audience,
				Endpoint: endpoint,
			},
		},
	}
}

// IsDevelopmentEnvironment reports whether AROHCP_ENV selects the local RP frontend.
func IsDevelopmentEnvironment() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("AROHCP_ENV")), "development")
}

// frontendAddress returns the FRONTEND_ADDRESS value, defaulting to the local RP frontend.
func frontendAddress() string {
	address := strings.TrimSpace(os.Getenv("FRONTEND_ADDRESS"))
	if address == "" {
		return "http://localhost:8443"
	}
	return address
}
