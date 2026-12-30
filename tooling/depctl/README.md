# depctl

`depctl` prepares, validates and investigates ARO-HCP dependency and tool
updates locally. It runs the repository's own generators and consumers against an
isolated candidate, so a broken bump is caught before a pull request exists.
Candidate preparation does not publish branches or pull requests. Explicit
`maintenance` commands can post fixed, guarded recovery comments using the
workflow's scoped credentials; they never approve or merge a PR.

This build implements the **tools** profile and shared maintenance policy.
General proposal publication and scheduling require an authorized execution
integration; the engine refuses to publish without an injected writer.

## The problem

Dependency updates were decided in workflow prose and validated after
publication. A bump that broke a repository consumer became a pull request
first, and a held proposal with failing current-head CI was diagnosed from
partial evidence, so the same failure returned on the next attempt. `depctl`
moves the deterministic parts of that loop into code that can be run locally:
discovery, planning, candidate preparation, consumer validation, proposal
packaging and read-only failure investigation.

## The workflow

| Step | Command | What it produces |
| --- | --- | --- |
| Discover pins | `inventory` | one row per upstream family with exact current pins and, when online, the latest release |
| Choose targets | `plan` | exact target versions, base revision, permitted output classes and required consumers |
| Prepare a candidate | `apply` | an isolated worktree, native generation, a committed candidate revision |
| Validate | `verify` | baseline and candidate consumer results with one verdict |
| Package | `proposal` | title, branch, marker, patch and expected remote state, with no authorization |
| All of the above | `run --mode prepare` | the same phases in one invocation, stopping before publication |
| Observe and diagnose | `maintenance inspect`, `evidence prow` | hold and CI evidence, retrieved run artifacts, one diagnosis |
| Exercise without publication | `run --mode simulate` | a full lifecycle against fixture repositories and fake services |

General publication and continuation require injected engine adapters. The
`maintenance` CLI exposes bounded comment actions; native dependency replacements
use the separate guarded `dependabot native publish` command below.

## Commands

Commands that produce a record print it on stdout, or write it to `--output`;
diagnostics go to stderr. Lifecycle records use `schemaVersion: depctl/v1`.
Maintenance assessment, inventory, compiler provenance and snapshot-evidence
commands emit the JSON shapes consumed by the workflows. `guard` rewrites the
safe-output artifact in place, `version` prints provenance text, and
`run --mode simulate` prints its scenario report.

### inventory

```bash
depctl inventory --repo PATH [--profile PROFILE] [--offline] [--revision SHA] [--output FILE]
```

Reads the pinned versions in the working tree: bingo tool modules and
`dev-infrastructure/openshift-ci/versions.mk`. With `--offline=false` it also resolves
the latest stable upstream release, which needs `gh` for GitHub releases and `go`
for modules.

```bash
depctl inventory --repo . --offline --output inventory.json
```

Refuses a `--revision` that is not the checked-out revision, because pins are
read from the working tree, not from an arbitrary Git object. A failed lookup is
recorded as an incomplete inventory; it is never reported as current.

### plan

```bash
depctl plan --input inventory.json [--profile PROFILE] --target FAMILY=VERSION... [--output FILE]
```

Turns an inventory plus explicit targets into a plan: exact versions, the base
revision, the permitted edit kinds and the fixed consumer IDs. Planning performs
no install, generation or write.

```bash
depctl plan --input inventory.json --target github.com/google/yamlfmt=0.21.1 --output plan.json
```

A family already at the requested version is reported as `no_change`. Only one
family is prepared per run; further eligible families appear under `skipped`
with the reason. A downgrade, an unknown family or an unsupported profile is
rejected.

### Routine update cooldown

Set `minimumReleaseAgeDays` once in `.github/depctl.yml` for Go, npm, Docker and Actions.
The default is seven days. Use `0` to disable the delay. `depctl` reads the
configuration from the same commit as the pins. Routine discovery can select
an older stable release while the newest one cools down. Explicit `--target`
requests and the separate security remediation workflow do not wait.

### plan npm and plan docker

```bash
depctl plan npm --repo .
depctl plan docker --repo .
```

These commands emit read-only `UpdatePlan` reports for the
API's direct npm dependencies and digest-pinned Dockerfile base images. A
Docker pin without a tag has no declared update channel. The report marks it
`blocked` rather than assuming `latest`. Registry errors return exit code 3
after printing the other results. Neither command needs a Dependabot PR.

