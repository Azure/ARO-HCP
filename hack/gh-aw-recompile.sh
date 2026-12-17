#!/usr/bin/env bash

set -euo pipefail

base=${GITHUB_BASE_REF:-main}
repo=${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is required}
bot='aro-hcp-robot[bot]'
title='chore(gh-aw): [auto] upgrade agentic workflows (AROSLSRE-2267)'

repair_generated_agent() {
  local agent=.github/agents/agentic-workflows.agent.md
  local generated=.github/agents/agentic-workflows.md
  local version version_output commit
  if [[ -f $generated ]]; then
    mv "$generated" "$agent"
  fi
  if [[ ! -f $agent ]]; then
    echo "gh-aw did not generate its dispatcher agent." >&2
    exit 1
  fi

  if ! version_output=$(gh aw version 2>&1); then
    echo "gh aw version failed: $version_output" >&2
    exit 1
  fi
  if [[ ! $version_output =~ v[0-9]+\.[0-9]+\.[0-9]+ ]]; then
    echo "Cannot determine installed gh-aw version." >&2
    exit 1
  fi
  version=${BASH_REMATCH[0]}
  commit=$(gh api "repos/github/gh-aw/commits/$version" --jq '.sha')
  [[ $commit =~ ^[0-9a-f]{40}$ ]] || { echo "Cannot pin gh-aw prompts to a commit." >&2; exit 1; }
  sed -E -i "s@raw\.githubusercontent\.com/github/gh-aw/(main|refs/heads/main|[0-9a-f]{40})/@raw.githubusercontent.com/github/gh-aw/$commit/@g" "$agent"
  if grep -Eo 'raw\.githubusercontent\.com/github/gh-aw/(refs/heads/)?[^/]+/' "$agent" |
    grep -Fvx "raw.githubusercontent.com/github/gh-aw/$commit/"; then
    echo "An unpinned gh-aw prompt reference remains in $agent." >&2
    exit 1
  fi
}

check_upgrade_scope() {
  local committed staged
  committed=$(git diff --name-only "origin/$base"...HEAD)
  staged=$(git diff --cached --name-only)
  if { [[ -n $committed ]] && grep -v '^\.github/' <<<"$committed" >/dev/null; } ||
    { [[ -n $staged ]] && grep -v '^\.github/' <<<"$staged" >/dev/null; }; then
    echo "Upgrade changed files outside .github; refusing to publish." >&2
    exit 1
  fi
}

if [[ ${1:-} == --repair-only ]]; then
  repair_generated_agent
  exit 0
fi

prs=$(gh pr list --repo "$repo" --state open --author app/aro-hcp-robot \
  --limit 500 --json number,headRefName,author)
matches=$(jq -c '[.[] | select(
  (.author.login == "app/aro-hcp-robot" or .author.login == "aro-hcp-robot[bot]") and
  (.headRefName | test("^upgrade-agentic-workflows-[a-zA-Z0-9_-]+$"))
)]' <<<"$prs")
count=$(jq 'length' <<<"$matches")
if [[ -n ${EXPECTED_UPGRADE_PR:-} ]] &&
  { (( count != 1 )) || [[ $(jq -r '.[0].number' <<<"$matches") != "$EXPECTED_UPGRADE_PR" ]]; }; then
  echo "The requested upgrade PR is no longer the unique open target." >&2
  exit 1
fi
if (( count > 1 )); then
  echo "More than one open upgrade PR matches; refusing to choose a branch." >&2
  exit 1
fi

if (( count == 1 )); then
  number=$(jq -r '.[0].number' <<<"$matches")
  branch=$(jq -r '.[0].headRefName' <<<"$matches")
  pr=$(gh api "repos/$repo/pulls/$number")
  jq -e --arg bot "$bot" --arg repo "$repo" --arg base "$base" --arg branch "$branch" --arg title "$title" \
    '.state == "open" and .title == $title and .user.login == $bot and .head.repo.full_name == $repo and .head.ref == $branch and .base.ref == $base' <<<"$pr" >/dev/null ||
    { echo "Upgrade PR identity, repository, title, or base does not match." >&2; exit 1; }
  expected_head=${EXPECTED_UPGRADE_HEAD:-$(jq -r '.head.sha' <<<"$pr")}
  if [[ ${1:-} == --select-only ]]; then
    printf '%s %s\n' "$number" "$branch"
    exit 0
  fi
else
  number=''
  branch="upgrade-agentic-workflows-${GITHUB_RUN_ID:?GITHUB_RUN_ID is required}"
  if [[ ${1:-} == --select-only ]]; then
    printf 'new %s\n' "$branch"
    exit 0
  fi
fi

# Preserve the trusted default-branch binary across an untrusted PR checkout.
state=$(mktemp -d)
trap 'rm -rf "$state"' EXIT
trusted_guard="$state/depctl"
cp "$(command -v "${DEPCTL_BINARY:-depctl}")" "$trusted_guard"
chmod 0700 "$trusted_guard"
target_version=${TARGET_GH_AW_VERSION:-}
if [[ -z $target_version ]]; then
  version_output=$(gh aw version 2>&1)
  [[ $version_output =~ v[0-9]+\.[0-9]+\.[0-9]+ ]] ||
    { echo "Cannot determine installed gh-aw version." >&2; exit 1; }
  target_version=${BASH_REMATCH[0]}
