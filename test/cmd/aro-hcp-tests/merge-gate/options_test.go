// Copyright 2025 Microsoft Corporation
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

package mergegate

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
)

const validSpec = `{"type":"presubmit","refs":{"org":"Azure","repo":"ARO-HCP"}}`

// validOpts returns a RawOptions with every required input populated.
func validOpts() *RawOptions {
	return &RawOptions{
		URL:          "https://dash.example.com",
		JobSpec:      validSpec,
		ClientID:     "id",
		ClientSecret: "secret",
		TokenURL:     "https://login.example.com/oauth2/token",
		Scopes:       []string{"api://dash/.default"},
	}
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*RawOptions)
		wantErr bool
	}{
		{name: "valid"},
		{name: "http localhost endpoint allowed", mutate: func(o *RawOptions) { o.URL = "http://localhost:8080" }},
		{name: "http 127.0.0.1 endpoint allowed", mutate: func(o *RawOptions) { o.URL = "http://127.0.0.1:8080" }},
		{name: "plain http endpoint rejected", mutate: func(o *RawOptions) { o.URL = "http://dash.example.com" }, wantErr: true},
		{name: "http non-loopback endpoint rejected", mutate: func(o *RawOptions) { o.URL = "http://10.0.0.5:8080" }, wantErr: true},
		{name: "insecure token url rejected", mutate: func(o *RawOptions) { o.TokenURL = "http://login.example.com/token" }, wantErr: true},
		{name: "empty token url rejected", mutate: func(o *RawOptions) { o.TokenURL = "" }, wantErr: true},
		{name: "empty job spec rejected", mutate: func(o *RawOptions) { o.JobSpec = "" }, wantErr: true},
		{name: "malformed job spec rejected", mutate: func(o *RawOptions) { o.JobSpec = "{" }, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o := validOpts()
			if tc.mutate != nil {
				tc.mutate(o)
			}
			_, err := o.Validate()
			if tc.wantErr && err == nil {
				t.Fatal("expected validation error")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestRetryAfter(t *testing.T) {
	stamp := time.Now().UTC().Add(2 * time.Second)
	tests := []struct {
		name   string
		header string
		want   time.Duration
	}{
		{name: "absent"},
		{name: "seconds", header: "5", want: 5 * time.Second},
		{name: "seconds capped", header: "300", want: maxRetryAfter},
		{name: "zero seconds honored as neutral", header: "0"},
		{name: "http date", header: stamp.Format(http.TimeFormat), want: 1 * time.Second},
		{name: "http date in the past", header: time.Now().UTC().Add(-time.Minute).Format(http.TimeFormat)},
		{name: "http date beyond cap", header: time.Now().UTC().Add(2 * time.Hour).Format(http.TimeFormat), want: maxRetryAfter},
		{name: "unparsable", header: "soon"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			if tc.header != "" {
				h.Set("Retry-After", tc.header)
			}
			got := retryAfter(h)
			if tc.name == "http date" {
				if got < time.Second-500*time.Millisecond || got > 2*time.Second {
					t.Fatalf("expected http date delay around 2s, got %s", got)
				}
				return
			}
			if got != tc.want {
				t.Fatalf("expected %s, got %s", tc.want, got)
			}
		})
	}
}

func TestIsTransientStatus(t *testing.T) {
	tests := []struct {
		code int
		want bool
	}{
		{http.StatusOK, false},
		{http.StatusCreated, false},
		{http.StatusFound, false},
		{http.StatusBadRequest, false},
		{http.StatusUnauthorized, false},
		{http.StatusForbidden, false},
		{http.StatusNotFound, false},
		{http.StatusTooManyRequests, true},
		{http.StatusInternalServerError, true},
		{http.StatusBadGateway, true},
		{http.StatusServiceUnavailable, true},
		{http.StatusGatewayTimeout, true},
		{599, true},
	}
	for _, tc := range tests {
		if got := isTransientStatus(tc.code); got != tc.want {
			t.Errorf("isTransientStatus(%d) = %v, want %v", tc.code, got, tc.want)
		}
	}
}

func TestAttemptStatusClassification(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		retryAfter string
		retryable  bool
		after      time.Duration
		wantErr    string
		verdictOK  bool
	}{
		{name: "ok verdict parses", status: http.StatusOK, body: `{"merge":true,"reason":"clean","adxUrl":"https://adx/1"}`, retryable: false, verdictOK: true},
		{name: "ok malformed verdict not retryable", status: http.StatusOK, body: `{`, retryable: false, wantErr: "failed to parse verdict"},
		{name: "429 is retryable", status: http.StatusTooManyRequests, body: `rate limited`, retryable: true, wantErr: "Too Many Requests"},
		{name: "500 is retryable", status: http.StatusInternalServerError, body: `boom`, retryable: true, wantErr: "Internal Server Error"},
		{name: "503 retry-after seconds honored", status: http.StatusServiceUnavailable, body: `{"merge":false,"reason":"error"}`, retryAfter: "7", retryable: true, after: 7 * time.Second, wantErr: "Service Unavailable"},
		{name: "503 retry-after capped", status: http.StatusServiceUnavailable, body: "", retryAfter: "999", retryable: true, after: maxRetryAfter, wantErr: "Service Unavailable"},
		{name: "504 is retryable", status: http.StatusGatewayTimeout, body: "", retryable: true, wantErr: "Gateway Timeout"},
		{name: "404 is not retryable", status: http.StatusNotFound, body: "not found", retryable: false, wantErr: "unexpected status 404"},
		{name: "401 is not retryable", status: http.StatusUnauthorized, body: "nope", retryable: false, wantErr: "unexpected status 401"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/merge-gate" {
					t.Errorf("unexpected path %s", r.URL.Path)
				}
				if r.Header.Get("Content-Type") != "application/json" {
					t.Errorf("unexpected content type")
				}
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()

			v, hint, err := testOptions(server.URL, 0).attempt(t.Context())
			if tc.verdictOK {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if !v.Merge {
					t.Fatal("expected merge verdict")
				}
				return
			}
			if err == nil {
				t.Fatal("expected error")
			}
			if hint.retryable != tc.retryable {
				t.Errorf("retryable = %v, want %v", hint.retryable, tc.retryable)
			}
			if hint.after != tc.after {
				t.Errorf("retryAfter = %s, want %s", hint.after, tc.after)
			}
			if got := err.Error(); !strings.Contains(got, tc.wantErr) {
				t.Errorf("error %q does not contain %q", got, tc.wantErr)
			}
		})
	}
}