### plan go

```bash
depctl plan go --repo . --module helm.sh/helm/v4
```

Omit `--module` to check all direct Go dependencies. The command reads `go.mod`
files at `HEAD`, including standalone modules, and asks Go for the latest eligible release
of each module path outside the checkout. It skips vendored copies, Bingo tools,
local modules and replaced requirements. Only the root `go.work` defines a
workspace. Its members share exclusions and replacements. If a member already
requires a newer version, the planner skips the workspace for that update.
Standalone modules can still update independently.
A consumer that excludes or replaces the target drops out of that update. If
no direct consumer can use the target, the row is `blocked`. The command does
not edit the checkout or open PRs.

The `UpdatePlan` JSON groups consumers by module path. Only `outdated` rows
have a stable `target`. Update direct requirements below that version, leave
newer pins alone and let Go resolve indirect consumers. An upstream lookup
failure produces an `error` row and an incomplete exit code after printing the
other results.

### apply update

```bash
scratch=$(mktemp -d)
depctl plan go --module helm.sh/helm/v4 > "$scratch/plan.json"
depctl apply update --plan "$scratch/plan.json" --work-dir "$scratch" > "$scratch/request.json"
```

`apply update` tries one family at a time from the planned commit. For npm it updates the API lockfile and regenerates TypeSpec outputs when needed. For Docker it replaces only the selected `FROM` digests. For Go it runs `go get`
in direct consumers below the target and lets `make vendor` resolve the workspace
and regenerate both vendor trees. It checks `make verify-vendor` and the requested
pins. Changes to `tooling/helmtest/go.mod` also refresh the tracked Helm template
fixtures. The workflow runs the renderer in a container without network access.
Failed families leave diagnostics and do not block independent updates.
The command prints a `UpdateRequest` naming local Git trees, or `null` when
there is nothing to publish. It leaves the original checkout unchanged.

The daily workflow runs Go, npm and Docker in parallel. Each job passes
`--repository Azure/ARO-HCP` to keep at most one direct robot PR open per ecosystem.
A direct PR that still targets its original base is left alone. Once `main` advances,
the next run rebuilds that PR on current `main` and updates the same branch and PR,
provided it has no hold or `lgtm`. Merging a direct PR triggers another scan of `main`
to fill available slots.
A manual `go_module` filter runs only the Go job. Each job uses `proposal publish-update`
to publish its candidate with generated vendor files last. It reads only
the local request, never agent output. Repeat `--plan` to try plans in order. The scheduled scan groups Kubernetes,
Azure SDK, OpenTelemetry and ARO-Tools modules by family. A filtered plan updates
only the requested module and the companion dependencies Go requires. Set the
optional `go_module` dispatch input to select a module for the Go job.

### apply

```bash
depctl apply --repo PATH --plan plan.json --candidate PATH [--log-dir DIR] [--dry-run] [--output FILE]
```

Creates an isolated worktree from the plan's base revision, applies the planned
edits with native tooling (`bingo get` for a tool module, a `versions.mk`
assignment and the matching Dockerfile argument for a CI tool), checks that
generation converges, commits the result and records digests plus the candidate
revision.

```bash
depctl apply --repo . --plan plan.json --candidate /tmp/candidate --output candidate.json
```

Use `--dry-run` to declare the operations without creating a candidate. The
source checkout is never written: an edit path that resolves inside it, a base
revision that moved, or uncommitted edits to a planned file are refused. The
worktree is kept on success so `verify` and `proposal` can use it, and removed
when the record cannot be written.

### verify

```bash
depctl verify --repo PATH --plan plan.json --candidate candidate.json \
  [--log-dir DIR] [--baseline-tool NAME=PATH...] [--candidate-tool NAME=PATH...] [--output FILE]
```

Runs every required consumer on a fresh baseline worktree and on the candidate,
then reports `validated`, `candidate_regression`, `baseline_blocked` or
`incomplete`. Consumers come from compiled policy, not from the plan record, and
the candidate bytes are re-digested before and after the run.

```bash
depctl verify --repo . --plan plan.json --candidate candidate.json --output validation.json
```

The candidate must belong to the plan and base and carry the planned values; a
record that only matches its own hashes is refused. A missing prerequisite or a
mismatched executable version is `not_run`, which blocks validation; it is never
a pass. Pass `--baseline-tool NAME=PATH` and
`--candidate-tool NAME=PATH` when a gate needs two different compiler versions.

