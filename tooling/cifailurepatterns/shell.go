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

package cifailurepatterns

import (
	"encoding/json"
	"strconv"
	"strings"
)

const shellErrorPrefix = "error running Shell Step, failed to execute shell command: "

func extractShellError(input Input) (Finding, bool) {
	value, location, ok := shellErrorValue(input.Text)
	if !ok {
		return Finding{}, false
	}
	body, ok := singleShellBody(value)
	if !ok {
		return Finding{}, false
	}

	// Reuse existing diagnostic selection, but never let provider/code scans
	// reach preceding attempts. Independent diagnostic records are not a
	// causal chain: preserve them together instead of promoting one to cause.
	if !hasMultipleShellDiagnostics(body) {
		scoped := body
		if rootAzureErrorCode(body) == "" {
			scoped = bestInnerStepErrorLine(body)
		}
		if scoped != "" {
			finding := extractOrdinaryError(Input{Text: scoped, TestName: input.TestName, Source: input.Source})
			finding.Locations = []Location{location}
			return finding, true
		}
	}

	compacted := compactShellOutput(body)
	canonical := cleanCanonical(compacted)
	bareStatus := isBareShellProcessStatus(compacted)
	if bareStatus {
		if name := strings.TrimSpace(input.TestName); name != "" {
			canonical = collapseWS(name + ": " + canonical)
		} else {
			// The transport supplies no command identity. Do not manufacture
			// one or introduce a new globally bare process-status key.
			canonical = shellErrorPrefix + canonical
		}
	}
	finding := finishFinding(input, evidencePick{text: body, rule: "pipeline.shell_output", outcome: "fallback"}, canonical, "", "", "")
	if bareStatus {
		finding.QualityReasons = append(finding.QualityReasons, "generic_evidence")
	}
	finding.Locations = []Location{location}
	return finding, true
}

func isBareShellProcessStatus(text string) bool {
	if !strings.HasPrefix(text, "signal: ") && !strings.HasPrefix(text, "exit status ") {
		return false
	}
	match := reShellProcessStatus.FindStringIndex(text)
	return match != nil && match[0] == 0
}

// shellErrorValue accepts complete producer frames, not an arbitrary occurrence
// of a shell wrapper in an ARM/Helm aggregate or in retry history.
func shellErrorValue(raw string) (string, Location, bool) {
	const message = `msg="Step errored."`
	if messageStart := strings.LastIndex(raw, message); messageStart >= 0 {
		lineStart := strings.LastIndexByte(raw[:messageStart], '\n') + 1
		header := raw[lineStart:messageStart]
		if strings.HasPrefix(header, "time=") || strings.HasPrefix(header, "level=") {
			const field = ` err="`
			remainder := raw[messageStart+len(message):]
			fieldStart := strings.Index(remainder, field)
			if fieldStart < 0 || strings.ContainsAny(remainder[:fieldStart], "\r\n") {
				return "", Location{}, false
			}
			start := messageStart + len(message) + fieldStart + len(field)
			end := findUnescapedQuote(raw, start)
			if end == len(raw) {
				return "", Location{}, false
			}
			value, err := strconv.Unquote(raw[start-1 : end+1])
			return value, Location{Start: start, End: end}, err == nil
		}
	}

	// Gomega prints errors.errorString twice. Accept its complete quoted
	// mirror only if it agrees with the human rendering and is the sole
	// field of the known struct view. No general aggregate/Go-value parser.
	const heading = "Unexpected error:\n"
	headingStart := strings.Index(raw, heading)
	if headingStart < 0 {
		return "", Location{}, false
	}
	annotationStart := headingStart + len(heading)
	annotation, _, found := strings.Cut(raw[annotationStart:], "\n")
	if !found || !reGomegaTypeAnnotation.MatchString(annotation) {
		return "", Location{}, false
	}
	start := annotationStart + len(annotation) + 1
	const field = "\n        s: \""
	fieldStart := strings.LastIndex(raw, field)
	const structStart = "\n    {"
	if fieldStart < start+len(structStart) || !strings.HasSuffix(raw[:fieldStart], structStart) {
		return "", Location{}, false
	}
	valueStart := fieldStart + len(field)
	end := findUnescapedQuote(raw, valueStart)
	if end == len(raw) || strings.TrimSpace(raw[end+1:]) != ",\n    }\noccurred" {
		return "", Location{}, false
	}
	value, err := strconv.Unquote(raw[valueStart-1 : end+1])
	if err != nil {
		return "", Location{}, false
	}
	renderedEnd := fieldStart - len(structStart)
	if strings.TrimSpace(raw[start:renderedEnd]) != strings.TrimSpace(strings.ReplaceAll(value, "\n", "\n    ")) {
		return "", Location{}, false
	}
	return value, Location{Start: start, End: renderedEnd}, true
}

