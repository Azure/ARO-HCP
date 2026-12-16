# DEV CI Telemetry Exporter (`tenant-quota`)

`tenant-quota` is the historical name of the extensible DEV CI telemetry exporter running on the standalone `opstool` AKS cluster. It began by collecting tenant and subscription quota data, but its scope is growing beyond quota-only telemetry.

Current examples include tenant capacity, subscription quota, E2E resource-group expiry, and Prow job outcomes and durations. The design supports additional CI telemetry sources without turning this README into a fixed collector or metric inventory.

For alert response, routing, and monitoring maintenance, use the canonical [DEV CI Monitoring and Alert Response](../../docs/ci/dev-ci-monitoring.md) runbook.

## Collection Sources of Truth

Use the implementation and deployment sources rather than maintaining a copied inventory here:

- [`main.go`](main.go) registers the collectors run by the process and defines its HTTP endpoints.
- [`pkg/`](pkg/) contains collector, metric, configuration, and credential behavior.
- [`config/config-dev-ci.yaml`](../../config/config-dev-ci.yaml), under `opstool.tenantQuota`, is the source of truth for deployed configuration.

The raw collector lives in [`pkg/cijoboutcomes`](pkg/cijoboutcomes/) and the failure-pattern controller in [`pkg/cipatterns`](pkg/cipatterns/). Both use [`pkg/kusto`](pkg/kusto/) for owner-lifetime HTTP cancellation, JSON mapping parsing and column matching, and JSON-lines ingestion. Client creation, cleanup, queries, mapping policy, and batch bounds remain with each controller.

## Runtime Model

At startup the process loads the rendered runtime config, loads and validates both credential files, starts watching them for changes, resolves subscription IDs when needed, starts the registered collector loops, and serves its HTTP endpoints.

The detailed startup, configuration, credentials, and rendered deployment behavior is defined in:

- [`main.go`](main.go)
- [`pkg/config/config.go`](pkg/config/config.go)
- [`pkg/credentials/provider.go`](pkg/credentials/provider.go)
- [`deploy/templates/configmap.yaml`](deploy/templates/configmap.yaml)

The service listens on port `8080` and exposes `/healthz`, `/readyz`, `/version`, and `/metrics`.

## CI Discovery And Outcomes

Two independent URI-keyed controllers share Kusto clients. Discovery enumerates
public GCS job names and runs under the configured bucket and job-name filter:
PR directory aliases, batch presubmits, branch jobs, and periodic jobs. It follows
all listing pages without recursively listing artifacts. There are no Sippy calls.
Each listing scope has a Kusto-derived maximum build-ID cursor with overlap,
periodic repair, and an optional `startupSince` override. Discovery writes
canonical `jobUri`, `buildId`, and `jobName` rows to `ciDiscoveredJobs`.

Processing selects discovered URIs whose build IDs are absent from `ciProcessedJobs`,
without an age cutoff. It waits for Prow completion and `completionDelay`, then
reconciles the independent `run`, `tests`, `names`, `observability-tests`,
`observability-names`, `rp-provision-tests`, `rp-provision-names`,
`rp-upgrade-tests`, and `rp-upgrade-names` batches. Only visible semantic tags (or
handled empty/absent sources) permit the processed acknowledgment. Accepted
submissions are not proof of visibility. The bounded TTL cache suppresses recent
submissions, not pending work. Errors retry; incomplete or settling jobs are
rescheduled normally.

Deploy the `ciDiscoveredJobs` and `ciProcessedJobs` tables and mappings, plus
updated outcomes/results mappings, before ingestion or controller
rollout. The outcomes, test names, and test results tables retain their existing
semantic batch identities. Observability failures and RP pipeline steps are
independent of E2E results. `source` distinguishes mixed-table producers:
`e2e`, `observability`, `rp-provision`, and `rp-upgrade`. See the
[schema sources](../../dev-infrastructure/modules/logs/kusto/tables/) and
[`ci-outcomes.example.yaml`](ci-outcomes.example.yaml) for current settings.

Metrics expose both queues, retries, processing duration, and submission failures.
`exitOnPanic` controls whether recovered panics terminate the process; the CLI uses
the same policy. Discovery repair is not a completeness watermark: old missing
discovery rows still require a wider explicit scan. Once discovery rows are visible,
the pending-work anti-join survives restarts and late completion.

### E2E Artifacts

