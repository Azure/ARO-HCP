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
	headerClientRequestID      = "x-ms-client-request-id"
	headerRequestID            = "x-ms-request-id"
	headerCorrelationRequestID = "x-ms-correlation-request-id"

	// maxErrorBodyBytes bounds the diagnostic parsing work for a single
	// response. The SDK downloads error bodies regardless; this only limits
	// what this package parses.
	maxErrorBodyBytes = 64 * 1024
	// maxErrorMessageBytes bounds the emitted message text.
	maxErrorMessageBytes = 4 * 1024
	// maxErrorCodeBytes bounds the emitted error code.
	maxErrorCodeBytes = 256
	// maxErrorDetails bounds how many nested entries are inspected.
	maxErrorDetails = 8

	truncationSuffix = "…[truncated]"

	throttleScopeUnknown = "unknown"

	guidPattern = `[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}`
)

// armTarget is the Azure resource a request addressed, to the extent the URL
// identifies it structurally.
type armTarget struct {
	SubscriptionID string
	ResourceID     string
	ResourceType   string
}

// armFailure is the bounded, sanitized view of an Azure error response.
type armFailure struct {
	Code    string
	Message string
	Limit   throttleClassification
}

// throttleClassification names the limit Azure reports as exhausted, including
// the id of the respective resource (e.g. subscription).
// Both values are parsed from the error message and might not be available.
type throttleClassification struct {
	Scope string
	ID    string
}

type armErrorDetail struct {
	Code    string           `json:"code"`
	Message string           `json:"message"`
	Details []armErrorDetail `json:"details"`
}

type armErrorBody struct {
	Error armErrorDetail `json:"error"`
}

