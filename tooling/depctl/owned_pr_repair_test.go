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
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	repairManifest  = "api/package.json"
	repairMakefile  = "api/Makefile"
	repairGenerated = "internal/azureapi/v20261001preview/generated/models.go"
	repairBranch    = "refs/heads/bot/typespec"
	repairACRModule = "image-sync/oc-mirror/acrauth"
	repairVerifier  = "hack/verify-vendor.sh"
)

const (
	repairMergedManifest = `{"typespec":"1.16.0","other":"new"}` + "\n"
	repairFixedMakefile  = "models:\n\t@trap cleanup EXIT; echo fixed\n"
	repairFixedModels    = "package generated\n\nconst Typespec = \"1.16.0\"\n"
	// repairMaxBytes is the artifact size limit the workflow enforces.
	repairMaxBytes = 2 << 20
)

const repairGHStub = `#!/bin/sh
set -eu

if [ "$#" -eq 2 ] && [ "$1" = auth ] && [ "$2" = setup-git ]; then
    exit 0
fi
if [ "$#" -ge 2 ] && [ "$1" = api ] && [ "$2" = repos/Azure/ARO-HCP/pulls/42 ]; then
    sha=$(git --git-dir="$TEST_REMOTE" rev-parse refs/heads/bot/typespec)
    if [ "$#" -eq 2 ]; then
        labels='{"name":"agentic-dependabot"}'
        if [ "${TEST_HELD_PR:-}" = true ]; then
            labels="$labels"',{"name":"do-not-merge/hold"}'
        fi
        printf '{"state":"open","user":{"login":"aro-hcp-robot[bot]"},"head":{"repo":{"full_name":"Azure/ARO-HCP"},"ref":"bot/typespec","sha":"%s"},"base":{"ref":"main"},"title":"fix(deps): typespec to 1.16.0","labels":[%s]}\n' "$sha" "$labels"
        exit 0
    fi
    if [ "$#" -eq 4 ] && [ "$3" = --jq ] && [ "$4" = '.head.sha' ]; then
        printf '%s\n' "$sha"
        exit 0
    fi
fi
printf 'Unexpected gh invocation: %s\n' "$*" | tee -a "$TEST_UNEXPECTED_GH" >&2
exit 1
`

