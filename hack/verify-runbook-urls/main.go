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

// verify-runbook-urls checks that every alerting rule in a PrometheusRule
// manifest carries a runbook_url annotation that is a real URL following the
// ARO-HCP convention (https://aka.ms/*).
//
// Recording rules are ignored. Usage: verify-runbook-urls [PATH ...] (each PATH
// is a file or directory; defaults to "."). Exit code is 1 if any rule fails.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// ruleStartRe matches a rule list item, capturing indentation, kind, and name.
var ruleStartRe = regexp.MustCompile(`^(\s*)-\s+(alert|record):\s*(.*)$`)

// runbookRe matches a runbook_url annotation line, capturing its value.
var runbookRe = regexp.MustCompile(`^\s*runbook_url:\s*(.*)$`)

// conventionRe is the accepted runbook_url shape: an https://aka.ms/ short link.
var conventionRe = regexp.MustCompile(`^https://aka\.ms/.+`)

var placeholders = map[string]bool{
	"tbd": true, "todo": true, "fixme": true, "n/a": true, "none": true, "-": true,
}

func main() {
	roots := os.Args[1:]
	if len(roots) == 0 {
		roots = []string{"."}
	}

	failed := false
	for _, f := range candidateFiles(roots) {
		for _, fd := range checkFile(f) {
			level := "WARN"
			if fd.hard {
				level = "ERROR"
				failed = true
			}
			fmt.Fprintf(os.Stderr, "%s %s\n", level, fd.msg)
		}
	}
	if failed {
		fmt.Fprintln(os.Stderr, "\nEvery alerting rule needs a runbook_url (WARN links should match https://aka.ms/*)")
		os.Exit(1)
	}
}

// finding is one problem with an alerting rule's runbook_url. hard findings fail
// the check; soft findings (hard == false) are warnings that do not.
type finding struct {
	msg  string
	hard bool
}

// candidateFiles walks the roots for alert PrometheusRule manifests.
func candidateFiles(roots []string) []string {
	var files []string
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				switch d.Name() {
				case "vendor", ".git", "testdata":
					return filepath.SkipDir
				}
				return nil
			}
			base := filepath.Base(path)
			if (strings.HasSuffix(base, ".yaml") || strings.HasSuffix(base, ".yml")) &&
				!strings.HasSuffix(base, "_test.yaml") &&
				strings.Contains("/"+filepath.ToSlash(path), "/alerts/") {
				files = append(files, path)
			}
			return nil
		})
	}
	return files
}

// checkFile returns one finding per offending alerting rule in the file.
func checkFile(path string) []finding {
	data, err := os.ReadFile(path)
	if err != nil {
		return []finding{{msg: fmt.Sprintf("%s: %v", path, err), hard: true}}
	}
	if !strings.Contains(string(data), "kind: PrometheusRule") {
		return nil
	}
	lines := strings.Split(string(data), "\n")

	var findings []finding
	for i, line := range lines {
		m := ruleStartRe.FindStringSubmatch(line)
		if m == nil || m[2] != "alert" {
			continue
		}
		name := unquote(m[3])
		if name == "" {
			name = "<unnamed>"
		}

		// Scan the rule's body (deeper-indented lines) for runbook_url.
		url, found := "", false
		for _, l := range lines[i+1:] {
			if t := strings.TrimSpace(l); t == "" || strings.HasPrefix(t, "#") {
				continue
			}
			if leadingSpaces(l) <= len(m[1]) {
				break
			}
			if rm := runbookRe.FindStringSubmatch(l); rm != nil {
				url, found = unquote(rm[1]), true
			}
		}

		if reason, hard := validate(url, found); reason != "" {
			findings = append(findings, finding{
				msg:  fmt.Sprintf("%s:%d: [%s] %s", path, i+1, name, reason),
				hard: hard,
			})
		}
	}
	return findings
}

// validate reports a problem with a runbook_url. It returns an empty reason when
// the value is acceptable. hard is true for blocking problems (missing, empty,
// placeholder) and false for a soft warning: a real link that is not an
// https://aka.ms/* short link.
func validate(url string, found bool) (reason string, hard bool) {
	switch {
	case !found:
		return "missing runbook_url annotation", true
	case url == "":
		return "empty runbook_url", true
	case placeholders[strings.ToLower(strings.TrimRight(url, "/"))]:
		return fmt.Sprintf("placeholder runbook_url %q", url), true
	case !conventionRe.MatchString(url):
		return fmt.Sprintf("runbook_url %q does not match https://aka.ms/*", url), false
	}
	return "", false
}

func leadingSpaces(s string) int {
	return len(s) - len(strings.TrimLeft(s, " "))
}

// unquote trims whitespace and one surrounding layer of matching quotes.
func unquote(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		s = s[1 : len(s)-1]
	}
	return s
}