The `tests` / `names` batches read `extension_test_result_e2e_*.json` reports
with `source=e2e`. PR jobs (including rehearsals) first look under
`aro-hcp-test-local/artifacts/`, then `aro-hcp-test-local-upgrade/artifacts/`
if the first step has no report files. The first step containing reports is
authoritative, even for empty or malformed reports; results are not combined
across steps. Non-PR jobs continue to use `aro-hcp-test-persistent/artifacts/`.
The snapshot reader uses the same selection rule.

Upgrade-job E2E coverage is forward-only: builds already marked in
`ciProcessedJobs` are not revisited, and existing batch tags prevent rewriting.
Artifact inspection can preview historical results without ingesting them.

### Slot Acquisition Metadata

The `run` batch also reads
`aro-hcp-lease-acquire/artifacts/aro-hcp-slot-state.yaml` beneath the discovered
job artifact directory, for all collected job families. This is the versioned
snapshot published after successful slot acquisition, not a current lease or
release-status report. No log parsing or catalog lookup is used.

`ciJobOutcomes` records:

| Column | Meaning |
| --- | --- |
| `runtimeRegion` | Selected workload region from `runtime_region`, not the catalog region or `config.yaml`'s Kusto location |
| `leasedSlot` | Primary Boskos lease name |
| `leasedAssets` | Dynamic array of `{kind, resourceName}` objects from `leases.assets`, sorted by kind/name |

Only actual additional Boskos leases are stored, not asset requirements or every
resolved Azure resource. Multiple leases per kind and previously unseen kinds are
retained. A valid snapshot with no additional leases produces `[]`; unavailable
metadata produces `null` assets and empty region/slot fields. Missing, malformed,
and unsupported artifacts are logged and counted with the `slot-state` artifact
source; they do not prevent the outcome from being recorded. Transport errors
retry the run batch before submission. Failed acquisitions currently publish no
snapshot, so their partial lease selections are unavailable here.

Deploy the additive `ciJobOutcomes` schema and JSON mapping before this collector.
Ingestion startup checks the new mapping entries. **There is no backfill**:
processed builds are skipped, and an existing run-batch tag prevents rewriting
the outcome even if other batches are still pending. Historical rows have null
assets; they must not be interpreted as having no leases.
Rediscovery does not update these rows. `--inspect-artifacts` can preview the new
fields without writing or bypassing these guards for ingestion.

Regional failure counts:

```kusto
ciJobOutcomes
| where startedAt > ago(7d) and isnotempty(runtimeRegion)
| summarize runs = count(), failures = countif(failed) by runtimeRegion
```

Find runs that leased a particular asset:

```kusto
ciJobOutcomes
| where startedAt > ago(7d) and isnotempty(runtimeRegion)
| mv-expand asset = leasedAssets
| where tostring(asset.resourceName) == "asset-01"
| project buildId, runtimeRegion, leasedSlot, overallResult,
          assetKind = tostring(asset.kind)
```

Use the unexpanded outcome rows for run counts: `mv-expand` produces one row per
asset and omits runs with an empty array.

### Provision Failure Artifacts

The templatize pipeline JUnit reports of the RP provision and in-place upgrade
steps land in the existing `ciTestResults` / `ciTestNames` tables under two
`source` values, written like `observability`:

| `source` | Artifact beneath the job artifact directory (first non-empty wins) |
| --- | --- |
| `rp-provision` | `aro-hcp-provision-environment/artifacts/junit_entrypoint.xml` (`e2e-parallel`), else `aro-hcp-provision-from-main/artifacts/junit_entrypoint_baseline.xml` (`e2e-parallel-inplace-upgrade`) |
| `rp-upgrade` | `aro-hcp-test-local-upgrade/artifacts/junit_entrypoint.xml` (only the in-place-upgrade job) |