// repairDepctlStub stands in for the trusted depctl binary the workflow
// builds before the repair step runs.
const repairDepctlStub = `#!/bin/bash
set -eu

if [ "${1:-}" = maintenance ] && [ "${2:-}" = validate-repair ]; then
    output=""
    patch=""
    prev=""
    for arg in "$@"; do
        if [ "$prev" = --output ]; then output="$arg"; fi
        if [ "$prev" = --patch ]; then patch="$arg"; fi
        prev="$arg"
    done
    n=$(jq -r '.items[0].pull_request_number' "$output")
    head=$(jq -r '.items[0].expected_head_sha' "$output")
    base=$(jq -r '.items[0].expected_base_sha // empty' "$output")
    digest=$(jq -r '.items[0].patch_sha256' "$output")
    if [ ! -f "$patch" ] || [ -L "$patch" ] || [ ! -s "$patch" ]; then
        printf 'Repair patch must be a nonempty regular file no larger than 2 MiB\n' >&2
        exit 1
    fi
    size=$(wc -c < "$patch")
    if [ "$size" -gt 2097152 ]; then
        printf 'Repair patch must be a nonempty regular file no larger than 2 MiB\n' >&2
        exit 1
    fi
    actual=$(sha256sum "$patch" | cut -d' ' -f1)
    if [ "$actual" != "$digest" ]; then
        printf 'Repair patch digest %s does not match the declared digest\n' "$actual" >&2
        exit 1
    fi
    if od -An -tx1 "$patch" | grep -qE ' 00( |$)'; then
        printf 'Repair patch cannot contain NUL bytes\n' >&2
        exit 1
    fi
    if grep -q '^GIT binary patch' "$patch"; then
        printf 'Repair patch cannot contain a git binary patch\n' >&2
        exit 1
    fi
    printf '{"number":%s,"head":"%s","base":"%s"}\n' "$n" "$head" "$base"
    exit 0
fi
if [ "${1:-}" = maintenance ] && [ "${2:-}" = verify-push ]; then
    head=""
    prev=""
    for arg in "$@"; do
        if [ "$prev" = --head ]; then head="$arg"; fi
        prev="$arg"
    done
    sha=$(git rev-parse HEAD)
    if [ "$head" != "$sha" ]; then
        printf 'pushed head is not visible\n' >&2
        exit 1
    fi
    printf '{"head":"%s"}\n' "$sha"
    exit 0
fi
if [ "${1:-}" = maintenance ] && [ "${2:-}" = check-repair ]; then
    rebuild=false
    prev=""
    for arg in "$@"; do
        if [ "$arg" = --rebuild ]; then rebuild=true; fi
        prev="$arg"
    done
    summary=$(git diff --cached --no-renames --summary)
    changed=$(git diff --cached --name-only)
    if [ -z "$changed" ]; then
        printf 'repair patch has no changes\n' >&2
        exit 1
    fi
    if [ "$rebuild" = true ]; then
        while IFS= read -r line; do
            [ -z "$line" ] && continue
            case "$line" in
                " create mode 100644 vendor/"*|" delete mode 100644 vendor/"*|" create mode 100644 image-sync/oc-mirror/acrauth/vendor/"*|" delete mode 100644 image-sync/oc-mirror/acrauth/vendor/"*) ;;
                *) printf 'rebuild may only add or remove files inside the vendor trees\n' >&2; exit 1 ;;
            esac
        done <<< "$summary"
    elif [ -n "$summary" ]; then
        printf 'repair cannot create, delete, rename, or change modes of files\n' >&2
        exit 1
    fi
    printf '{"verify_vendor":true}\n'
    exit 0
fi
if [ "${1:-}" = maintenance ] && { [ "${2:-}" = verify-owned ] || [ "${2:-}" = verify-staged ]; }; then
    sub="${2:-}"
    head=""
    base=""
    prev=""
    for arg in "$@"; do
        if [ "$prev" = --head ]; then head="$arg"; fi
        if [ "$prev" = --base ]; then base="$arg"; fi
        prev="$arg"
    done
    sha=$(git --git-dir="$TEST_REMOTE" rev-parse refs/heads/bot/typespec)
    if [ "$head" != "$sha" ]; then
        printf 'pull request 42 head is %s, want %s\n' "$sha" "$head" >&2
        exit 1
    fi
    held=false
    if [ "${TEST_HELD_PR:-}" = true ]; then held=true; fi
    if [ "$sub" = verify-staged ] && [ "$held" = true ] && [ -n "$base" ]; then
        printf 'pull request is held; a base rebuild would discard hold provenance\n' >&2
        exit 1
    fi
    printf '{"number":42,"head":"%s","headRef":"bot/typespec","held":%s}\n' "$sha" "$held"
    exit 0
fi
if [ "${1:-}" = maintenance ] && [ "${2:-}" = publish-repair ]; then
    branch=""
    head=""
    remote=""
    prev=""
    for arg in "$@"; do
        if [ "$prev" = --branch ]; then branch="$arg"; fi
        if [ "$prev" = --head ]; then head="$arg"; fi
        if [ "$prev" = --remote ]; then remote="$arg"; fi
        prev="$arg"
    done
    git config user.name "aro-hcp-robot[bot]"
    git config user.email "aro-hcp-robot[bot]@users.noreply.github.com"
    validated_tree=$(git write-tree)
    git reset -q
    git add -A -- ':(exclude)vendor' ':(exclude)image-sync/oc-mirror/acrauth/vendor'
    git diff --cached --quiet || git commit -m "fix(deps): repair agentic dependency PR"
    git add -A
    git diff --cached --quiet || git commit -m "chore(deps): regenerate vendor trees"
    if [ "$(git rev-parse HEAD^{tree})" != "$validated_tree" ]; then
        printf 'committed tree differs from the validated patch\n' >&2
        exit 1
    fi
    git push --force-with-lease="refs/heads/$branch:$head" "$remote" "HEAD:refs/heads/$branch"
    exit 0
fi
exit 1
`

