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
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	actionsOldCheckout = "1111111111111111111111111111111111111111"
	actionsNewCheckout = "2222222222222222222222222222222222222222"
	actionsOldSetupGo  = "3333333333333333333333333333333333333333"
	actionsNewSetupGo  = "4444444444444444444444444444444444444444"
)

type actionsUpgradeFixture struct {
	t       *testing.T
	root    string
	base    string
	tags    map[string]string
	mutate  func(string) error
	command func(context.Context, string, ...string) error
}

// newActionsUpgradeFixture creates a committed workflow consumer tree with official tag evidence.
func newActionsUpgradeFixture(t *testing.T) *actionsUpgradeFixture {
	t.Helper()
	f := &actionsUpgradeFixture{
		t:    t,
		root: filepath.Join(t.TempDir(), "checkout"),
		tags: map[string]string{
			"repos/actions/checkout/tags?per_page=100&page=1":     `[{"name":"v1.0.0","commit":{"sha":"` + actionsOldCheckout + `"}},{"name":"v1.1.0","commit":{"sha":"` + actionsNewCheckout + `"}}]`,
			"repos/actions/setup-go/tags?per_page=100&page=1":     `[{"name":"v2.0.0","commit":{"sha":"` + actionsOldSetupGo + `"}},{"name":"v2.1.0","commit":{"sha":"` + actionsNewSetupGo + `"}}]`,
			"repos/actions/checkout/releases?per_page=100&page=1": `[{"tag_name":"v1.1.0","draft":false,"prerelease":false,"published_at":"2020-01-01T00:00:00Z"}]`,
			"repos/actions/setup-go/releases?per_page=100&page=1": `[{"tag_name":"v2.1.0","draft":false,"prerelease":false,"published_at":"2020-01-01T00:00:00Z"}]`,
		},
	}
	f.write(".github/workflows/ci.yml", "name: CI\non: push\njobs:\n  build:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@"+actionsOldCheckout+" # v1.0.0\n      - uses: actions/setup-go@"+actionsOldSetupGo+"  # v2.0.0\n")
	f.write(".github/workflows/agent.md", "---\nsteps:\n  - uses: actions/checkout@v1.0.0\n  - uses: actions/checkout@"+actionsOldCheckout+"  # v1.0.0\n  - uses: actions/checkout@"+actionsOldCheckout+" # Keep this rationale.\n---\n# Agent\n")
	f.write(".github/workflows/agent.lock.yml", fixtureActionLock(actionsOldCheckout, "v1.0.0"))
	f.write(".github/aw/actions-lock.json", fixtureActionLockJSON(actionsOldCheckout, "v1.0.0"))
	f.write(".yamllint.yml", "rules: {}\n")
	f.mutate = f.compileCheckout
	f.command = f.run
	f.git(f.root, "init", "--quiet", "--template=")
	f.git(f.root, "add", "-A")
	f.git(f.root, "commit", "-m", "baseline")
	f.base = strings.TrimSpace(f.git(f.root, "rev-parse", "HEAD"))
	return f
}

// fixtureActionLock renders a compiled workflow pin and its manifest inventory.
func fixtureActionLock(sha, version string) string {
	return `# gh-aw-manifest: {"actions":[{"repo":"actions/checkout","sha":"` + sha + `","version":"` + version + `"}]}` + "\n" + pinFixtureBanner +
		"name: agent\non: push\njobs:\n  run:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@" + sha + "\n"
}

// fixtureActionLockJSON renders the compiler action lock entry for one pin.
func fixtureActionLockJSON(sha, version string) string {
	return `{"entries":{"actions/checkout@` + version + `":{"repo":"actions/checkout","version":"` + version + `","sha":"` + sha + `"}}}` + "\n"
}

func (f *actionsUpgradeFixture) write(name, content string) {
	f.t.Helper()
	f.writeAbs(filepath.Join(f.root, name), content)
}

func (f *actionsUpgradeFixture) writeAbs(name, content string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *actionsUpgradeFixture) read(root, name string) string {
	f.t.Helper()
	content, err := os.ReadFile(filepath.Join(root, name))
	if err != nil {
		f.t.Fatal(err)
	}
	return string(content)
}

func (f *actionsUpgradeFixture) git(directory string, args ...string) string {
	f.t.Helper()
	command := exec.Command("git", append([]string{"-C", directory, "-c", "core.hooksPath=/dev/null"}, args...)...)
	command.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.test",
		"GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.test")
	output, err := command.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, output)
	}
	return string(output)
}

