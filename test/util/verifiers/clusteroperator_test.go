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

package verifiers

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"k8s.io/client-go/rest"
)

// TestVerifyAllClusterOperatorsAvailableContextExpirationMidRequest covers the
// case where the polling context's deadline fires while a ClusterOperator List
// is in flight. client-go surfaces that as "client rate limiter Wait returned
// an error: context deadline exceeded" even though no throttling occurred, and
// before the fix that message replaced the verifier's last real observation in
// the timeout report. The verifier must report the context expiration itself.
func TestVerifyAllClusterOperatorsAvailableContextExpirationMidRequest(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	config := &rest.Config{
		Host: "https://api.example",
		Transport: imagePullRoundTripper(func(request *http.Request) (*http.Response, error) {
			// Simulate client-go when the deadline fires mid-request: the rate
			// limiter returns the expired context error before reserving any
			// tokens.
			<-request.Context().Done()
			return nil, fmt.Errorf("client rate limiter Wait returned an error: %w", request.Context().Err())
		}),
	}

	err := VerifyAllClusterOperatorsAvailable().Verify(ctx, config)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "rate limiter")
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestVerifyAllClusterOperatorsAtClusterVersionPolling(t *testing.T) {
	for _, testCase := range []struct {
		name             string
		operatorVersions []string
		timeout          time.Duration
		expectTimeout    bool
	}{
		{
			name:             "waits for operator convergence",
			operatorVersions: []string{"4.21.1", "4.22.1"},
			timeout:          time.Second,
		},
		{
			name:             "timeout reports the unsettled operator and versions",
			operatorVersions: []string{"4.21.1"},
			timeout:          50 * time.Millisecond,
			expectTimeout:    true,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			observations := 0
			config := &rest.Config{
				Host: "https://api.example",
				Transport: imagePullRoundTripper(func(request *http.Request) (*http.Response, error) {
					var body string
					switch request.URL.Path {
					case "/apis/config.openshift.io/v1/clusterversions/version":
						body = `{"apiVersion":"config.openshift.io/v1","kind":"ClusterVersion","status":{"desired":{"version":"4.22.1"}}}`
					case "/apis/config.openshift.io/v1/clusteroperators":
						version := testCase.operatorVersions[min(observations, len(testCase.operatorVersions)-1)]
						observations++
						body = fmt.Sprintf(`{"apiVersion":"config.openshift.io/v1","kind":"ClusterOperatorList","items":[{"metadata":{"name":"monitoring"},"status":{"versions":[{"name":"operator","version":%q}],"conditions":[{"type":"Available","status":"True"},{"type":"Progressing","status":"False"}]}}]}`, version)
					default:
						return nil, fmt.Errorf("unexpected request: %s", request.URL.Path)
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(body)),
					}, nil
				}),
			}
			verifier := verifyAllClusterOperatorsAtClusterVersionImpl{
				timeout: testCase.timeout, pollInterval: time.Millisecond,
			}

			err := verifier.Verify(t.Context(), config)

			if testCase.expectTimeout {
				require.ErrorContains(t, err, "VerifyAllClusterOperatorsAtClusterVersion timed out")
				require.ErrorContains(t, err, "monitoring (version 4.21.1, want 4.22.1)")
				t.Logf("rollout timeout diagnostics: %v", err)
			} else {
				require.NoError(t, err)
				require.GreaterOrEqual(t, observations, 2, "the verifier must wait past the initial unsettled observation")
			}
		})
	}
}
