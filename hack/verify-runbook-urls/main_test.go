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

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidate(t *testing.T) {
	tests := []struct {
		name       string
		url        string
		found      bool
		wantReason string // substring; "" means acceptable
		wantHard   bool   // only meaningful when wantReason != ""
	}{
		{name: "aka.ms dashed", url: "https://aka.ms/arohcp-runbook-backup", found: true},
		{name: "aka.ms bare", url: "https://aka.ms/arohcp-runbook", found: true},
		{name: "aka.ms tsg", url: "https://aka.ms/cluster-deletion-tsg", found: true},
		{name: "aka.ms slash form", url: "https://aka.ms/arohcp-runbook/foo", found: true},

		// Blocking problems: no usable link at all.
		{name: "missing", url: "", found: false, wantReason: "missing", wantHard: true},
		{name: "empty", url: "", found: true, wantReason: "empty", wantHard: true},
		{name: "placeholder TBD", url: "TBD", found: true, wantReason: "placeholder", wantHard: true},
		{name: "placeholder lowercase", url: "tbd", found: true, wantReason: "placeholder", wantHard: true},
		{name: "placeholder n/a", url: "N/A", found: true, wantReason: "placeholder", wantHard: true},

		// Warnings: a real link that is not an https://aka.ms/* short link.
		{name: "schemeless", url: "aka.ms/arohcp-runbook-foo", found: true, wantReason: "does not match https://aka.ms/*"},
		{name: "http not https", url: "http://aka.ms/arohcp-runbook-foo", found: true, wantReason: "does not match https://aka.ms/*"},
		{name: "upstream runbook", url: "https://runbooks.prometheus-operator.dev/runbooks/kubernetes/kubepodcrashlooping", found: true, wantReason: "does not match https://aka.ms/*"},
		{name: "github docs", url: "https://github.com/Azure/ARO-HCP/blob/main/docs/alerts/hcp.md", found: true, wantReason: "does not match https://aka.ms/*"},
		{name: "arbitrary host", url: "https://example.org/runbook", found: true, wantReason: "does not match https://aka.ms/*"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, hard := validate(tt.url, tt.found)
			if tt.wantReason == "" {
				if got != "" {
					t.Errorf("validate(%q, %v) = %q, want acceptable", tt.url, tt.found, got)
				}
				return
			}
			if !strings.Contains(got, tt.wantReason) {
				t.Errorf("validate(%q, %v) reason = %q, want substring %q", tt.url, tt.found, got, tt.wantReason)
			}
			if hard != tt.wantHard {
				t.Errorf("validate(%q, %v) hard = %v, want %v", tt.url, tt.found, hard, tt.wantHard)
			}
		})
	}
}

func TestCheckFile(t *testing.T) {
	const manifest = `apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
spec:
  groups:
  - name: example
    rules:
    - alert: GoodAlert
      expr: up == 0
      annotations:
        summary: fine
        runbook_url: https://aka.ms/arohcp-runbook-example
    - alert: TbdAlert
      expr: up == 0
      annotations:
        runbook_url: "TBD"
    - alert: MissingAlert
      expr: up == 0
    - alert: WarnAlert
      expr: up == 0
      annotations:
        runbook_url: https://example.org/runbook
    - record: some:recording:rule
      expr: vector(1)
`
	dir := t.TempDir()
	path := filepath.Join(dir, "example-prometheusRule.yaml")
	if err := os.WriteFile(path, []byte(manifest), 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}

	findings := checkFile(path)
	var lines []string
	hardCount := 0
	for _, f := range findings {
		lines = append(lines, f.msg)
		if f.hard {
			hardCount++
		}
	}
	joined := strings.Join(lines, "\n")

	if len(findings) != 3 {
		t.Fatalf("checkFile returned %d findings, want 3:\n%s", len(findings), joined)
	}
	if hardCount != 2 {
		t.Errorf("got %d hard findings, want 2 (TBD + missing):\n%s", hardCount, joined)
	}
	for _, want := range []string{"TbdAlert", "placeholder", "MissingAlert", "missing", "WarnAlert", "does not match"} {
		if !strings.Contains(joined, want) {
			t.Errorf("findings missing %q:\n%s", want, joined)
		}
	}
	for _, unwanted := range []string{"GoodAlert", "recording"} {
		if strings.Contains(joined, unwanted) {
			t.Errorf("findings unexpectedly flagged %q:\n%s", unwanted, joined)
		}
	}
}

func TestCheckFileSkipsNonPrometheusRule(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("kind: ConfigMap\ndata: {}\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if msgs := checkFile(path); msgs != nil {
		t.Errorf("expected nil for non-PrometheusRule file, got %v", msgs)
	}
}

func TestUnquote(t *testing.T) {
	cases := map[string]string{
		`  "TBD"  `:                       "TBD",
		`'https://aka.ms/arohcp-runbook'`: "https://aka.ms/arohcp-runbook",
		`https://aka.ms/arohcp-runbook-x`: "https://aka.ms/arohcp-runbook-x",
		`"mismatched'`:                    `"mismatched'`,
	}
	for in, want := range cases {
		if got := unquote(in); got != want {
			t.Errorf("unquote(%q) = %q, want %q", in, got, want)
		}
	}
}
