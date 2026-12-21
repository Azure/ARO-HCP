// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package maintenance

import (
	"strings"
	"testing"
)

func TestRecompileCopilotRewrite(t *testing.T) {
	old := compilerFixtureCopilot("v1.4.7", compilerFixtureSetupOld)
	next := compilerFixtureCopilot("v1.4.8", compilerFixtureSetupNew)
	quote := func(s, version, sha string) string {
		s = strings.Replace(s, copilotSetupAction+"@"+sha, "'"+copilotSetupAction+"@"+sha+"'", 1)
		return strings.Replace(s, "version: "+version, `version: "`+version+`" # preserve this comment`, 1)
	}
	for _, tc := range []struct {
		name, input, want string
	}{
		{name: "preserves unrelated YAML", input: old, want: next},
		{name: "adds missing release comment", input: strings.Replace(old, " # v1.4.7", "", 1), want: next},
		{name: "replaces mismatched release comment", input: strings.Replace(old, "# v1.4.7", "# v1.4.6", 1), want: next},
		{name: "preserves quoting and nonversion comments", input: quote(old, "v1.4.7", compilerFixtureSetupOld), want: quote(next, "v1.4.8", compilerFixtureSetupNew)},
		{name: "version belongs to a different step", input: strings.Replace(old, "      with:\n        version: v1.4.7", "    - run: echo unrelated\n      with:\n        version: v1.4.7", 1)},
		{name: "two setup steps", input: old + "    - uses: " + copilotSetupAction + "@" + compilerFixtureSetupOld + "\n      with:\n        version: v1.4.7\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := rewriteCopilotSetup([]byte(tc.input), compilerPin{version: "v1.4.8", sha: compilerFixtureSetupNew})
			if tc.want == "" {
				if err == nil || got != nil {
					t.Fatalf("invalid setup produced a rewrite: %s, %v", got, err)
				}
				return
			}
			if err != nil || string(got) != tc.want {
				t.Fatalf("rewrite error: %v\ngot:\n%s\nwant:\n%s", err, got, tc.want)
			}
		})
	}
}
