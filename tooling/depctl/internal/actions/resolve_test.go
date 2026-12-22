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

package actions

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestActionsUpgradeReleaseDelay verifies eligibility for the exact upstream release.
func TestActionsUpgradeReleaseDelay(t *testing.T) {
	const family = "actions/checkout"
	const endpoint = "repos/" + family + "/releases?per_page=100&page=1"
	const stable = `{"tag_name":"v1.1.0","draft":false,"prerelease":false,`
	now := time.Date(2026, time.December, 22, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name, releases, status, reason string
	}{
		{name: "older than seven days", releases: `[` + stable + `"published_at":"2026-12-14T12:00:00Z"}]`, status: "outdated"},
		{name: "exactly seven days", releases: `[` + stable + `"published_at":"2026-12-15T12:00:00Z"}]`, status: "outdated"},
		{name: "one nanosecond too early", releases: `[` + stable + `"published_at":"2026-12-15T12:00:00.000000001Z"}]`, status: "current", reason: "2026-12-22T12:00:00.000000001Z"},
		{name: "missing publication date", releases: `[` + stable + `"created_at":"2020-01-01T00:00:00Z"}]`, status: "unverifiable", reason: "no usable stable publication timestamp for v1.1.0"},
		{name: "invalid publication date", releases: `[` + stable + `"published_at":"invalid"}]`, status: "unverifiable", reason: "no usable stable publication timestamp for v1.1.0"},
		{name: "draft", releases: `[{"tag_name":"v1.1.0","draft":true,"prerelease":false,"published_at":"2020-01-01T00:00:00Z"}]`, status: "unverifiable", reason: "no usable stable publication timestamp for v1.1.0"},
		{name: "prerelease with stable tag", releases: `[{"tag_name":"v1.1.0","draft":false,"prerelease":true,"published_at":"2020-01-01T00:00:00Z"}]`, status: "unverifiable", reason: "no usable stable publication timestamp for v1.1.0"},
		{name: "only a different tag was published", releases: `[{"tag_name":"v1.0.0","draft":false,"prerelease":false,"published_at":"2020-01-01T00:00:00Z"}]`, status: "unverifiable", reason: "no published upstream release for v1.1.0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := &actionsUpgradeFixture{tags: map[string]string{
				"repos/" + family + "/tags?per_page=100&page=1": `[{"name":"v1.0.0","commit":{"sha":"` + actionsOldCheckout + `"}},{"name":"v1.1.0","commit":{"sha":"` + actionsNewCheckout + `"}}]`,
				endpoint: test.releases,
			}}
			pins := []actionPin{{Manifest: ".github/workflows/ci.yml", Package: family, Family: family, Pin: actionsOldCheckout}}
			record, _, err := actionsResolveFamily(t.Context(), f.readTags, family, pins, now, 7)
			if err != nil {
				t.Fatal(err)
			}
			if record.Status != test.status || record.Current != "v1.0.0" || record.Latest != "v1.1.0" || !strings.Contains(record.Reason, test.reason) {
				t.Fatalf("want status %q and reason containing %q; got %+v", test.status, test.reason, record)
			}
		})
	}
}

func TestActionsUpgradeReportsOutdatedFamilies(t *testing.T) {
	f := newActionsUpgradeFixture(t)
	records, err := Upgrade(context.Background(), f.readTags, f.options(true))
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].Family != "actions/checkout" || records[0].Status != "outdated" {
		t.Fatalf("unexpected records: %+v", records)
	}
	if records[0].Current != "v1.0.0" || records[0].Latest != "v1.1.0" || records[0].CurrentSHA != actionsOldCheckout {
		t.Fatalf("unexpected release identity: %+v", records[0])
	}
	if got := f.read(f.root, ".github/workflows/ci.yml"); !strings.Contains(got, actionsOldCheckout) {
		t.Fatalf("dry run changed the checkout: %s", got)
	}
}

func TestActionsUpgradeReportsBranchReferences(t *testing.T) {
	cases := []struct{ name, ref string }{
		{name: "moving branch", ref: "main"},
		{name: "slash branch", ref: "releases/v4"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newActionsUpgradeFixture(t)
			f.write(".github/workflows/legacy.yml", "name: legacy\non: push\njobs:\n  run:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@"+c.ref+"\n")
			f.git(f.root, "add", "-A")
			f.git(f.root, "commit", "-m", "legacy")
			f.base = strings.TrimSpace(f.git(f.root, "rev-parse", "HEAD"))
			records, err := Upgrade(context.Background(), f.readTags, f.options(true))
			if err != nil {
				t.Fatal(err)
			}
			if len(records) != 1 || records[0].Status != "unverifiable" {
				t.Fatalf("branch reference not reported: %+v", records)
			}
			if !strings.Contains(records[0].Reason, "official stable release") {
				t.Fatalf("unexpected reason: %s", records[0].Reason)
			}
		})
	}
}