Each `Run pipeline step <serviceGroup>/<resourceGroup>/<step>` testcase becomes
one row; the step name is the test name. Unlike `observability`, **passed steps
are kept** so step durations are queryable. Failed steps carry the step log in
`message`; preempted (skipped) steps are dropped. `startedAt`/`finishedAt` are
the step's execution start and start plus duration, and are zero when the report
predates the testcase `timestamp` attribute (Azure/ARO-HCP#7874). A missing
artifact is counted under the `rp-provision` / `rp-upgrade` artifact source,
produces no rows, and does not block other batches; malformed XML is counted as
`malformed` and likewise skipped.

An upgrade-job build has the same step names under both sources, so always
group or filter by `source`. `rp-provision` means PR code in `e2e-parallel` but
main code in `e2e-parallel-inplace-upgrade`; join `ciJobOutcomes` on `buildId`
and use `jobName`/`family` to tell them apart:

```kusto
ciTestResults
| where source == "rp-provision" and startedAt > ago(7d)
| join kind=inner (ciTestNames | distinct testId, name) on testId
| join kind=inner ciJobOutcomes on buildId
| summarize p50 = percentile(finishedAt - startedAt, 50) by name, jobName
```

Deploy the `ciTestResults` schema documentation and mapping (with the additive
`source` column) before this collector; ingestion startup checks the mapping.
**There is no backfill**: processed builds are skipped, and an existing batch tag
prevents rewriting. Historical `ciTestResults` rows have an empty `source`.

## Derived CI Failure Patterns

The `ci-failure-patterns` controller ([`pkg/cipatterns`](pkg/cipatterns/)) derives failure patterns from the failed results in `ciTestResults` and stores them in the `ciFailurePatterns` table. It runs the shared [`cifailurepatterns`](../cifailurepatterns/) extractor, the same one [`hcpctl`](../hcpctl/README.md) uses for offline analysis. The raw rows stay authoritative; derived rows are a projection that can be recomputed from them.

The controller is independent of Prow job discovery and of `ciProcessedJobs`: it covers every failed result still present in `ciTestResults`.

**How it works**

- **Discovery.** Two loops feed one work queue keyed by build ID. A poll of the 64 newest failed builds runs every `interval` (default 5m), so a new run is picked up within one interval. A history sweep walks all retained builds from newest to oldest in pages of 128. It only advances while less than one page of work is outstanding, and rests for 12 hours after reaching the oldest build before starting over, so a restart or a rebuild proceeds at worker speed without flooding Kusto.
- **Reconciliation.** `workers` (default 4) take builds from the queue. For each build the controller reads its failed results and test names, works out the result rows the current extractor should produce, reads the rows already stored, and submits only the missing ones.
- **Completion.** Kusto ingestion is queued, so a successful submission does not mean the rows are visible. The controller re-reads the build with strongly consistent queries until every expected row is visible, backing off between attempts. A cache of recently submitted rows (`cacheSize`, `cacheTTL`) prevents resubmitting rows that are still waiting to become visible, and its expiry allows resubmission if an ingestion was lost.
- **Failure handling.** Errors are retried with backoff. A build that exceeds the row, byte, or response limits fails instead of being truncated. No state is persisted: after a restart the stored rows determine what is still missing.

**Results.** One row holds the findings for one distinct failed input: the origin, build ID, source, and test ID of a failure, its resolved test name, a fingerprint of the raw input, the extractor and schema versions, and the ordered findings with their evidence locations. Identical failures share a row, so the number of occurrences always comes from `ciTestResults`. The raw message and timings are not copied. Join `ciTestResults` on `(buildId, source, testId, messageHash)` to get them, where `messageHash` is the lowercase hex SHA-256 of the raw message and `hash_sha256(message)` computes it in Kusto (both give an empty string for an empty message). The hash is needed because a test can fail more than once in a run, which leaves several raw rows with the same `(buildId, source, testId)` and different messages. Finding locations are byte offsets into the raw message. Rows are identified by `resultKey`, which includes the extractor version, so a new extractor version produces new rows next to the old ones. A retried submission can leave physical copies of the same row; conflicting findings for one `resultKey` are reported as an error.

**Configuration.** The controller reuses the Kusto connection and raw table settings from `ciJobOutcomes`, which does not need to be enabled. `ciFailurePatterns` defines the results table and ingestion mapping, the control table and ingestion mapping, the poll interval, the number of workers, and the submission cache. The Kusto deployment creates both tables, their mappings and the `ciFailurePatternActive` function.

**Activation.** The extractor version is compiled into the binary (`cifailurepatterns.Version`) and cannot be configured. Results are append-only and qualified by extractor and result schema version, so a binary with a new version simply starts producing results of that version and the history sweep rebuilds the whole retained population with it. Consumers switch only when the new version is recorded as active, through the `ciFailurePatternControl` table: each row is one coverage check (`extractorVersion`, `resultSchemaVersion`, `coverageCheckedAt`, `rawFailedInputsConsidered`, `rawFailedInputsWithoutResult`), and the row with the greatest `coverageCheckedAt` names the active pair.

- **Coverage check.** A strongly consistent anti-join counts the distinct raw failed inputs `(buildId, source, testId, messageHash)` ingested at least 15 minutes before the check (so builds still arriving do not hold the count up) and how many have no result of the compiled version and schema. A result computed under an outdated test name still counts as covered; the sweep repairs it.
- **The 1% rule.** While the newest row names another pair (or there is none), a row is written only if the inputs without a result are at most `floor(total/100)`. With fewer than 100 inputs nothing may be missing. Until then the previous version stays active and queries on it show new failures as pending. A new extractor that cannot produce results for more than 1% of the inputs never activates.
- **Heartbeat.** Once the newest row names the compiled pair, every check writes a row with the honest counts, whatever the residual, so the active record does not expire with the 90-day retention. A rise in the residual is a metric alert, not a gate.
- **Schedule.** Every `interval` until a control read shows the compiled pair as the newest row (and after a failed check), then once per completed history sweep, or after 24 hours if no sweep completes. A failed read writes no row. Rows go through queued ingestion and become visible after a few minutes, so a check that runs before that may write another row; duplicates are harmless.
- **Metrics.** `ci_failure_patterns_uncovered_inputs{source}` and `ci_failure_patterns_considered_inputs{source}` at the last successful check, `ci_failure_patterns_last_successful_coverage_check_timestamp_seconds` and `ci_failure_patterns_control_rows_written_total`. Alert on a non-zero uncovered count for the active version and on a stale check timestamp.
- **Bumping `Version`.** Deploy the new binary. No control row appears until the rebuilt results pass the rule; then the first row for the new version switches `ciFailurePatternActive` to it. Redeploying the previous version reuses its existing results and re-activates after one sweep. The control table assumes a single controller replica (`Recreate` strategy) and an accurate clock: ordering is by check time.

**Querying.** Read the results of the active version with `ciFailurePatternActive()`: it returns the `ciFailurePatterns` rows of the pair named by the newest control row, one row per `resultKey`, and nothing while no control row exists. Otherwise select the extractor and schema version explicitly; never take the newest row or aggregate across versions. Join raw failed inputs to the results, so an input without a result row is pending, not a failure without findings. Missing rows mean a build has not been reconciled yet, not that it has no findings. A pattern match is a symptom, not a confirmed root cause. To join results to their raw rows:

```kusto
// A test name that arrives late is a new computation (a new resultKey) for the same raw
// failure, and the obsolete result remains until the sweep retires it. Keep the newest
// result per raw input so such a failure is not counted twice.
let results = ciFailurePatternActive()
    | summarize arg_max(computedAt, *) by buildId, source, testId, messageHash;
ciTestResults
| where failed
| extend messageHash = hash_sha256(message)
| join kind=leftouter results on buildId, source, testId, messageHash
// An empty resultKey means the failure has no result yet (pending), which is not
// the same as a processed failure with no findings.
```

To inspect the stored rows of one version and spot physical copies:

```kusto
let selectedOrigin = "https://kusto.example.com/ServiceLogs"; // Replace with the cluster URI and database, without a trailing slash.
let selectedExtractorVersion = "fp-2"; // Replace with the version being inspected.
let selectedSchemaVersion = 1;
ciFailurePatterns
| where origin == selectedOrigin
    and extractorVersion == selectedExtractorVersion
    and resultSchemaVersion == selectedSchemaVersion
| summarize physicalCopies = count() by resultKey
```

For frozen evidence while developing extraction rules, use hcpctl's raw-bundle export and offline replay instead of these results.

## Pull Request Facts

Two controllers record which pull request commits CI tested and what happened to those pull requests, so a run can be judged against the final state of its pull request (for example "did this run test the commit that merged"). Both reuse the Kusto connection from `ciJobOutcomes` (`ci-run-refs` also reads the `ciJobOutcomes.outcomes` table, which the `ci-job-outcomes` controller owns and validates) and always run, like `ci-failure-patterns`. They do not depend on each other at runtime. The Kusto deployment creates both tables and their mappings; deploy it before the collector image.

**`ci-run-refs`** ([`pkg/cirunrefs`](pkg/cirunrefs/)) owns the `ciRunRefs` table. It finds `presubmit` and `batch` runs in `ciJobOutcomes` that have no `ciRunRefs` row (newest first, with a paced history sweep, so retained history fills in on its own), reads `spec.refs.pulls` from the run's `prowjob.json` (one extra small GCS request per run) and writes one row per tested pull request: the pull request number and the head commit the run tested. A batch run has several rows. A run whose artifact names no pull request gets one marker row with `refsStatus` `none`; a run whose artifact is gone or unreadable gets one with `unavailable`. Markers carry an empty `org`, `repo` and `sha` and `prNumber` 0, and exist so the run is not read again. Periodic runs are never read. A run with no row at all has not been processed yet; treat that as unknown.

**`ci-pull-requests`** ([`pkg/cipullrequests`](pkg/cipullrequests/)) owns the `ciPullRequests` table. It lists the pull requests of `ciPullRequests.repository` (`GET /repos/{org}/{repo}/pulls?state=all&sort=updated&direction=desc`, 100 per page, the same listing the old CIHealth used), so the request volume is a few pages however many pull requests exist, and it works without a token. A head pass reads the newest page every `interval` (default 5m), where every change since the last pass appears; a sweep reads every page until it reaches pull requests last updated before `lookback` (default 2160h, the table retention) every `sweepInterval` (default 1h). There is no persisted cursor: a pass that fails part way runs again. A pull request is merged when `mergedAt` is set (the list payload has no `merged` field and the table stores none). It writes a snapshot only when the state, head commit, base branch or merge commit differs from the newest visible one, so the table is a history of changes and a comment or label alone adds nothing. The merge commit is recorded only once merged. Only the configured repository is read; it is the only one whose runs execute the e2e tests. Requests are unauthenticated, which GitHub limits to 60 per hour (about 12 head reads plus the sweep pages fit), unless the `GITHUB_TOKEN` environment variable is set (the chart does not provision one). When GitHub reports a rate limit all reads pause until it resets.

Both follow the existing controllers' contract: an accepted submission is not visible data. A recently accepted submission is remembered in a bounded TTL cache and awaited, a lost one is written again once the cache entry expires, and after a restart visible Kusto data alone decides what is missing. Retry copies are possible; readers collapse them.

**Querying.** The current state of a pull request is its newest snapshot. To find the runs that tested the commit that finally merged:

```kusto
ciRunRefs
| where refsStatus == "present"
| distinct buildId, org, repo, prNumber, sha
| join kind=inner (
    ciPullRequests
    | summarize arg_max(observedAt, *) by org, repo, prNumber
    | where isnotnull(mergedAt)
  ) on org, repo, prNumber
| where sha == headSha
| join kind=inner ciJobOutcomes on buildId
```

The `distinct` collapses retry copies of a run's rows, so one run matches one pull request once. `org` and `repo` are stored lowercase in both tables, so the join does not depend on how Prow or the configuration spelled them. Runs without a `ciRunRefs` row are unknown, not superseded. A run's pull request has no snapshot when it was last updated before the lookback.

## CI Health Dashboard

The ADX dashboard over the CI tables lives in
[`dashboards/ci-health`](dashboards/ci-health/README.md). The `dashboards`
command renders it and updates an existing dashboard:

```sh
go run . dashboards render --out dashboards/ci-health/out/dashboard.json
AZURE_TOKEN_CREDENTIALS=dev go run . dashboards deploy --dashboard-id <id> --dry-run
```

## One-Shot CLI

Run from `tooling/tenant-quota`. Both commands dispatch before service startup,
never load tenant secrets or start an HTTP server, and require `--config` pointing
at runtime YAML. All CI config is validated even when the collector is disabled.
Neither command polls, reads live cursors, or retries selected keys. Failures do not
prevent independent keys from being attempted. Both default to read-only; only
explicit `--ingest` permits writes. `--dry-run=false` is rejected.

The collector-only [`ci-outcomes.example.yaml`](ci-outcomes.example.yaml) selects
bucket `test-platform-results-public` and job-name substring `e2e-parallel`, with
Kusto database `ServiceLogs`. Its `enabled: false` disables daemon collection, not
these commands. Discovery previews do not use the configured Kusto endpoints.

```bash
# Exact artifact inspection, with no Kusto or Azure credentials.
go run . ci-outcomes --config ci-outcomes.example.yaml \
  --job-uri gs://test-platform-results-public/logs/periodic-ci-Azure-ARO-HCP-test/1976270000000000123 \
  --inspect-artifacts

# Scoped discovery preview, with no Kusto or Azure credentials.
go run . ci-discovery --config ci-outcomes.example.yaml \
  --since 2026-10-08T00:00:00Z --until 2026-10-09T00:00:00Z \
  --limit 100 --workers 1

# Exact outcome ingestion (substitute a real URI selected by discovery).
AZURE_TOKEN_CREDENTIALS=AzureCLICredential go run . ci-outcomes \
  --config ci-outcomes.example.yaml --job-uri gs://BUCKET/logs/JOB/BUILD_ID --ingest
```

`ci-outcomes` requires repeatable `--job-uri gs://...` flags. Canonical URIs are
deduplicated and sorted; one trailing slash is accepted. `--build-id` and `--release`
are no longer supported. Default read-only processing checks live processed rows
and batch tags using only a query client, never ingestors or mapping changes.
`--inspect-artifacts` bypasses Kusto and its credentials, ignoring existing rows
and tags; it cannot be combined with `--ingest`.

`ci-discovery` accepts optional repeatable exact `--job-name` selectors. By default
it selects all names matching the configured bucket/filter and supported scopes.
It requires `--since`, explicit `--until`, and positive `--limit`. Bounds are
inclusive and apply to **build-ID snowflake time**, not artifact start/completion
or ingestion time: a run exactly at `--until` is included. Every page of every
selected scope is read. Canonical references are deduplicated by URI and sorted by
ascending numeric build ID, then canonical URI as the tie-breaker, **before** the
global limit is applied. Validated 19-digit IDs can be compared lexicographically
without numeric conversion. Thus `--limit 3` selects the earliest three references,
not the first three PR paths. Exact `ci-outcomes --job-uri` selection retains URI
ordering; only discovery requires chronological ordering.
Different URIs sharing a build ID remain distinct discovery rows. Unknown selected
names are errors. Dry-run reports rows without Kusto access; ordinary `--ingest`
uses the shared per-URI discovery reconcile to skip already visible rows.

`--all-history` replaces `--since`, never `--until`. Without `--bulk`, it still
requires a positive limit. `--workers` must be positive when supplied and defaults
to the corresponding controller's configured count. Use `--workers 1` for ordered
per-key reports. Bulk mode does not use per-key workers.

Logs go to stderr. Stdout contains JSONL `BatchReport` objects with optional
`jobUri`, `buildID`, `tag`, `table`, `status`, `rows`, and dry-run `payload` rows.
Statuses include `existing`, `empty`, `unavailable`, `would-submit`, `submitted`,
`pending`, `waiting`, and `error`. `pending` describes incomplete/settling work;
`waiting` indicates that reconciliation requested a future check. Both return
normally without waiting or looping. Re-run explicitly or let the daemon continue.
`submitted` means accepted for queued ingestion, not confirmed queryable. Processed
acknowledgment previews may have no payload. Source failures can coexist with usable
partial batches. Selection, initialization, reconciliation, output, cancellation,
and recovered panic errors produce a nonzero exit. Azure-backed modes use the
existing credential chain, for example `AZURE_TOKEN_CREDENTIALS=AzureCLICredential`.
SDK retry sleeps may delay cancellation even after HTTP requests stop.

For a compact discovery preview summary (three rows if at least three match):

```bash
go run . ci-discovery --config ci-outcomes.example.yaml \
  --since 2026-10-08T00:00:00Z --until 2026-10-09T00:00:00Z \
  --limit 3 --workers 1 > discovery-preview.jsonl
jq -s '{reports: length, rows: (map(.rows) | add // 0), statuses: (map(.status) | unique)}' \
  discovery-preview.jsonl
# Example summary: {"reports":3,"rows":3,"statuses":["would-submit"]}
jq -r '.payload[] | [.buildId, .jobUri] | @tsv' discovery-preview.jsonl
# IDs ascend numerically; equal IDs are ordered by canonical URI.
```

## Pre-Deployment Bootstrap

The ad hoc script is only a wrapper around `ci-discovery --all-history --bulk`.
It has no alternate GCS parser, persisted replay state, or secret handling. Supply
an explicit fixed `--until`; omitting it is an error. Bulk mode rejects `--limit`
and enumerates **all supported history** through that bound, across all configured
matching scopes (or explicit job names). The core currently supports canonical
19-digit snowflakes; older unsupported IDs fail rather than being silently skipped.
All rows are held in memory, canonicalized, deduplicated, and sorted by ascending
build ID then canonical URI (the same order as bounded discovery) before one
submission via the shared discovery writer. Any listing failure prevents that
submission. Empty selections submit nothing. The batch tag hashes the exact sorted
row content, so identical reruns reuse the same identity. Changed selections may
overlap earlier batches; queries should use distinct URIs rather than raw counts.

```bash
# Safe default: one JSONL report containing all candidate rows, no Azure access.
bash scripts/backfill-ci-discovery.sh --config ci-outcomes.example.yaml \
  --until 2026-10-09T00:00:00Z > discovery-preview.jsonl

# Only after reviewing the preview and deploying Kusto schemas:
AZURE_TOKEN_CREDENTIALS=AzureCLICredential \
  bash scripts/backfill-ci-discovery.sh --config ci-outcomes.example.yaml \
  --until 2026-10-09T00:00:00Z --ingest > discovery-submitted.jsonl

# Preview count and exact URI manifest for verification:
jq '.rows' discovery-preview.jsonl
jq -r '.payload[].jobUri' discovery-preview.jsonl
# One bulk report, unlike the per-key reports above:
jq '{status, rows, tag}' discovery-preview.jsonl
# Example shape: {"status":"would-submit","rows":1234,"tag":"discovered-bulk-<sha256>"}
```

The command does **not** wait for ingestion visibility. Before deploying the daemon,
verify the preview manifest against Kusto, not just command success. For exact
verification, load the preview's URI list into `Expected` (a Kusto `datatable`,
or a temporary query input for large manifests), then count and anti-join:

```kusto
let Expected = datatable(jobUri:string) [
  // Insert every URI from the preview manifest, not just this example.
  'gs://BUCKET/logs/JOB/BUILD_ID'
];
let Visible = ciDiscoveredJobs | distinct jobUri;
Expected | join kind=leftanti Visible on jobUri
// Must return zero rows. Also compare Expected | count with:
// Expected | join kind=inner Visible on jobUri | count
```

After rollout, monitor the durable processing backlog independently:

```kusto
ciDiscoveredJobs
| distinct jobUri, buildId
| join kind=leftanti (ciProcessedJobs | distinct buildId) on buildId
| summarize pendingJobs=count()
```

## Deployment Layout

The rollout is owned by `Microsoft.Azure.ARO.HCP.DevCI.TenantQuota` in [`pipeline.yaml`](pipeline.yaml).

The pipeline:

- reads shared outputs from [`dev-infrastructure/templates/output-opstool-cluster.bicep`](../../dev-infrastructure/templates/output-opstool-cluster.bicep)
- deploys the Helm chart using [`deploy/values.yaml.tmpl`](deploy/values.yaml.tmpl)
- deploys Azure Monitor rule groups from [`alerting.bicep`](alerting.bicep)

For cluster architecture, shared monitoring, identity, secret, and workload patterns, see [Opstool CI Platform](../../docs/ci/opstool.md).

