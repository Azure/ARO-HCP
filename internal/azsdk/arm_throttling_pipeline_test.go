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

// This test lives outside the azsdk package so its frames are attributed the
// way reconciliation code would be: frames inside azsdk are deliberately
// skipped when choosing the reported source location.
package azsdk_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	azruntime "github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"

	"github.com/Azure/ARO-HCP/internal/azsdk"
)

const identityURL = "https://management.azure.com/subscriptions/64f0619f-ebc2-4156-9d91-c4c781de7e54" +
	"/resourceGroups/rg/providers/Microsoft.ManagedIdentity/userAssignedIdentities/mi"

// A captured ARM 429 body, so the plumbing tests carry a realistic payload.
// What is parsed out of it is asserted in arm_throttling_test.go.
func observedBody(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile("testdata/arm429/" + name)
	require.NoError(t, err)
	return string(body)
}

type throttlingTransport func(*http.Request) (*http.Response, error)

func (f throttlingTransport) Do(req *http.Request) (*http.Response, error) { return f(req) }

// scriptedTransport replays the given statuses in order, repeating the last.
func scriptedTransport(body string, statuses ...int) (throttlingTransport, *int) {
	calls := 0
	var transport throttlingTransport = func(req *http.Request) (*http.Response, error) {
		status := statuses[min(calls, len(statuses)-1)]
		calls++
		return newResponse(req, status, body), nil
	}
	return transport, &calls
}

func newResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{
		Request:       req,
		StatusCode:    status,
		ContentLength: int64(len(body)),
		Header:        http.Header{"Content-Type": []string{"application/json"}},
		Body:          io.NopCloser(strings.NewReader(body)),
	}
}

// throttlingPipeline builds a real SDK pipeline with the policy installed the
// way production wiring installs it.
func throttlingPipeline(t *testing.T, transport policy.Transporter, maxRetries int32) (azruntime.Pipeline, *bytes.Buffer) {
	t.Helper()
	var logs bytes.Buffer
	options := azsdk.WithARMThrottlingLogging(&azcorearm.ClientOptions{
		ClientOptions: policy.ClientOptions{
			Transport: transport,
			Telemetry: policy.TelemetryOptions{Disabled: true},
			Retry: policy.RetryOptions{
				MaxRetries:    maxRetries,
				RetryDelay:    time.Nanosecond,
				MaxRetryDelay: time.Nanosecond,
			},
		},
	})

	pipeline := azruntime.NewPipeline("throttling-test", "v0.0.0", azruntime.PipelineOptions{}, &options.ClientOptions)
	return pipeline, &logs
}

func newRequest(t *testing.T, logs *bytes.Buffer, method, requestURL string) *policy.Request {
	t.Helper()
	logger := logr.FromSlogHandler(slog.NewJSONHandler(logs, nil))
	req, err := azruntime.NewRequest(logr.NewContext(context.Background(), logger), method, requestURL)
	require.NoError(t, err)
	return req
}

// throttlingEventsFrom returns the "arm" payload of every emitted throttling event.
// It returns an error rather than taking *testing.T, so a caller on the test
// goroutine can require.NoError it, while a caller inside a goroutine can
// propagate it without calling t.FailNow (which must run only on the test's own
// goroutine).
func throttlingEventsFrom(logs *bytes.Buffer) ([]map[string]any, error) {
	var events []map[string]any
	decoder := json.NewDecoder(strings.NewReader(logs.String()))
	for decoder.More() {
		var entry map[string]any
		if err := decoder.Decode(&entry); err != nil {
			return nil, err
		}
		if entry["msg"] != azsdk.ARMThrottlingEventName {
			continue
		}
		payload, ok := entry["arm"].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("event is missing its arm payload: %v", entry)
		}
		events = append(events, payload)
	}
	return events, nil
}

