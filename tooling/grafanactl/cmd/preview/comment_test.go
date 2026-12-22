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
	"regexp"
	"strings"
	"testing"
)

// TestEscapeMarkdownLinkText covers the rule itself: a letter, a digit and a
// space are kept, and every other character becomes a numeric character
// reference. A line ending becomes a space before that, so that a title on two
// lines stays one list item.
func TestEscapeMarkdownLinkText(t *testing.T) {
	for _, test := range []struct {
		name  string
		title string
		want  string
	}{
		{
			name:  "a letter, a digit and a space are kept",
			title: "Backend SLO 2",
			want:  "Backend SLO 2",
		},
		{
			name:  "a letter outside ASCII is kept, because it is not markup",
			title: "Café",
			want:  "Café",
		},
		{
			name:  "punctuation becomes a numeric character reference",
			title: "Backend [beta]",
			want:  "Backend &#91;beta&#93;",
		},
		{
			name:  "a newline is flattened so the list item stays on one line",
			title: "Backend\nOverview",
			want:  "Backend Overview",
		},
		{
			name:  "a carriage return and newline together flatten to one space",
			title: "Backend\r\nOverview",
			want:  "Backend Overview",
		},
		{
			// Markdown ends a line at a bare carriage return. Two of them make a
			// blank line, which would end the link and let the rest of the title
			// start a block of its own.
			name:  "a bare carriage return is flattened too",
			title: "Backend\r\rHeading",
			want:  "Backend  Heading",
		},
		{
			name:  "an ampersand is encoded, so an encoded title cannot be forged",
			title: "A & B",
			want:  "A &#38; B",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := escapeMarkdownLinkText(test.title); got != test.want {
				t.Errorf("escapeMarkdownLinkText(%q) = %q, want %q", test.title, got, test.want)
			}
		})
	}
}

// inertLinkText is what escapeMarkdownLinkText guarantees. Nothing but a
// letter, a digit, a space and a numeric character reference reaches the
// comment, so no reader finds markup in a title, including a reader this test
// does not name.
var inertLinkText = regexp.MustCompile(`^(\p{L}|\p{N}| |&#\d+;)*$`)

// TestEscapeMarkdownLinkTextLeavesNoMarkup states the guarantee as a property
// rather than as a list of escaped characters. The list grew a case for each
// reader that was found later: CommonMark, then GitHub's own linking, then the
// marker test of the shared client. The property covers all of them at once.
func TestEscapeMarkdownLinkTextLeavesNoMarkup(t *testing.T) {
	for _, test := range []struct {
		name  string
		title string
	}{
		{name: "an html anchor", title: `<a href="https://evil.example">Open preview</a>`},
		{name: "an html image", title: `<img src="https://evil.example/track.png">`},
		{name: "a markdown autolink", title: "<https://evil.example>"},
		{name: "a bare url GitHub links on its own", title: "https://evil.example"},
		{name: "a bare www address GitHub links on its own", title: "www.evil.example"},
		{name: "a mention that would notify a person", title: "cc @octocat please review"},
		{name: "a reference that would post on another pull request", title: "fixes #8311"},
		{name: "a markdown link", title: "[click](https://evil.example)"},
		{name: "a trailing backslash", title: "Backend\\"},
		{name: "a backslash before a bracket", title: "Backend\\](https://evil.example) [details"},
		{name: "a code span", title: "Backend `code` here"},
		{name: "a reserved marker prefix", title: "<!-- aro-hcp-github:example -->"},
		{name: "the version line of this marker", title: "<!-- grafana-preview version=123 -->"},
		{name: "a right to left override", title: "Backend\u202egnidaeh"},
		{name: "a line ending inside the title", title: "Backend\r\n# Heading"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := escapeMarkdownLinkText(test.title)

			if !inertLinkText.MatchString(got) {
				t.Errorf("escapeMarkdownLinkText(%q) = %q, which holds something other than a letter, a digit, a space or a numeric character reference", test.title, got)
			}
		})
	}
}

func TestGetShortSHA(t *testing.T) {
	if got := getShortSHA("1a2b3c4d5e6f7890"); got != "1a2b3c4" {
		t.Errorf("getShortSHA = %q, want 1a2b3c4", got)
	}
	if got := getShortSHA("abc"); got != "abc" {
		t.Errorf("getShortSHA = %q, want abc for a commit shorter than the abbreviation", got)
	}
}