## Configuration Source of Truth

The source of truth for deployed configuration is [`config/config-dev-ci.yaml`](../../config/config-dev-ci.yaml), under `opstool.tenantQuota`.

Do not update tenant definitions in `deploy/values.yaml`. That file contains static chart defaults.

Subscription IDs are resolved at runtime from configured subscription display names rather than stored in the config.
Role assignment usage and limits are retrieved directly from Azure rather than configured per subscription.

## Secrets and Credential Rotation

Client IDs and client secrets live in the `opstool` workload Key Vault and are mounted into the pod with the CSI Secret Store driver.

Credentials are loaded at startup by [`pkg/credentials/provider.go`](pkg/credentials/provider.go) and cached for the lifetime of the process. The process also watches every mounted client-ID and client-secret file (polling every minute); when any of them changes it shuts down so Kubernetes restarts the container, which loads the new values.

## Alerting

[`alerting.bicep`](alerting.bicep) is the source of truth for alert names, expressions, thresholds, durations, annotations, and routing. Rules are deployed into the `opstool` Azure Monitor Workspace and use the shared `opstool-pagerduty` Action Group supplied by the `DevCI.Unprivileged` rollout.

Do not duplicate the evolving alert catalog in this README. See [DEV CI Monitoring and Alert Response](../../docs/ci/dev-ci-monitoring.md) for response and maintenance procedures.

