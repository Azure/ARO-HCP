# CI Operations

This is the operator and maintainer view of ARO HCP CI: how to look at a run that failed, how to change the CI configuration, and where to start when something is wrong.

For DEV CI PagerDuty and Slack alerts, start with [DEV CI Monitoring and Alert Response](dev-ci-monitoring.md); for a regional provision-health incident, use [DEV CI Regional Load Management](dev-region-load-management.md). The execution model and cross-tenant request flow are in [CI Execution](execution.md), and contributor-facing usage, including how to trigger jobs, is in [E2E Testing In CI](e2e-testing.md).

## Inspecting Runs

Start from the PR's **Checks** tab, open the job in the [Prow dashboard](https://prow.ci.openshift.org/?repo=Azure%2FARO-HCP), and read the logs and artifacts of the failing step. Then work out which target environment and execution mode the job ran in, because that decides what the job could realistically have caught (see [CI Execution](execution.md)). The Prow job history shows whether the failure is new, and build-farm-side failures and repeated infrastructure problems are discussed in [`#forum-ocp-testplatform`](https://redhat.enterprise.slack.com/archives/CBN38N3MW).

Jobs that lease a slot publish `aro-hcp-slot-state.yaml` as an artifact, recording the region, slot, and assets the run was given. It is the first place to look when a failure might depend on which slot or subscription the job landed on.

### Post-Job Observability Artifacts

DEV E2E runs end with an `aro-hcp-gather-observability` post step that runs before the environment is deleted. It queries the run's time window from the regional Azure Monitor workspaces and uploads the results, so you can see what the cluster was doing during the failure after it no longer exists. Open its artifacts before hunting for a Grafana dashboard. The step is implemented in `test/cmd/aro-hcp-tests/gather-observability`, and its query catalog is [`queries.yaml`](../../test/cmd/aro-hcp-tests/gather-observability/queries.yaml); the chart descriptions and copyable PromQL in the report are the source of truth for what each signal means. The step also gathers an Azure Monitor workspace platform view, described in [AMW Platform Observability](amw-platform-observability.md).

The artifacts are:

- `observability-summary.html`, the report itself, with fired-alert details and charts for the Frontend, Backend, Fleet, Maestro, service containers, and management clusters. It needs no Azure credentials to view, though charts load ECharts from a CDN; expressions and diagnostics stay readable without it.
- `alerts.json` and `alert-diagnostics.json`, the alert data and the query results behind each alert's metric history.
- `utilization.json`, the data behind the Utilization and Resource History tabs.
- `junit_alerts.xml`, which reports unexpected fired alerts to Prow as test failures.

The uploaded report keeps the selected chart samples after the ephemeral environment is gone, for as long as OpenShift CI retains artifacts. It is not a raw metrics store for comparing runs. Each tab and artifact is collected independently, so an unavailable workspace or chart does not suppress the rest. If alert collection itself is incomplete, the step fails with an explicit JUnit failure rather than reporting that no alerts fired.

#### Known alert firings

An alert that fires in CI but is understood and tolerated can be excluded from the gate in [`knownIssues.yaml`](../../test/cmd/aro-hcp-tests/gather-observability/known-issues/knownIssues.yaml). Each entry needs an alert name and a reason, and optional label patterns narrow the match. An optional `expiresAfter: "YYYY-MM-DD"` turns the exception into a timebomb: it applies through that UTC date, and from the next day a matching firing fails the step again. When the underlying issue is fixed, delete the entry instead of extending the date, and review whether the issue is really still open before renewing one. This only changes how CI classifies the alert; Azure Monitor firing and notification routing are unaffected.

#### Alert metric history

Every alert in the report, including known issues, has an expandable **Metric history** pane showing the signal the alert evaluates, across all matching series rather than only the ones that fired. It is collected automatically for PromQL alerts.

![Alert card before metric history](images/alert-metric-history-before.png)

![Alert metric history with threshold and recorded firing shading](images/alert-metric-history-after.png)

![Alert metric history on mobile](images/alert-metric-history-after-mobile.png)

Some things to keep in mind when reading it. The shaded band is the firing interval Azure recorded for that alert card, not a threshold crossing inferred from the data, and not a claim that every plotted series fired. Missing samples are gaps, not zeros. The graph is a historical query rather than a replay of the alert's evaluations, so ingestion delay and later rule changes can make it differ slightly from what fired. An expression the extractor cannot take apart safely is queried unchanged and labelled as fallback output, and alerts without PromQL, empty results, and query errors get an explanation instead of disappearing. All returned series are kept, so alerts over high-cardinality labels can produce large pages.

If you change alert expressions, the extractor and its repository-wide golden fixture live in [`test/util/alertdiagnostics`](../../test/util/alertdiagnostics). Regenerate the fixture from `test/`, review the diff by reading the extracted signals, and then run the tests:

```sh
UPDATE=1 go test ./util/alertdiagnostics -run '^TestRepositoryCorpus$' -count=1
go test ./util/alertdiagnostics ./cmd/aro-hcp-tests/gather-observability
```

Syntactic validity does not prove that an extracted signal explains its alert, which is why the diff needs a human.

#### Utilization and resource history

The Utilization tab shows how much of the underlay nodes' CPU and memory is actually used and by which workloads. It exists to support a human decision about whether node SKUs are oversized; it is evidence, not a recommendation to remove capacity.

![Node capacity treemap with explicitly unused and unknown capacity](images/utilization-desktop.png)

![Mobile cluster utilization summaries](images/utilization-mobile.png)

The report picks a handful of snapshots across the run: each cluster's CPU and memory peak minute, plus the overall CPU and memory peaks weighted by capacity. Every snapshot shows all clusters at that same instant, so these are not independent per-node or per-pool peaks. In the treemap each node's area is proportional to its physical capacity, and unused or unknown capacity is shown explicitly. Collection covers the underlay clusters the regional workspace advertises, not customer worker clusters. DEV CI workspaces belong to a single job, but in shared environments the numbers show regional load during the test interval, not load caused by this run.

The Resource History tab keeps every evaluated minute instead of only the peaks, for the fleet or a chosen cluster, pool, or node, and plots CPU, memory, and SWIFT-NIC capacity against usage and assigned requests.

![Minute resource history with linked charts and scope selectors](images/resource-history-desktop.png)

![Resource history on mobile](images/resource-history-mobile.png)

Requests here are sums of declared container requests, not the scheduler's effective reservations, so they say nothing certain about whether new pods would fit, and container working set does not reconcile exactly with whole-node load. Anything the collector could not measure is shown as a gap or flagged as unknown, never filled with zero or interpolated. Where request totals are incomplete the chart draws a separate dashed "Partial requests (lower bound)" series instead of discarding what was observed. Warnings about incomplete data appear in a collapsed **Data quality** section.

To iterate on the UI against saved data, render an existing `utilization.json` locally without Azure access:

```bash
./test/aro-hcp-tests gather-observability render-utilization \
  --input utilization.json --output /tmp/utilization-preview
```

This writes `utilization-summary.html` and `resource-history-summary.html`. The synthetic fixtures `utilization-synthetic.json` and `utilization-history-synthetic.json` in `test/cmd/aro-hcp-tests/gather-observability/testdata/` work as input if you have no real artifact at hand.

## Modifying CI Configuration

ARO HCP Prow job definitions live in `openshift/release`, not in this repository. Under `ci-operator/config/Azure/ARO-HCP/` are the ci-operator configs, and the step registry is under `ci-operator/step-registry/aro-hcp/`. The Prow job manifests under `ci-operator/jobs/Azure/ARO-HCP/` are generated from the configs and must not be edited by hand; after changing a config, run `make update` in the release repo so the generated files stay in sync.

Two things on the ARO HCP side have to move together with job names. `config/config.msft.clouds-overlay.yaml` maps public-cloud environments to the `prowJobName` of their EV2 gating job, and `test/e2e-pipeline.yaml` passes `PROW_JOB_NAME` into EV2 gating. Renaming a job on one side only leaves the rollout path pointing at a job that no longer exists, even though each YAML file still looks valid on its own. See [CI EV2 Integration](ev2-integration.md) for how that gating works and [CI Image Lifecycle](image-lifecycle.md) for the image build jobs.