type ownedPRRepairFixture struct {
	root, seed, remote string
	base, oldHead      string
	step, goBin        string
	env                []string
}

// TestOwnedPRRepairRebuild exercises the compiled repair step against conflicting bot and main commits.
func TestOwnedPRRepairRebuild(t *testing.T) {
	for _, tc := range []struct {
		name      string
		staleBase bool
	}{
		{name: "rebuild on main without a new PR"},
		{name: "reject stale main without moving the branch", staleBase: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOwnedPRRepairFixture(t)
			patch := f.rebuildPatch(t)
			if tc.staleBase {
				f.runRepair(t, f.oldHead, patch, "main moved from the patch base")
				if got := strings.TrimSpace(f.remoteGit(t, "rev-parse", repairBranch)); got != f.oldHead {
					t.Fatalf("rejected repair moved branch to %s, want %s", got, f.oldHead)
				}
				return
			}

			f.runRepair(t, f.base, patch, "")
			newHead := strings.TrimSpace(f.remoteGit(t, "rev-parse", repairBranch))
			if newHead == f.oldHead {
				t.Fatalf("repair left branch at its old head %s", newHead)
			}
			if got := strings.TrimSpace(f.remoteGit(t, "rev-parse", newHead+"^")); got != f.base {
				t.Errorf("repaired parent = %s, want main %s", got, f.base)
			}
			for path, want := range map[string]string{repairManifest: repairMergedManifest, repairMakefile: repairFixedMakefile, repairGenerated: repairFixedModels} {
				if got := f.remoteGit(t, "show", newHead+":"+path); got != want {
					t.Errorf("repaired %s = %q, want %q", path, got, want)
				}
			}
			if got := f.remoteGit(t, "for-each-ref", "--format=%(refname)", "refs/heads"); got != repairBranch+"\nrefs/heads/main\n" {
				t.Errorf("repair created an unexpected branch: %s", got)
			}
		})
	}
}

// TestOwnedPRRepairRejectsHeldRebuild verifies that a repair cannot erase the held commit's history.
func TestOwnedPRRepairRejectsHeldRebuild(t *testing.T) {
	f := newOwnedPRRepairFixture(t)
	f.env = append(f.env, "TEST_HELD_PR=true")
	f.runRepair(t, f.base, f.rebuildPatch(t), "a base rebuild would discard hold provenance")
	if got := strings.TrimSpace(f.remoteGit(t, "rev-parse", repairBranch)); got != f.oldHead {
		t.Fatalf("rejected rebuild moved branch to %s, want %s", got, f.oldHead)
	}
}

