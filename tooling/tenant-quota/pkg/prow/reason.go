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
	"encoding/xml"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// maxReasonRunes bounds the failure_reason label value.
const maxReasonRunes = 200

// maxJUnitBytes bounds the junit read; step-graph junits are a few KB.
const maxJUnitBytes = 1 << 20

// ansiRegexp matches ANSI SGR color sequences with or without the ESC
// prefix: the junit served over the GCS API carries the CSI payloads bare
// (raw ESC does not survive the XML encoding).
var ansiRegexp = regexp.MustCompile(`\x1b?\[[0-9;]*m`)

// ReasonClient classifies why a Prow run failed. final reports whether the
// answer can be cached: true once the junit was read (reason may be empty when
// it has no failing step), false when the fetch failed and should be retried.
type ReasonClient interface {
	FailureReason(ctx context.Context, jobName, buildID string) (reason string, final bool)
}

// GCSReasonClient reads a run's junit step graph from the Prow results bucket
// over the public GCS JSON API and reduces it to one line naming the failing
// step and its first error message.
type GCSReasonClient struct {
	baseURL string
	bucket  string
	http    *http.Client
	logger  *slog.Logger
}

// NewGCSReasonClient returns a ReasonClient reading junit step graphs from
// the given bucket.
func NewGCSReasonClient(bucket string, timeout time.Duration, logger *slog.Logger) *GCSReasonClient {
	return &GCSReasonClient{
		baseURL: "https://storage.googleapis.com",
		bucket:  bucket,
		http:    &http.Client{Timeout: timeout},
		logger:  logger,
	}
}

// FailureReason fetches and classifies the run's step graph. Fetch failures
// return final=false so the caller retries. A fetched junit is final: a retry
// returns the same bytes, so one with no failing step, too large, or
// unparseable yields an empty reason, logged with its cause. A missing
// classification must never fail the whole poll.
func (c *GCSReasonClient) FailureReason(ctx context.Context, jobName, buildID string) (string, bool) {
	object := fmt.Sprintf("logs/%s/%s/artifacts/junit_operator.xml", jobName, buildID)
	u := fmt.Sprintf("%s/storage/v1/b/%s/o/%s?alt=media", c.baseURL, c.bucket, url.PathEscape(object))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", false
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusNotFound, resp.StatusCode == http.StatusRequestTimeout,
		resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode >= 500:
		// Not uploaded yet, throttled, or a server error: retry.
		return "", false
	default:
		// Other statuses (e.g. 403 from bucket ACLs) will not change on retry.
		c.logger.Info("Prow junit fetch rejected, failure reason not classified", "jobName", jobName, "buildID", buildID, "status", resp.StatusCode)
		return "", true
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxJUnitBytes+1))
	if err != nil {
		return "", false
	}
	if len(data) > maxJUnitBytes {
		c.logger.Info("Prow junit exceeds size limit, failure reason not classified", "jobName", jobName, "buildID", buildID, "limitBytes", maxJUnitBytes)
		return "", true
	}
	reason, err := classifyJUnit(data)
	if err != nil {
		c.logger.Info("Prow junit could not be parsed, failure reason not classified", "jobName", jobName, "buildID", buildID, "error", err)
		return "", true
	}
	if reason == "" {
		c.logger.Info("Prow junit has no failing step, failure reason not classified", "jobName", jobName, "buildID", buildID)
	}
	return reason, true
}

type junitSuites struct {
	Suites []junitSuite `xml:"testsuite"`
}

type junitSuite struct {
	TestCases []junitCase `xml:"testcase"`
}

type junitCase struct {
	Name    string     `xml:"name,attr"`
	Failure *junitBody `xml:"failure"`
	Error   *junitBody `xml:"error"`
}

type junitBody struct {
	Message string `xml:"message,attr"`
	Text    string `xml:",chardata"`
}