Changes to the slots and subscriptions that E2E jobs run against are not made in `openshift/release`. To add or change slot assets and their catalog entries, see [Managing Slot Assets](slot-assets.md#managing-slot-assets); to change how many concurrent runs a subscription can support, see [Changing Capacity](e2e-capacity.md#changing-capacity).

## Troubleshooting

### Image-refresh job alerts

The `ProwCITrackedJob*` alerts watch the three image-updater periodics that publish refreshed component images (`add-ons`, `control-plane`, `observability` — the jobs kept the pre-imgctl-rename `image-updater` prefix). Their metrics come from the tenant-quota collector; when one fires, the images that job publishes are drifting from main. For per-build results, `prow_ci_tracked_job_last_run_info` carries the latest run's build ID, result and classified failure reason.

Job history on Prow: [add-ons](https://prow.ci.openshift.org/job-history/gs/test-platform-results-public/logs/periodic-ci-Azure-ARO-HCP-main-image-updater-image-updater-add-ons), [control-plane](https://prow.ci.openshift.org/job-history/gs/test-platform-results-public/logs/periodic-ci-Azure-ARO-HCP-main-image-updater-image-updater-control-plane), [observability](https://prow.ci.openshift.org/job-history/gs/test-platform-results-public/logs/periodic-ci-Azure-ARO-HCP-main-image-updater-image-updater-observability). Alert labels carry the job name lowercased, which Prow does not resolve; use these links.

- `ProwCITrackedJobStalled` — no completed run past the job's stall threshold (26h add-ons, 10h control-plane, 14h observability; the longest scheduled gap plus 2h). Check the job's history on Prow: it may have stopped being scheduled, or its runs are not reaching a terminal state (aborted, or never got a pod).
- `ProwCITrackedJobSeriesAbsent` — the collector is healthy but the job has no completed-run series and no run executing. The job was renamed or removed, its Prow history was garbage-collected, or its latest run is waiting for a pod. A stall that passes about 24h also lands here for every tracked job: Prow drops the series at about 24h, Stalled resolves, and this fires in its place — treat a SeriesAbsent following a Stalled as the same incident, not a new one.
- `ProwCITrackedJobRunStuck` — a run has been executing past 30 minutes (it notifies 15 minutes later); recent runs take 6-10. Time waiting for a pod is not counted, so this points at the run itself. Check the running build on Prow. A run stuck *before* its pod starts is not seen by this rule: for add-ons, SeriesAbsent catches it within about an hour or two of the scheduled run; for control-plane and observability, Stalled does at 10h or 14h.
- `ProwCITrackedJobRepeatedFailures` — the last N completed runs failed (N set in `alerting.bicep`, default 2; for the daily add-ons job that means roughly two days of failures). While it fires, images keep drifting; find the first failing build in the history for the root cause. A successful run resolves it within about 10 minutes; a 30-minute lookback keeps it held only while the series is missing (the daily add-ons gap). If it resolves with no successful run in the Prow history, a collector restart reset the streak — the alert returns on the next failure.

`ProwCICollectionStale` covers collector outages. The tracked-job rules are gated on collection freshness and resolve during one; a firing tracked-job alert that resolves while `ProwCICollectionStale` is firing is the outage, not a recovery.

### Image bumper PR alerts

`ImageBumperPROpenTooLong` fires a non-paging warning when the most recent successful poll observes an open `aro-hcp-robot[bot]` PR on a `bot/image-updater-*` bundle branch past 24 hours from its GitHub creation timestamp (so a PR that closes between hourly polls does not alert). Force-pushes, head refreshes, and retests do not reset its age, and merging or closing the PR resolves the alert.

Triage:

1. Open the PR linked in the alert annotation (`html_url`, or `https://github.com/Azure/ARO-HCP/pull/<pr_number>`).
2. Inspect `image_bumper_pr_info` for the current `blocker`. `ready` means the PR is unblocked for this bot's merge policy: no conflicts, no `do-not-merge/*` label, hard-required `ci/pipeline-gate` green, the always-run non-optional presubmits (`ci/prow/test-unit`, `ci/prow/verify`, `ci/prow/lint`, `ci/prow/config-change-detection`, `ci/prow/podman-mega-linter`) green, the branch-protection required-if-present contexts green when they appear (`change-detection`, `lint`, `mega-linter`, `test`, `validate_bicep`, `test-grafana-script`, `test-prometheus-rules`, `CodeQL Analysis / Analyze (go)`, `CodeQL Analysis / Analyze (python)`), and every conditional non-optional presubmit that appears on the head green (for example `ci/prow/e2e-parallel`, `ci/prow/e2e-parallel-inplace-upgrade`, `ci/prow/e2e-images`, `ci/prow/images`, `ci/prow/api-validation`). `ci/prow/e2e-parallel` is selected by the pipeline controller, so an absent second-stage run is not an obligation; a failing or pending one that does appear is. Tide ignores the optional presubmits (`ci/prow/alert-gate`, `ci/prow/grafana-preview`) and the optional regex class (`multi-pr-.*` and the two human approvals context), and it counts a required context that never posted as unsuccessful. Approval labels are not required by the bot's Tide query; a detail lookup failure reports that PR's blocker as `unknown`, not the poll as failed, and `image_bumper_prs_detail_failures_total{kind}` names the failing lookup. A `do-not-merge/*` label reports `hold` ahead of the CI verdict, and both of this repository's main merge queries exclude PRs carrying the hold, work-in-progress, or invalid-owners-file labels, so a held PR cannot be merged. Hold comes from the detail response when available, falls back to the list response when the detail lookup fails, and the CI lookups are skipped while a hold is confirmed.
3. Check whether an unreviewed head refresh or stale-hold cancellation is waiting on the next scheduled publisher run, or clear a human hold / rebase / approve as needed.
4. `ImageBumperPRsCollectionStale` covers collector outages, incomplete polls, and absent collection metrics (for example after rolling out an older exporter) plus GitHub API rate limits; while it fires, `ImageBumperPROpenTooLong` resolves without treating open PRs as closed. If rate-limited, store a read-only GitHub token in `opstool-kv-usw3` and set `opstool.tenantQuota.imageBumperPRs.tokenKeyVaultSecretName` in [`config/config-dev-ci.yaml`](../../config/config-dev-ci.yaml).

### Job stuck pending

Check for general OpenShift CI load or incidents first, and confirm the job landed on the build-farm cluster you expect. If the problem is widespread or unrelated to ARO HCP configuration, escalate to the OpenShift CI team.

If the job is running but sitting in its first step, it may be waiting for a slot. Jobs that lease slots wait for capacity when every candidate pool is exhausted; how acquisition, waiting, and failure behave is described in [Acquire, persist, fail, release](../../test/cmd/aro-hcp-tests/slot-manager/DESIGN.md#acquire-persist-fail-release), and the `aro-hcp-lease-acquire` log shows what it is waiting on. A slot that is admitted but then fails is covered in [When Admission Fails](slot-assets.md#when-admission-fails).

### Test failures in E2E jobs

First identify which execution mode failed (DEV PR, higher-environment PR, EV2 gating, or periodic), then decide whether the failure looks like product behaviour, environment drift, slot exhaustion, or a flaky test. [CI Execution](execution.md) says what each job could realistically validate, which often settles the first question.

### Cleanup failures

First separate strict per-test cleanup, where a failure is meant to be loud, from periodic cleanup, where it is best-effort; [CI Cleanup](cleanup.md) explains the difference. Before concluding the cleanup code is wrong, check for deny assignments on managed resource groups, resource locks, and an RP or other owner that is missing.

### Getting help

- Build-farm or Prow infrastructure issues: [`#forum-ocp-testplatform`](https://redhat.enterprise.slack.com/archives/CBN38N3MW).
- ARO HCP test failures: the development or SRE owners of the affected component.
- CI configuration changes: a PR to `openshift/release`, with the OpenShift CI reviewers involved as needed.

## Key Job Families And Source Of Truth

All configs are under `ci-operator/config/Azure/ARO-HCP/` in `openshift/release`. The file name suffix after `Azure-ARO-HCP-main` is the variant, and it appears in the Prow job name. This list is only an orientation aid; the configs are authoritative.

| Family | Job names | Config |
| --- | --- | --- |
| PR checks and image builds | `pull-ci-Azure-ARO-HCP-main-{images,test-unit,lint,verify,...}` | `Azure-ARO-HCP-main.yaml` |
| DEV PR E2E | `pull-ci-Azure-ARO-HCP-main-e2e-parallel*` (workflows `aro-hcp-local-e2e`, `aro-hcp-local-e2e-upgrade`) | `Azure-ARO-HCP-main.yaml` |
| Higher-environment PR E2E | `pull-ci-Azure-ARO-HCP-main-{integration,stage,prod}-e2e-parallel*` (workflow `aro-hcp-persistent-e2e`) | `Azure-ARO-HCP-main.yaml` |
| Postsubmit image promotion, global and dev-ci infrastructure | `branch-ci-Azure-ARO-HCP-main-{images,images-push-postsubmit,ci-images-push-postsubmit,global-pipeline-postsubmit,dev-ci-pipeline-postsubmit}` | `Azure-ARO-HCP-main.yaml` |
| CI base images | `*-baseimage-generator-*` | `Azure-ARO-HCP-main__baseimage-generator.yaml` |
| EV2 gating E2E | `branch-ci-Azure-ARO-HCP-main-e2e-*` | `Azure-ARO-HCP-main__e2e.yaml` |
| Periodic E2E | `periodic-ci-Azure-ARO-HCP-main-periodic-*` | `Azure-ARO-HCP-main__periodic.yaml` |
| Periodic cleanup | `periodic-ci-Azure-ARO-HCP-main-periodic-cleanup-*` | `Azure-ARO-HCP-main__periodic-cleanup.yaml` |
| Periodic provision health checks | `periodic-ci-Azure-ARO-HCP-main-periodic-healthcheck-*` | `Azure-ARO-HCP-main__periodic-healthcheck.yaml` |
| Image updater | `periodic-ci-Azure-ARO-HCP-main-image-updater-*` | `Azure-ARO-HCP-main__image-updater.yaml` |

## See Also

- [CI Overview](README.md)
- [CI Execution](execution.md)
- [CI Cleanup](cleanup.md)
- [CI Image Lifecycle](image-lifecycle.md)
- [CI EV2 Integration](ev2-integration.md)
- [E2E Testing In CI](e2e-testing.md)