// readTags answers the official repository tag and release pages in the fixture.
func (f *actionsUpgradeFixture) readTags(_ context.Context, endpoint string, pages, ci bool) (json.RawMessage, error) {
	if pages || ci {
		return nil, &testingFailure{"unexpected pagination or CI credential"}
	}
	body, ok := f.tags[endpoint]
	if !ok {
		return nil, &testingFailure{"unsupported official read"}
	}
	return json.RawMessage(body), nil
}

// testingFailure keeps fixture errors free of credentials or endpoint noise.
type testingFailure struct{ reason string }

func (e *testingFailure) Error() string { return e.reason }

// run records the fixed consumers without executing candidate code.
func (f *actionsUpgradeFixture) run(_ context.Context, directory string, argv ...string) error {
	if len(argv) >= 2 && argv[1] == "compile" {
		return f.mutate(directory)
	}
	if argv[0] == "yamllint" || argv[0] == "yamlfmt" {
		return nil
	}
	return &testingFailure{"unexpected consumer command"}
}

// compileCheckout regenerates the compiled consumers for the checkout target.
func (f *actionsUpgradeFixture) compileCheckout(directory string) error {
	f.writeAbs(filepath.Join(directory, ".github/workflows/agent.lock.yml"), fixtureActionLock(actionsNewCheckout, actionsNewCheckout))
	f.writeAbs(filepath.Join(directory, ".github/aw/actions-lock.json"), fixtureActionLockJSON(actionsNewCheckout, actionsNewCheckout))
	return nil
}

func (f *actionsUpgradeFixture) options(dryRun bool) Options {
	return Options{
		Repository: "Azure/ARO-HCP",
		Root:       f.root,
		WorkDir:    f.t.TempDir(),
		Compiler:   "compiler",
		Families:   []string{"actions/checkout"},
		DryRun:     dryRun,
		Command:    f.command,
	}
}

// TestGoReleaserFallback verifies candidate identity and prevents mixed-pin downgrades.
func TestGoReleaserFallback(t *testing.T) {
	const family = "goreleaser/goreleaser-action"
	const path = ".github/workflows/release.yml"
	const fresh = "5555555555555555555555555555555555555555"
	for _, test := range []struct {
		name  string
		mixed bool
	}{
		{name: "highest eligible stable tag"},
		{name: "newer pin already in use", mixed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newActionsUpgradeFixture(t)
			workflow := "name: Release\non: push\njobs:\n  build:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: " + family + "@" + actionsOldCheckout + " # v7.3.0\n"
			if test.mixed {
				workflow += "      - uses: " + family + "@" + fresh + " # v7.6.0\n"
			}
			f.write(path, workflow)
			f.git(f.root, "add", path)
			f.git(f.root, "commit", "-m", "pin GoReleaser")
			f.tags["repos/"+family+"/tags?per_page=100&page=1"] = `[
				{"name":"v7.3.0","commit":{"sha":"` + actionsOldCheckout + `"}},
				{"name":"v7.4.0","commit":{"sha":"` + actionsOldSetupGo + `"}},
				{"name":"v7.5.0","commit":{"sha":"` + actionsNewCheckout + `"}},
				{"name":"v7.6.0","commit":{"sha":"` + fresh + `"}}]`
			f.tags["repos/"+family+"/releases?per_page=100&page=1"] = `[
				{"tag_name":"v7.4.0","draft":false,"prerelease":false,"published_at":"2020-02-01T00:00:00Z"},
				{"tag_name":"v7.6.0","draft":false,"prerelease":false,"published_at":"` + time.Now().UTC().Format(time.RFC3339) + `"},
				{"tag_name":"v7.5.0","draft":false,"prerelease":false,"published_at":"2020-01-01T00:00:00Z"}]`
			options := f.options(false)
			options.Families = []string{family}
			records, err := Upgrade(t.Context(), f.readTags, options)
			if err != nil || len(records) != 1 {
				t.Fatalf("upgrade returned %+v, %v", records, err)
			}
			r := records[0]
			if test.mixed {
				if r.Status != "current" || r.Candidate != "" {
					t.Fatalf("would downgrade newer pin: %+v", r)
				}
				return
			}
			if r.Status != "updated" || r.Latest != "v7.5.0" || !strings.Contains(r.Branch, "-v7.5.0-") || !strings.Contains(r.Body, actionsNewCheckout) {
				t.Fatalf("unexpected fallback candidate: %+v", r)
			}
			if got := f.read(r.Candidate, path); !strings.Contains(got, family+"@"+actionsNewCheckout+" # v7.5.0") {
				t.Fatalf("unexpected fallback workflow: %s", got)
			}
		})
	}
}