### proposal

```bash
depctl proposal --repo PATH --plan plan.json --candidate candidate.json \
  --validation validation.json [--artifact-dir DIR] [--output FILE]
```

Packages a validated candidate into a proposal record: title, branch, family
marker, patch digest and the expected remote state. It recomputes the verdict
from the recorded results and refuses an incomplete, contradictory or duplicate
result set. A proposal confers no authorization.

```bash
depctl proposal --repo . --plan plan.json --candidate candidate.json \
  --validation validation.json --output proposal.json
```

### guard

```bash
depctl guard --agent-output PATH --repository OWNER/REPO
```

Reads the agent's safe-output artifact and the open proposals owned by
`aro-hcp-robot[bot]`. When an owned tooling proposal is already open on `main`,
every `create_pull_request` item is replaced with one `noop` summary so a second
proposal is never published; other item types are preserved. A malformed
artifact, a proposal for another repository or base, or incomplete remote
metadata fails closed and leaves the artifact untouched.

```bash
depctl guard --agent-output "$AGENT_OUTPUT" --repository Azure/ARO-HCP
```

Only the local artifact is rewritten: no branch, pull request or comment is
created. The reader takes `GH_TOKEN` or `GITHUB_TOKEN` and never prints it.

### run --mode prepare

```bash
depctl run --repo PATH [--profile PROFILE] --mode prepare [--offline] \
  [--target FAMILY=VERSION...] [--baseline-tool NAME=PATH...] [--candidate-tool NAME=PATH...] \
  [--dry-run] [--keep-candidate] [--work-dir DIR] [--state-dir DIR] [--output FILE]
```

Executes discover, plan, apply, verify and proposal in one invocation and stops
at `awaiting_authorization`. Use it for the normal local preflight.

```bash
depctl run --repo . --mode prepare --target github.com/mikefarah/yq/v4=4.54.2 \
  --work-dir /tmp/depctl-run --output run.json
```

`--dry-run` stops after planning and declares the operations. `--keep-candidate`
leaves the worktree for inspection. An omitted `--work-dir` falls back to a
temporary directory outside the repository.

### run --mode simulate

```bash
depctl run --mode simulate [--scenario NAME] --work-dir DIR [--output FILE]
```

Drives the complete lifecycle against a disposable repository and fake release,
forge and evidence services. It accepts `--scenario` and `--work-dir` only.

```bash
depctl run --mode simulate --scenario held-failure --work-dir /tmp/depctl-sim
```

### maintenance pipeline-required

```bash
depctl maintenance pipeline-required --repository OWNER/REPO [--kind upgrade|dependency|tool|non-compiler] [--number N --head SHA] [--reason TEXT]
```

Requests the fixed `/pipeline required` Prow command for owned proposals that are
waiting for an announced second-stage dispatch. It refuses an absent or not-green
`ci/pipeline-gate`, any failing or missing required check, any active hold (label or
comment replay), an unannounced head, a head whose scheduling controller did not
announce the still-pending jobs for this head after the head's last transition (force-push to this head if recorded, else
its commit time), any announced job whose latest status or check shows its run already started, which blocks the
non-job-scoped `/pipeline required`, and a head whose request was already recorded.
A zero `--number` covers every open
owned proposal in the requested kind scope. GH_TOKEN authorizes the comment;
CI_TOKEN authorizes check and status reads.

### maintenance inspect

```bash
depctl maintenance inspect --repository OWNER/REPO --pr N [--repo PATH] [--base SHA] \
  [--investigate] [--comparison-url URL...] [--state-dir DIR] [--evidence-dir DIR] [--output FILE]
```

Read-only assessment of an owned proposal: identity, hold provenance,
current-head CI, changed files, retrieved run artifacts and a diagnosis. It
never releases a hold, retests or merges.

```bash
depctl maintenance inspect --repository Azure/ARO-HCP --pr 7892 \
  --base <merge-base> --investigate --evidence-dir /tmp/evidence --output decision.json
```

A human or unexplained hold, a consumed per-head recovery budget, a failing or
pending current head, or missing evidence keeps the decision blocked.

### dependabot inventory

```bash
depctl dependabot inventory --repository OWNER/REPO [--output FILE]
```

