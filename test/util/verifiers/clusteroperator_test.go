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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"

	configv1 "github.com/openshift/api/config/v1"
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

// TestVerifyAllClusterOperatorsAvailableReportsReasonAndMessage covers the
// failure report for an operator whose Available condition is False: the report
// must carry the condition's reason and a single-line collapse of its message
// (e.g. image-registry "NoReplicasAvailable: The deployment does not have
// available replicas"), because that is the first clue for triage and was
// previously dropped from the output (ARO-30684).
func TestVerifyAllClusterOperatorsAvailableReportsReasonAndMessage(t *testing.T) {
	clusterOperators := &configv1.ClusterOperatorList{
		Items: []configv1.ClusterOperator{
			{
				ObjectMeta: metav1.ObjectMeta{Name: "image-registry"},
				Status: configv1.ClusterOperatorStatus{
					Conditions: []configv1.ClusterOperatorStatusCondition{
						{
							Type:    configv1.OperatorAvailable,
							Status:  configv1.ConditionFalse,
							Reason:  "NoReplicasAvailable",
							Message: "Available: The deployment does not have available replicas\nNodeCADaemonAvailable: The daemon set node-ca has available replicas",
						},
					},
				},
			},
		},
	}
	body, err := json.Marshal(clusterOperators)
	require.NoError(t, err)

	// Cancel the context from inside the transport after the first response is
	// served, so the first (immediate) poll completes and records its
	// observation, and the poll loop then exits on the cancelled context
	// instead of waiting out the 20s interval. This is deterministic: the test
	// does not depend on a wall-clock timeout firing at the right moment.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	config := &rest.Config{
		Host: "https://api.example",
		Transport: imagePullRoundTripper(func(request *http.Request) (*http.Response, error) {
			defer cancel()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(string(body))),
			}, nil
		}),
	}

	err = VerifyAllClusterOperatorsAvailable().Verify(ctx, config)
	require.Error(t, err)
	require.Contains(t, err.Error(), "image-registry")
	require.Contains(t, err.Error(), "reason=NoReplicasAvailable")
	require.Contains(t, err.Error(), `message="Available: The deployment does not have available replicas NodeCADaemonAvailable: The daemon set node-ca has available replicas"`)
	// The message is rendered with %q, so a newline that survived the collapse
	// would appear as the literal two-character sequence backslash-n. Checking
	// for that sequence (not an actual newline) is what proves the flattening.
	require.NotContains(t, err.Error(), "\\n")
}
