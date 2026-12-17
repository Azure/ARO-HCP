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

package dependabot

import (
	"context"
	"strings"
	"testing"
)

func TestNativeActionsUpgradeReportsOutdatedFamilies(t *testing.T) {
	f := newActionsUpgradeFixture(t)
	records, err := NativeActionsUpgrade(context.Background(), f.readTags, f.options(true))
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

func TestNativeActionsUpgradeReportsBranchReferences(t *testing.T) {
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
			records, err := NativeActionsUpgrade(context.Background(), f.readTags, f.options(true))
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

func TestNativeActionsUpgradeHonorsExclusion(t *testing.T) {
	f := newActionsUpgradeFixture(t)
	options := f.options(true)
	options.Exclude = []string{"actions/checkout"}
	records, err := NativeActionsUpgrade(context.Background(), f.readTags, options)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 0 {
		t.Fatalf("excluded family was upgraded: %+v", records)
	}
}

func TestNativeActionsUpgradeIgnoresExamplesAndLiteralBlocks(t *testing.T) {
	f := newActionsUpgradeFixture(t)
	literal := "name: literal\non: push\njobs:\n  run:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@" + actionsOldCheckout + "  # v1.0.0\n        with:\n          script: | # write an example\n            uses: actions/setup-go@" + actionsOldSetupGo + "  # v2.0.0\n      - run: |2\n          uses: actions/upload-artifact@" + actionsOldSetupGo + "  # v2.0.0\n"
	f.write(".github/workflows/literal.yml", literal)
	f.git(f.root, "add", "-A")
	f.git(f.root, "commit", "-m", "examples")
	f.base = strings.TrimSpace(f.git(f.root, "rev-parse", "HEAD"))
	records, err := NativeActionsUpgrade(context.Background(), f.readTags, f.options(true))
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].Family != "actions/checkout" {
		t.Fatalf("literal block text counted as a pin: %+v", records)
	}
	if records[0].Status != "outdated" {
		t.Fatalf("unexpected record: %+v", records[0])
	}
	prepared, err := NativeActionsUpgrade(context.Background(), f.readTags, f.options(false))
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

func TestNativeActionsUpgradeReportsAmbiguousTags(t *testing.T) {
	f := newActionsUpgradeFixture(t)
	f.tags["repos/actions/checkout/tags?per_page=100&page=1"] = `[{"name":"v1.0.0","commit":{"sha":"` + actionsOldCheckout + `"}},{"name":"1.0.0","commit":{"sha":"` + actionsNewCheckout + `"}},{"name":"v1.1.0","commit":{"sha":"` + actionsNewCheckout + `"}}]`
	records, err := NativeActionsUpgrade(context.Background(), f.readTags, f.options(true))
	if err != nil {
		t.Fatal(err)
	}
	if records[0].Status != "unverifiable" || !strings.Contains(records[0].Reason, "ambiguous") {
		t.Fatalf("ambiguous tags accepted: %+v", records[0])
	}
}

func TestNativeActionsUpgradeRejectsDuplicateTagEntries(t *testing.T) {
	f := newActionsUpgradeFixture(t)
	f.tags["repos/actions/checkout/tags?per_page=100&page=1"] = `[{"name":"v1.0.0","commit":{"sha":"` + actionsOldCheckout + `"}},{"name":"v1.0.0","commit":{"sha":"` + actionsOldCheckout + `"}},{"name":"v1.1.0","commit":{"sha":"` + actionsNewCheckout + `"}}]`
	records, err := NativeActionsUpgrade(context.Background(), f.readTags, f.options(true))
	if err != nil {
		t.Fatal(err)
	}
	if records[0].Status != "unverifiable" || !strings.Contains(records[0].Reason, "duplicate") {
		t.Fatalf("duplicate tag entries accepted: %+v", records[0])
	}
}

func TestNativeActionsUpgradeReportsUnverifiablePin(t *testing.T) {
	f := newActionsUpgradeFixture(t)
	f.tags["repos/actions/checkout/tags?per_page=100&page=1"] = `[{"name":"v9.0.0","commit":{"sha":"9999999999999999999999999999999999999999"}}]`
	records, err := NativeActionsUpgrade(context.Background(), f.readTags, f.options(true))
	if err != nil {
		t.Fatal(err)
	}
	if records[0].Status != "unverifiable" || records[0].Reason == "" {
		t.Fatalf("unexpected record: %+v", records[0])
	}
}