fi
[[ $target_version =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] ||
  { echo "Invalid target compiler release." >&2; exit 1; }
ref="origin/$base"
if [[ -n $number ]]; then
  git fetch origin "refs/heads/$branch:refs/remotes/origin/$branch"
  ref="origin/$branch"
  [[ $(git rev-parse "$ref") == "$expected_head" ]] ||
    { echo "Upgrade branch no longer matches the expected head." >&2; exit 1; }
  changed=$(git diff --name-only "origin/$base...$ref")
  if [[ -n $changed ]] && grep -v '^\.github/' <<<"$changed" >/dev/null; then
    echo "Upgrade changed files outside .github; refusing to publish." >&2
    exit 1
  fi
fi
versions=$("$trusted_guard" maintenance compiler-versions --ref "$ref")
artifact_sha=''
if jq -e --arg version "$target_version" 'length == 1 and .[0] == $version' <<<"$versions" >/dev/null; then
  artifact_sha=$(GH_TOKEN="${CI_TOKEN:-}" "$trusted_guard" actions compiler-artifact \
    --ref "$(git rev-parse "$ref")" --output "$state/actions-lock.json")
  if [[ -z $artifact_sha ]]; then
    echo "Compiler $target_version and download-artifact are current; no regeneration or PR mutation."
    exit 0
  fi
fi

if [[ -n $number ]]; then
  "$trusted_guard" maintenance verify-upgrade --repository "$repo" --number "$number" --head "$expected_head" --kind upgrade
  git switch --detach "$ref"
  git switch -c "$branch"
  check_upgrade_scope
  if ! git merge --no-edit "origin/$base"; then
    git merge --abort
    if [[ -n $artifact_sha ]]; then
      echo 'Cannot refresh the artifact pin on a conflicting compiler proposal.' >&2
      exit 1
    fi
    # Retain the reviewed PR history while regenerating from trusted main.
    git merge --no-commit --no-ff -s ours "origin/$base"
    git restore --source="origin/$base" --staged --worktree -- .
  fi
else
  git switch -c "$branch"
fi

if [[ -z $artifact_sha ]]; then
  gh aw upgrade --yes
  repair_generated_agent
  gh aw compile --strict
else
  cache=.github/aw/actions-lock.json
  if ! git diff --quiet "$ref" -- "$cache"; then
    echo 'Compiler cache changed on the base; refusing to overwrite it.' >&2
    exit 1
  fi
  cp "$state/actions-lock.json" "$cache"
  GH_TOKEN="${CI_TOKEN:-}" gh aw compile --strict
fi

make yamlfmt
git add -A
check_upgrade_scope
if [[ -n $artifact_sha ]] && git diff --cached --name-only | grep -Ev '^\.github/(aw/actions-lock\.json|workflows/.*\.lock\.yml)$'; then
  echo 'Artifact refresh changed files outside the compiler cache and generated workflows.' >&2
  exit 1
fi
if [[ -n $artifact_sha ]]; then
  "$trusted_guard" actions compiler-artifact --verify-sha "$artifact_sha" --expected-cache "$state/actions-lock.json"
fi
if git diff --cached --quiet; then
  echo "No upgrade changes."
  # A real merge may already have produced the new compiler content.
  if [[ -z $number || $(git rev-parse HEAD) == "$expected_head" ]]; then
    exit 0
  fi
fi
if ! git diff --cached --quiet; then
  git commit -m "$title"
fi

make verify-yamlfmt
make -C config detect-change
if [[ -n $(git status --porcelain) ]]; then
  echo "Verification left uncommitted changes; refusing to publish." >&2
  exit 1
fi

cat > "$state/pr.md" <<'EOF'
[AROSLSRE-2267](https://redhat.atlassian.net/browse/AROSLSRE-2267)

### What

Refresh the agentic workflow compiler or its download-artifact pin, and regenerate the affected workflows. The recompiler reuses only a uniquely identified aro-hcp-robot upgrade PR and rejects ambiguous or unrelated PRs.

### Why

Scheduled workflows rely on a supported gh-aw release and a current artifact download action. The artifact pin can advance independently of the compiler.

### Testing

The recompiler runs strict workflow compilation, `make verify-yamlfmt` and `make -C config detect-change` before publishing. Required CI and the repository's existing bot merge policy still gate merge.

### Special notes for your reviewer

This PR is generated by aro-hcp-robot and opens ready for review after local validation. Review workflow permissions and the generated safe-output protected-file list, including CHANGELOG.md. It does not bypass repository merge gates.

### PR Checklist

- [x] PR is scoped to a single task (no mixed concerns)
- [x] Title follows Conventional Commits format
- [x] Summary explains the why behind the change
- [x] Linked to relevant ticket/issue
- [ ] Self-reviewed the diff
- [x] Local generated-content checks gate publication
- [ ] CI/CD checks are passing (ignore Tide)
- [ ] All comment threads resolved before merge
EOF

if [[ -n $number ]]; then
  "$trusted_guard" maintenance verify-upgrade --repository "$repo" --number "$number" --head "$expected_head" --kind upgrade
fi
git push origin "HEAD:refs/heads/$branch"
if [[ $(gh api "repos/$repo/git/ref/heads/$branch" --jq '.object.sha') != "$(git rev-parse HEAD)" ]]; then
  echo "Published upgrade head does not match the verified commit." >&2
  exit 1
fi
if [[ -n $number ]]; then
  if [[ -z $artifact_sha ]]; then
    gh pr edit "$number" --repo "$repo" --title "$title" --body-file "$state/pr.md"
    new_head=$(git rev-parse HEAD)
    # New compiler content gets fresh CI without recycling an unchanged-head budget.
    "$trusted_guard" maintenance release-regenerated --repository "$repo" --number "$number" --head "$new_head" --previous-head "$expected_head" --kind upgrade
  fi
else
  printf '\n> Generated by [GitHub Actions workflow run](https://github.com/%s/actions/runs/%s).\n' \
    "$repo" "$GITHUB_RUN_ID" >> "$state/pr.md"
  gh pr create --repo "$repo" --base "$base" --head "$branch" \
    --title "$title" --body-file "$state/pr.md"
fi