// Pagination and long-running-operation polling are separate SDK requests, so
// each throttled follow-up is its own first attempt.
func TestThrottledPageAndPoll(t *testing.T) {
	t.Parallel()

	var transport throttlingTransport = func(req *http.Request) (*http.Response, error) {
		resp := &http.Response{Request: req, Header: make(http.Header), StatusCode: http.StatusTooManyRequests, Body: http.NoBody}
		switch {
		// first paging call lands here, subsequent calls return 429 (default from above)
		case strings.HasSuffix(req.URL.Path, "/resourcegroups") && req.URL.Query().Get("page") == "":
			resp.StatusCode = http.StatusOK
			resp.Body = io.NopCloser(strings.NewReader(`{"value":[],"nextLink":"https://management.azure.com/subscriptions/sub/resourcegroups?page=2"}`))
		case req.Method == http.MethodDelete:
			resp.StatusCode = http.StatusAccepted
			resp.Header.Set("Location", "https://management.azure.com/subscriptions/sub/operations/delete")
		}
		// poll calls return 429 (default from above)
		return resp, nil
	}

	options := azsdk.WithARMThrottlingLogging(nil)
	options.Transport = transport
	options.Retry.MaxRetries = -1
	// avoid Azure’s auto-RP-registration policy
	options.DisableRPRegistration = true
	client, err := armresources.NewResourceGroupsClient("sub", &azfake.TokenCredential{}, options)
	require.NoError(t, err)

	var logs bytes.Buffer
	logger := logr.FromSlogHandler(slog.NewJSONHandler(&logs, nil))
	ctx := logr.NewContext(t.Context(), logger)

	pager := client.NewListPager(nil)
	_, err = pager.NextPage(ctx)
	require.NoError(t, err)
	_, err = pager.NextPage(ctx)
	require.Error(t, err)

	poller, err := client.BeginDelete(ctx, "rg", nil)
	require.NoError(t, err)
	response, err := poller.Poll(ctx)
	// poll returns no error for non-terminal failures like 429
	require.NoError(t, err)
	require.Equal(t, http.StatusTooManyRequests, response.StatusCode)

	events, err := throttlingEventsFrom(&logs)
	require.NoError(t, err)
	require.Len(t, events, 2)
	for _, event := range events {
		require.EqualValues(t, 1, event["attempt"])
		require.Equal(t, http.MethodGet, event["method"])
	}
}

func TestThrottledAttemptsAreLogged(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		statuses     []int
		maxRetries   int32
		wantAttempts []int
		wantCalls    int
	}{
		{name: "single throttled attempt", statuses: []int{429}, maxRetries: -1, wantAttempts: []int{1}, wantCalls: 1},
		{name: "throttling hidden by a successful retry", statuses: []int{429, 200}, maxRetries: 3, wantAttempts: []int{1}, wantCalls: 2},
		{name: "repeated throttling", statuses: []int{429, 429, 200}, maxRetries: 3, wantAttempts: []int{1, 2}, wantCalls: 3},
		{name: "retries exhausted", statuses: []int{429}, maxRetries: 2, wantAttempts: []int{1, 2, 3}, wantCalls: 3},
		{name: "server error then throttling", statuses: []int{500, 429, 200}, maxRetries: 3, wantAttempts: []int{2}, wantCalls: 3},
		{name: "success is not logged", statuses: []int{200}, maxRetries: 3, wantCalls: 1},
		{name: "other errors are not logged", statuses: []int{404}, maxRetries: -1, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			transport, calls := scriptedTransport(observedBody(t, "subscription-actor.json"), tc.statuses...)
			pipeline, logs := throttlingPipeline(t, transport, tc.maxRetries)

			_, err := pipeline.Do(newRequest(t, logs, http.MethodGet, identityURL))

			require.NoError(t, err)

			events, err := throttlingEventsFrom(logs)
			require.NoError(t, err)

			require.Lenf(t, events, len(tc.wantAttempts), "unexpected event count:\n%s", logs.String())
			require.Equalf(t, tc.wantCalls, *calls, "instrumentation changed retry behavior")
			for i, event := range events {
				require.EqualValuesf(t, tc.wantAttempts[i], event["attempt"], "event %d attempt", i)
				require.EqualValuesf(t, 429, event["status_code"], "event %d status", i)
			}
		})
	}
}

// The calling workload, not the SDK or the instrumentation, must be reported.
func TestThrottledAttemptReportsCallingSource(t *testing.T) {
	t.Parallel()
	transport, _ := scriptedTransport(observedBody(t, "subscription-actor.json"), http.StatusTooManyRequests)
	pipeline, logs := throttlingPipeline(t, transport, -1)

	_, err := pipeline.Do(newRequest(t, logs, http.MethodGet, identityURL))

	require.NoError(t, err)

	events, err := throttlingEventsFrom(logs)
	require.NoError(t, err)
	require.Len(t, events, 1)
	file, _ := events[0]["source_file"].(string)
	require.Truef(t, strings.HasSuffix(file, "internal/azsdk/arm_throttling_pipeline_test.go"), "source_file = %q, want this test file", file)
	line, ok := events[0]["source_line"].(float64)
	require.True(t, ok, "source_line missing or not a number")
	require.Positive(t, line)
}

