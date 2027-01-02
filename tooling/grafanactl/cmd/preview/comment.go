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

package preview

import (
	"fmt"
	"io"
	"strings"
	"unicode"
)

// This file holds the body of the comment the preview leaves on the pull
// request, and the lines it writes to the job log.

// commentMarker names the preview comment. The preview finds its own comment by
// this marker, so that a comment from an earlier run is updated instead of a
// second one being added. The shared GitHub client adds the marker to the body
// it writes, so the body this package builds must not hold it.
const commentMarker = "<!-- grafana-preview -->"

// shortSHALength is how much of a commit is shown in the preview comment.
const shortSHALength = 7

// summaryRule separates the preview links in the job log.
const summaryRule = "============================================"

// dashboardLink is one uploaded dashboard, as the comment and the job log name it.
type dashboardLink struct {
	Title string
	URL   string
}

// printNoChange reports that the pull request changes no dashboard.
func printNoChange(out io.Writer) {
	fmt.Fprintln(out, "No Grafana dashboard changes detected, skipping preview.")
}

// printChangedDashboards reports which dashboards the preview means to upload.
// It runs before the first Azure call, so that a job which cannot reach Grafana
// still shows them.
func printChangedDashboards(out io.Writer, changed []string) {
	fmt.Fprintln(out, "Changed dashboards:")
	for _, file := range changed {
		fmt.Fprintln(out, file)
	}
	fmt.Fprintln(out)
}

// printUploading reports one dashboard as it goes up.
func printUploading(out io.Writer, title, file string) {
	fmt.Fprintf(out, "Uploading: %s (%s)\n", title, file)
}

// printSummary reports the preview links, so that they reach the job log even
// when the pull request comment cannot be written.
func printSummary(out io.Writer, folderURL string, links []dashboardLink) {
	fmt.Fprintln(out)
	fmt.Fprintln(out, summaryRule)
	fmt.Fprintln(out, "Grafana Dashboard Preview Links")
	fmt.Fprintln(out, summaryRule)
	fmt.Fprintf(out, "Folder: %s\n", folderURL)
	for _, link := range links {
		fmt.Fprintln(out, buildMarkdownLink(link))
	}
	fmt.Fprintln(out, summaryRule)
}

// printNoGitHubToken reports that the preview links reached the job log only.
func printNoGitHubToken(out io.Writer) {
	fmt.Fprintf(out, "%s not set, skipping PR comment.\n", githubTokenVariable)
}

// buildCommentBody renders the comment that reports a preview.
func buildCommentBody(folderURL string, links []dashboardLink, headSHA string) string {
	var builder strings.Builder

	builder.WriteString("## Grafana Dashboard Preview\n\n")
	builder.WriteString("The following Grafana dashboards have been deployed for preview:\n\n")
	for _, link := range links {
		builder.WriteString(buildMarkdownLink(link))
		builder.WriteString("\n")
	}
	fmt.Fprintf(&builder, "\n:file_folder: [View all in PR folder](%s)\n", folderURL)
	fmt.Fprintf(&builder, "\n*Preview updated for commit %s*", getShortSHA(headSHA))

	return builder.String()
}

// buildRemovingCommentBody returns a body for the preview comment that the preview
// dashboards are being deleted.
func buildRemovingCommentBody() string {
	return `## Grafana Dashboard Preview

The preview dashboards for this PR are being deleted.`
}

// buildRemovedCommentBody returns a body for the preview comment that the preview
// dashboards have been deleted.
func buildRemovedCommentBody() string {
	return `## Grafana Dashboard Preview

The preview dashboards for this PR have been deleted.`
}

// buildMarkdownLink renders one dashboard as a markdown list item.
func buildMarkdownLink(link dashboardLink) string {
	return fmt.Sprintf("- [%s](%s)", escapeMarkdownLinkText(link.Title), link.URL)
}

// lineEndings flattens each line ending to one space, so that a
// title written on multiple lines stays one list item.
var lineEndings = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")

// escapeMarkdownLinkText renders a dashboard title as safe text to be displayed as
// markdown within the html of a web page.
// The loop walks the dashboard title one rune at a time. If the rune is a letter, digit, or space,
// it's written unchanged. All other runes are formatted to an html character reference,
// e.g. `#` (int32 value 35) becomes `&#35;`. This prevents executing the native behavior of markdown/html
// for the `#` symbol while still rendering the `#` symbol in the webpage.
func escapeMarkdownLinkText(title string) string {
	var builder strings.Builder
	for _, char := range lineEndings.Replace(title) {
		if char == ' ' || unicode.IsLetter(char) || unicode.IsDigit(char) {
			builder.WriteRune(char)
			continue
		}
		fmt.Fprintf(&builder, "&#%d;", char) // convert char to an html character reference
	}
	return builder.String()
}

// getShortSHA abbreviates a commit the way git does.
func getShortSHA(sha string) string {
	if len(sha) <= shortSHALength {
		return sha
	}
	return sha[:shortSHALength]
}
