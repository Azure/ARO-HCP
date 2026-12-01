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

package prow

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// realJUNIT is a trimmed copy of the junit_operator.xml produced by a failed
// image-updater run (build 2102759945211482112): the CSI color payloads
// arrive without ESC bytes (raw ESC is illegal in XML), plus make noise and
// a JSON error payload.
const realJUNIT = `<?xml version="1.0" encoding="UTF-8"?>
<testsuites>
  <testsuite name="step graph" tests="9" skipped="0" failures="1" time="1213.6">
    <testcase name="Build image aro-hcp-automation-image-update from the repository" time="923.7">
    </testcase>
    <testcase name="Run multi-stage step aro-hcp-automation-image-update" time="3">
      <failure message="">make[1]: Entering directory '/opt/app-root/src/github.com/Azure/ARO-HCP/tooling/image-updater'
&#129;&quot;[37m[14:20:38.819][0m[91mERROR:[0m[97mcommand failed[0m[90m{&quot;err&quot;: &quot;failed to fetch latest value for aksCommandRuntime: tag master.210916.2 has no creation timestamp&quot;}[0m
make[1]: *** [Makefile:25: update] Error 1</failure>
    </testcase>
  </testsuite>
</testsuites>`

func TestClassifyJUnitExtractsStepAndErrorLine(t *testing.T) {
	reason, err := classifyJUnit([]byte(realJUNIT))
	if err != nil {
		t.Fatalf("classifyJUnit: %v", err)
	}
	want := `Run multi-stage step aro-hcp-automation-image-update: ERROR:command failed{"err": "failed to fetch latest value for aksCommandRuntime: tag master.210916.2 has no creation timestamp"}`
	if reason != want {
		t.Fatalf("reason = %q, want %q", reason, want)
	}
}

// shellFailureJUNIT is a trimmed copy of the junit_operator.xml produced by
// the failed observability image-updater run (build 2128187625708720128): the
// step log prefixes lines with ISO-8601 timestamps, and its root cause is a
// shell failure line that carries no "error" marker.
const shellFailureJUNIT = `<?xml version="1.0" encoding="UTF-8"?>
<testsuites>
  <testsuite name="step graph" tests="6" skipped="0" failures="1" time="315.08">
    <testcase name="Run multi-stage step aro-hcp-automation-image-update" time="249">
      <failure message="">[2026-12-02T18:02:01+0000] bundle: publishing observability
[2026-12-02T18:02:01+0000] publish: production job periodic-ci-Azure-ARO-HCP-main-image-updater-image-updater-observability
[2026-12-02T18:02:35+0000] checkout: running main at 93c620d7298af995a5990d67574ede65a00ab405
make: Entering directory '/go/src/github.com/Azure/ARO-HCP/tooling/imgctl'
make: Leaving directory '/go/src/github.com/Azure/ARO-HCP/tooling/imgctl'
make: Entering directory '/go/src/github.com/Azure/ARO-HCP/tooling/templatize'
set -e; cd ./; \
	go build -mod=vendor -o "$tmp" .; \
make: Leaving directory '/go/src/github.com/Azure/ARO-HCP/tooling/templatize'
/bin/bash: line 169: ./image-updater: No such file or directory
[2026-12-02T18:06:10+0000] [error] image: the observability release failed
[2026-12-02T18:06:10+0000] [error] Script failed with exit code 1. Cleaning up...
{"component":"entrypoint","error":"wrapped process failed: exit status 1","level":"error","msg":"Error executing test process","time":"2026-12-02T18:06:10Z"}
error: failed to execute wrapped command: exit status 1</failure>
    </testcase>
  </testsuite>
</testsuites>`

func TestClassifyJUnitReportsShellRootCauseWithoutTimestamp(t *testing.T) {
	reason, err := classifyJUnit([]byte(shellFailureJUNIT))
	if err != nil {
		t.Fatalf("classifyJUnit: %v", err)
	}
	want := "Run multi-stage step aro-hcp-automation-image-update: /bin/bash: line 169: ./image-updater: No such file or directory"
	if reason != want {
		t.Fatalf("reason = %q, want %q", reason, want)
	}
	if strings.Contains(reason, "2026-12-02") {
		t.Fatalf("reason = %q, want no timestamp", reason)
	}
}

func TestFirstErrorLinePrefersErrorOverDistantShellFailure(t *testing.T) {
	text := `set -e; cd ./;
cat: /tmp/harmless-fallback: No such file or directory
make: Entering directory '/go/src/github.com/Azure/ARO-HCP/tooling/imgctl'
[91mERROR:[0m the real failure
`
	if got := firstErrorLine(text); got != "ERROR: the real failure" {
		t.Fatalf("firstErrorLine = %q, want the error line", got)
	}
}

func TestFirstErrorLineFallsBackToFatalOnlyAtLineStart(t *testing.T) {
	text := `set -e; cd ./;
warning: non-fatal lock mismatch, continuing
fatal: could not read config
`
	if got := firstErrorLine(text); got != "fatal: could not read config" {
		t.Fatalf("firstErrorLine = %q, want the fatal line", got)
	}
}

func TestClassifyJUnitNoFailures(t *testing.T) {
	reason, err := classifyJUnit([]byte(`<?xml version="1.0"?>
<testsuites><testsuite name="step graph" tests="1" failures="0">
  <testcase name="all good" time="1"></testcase>
</testsuite></testsuites>`))
	if err != nil {
		t.Fatalf("classifyJUnit: %v", err)
	}
	if reason != "" {
		t.Fatalf("reason = %q, want empty (no failing step)", reason)
	}
}