func TestThrottlingPolicyPreservesResponseAndError(t *testing.T) {
	t.Parallel()
	transport, _ := scriptedTransport(observedBody(t, "subscription-actor.json"), http.StatusTooManyRequests)
	pipeline, logs := throttlingPipeline(t, transport, -1)

	resp, err := pipeline.Do(newRequest(t, logs, http.MethodGet, identityURL))
	require.NoError(t, err)

	// Callers must still be able to read the body the policy inspected.
	payload, err := azruntime.Payload(resp)
	require.NoError(t, err, "response payload became unreadable")
	require.Equal(t, observedBody(t, "subscription-actor.json"), string(payload), "response payload changed")

	responseError := azruntime.NewResponseError(resp)
	require.Contains(t, responseError.Error(), "SubscriptionRequestsThrottled", "SDK error construction lost the Azure error")
}

func TestThrottlingPolicyPreservesTransportError(t *testing.T) {
	t.Parallel()
	transportError := errors.New("sensitive-transport-error")
	var transport throttlingTransport = func(*http.Request) (*http.Response, error) {
		return nil, transportError
	}
	pipeline, logs := throttlingPipeline(t, transport, -1)

	_, err := pipeline.Do(newRequest(t, logs, http.MethodGet, identityURL))

	require.ErrorIs(t, err, transportError, "transport error was not preserved")

	events, err := throttlingEventsFrom(logs)
	require.NoError(t, err)
	require.Empty(t, events, "a transport failure produced a throttling event")
	require.NotContains(t, logs.String(), "sensitive-transport-error", "transport error text reached the log")
}

func TestThrottlingIsLoggedForEveryMethod(t *testing.T) {
	t.Parallel()
	for _, method := range []string{
		http.MethodGet, http.MethodHead, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodPost, "PURGE",
	} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			transport, _ := scriptedTransport(observedBody(t, "subscription-actor.json"), http.StatusTooManyRequests)
			pipeline, logs := throttlingPipeline(t, transport, -1)

			_, err := pipeline.Do(newRequest(t, logs, method, identityURL))

			require.NoError(t, err)

			events, err := throttlingEventsFrom(logs)
			require.NoError(t, err)
			require.Lenf(t, events, 1, "expected one event for %s", method)
			require.Equal(t, method, events[0]["method"])
		})
	}
}

// Attempt state must live on the request, not on the shared policy instance.
func TestThrottlingAttemptStateIsPerRequest(t *testing.T) {
	t.Parallel()
	transport := throttlingTransport(func(req *http.Request) (*http.Response, error) {
		return newResponse(req, http.StatusTooManyRequests, observedBody(t, "subscription-actor.json")), nil
	})
	maxRetries := int32(1)
	pipeline, _ := throttlingPipeline(t, transport, maxRetries)

	var group errgroup.Group
	for range 8 {
		group.Go(func() error {
			var logs bytes.Buffer
			logger := logr.FromSlogHandler(slog.NewJSONHandler(&logs, nil))
			req, err := azruntime.NewRequest(logr.NewContext(context.Background(), logger), http.MethodGet, identityURL)
			if err != nil {
				return err
			}
			if _, err := pipeline.Do(req); err != nil {
				return err
			}
			events, err := throttlingEventsFrom(&logs)
			if err != nil {
				return err
			}
			// initial event + 1 retry
			if len(events) != 2 || events[0]["attempt"] != float64(1) || events[1]["attempt"] != float64(2) {
				return fmt.Errorf("attempt numbering leaked across requests: %v", events)
			}
			return nil
		})
	}
	require.NoError(t, group.Wait())
}

// Startup and CLI requests can reach ARM before a logger is in context. The
// policy must fall back to stderr so the event is still emitted. This drives the
// pipeline with a logger-less context and reads what reaches stderr.
func TestThrottledAttemptWithoutContextLogger(t *testing.T) {
	type throttlingLogEntry struct {
		Message string `json:"msg"`
		ARM     struct {
			StatusCode int `json:"status_code"`
		} `json:"arm"`
	}

	// Redirect the process stderr into a pipe so the fallback's output can be
	// read back. This mutates global state, so the test cannot run in parallel.
	read, write, err := os.Pipe()
	require.NoError(t, err)
	original := os.Stderr
	os.Stderr = write
	t.Cleanup(func() { os.Stderr = original })

	transport, _ := scriptedTransport(observedBody(t, "storage.json"), http.StatusTooManyRequests)
	pipeline, _ := throttlingPipeline(t, transport, -1)

	// context.Background() carries no logger, forcing the stderr fallback.
	req, err := azruntime.NewRequest(context.Background(), http.MethodGet, identityURL)
	require.NoError(t, err)

	_, err = pipeline.Do(req)

	require.NoError(t, err)
	require.NoError(t, write.Close())

	logged, err := io.ReadAll(read)
	require.NoError(t, err)

	var entry throttlingLogEntry
	require.NoError(t, json.Unmarshal(logged, &entry))
	require.Equal(t, azsdk.ARMThrottlingEventName, entry.Message)
	require.Equal(t, http.StatusTooManyRequests, entry.ARM.StatusCode)
}
