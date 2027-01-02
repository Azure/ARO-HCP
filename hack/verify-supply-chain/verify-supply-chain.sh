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

# verify-supply-chain fails if a file tracked by git is agent or editor
# configuration that has not been approved. Exit code is 1 for a violation,
# 2 for an internal error.
#
# Interim supply-chain control for ARO-29001; the long-term replacement is
# platform-provided enforcement (ARO-30554). Deliberately minimal: what it
# enforces and what to do when it fails is documented in
# docs/ci/supply-chain-presubmit.md.
#
# Everything is decided from the git index ("git ls-files --stage"): paths
# and modes, never the working tree, and never the contents of a blob. A
# path is refused for being unapproved, not for what it holds; nothing here
# claims any file is malware.

# Configuration locations: these segments at any depth...
readonly -a CONFIG_SEGMENTS=(.claude .copilot .cursor .vscode)
# ...and these prefixes. The prefixes end in "/" so that .github/agents/
# does not match .github/agentsfoo/. Only .github's agent subtrees, not
# CI configuration under .github/workflows/.
readonly -a CONFIG_PREFIXES=(
    .github/agents/
    .github/skills/
    .github/instructions/
)

# The allowlist. Case-sensitive, exact path only: everything else in a
# configuration location is rejected. Adding or changing an entry is a
# change to a security control -- read the file in full first.
readonly -a ALLOWED_PATHS=(
    .claude/OWNERS
    .claude/skills/bootstrap-api-version/SKILL.md
    .claude/skills/pr-standards/SKILL.md
    .github/agents/agentic-workflows.agent.md
    .github/instructions/e2e.instructions.md
    .github/skills/agentic-workflows/SKILL.md
)

# in_config_location <lowercased-path>: whole-segment match against
# CONFIG_SEGMENTS, or prefix match against CONFIG_PREFIXES.
in_config_location() {
    local p=$1 part segment prefix oldIFS
    local -a parts=()
    # Split on "/" without read: read stops at an embedded newline, so a
    # tracked path like $'x\n/.claude/settings.json' would drop every
    # segment after the newline and bypass this check. Globbing is off for
    # the split so a path containing "*" or "?" is not expanded.
    set -f
    oldIFS=$IFS
    IFS='/'
    parts=($p)
    IFS=$oldIFS
    set +f
    for part in "${parts[@]}"; do
        for segment in "${CONFIG_SEGMENTS[@]}"; do
            [[ $part == "$segment" ]] && return 0
        done
    done
    for prefix in "${CONFIG_PREFIXES[@]}"; do
        [[ $p == "$prefix"* ]] && return 0
    done
    return 1
}

# aliases_config_location <lowercased-path>: an alias (symlink or gitlink) at
# this path would shadow a prefix location. A symlink or submodule AT
# ".github/agents" itself matches no ".github/agents/" prefix -- and git
# records nothing beneath it -- so the root and every ancestor of a prefix
# location must be checked as well as descendants.
aliases_config_location() {
    local p=$1 prefix
    for prefix in "${CONFIG_PREFIXES[@]}"; do
        [[ $prefix == "$p/"* ]] && return 0
    done
    return 1
}

# is_allowed <path>: exact, case-sensitive. The location match above is
# case-insensitive so .Claude/ cannot hide, but a near-miss spelling of an
# approved path must not inherit its approval.
is_allowed() {
    local p=$1 allowed
    for allowed in "${ALLOWED_PATHS[@]}"; do
        [[ $p == "$allowed" ]] && return 0
    done
    return 1
}

findings=()

# entry <rule> <path> <detail>
entry() {
    findings+=("$(printf '%q' "$2") ($1): $3")
}

