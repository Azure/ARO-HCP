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
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"k8s.io/client-go/rest"

	"github.com/Azure/ARO-HCP/backend/pkg/controllers/controlplaneversion"
)

func TestResolveKarpenterUpgradePair(t *testing.T) {
	const target = `{"nodes":[{"version":"4.22.3"},{"version":"4.22.2"}]}`
	const pairGraph = `{"nodes":[{"version":"4.22.3"},{"version":"4.22.2"},{"version":"4.22.1"}]}`
	const equal = `{"nodes":[{"version":"4.22.3"},{"version":"4.22.2"},{"version":"4.22.2+other"}]}`
	const newer = `{"nodes":[{"version":"4.22.5"},{"version":"4.22.4"},{"version":"4.22.3"}]}`
	for _, tc := range []struct {
		name, first, subsequent string
		calls                   int
		fail, unavailable       string
		sentinel                error
	}{
		{name: "pair", first: target, subsequent: pairGraph, calls: 2},
		{name: "exactly two stable releases serve no pair", first: target, subsequent: target, calls: 5, unavailable: "2 releases found in https://graph.example", sentinel: controlplaneversion.ErrInsufficientReleasesForOffset},
		{name: "empty initial", first: target, subsequent: `{}`, calls: 5, unavailable: "no releases found in https://graph.example", sentinel: controlplaneversion.ErrNoReleasesInChannel},
		{name: "empty target fails", first: `{}`, subsequent: `{}`, calls: 4, fail: "resolve target", sentinel: controlplaneversion.ErrNoReleasesInChannel},
		{name: "one stable release cannot serve target offset", first: `{"nodes":[{"version":"4.22.3"}]}`, subsequent: `{"nodes":[{"version":"4.22.3"}]}`, calls: 4, fail: "resolve target", sentinel: controlplaneversion.ErrInsufficientReleasesForOffset},
		{name: "target decode error", first: `!`, subsequent: `!`, calls: 4, fail: "resolve target"},
		{name: "initial decode error", first: target, subsequent: `!`, calls: 5, fail: "resolve initial"},
		{name: "equal precedence", first: target, subsequent: equal, calls: 2, fail: "does not precede target 4.22.2"},
		{name: "initial above target", first: target, subsequent: newer, calls: 2, fail: "initial 4.22.3 does not precede target 4.22.2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				service := &url.URL{Scheme: "https", Host: "graph.example"}
				calls := 0
				transport := func(r *http.Request) (*http.Response, error) {
					require.Equal(t, service.Host, r.URL.Host)
					require.Equal(t, "stable-4.22", r.URL.Query().Get("channel"))
					body := tc.subsequent
					if calls == 0 {
						body = tc.first
					}
					calls++
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
				}
				initial, target, unavailable := ResolveKarpenterUpgradePair(t.Context(), transport, service, "stable", "4.22")
				require.Equal(t, tc.calls, calls)
				if tc.fail != "" {
					require.Empty(t, target)
					require.ErrorContains(t, unavailable, tc.fail)
					if tc.sentinel != nil {
						require.ErrorIs(t, unavailable, tc.sentinel)
					}
					return
				}
				require.Equal(t, "4.22.2", target)
				if tc.unavailable != "" {
					require.Empty(t, initial)
					require.ErrorContains(t, unavailable, tc.unavailable)
					if tc.sentinel != nil {
						require.ErrorIs(t, unavailable, tc.sentinel)
					}
					return
				}
				require.NoError(t, unavailable)
				require.Equal(t, "4.22.1", initial)
			})
		})
	}
}

func TestKarpenterUpgradePairNightly(t *testing.T) {
	tag := "4.22.0-0.nightly-multi-" + time.Now().UTC().Format(nightlyImageDateLayout)
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	calls := 0
	http.DefaultTransport = manifestRoundTripper(func(req *http.Request) (*http.Response, error) {
		calls++
		require.Contains(t, req.URL.Path, "/releasestream/4.22.0-0.nightly-multi/tags")
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"tags":[{"name":"` + tag + `"}]}`))}, nil
	})
	initial, target, unavailable := ResolveKarpenterUpgradePair(t.Context(), nil, nil, "nightly", "4.22")
	require.Equal(t, 1, calls)
	require.Equal(t, tag, target)
	require.Empty(t, initial)
	require.ErrorContains(t, unavailable, "only supports offset zero")
}

func TestUpdateOpenShiftAzureNodeClassVersion(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				assert.Equal(t, http.MethodPatch, r.Method, "the update must patch the existing NodeClass")
				assert.Equal(t, "/apis/karpenter.hypershift.openshift.io/v1alpha1/openshiftazurenodeclasses/autonode-e2e", r.URL.Path, "the update must use the customer NodeClass API")
				assert.Equal(t, "application/merge-patch+json", r.Header.Get("Content-Type"), "the patch must preserve other fields")
				var body map[string]any
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&body), "the patch must contain valid JSON")
				assert.Equal(t, map[string]any{"spec": map[string]any{"version": "4.22.23"}}, body, "the patch must change only spec.version")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				if status == http.StatusOK {
					_, _ = w.Write([]byte(`{"apiVersion":"karpenter.hypershift.openshift.io/v1alpha1","kind":"OpenShiftAzureNodeClass","metadata":{"name":"autonode-e2e"}}`))
				} else {
					_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"Forbidden","code":403}`))
				}
			}))
			t.Cleanup(server.Close)
			err := UpdateOpenShiftAzureNodeClassVersion(t.Context(), &rest.Config{Host: server.URL}, "autonode-e2e", "4.22.23")
			if status == http.StatusOK {
				require.NoError(t, err, "a successful patch must return no error")
			} else {
				require.ErrorContains(t, err, `failed to set OpenShiftAzureNodeClass "autonode-e2e" spec.version to "4.22.23"`, "an API failure must identify the NodeClass and the target version")
			}
			assert.Equal(t, int32(1), requests.Load(), "the update must not recreate resources or delete nodes")
		})
	}
}

func TestUpdateOpenShiftAzureNodeClassVersionRejectsInvalidInput(t *testing.T) {
	for _, version := range []string{"", "4.22", "not-a-version", "4.22.0-" + strings.Repeat("a", 64)} {
		err := UpdateOpenShiftAzureNodeClassVersion(t.Context(), nil, "autonode-e2e", version)
		require.ErrorContains(t, err, "must be a full semantic version", "invalid versions must fail before an API request")
	}
	err := UpdateOpenShiftAzureNodeClassVersion(t.Context(), nil, "", "4.22.23")
	require.ErrorContains(t, err, "name must not be empty", "an empty name must fail before an API request")
}
