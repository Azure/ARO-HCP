#!/usr/bin/env bash
# Copyright 2026 Microsoft Corporation
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Self-test for verify-supply-chain.sh. Builds throwaway git repositories in
# a temp directory, runs the check against each, and asserts the expected
# rule (or clean exit). Not wired into CI; run it after editing the check:
#
#   ./hack/verify-supply-chain/test.sh

set -uo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
checker="$here/verify-supply-chain.sh"
fails=0

# expect <description> <repo> <expected-exit> [expected-rule]
expect() {
    local desc=$1 repo=$2 want_code=$3 want_rule=${4:-}
    local out code
    out=$("$checker" "$repo" 2>&1)
    code=$?
    if ((code != want_code)); then
        echo "FAIL: $desc: exit $code, wanted $want_code" >&2
        echo "$out" | sed 's/^/    /' >&2
        fails=$((fails + 1))
        return
    fi
    if [[ -n $want_rule && $out != *"($want_rule)"* ]]; then
        echo "FAIL: $desc: output missing rule $want_rule" >&2
        echo "$out" | sed 's/^/    /' >&2
        fails=$((fails + 1))
        return
    fi
    echo "ok: $desc"
}

# new_repo -- an empty git repo with a stable identity. Fixes reuse the
# checker's real allowlist paths so approvals behave as in production.
new_repo() {
    local repo
    repo=$(mktemp -d)
    git -C "$repo" init -q
    git -C "$repo" config user.email test@example.com
    git -C "$repo" config user.name test
    echo "$repo"
}

# add_file <repo> <path> [content]
add_file() {
    local repo=$1 fpath=$2 content=${3:-x}
    mkdir -p "$repo/$(dirname "$fpath")"
    printf '%s\n' "$content" >"$repo/$fpath"
    git -C "$repo" add "$fpath"
}

# add_symlink <repo> <link-path> <target>
add_symlink() {
    local repo=$1 link=$2 target=$3
    mkdir -p "$repo/$(dirname "$link")"
    ln -s "$target" "$repo/$link"
    git -C "$repo" add "$link"
}

# add_gitlink <repo> <path> -- a submodule-style index entry, no clone.
add_gitlink() {
    local repo=$1 fpath=$2
    git -C "$repo" update-index --add --cacheinfo 160000,0000000000000000000000000000000000000001,"$fpath"
}

# commit <repo>
commit() {
    git -C "$1" commit -qm fixture
}

APPROVED_SKILL=".claude/skills/bootstrap-api-version/SKILL.md"
APPROVED_AGENT=".github/agents/agentic-workflows.agent.md"

# add_all_approved <repo> -- stage every allowlist path. The checker treats
# an allowlist entry that tracks nothing as stale, so a fixture meant to pass
# must carry the whole allowlist.
add_all_approved() {
    local repo=$1 p
    for p in "$APPROVED_SKILL" "$APPROVED_AGENT" \
        .claude/OWNERS \
        .claude/skills/pr-standards/SKILL.md \
        .github/instructions/e2e.instructions.md \
        .github/skills/agentic-workflows/SKILL.md; do
        add_file "$repo" "$p"
    done
}