// TestActionsUpgradeUsesCommittedCooldown checks when a sweep produces a publishable candidate.
func TestActionsUpgradeUsesCommittedCooldown(t *testing.T) {
	const path = ".github/depctl.yml"
	const configured = "minimumReleaseAgeDays: "
	const fourDays = 4 * 24 * time.Hour
	for _, test := range []struct {
		name, config string
		age          time.Duration
		eligible     bool
		wantError    string
	}{
		{name: "absent config defaults to seven days", age: fourDays},
		{name: "absent config allows an older release", age: 8 * 24 * time.Hour, eligible: true},
		{name: "missing setting defaults to seven days", config: "{}", age: fourDays},
		{name: "configured two days has no seven-day floor", config: configured + "2\n", age: fourDays, eligible: true},
		{name: "configured fourteen days waits longer", config: configured + "14\n", age: 8 * 24 * time.Hour},
		{name: "zero allows a fresh release", config: configured + "0\n", age: time.Hour, eligible: true},
		{name: "exact boundary", config: configured + "4\n", age: fourDays, eligible: true},
		{name: "rejects a negative age", config: configured + "-1\n", age: fourDays, wantError: "minimumReleaseAgeDays"},
		{name: "rejects a fractional age", config: configured + "1.5\n", age: fourDays, wantError: "minimumReleaseAgeDays"},
		{name: "rejects malformed YAML", config: "updates: [", age: fourDays, wantError: "decode " + path},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newActionsUpgradeFixture(t)
			if test.config != "" {
				f.write(path, test.config)
				f.git(f.root, "add", path)
				f.git(f.root, "commit", "-m", "configure Actions cooldown")
			}
			published := time.Now().Add(-test.age).UTC().Format(time.RFC3339)
			f.tags["repos/actions/checkout/releases?per_page=100&page=1"] = `[{"tag_name":"v1.1.0","draft":false,"prerelease":false,"published_at":"` + published + `"}]`
			options := f.options(false)
			records, err := Upgrade(t.Context(), f.readTags, options)
			if test.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("want error containing %q, got %v", test.wantError, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if test.eligible {
				if len(records) != 1 || records[0].Status != "updated" || records[0].Candidate == "" || records[0].Head == "" {
					t.Fatalf("eligible release did not prepare a publishable candidate: %+v", records)
				}
				return
			}
			if len(records) != 1 || records[0].Status != "current" || records[0].Candidate != "" || records[0].Head != "" || !strings.Contains(records[0].Reason, "release cooldown ends at") {
				t.Fatalf("cooling release did not report the delay or returned a publishable candidate: %+v", records)
			}
			entries, err := os.ReadDir(options.WorkDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Fatalf("cooling release prepared artifacts in %s: %v", options.WorkDir, entries)
			}
		})
	}
}

func TestActionsUpgradePreparesValidatedCandidate(t *testing.T) {
	f := newActionsUpgradeFixture(t)
	records, err := Upgrade(context.Background(), f.readTags, f.options(false))
	if err != nil {
		t.Fatal(err)
	}
	record := records[0]
	if record.Status != "updated" || record.Head == "" || record.Base != f.base || record.Patch == "" || record.CompilerLag {
		t.Fatalf("unexpected candidate: %+v", record)
	}
	want := []string{".github/aw/actions-lock.json", ".github/workflows/agent.lock.yml", ".github/workflows/agent.md", ".github/workflows/ci.yml"}
	if strings.Join(record.Files, ",") != strings.Join(want, ",") {
		t.Fatalf("unexpected files: %v", record.Files)
	}
	workflow := f.read(record.Candidate, ".github/workflows/ci.yml")
	if !strings.Contains(workflow, "actions/checkout@"+actionsNewCheckout+" # v1.1.0\n") {
		t.Fatalf("workflow pin or comment not updated: %s", workflow)
	}
	if !strings.Contains(workflow, "actions/setup-go@"+actionsOldSetupGo+"  # v2.0.0") {
		t.Fatalf("unrelated family changed: %s", workflow)
	}
	source := f.read(record.Candidate, ".github/workflows/agent.md")
	for _, want := range []string{" # v1.1.0\n", "  # v1.1.0\n", " # v1.1.0 Keep this rationale.\n"} {
		if !strings.Contains(source, "actions/checkout@"+actionsNewCheckout+want) {
			t.Fatalf("agentic pin did not get the SHA and comment %q: %s", want, source)
		}
	}
	comparison, err := ResolvePinComparison(t.Context(), record.Candidate, record.Base)
	if err != nil {
		t.Fatal(err)
	}
	if err := comparison.Verify(t.Context()); err != nil {
		t.Fatalf("Prow rejected the prepared upgrade: %v", err)
	}
	if lock := f.read(record.Candidate, ".github/aw/actions-lock.json"); strings.Contains(lock, "v1.0.0") || !strings.Contains(lock, actionsNewCheckout) {
		t.Fatalf("compiler lock not regenerated: %s", lock)
	}
	if message := f.git(record.Candidate, "log", "-1", "--pretty=%s"); strings.TrimSpace(message) != "chore(actions): bump actions/checkout to v1.1.0" {
		t.Fatalf("unexpected candidate message: %s", message)
	}
	if dirty := f.git(record.Candidate, "status", "--porcelain"); dirty != "" {
		t.Fatalf("candidate left uncommitted output: %s", dirty)
	}
}

