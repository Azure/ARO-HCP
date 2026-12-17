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
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	actionsOldCheckout = "1111111111111111111111111111111111111111"
	actionsNewCheckout = "2222222222222222222222222222222222222222"
	actionsOldSetupGo  = "3333333333333333333333333333333333333333"
	actionsNewSetupGo  = "4444444444444444444444444444444444444444"
)

type actionsUpgradeFixture struct {
	t    *testing.T
	root string
	base string
	tags map[string]string
}

// newActionsUpgradeFixture creates a committed workflow consumer tree with official tag evidence.
func newActionsUpgradeFixture(t *testing.T) *actionsUpgradeFixture {
	t.Helper()
	f := &actionsUpgradeFixture{
		t:    t,
		root: filepath.Join(t.TempDir(), "checkout"),
		tags: map[string]string{
			"repos/actions/checkout/tags?per_page=100&page=1": `[{"name":"v1.0.0","commit":{"sha":"` + actionsOldCheckout + `"}},{"name":"v1.1.0","commit":{"sha":"` + actionsNewCheckout + `"}}]`,
			"repos/actions/setup-go/tags?per_page=100&page=1": `[{"name":"v2.0.0","commit":{"sha":"` + actionsOldSetupGo + `"}},{"name":"v2.1.0","commit":{"sha":"` + actionsNewSetupGo + `"}}]`,
		},
	}
	f.write(".github/workflows/ci.yml", "name: CI\non: push\njobs:\n  build:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@"+actionsOldCheckout+"  # v1.0.0\n      - uses: actions/setup-go@"+actionsOldSetupGo+"  # v2.0.0\n")
	f.write(".github/workflows/agent.md", "# agent\n\nuses: actions/checkout@v1.0.0\n\n      - uses: actions/checkout@"+actionsOldCheckout+"  # v1.0.0\n")
	f.write(".github/workflows/agent.lock.yml", fixtureActionLock(actionsOldCheckout, "v1.0.0"))
	f.write(".github/aw/actions-lock.json", fixtureActionLockJSON(actionsOldCheckout, "v1.0.0"))
	f.write(".yamllint.yml", "rules: {}\n")
	f.git(f.root, "init", "--quiet", "--template=")
	f.git(f.root, "add", "-A")
	f.git(f.root, "commit", "-m", "baseline")
	f.base = strings.TrimSpace(f.git(f.root, "rev-parse", "HEAD"))
	return f
}

// fixtureActionLock renders a compiled workflow pin and its manifest inventory.
func fixtureActionLock(sha, version string) string {
	return `# gh-aw-manifest: {"actions":[{"repo":"actions/checkout","sha":"` + sha + `","version":"` + version + `"}]}` + "\n" +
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

// readTags answers only the official tag pages this fixture owns.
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

func (f *actionsUpgradeFixture) options() NativeActionsUpgradeOptions {
	return NativeActionsUpgradeOptions{
		Repository: "Azure/ARO-HCP",
		Root:       f.root,
		Families:   []string{"actions/checkout"},
	}
}