main() {
    local repo

    # Clean repository: ordinary code passes.
    repo=$(new_repo); add_all_approved "$repo"; add_file "$repo" frontend/main.go; commit "$repo"
    expect "clean repo passes" "$repo" 0

    # Unlisted config in .claude/ at the root.
    repo=$(new_repo); add_file "$repo" .claude/settings.json '{"hooks": {}}'; commit "$repo"
    expect ".claude/settings.json -> unlisted-config" "$repo" 1 unlisted-config

    # Unlisted config at depth, and case-insensitive location match.
    repo=$(new_repo); add_file "$repo" frontend/.cursor/rules.json; commit "$repo"
    expect "nested .cursor/ -> unlisted-config" "$repo" 1 unlisted-config
    repo=$(new_repo); add_file "$repo" .Claude/settings.json; commit "$repo"
    expect ".Claude/ cannot hide via case" "$repo" 1 unlisted-config

    # Regression: read-based segment splitting stopped at an embedded
    # newline, so a tracked path with a newline in an earlier component
    # lost every later segment -- including the .claude/ one.
    repo=$(new_repo)
    newline_path=$(printf 'service\n/.claude/settings.json')
    mkdir -p "$repo/${newline_path%/*}"
    printf 'x\n' >"$repo/$newline_path"
    git -C "$repo" add -A
    expect "newline inside path cannot hide .claude/" "$repo" 1 unlisted-config

    # Segment match is whole-path-element: notclaude/ and .claude.bak are not
    # configuration locations.
    repo=$(new_repo); add_all_approved "$repo"; add_file "$repo" notclaude/settings.json; add_file "$repo" a/.claude.bak/f; commit "$repo"
    expect "near-miss segment names pass" "$repo" 0

    # Approvals: the exact path passes; a case near-miss does not inherit it.
    repo=$(new_repo); add_all_approved "$repo"; commit "$repo"
    expect "allowlisted skill passes" "$repo" 0
    repo=$(new_repo); add_file "$repo" .claude/OWNERS; add_file "$repo" ".claude/owners"; commit "$repo"
    expect "case near-miss of approved path -> unlisted-config" "$repo" 1 unlisted-config

    # .github agent subtrees are covered by default-deny; the rest of .github
    # (including workflows) is not.
    repo=$(new_repo); add_file "$repo" .github/agents/evil.agent.md; add_file "$repo" .github/workflows/ci.yml; commit "$repo"
    expect ".github/agents/ unlisted; workflows untouched" "$repo" 1 unlisted-config
    repo=$(new_repo); add_all_approved "$repo"; commit "$repo"
    expect "allowlisted .github/agents file passes" "$repo" 0

    # Prefix is segment-bounded: .github/agentsfoo/ is not a location.
    repo=$(new_repo); add_all_approved "$repo"; add_file "$repo" .github/agentsfoo/x.md; commit "$repo"
    expect ".github/agentsfoo/ is not a location" "$repo" 0

    # Location-independent rules, by basename and extension at any path.
    repo=$(new_repo); add_file "$repo" mcp.json; commit "$repo"
    expect "root mcp.json -> agent-settings" "$repo" 1 agent-settings
    repo=$(new_repo); add_file "$repo" docs/.mcp.json; commit "$repo"
    expect "nested .mcp.json -> agent-settings" "$repo" 1 agent-settings
    repo=$(new_repo); add_file "$repo" my.code-workspace; commit "$repo"
    expect "*.code-workspace -> editor-config" "$repo" 1 editor-config

    # Aliases: a symlink is not a real file, wherever it sits in a location...
    repo=$(new_repo); add_file "$repo" target.json y
    mkdir -p "$repo/frontend"
    ln -s ../target.json "$repo/frontend/.claude"
    git -C "$repo" add frontend/.claude; commit "$repo"
    expect "symlink at frontend/.claude -> config-not-a-file" "$repo" 1 config-not-a-file

    # ...including AT the prefix location itself (which matches no "prefix/")...
    repo=$(new_repo); add_symlink "$repo" .github/agents /etc; commit "$repo"
    expect "symlink at .github/agents root -> config-not-a-file" "$repo" 1 config-not-a-file

    # ...and at an ANCESTOR: a symlinked .github hides every subtree beneath.
    repo=$(new_repo); add_symlink "$repo" .github /etc; commit "$repo"
    expect "symlink at .github ancestor -> config-not-a-file" "$repo" 1 config-not-a-file

    # Submodule entries are refused the same way.
    repo=$(new_repo); add_file "$repo" README.md; add_gitlink "$repo" .github/agents; commit "$repo"
    expect "gitlink at .github/agents -> config-not-a-file" "$repo" 1 config-not-a-file

    # An allowlist entry that no longer tracks anything is stale.
    repo=$(new_repo); add_file "$repo" README.md; commit "$repo"
    expect "allowlist entry with nothing tracked -> stale-allowlist-entry" "$repo" 1 stale-allowlist-entry

    # Internal error: not a git repo.
    repo=$(mktemp -d)
    expect "non-repo -> exit 2" "$repo" 2

    # Regression: invoked from a subdirectory with no argument, the scan
    # must still cover the whole tree -- git ls-files narrows to the current
    # directory's subtree -- and must not misreport live allowlist entries
    # as stale because it cannot see them.
    repo=$(new_repo)
    add_all_approved "$repo"
    add_file "$repo" .claude/settings.json
    mkdir -p "$repo/subdir"
    commit "$repo"
    out=$(cd "$repo/subdir" && "$checker" 2>&1)
    code=$?
    if ((code != 1)) || [[ $out != *"unlisted-config"* ]] || [[ $out == *stale-allowlist-entry* ]]; then
        echo "FAIL: subdir invocation does not scan the whole tree" >&2
        echo "$out" | sed 's/^/    /' >&2
        fails=$((fails + 1))
    else
        echo "ok: subdir invocation scans the whole tree"
    fi

    if ((fails > 0)); then
        echo "$fails failure(s)" >&2
        exit 1
    fi
    echo "all passed"
}

main "$@"
