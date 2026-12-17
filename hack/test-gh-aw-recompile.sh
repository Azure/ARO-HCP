#!/usr/bin/env bash

set -euo pipefail

root=$(git rev-parse --show-toplevel)
export DEPCTL_BINARY=${DEPCTL_BINARY:-"$root/tooling/depctl/depctl"}
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cat > "$tmp/gh" <<'EOF'
#!/usr/bin/env bash
case "$1 $2" in
  'pr list') printf '%s\n' "$MOCK_PR_LIST" ;;
  'api repos/Azure/ARO-HCP/pulls/7184') printf '%s\n' "$MOCK_PR_DETAIL" ;;
  'aw version') printf '%s\n' "${MOCK_GH_AW_VERSION:-gh aw version v0.89.21}" >&2; exit "${MOCK_GH_AW_EXIT:-0}" ;;
  'api repos/github/gh-aw/commits/v0.89.21') echo 'c35393777e5604a63721d09512263b1383301d4f' ;;
  'api --method')
    if [[ ${3:-} == GET && ${4:-} == 'repos/actions/download-artifact/tags?per_page=100&page=1' ]]; then
      printf '%s\n' "$MOCK_ARTIFACT_TAGS"
    else
      echo "Unexpected gh invocation: $*" >&2; exit 1
    fi ;;
  *) echo "Unexpected gh invocation: $*" >&2; exit 1 ;;
esac
EOF
chmod +x "$tmp/gh"
export PATH="$tmp:$PATH" GITHUB_REPOSITORY=Azure/ARO-HCP GITHUB_RUN_ID=42 GITHUB_BASE_REF=main
export MOCK_PR_DETAIL='{"state":"open","title":"chore(gh-aw): [auto] upgrade agentic workflows (AROSLSRE-2267)","user":{"login":"aro-hcp-robot[bot]"},"head":{"repo":{"full_name":"Azure/ARO-HCP"},"ref":"upgrade-agentic-workflows-1971"},"base":{"ref":"main"}}'
export MOCK_PR_LIST='[{"number":7184,"headRefName":"upgrade-agentic-workflows-1971","author":{"login":"app/aro-hcp-robot"}}]'
script="$root/hack/gh-aw-recompile.sh"

[[ $(bash "$script" --select-only) == '7184 upgrade-agentic-workflows-1971' ]]
if EXPECTED_UPGRADE_PR=7185 bash "$script" --select-only >/dev/null 2>&1; then
  echo "A different requested upgrade PR must not be selected." >&2
  exit 1
fi
MOCK_PR_LIST='[]'
export MOCK_PR_LIST
[[ $(bash "$script" --select-only) == 'new upgrade-agentic-workflows-42' ]]
if EXPECTED_UPGRADE_PR=7184 bash "$script" --select-only >/dev/null 2>&1; then
  echo "A missing requested upgrade PR must not be replaced." >&2
  exit 1
fi

MOCK_PR_LIST='[{"number":7184,"headRefName":"upgrade-agentic-workflows-1971","author":{"login":"someone-else"}},{"number":7183,"headRefName":"fix-something","author":{"login":"app/aro-hcp-robot"}}]'
export MOCK_PR_LIST
[[ $(bash "$script" --select-only) == 'new upgrade-agentic-workflows-42' ]]

MOCK_PR_LIST='[{"number":7184,"headRefName":"upgrade-agentic-workflows-1971","author":{"login":"app/aro-hcp-robot"}},{"number":7183,"headRefName":"upgrade-agentic-workflows-1972","author":{"login":"app/aro-hcp-robot"}}]'
export MOCK_PR_LIST
if bash "$script" --select-only > /dev/null 2>&1; then
  echo "Multiple matching PRs must be rejected." >&2
  exit 1
fi

MOCK_PR_LIST='[{"number":7184,"headRefName":"upgrade-agentic-workflows-1971","author":{"login":"app/aro-hcp-robot"}}]'
MOCK_PR_DETAIL='{"state":"open","title":"chore(gh-aw): [auto] upgrade agentic workflows (AROSLSRE-2267)","user":{"login":"aro-hcp-robot[bot]"},"head":{"repo":{"full_name":"someone-else/ARO-HCP"},"ref":"upgrade-agentic-workflows-1971"},"base":{"ref":"main"}}'
export MOCK_PR_LIST MOCK_PR_DETAIL
if bash "$script" --select-only > /dev/null 2>&1; then
  echo "A fork PR must be rejected." >&2
  exit 1
fi