func singleShellBody(value string) (string, bool) {
	value = strings.TrimPrefix(value, "upgrade coordinator reported failure: ")
	const aggregate = "errors occurred during execution: ["
	grouped := strings.HasPrefix(value, aggregate)
	if grouped {
		if !strings.HasSuffix(value, "]") {
			return "", false
		}
		value = value[len(aggregate) : len(value)-1]
	}
	if stamp := reShellStampPrefix.FindStringIndex(value); stamp != nil {
		value = value[stamp[1]:]
	}
	body, ok := strings.CutPrefix(value, shellErrorPrefix)
	if !ok || isStructuredStepWrapperPick(body) || strings.Contains(body, "run cancelled:") {
		return "", false
	}
	body = strings.TrimSpace(body)
	if grouped && !reShellProcessStatus.MatchString(body) {
		return "", false
	}
	return body, body != ""
}

func hasMultipleShellDiagnostics(body string) bool {
	count := 0
	errorBanner := false
	for body != "" {
		line, rest, _ := strings.Cut(body, "\n")
		body = rest
		line = strings.TrimSpace(line)
		lowered := strings.ToLower(line)
		switch {
		case strings.HasPrefix(lowered, "error:"):
			count++
			errorBanner = true
		case strings.HasPrefix(lowered, "error code:"):
			if !errorBanner || !azureCodeContinuesBanner(line, body) {
				count++
			}
			errorBanner = false
		case strings.HasPrefix(line, "{") && strings.HasSuffix(line, "}") && reShellJSONErrorLevel.MatchString(line):
			count++
			errorBanner = false
		default:
			errorBanner = false
		}
		if count > 1 {
			return true
		}
	}
	return false
}

// Associate only an adjacent code line with a complete matching JSON response.
// Do not search past intervening output or malformed JSON for another response.
func azureCodeContinuesBanner(codeLine, response string) bool {
	code := strings.TrimSpace(codeLine[len("error code:"):])
	match := reErrorCode.FindStringSubmatch(codeLine)
	if len(match) < 2 || match[1] != code {
		return false
	}
	response = strings.TrimSpace(response)
	if !strings.HasPrefix(response, "{") {
		return false
	}
	var node azureJSONError
	if err := json.NewDecoder(strings.NewReader(response)).Decode(&node); err != nil {
		return false
	}
	if node.Code != "" {
		return node.Code == code
	}
	return structuredAzureRootCode(string(node.Error)) == code
}

// compactShellOutput keeps unknown output and ordered state/target transitions.
// Only existing progress grammars own observation fields; budgets and retry
// delays are configuration, not elapsed observations. Coalesce only adjacent
// equal progress records, never arbitrary repeated script output.
func compactShellOutput(body string) string {
	var compact strings.Builder
	previousProgress := ""
	for body != "" {
		line, rest, _ := strings.Cut(body, "\n")
		body = rest
		line = collapseWS(line)
		if line == "" {
			continue
		}
		progress := false
		if match := reWaitingToFinishProgressLine.FindStringSubmatchIndex(line); match != nil {
			line = line[:match[3]] + "<duration>" + line[match[4]:]
			progress = true
		} else if match := reRetryAttemptProgressLine.FindStringSubmatchIndex(line); match != nil {
			line = line[:match[3]] + "<n>" + line[match[4]:match[5]] + "<duration>" + line[match[6]:]
			progress = true
		}
		if progress && strings.EqualFold(line, previousProgress) {
			continue
		}
		previousProgress = ""
		if progress {
			previousProgress = line
		}
		if compact.Len() != 0 {
			compact.WriteByte('\n')
		}
		compact.WriteString(line)
	}
	return compact.String()
}