// TestOwnedPRRepairRechecksHeldHead verifies that dry and live repairs use the fresh hold decision.
func TestOwnedPRRepairRechecksHeldHead(t *testing.T) {
	for _, tc := range []struct {
		name       string
		allow, dry bool
	}{
		{name: "eligible hold preserves parent", allow: true},
		{name: "ineligible hold blocks push"},
		{name: "ineligible hold blocks staged success", dry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOwnedPRRepairFixture(t)
			f.env = append(f.env, "TEST_HELD_PR=true", fmt.Sprintf("GH_AW_SAFE_OUTPUTS_STAGED=%t", tc.dry))
			f.mustRun(t, f.seed, "git", "switch", "--detach", f.oldHead)
			nativeCLIWrite(t, filepath.Join(f.seed, repairManifest), repairMergedManifest, 0600)
			patch := f.mustRun(t, f.seed, "git", "diff", "--", repairManifest)
			output, err := f.attemptRepair(t, "", patch, func(t *testing.T, path string) {
				nativeCLIWrite(t, path, patch, 0600)
				guard := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in\n'maintenance assess --repository Azure/ARO-HCP --number 42 --head %s --kind dependency')\n    printf '%%s\\n' '{\"can_repair_held_dependency\":%t}'\n    exit 0\n    ;;\nesac\nexec \"$DEPCTL_DEFAULT_STUB\" \"$@\"\n", f.oldHead, tc.allow)
				nativeCLIWrite(t, filepath.Join(filepath.Dir(path), "depctl"), guard, 0700)
			})
			head := strings.TrimSpace(f.remoteGit(t, "rev-parse", repairBranch))
			if !tc.allow {
				if err == nil || !strings.Contains(output, "hold does not authorize an exact-head repair") ||
					strings.Contains(output, "Staged repair for verified PR") || head != f.oldHead {
					t.Fatalf("rejected repair: head = %s, error = %v\n%s", head, err, output)
				}
				return
			}
			if err != nil {
				t.Fatalf("eligible repair: %v\n%s", err, output)
			}
			if parent := strings.TrimSpace(f.remoteGit(t, "rev-parse", head+"^")); parent != f.oldHead {
				t.Fatalf("repair parent = %s, want held SHA %s", parent, f.oldHead)
			}
		})
	}
}

// TestOwnedPRRepairVendor requires the actual verifier to reject stale vendor and accept regenerated vendor.
func TestOwnedPRRepairVendor(t *testing.T) {
	f := newOwnedPRRepairFixture(t)
	module := filepath.Join(f.seed, "go.mod")
	original, err := os.ReadFile(module)
	if err != nil {
		t.Fatalf("read fixture go.mod: %v", err)
	}
	updated := strings.ReplaceAll(string(original), "v1.0.0", "v1.1.0")
	nativeCLIWrite(t, module, updated, 0600)
	patch := f.mustRun(t, f.seed, "git", "diff", "--", "go.mod")
	f.runRepair(t, f.base, patch, "Vendored dependencies are out of date")
	if got := strings.TrimSpace(f.remoteGit(t, "rev-parse", repairBranch)); got != f.oldHead {
		t.Fatalf("rejected vendor repair moved branch to %s, want %s", got, f.oldHead)
	}

	f.mustRun(t, f.seed, f.goBin, "work", "vendor")
	patch = f.mustRun(t, f.seed, "git", "diff", "--", "go.mod", "vendor")
	f.runRepair(t, f.base, patch, "")
	if got := f.remoteGit(t, "show", repairBranch+":go.mod"); got != updated {
		t.Errorf("published go.mod = %q, want %q", got, updated)
	}
	if got := f.remoteGit(t, "show", repairBranch+":vendor/modules.txt"); !strings.Contains(got, "# example.com/dep v1.1.0") {
		t.Errorf("published vendor/modules.txt lacks regenerated dependency: %s", got)
	}
}

