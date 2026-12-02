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
)

// This file holds the body of the comment the preview leaves on the pull
// request, and the lines it writes to the job log.

// commentMarker opens the preview comment. The preview finds its own comment by
// this marker, so that a comment from an earlier run is updated instead of a
// second one being added.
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

// buildCommentBody renders the comment that reports a preview. The marker opens
// the body, because comments are matched on it.
func buildCommentBody(folderURL string, links []dashboardLink, headSHA string) string {
	var builder strings.Builder

	builder.WriteString(commentMarker)
	builder.WriteString("\n## Grafana Dashboard Preview\n\n")
	builder.WriteString("The following Grafana dashboards have been deployed for preview:\n\n")
	for _, link := range links {
		builder.WriteString(buildMarkdownLink(link))
		builder.WriteString("\n")
	}
	fmt.Fprintf(&builder, "\n:file_folder: [View all in PR folder](%s)\n", folderURL)
	fmt.Fprintf(&builder, "\n*Preview updated for commit %s*", getShortSHA(headSHA))

	return builder.String()
}

// buildMarkdownLink renders one dashboard as a markdown list item.
func buildMarkdownLink(link dashboardLink) string {
	return fmt.Sprintf("- [%s](%s)", escapeMarkdownLinkText(link.Title), link.URL)
}

// escapeMarkdownLinkText prepares a dashboard title to stand as the text of a
// markdown link. It puts the title on one line and escapes the brackets that
// would otherwise end the link text early.
//
// A title holds what the dashboard file holds, and a pull request author writes
// that file. The comment carries the name of the bot, so a title must stay text
// and must not become markup. Three things would make it markup:
//   - Markdown ends a line at a carriage return, at a newline, and at the two
//     together. A title that kept a line ending would end the link, and the text
//     after it would start a block of its own.
//   - A bracket would end the link text early.
//   - GitHub keeps a subset of HTML in a comment, which holds the anchor and the
//     image. An angle bracket would let a title add a link of its own, or an
//     image from a server of its own. It would also open a markdown autolink.
func escapeMarkdownLinkText(title string) string {
	replacer := strings.NewReplacer(
		"\r\n", " ",
		"\r", " ",
		"\n", " ",
		"\\", "\\\\",
		"[", "\\[",
		"]", "\\]",
		"<", "\\<",
		">", "\\>",
	)
	return replacer.Replace(title)
}

// getShortSHA abbreviates a commit the way git does.
func getShortSHA(sha string) string {
	if len(sha) <= shortSHALength {
		return sha
	}
	return sha[:shortSHALength]
}
