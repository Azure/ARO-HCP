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
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	azruntime "github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
)

const (
	// maxErrorBodyBytes bounds the diagnostic parsing work for a single
	// response. The SDK downloads error bodies regardless; this only limits
	// what this package parses.
	maxErrorBodyBytes = 64 * 1024
	// maxErrorMessageBytes bounds the emitted message text.
	maxErrorMessageBytes = 4 * 1024
	// maxErrorDetails bounds how many nested entries are inspected.
	maxErrorDetails = 8

	truncationSuffix = "…[truncated]"
)

type armErrorDetail struct {
	Message string           `json:"message"`
	Details []armErrorDetail `json:"details"`
}

type armErrorBody struct {
	Error armErrorDetail `json:"error"`
}

// parseARMError reads the SDK-cached error payload and returns the bounded,
// sanitized error message. A missing, oversized, or malformed body yields an
// empty string rather than an error: a 429 is still worth reporting without
// its explanation.
func parseARMError(resp *http.Response) string {
	payload, err := azruntime.Payload(resp)
	if err != nil || len(payload) == 0 || len(payload) > maxErrorBodyBytes {
		return ""
	}

	var body armErrorBody
	if err := json.Unmarshal(payload, &body); err != nil {
		return ""
	}

	// 1 root message + up to maxErrorDetails detail messages
	messages := make([]string, 0, maxErrorDetails+1)
	messages = append(messages, body.Error.Message)
	// Providers frequently put the actionable explanation in a nested detail.
	for _, detail := range collectDetails(body.Error.Details) {
		messages = append(messages, detail.Message)
	}

	safe := make([]string, 0, len(messages))
	for _, text := range messages {
		if message := sanitizeErrorText(text); message != "" && !slices.Contains(safe, message) {
			safe = append(safe, message)
		}
	}
	return truncateText(strings.Join(safe, " "), maxErrorMessageBytes)
}

// collectDetails flattens nested details breadth-first up to the inspection
// budget, so a deeply nested explanation is still found without unbounded work.
func collectDetails(details []armErrorDetail) []armErrorDetail {
	collected := make([]armErrorDetail, 0, maxErrorDetails)
	queue := slices.Clone(details[:min(len(details), maxErrorDetails)])
	for len(queue) > 0 && len(collected) < maxErrorDetails {
		current := queue[0]
		queue = queue[1:]
		collected = append(collected, current)
		available := maxErrorDetails - len(collected) - len(queue)
		queue = append(queue, current.Details[:min(available, len(current.Details))]...)
	}
	return collected
}

// Provider messages can echo URLs that carry SAS tokens or other secrets.
var urlPattern = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://\S+`)

// sanitizeErrorText removes urls and collapses
// whitespace so a multi-line provider message stays one readable field.
func sanitizeErrorText(text string) string {
	// Normalize Unicode whitespace before the regexes, whose \s is ASCII-only.
	text = strings.Join(strings.Fields(text), " ")
	text = urlPattern.ReplaceAllString(text, "[redacted-url]")
	return text
}

// caps a string to at most `limit“ bytes, appending …[truncated] when it has to cut.
func truncateText(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	keep := limit - len(truncationSuffix)
	if keep < 0 {
		keep = 0
	}
	// Avoid splitting a multi-byte rune.
	for keep > 0 && !utf8.RuneStart(text[keep]) {
		keep--
	}
	return text[:keep] + truncationSuffix
}

// retryAfterHeaders lists the throttling-delay response headers in the order
// the Azure SDK itself honors them (see azcore internal/shared.RetryAfter),
// paired with the unit.
var retryAfterHeaders = []struct {
	name string
	unit time.Duration
}{
	{"Retry-After-Ms", time.Millisecond},
	{"x-ms-retry-after-ms", time.Millisecond},
	{"Retry-After", time.Second},
}

const urlCutoffChars = "?#\r\n"

// retryAfterSeconds returns the server-advised delay rounded up to whole
// seconds, or zero when no header names one. A bare integer is read in the
// header's unit; the Retry-After header also accepts an HTTP-date, measured as
// the delay from now. Sub-second delays from the millisecond headers round up so
// the field never advises waiting less than the server asked.
func retryAfterSeconds(resp *http.Response) int64 {
	for _, header := range retryAfterHeaders {
		value := strings.TrimSpace(resp.Header.Get(header.name))
		if value == "" {
			continue
		}
		var delay time.Duration
		if n, err := strconv.Atoi(value); err == nil {
			delay = time.Duration(n) * header.unit
		} else if header.unit == time.Second {
			if when, err := http.ParseTime(value); err == nil {
				delay = time.Until(when)
			}
		}
		if delay > 0 {
			// Round up: a sub-second delay still advises at least one second.
			return int64((delay + time.Second - 1) / time.Second)
		}
	}
	return 0
}

// redactUrl keeps the endpoint and decoded path up to the first delimiter,
// without userinfo, query, or fragment.
func redactUrl(inputURL *url.URL) string {
	if inputURL == nil {
		return ""
	}
	path := inputURL.Path
	if delimiter := strings.IndexAny(path, urlCutoffChars); delimiter >= 0 {
		path = path[:delimiter] + "/[redacted]"
	}
	origin := url.URL{Scheme: inputURL.Scheme, Host: inputURL.Host}
	return origin.String() + path
}

// armTarget is the Azure resource a request addressed, to the extent the URL
// identifies it structurally.
type armTarget struct {
	URL            string
	SubscriptionID string
	ResourceType   string
}

// parseARMTarget extracts the target from the request path only. Unparsed
// routes yield empty resource fields rather than a guess.
func parseARMTarget(requestURL *url.URL) armTarget {
	if requestURL == nil {
		return armTarget{}
	}

	target := armTarget{URL: strings.ToLower(redactUrl(requestURL))}
	path := requestURL.EscapedPath()
	if delimiter := strings.IndexAny(requestURL.Path, urlCutoffChars); delimiter >= 0 {
		path = requestURL.Path[:delimiter]
	}

	id, err := azcorearm.ParseResourceID(path)
	if err != nil {
		// Collection URLs omit the trailing resource name.
		id, err = azcorearm.ParseResourceID(strings.TrimSuffix(path, "/") + "/_")
	}
	if err == nil {
		target.SubscriptionID = strings.ToLower(id.SubscriptionID)
		target.ResourceType = strings.ToLower(id.ResourceType.String())
	}
	return target
}