func TestActionsUpgradeConvergesMixedOfficialPins(t *testing.T) {
	f := newActionsUpgradeFixture(t)
	const currentWorkflow = ".github/workflows/current.yml"
	workflow := "name: Current\non: push\njobs:\n  run:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@" + actionsNewCheckout + " # v1.1.0\n"
	f.write(currentWorkflow, workflow)
	f.git(f.root, "add", currentWorkflow)
	f.git(f.root, "commit", "-m", "one consumer already on the latest release")

	records, err := Upgrade(t.Context(), f.readTags, f.options(false))
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].Status != "updated" || records[0].Current != "v1.0.0" {
		t.Fatalf("expected a candidate from the oldest pin: %+v", records)
	}
	if got := f.read(records[0].Candidate, currentWorkflow); got != workflow {
		t.Fatalf("already current workflow was rewritten: %s", got)
	}
	if got := f.read(records[0].Candidate, ".github/workflows/ci.yml"); !strings.Contains(got, "actions/checkout@"+actionsNewCheckout) {
		t.Fatalf("older workflow pin was not upgraded: %s", got)
	}
}

func TestActionsUpgradeResolvesRelativeCompiler(t *testing.T) {
	f := newActionsUpgradeFixture(t)
	options := f.options(false)
	options.Compiler = "./bin/gh-aw"
	seen := ""
	command := options.Command
	options.Command = func(ctx context.Context, directory string, argv ...string) error {
		if len(argv) >= 2 && argv[1] == "compile" {
			seen = argv[0]
		}
		return command(ctx, directory, argv...)
	}
	if _, err := Upgrade(context.Background(), f.readTags, options); err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(seen) || filepath.Base(seen) != "gh-aw" {
		t.Fatalf("compiler not resolved before candidate use: %q", seen)
	}
}

func TestActionsUpgradeRejectsStaleSourceBackedFamilyMember(t *testing.T) {
	f := newActionsUpgradeFixture(t)
	// The compiled consumer keeps a source-backed pin on the old release even
	// though the source reaches the new one; only compiler-injected pins may lag.
	f.write(".github/workflows/agent.md", "# agent\n\nuses: actions/checkout@v1.0.0\n\n      - uses: actions/checkout@"+actionsOldCheckout+"  # v1.0.0\n      - uses: actions/checkout@"+actionsOldCheckout+"  # v1.0.0\n")
	f.write(".github/workflows/agent.lock.yml", "name: agent\non: push\njobs:\n  run:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@"+actionsOldCheckout+"\n      - uses: actions/checkout@"+actionsOldCheckout+"\n")
	f.git(f.root, "add", "-A")
	f.git(f.root, "commit", "-m", "family member")
	f.base = strings.TrimSpace(f.git(f.root, "rev-parse", "HEAD"))
	f.mutate = func(directory string) error {
		f.writeAbs(filepath.Join(directory, ".github/workflows/agent.lock.yml"), "name: agent\non: push\njobs:\n  run:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@"+actionsNewCheckout+"\n      - uses: actions/checkout@"+actionsOldCheckout+"\n")
		f.writeAbs(filepath.Join(directory, ".github/aw/actions-lock.json"), fixtureActionLockJSON(actionsNewCheckout, "v1.1.0"))
		return nil
	}
	if _, err := Upgrade(context.Background(), f.readTags, f.options(false)); err == nil || !strings.Contains(err.Error(), "another member of the family") {
		t.Fatalf("stale source-backed family member accepted: %v", err)
	}
}