# scan: read the index and apply every rule. The NUL-separated output of
# "git ls-files --stage -z" goes through a temp file: bash command
# substitution silently drops NUL bytes, which would weld every entry into
# one.
scan() {
    local tmp entry mode rest oid path lower base
    tmp=$(mktemp) || return 2
    if ! git ls-files --stage -z >"$tmp"; then
        rm -f "$tmp"
        return 2
    fi

    local -A seen_paths=()
    while IFS= read -r -d '' entry; do
        [[ -z $entry ]] && continue
        # Format: "<mode> <oid> <stage>\t<path>", NUL-terminated.
        mode=${entry%% *}
        rest=${entry#* }
        oid=${rest%% *}
        rest=${rest#* }   # now "<stage>\t<path>"
        path=${rest#*$'\t'}
        lower=${path,,}
        seen_paths[$path]=1

        # Rule order mirrors impact, not severity: the two rules that apply
        # at any path first, then aliases, then the default-deny allowlist.

        base=${lower##*/}
        if [[ $base == mcp.json || $base == .mcp.json ]]; then
            # The project-scoped form sits at the repository root, outside
            # every configuration location, which is why it is matched by
            # basename at any path.
            entry agent-settings "$path" \
                "MCP server configuration must not be committed"
            continue
        fi
        if [[ $lower == *.code-workspace ]]; then
            # One document carrying all of .vscode/, including tasks that can
            # run on folder open.
            entry editor-config "$path" \
                "editor workspace files can run tasks on folder open and must not be committed"
            continue
        fi

        # A symlink's blob is a target path and a submodule's is a commit we
        # need not have; either can hide a whole configuration subtree that
        # git records nothing under. Never resolve it.
        if [[ $mode != 100644 && $mode != 100755 ]]; then
            if in_config_location "$lower" || aliases_config_location "$lower"; then
                entry config-not-a-file "$path" \
                    "agent and editor configuration paths must be real files; git records mode $mode, which names content this repository does not carry and is not resolved here"
                continue
            fi
        fi

        if in_config_location "$lower" && ! is_allowed "$path"; then
            entry unlisted-config "$path" \
                "not on the reviewed allowlist in hack/verify-supply-chain/verify-supply-chain.sh"
        fi
    done < "$tmp"
    rm -f "$tmp"

    # An allowlist entry whose path is no longer tracked is stale. Failing
    # here keeps the allowlist from drifting after deletions and renames.
    local allowed
    for allowed in "${ALLOWED_PATHS[@]}"; do
        [[ -n ${seen_paths[$allowed]:-} ]] || entry stale-allowlist-entry "$allowed" \
            "approved path is not tracked by git; remove the entry"
    done
    return 0
}

report() {
    local rules=() finding line rule
    echo "ERROR: unreviewed agent or editor configuration found in tracked files." >&2
    echo >&2
    for finding in "${findings[@]}"; do
        echo "  $finding" >&2
    done
    echo >&2
    echo "What to do:" >&2
    for finding in "${findings[@]}"; do
        rule=${finding##*(}
        rule=${rule%%)*}
        local found=0
        for line in "${rules[@]}"; do [[ $line == "$rule" ]] && found=1; done
        if [[ $found == 0 ]]; then
            rules+=("$rule")
            case $rule in
            unlisted-config)
                echo "  unlisted-config: If the file does not belong in the repository, remove it -- agent and editor configuration belongs in your local working copy. If it genuinely does belong (a new shared skill), say so in the PR: confirm it is needed, confirm it cannot execute anything by itself, have a second person read it in full, and add its exact path to ALLOWED_PATHS in hack/verify-supply-chain/verify-supply-chain.sh in the same PR. That edit is a change to a security control and will be reviewed as one." >&2 ;;
            agent-settings | editor-config)
                echo "  $rule: Remove these from the commit. They belong in your local working copy only." >&2 ;;
            config-not-a-file)
                echo "  config-not-a-file: Replace the alias with a real file, or move the content out of the configuration path. Do not resolve it to find out what it points at." >&2 ;;
            stale-allowlist-entry)
                echo "  stale-allowlist-entry: Remove the entry from ALLOWED_PATHS in the same PR." >&2 ;;
            *)
                echo "  $rule: No remediation recorded; see docs/ci/supply-chain-presubmit.md." >&2 ;;
            esac
        fi
    done
    echo >&2
    # Unconditional, and hedged: this check does not read file contents, so
    # it cannot say which file would run anything -- only that none should be
    # opened to find out. Cloning is inert; an agent or editor loading the
    # repository is what runs configuration.
    echo "If one of these is not yours, do not open or run it. Agent and editor" >&2
    echo "configuration can execute when an agent or editor loads the repository," >&2
    echo "which is how a known supply-chain attack worked. Report it to the" >&2
    echo "security team rather than investigating it yourself." >&2
    echo >&2
    echo 'See the "Security self-check" bullet in CONTRIBUTING.md, and' >&2
    echo "docs/ci/supply-chain-presubmit.md." >&2
}

main() {
    local start=${1:-.}
    if ! cd "$start" 2>/dev/null; then
        echo "internal error: cannot enter $start" >&2
        exit 2
    fi
    # Always scan from the repository root: git ls-files lists only the
    # current directory's subtree, so a run from a subdirectory would
    # silently narrow the scan and misreport live allowlist entries as
    # stale, telling the developer to delete them.
    local root
    root=$(git rev-parse --show-toplevel 2>/dev/null) || {
        echo "internal error: $start is not inside a git working tree" >&2
        exit 2
    }
    if ! cd "$root" 2>/dev/null; then
        echo "internal error: cannot enter repository root $root" >&2
        exit 2
    fi
    findings=()
    if ! scan; then
        echo "internal error: git ls-files failed" >&2
        exit 2
    fi
    if ((${#findings[@]} == 0)); then
        exit 0
    fi
    report
    exit 1
}

main "$@"