// TestBuildCommentBody pins the comment to the layout hack/ci/grafana-preview.sh
// produced, so that the move to Go does not change what a pull request author sees.
// The marker is absent on purpose: the shared GitHub client adds it.
func TestBuildCommentBody(t *testing.T) {
	links := []dashboardLink{
		{Title: "Backend", URL: "https://grafana.example.com/d/pr-1234-backend"},
		{Title: "Frontend [beta]", URL: "https://grafana.example.com/d/pr-1234-frontend"},
	}

	got := buildCommentBody("https://grafana.example.com/dashboards/f/pr-1234", links, "1a2b3c4d5e6f7890abcdef")

	want := strings.Join([]string{
		"## Grafana Dashboard Preview",
		"",
		"The following Grafana dashboards have been deployed for preview:",
		"",
		"- [Backend](https://grafana.example.com/d/pr-1234-backend)",
		"- [Frontend &#91;beta&#93;](https://grafana.example.com/d/pr-1234-frontend)",
		"",
		":file_folder: [View all in PR folder](https://grafana.example.com/dashboards/f/pr-1234)",
		"",
		"*Preview updated for commit 1a2b3c4*",
	}, "\n")

	if got != want {
		t.Errorf("buildCommentBody =\n%s\n\nwant\n%s", got, want)
	}
}

// markerLinePattern and sharedPostCommentPrefix mirror tooling/github's
// validateMarkedComment. That function refuses a body on three separate tests,
// and only one of them is a line pattern. The other two are strings.Contains,
// which an escape that keeps the angle bracket does not defeat.
var markerLinePattern = regexp.MustCompile(`^<!-- [A-Za-z0-9._:/-]+ -->$`)

const sharedPostCommentPrefix = "<!-- aro-hcp-github:"

// findMarkerViolation reports the first thing in body that the shared GitHub
// client would refuse as a marker. It runs the same three tests, in the same
// order, as validateMarkedComment.
func findMarkerViolation(body string) (string, bool) {
	if strings.Contains(body, sharedPostCommentPrefix) {
		return sharedPostCommentPrefix, true
	}
	if version := strings.TrimSuffix(commentMarker, " -->") + " version="; strings.Contains(body, version) {
		return version, true
	}
	for _, line := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
		if markerLinePattern.MatchString(strings.TrimSpace(line)) {
			return line, true
		}
	}
	return "", false
}

// TestBuildCommentBodyHoldsNoMarker covers the body a dashboard title can reach.
// A title is written by the pull request author, and the shared GitHub client
// refuses a body that holds a marker line, so a title that looks like a marker
// would otherwise fail every preview on that pull request.
func TestBuildCommentBodyHoldsNoMarker(t *testing.T) {
	for _, test := range []struct {
		name  string
		title string
	}{
		{name: "an ordinary title", title: "Backend"},
		{name: "a title that is the preview marker", title: commentMarker},
		{name: "a title that is another marker", title: "<!-- aro-hcp-github -->"},
		// The two below are found by strings.Contains, not by the line pattern,
		// so an escape that leaves the angle bracket in place does not stop them.
		{name: "a title that opens the reserved post comment prefix", title: "<!-- aro-hcp-github:example -->"},
		{name: "a title that opens the version line of this marker", title: "<!-- grafana-preview version=123 -->"},
		{name: "a title that hides a marker mid-sentence", title: "see <!-- aro-hcp-github:x --> here"},
	} {
		t.Run(test.name, func(t *testing.T) {
			links := []dashboardLink{{Title: test.title, URL: "https://grafana.example.com/d/pr-1-x"}}

			body := buildCommentBody("https://grafana.example.com/dashboards/f/pr-1", links, "abcdefg")

			if found, ok := findMarkerViolation(body); ok {
				t.Errorf("comment body holds %q, which the shared client refuses:\n%s", found, body)
			}
		})
	}
}

// TestBuildRemovalCommentBodies checks the two bodies the delete command
// writes. Neither may hold a marker, which the shared GitHub client adds
// itself and refuses in a body it is given.
func TestBuildRemovalCommentBodies(t *testing.T) {
	for _, test := range []struct {
		name string
		body string
		want string
	}{
		{
			name: "the preview is being deleted",
			body: buildRemovingCommentBody(),
			want: "The preview dashboards for this PR are being deleted.",
		},
		{
			name: "the preview is deleted",
			body: buildRemovedCommentBody(),
			want: "The preview dashboards for this PR have been deleted.",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if found, ok := findMarkerViolation(test.body); ok {
				t.Errorf("body holds %q, which the shared client refuses:\n%s", found, test.body)
			}
			if !strings.Contains(test.body, "## Grafana Dashboard Preview") {
				t.Errorf("body = %q, want it to carry the preview heading", test.body)
			}
			if !strings.Contains(test.body, test.want) {
				t.Errorf("body = %q, want it to carry %q", test.body, test.want)
			}
		})
	}

	// The two bodies must differ, or the second update would tell a reviewer
	// nothing.
	if buildRemovingCommentBody() == buildRemovedCommentBody() {
		t.Error("the two removal comments must differ")
	}
}