func TestActionsUpgradeAcceptsCompilerInjectedFamilyLag(t *testing.T) {
	f := newActionsUpgradeFixture(t)
	pins := func(main string) string {
		return "name: agent\non: push\njobs:\n  run:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@" + main + "\n      - uses: actions/checkout/sub@" + actionsOldCheckout + "\n"
	}
	f.write(".github/workflows/agent.lock.yml", pins(actionsOldCheckout))
	f.git(f.root, "add", "-A")
	f.git(f.root, "commit", "-m", "family member")
	f.base = strings.TrimSpace(f.git(f.root, "rev-parse", "HEAD"))
	f.mutate = func(directory string) error {
		f.writeAbs(filepath.Join(directory, ".github/workflows/agent.lock.yml"), pins(actionsNewCheckout))
		f.writeAbs(filepath.Join(directory, ".github/aw/actions-lock.json"), fixtureActionLockJSON(actionsNewCheckout, "v1.1.0"))
		return nil
	}
	records, err := Upgrade(context.Background(), f.readTags, f.options(false))
	if err != nil {
		t.Fatal(err)
	}
	if records[0].Status != "updated" || !records[0].CompilerLag {
		t.Fatalf("expected the update to report compiler lag: %+v", records[0])
	}
	if !strings.Contains(records[0].Body, "The compiler reconciliation workflow owns those pins.") {
		t.Fatalf("expected the proposal to explain compiler pin ownership: %s", records[0].Body)
	}
}

func TestActionsUpgradeAllowsCommentsNamingOldRelease(t *testing.T) {
	f := newActionsUpgradeFixture(t)
	workflow := "name: CI\non: push\njobs:\n  build:\n    runs-on: ubuntu-latest\n    steps:\n      # previously used: uses: actions/checkout@" + actionsOldCheckout + "  # v1.0.0\n      - uses: actions/checkout@" + actionsOldCheckout + "  # v1.0.0\n"
	f.write(".github/workflows/ci.yml", workflow)
	f.git(f.root, "add", "-A")
	f.git(f.root, "commit", "-m", "comment history")
	f.base = strings.TrimSpace(f.git(f.root, "rev-parse", "HEAD"))
	records, err := Upgrade(context.Background(), f.readTags, f.options(false))
	if err != nil {
		t.Fatal(err)
	}
	candidate := f.read(records[0].Candidate, ".github/workflows/ci.yml")
	if !strings.Contains(candidate, "# previously used: uses: actions/checkout@"+actionsOldCheckout) {
		t.Fatalf("comment naming the old release was rewritten: %s", candidate)
	}
	if !strings.Contains(candidate, "- uses: actions/checkout@"+actionsNewCheckout+"  # v1.1.0") {
		t.Fatalf("real step not upgraded: %s", candidate)
	}
}

func TestActionRewritePreservesCommentSpacing(t *testing.T) {
	for _, tc := range []struct{ name, suffix, want string }{
		{name: "CodeQL spacing", suffix: " # v1.0.0", want: " # v1.1.0"},
		{name: "rationale spacing", suffix: "  #  v1.0.0   keep the rationale  ", want: "  #  v1.1.0   keep the rationale  "},
		{name: "new annotation", want: " # v1.1.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const prefix = "    - uses: actions/checkout@"
			const filename = ".github/workflows/ci.yml"
			pin := actionPin{Manifest: filename, Package: "actions/checkout", Pin: actionsOldCheckout}
			got, err := actionRewrite(prefix+actionsOldCheckout+tc.suffix+"\n", []actionPin{pin}, actionRelease{Tag: "v1.1.0", SHA: actionsNewCheckout})
			if want := prefix + actionsNewCheckout + tc.want + "\n"; err != nil || got != want {
				t.Fatalf("rewrite = %q, %v; want %q", got, err, want)
			}
		})
	}
}

func TestActionsUpgradePreservesExtraCommentText(t *testing.T) {
	f := newActionsUpgradeFixture(t)
	f.write(".github/workflows/ci.yml", "name: CI\non: push\njobs:\n  build:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@"+actionsOldCheckout+"  # v1.0.0 pin: keep the rationale\n")
	f.git(f.root, "add", "-A")
	f.git(f.root, "commit", "-m", "comment")
	f.base = strings.TrimSpace(f.git(f.root, "rev-parse", "HEAD"))
	records, err := Upgrade(context.Background(), f.readTags, f.options(false))
	if err != nil {
		t.Fatal(err)
	}
	workflow := f.read(records[0].Candidate, ".github/workflows/ci.yml")
	if !strings.Contains(workflow, "# v1.1.0 pin: keep the rationale") {
		t.Fatalf("comment text not preserved: %s", workflow)
	}
}