func TestClassifyJUnitTruncatesLongReasons(t *testing.T) {
	long := `<?xml version="1.0"?>
<testsuites><testsuite name="step graph" tests="1" failures="1">
  <testcase name="step" time="1"><failure message="">` +
		repeatString("x", 500) + ` error line</failure></testcase>
</testsuite></testsuites>`
	reason, err := classifyJUnit([]byte(long))
	if err != nil {
		t.Fatalf("classifyJUnit: %v", err)
	}
	if got := len([]rune(reason)); got > 200 {
		t.Fatalf("reason length = %d runes, want <= 200", got)
	}
}

func TestClassifyJUnitMalformedXML(t *testing.T) {
	if _, err := classifyJUnit([]byte("not xml at all")); err == nil {
		t.Fatal("classifyJUnit succeeded on malformed XML, want error")
	}
}

func TestGCSReasonClientFetchesJUnitForBuild(t *testing.T) {
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if r.URL.Query().Get("alt") != "media" {
			t.Errorf("query alt = %q, want media", r.URL.Query().Get("alt"))
		}
		_, _ = w.Write([]byte(realJUNIT))
	}))
	defer server.Close()

	client := &GCSReasonClient{
		baseURL: server.URL,
		bucket:  "test-platform-results-public",
		http:    server.Client(),
		logger:  testLogger(),
	}
	reason, final := client.FailureReason(context.Background(), "periodic-ci-Azure-ARO-HCP-main-image-updater-image-updater-observability", "42")
	if reason == "" || !final {
		t.Fatalf("reason = %q, final = %v, want classified final reason", reason, final)
	}
	wantPath := "/storage/v1/b/test-platform-results-public/o/logs/periodic-ci-Azure-ARO-HCP-main-image-updater-image-updater-observability/42/artifacts/junit_operator.xml"
	if gotPath != wantPath {
		t.Fatalf("request path = %q, want %q", gotPath, wantPath)
	}
}

func TestGCSReasonClientMissingArtifact(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	client := &GCSReasonClient{baseURL: server.URL, http: server.Client(), logger: testLogger()}
	reason, final := client.FailureReason(context.Background(), "some-job", "42")
	if reason != "" || final {
		t.Fatalf("reason = %q, final = %v, want empty and retryable on missing artifact", reason, final)
	}
}

func TestGCSReasonClientNoFailingStepIsFinal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<testsuites><testsuite><testcase name="Run multi-stage step update"/></testsuite></testsuites>`))
	}))
	defer server.Close()

	client := &GCSReasonClient{baseURL: server.URL, http: server.Client(), logger: testLogger()}
	reason, final := client.FailureReason(context.Background(), "some-job", "42")
	if reason != "" || !final {
		t.Fatalf("reason = %q, final = %v, want empty and final", reason, final)
	}
}

func TestGCSReasonClientMalformedJUnitIsFinal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("not xml at all"))
	}))
	defer server.Close()

	client := &GCSReasonClient{baseURL: server.URL, http: server.Client(), logger: testLogger()}
	reason, final := client.FailureReason(context.Background(), "some-job", "42")
	if reason != "" || !final {
		t.Fatalf("reason = %q, final = %v, want empty and final (a retry cannot parse it either)", reason, final)
	}
}

// Statuses that can change on retry are retried; other rejections are final.
func TestGCSReasonClientStatusHandling(t *testing.T) {
	for _, tc := range []struct {
		status    int
		wantFinal bool
	}{
		{http.StatusNotFound, false},
		{http.StatusRequestTimeout, false},
		{http.StatusTooManyRequests, false},
		{http.StatusServiceUnavailable, false},
		{http.StatusForbidden, true},
		{http.StatusBadRequest, true},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
		}))
		client := &GCSReasonClient{baseURL: server.URL, http: server.Client(), logger: testLogger()}
		reason, final := client.FailureReason(context.Background(), "some-job", "42")
		server.Close()
		if reason != "" || final != tc.wantFinal {
			t.Errorf("status %d: reason = %q, final = %v, want empty and final = %v", tc.status, reason, final, tc.wantFinal)
		}
	}
}

// An oversized junit is final rather than parsed truncated: a retry fetches
// the same bytes.
func TestGCSReasonClientOversizedJUnitIsFinal(t *testing.T) {
	failing := `<testsuites><testsuite><testcase name="step"><failure message="ERROR: boom"/></testcase></testsuite></testsuites>`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(failing + strings.Repeat(" ", maxJUnitBytes)))
	}))
	defer server.Close()

	client := &GCSReasonClient{baseURL: server.URL, http: server.Client(), logger: testLogger()}
	reason, final := client.FailureReason(context.Background(), "some-job", "42")
	if reason != "" || !final {
		t.Fatalf("reason = %q, final = %v, want empty and final", reason, final)
	}
}

func repeatString(s string, n int) string {
	out := make([]byte, 0, len(s)*n)
	for i := 0; i < n; i++ {
		out = append(out, s...)
	}
	return string(out)
}

func TestCleanReasonTextPreservesTabAndCarriageReturnSeparators(t *testing.T) {
	// Tabs and carriage returns must become spaces, not vanish: dropping
	// them merges words in the alert's failure reason.
	got := cleanReasonText("ERROR:\tconnection\trefused\r\nlevel=error msg=\"failed\"")
	want := "ERROR: connection refused \nlevel=error msg=\"failed\""
	if got != want {
		t.Fatalf("cleanReasonText = %q, want %q", got, want)
	}
}