Lists the open security remediation proposals owned by `aro-hcp-robot[bot]`: label
`agentic-dependabot`, or a `fix(deps): ` title carrying the remediation workflow
marker, targeting `main` from the same repository. It prints the identity array the
remediation workflow reads (`number`, `title`, `body`, `head`, `head_repo`, `base`,
`sha`, `draft`, `author`, `labels`). Duplicate numbers and incomplete or foreign
head/base identity fail the command.

```bash
depctl dependabot inventory --repository Azure/ARO-HCP --output open-pull-requests.base.json
```

The reader takes `GH_TOKEN` or `GITHUB_TOKEN`; no remote state is changed.

### dependabot guard

```bash
depctl dependabot guard --repository OWNER/REPO --agent-output FILE
```

Validates every `create_pull_request` proposal, drops entries that omitted the
structured `data` argument, defers families already covered by an open owned
security PR, and serializes same-batch manifest conflicts. It rewrites the agent
output in place and emits an explicit `noop` when nothing remains.

### dependabot validate

```bash
depctl dependabot validate PROPOSAL.json
```

Runs the same metadata preflight used before publication and prints the canonical
proposal with its derived title.

### dependabot retest

```bash
depctl dependabot retest --repository OWNER/REPO --pull-request N --head SHA \
  --evidence "failed-url compared-with green-url"
```

Requires a current failing check URL plus a distinct comparison URL and enforces
the 24-hour retest cooldown. Reads with `CI_TOKEN`, falling back to `GH_TOKEN`.

### dependabot native inventory

```bash
depctl dependabot native inventory --repository OWNER/REPO
```

Prints native source groups, verified replacement PRs, and the next eligible
action for each group as JSON. The command reads GitHub with `GH_TOKEN` or
`GITHUB_TOKEN`; `CI_TOKEN` optionally supplies separate check and status reads.
It does not mutate PRs, branches, or repository files.

Supported replacement ecosystems are Go, npm, GitHub Actions and digest-pinned
base images in Dockerfiles/Containerfiles. Docker replacements change only the
`FROM` digests requested by the selected PRs. The image reference is
`repository@sha256:<digest>`; pass only the 64 lowercase hex characters to
`select-group --target`, without the repository or `sha256:` prefix.

### dependabot native select-group

```bash
depctl dependabot native select-group --repository OWNER/REPO \
  --inventory FILE --group ID --target TARGET
```

Selects exactly one eligible native dependency inventory entry by its stable
family group and exact target. Repository, base revision, source identities,
dependency intents and manifest paths must be consistent. Ambiguous pairs,
mixed source targets and unsafe paths are rejected.

Prints `{base_sha, group, manifests}` as JSON, preserving the selected group's
metadata and returning sorted unique manifest paths. The command is local and
read-only; it requires no GitHub credentials and performs no publication.

Candidate validation and request preparation use this shared Go selection
policy. Family markers, publication request shape and branch identity do not
change when multiple target versions coexist.

The read-only `dependabot native check-tree`, `check-coverage` (or
`--paths-only`) and `check-admission` commands accept JSON evidence on stdin,
not executable commands. Go owns replacement scope, immutable consumer coverage
and native admission eligibility. These commands use the trusted default-branch
binary and official release GETs through `gh`; a missing binary or rejected check
fails closed.

### dependabot native validate-candidate

```bash
depctl dependabot native validate-candidate --repository OWNER/REPO --repo PATH \
  --inventory FILE --group ID --target TARGET --title-file FILE --body-file FILE \
  --artifact-dir DIR [--compiler PATH]
```

Selects the exact inventory entry, runs its fixed Go/npm/Actions consumers,
compares generated output with an isolated baseline and checks generation
convergence. Scope and coverage guards run before consumer execution and against
the complete committed candidate. Late changes to the candidate or request
inputs prevent publication-request construction.

Artifacts and complete per-step logs stay outside the checkout. Successful
execution prints only the prepared request digest; failures retain machine
evidence and logs without leaving a publication request. The compiler is
required for Actions and must be the trusted pinned executable.

The command uses the read-only `gh` CLI proxy inside the sandbox without
exporting a GitHub credential. Run `depctl dependabot native check-sandbox-read`
inside that sandbox before executing candidate consumers. Keep the binary and
compiler from the original trusted checkout, not the candidate.

### dependabot native prepare-request