// newOwnedPRRepairFixture creates a local remote with a stale bot branch and a newer conflicting main.
func newOwnedPRRepairFixture(t *testing.T) ownedPRRepairFixture {
	t.Helper()
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("locate Go for repair fixture: %v", err)
	}
	goDir := filepath.Dir(goBin)
	f := ownedPRRepairFixture{
		root:   root,
		remote: filepath.Join(root, "remote.git"),
		seed:   filepath.Join(root, "seed"),
		step:   compiledOwnedPRRepairStep(t),
		goBin:  goBin,
		env: []string{
			"PATH=" + strings.Join([]string{bin, goDir, os.Getenv("PATH")}, string(os.PathListSeparator)),
			"DEPCTL_DEFAULT_STUB=" + filepath.Join(bin, "depctl"),
			"HOME=" + root,
			"LC_ALL=C",
			"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
			"GIT_ALLOW_PROTOCOL=file", "GIT_TERMINAL_PROMPT=0",
			"GOENV=off", "GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off", "GOVCS=*:off",
			// Go can extract a bundled FIPS module even with the proxy disabled.
			"GOFLAGS=-modcacherw",
		},
	}
	nativeCLIWrite(t, filepath.Join(bin, "gh"), repairGHStub, 0700)
	nativeCLIWrite(t, filepath.Join(bin, "depctl"), repairDepctlStub, 0700)
	verifyVendor, err := os.ReadFile(filepath.Join("..", "..", repairVerifier))
	if err != nil {
		t.Fatalf("read vendor verifier: %v", err)
	}
	for file, content := range map[string]string{
		repairManifest:              `{"typespec":"1.15.0"}` + "\n",
		repairMakefile:              "models:\n\t@echo old\n",
		repairGenerated:             "package generated\n",
		"go.work":                   "go 1.26.0\nuse .\n",
		"go.mod":                    "module example.com/app\n\ngo 1.26.0\nrequire example.com/dep v1.0.0\nreplace example.com/dep => ./dep\n",
		"app.go":                    "package app\nimport _ \"example.com/dep\"\n",
		"dep/go.mod":                "module example.com/dep\n\ngo 1.26.0\n",
		"dep/dep.go":                "package dep\n",
		"Makefile":                  "verify-vendor:\n\tbash " + repairVerifier + "\n",
		repairVerifier:              string(verifyVendor),
		repairACRModule + "/go.mod": "module example.com/acrauth\n\ngo 1.26.0\nrequire example.com/dep v1.0.0\nreplace example.com/dep => ../../../dep\n",
		repairACRModule + "/app.go": "package acrauth\nimport _ \"example.com/dep\"\n",
	} {
		nativeCLIWrite(t, filepath.Join(f.seed, file), content, 0600)
	}
	f.mustRun(t, root, "git", "init", "--bare", f.remote)
	f.mustRun(t, f.seed, "git", "init", "-b", "main")
	f.mustRun(t, f.seed, "git", "config", "user.name", "Test")
	f.mustRun(t, f.seed, "git", "config", "user.email", "test@example.com")
	f.mustRun(t, f.seed, f.goBin, "work", "vendor")
	f.mustRun(t, filepath.Join(f.seed, repairACRModule), "env", "GOWORK=off", f.goBin, "mod", "vendor")
	f.mustRun(t, f.seed, "git", "add", ".")
	f.mustRun(t, f.seed, "git", "commit", "-m", "original")
	f.mustRun(t, f.seed, "git", "remote", "add", "origin", f.remote)
	f.mustRun(t, f.seed, "git", "switch", "-c", "bot/typespec")
	nativeCLIWrite(t, filepath.Join(f.seed, repairManifest), `{"typespec":"1.16.0"}`+"\n", 0600)
	f.mustRun(t, f.seed, "git", "commit", "-am", "bump typespec")
	f.oldHead = strings.TrimSpace(f.mustRun(t, f.seed, "git", "rev-parse", "HEAD"))
	f.mustRun(t, f.seed, "git", "switch", "main")
	nativeCLIWrite(t, filepath.Join(f.seed, repairManifest), `{"typespec":"1.15.0","other":"new"}`+"\n", 0600)
	f.mustRun(t, f.seed, "git", "commit", "-am", "main change conflicting with the bump")
	f.base = strings.TrimSpace(f.mustRun(t, f.seed, "git", "rev-parse", "HEAD"))
	f.mustRun(t, f.seed, "git", "push", "origin", "main", "bot/typespec")
	return f
}

