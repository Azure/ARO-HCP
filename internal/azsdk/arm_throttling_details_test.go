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

package azsdk

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

func TestARMErrorSizeLimit(t *testing.T) {
	t.Parallel()
	const body = `{"error":{"message":"throttled"}}`
	atLimit := body + strings.Repeat(" ", maxErrorBodyBytes-len(body))

	parsed := parseARMError(&http.Response{Body: io.NopCloser(strings.NewReader(atLimit))})
	require.Equal(t, "throttled", parsed)

	parsed = parseARMError(&http.Response{Body: io.NopCloser(strings.NewReader(atLimit + " "))})
	require.Empty(t, parsed)
}

func TestSanitizeErrorText(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		input string
		want  string
	}{
		{name: "collapses whitespace", input: "Too\tmany\n\u00a0requests", want: "Too many requests"},
		{name: "redacts URL", input: "See https://arm.example.test/path?sig=secret for details", want: "See [redacted-url] for details"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, sanitizeErrorText(tc.input))
		})
	}
}

func TestParseARMErrorFlattensNestedDetail(t *testing.T) {
	t.Parallel()

	payload, err := json.Marshal(armErrorBody{
		Error: armErrorDetail{
			Message: "Too many requests",
			Details: []armErrorDetail{{Details: []armErrorDetail{{Message: "See https://arm.example.test/path?sig=secret"}}}},
		},
	})
	require.NoError(t, err)

	parsed := parseARMError(&http.Response{Body: io.NopCloser(strings.NewReader(string(payload)))})
	require.Equal(t, "Too many requests See [redacted-url]", parsed)
}

// retry_after_seconds normalizes the server-advised delay from whichever
// throttling header is present, honoring the same header precedence as the Azure
// SDK, rounding sub-second values up, and never parsing the delay out of the
// error message.
func TestRetryAfterSeconds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		headers map[string]string
		want    int64
	}{
		{"seconds header", map[string]string{"Retry-After": "30"}, 30},
		{"surrounding whitespace", map[string]string{"Retry-After": " 30 "}, 30},
		// Millisecond headers round up: 1500ms -> 2s, a bare 1ms -> 1s.
		{"retry-after-ms rounds up", map[string]string{"Retry-After-Ms": "1500"}, 2},
		{"x-ms-retry-after-ms rounds up", map[string]string{"x-ms-retry-after-ms": "2001"}, 3},
		{"whole-second ms value", map[string]string{"Retry-After-Ms": "2000"}, 2},
		{"sub-second ms value", map[string]string{"x-ms-retry-after-ms": "1"}, 1},
		// Preference order: a valid ms header wins over the seconds header.
		{
			name:    "ms header preferred over seconds",
			headers: map[string]string{"Retry-After-Ms": "1500", "Retry-After": "30"},
			want:    2,
		},
		// An invalid higher-preference header is skipped for the next one.
		{
			name:    "falls through an invalid higher-preference header",
			headers: map[string]string{"Retry-After-Ms": "nope", "x-ms-retry-after-ms": "2500"},
			want:    3,
		},
		{"absent", nil, 0},
		{"non-numeric", map[string]string{"Retry-After": "soon"}, 0},
		{"zero", map[string]string{"Retry-After": "0"}, 0},
		{"negative", map[string]string{"Retry-After": "-5"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resp := &http.Response{Header: http.Header{}}
			for name, value := range tc.headers {
				resp.Header.Set(name, value)
			}

			result := retryAfterSeconds(resp)

			require.Equal(t, tc.want, result)
		})
	}

	// The Retry-After header also accepts an HTTP-date, measured as the delay
	// from now;
	future := &http.Response{Header: http.Header{"Retry-After": {time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)}}}
	result := retryAfterSeconds(future)
	require.Positive(t, result)
	require.LessOrEqual(t, result, int64(time.Hour/time.Second))

	past := &http.Response{Header: http.Header{"Retry-After": {time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat)}}}
	require.Zero(t, retryAfterSeconds(past))
}

func TestRedactURL(t *testing.T) {
	t.Parallel()

	const target = armTestEndpoint + "/subscriptions/Sub"
	for _, tc := range []struct{ name, rawURL, want string }{
		{"preserves path casing", target, target},
		{"outputs decoded path", target + "/a%2Fb%20c", target + "/a/b c"},
		{"strips query", target + "?sig=test-secret", target},
		{"strips fragment", target + "#test-secret", target},
		{"strips userinfo, query, and fragment", "https://user:test-password@arm.example.test/subscriptions/Sub?sig=test-secret#test-fragment", target},
		{"redacts from encoded question mark", target + "%3Fsig=test-secret", target + "/[redacted]"},
		{"redacts from encoded fragment delimiter", target + "%23test-secret", target + "/[redacted]"},
		{"redacts from encoded newline", target + "%0D%0Atest-secret", target + "/[redacted]"},
		{"decodes path before the first delimiter", target + "/a%2fb%3fsecret%23more", target + "/a/b/[redacted]"},
		{"decodes only once", target + "/literal%253Ftext", target + "/literal%3Ftext"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parsed, err := url.Parse(tc.rawURL)
			require.NoError(t, err)

			result := redactUrl(parsed)

			require.Equal(t, tc.want, result)
		})
	}

	require.Empty(t, redactUrl(nil))
	require.Empty(t, redactUrl(&url.URL{}))
}

func TestParseARMTarget(t *testing.T) {
	t.Parallel()
	const sub = "00000000-0000-0000-0000-000000000001"
	for _, tc := range []struct {
		name, path, wantSub, wantType string
	}{
		{"resource", "/subscriptions/" + sub + "/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet", sub, "microsoft.network/virtualnetworks"},
		{"collection fallback", "/subscriptions/" + sub + "/resourceGroups", sub, "microsoft.resources/resourcegroups"},
		{"delimiter truncated before parse", "/subscriptions/" + sub + "%3Fsig=secret", sub, "microsoft.resources/subscriptions"},
		{"unparseable route", "/", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parsed, err := url.Parse(armTestEndpoint + tc.path)
			require.NoError(t, err)

			result := parseARMTarget(parsed)

			require.Equal(t, tc.wantSub, result.SubscriptionID)
			require.Equal(t, tc.wantType, result.ResourceType)
		})
	}

	require.Empty(t, parseARMTarget(nil))
}

func TestTruncateText(t *testing.T) {
	t.Parallel()
	result := truncateText("short", 10)
	require.Equal(t, "short", result)

	result = truncateText(strings.Repeat("a", maxErrorMessageBytes*2), maxErrorMessageBytes)
	require.Len(t, result, maxErrorMessageBytes)
	require.True(t, strings.HasSuffix(result, truncationSuffix))

	// Cutting mid-rune would emit invalid UTF-8.
	result = truncateText(strings.Repeat("ä", 40), 41)
	require.True(t, utf8.ValidString(result))

	result = truncateText("abc", 1)
	require.Equal(t, truncationSuffix, result)
}