```bash
depctl dependabot native prepare-request --repository OWNER/REPO --repo PATH \
  --inventory FILE --group ID --target TARGET --title-file FILE --body-file FILE \
  --artifact-dir DIR
```

Packages the complete tracked candidate diff and notification-safe metadata into
`native-replacement-request.json`, returning its SHA-256 digest as JSON. This
offline packaging step follows candidate validation; it neither validates
dependency consumers nor authorizes publication.

### dependabot native publish

```bash
depctl dependabot native publish --repository OWNER/REPO --repo PATH \
  --output-file agent_output.json --verified-request-sha256 SHA256
```

Publishes the replacement prepared by `validate-candidate` and `prepare-request`.
The workflow obtains the digest from `verify-request` in a separate container
before minting a write credential. The verifier rebuilds TypeSpec Go metadata
from the pinned base and npm inputs. The publisher checks that digest before
reading credentials, then checks the current base, exact source PRs, dependency
changes and hold history. It applies
the patch in a temporary Git repository and repeats the checks before pushing.
It never runs candidate code and never force-pushes. A new publication targets
`native-dependabot-<group>` by default. When that branch is an abandoned
interrupted publication on an older base that no pull request references, the
publisher leaves it alone and targets
`native-dependabot-<group>-<base-prefix>` instead. A retry publishes on the head
branch of its authorized pull request.
Historical PR rechecks compare ownership, source mappings and merge identities,
not repository activity timestamps or unrelated PR text.

The shared `tooling/github` library creates or updates the robot-owned PR and
reads it back to verify the result. The ownership-marker format, branch names
and labels are preserved; updates do not change a PR's readiness. A conflicting
PR, stale evidence or an uncertain write blocks publication rather than a blind retry.

The trusted workflow supplies `GH_TOKEN` (or `GITHUB_TOKEN`) for App reads and
writes, plus `CI_TOKEN` for check and status reads. Missing `CI_TOKEN` falls back
to the ordinary token. No request returns `{"status":"no-request"}` without
credentials or Git access.

Run `make verify-agentic-maintenance` from the repository root for Go publication
and validation checks, including a Darwin/arm64 build.

### actions upgrade

```bash
depctl actions upgrade --repository OWNER/REPO --repo PATH \
  --work-dir DIR --compiler PATH [--family FAMILY]... [--exclude FAMILY]... \
  --output PREPARED_REPORT
depctl actions upgrade --repository OWNER/REPO --dry-run [--output FILE]
depctl actions upgrade --repository OWNER/REPO --publish \
  --input PREPARED_REPORT [--output FILE]
```

Resolves the latest stable tag of every editable Actions family in
`.github/workflows/*.yml`, `*.yaml` and agentic `*.md` sources against the upstream
repository's tags. The report compares the oldest pin in each family with the
latest eligible release. The cooldown uses `minimumReleaseAgeDays` from
`.github/depctl.yml` at the commit being scanned.
It defaults to seven days when the file or setting is missing. Set it to `0`
for no delay. The report shows when the cooldown ends. Missing publication
metadata or a pin with no official stable tag is reported as `unverifiable`.

Without `--dry-run` it prepares one isolated candidate per outdated family: it
rewrites the pin and its `# vX.Y.Z` comment, regenerates the compiled consumers
with the pinned workflow compiler (`compile <stem> --strict`), and checks changed
workflow YAML with `yamllint` and the repository-pinned `yamlfmt` on `PATH`. It
proves scope, pin transitions, consumer coverage and official identity before
committing. It leaves compiler-injected pins in unrelated generated workflows
for the compiler upgrade workflow. The source checkout is never written.

The **Deps & Tools: Update GitHub Actions** workflow prepares candidates with a
read-only token and mints the App token for publication. `--publish` reads a
trusted preparation report from the same workspace without running the compiler.
It records each publication result, even if a later PR fails. It opens one
ready pull request per outdated family, unless one is already open or the base
has moved. Candidate branches include the base revision so an abandoned
branch cannot block a later sweep. A retry can reuse a branch with the exact
candidate tree and parent. The command does not force-push, approve or merge.

```bash
depctl actions upgrade --repository Azure/ARO-HCP --repo . \
  --work-dir /tmp/actions-upgrade --compiler .git/native-gh-aw --dry-run
```

### maintenance inventory