// classifyJUnit reduces a ci-operator step-graph junit to "step name: first
// error line". Unparseable XML returns an error; a graph with no failing
// step returns an empty string.
func classifyJUnit(data []byte) (string, error) {
	var suites junitSuites
	if err := xml.Unmarshal(data, &suites); err != nil {
		return "", fmt.Errorf("parse junit: %w", err)
	}

	for _, suite := range suites.Suites {
		for _, tc := range suite.TestCases {
			body := tc.Failure
			if body == nil {
				body = tc.Error
			}
			if body == nil {
				continue
			}
			line := firstErrorLine(body.Message + "\n" + body.Text)
			if line == "" {
				continue
			}
			if tc.Name == "" {
				return truncateRunes(line, maxReasonRunes), nil
			}
			return truncateRunes(tc.Name+": "+line, maxReasonRunes), nil
		}
	}
	return "", nil
}

// logTimestampRegexp matches leading bracketed log timestamps, either
// wall-clock ("[14:20:38.819]") or ISO-8601 ("[2026-12-02T18:06:10+0000]").
var logTimestampRegexp = regexp.MustCompile(
	`^(?:\[\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?\]|` +
		`\[\d{2}:\d{2}:\d{2}(?:\.\d+)?\])`)

// cleanReasonText strips ANSI escapes plus the non-ASCII and control bytes
// ci-operator's log capture leaves behind (0x81, U+FFFD) and normalizes
// whitespace.
func cleanReasonText(text string) string {
	text = ansiRegexp.ReplaceAllString(text, "")
	var b strings.Builder
	for _, r := range text {
		switch {
		case r < 32 && r != '\n' && r != '\t' && r != '\r', r == 127, r > unicode.MaxASCII:
			continue
		case r == '\t' || r == '\r':
			b.WriteRune(' ')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// shellFailureMarkers are bash failure messages that carry no "error" marker
// of their own; a step's root cause is often only visible in such a line.
var shellFailureMarkers = []string{
	"no such file or directory",
	"command not found",
}

// fatalRegexp matches a "fatal" abort at the start of a line (git's
// "fatal:", the Go runtime's "fatal error:"), so words like "non-fatal"
// do not match.
var fatalRegexp = regexp.MustCompile(`(?i)^fatal\b`)

// isShellFailureLine reports whether a log line is a shell or VCS failure
// that carries no "error" marker of its own.
func isShellFailureLine(line string) bool {
	lower := strings.ToLower(line)
	for _, marker := range shellFailureMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return fatalRegexp.MatchString(line)
}

// firstErrorLine returns the first line containing "error", falling back to
// the first shell-failure line and then the first non-empty line. A shell
// failure directly before the first "error" line is the cause that line
// reports, so it wins. A line opening a JSON object is joined with the next
// non-empty line.
func firstErrorLine(text string) string {
	lines := nonEmptyLines(cleanReasonText(text))
	firstShellFailure := -1
	for i, line := range lines {
		if firstShellFailure < 0 && isShellFailureLine(line) {
			firstShellFailure = i
		}
		if !strings.Contains(strings.ToLower(line), "error") {
			continue
		}
		if i > 0 && isShellFailureLine(lines[i-1]) {
			return lines[i-1]
		}
		if strings.HasSuffix(line, "{") && i+1 < len(lines) {
			line += lines[i+1]
		}
		return line
	}
	if firstShellFailure >= 0 {
		return lines[firstShellFailure]
	}
	if len(lines) > 0 {
		return lines[0]
	}
	return ""
}

// nonEmptyLines trims each line (leading control junk, quotes, log
// timestamps) and drops empty results.
func nonEmptyLines(text string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(strings.TrimFunc(line, func(r rune) bool {
			return !unicode.IsPrint(r) || r == '"'
		}))
		line = strings.TrimSpace(logTimestampRegexp.ReplaceAllString(line, ""))
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

func truncateRunes(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max])
}

// compile-time interface check.
var _ ReasonClient = (*GCSReasonClient)(nil)
