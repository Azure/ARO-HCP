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

// Package summary renders the human-readable and machine-readable artifacts of
// one image-updater run.
package summary

import (
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Azure/ARO-HCP/tooling/imgctl/internal/output"
)

// Update describes one component's resolved digest.
type Update struct {
	Name      string `json:"name"`
	OldDigest string `json:"old_digest"`
	NewDigest string `json:"new_digest"`
	Tag       string `json:"tag"`
	Date      string `json:"date"`
	Status    string `json:"status"`
}

// PullRequest describes the pull request the run published.
type PullRequest struct {
	Number  int    `json:"number"`
	URL     string `json:"url"`
	HeadSHA string `json:"head_sha"`
}

// Report is the complete evidence of one image-updater run.
type Report struct {
	Revision          string      `json:"revision"`
	Branch            string      `json:"branch"`
	Bundle            string      `json:"bundle,omitempty"`
	TemplatizeSource  string      `json:"templatize_source"`
	GeneratedAt       string      `json:"generated_at"`
	JobURL            string      `json:"job_url,omitempty"`
	Updates           []Update    `json:"updates"`
	PullRequest       PullRequest `json:"pull_request"`
	UpdatedComponents int         `json:"updated_components"`
}

const htmlTemplate = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>Image updater summary</title>
<style>
:root{color-scheme:light dark}
body{box-sizing:border-box;margin:0;max-width:72rem;font-family:system-ui,sans-serif;font-size:13px;line-height:1.4;color:#1f2328;background:#fff}
.card{display:flex;flex-direction:column;gap:10px;padding:12px 16px}
.meta{display:flex;flex-wrap:wrap;gap:4px 18px;margin:0;color:#59636e;font-size:12px}
.meta code{font-size:12px}
table{border-collapse:collapse;width:100%;margin:0}
th{padding:5px 10px;text-align:left;font-size:11px;font-weight:600;text-transform:uppercase;letter-spacing:0.04em;color:#59636e;border-bottom:1px solid #d0d7de}
td{padding:4px 10px;text-align:left;border-bottom:1px solid #e6eaef;white-space:nowrap}
tbody tr:last-child td{border-bottom:0}
td.name{font-weight:600;white-space:normal}
code{font-family:ui-monospace,monospace;font-size:12px}
.badge{display:inline-block;padding:1px 8px;border-radius:999px;font-size:11px;font-weight:600}
.badge.ok{background:#dafbe1;color:#1a7f37}
.badge.muted{background:#eaeef2;color:#57606a}
a{color:#0969da;text-decoration:none}
a:hover{text-decoration:underline}
@media (prefers-color-scheme: dark){
body{color:#e6edf3;background:#0d1117}
.meta{color:#9198a1}
th{color:#9198a1;border-color:#30363d}
td{border-color:#21262d}
.badge.ok{background:#12261e;color:#3fb950}
.badge.muted{background:#21262d;color:#9198a1}
a{color:#4493f8}
}
</style>
</head>
<body>
<div class="card">
<div class="meta">
<span>{{.Branch}} at <code>{{short .Revision}}</code></span>
<span>{{.TemplatizeSource}}</span>
{{- if .Bundle}}
<span>bundle <strong>{{.Bundle}}</strong></span>
{{- end}}
<span><strong>{{.UpdatedComponents}}</strong> components changed</span>
<span>generated {{.GeneratedAt}}</span>
{{- if .PullRequest.URL}}
<span>pull request <a href="{{.PullRequest.URL}}">#{{.PullRequest.Number}}</a> at <code>{{short .PullRequest.HeadSHA}}</code></span>
{{- end}}
{{- if .JobURL}}
<span><a href="{{.JobURL}}">job log</a></span>
{{- end}}
</div>
<table>
<thead>
<tr><th>Component</th><th>Old digest</th><th>New digest</th><th class="tag">Tag</th><th class="date">Date</th><th>Status</th></tr>
</thead>
<tbody>
{{- range .Updates}}
<tr><td class="name">{{.Name}}</td><td class="digest"><code>{{short .OldDigest}}</code></td><td class="digest"><code>{{short .NewDigest}}</code></td><td class="tag">{{.Tag}}</td><td class="date">{{.Date}}</td><td>{{if eq .Status "updated"}}<span class="badge ok">updated</span>{{else}}<span class="badge muted">{{.Status}}</span>{{end}}</td></tr>
{{- end}}
</tbody>
</table>
</div>
</body>
</html>
`

// RenderHTML writes the self-contained summary page.
func RenderHTML(out io.Writer, report Report) error {
	funcs := template.FuncMap{
		"short": func(digest string) string {
			const keep = 19
			if len(digest) <= keep {
				return digest
			}
			return digest[:keep] + "…"
		},
	}
	tmpl, err := template.New("summary").Funcs(funcs).Parse(htmlTemplate)
	if err != nil {
		return fmt.Errorf("parse the summary template: %w", err)
	}
	if err := tmpl.Execute(out, report); err != nil {
		return fmt.Errorf("render the summary page: %w", err)
	}
	return nil
}

// EncodeJSON writes the machine-readable summary.
func EncodeJSON(out io.Writer, report Report) error {
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(report); err != nil {
		return fmt.Errorf("encode the summary: %w", err)
	}
	return nil
}

// RenderMarkdown writes the pull request body table for the changed components.
// Unchanged rows stay in the HTML and JSON artifacts, not in the body.
func RenderMarkdown(out io.Writer, report Report) error {
	if _, err := fmt.Fprintf(out, "| Image | Old SHA | New SHA | Version |\n|-------|---------|---------|---------|\n"); err != nil {
		return fmt.Errorf("write the markdown header: %w", err)
	}
	for _, update := range report.Updates {
		if update.Status == "unchanged" {
			continue
		}
		if _, err := fmt.Fprintf(out, "| %s | `%s` | `%s` | %s |\n", markdownCell(update.Name), update.OldDigest, update.NewDigest, markdownCell(update.Tag)); err != nil {
			return fmt.Errorf("write the markdown row for %q: %w", update.Name, err)
		}
	}
	return nil
}

// markdownCell escapes a table cell value.
func markdownCell(value string) string {
	return strings.ReplaceAll(value, "|", "\\|")
}

// WriteArtifact replaces path atomically, so a failed write leaves the previous
// artifact intact.
func WriteArtifact(path string, content []byte) error {
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return fmt.Errorf("create the artifact directory: %w", err)
	}
	temporary, err := os.CreateTemp(directory, "."+filepath.Base(path)+".*")
	if err != nil {
		return fmt.Errorf("create the temporary artifact: %w", err)
	}
	defer os.Remove(temporary.Name())
	if _, err := temporary.Write(content); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("write the temporary artifact: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close the temporary artifact: %w", err)
	}
	if err := os.Chmod(temporary.Name(), 0o644); err != nil {
		return fmt.Errorf("set artifact permissions: %w", err)
	}
	if err := os.Rename(temporary.Name(), path); err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	return nil
}

// ReadUpdates parses the update results file into summary updates.
func ReadUpdates(path string) ([]Update, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read the update results %s: %w", path, err)
	}
	var results []output.UpdateResult
	if err := json.Unmarshal(data, &results); err != nil {
		return nil, fmt.Errorf("parse the update results %s: %w", path, err)
	}
	updates := make([]Update, 0, len(results))
	for _, result := range results {
		updates = append(updates, Update{
			Name:      result.Name,
			OldDigest: result.OldDigest,
			NewDigest: result.NewDigest,
			Tag:       result.Tag,
			Date:      result.Date,
			Status:    result.Status,
		})
	}
	return updates, nil
}

// ChangedComponents counts the reported components that changed.
func ChangedComponents(updates []Update) int {
	changed := 0
	for _, update := range updates {
		if update.Status != "unchanged" {
			changed++
		}
	}
	return changed
}

// PullRequestFromURL derives the pull request identity from its URL.
func PullRequestFromURL(url string) PullRequest {
	if url == "" {
		return PullRequest{}
	}
	number := 0
	trimmed := strings.TrimSuffix(url, "/")
	if index := strings.LastIndex(trimmed, "/"); index >= 0 {
		if parsed, err := strconv.Atoi(trimmed[index+1:]); err == nil {
			number = parsed
		}
	}
	return PullRequest{Number: number, URL: url}
}
