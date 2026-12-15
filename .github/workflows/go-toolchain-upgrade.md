---
name: "Deps & Tools: Update Go Toolchain"
on:
  workflow_dispatch:
  schedule: daily
  needs: [upgrade]
if: ${{ !cancelled() && github.repository == 'Azure/ARO-HCP' && github.ref == format('refs/heads/{0}', github.event.repository.default_branch) }}
permissions:
  contents: read
  pull-requests: read
  actions: read
  copilot-requests: write
engine: copilot
model: sonnet
concurrency:
  group: go-toolchain-upgrade
  cancel-in-progress: false
tools:
  github:
    read-only: true
    toolsets: [actions]
network:
  allowed: [defaults, go]
safe-outputs:
  # The shared agentic workflow alert tracks failures without opening per-run issues.
  create-issue: false
  report-failure-as-issue: false
  report-failed-jobs: false
  report-missing-data:
    create-issue: false
  report-missing-tool:
    create-issue: false
  report-incomplete:
    create-issue: false
  threat-detection:
    continue-on-error: false
    report-as-issue: false
  noop:
    report-as-issue: false
jobs:
  agent:
    if: ${{ !cancelled() && (needs.upgrade.result == 'failure' || needs.upgrade.result == 'success') }}
  upgrade:
    name: Prepare and publish a Go patch
    needs: []
    runs-on: ubuntu-latest
    timeout-minutes: 90
    if: github.repository == 'Azure/ARO-HCP' && github.ref == format('refs/heads/{0}', github.event.repository.default_branch)
    permissions:
      checks: read
      statuses: read
      contents: read
      pull-requests: read
    env:
      GOTOOLCHAIN: local
    steps:
    - name: Checkout trusted default branch
      uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1
      with:
        fetch-depth: 0
        persist-credentials: false
    - name: Set up current Go
      uses: actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5  # v7.1.0
      with:
        go-version-file: go.work
        cache: false
    - name: Build trusted depctl
      run: make -C tooling/depctl build BINARY="$RUNNER_TEMP/depctl"
    - name: Select the Go patch and check the promoted Prow builder
      id: plan
      env:
        GH_TOKEN: ${{ github.token }}
      run: |
        set -euo pipefail
        "$RUNNER_TEMP/depctl" toolchain plan > "$RUNNER_TEMP/go-toolchain-plan.json"
        jq -r '"status=\(.status)\ntarget=\(.target // "")\nbase=\(.base_sha)\nmaintain=\(.status == "blocked" and .builder != null and (.overlapping_prs | length) == 1)"' "$RUNNER_TEMP/go-toolchain-plan.json" >> "$GITHUB_OUTPUT"
        jq -r '.reason' "$RUNNER_TEMP/go-toolchain-plan.json" >> "$GITHUB_STEP_SUMMARY"
        jq -r '.builder | select(. != null) | "Published Prow compiler: \(.version) (build \(.build_id))"' "$RUNNER_TEMP/go-toolchain-plan.json" >> "$GITHUB_STEP_SUMMARY"
    - name: Set up the exact target Go compiler
      if: steps.plan.outputs.status == 'ready'
      uses: actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5  # v7.1.0
      with:
        go-version: ${{ steps.plan.outputs.target }}
        cache: false
    - name: Prepare and commit the candidate
      if: steps.plan.outputs.status == 'ready'
      env:
        BASE: ${{ steps.plan.outputs.base }}
        TARGET: ${{ steps.plan.outputs.target }}
      run: |
        set -euo pipefail
        "$RUNNER_TEMP/depctl" toolchain prepare --base "$BASE" --target "$TARGET"
        git -c user.name='aro-hcp-robot[bot]' -c user.email='aro-hcp-robot[bot]@users.noreply.github.com' commit -am "fix(toolchain): bump Go to $TARGET"
    - name: Recheck publication readiness
      id: recheck
      if: steps.plan.outputs.status == 'ready'
      env:
        GH_TOKEN: ${{ github.token }}
      run: '"$RUNNER_TEMP/depctl" toolchain recheck --plan "$RUNNER_TEMP/go-toolchain-plan.json" >> "$GITHUB_OUTPUT"'
    - name: Mint the scoped publication token
      id: writer
      if: steps.recheck.outputs.ready == 'true' || steps.plan.outputs.maintain == 'true'
      uses: actions/create-github-app-token@f418cff399f7aef4c2f0ad47e25ca7a6abbdd6fc  # v3.4.0
      with:
        client-id: ${{ secrets.DEPENDABOT_APP_CLIENT_ID }}
        private-key: ${{ secrets.DEPENDABOT_APP_PRIVATE_KEY }}
        repositories: ${{ github.event.repository.name }}
        permission-contents: write
        permission-pull-requests: write
    - name: Publish or update the Go bump PR
      if: steps.recheck.outputs.ready == 'true' || steps.plan.outputs.maintain == 'true'
      env:
        GH_TOKEN: ${{ steps.writer.outputs.token }}
        CI_TOKEN: ${{ github.token }}
      run: '"$RUNNER_TEMP/depctl" toolchain publish --plan "$RUNNER_TEMP/go-toolchain-plan.json"'
    - name: Upload readiness evidence
      if: always()
      uses: actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9
      with:
        name: go-toolchain-readiness
        path: ${{ runner.temp }}/go-toolchain-plan.json
        if-no-files-found: ignore
---

# Explain Go toolchain upgrade outcomes

The trusted upgrade job waits for evidence from the published Prow builder before
opening or maintaining a Go patch PR. It may retry jobs that failed because the
builder was too old. Prow checks the bump and Tide gates the merge. Do not
change the checkout, request reviewers, or publish anything from the agent.
Summarize the observed job outcome with `noop`. Never report a blocked or
failed upgrade as published.