func TestAttemptTransientThenSucceeds(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch atomic.AddInt32(&calls, 1) {
		case 1, 2:
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"merge":false,"reason":"error"}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"merge":true,"reason":"clean"}`)
		}
	}))
	defer server.Close()

	v, err := runGate(t, server.URL, 3)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !v.Merge {
		t.Fatal("expected merge verdict after retries")
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Fatalf("expected 3 attempts, got %d", got)
	}
}

func TestAttemptExhaustsRetriesAndFailsClosed(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"merge":false,"reason":"error"}`)
	}))
	defer server.Close()

	_, err := runGate(t, server.URL, 3)
	if err == nil {
		t.Fatal("expected failure after retry exhaustion")
	}
	if got := err.Error(); !strings.Contains(got, "temporarily unavailable") {
		t.Fatalf("last transient error not surfaced: %q", got)
	}
	if got := atomic.LoadInt32(&calls); got != 4 {
		t.Fatalf("expected 4 attempts, got %d", got)
	}
}

func TestAttempt429Retries(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, "rate limited")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"merge":true,"reason":"clean"}`)
	}))
	defer server.Close()

	v, err := runGate(t, server.URL, 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !v.Merge {
		t.Fatal("expected merge verdict after retry")
	}
}

func TestAttemptNonRetryableDoesNotRetry(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, "denied")
	}))
	defer server.Close()

	_, err := runGate(t, server.URL, 3)
	if err == nil {
		t.Fatal("expected error")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected 1 attempt, got %d", got)
	}
}

func testClient() *http.Client {
	return &http.Client{Timeout: 2 * time.Second}
}

func testOptions(gateURL string, retries int) *Options {
	opts := validOpts()
	opts.URL = gateURL
	opts.Retries = retries
	validated, err := opts.Validate()
	if err != nil {
		panic(err)
	}
	return &Options{completedOptions: &completedOptions{validatedOptions: validated.validatedOptions, client: testClient()}}
}

// TestQueryHonorsRetryAfter locks in the fix for Chai's reports on #8682:
// Retry-After must drive the actual wait between requests, and a transient
// failure that is followed by a non-retryable response must surface the
// non-retryable error, not the transient one.
func TestQueryHonorsRetryAfter(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
		case 2:
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"merge":true,"reason":"clean"}`)
		}
	}))
	defer server.Close()

	// Shrink every computed delay so the test only waits for the server's hint.
	base, factor, jitter, cap := retryBaseDelay, retryFactor, retryJitter, retryCap
	retryBaseDelay, retryFactor, retryJitter, retryCap = time.Millisecond, 1, 0, time.Millisecond
	t.Cleanup(func() { retryBaseDelay, retryFactor, retryJitter, retryCap = base, factor, jitter, cap })

	start := time.Now()
	v, err := queryForTest(t, server.URL, 1)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !v.Merge {
		t.Fatal("expected merge verdict on the second attempt")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected 2 requests, got %d", got)
	}
	if elapsed < 500*time.Millisecond {
		t.Fatalf("expected to honor Retry-After=1, but elapsed %s", elapsed)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("expected to wait only ~1s for the hint, but elapsed %s", elapsed)
	}
}