```bash
depctl maintenance inventory --repository OWNER/REPO [--kind KIND] [--output FILE]
```

Assesses every open proposal owned by `aro-hcp-robot[bot]` with the same
maintenance policy as `maintenance inspect`, and prints the array the
maintenance workflow reads: `pull_request`, `expected_head`, `head`, `kind`,
`held`, `active_holds`, `ci`, `release_status`, `can_release_hold`,
`can_recover_retry`, `can_refresh_upgrade`, the blockers and the recovery marker.
An assessment failure fails the command instead of returning an empty array.

```bash
depctl maintenance inventory --repository Azure/ARO-HCP --output inventory.json
```

The reader takes `GH_TOKEN` or `GITHUB_TOKEN`; no remote state is changed.

`--kind upgrade` restricts discovery and recovery to compiler PRs;
`non-compiler` selects dependency and tool PRs. `dependency` and `tool` are also
supported. Filtering happens before fetching complete evidence.

### maintenance recovery

```bash
depctl maintenance assess --repository OWNER/REPO --number N --head SHA [--kind KIND]
depctl maintenance release-hold --repository OWNER/REPO --number N --head SHA --kind KIND
depctl maintenance recover-retry --repository OWNER/REPO --number N --head SHA \
  --kind KIND --evidence "diagnosed cause with failed and comparison run URLs"
depctl maintenance verify-upgrade --repository OWNER/REPO --number N --head SHA
depctl maintenance release-regenerated --repository OWNER/REPO --number N \
  --head SHA --previous-head SHA
depctl maintenance compiler-versions --ref HEAD
depctl maintenance recompile-prepare --repository OWNER/REPO [--run-id N] [--base main] [--expect-pr N] [--publish]
```

Direct Go, npm and Docker robot PRs can receive one `/retest-required` per
head for a diagnosed transient failure without waiting for a hold. Only a
verified retry-exhaustion hold adds `/hold cancel`. Both paths share the
same retry budget.

Recovery re-fetches complete evidence immediately before the fixed comment.
Ownership, scope, head, hold provenance, current-head CI and permanent recovery
markers must still authorize the action. Human and unexplained holds are never
cancelled. Compiler regeneration also requires compiler provenance changes,
ancestry and compiler-owned file scope.

`maintenance recompile-prepare` selects the owned upgrade proposal and prepares
one commit for a stable compiler upgrade, including the generated workflows and
matching Copilot setup. An artifact-only refresh leaves Copilot setup unchanged.
A current checkout emits no candidate only after these pins agree. `--publish` installs
the selected compiler and publishes the verified candidate using the workflow's
robot token. Existing PR descriptions and run links are retained.
`--select-only` does not change the checkout. It prints `number branch head`
for an existing proposal or `new branch` when a new branch is needed. A new
branch requires `--run-id`; `--expect-pr`, if supplied, must be a positive PR number.

`maintenance snapshot-evidence` reads a complete hold/CI snapshot on stdin and
returns the shared policy assessment without network access or mutation. Native
dependency maintenance uses this command rather than a separate policy engine.

### evidence prow

```bash
depctl evidence prow --url PROW_URL --output-dir EMPTY_DIR [--output FILE]
```

Retrieves `finished.json` and `build-log.txt` for one canonical Prow run URL and
publishes a manifest last. It preserves the bucket and job path from the URL, so
it never guesses an alternative bucket.

```bash
depctl evidence prow --url https://prow.ci.openshift.org/view/gs/<bucket>/<job>/<run> \
  --output-dir /tmp/run-evidence --output evidence.json
```

Retrieval failure is incomplete evidence, not a diagnosis. A genuine `FAILURE`
result is valid fetched evidence.

### version

```bash
depctl version [--output-json]
```

Prints the commit, build date, platform and record schema version; `--output-json`
prints the same as JSON. `--verbosity` (global) sets the log level.

## Side effects

