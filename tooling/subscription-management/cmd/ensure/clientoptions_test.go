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
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"

	"github.com/Azure/ARO-HCP/tooling/subscription-management/pkg/access"
	"github.com/Azure/ARO-HCP/tooling/subscription-management/pkg/pim"
)

type fakeCredential struct{}

func (fakeCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "token", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

type recordingTransport struct{ requests []*http.Request }

func (r *recordingTransport) Do(req *http.Request) (*http.Response, error) {
	r.requests = append(r.requests, req)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"value":[]}`)),
		Request:    req,
	}, nil
}

// Every ARM request must carry the tool's application ID in the User-Agent and
// a client request ID, so it can be found in the Activity Log.
func TestARMClientsAreTraceable(t *testing.T) {
	transport := &recordingTransport{}
	options := armClientOptions()
	options.Transport = transport

	accessClient, err := access.NewARMClient(sub, fakeCredential{}, options)
	if err != nil {
		t.Fatal(err)
	}
	pimClient, err := pim.NewARMClient(fakeCredential{}, options)
	if err != nil {
		t.Fatal(err)
	}
	scope := access.SubscriptionScope(sub)
	if _, err := accessClient.ListAssignments(t.Context(), scope, ownerID); err != nil {
		t.Fatal(err)
	}
	if _, err := accessClient.ListInstances(t.Context(), scope, ownerID); err != nil {
		t.Fatal(err)
	}
	if _, err := pimClient.GetEligibility(t.Context(), scope, groupID, access.OwnerRoleID); err != nil {
		t.Fatal(err)
	}

	if len(transport.requests) != 3 {
		t.Fatalf("recorded %d requests, want 3", len(transport.requests))
	}
	seen := map[string]bool{}
	for _, req := range transport.requests {
		if ua := req.Header.Get("User-Agent"); !strings.Contains(ua, "sub-mgmt/") {
			t.Errorf("%s: User-Agent %q lacks the sub-mgmt application ID", req.URL.Path, ua)
		}
		id := req.Header.Get("x-ms-client-request-id")
		if id == "" || seen[id] {
			t.Errorf("%s: client request ID %q is missing or reused", req.URL.Path, id)
		}
		seen[id] = true
	}
}
