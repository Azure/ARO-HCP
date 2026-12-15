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

package toolchain

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

// TestReadBuilderEvidence exercises trusted artifact retrieval and rejects invalid evidence.
func TestReadBuilderEvidence(t *testing.T) {
	const (
		latestPath   = "latest-build.txt"
		finishedPath = "12345/finished.json"
		logPath      = "12345/artifacts/test/build-log.txt"
	)
	now := time.Now().Truncate(time.Second).UTC()
	finishedAt := now.Add(-time.Hour)
	marker := builderMarker + "go1.26.11\n"
	finished := fmt.Sprintf(`{"result":"SUCCESS","passed":true,"timestamp":%d}`, finishedAt.Unix())
	tests := []struct {
		name, path, body, wantError string
		status                      int
		blocked, unreadable         bool
	}{
		{name: "ready", path: logPath, body: "prefix " + marker + marker + "job succeeded\n"},
		{name: "missing latest build", path: latestPath, status: http.StatusNotFound, blocked: true, wantError: "not available yet"},
		{name: "pending build", path: finishedPath, status: http.StatusNotFound, blocked: true, wantError: "not available yet"},
		{name: "missing log", path: logPath, status: http.StatusNotFound, blocked: true, wantError: "not available yet"},
		{name: "invalid build ID", path: latestPath, body: "../../12345", blocked: true, wantError: "decimal build ID"},
		{name: "malformed finished metadata", path: finishedPath, body: finished + "{}", blocked: true, wantError: "malformed finished.json"},
		{name: "wrong result despite pass", path: finishedPath, body: strings.Replace(finished, "SUCCESS", "FAILURE", 1), blocked: true, wantError: "did not pass"},
		{name: "success without pass", path: finishedPath, body: strings.Replace(finished, "true", "false", 1), blocked: true, wantError: "did not pass"},
		{name: "stale proof", path: finishedPath, body: fmt.Sprintf(`{"result":"SUCCESS","passed":true,"timestamp":%d}`, now.Add(-31*time.Hour).Unix()), blocked: true, wantError: "more than 30h0m0s ago"},
		{name: "future timestamp", path: finishedPath, body: fmt.Sprintf(`{"result":"SUCCESS","passed":true,"timestamp":%d}`, now.Add(time.Hour).Unix()), blocked: true, wantError: "invalid completion timestamp"},
		{name: "nonpositive timestamp", path: finishedPath, body: `{"result":"SUCCESS","passed":true,"timestamp":0}`, blocked: true, wantError: "invalid completion timestamp"},
		{name: "no anchored marker", path: logPath, body: "prefix " + marker, blocked: true, wantError: "exactly one valid"},
		{name: "duplicate marker", path: logPath, body: marker + marker, blocked: true, wantError: "exactly one valid"},
		{name: "prerelease marker", path: logPath, body: builderMarker + "go1.27rc1\n", blocked: true, wantError: "exactly one valid"},
		{name: "unreadable log after marker", path: logPath, body: marker, unreadable: true, wantError: "read interrupted"},
		{name: "oversize metadata", path: latestPath, body: strings.Repeat("1", builderMetadataMax+1), wantError: "exceeds"},
		{name: "oversize log", path: logPath, body: marker + strings.Repeat("padding line\n", builderLogMax/len("padding line\n")+1), wantError: "exceeds"},
		{name: "oversize log line", path: logPath, body: marker + strings.Repeat("a", builderLineMax+1), wantError: "scan builder log"},
		{name: "server error", path: latestPath, status: http.StatusInternalServerError, wantError: "HTTP 500"},
		{name: "redirect", path: latestPath, status: http.StatusFound, wantError: "HTTP 302"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			artifacts := map[string]string{latestPath: "12345\n", finishedPath: finished, logPath: marker}
			client := &http.Client{Transport: plannerTransport(func(req *http.Request) (*http.Response, error) {
				path, trusted := strings.CutPrefix(req.URL.String(), builderResultsRoot)
				body, exists := artifacts[path]
				if !trusted || !exists || req.Method != http.MethodGet {
					return nil, fmt.Errorf("unexpected artifact request: %s %s", req.Method, req.URL)
				}
				resp := &http.Response{StatusCode: http.StatusOK}
				if path == tt.path {
					body = tt.body
					if tt.status != 0 {
						resp.StatusCode = tt.status
					}
					if tt.status == http.StatusFound {
						resp.Header = http.Header{"Location": {"https://example.com/latest-build.txt"}}
					}
				}
				var reader io.Reader = strings.NewReader(body)
				if path == tt.path && tt.unreadable {
					reader = io.MultiReader(reader, iotest.ErrReader(errors.New("read interrupted")))
				}
				resp.Body = io.NopCloser(reader)
				return resp, nil
			})}
			got, err := readBuilderEvidence(t.Context(), client)
			if tt.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantError) || errors.Is(err, ErrBlocked) != tt.blocked || (got != BuilderEvidence{}) {
					t.Fatalf("evidence = %+v, error = %v; want no evidence and %q (blocked: %t)", got, err, tt.wantError, tt.blocked)
				}
				return
			}
			want := BuilderEvidence{Version: "go1.26.11", BuildID: "12345", FinishedAt: finishedAt}
			if got != want || err != nil {
				t.Fatalf("readBuilderEvidence = %+v, %v; want %+v", got, err, want)
			}
		})
	}
}
