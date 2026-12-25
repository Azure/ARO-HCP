Load ../../CLAUDE.md and README.md in this directory for full context and policy.

## What this tool is

`tooling/component-updater` (`component-updater`) is a **shared** CLI for
discovering and optionally bumping version fields in ARO-HCP configuration
(for istio, `config/config.yaml` and `config/config-dev-ci.yaml`).
It is **not** an Istio-only tool: components are entries in
`tooling/component-updater/config.yaml`, each with a `provider`, and the
updater resolves providers per component.

**Wired today:** only `istio-mesh-revision` (`provider: azure-istio`).
**Not wired yet:** AKS, Grafana, and other providers (add via `providers.New` +
config validation — see README “Extending to other components”).

The tool does not deploy clusters. `check` and `update` push nothing and
open no PRs; `release` pushes one rolling branch per component and opens one
owned pull request (see the release procedure below).

## Shared bump procedure (any component)

### Prerequisites

- Homebrew Go (avoid a broken `GOROOT=/usr/local/go`)
- GNU Make 4.x on `PATH` (macOS: `brew install make` + gnubin)
- `az login` to a tenant that can read mesh catalogs (when the provider needs
  Azure discovery)
- `export AZURE_TOKEN_CREDENTIALS=dev`
- Optional: `AZURE_SUBSCRIPTION_ID` / `--subscription-id` only when the
  credential can see more than one Enabled subscription (otherwise the tool
  auto-selects the sole one)

### Local commands

```bash
cd tooling/component-updater
export AZURE_TOKEN_CREDENTIALS=dev

# Replace <component> with a key from config.yaml (today: istio-mesh-revision)
go run . check --config config.yaml --component <component> --timeout 5m
go run . update --config config.yaml --component <component> --timeout 5m
```

`update` always materializes after a successful source edit: a source bump
without its rendered artifacts is a half-written state. Use `check` to inspect
a prospective bump without writing anything.

Repo-root: `make component-updater-check` / `make component-updater-update`
with `COMPONENT` (and `SUBSCRIPTION_ID` only if auto-discovery is ambiguous).

### After a successful bump

Commit together: `config/config.yaml`, `config/config-dev-ci.yaml`,
`config/rendered/**`, and Helm fixtures. A tooling-only change (no version
bump) does not need rendered config churn. The dev-ci target is what
opstool's IstioUpgrade step reads, and its edit triggers the dev-ci
postsubmit that rolls out opstool.

Both Istio targets must stay in lockstep: a manual bump of only one makes
the next run fail with `targets disagree` until the other is reconciled.

### Pause / manual override (any component)

1. Set `paused: true` on that component in `tooling/component-updater/config.yaml`.
2. Edit every target field by hand to the same validated value.
3. `make -C config materialize` and ship via the normal pipeline.
4. Clear `paused` when automatic bumps should resume.

`check` still works while paused. Pausing does not close an open release PR —
close or `/hold` it.

### Pinned constraint versions (any component using `constraintVersions`)

`constraintVersions` lists values this repo cannot read (for Istio: AKS
versions pinned by the sdp-pipelines overlay in INT/STG/PROD). It is maintained
by hand, so it can drift:

- Update the list **in the same change** as the overlay pin it mirrors.
- Stale entries fail closed instead of lingering: an entry equal to the live
  value (overlay caught up with the in-repo default) is rejected at discovery,
  and discovery fails when the current version no longer supports a pinned
  entry (the pinned environment cannot still be running it).
- The one drift the tool cannot detect: the overlay moved but the pinned entry
  is still independently plausible. When touching either side, verify both.

## Istio-only rules (`istio-mesh-revision`)

These apply to the Istio provider / mesh revision component, not to the shared
CLI design:

- Keep `locations: [all]` for `update`. Do not hand-maintain a region list —
  it goes stale and can authorize an unsafe **shared** `svc.istio.versions` bump.
- Do not treat a regional `check` as permission to bump the shared default.
- `constraintVersionPath` reads against the first target's file (`config/config.yaml`).
- Do not config-downgrade below the highest revision already installed on a
  cluster control plane (`docs/istio.md`); there is no supported downgrade path.
- If Helm left `istio-shared-configmap-<bad-revision>` in `aks-istio-system`
  after `istio-upgrade` skipped that revision: converge config to a validated
  current/forward revision, re-run, then delete the orphaned ConfigMap manually.

## Release procedure (`release`)

`release` publishes one component's bump as its own pull request through the
shared `tooling/github` publication library. It verifies a clean checkout at
the base commit, discovers the update, materializes, then commits and
publishes (run it from a checkout of `main`; `--base-commit` must be reachable
from the fetched base tip):

```bash
cd tooling/component-updater
export AZURE_TOKEN_CREDENTIALS=dev
./component-updater release \
  --config config.yaml \
  --component istio-mesh-revision \
  --repo ../.. \
  --base main \
  --base-commit "$(git rev-parse HEAD)" \
  --dry-run
```

Rules:

- Exactly one component per release; the branch (`bot/component-updater-<component>`), marker and title derive from it.
- A held proposal (do-not-merge label) is left for a human; the run reports it instead of publishing.
- Any change outside the allowed paths (the updater config, `config/**`, Helm fixtures) aborts before the commit.
- `--dry-run` commits locally (moving HEAD — use a detached checkout or temp worktree) and stops: it still authenticates to Azure for discovery, but never authenticates to GitHub and publishes nothing. Real publication needs `--token-file` or both `--app-id-file` and `--app-key-file`.
- The run refuses a dirty checkout, untracked files outside the component outputs, or a HEAD that is not exactly `--base-commit`; untracked leftovers under `config/` and the Helm fixture paths are removed: run from a clean checkout, like imgctl release.
- The pull request URL prints on stdout; the JSON report lands in `--artifact-dir`.
- A run reads the configuration at `--base-commit`, so a pause landed on `main` after that commit is not seen by that run (in Prow the base commit is the tip at job start).
- Do not push commits to the bot branch: the next run force-overwrites them. `/hold` the PR and fix in a separate PR.
- A retest budget exhausted on a failing head prints `component <name> needs attention: <PR URL>`; a paused component logs `component <name> is paused` to stderr.
- A blocked discovery (candidate found but a region refuses it, e.g. an AKS pin in sdp-pipelines) prints `component <name> is blocked: ...` on stdout and sets `"blocked": true` in the report; the Prow job posts the line to Slack so the deferral cannot pass silently.

## Extending providers

Register in `internal/providers/factory.go` (`providers.New`) and add
provider-specific required fields in `config.validateComponent`. Keep each
provider’s safety policy inside that provider. Shared API:
`Check(ctx, CheckRequest)` — providers ignore unused request fields.