// parseARMError reads the SDK-cached error payload. A missing, oversized, or
// malformed body yields an empty result rather than an error: a 429 is still
// worth reporting without its explanation.
func parseARMError(resp *http.Response) armFailure {
	payload, err := azruntime.Payload(resp)
	if err != nil || len(payload) == 0 || len(payload) > maxErrorBodyBytes {
		return armFailure{}
	}

	var body armErrorBody
	if err := json.Unmarshal(payload, &body); err != nil {
		return armFailure{}
	}

	// 1 root message + up to maxErrorDetails detail messages
	messages := make([]string, 0, maxErrorDetails+1)
	messages = append(messages, body.Error.Message)
	// Providers frequently put the actionable explanation in a nested detail.
	for _, detail := range collectDetails(body.Error.Details) {
		messages = append(messages, detail.Message)
	}

	// Extract only recognized scope/ID and numeric delay from the bounded
	// evidence. Free text must still pass redaction before reaching the log.
	evidence := strings.Join(strings.Fields(strings.Join(messages, " ")), " ")
	safe := make([]string, 0, len(messages))
	for _, text := range messages {
		if message := sanitizeErrorText(text); message != "" && !slices.Contains(safe, message) {
			safe = append(safe, message)
		}
	}
	return armFailure{
		Code:    truncateText(sanitizeErrorText(body.Error.Code), maxErrorCodeBytes),
		Message: truncateText(strings.Join(safe, " "), maxErrorMessageBytes),
		Limit:   classifyThrottling(evidence),
	}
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

// Bare key=value secrets occasionally appear in echoed inputs.
var unsafeMessage = regexp.MustCompile(`(?i)-----BEGIN |\b(bearer\s+|basic\s+[a-z0-9+/=]+|[\w-]*(?:sig|signature|password|secret|token|key|credential|authorization)[\w-]*["']?\s*[=:]|eyJ[A-Za-z0-9_-]+\.)`)

// sanitizeErrorText removes content that must never reach logs and collapses
// whitespace so a multi-line provider message stays one readable field.
func sanitizeErrorText(text string) string {
	if text == "" {
		return ""
	}
	text = urlPattern.ReplaceAllString(text, "[redacted-url]")
	if unsafeMessage.MatchString(text) {
		return "[redacted]"
	}
	return strings.Join(strings.Fields(text), " ")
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

// Match the clause that attributes the quota, not any mention of an ID in
// an error. The second capture is the limiting ID (never the actor ID).
var quotaClauses = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bthrottled because (subscription|tenant) ['"]?(` + guidPattern + `)['"]? has issued too many requests\b`),
	regexp.MustCompile(`(?i)\bnumber of ['"]?(?:read|write|delete)['"]? requests for (subscription) ['"]?(` + guidPattern + `)['"]? actor ['"]?` + guidPattern + `['"]? exceeded\b`),
	regexp.MustCompile(`(?i)\b(subscription) ['"]?(` + guidPattern + `)['"]? was used to perform too many calls within last \d+ minutes?\. the number of calls exceeds Microsoft\.Network throttling limit\b`),
}

// classifyThrottling reports a limiting scope only when the response names one
// explicitly. Ambiguous or unrecognized evidence stays unknown so queries never
// attribute throttling to the wrong bucket.
func classifyThrottling(message string) throttleClassification {
	result := throttleClassification{Scope: throttleScopeUnknown}
	for _, clause := range quotaClauses {
		for _, match := range clause.FindAllStringSubmatch(message, -1) {
			bucket := throttleClassification{Scope: strings.ToLower(match[1]), ID: strings.ToLower(match[2])}
			if result.ID != "" && result != bucket {
				return throttleClassification{Scope: throttleScopeUnknown}
			}
			result = bucket
		}
	}
	return result
}

// armTargetURL retains the endpoint and escaped path, never userinfo, query
// parameters (including continuation tokens), or fragments.
func armTargetURL(u *url.URL) string {
	if u == nil || u.Host == "" {
		return ""
	}
	origin := url.URL{Scheme: u.Scheme, Host: u.Host}
	if strings.ContainsAny(u.Path, "?#\r\n") {
		// An encoded query or fragment embedded in the path can contain secrets too.
		return origin.String() + "/[redacted]"
	}
	origin.Path, origin.RawPath = u.Path, u.RawPath
	return origin.String()
}

// parseARMTarget extracts the target from the request path only. Unparsed
// routes yield empty resource fields rather than a guess.
func parseARMTarget(requestURL *url.URL, method string) armTarget {
	if requestURL == nil {
		return armTarget{}
	}
	target := armTarget{}
	escapedPath := strings.ToLower(requestURL.EscapedPath())

	// subscription id
	if rest, ok := strings.CutPrefix(escapedPath, "/subscriptions/"); ok {
		segment, _, _ := strings.Cut(rest, "/")
		if id, err := url.PathUnescape(segment); err == nil && !strings.ContainsAny(id, "/?#\r\n") {
			target.SubscriptionID = strings.ToLower(id)
		}
	}

	// if the path has ? or #, stop after subscription
	if strings.Contains(escapedPath, "%2f") || strings.ContainsAny(requestURL.Path, "?#\r\n") {
		return target
	}

	path := strings.ToLower(strings.TrimSuffix(requestURL.Path, "/"))
	segments := strings.Split(strings.TrimPrefix(path, "/"), "/")
	// An ARM ID has type/name pairs, including each providers/namespace
	// pair. Resource collections and POST actions have one extra segment.
	isResource := len(segments)%2 == 0
	if !isResource {
		if method == http.MethodPost && len(segments) >= 3 && segments[len(segments)-3] != "providers" {
			path = strings.TrimSuffix(path, "/"+segments[len(segments)-1])
		} else {
			// Parse the collection as a member to derive its resource type;
			// never report the synthetic member as a target ID.
			path += "/member"
		}
	}
	if id, err := azcorearm.ParseResourceID(path); err == nil {
		target.ResourceType = strings.ToLower(id.ResourceType.String())
		if isResource {
			target.ResourceID = strings.ToLower(id.String())
		}
	}
	return target
}