## Local Development

Run all commands from `tooling/tenant-quota`.

The [`Makefile`](Makefile) is the source of truth for supported local-development and image-workflow targets.

Example local workflow:

```bash
cd tooling/tenant-quota
make render-config
make fetch-secrets
make run
```

To run the containerized version locally:

```bash
cd tooling/tenant-quota
make run-image
```

## Managing Tenants

### Add or reconcile a tenant service principal

The RedHat0 service principal (Graph `Organization.Read.All` consent, `Reader` on every `ci.<env>` subscription, Key Vault client secret) is managed declaratively by the privileged entrypoint; see [Dev-CI Topology](../../docs/ci/dev-ci-topology.md#the-privileged-entrypoint). Reconcile it as an OWNERS-group member with:

```bash
make dev-ci-privileged-local-run
```

The Microsoft test-tenant (`testTestAro`) service principal is the only one still managed imperatively:

```bash
cd tooling/tenant-quota
./scripts/manage-service-principals.sh --tenant test-tenant
./scripts/manage-service-principals.sh --list
```

The collector reads both values from the Key Vault, so every tenant needs a
client-ID object next to its client-secret object. `entra-app-credentials ensure-secret`
publishes `<prefix>-client-id` and `<prefix>-tenant-id` alongside
`<prefix>-client-secret` for the applications it manages (RedHat0). The
imperative TestTestARO bootstrap only stores the client secret, so publish its
client ID once, before the first deployment that references it (the value is the
application (client) ID, not the object ID, and the CSI volume fails to mount
while the object is missing):

```bash
az keyvault secret set --vault-name opstool-kv-usw3 \
  --name custom-metrics-collector-test-test-azure-arohcp-client-id \
  --value e46ecbd4-9ef3-439e-a28a-74a4d8270349
```

Repeat the same step whenever TestTestARO's application is recreated with a new
client ID, and update the value to the new application ID.

After adding or changing a tenant:

1. Update [`config/config-dev-ci.yaml`](../../config/config-dev-ci.yaml).
2. Publish the tenant's client ID and client secret objects in the opstool Key Vault (see above).
3. Redeploy the `Microsoft.Azure.ARO.HCP.DevCI.Unprivileged` entrypoint with `make dev-ci-local-run`. For a targeted redeploy, run only the `Microsoft.Azure.ARO.HCP.DevCI.TenantQuota` service group.

### Check and renew a client secret

The collector's client secret for each tenant managed by the privileged `E2ESubscriptionRBAC` pipeline (currently RedHat0) is held in the opstool Key Vault and expires after one to two years. Check it with a dry run of `ensure-secret`, which fails if the stored secret is expired (or no longer matches any credential of the application) and warns when it expires within 90 days (`--expiry-warning`):

```bash
AZURE_TOKEN_CREDENTIALS=dev go run ./tooling/entra-app-credentials ensure-secret --dry-run \
  --vault-url https://opstool-kv-usw3.vault.azure.net \
  --mapping 'custom-metrics-collector-redhat0-ms-graph-ro;custom-metrics-collector-redhat0-client-secret'
```

Renew it by adding `--rotate` (drop `--dry-run`). This mints a new client secret and stores it as a new Key Vault secret version; the previous Entra credential is left in place until it expires or is deleted. Use `--dry-run --rotate` to preview the rotation:

```bash
AZURE_TOKEN_CREDENTIALS=dev go run ./tooling/entra-app-credentials ensure-secret --rotate \
  --vault-url https://opstool-kv-usw3.vault.azure.net \
  --mapping 'custom-metrics-collector-redhat0-ms-graph-ro;custom-metrics-collector-redhat0-client-secret'
```

The application and secret names come from `opstool.tenantQuota.tenants.<tenant>.applicationName` and `clientSecretKeyVaultSecretName` in [`config/config-dev-ci.yaml`](../../config/config-dev-ci.yaml). The caller needs the permissions described in [`tooling/entra-app-credentials`](../entra-app-credentials/README.md).

`ensure-secret` authenticates to Key Vault and Microsoft Graph with the same Azure credential, so it only covers tenants whose Entra application is reconciled by the privileged pipeline (that is, with an `applicationName`). The TestTestARO service principal lives in a different Entra tenant and has no `applicationName`; it is not covered. To renew its secret, use the script's two-phase flow: `./scripts/manage-service-principals.sh --tenant test-tenant --skip-keyvault` with a target-tenant identity (it mints a new client secret with `az ad sp credential reset`, which replaces the application's existing client secrets, and writes it to a local file), then switch to an identity that can write to the Key Vault and run `./scripts/manage-service-principals.sh --keyvault-only --secret-name <name> --secret-file <printed-path>`.

After rotating, confirm the collector recovered:

```bash
kubectl -n tenant-quota logs deploy/tenant-quota-collector --since=10m | grep -E 'AADSTS|Collected resource group metrics'
```

The collector does not hot-reload credentials. The Key Vault CSI driver re-reads the secrets into the pod mount on its rotation poll (**1 hour** on the opstool AKS add-on: `az aks show ... --query addonProfiles.azureKeyvaultSecretsProvider.config`); the collector's file watcher then detects the change within a minute and the process exits so Kubernetes restarts the container with the new credentials. To recover immediately, restart it: `kubectl -n tenant-quota rollout restart deployment/tenant-quota-collector`.