| Command | Reads | Writes |
| --- | --- | --- |
| `inventory` | tracked pins; `bash` and `go` for local lookups | nothing, or `--output` |
| `plan` | the inventory record | nothing, or `--output` |
| `plan go` | committed manifests and upstream releases | isolated module lookup cache |
| `apply update` | a dependency plan and optionally open PRs | temporary checkout, logs and local Git objects |
| `proposal publish-update` | trusted local dependency request and current repository | robot branch and PR |
| `apply --dry-run` | the plan record | nothing, or `--output` |
| `apply` | the source checkout | a committed candidate worktree, kept on success |
| `verify` | baseline and candidate worktrees | consumer logs, a temporary baseline worktree |
| `proposal` | the candidate worktree | a patch file and `--output` |
| `guard` | the safe-output artifact and open owned proposals | the same artifact, rewritten in place |
| `run --mode prepare` | the source checkout, optionally upstream releases | candidate, logs, records, journal |
| `run --mode simulate` | a fixture repository | a scratch directory under `--work-dir` |
| `maintenance inspect` | `gh api` and public Prow artifacts | evidence files, journal, `--output` |
| `maintenance inventory` | open owned proposals and their evidence | nothing, or `--output` |
| `maintenance pipeline-required` | open owned proposals and their evidence | one fixed `/pipeline required` comment per eligible owned head |
| `dependabot inventory` | open owned security proposals | nothing, or `--output` |
| `dependabot guard` | rewrite agent proposals in place | the agent output file |
| `dependabot validate` | one proposal preflight | nothing |
| `dependabot retest` | verify retest evidence | nothing |
| `evidence prow` | the public Prow bucket | artifacts and a manifest in `--output-dir` |
| `version` | build metadata | nothing |

Only the guarded maintenance and dependabot commands comment on owned proposals;
`maintenance pipeline-required` posts one fixed `/pipeline required` handoff for an
announced, green, still-pending owned head and never merges, approves or changes
scheduling. Only explicit publisher commands push branches and open PRs.
No command approves or merges. Consumer logs, candidate worktrees and patches are allocated
outside the repository unless you name a directory yourself.

## Prerequisites

Offline discovery needs `bash` for the CI tool mapping and `go` for the bingo
module metadata. Candidate preparation and the tools consumers need the tools the
repository already uses: `bingo`, `make`, `go`, `jq`, and `bicep` for a Bicep
candidate. `maintenance inspect` needs an authenticated `gh`; `guard` and
`maintenance inventory` and `dependabot inventory` need `GH_TOKEN` or `GITHUB_TOKEN`
for the REST API.

## Exit codes

| Code | Meaning |
| --- | --- |
| 0 | the requested operation completed; inspect `outcome`, `phase` and `complete` |
| 2 | invalid input, schema, flag or unsupported request |
| 3 | incomplete evidence, missing prerequisite or blocked operation |
| 4 | candidate validation failed |
| 5 | stale base, source, head or candidate; re-plan or re-apply |
| 6 | adapter or internal failure; the record says whether a side effect is uncertain |

Exit 0 does not mean "verified" or "published". A run that ends
`awaiting_authorization` still needs an authorized publisher.

## Troubleshooting

- **Exit 5 (`stale`)**: the base revision moved, a planned file is dirty, or the
  candidate worktree no longer matches its record. Re-run `plan` and `apply`.
- **Exit 3 (`blocked` / `incomplete`)**: a consumer did not run, or evidence is
  missing. The record lists `notRun` or `missing` entries; install the pinned
  tool or pass the phase-specific executable and retry.
- **Consumer `not_run` behind a green build**: the `PATH` executable reports a
  different version than the plan expects. Select it explicitly rather than
  trusting `PATH`.
- **`simulate` rejects `--repo` or `--target`**: simulation never touches a real
  checkout; use `--mode prepare` for a real repository.
- **No record printed**: the command failed before producing one; read stderr and
  the exit code rather than parsing stdout.

## Simulation scenarios

| Scenario | Proves |
| --- | --- |
| `lifecycle` | discover through proposal, simulated publication, CI observation, maintenance decision and continuation |
| `no-update` | a pin already at the target ends as `no_change` with no candidate and no writes |
| `generation-fails` | a failing native generator ends the run before a proposal |
| `validation-regression` | a baseline-passing, candidate-failing consumer blocks publication |
| `held-failure` | a retry-exhaustion hold with a failing current head is investigated, compared with the same job on another revision, and diagnosed |
| `ci-pin-pair` | a CI tool bump edits `versions.mk` and the Dockerfile argument together and the consistency consumer passes |

## Documentation

- [docs/design.md](docs/design.md): lifecycle model, records and identity, trust
  boundaries, policy versus adapters, failure investigation.
- [docs/contract.md](docs/contract.md): preserved policy constants with their
  sources, open decisions and what each blocks.