// compiledOwnedPRRepairStep extracts the literal run block of the named step in the generated job.
func compiledOwnedPRRepairStep(t *testing.T) string {
	t.Helper()
	const workflow = "../../.github/workflows/dependabot-remediation.lock.yml"
	data, err := os.ReadFile(workflow)
	if err != nil {
		t.Fatalf("read compiled repair workflow: %v", err)
	}
	const step = "\n      - name: Verify and apply repair\n        run: |\n"
	_, after, found := strings.Cut(string(data), step)
	if !found {
		t.Fatalf("%s: missing literal run block for Verify and apply repair", workflow)
	}
	var script strings.Builder
	for line := range strings.SplitSeq(after, "\n") {
		if line != "" {
			var ok bool
			line, ok = strings.CutPrefix(line, "          ")
			if !ok {
				break
			}
		}
		script.WriteString(line)
		script.WriteByte('\n')
	}
	if strings.TrimSpace(script.String()) == "" {
		t.Fatalf("%s: empty Verify and apply repair run block", workflow)
	}
	return script.String()
}

// mustRun runs a fixture command offline and fails the test if setup or inspection fails.
func (f ownedPRRepairFixture) mustRun(t *testing.T, dir, name string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), name, args...)
	cmd.Dir = dir
	cmd.Env = f.env
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v in %s: %v\n%s", name, args, dir, err, output)
	}
	return string(output)
}

// remoteGit inspects the bare fixture repository rather than the runner checkout.
func (f ownedPRRepairFixture) remoteGit(t *testing.T, args ...string) string {
	t.Helper()
	return f.mustRun(t, f.root, "git", append([]string{"--git-dir", f.remote}, args...)...)
}

// rebuildPatch writes the rebuild fixes into the seed checkout and returns their diff against main.
func (f ownedPRRepairFixture) rebuildPatch(t *testing.T) string {
	t.Helper()
	nativeCLIWrite(t, filepath.Join(f.seed, repairManifest), repairMergedManifest, 0600)
	nativeCLIWrite(t, filepath.Join(f.seed, repairMakefile), repairFixedMakefile, 0600)
	nativeCLIWrite(t, filepath.Join(f.seed, repairGenerated), repairFixedModels, 0600)
	return f.mustRun(t, f.seed, "git", "diff", "--", repairManifest, repairMakefile, repairGenerated)
}

// attemptRepair executes the workflow script in a clean local checkout and reports its output and error. The safe
// output declares the digest of digestOf, and stage decides what ends up at the artifact path.
func (f ownedPRRepairFixture) attemptRepair(t *testing.T, base, digestOf string, stage func(t *testing.T, path string)) (string, error) {
	t.Helper()
	runDir := t.TempDir()
	runner := filepath.Join(runDir, "runner")
	f.mustRun(t, runDir, "git", "clone", "--branch", "main", f.remote, runner)
	envelope := map[string][]map[string]string{"items": {{
		"type":                "repair_owned_pr",
		"pull_request_number": "42",
		"expected_head_sha":   f.oldHead,
		"patch_sha256":        fmt.Sprintf("%x", sha256.Sum256([]byte(digestOf))),
	}}}
	if base != "" {
		envelope["items"][0]["expected_base_sha"] = base
	}
	payload, err := json.Marshal(envelope)
	if err != nil {
		t.Fatalf("marshal repair safe output: %v", err)
	}
	outputPath := filepath.Join(runDir, "agent-output.json")
	nativeCLIWrite(t, outputPath, string(payload), 0600)
	// The default depctl stub is written before staging so a test's own guard can override it.
	nativeCLIWrite(t, filepath.Join(runDir, "depctl"), repairDepctlStub, 0700)
	stage(t, filepath.Join(runDir, "aw-owned-pr-repair.patch"))
	unexpectedGH := filepath.Join(runDir, "unexpected-gh")
	cmd := exec.CommandContext(t.Context(), "bash", "-c", f.step)
	cmd.Dir = runner
	cmd.Env = append(f.env, "GH_AW_AGENT_OUTPUT="+outputPath, "RUNNER_TEMP="+runDir,
		"GH_TOKEN=test-token", "REPO=Azure/ARO-HCP", "TEST_REMOTE="+f.remote, "TEST_UNEXPECTED_GH="+unexpectedGH)
	output, err := cmd.CombinedOutput()
	if unexpected, readErr := os.ReadFile(unexpectedGH); !errors.Is(readErr, os.ErrNotExist) {
		t.Fatalf("repair exceeded the GitHub stub boundary (read error: %v): %s\n%s", readErr, unexpected, output)
	}
	return string(output), err
}

