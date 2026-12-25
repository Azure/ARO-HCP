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

package e2e

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/onsi/gomega"
	"github.com/stretchr/testify/require"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	azruntime "github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/containerregistry/armcontainerregistry"
)

// Body shape copied from the int/westus3 CI failure of the ACR pull test.
const acrImportBlobCopyUnauthorizedBody = `{
  "error": {
    "code": "InvalidParameters",
    "message": "Operation registries-8da9106c failed. Resource /subscriptions/x/resourceGroups/rg/providers/Microsoft.ContainerRegistry/registries/acr  Error copying blobs. One or more errors occurred. (Fatal exception on client error with status code Unauthorized, response: Unauthorized)"
  },
  "status": "Failed"
}`

func newACRResponseError(t *testing.T, statusCode int, body string) error {
	t.Helper()
	reqURL, err := url.Parse("https://arm.example.invalid/operationResults/registries-8da9106c")
	require.NoError(t, err)
	return azruntime.NewResponseError(&http.Response{
		StatusCode: statusCode,
		Status:     http.StatusText(statusCode),
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    &http.Request{Method: http.MethodGet, URL: reqURL},
	})
}

func TestIsACRImportSourceUnauthorizedError(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "source registry 401 during blob copy",
			err:  newACRResponseError(t, http.StatusUnauthorized, acrImportBlobCopyUnauthorizedBody),
			want: true,
		},
		{
			name: "401 from our own credentials",
			err:  newACRResponseError(t, http.StatusUnauthorized, `{"error":{"code":"InvalidAuthenticationToken","message":"The access token is invalid."}}`),
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, isACRImportSourceUnauthorizedError(tc.err))
		})
	}
}

type fakeTokenCredential struct{}

func (fakeTokenCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "fake", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

// fakeImportTransport accepts every import request and answers each poll of the resulting
// operation with pollResponse, keyed by how many imports have been started so far.
type fakeImportTransport struct {
	imports      atomic.Int32
	pollResponse func(importNumber int32) (statusCode int, body string)
}

func (f *fakeImportTransport) Do(req *http.Request) (*http.Response, error) {
	resp := &http.Response{Header: http.Header{}, Request: req}
	if req.Method == http.MethodPost {
		n := f.imports.Add(1)
		resp.StatusCode = http.StatusAccepted
		resp.Header.Set("Location", fmt.Sprintf("https://arm.example.invalid/operationResults/import-%d", n))
		resp.Header.Set("Retry-After", "1")
		resp.Body = io.NopCloser(strings.NewReader(""))
		return resp, nil
	}
	statusCode, body := f.pollResponse(f.imports.Load())
	resp.StatusCode = statusCode
	if statusCode == http.StatusAccepted {
		resp.Header.Set("Location", req.URL.String())
		resp.Header.Set("Retry-After", "1")
	}
	resp.Body = io.NopCloser(strings.NewReader(body))
	return resp, nil
}

// runImportWithRetry runs importImageWithRetry against the fake transport and returns the Gomega
// failure message, or "" if the import succeeded.
func runImportWithRetry(t *testing.T, transport *fakeImportTransport, timeout time.Duration) (failure string) {
	t.Helper()
	client, err := armcontainerregistry.NewRegistriesClient("subscription", fakeTokenCredential{}, &azcorearm.ClientOptions{
		ClientOptions: policy.ClientOptions{
			Transport: transport,
			// Disable the SDK's HTTP retry policy so each fake response reaches the poller as-is.
			Retry: policy.RetryOptions{MaxRetries: -1},
		},
	})
	require.NoError(t, err)

	type gomegaFailure struct{}
	gomega.RegisterFailHandler(func(message string, _ ...int) {
		failure = message
		panic(gomegaFailure{})
	})
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(gomegaFailure); !ok {
				panic(r)
			}
		}
	}()
	importImageWithRetry(context.Background(), client, "rg", "acr", armcontainerregistry.ImportImageParameters{
		Source:     &armcontainerregistry.ImportSource{RegistryURI: to.Ptr("registry"), SourceImage: to.Ptr("image")},
		TargetTags: []*string{to.Ptr("tag")},
		Mode:       to.Ptr(armcontainerregistry.ImportModeForce),
	}, timeout, 10*time.Millisecond)
	return ""
}

// These cases run sequentially because they share Gomega's global fail handler.
func TestImportImageWithRetry(t *testing.T) {
	for _, tc := range []struct {
		name         string
		pollResponse func(importNumber int32) (int, string)
		timeout      time.Duration
		wantFailure  string
		wantImports  int32
	}{
		{
			name: "retries a source-registry blob-copy 401 until the import succeeds",
			pollResponse: func(importNumber int32) (int, string) {
				if importNumber == 1 {
					return http.StatusUnauthorized, acrImportBlobCopyUnauthorizedBody
				}
				return http.StatusOK, "{}"
			},
			timeout:     time.Minute,
			wantImports: 2,
		},
		{
			name: "stops on a non-retryable polling error",
			pollResponse: func(int32) (int, string) {
				return http.StatusBadRequest, `{"error":{"code":"InvalidParameters","message":"image not found"}}`
			},
			timeout:     time.Minute,
			wantFailure: "failed with a non-retryable error",
			wantImports: 1,
		},
		{
			// The SDK poller treats 429 as non-terminal and keeps polling the same operation.
			name: "keeps polling the same import when polling is throttled",
			pollResponse: func(int32) (int, string) {
				return http.StatusTooManyRequests, `{"error":{"code":"TooManyRequests","message":"throttled"}}`
			},
			timeout:     2 * time.Second,
			wantFailure: "context deadline exceeded",
			wantImports: 1,
		},
		{
			name: "stops a stalled import at the deadline",
			pollResponse: func(int32) (int, string) {
				return http.StatusAccepted, ""
			},
			timeout:     2 * time.Second,
			wantFailure: "context deadline exceeded",
			wantImports: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport := &fakeImportTransport{pollResponse: tc.pollResponse}
			start := time.Now()
			failure := runImportWithRetry(t, transport, tc.timeout)
			if tc.wantFailure == "" {
				require.Empty(t, failure, "import should have succeeded")
			} else {
				require.Contains(t, failure, tc.wantFailure)
			}
			require.Equal(t, tc.wantImports, transport.imports.Load(), "number of imports started")
			require.Less(t, time.Since(start), tc.timeout+5*time.Second, "import should not outlive its deadline")
		})
	}
}