func TestActionsUpgradeHonorsExclusion(t *testing.T) {
	f := newActionsUpgradeFixture(t)
	options := f.options(true)
	options.Exclude = []string{"actions/checkout"}
	records, err := Upgrade(context.Background(), f.readTags, options)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 0 {
		t.Fatalf("excluded family was upgraded: %+v", records)
	}
}

func TestActionsUpgradeIgnoresExamplesAndLiteralBlocks(t *testing.T) {
	f := newActionsUpgradeFixture(t)
	literal := "name: literal\non: push\njobs:\n  run:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@" + actionsOldCheckout + "  # v1.0.0\n        with:\n          script: | # write an example\n            uses: actions/setup-go@" + actionsOldSetupGo + "  # v2.0.0\n      - run: |2\n          uses: actions/upload-artifact@" + actionsOldSetupGo + "  # v2.0.0\n"
	f.write(".github/workflows/literal.yml", literal)
	f.git(f.root, "add", "-A")
	f.git(f.root, "commit", "-m", "examples")
	f.base = strings.TrimSpace(f.git(f.root, "rev-parse", "HEAD"))
	records, err := Upgrade(context.Background(), f.readTags, f.options(true))
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].Family != "actions/checkout" {
		t.Fatalf("literal block text counted as a pin: %+v", records)
	}
	if records[0].Status != "outdated" {
		t.Fatalf("unexpected record: %+v", records[0])
	}
	prepared, err := Upgrade(context.Background(), f.readTags, f.options(false))
	if err != nil {
		t.Fatal(err)
	}
	candidate := f.read(prepared[0].Candidate, ".github/workflows/literal.yml")
	for _, example := range []string{"uses: actions/setup-go@" + actionsOldSetupGo, "uses: actions/upload-artifact@" + actionsOldSetupGo} {
		if !strings.Contains(candidate, example) {
			t.Fatalf("literal block text rewritten: %s", candidate)
		}
	}
}

func TestActionsUpgradeReportsAmbiguousTags(t *testing.T) {
	f := newActionsUpgradeFixture(t)
	f.tags["repos/actions/checkout/tags?per_page=100&page=1"] = `[{"name":"v1.0.0","commit":{"sha":"` + actionsOldCheckout + `"}},{"name":"1.0.0","commit":{"sha":"` + actionsNewCheckout + `"}},{"name":"v1.1.0","commit":{"sha":"` + actionsNewCheckout + `"}}]`
	records, err := Upgrade(context.Background(), f.readTags, f.options(true))
	if err != nil {
		t.Fatal(err)
	}
	if records[0].Status != "unverifiable" || !strings.Contains(records[0].Reason, "ambiguous") {
		t.Fatalf("ambiguous tags accepted: %+v", records[0])
	}
}

func TestActionsUpgradeRejectsDuplicateTagEntries(t *testing.T) {
	f := newActionsUpgradeFixture(t)
	f.tags["repos/actions/checkout/tags?per_page=100&page=1"] = `[{"name":"v1.0.0","commit":{"sha":"` + actionsOldCheckout + `"}},{"name":"v1.0.0","commit":{"sha":"` + actionsOldCheckout + `"}},{"name":"v1.1.0","commit":{"sha":"` + actionsNewCheckout + `"}}]`
	records, err := Upgrade(context.Background(), f.readTags, f.options(true))
	if err != nil {
		t.Fatal(err)
	}
	if records[0].Status != "unverifiable" || !strings.Contains(records[0].Reason, "duplicate") {
		t.Fatalf("duplicate tag entries accepted: %+v", records[0])
	}
}

func TestActionsUpgradeReportsUnverifiablePin(t *testing.T) {
	f := newActionsUpgradeFixture(t)
	f.tags["repos/actions/checkout/tags?per_page=100&page=1"] = `[{"name":"v9.0.0","commit":{"sha":"9999999999999999999999999999999999999999"}}]`
	records, err := Upgrade(context.Background(), f.readTags, f.options(true))
	if err != nil {
		t.Fatal(err)
	}
	if records[0].Status != "unverifiable" || records[0].Reason == "" {
		t.Fatalf("unexpected record: %+v", records[0])
	}
}