// runRepair stages the patch as the artifact the digest names and checks the outcome of the workflow script.
func (f ownedPRRepairFixture) runRepair(t *testing.T, base, patch, wantFailure string) {
	t.Helper()
	output, err := f.attemptRepair(t, base, patch, func(t *testing.T, path string) { nativeCLIWrite(t, path, patch, 0600) })
	if wantFailure != "" {
		var exitError *exec.ExitError
		if !errors.As(err, &exitError) || !strings.Contains(output, wantFailure) {
			t.Fatalf("repair: want failure containing %q, got %v\n%s", wantFailure, err, output)
		}
		return
	}
	if err != nil {
		t.Fatalf("repair: %v\n%s", err, output)
	}
}

// TestOwnedPRRepairRejectsUnsafeArtifact requires the integrity checks to stop an artifact before it is applied.
// The staged patch is the one the rebuild test applies, so it would succeed if its check were missing.
func TestOwnedPRRepairRejectsUnsafeArtifact(t *testing.T) {
	const wantUnsafe = "Repair patch must be a nonempty regular file no larger than 2 MiB"
	tests := []struct {
		name     string
		declared func(patch string) string
		stage    func(t *testing.T, path, patch string)
		want     string
	}{
		{
			name:     "digest of a different patch",
			declared: func(patch string) string { return patch + "# another repair\n" },
			stage:    func(t *testing.T, path, patch string) { nativeCLIWrite(t, path, patch, 0600) },
		},
		{
			name:     "raw NUL with a matching digest",
			declared: func(patch string) string { return patch + "\x00" },
			stage:    func(t *testing.T, path, patch string) { nativeCLIWrite(t, path, patch+"\x00", 0600) },
			want:     "Repair patch cannot contain NUL bytes",
		},
		{
			name:  "missing artifact",
			stage: func(*testing.T, string, string) {},
			want:  wantUnsafe,
		},
		{
			name:  "empty artifact",
			stage: func(t *testing.T, path, _ string) { nativeCLIWrite(t, path, "", 0600) },
			want:  wantUnsafe,
		},
		{
			name: "symlinked artifact",
			stage: func(t *testing.T, path, patch string) {
				target := filepath.Join(filepath.Dir(path), "real.patch")
				nativeCLIWrite(t, target, patch, 0600)
				if err := os.Symlink(target, path); err != nil {
					t.Fatalf("symlink artifact: %v", err)
				}
			},
			want: wantUnsafe,
		},
		{
			name: "artifact over the size limit",
			stage: func(t *testing.T, path, _ string) {
				nativeCLIWrite(t, path, strings.Repeat("x", repairMaxBytes+1), 0600)
			},
			want: wantUnsafe,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newOwnedPRRepairFixture(t)
			patch := f.rebuildPatch(t)
			declared := patch
			if tc.declared != nil {
				declared = tc.declared(patch)
			}
			output, err := f.attemptRepair(t, f.base, declared, func(t *testing.T, path string) { tc.stage(t, path, patch) })
			var exitError *exec.ExitError
			if !errors.As(err, &exitError) || !strings.Contains(output, tc.want) {
				t.Fatalf("repair: want failure containing %q, got %v\n%s", tc.want, err, output)
			}
			if got := strings.TrimSpace(f.remoteGit(t, "rev-parse", repairBranch)); got != f.oldHead {
				t.Fatalf("rejected artifact moved branch to %s, want %s", got, f.oldHead)
			}
		})
	}
}