// TestQueryReturnsNonRetryableErrorWhenTransientPrecedesIt pins the ordering
// bug Chai flagged: 429 then 403 must report the 403, not the 429.
func TestQueryReturnsNonRetryableErrorWhenTransientPrecedesIt(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer server.Close()

	base, factor, jitter, cap := retryBaseDelay, retryFactor, retryJitter, retryCap
	retryBaseDelay, retryFactor, retryJitter, retryCap = time.Millisecond, 1, 0, time.Millisecond
	t.Cleanup(func() { retryBaseDelay, retryFactor, retryJitter, retryCap = base, factor, jitter, cap })

	_, err := queryForTest(t, server.URL, 3)
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "temporarily unavailable") {
		t.Fatalf("reported the transient 429 instead of the terminal 403: %q", err)
	}
	if !strings.Contains(err.Error(), "unexpected status 403") {
		t.Fatalf("expected the 403 status in the error, got %q", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected 2 requests, got %d", got)
	}
}

func queryForTest(t *testing.T, gateURL string, retries int) (verdict, error) {
	t.Helper()
	return testOptions(gateURL, retries).query(context.Background(), logr.Discard())
}

func runGate(t *testing.T, gateURL string, retries int) (verdict, error) {
	t.Helper()
	shrinkTestDelay(t)
	return testOptions(gateURL, retries).query(context.Background(), logr.Discard())
}

// shrinkTestDelay shrinks the package backoff for the duration of a test.
func shrinkTestDelay(t *testing.T) {
	t.Helper()
	base, factor, jitter, cap := retryBaseDelay, retryFactor, retryJitter, retryCap
	retryBaseDelay, retryFactor, retryJitter, retryCap = time.Millisecond, 1, 0, time.Millisecond
	t.Cleanup(func() { retryBaseDelay, retryFactor, retryJitter, retryCap = base, factor, jitter, cap })
}