MOCK_PR_DETAIL='{"state":"open","title":"chore(gh-aw): [auto] upgrade agentic workflows (AROSLSRE-2267)","user":{"login":"aro-hcp-robot[bot]"},"head":{"repo":{"full_name":"Azure/ARO-HCP"},"ref":"upgrade-agentic-workflows-1971"},"base":{"ref":"main"}}'
export MOCK_PR_DETAIL
git init -q --bare "$tmp/origin.git"
git init -q -b main "$tmp/reuse"
git -C "$tmp/reuse" config user.name 'Test'
git -C "$tmp/reuse" config user.email 'test@example.com'
git -C "$tmp/reuse" remote add origin "$tmp/origin.git"
printf 'base\n' > "$tmp/reuse/README.md"
git -C "$tmp/reuse" add README.md
git -C "$tmp/reuse" commit -qm 'Base'
git -C "$tmp/reuse" push -q origin main
git -C "$tmp/reuse" switch -q -c upgrade-agentic-workflows-1971
printf 'unrelated\n' > "$tmp/reuse/unrelated.txt"
git -C "$tmp/reuse" add unrelated.txt
git -C "$tmp/reuse" commit -qm 'Out-of-scope bot change'
git -C "$tmp/reuse" push -q origin upgrade-agentic-workflows-1971
git -C "$tmp/reuse" switch -q main
git -C "$tmp/reuse" branch -D upgrade-agentic-workflows-1971 > /dev/null
export EXPECTED_UPGRADE_HEAD
EXPECTED_UPGRADE_HEAD=$(git -C "$tmp/reuse" rev-parse origin/upgrade-agentic-workflows-1971)
if (cd "$tmp/reuse" && bash "$script") > "$tmp/reuse.log" 2>&1; then
  echo "Existing bot PR changes outside .github must be rejected." >&2
  exit 1
fi
if ! grep -q 'Upgrade changed files outside .github' "$tmp/reuse.log"; then
  cat "$tmp/reuse.log" >&2
  exit 1
fi

# Current metadata means no checkout, upgrade, compilation, push, PR or comment.
# The gh mock rejects every mutation, so either no-op case fails if one is attempted.
git init -q --bare "$tmp/noop-origin.git"
git init -q -b main "$tmp/noop"
git -C "$tmp/noop" config user.name Test
git -C "$tmp/noop" config user.email test@example.com
git -C "$tmp/noop" remote add origin "$tmp/noop-origin.git"
mkdir -p "$tmp/noop/.github/workflows"
artifact=9000827ccba6bdab643e8b6fd33ac0654aef8333
export MOCK_ARTIFACT_TAGS='[{"name":"v8.0.2","commit":{"sha":"'"$artifact"'"}}]'
printf '%s\n' '# gh-aw-metadata: {"compiler_version":"v0.89.21"}' "        uses: actions/download-artifact@$artifact # v8.0.2" \
  > "$tmp/noop/.github/workflows/gh-aw-recompile.lock.yml"
git -C "$tmp/noop" add .
git -C "$tmp/noop" commit -qm 'Current compiler'
git -C "$tmp/noop" push -q origin main
(
  cd "$tmp/noop"
  unset EXPECTED_UPGRADE_HEAD
  export MOCK_PR_LIST='[]'
  bash "$script"
  [[ $(git branch --show-current) == main ]]
  git switch -q -c upgrade-agentic-workflows-1971
  git push -q origin upgrade-agentic-workflows-1971
  git switch -q main
  git branch -D upgrade-agentic-workflows-1971 > /dev/null
  export MOCK_PR_LIST='[{"number":7184,"headRefName":"upgrade-agentic-workflows-1971","author":{"login":"app/aro-hcp-robot"}}]'
  export EXPECTED_UPGRADE_HEAD
  EXPECTED_UPGRADE_HEAD=$(git rev-parse origin/upgrade-agentic-workflows-1971)
  bash "$script"
  [[ $(git branch --show-current) == main ]]
)

mkdir -p "$tmp/repo/.github/agents"
printf '%s\n' \
  'https://raw.githubusercontent.com/github/gh-aw/main/.github/aw/create-agentic-workflow.md' \
  'https://raw.githubusercontent.com/github/gh-aw/refs/heads/main/.github/aw/debug-agentic-workflow.md' \
  'https://raw.githubusercontent.com/github/gh-aw/0123456789abcdef0123456789abcdef01234567/.github/aw/update-agentic-workflow.md' \
  > "$tmp/repo/.github/agents/agentic-workflows.md"
(
  cd "$tmp/repo"
  if MOCK_GH_AW_VERSION='no release version' bash "$script" --repair-only > "$tmp/version.log" 2>&1; then
    echo "An unparseable gh-aw version must be rejected." >&2
    exit 1
  fi
  grep -q 'Cannot determine installed gh-aw version.' "$tmp/version.log"
  if MOCK_GH_AW_VERSION='not available' MOCK_GH_AW_EXIT=1 \
    bash "$script" --repair-only > "$tmp/version.log" 2>&1; then
    echo "A failing gh-aw version command must be rejected." >&2
    exit 1
  fi
  grep -q 'gh aw version failed: not available' "$tmp/version.log"
  bash "$script" --repair-only
  [[ ! -f .github/agents/agentic-workflows.md ]]
  [[ $(grep -c 'github/gh-aw/c35393777e5604a63721d09512263b1383301d4f/' \
    .github/agents/agentic-workflows.agent.md) == 3 ]]
  if grep -Eq 'github/gh-aw/(main|refs/heads/main|0123456789abcdef0123456789abcdef01234567)/' \
    .github/agents/agentic-workflows.agent.md
  then
    echo "Stale gh-aw prompt reference remains." >&2
    exit 1
  fi
  rm .github/agents/agentic-workflows.agent.md
  if bash "$script" --repair-only >/dev/null 2>&1; then
    echo "Missing agent must be rejected." >&2
    exit 1
  fi
)
echo "gh-aw recompile tests passed"