// TestRepairArtifactCheckQuarantinesRejectedPatch runs the generated post-step that keeps a rejected artifact
// out of the unconditional agent artifact upload.
func TestRepairArtifactCheckQuarantinesRejectedPatch(t *testing.T) {
	tests := []struct {
		name           string
		stage          func(t *testing.T, path string)
		wantFailure    bool
		wantQuarantine bool
	}{
		{name: "no artifact", stage: func(*testing.T, string) {}},
		{name: "valid artifact", stage: func(t *testing.T, path string) { nativeCLIWrite(t, path, "diff --git a/x b/x\n", 0600) }},
		{
			name:           "empty artifact",
			stage:          func(t *testing.T, path string) { nativeCLIWrite(t, path, "", 0600) },
			wantFailure:    true,
			wantQuarantine: true,
		},
		{
			name:           "artifact over the size limit",
			stage:          func(t *testing.T, path string) { nativeCLIWrite(t, path, strings.Repeat("x", repairMaxBytes+1), 0600) },
			wantFailure:    true,
			wantQuarantine: true,
		},
		{
			name: "symlinked artifact",
			stage: func(t *testing.T, path string) {
				nativeCLIWrite(t, filepath.Join(filepath.Dir(path), "real.patch"), "diff --git a/x b/x\n", 0600)
				if err := os.Symlink(filepath.Join(filepath.Dir(path), "real.patch"), path); err != nil {
					t.Fatalf("symlink artifact: %v", err)
				}
			},
			wantFailure:    true,
			wantQuarantine: true,
		},
		{
			name: "directory instead of a file",
			stage: func(t *testing.T, path string) {
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatalf("create directory artifact: %v", err)
				}
			},
			wantFailure:    true,
			wantQuarantine: true,
		},
	}
	script := compiledRepairArtifactCheck(t)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "aw-owned-pr-repair.patch")
			tc.stage(t, path)
			cmd := exec.CommandContext(t.Context(), "bash", "-c", strings.ReplaceAll(script, repairArtifactPath, path))
			cmd.Env = append(os.Environ(), "RUNNER_TEMP="+dir)
			output, err := cmd.CombinedOutput()
			var exitError *exec.ExitError
			if failed := errors.As(err, &exitError); failed != tc.wantFailure || (err != nil && !failed) {
				t.Fatalf("check: failure = %v (%v), want %v\n%s", failed, err, tc.wantFailure, output)
			}
			_, statErr := os.Lstat(path)
			if tc.wantQuarantine {
				if !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("rejected artifact is still at the upload path (stat error: %v)", statErr)
				}
				if quarantined, _ := filepath.Glob(filepath.Join(dir, "rejected-repair.*", "patch")); len(quarantined) != 1 {
					t.Fatalf("want one quarantined artifact, found %v", quarantined)
				}
				return
			}
			if tc.name == "valid artifact" && statErr != nil {
				t.Fatalf("valid artifact was removed: %v", statErr)
			}
		})
	}
}

// repairArtifactPath is where the generated workflow stages the repair artifact on the runner.
const repairArtifactPath = "/tmp/gh-aw/aw-owned-pr-repair.patch"

// compiledRepairArtifactCheck extracts the script of the generated step that checks the artifact after the agent
// job, and requires the step to run after earlier failures.
func compiledRepairArtifactCheck(t *testing.T) string {
	t.Helper()
	const workflow = "../../.github/workflows/dependabot-remediation.lock.yml"
	data, err := os.ReadFile(workflow)
	if err != nil {
		t.Fatalf("read compiled repair workflow: %v", err)
	}
	const step = "\n      - if: always()\n        name: Check repair artifact\n        run: "
	_, after, found := strings.Cut(string(data), step)
	if !found {
		t.Fatalf("%s: missing always-run Check repair artifact step", workflow)
	}
	line, _, _ := strings.Cut(after, "\n")
	var script string
	if err := json.Unmarshal([]byte(line), &script); err != nil {
		t.Fatalf("%s: decode Check repair artifact script: %v", workflow, err)
	}
	if !strings.Contains(script, repairArtifactPath) {
		t.Fatalf("%s: Check repair artifact no longer reads %s", workflow, repairArtifactPath)
	}
	return script
}