func TestActionsUpgradeLeavesUnrelatedCompiledConsumersAlone(t *testing.T) {
	for _, c := range []struct {
		name, text string
		wantLag    bool
	}{
		{name: "comment", text: "      # Example: uses: actions/checkout@" + actionsOldCheckout + "\n      - run: echo example\n"},
		{name: "compiler-injected pin", text: "      - uses: 'actions/checkout@" + actionsOldCheckout + "'\n", wantLag: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newActionsUpgradeFixture(t)
			const lock = ".github/workflows/other.lock.yml"
			content := "name: other\non: push\njobs:\n  run:\n    runs-on: ubuntu-latest\n    steps:\n" + c.text
			f.write(".github/workflows/other.md", "# Workflow with no checkout pin\n")
			f.write(lock, content)
			f.git(f.root, "add", "-A")
			f.git(f.root, "commit", "-m", "unrelated compiled workflow")
			records, err := Upgrade(t.Context(), f.readTags, f.options(false))
			if err != nil {
				t.Fatal(err)
			}
			if len(records) != 1 || records[0].Status != "updated" {
				t.Fatalf("unrelated compiled workflow blocked the upgrade: %+v", records)
			}
			if records[0].CompilerLag != c.wantLag {
				t.Fatalf("compiler lag = %t, want %t for unchanged lock", records[0].CompilerLag, c.wantLag)
			}
			if got := f.read(records[0].Candidate, lock); got != content {
				t.Fatalf("unrelated compiled workflow was rewritten: %s", got)
			}
		})
	}
}

func TestActionsUpgradeCleansUpAfterLaterFailure(t *testing.T) {
	f := newActionsUpgradeFixture(t)
	work := t.TempDir()
	calls := 0
	f.command = func(ctx context.Context, directory string, argv ...string) error {
		if argv[0] != "yamlfmt" {
			return f.run(ctx, directory, argv...)
		}
		calls++
		if calls == 2 {
			return &testingFailure{"formatting failed"}
		}
		return nil
	}
	options := f.options(false)
	options.WorkDir, options.Families = work, nil
	records, err := Upgrade(t.Context(), f.readTags, options)
	if err == nil || !strings.Contains(err.Error(), "check candidate workflow formatting: formatting failed") || len(records) != 0 {
		t.Fatalf("expected no publishable records after the formatting failure, got %v: %v", records, err)
	}
	retry := f.options(false)
	retry.WorkDir, retry.Families, retry.Command = work, nil, f.run
	if _, err := Upgrade(context.Background(), f.readTags, retry); err != nil {
		t.Fatalf("retry hit a leftover worktree: %v", err)
	}
}

func TestActionsUpgradeRejectsStaleCompiledCoverage(t *testing.T) {
	f := newActionsUpgradeFixture(t)
	f.mutate = func(directory string) error {
		f.writeAbs(filepath.Join(directory, ".github/workflows/agent.lock.yml"), fixtureActionLock(actionsNewCheckout, actionsNewCheckout))
		f.writeAbs(filepath.Join(directory, ".github/aw/actions-lock.json"), fixtureActionLockJSON(actionsOldCheckout, actionsNewCheckout))
		return nil
	}
	if _, err := Upgrade(context.Background(), f.readTags, f.options(false)); err == nil || !strings.Contains(err.Error(), "lock pin is not the native intended upgrade") {
		t.Fatalf("stale compiler lock accepted: %v", err)
	}
}

func TestActionsUpgradeRejectsUnrelatedFamily(t *testing.T) {
	f := newActionsUpgradeFixture(t)
	f.mutate = func(directory string) error {
		if err := f.compileCheckout(directory); err != nil {
			return err
		}
		name := filepath.Join(directory, ".github/workflows/ci.yml")
		content, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		updated := strings.Replace(string(content), "@"+actionsOldSetupGo+"  # v2.0.0", "@"+actionsNewSetupGo+"  # v2.1.0", 1)
		return os.WriteFile(name, []byte(updated), 0o644)
	}
	if _, err := Upgrade(context.Background(), f.readTags, f.options(false)); err == nil || !strings.Contains(err.Error(), "unrelated action family") {
		t.Fatalf("unrelated family accepted: %v", err)
	}
}
