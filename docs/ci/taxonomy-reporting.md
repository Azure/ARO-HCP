# CI Failure Taxonomy Reporting

**Status:** proposed design for [ARO-31234](https://redhat.atlassian.net/browse/ARO-31234), written to guide [ARO-28153](https://redhat.atlassian.net/browse/ARO-28153) (classification certainty) and [ARO-28142](https://redhat.atlassian.net/browse/ARO-28142) (weekly taxonomy breakdown). Anything this page calls *proposed* does not exist yet. Filing tickets for recurring failures and routing them to teams is a separate design: [Automated CI Failure Triage And Routing](taxonomy-auto-routing.md).

## Why This Exists

When a CI failure is analyzed by the LLM, it gets a taxonomy classification. The **L1 category** says where the failure came from: Azure Problems, Deployment Failures, Product Failures or Test Reliability. For Product Failures, an **L2 subcategory** names the component responsible, such as Cluster Service or HyperShift. A **confidence** score from 0 to 1 says how sure the model is. The definitions and the confidence bands are kept in one place, the hcpctl prompt [`45_taxonomy_classification.md`](../../tooling/hcpctl/pkg/agent/prompts/system/45_taxonomy_classification.md), and this page does not repeat them.

Two reports are supposed to be built on these classifications. ARO-28153 asks for **classification certainty**: of the in-scope runs that failed, the share whose failures we can attribute with confidence. It is reported per environment over a rolling seven days, and the target is 95% sustained for 30 days. ARO-28142 asks for a **weekly breakdown**: how many failures fell into each L1 category, how that changed from the week before, and which top failure patterns belong to which category, all included in the Slack report.

Both tickets assume the Release Dashboard computes and shows these numbers. The Release Dashboard runs the analysis, keeps its results, and runs in the Microsoft tenant. The problem is the denominator. "In scope" means rollout gating runs, Tide batch runs, and stage and prod periodic runs; presubmits are left out because analyzing them would cost too much ([ARO-28136](https://redhat.atlassian.net/browse/ARO-28136)). The Release Dashboard only knows about the gating runs it analyzes. It has no record of periodic runs, so it cannot count the failed runs that certainty divides by.

The CI run data that does cover every run type is already in Azure Data Explorer (ADX). The tenant-quota collector on the [opstool cluster](opstool.md) writes one row per Prow run to `ciJobOutcomes` and one row per test or pipeline step to `ciTestResults`. Both tables are in the `ServiceLogs` database of the dev Kusto cluster `hcp-dev-us-2`. The ADX CI Health dashboard that is replacing CIHealth reads from them ([AROSLSRE-2673](https://redhat.atlassian.net/browse/AROSLSRE-2673), [AROSLSRE-2778](https://redhat.atlassian.net/browse/AROSLSRE-2778)). This page is about how the classifications get there, what computes the two numbers, and where people read them.

## Decisions

Every row is proposed and open for review unless it says otherwise.

| Question | Decision | Why |
| :------- | :------- | :-- |
| Where classifications are stored for reporting | A copy in `ciTestClassifications` in `hcp-dev-us-2`/`ServiceLogs`, written by the tenant-quota collector | It is the only store that also holds the denominator, and it uses the same key as `ciTestResults`. The table was added in [Azure/ARO-HCP#8569](https://github.com/Azure/ARO-HCP/pull/8569); nothing writes to it yet. |
| Source of truth | The Release Dashboard | Reporting reads only the copy, never the Release Dashboard's own database. A lost or broken copy can be rebuilt by pulling again. |
| What is copied | Completed analyses only. Failed or skipped analyses produce no row. | A missing row then always means "not classified", so readers never need a status filter. Agreed in [ARO-31233](https://redhat.atlassian.net/browse/ARO-31233) (2026-12-14). |
| What computes the numbers | KQL stored functions in `ServiceLogs`, deployed from this repository | The dashboard, the weekly report and hcpctl call the same definition, so their numbers match. |
| When a failed run counts as certain | When it has at least one failed test and every failed test has a classification with a non-null confidence of at least 0.7 | See [The Run-Level Rule](#the-run-level-rule). |
| How results are grouped | Per environment and per run type (family), never one blended figure. The 95% target is judged separately for each environment within each family that is analyzed. | Gating, periodic and batch runs are classified on different schedules. A blended figure would hide that. |
| Where the dashboard lives | A Taxonomy page on the ADX CI Health dashboard | That dashboard replaces CIHealth, and Red Hat readers already have access to it. |
| Where the weekly numbers go | A taxonomy section in ChaiBot's Sunday and Monday CI Health report | It is the only report that reaches both Red Hat and Microsoft Slack today. |
| How classifications cross tenants | **Chosen 2026-12-15.** A controller in the tenant-quota collector pulls them from the Release Dashboard and writes them with the collector's own identity. | The Release Dashboard never writes to the cluster, so it does not depend on dev infrastructure or on this table's schema, and every write to the CI tables stays in one process. See [How Classifications Get There](#how-classifications-get-there). |

## How It Fits Together

Classifications cross the tenant boundary once, when the collector reads them. After that, every reader uses the same functions.

```mermaid
flowchart LR
  subgraph msft["Microsoft tenant"]
    RD["Release Dashboard<br/>(runs the analysis)"]
  end
  subgraph rh["Red Hat tenant: hcp-dev-us-2 / ServiceLogs"]
    CLS[("ciTestClassifications")]
    RUNS[("ciJobOutcomes<br/>ciTestResults<br/>ciFailurePatterns")]
    FN["taxonomy functions<br/>(proposed)"]
  end
  COL["tenant-quota collector<br/>(opstool)"]
  DASH["ADX CI Health dashboard<br/>Taxonomy page (proposed)"]
  BOT["ChaiBot weekly report"]
  RD -. "completed analyses,<br/>pulled every 5 minutes" .-> COL
  COL -. "writes classifications" .-> CLS
  COL -- "writes every run and test" --> RUNS
  CLS --> FN
  RUNS --> FN
  FN -- "tile queries" --> DASH
  FN -- "queries" --> BOT
```

*Dotted arrows and boxes marked proposed do not exist yet. The table does, but nothing writes to it until the collector's new controller does.*

## Data

`ciTestClassifications` holds one row per completed analysis of one failed test in one run. Its definition is in [`ciTestClassifications.kql`](../../dev-infrastructure/modules/logs/kusto/tables/ciTestClassifications.kql). A proposed controller in the tenant-quota collector writes it, from rows it reads from the Release Dashboard (see [How Classifications Get There](#how-classifications-get-there)).

Rows join to `ciTestResults` on `buildId`, `source` and `testId`. That triple is a join key, not a unique key. `ciTestResults` writes one row per result, and a test can report several failures under the same triple. So count failed tests with `distinct buildId, source, testId`.

- `buildId` is the Prow run ID.
- `source` says which artifact the result came from: `e2e`, `rp-provision`, `rp-upgrade` or `observability`. It is part of the key because an upgrade job runs the provisioning steps twice, once under `rp-provision` and once under `rp-upgrade`, and both runs share step names.
- `testId` is the hex SHA-256 of the test or step name, exactly as the collector records it in `ciTestNames`. The Release Dashboard has to hash the same string, or its rows will not join to anything.

Here are both halves of the contract. The first is a row as the collector writes it. It is illustrative, because nothing writes to the table yet:

```json
{
  "buildId": "2131806541760696320",
  "source": "e2e",
  "testId": "33fa81e5bca97099be5f97b509336d22b9894eabc2789b4721325a2ab192ab80",
  "l1Category": "Deployment Failures",
  "l2Subcategory": "",
  "confidence": 0.9,
  "analyzedAt": "2026-12-12T19:05:00Z"
}
```

The second is the table as it is declared in Kusto:

```kql
.create-merge table ciTestClassifications (
    buildId: string, source: string, testId: string,
    l1Category: string, l2Subcategory: string, confidence: real, analyzedAt: datetime
)
```

Look at what the row leaves out. It carries no job name, test name, environment or run type, because those come from joining `ciJobOutcomes` and `ciTestNames`. It carries no status, because only completed analyses are copied. It does not say which analyzer produced it, because the Release Dashboard is the only one feeding the table today. If a second analyzer starts writing, a `producer` column can be added with `.create-merge` without rewriting existing rows.

Rows are only ever appended. When a test is analyzed again, the new row sits next to the old one, and readers keep the row with the latest `analyzedAt`. `l2Subcategory` is set only when `l1Category` is Product Failures. A null `confidence` means the model reported none, which is not the same as 0. The table keeps 90 days of data, like the rest of `ServiceLogs`.

The change that added the table also added a `ciTables` script, which bundles new CI tables into a single script resource. So far it holds only this table. Kusto allows at most 50 script resources per cluster, so adding tables or functions to that bundle does not use up another slot.

## Proposed Functions

The two numbers should be defined once, as KQL stored functions deployed with the table. The dashboard tiles, the ChaiBot report and anyone typing in Kusto then get the same answer. None of these functions exist yet, and the names are suggestions:

| Function | Returns |
| :------- | :------ |
| `ciTestClassificationsLatest(asOf = now())` | The latest row for each `buildId`, `source` and `testId` among the rows that had reached ADX by `asOf`, judged by ingestion time, not `analyzedAt`. Every other function reads through this one. |
| `ciTaxonomyRuns(start, end)` | One row per in-scope run that started in the window, with its environment and family. |
| `ciClassificationCertainty(start, end, threshold = 0.7, asOf = end + 1d)` | For each environment and family: failed runs, certain runs, certainty, and how many runs were not certain for each reason (no failed test recorded, a test with no classification, a test with null confidence, a test below the threshold). It reads only the rows, in every table it uses, that had reached ADX by `asOf`. |
| `ciTaxonomyBreakdown(start, end)` | For each L1 category, and for each L2 subcategory within Product Failures: a weighted count and share of failed runs, in the window and in the window before it. See [The Breakdown](#the-breakdown). |
| `ciTaxonomyTopPatterns(start, end, top = 10)` | The `top` pattern keys with the most in-scope failed runs in the window. For each: its failed runs, its failure text, the L1 that carries most of its weight (or *Unclassified*, when unclassified failures carry most of it), and that part's share of the pattern's weight. See [The Breakdown](#the-breakdown). |
| `ciTaxonomyReviewQueue(start, end, threshold = 0.7)` | Failed tests with no classification, a null confidence, or a confidence below the threshold, for people to review. |

Several details here are easy to get wrong:

- **Environment.** The dashboard works out a run's environment from its job name, in the base query [`_envMap.kql`](../../tooling/tenant-quota/dashboards/ci-health/base/_envMap.kql). Integration, stage and prod `e2e-parallel` jobs map to `int`, `stg` and `prod`, any other `e2e-parallel` job maps to `dev`, and everything else is `other`. The taxonomy functions must use exactly this rule, or the two pages will disagree. The cleanest fix is to move the rule into a stored function that both use.
- **Family and scope.** Use the collector's `ciJobOutcomes.family` column, which tells `gating`, `batch`, `periodic` and `presubmit` apart by Prow URL and job name. The dashboard works family out from the job name prefix and so counts batch runs as presubmits. `family` marks every `periodic-` job as periodic, including the integration periodics, but only stage and prod periodics are in scope. The in-scope filter is therefore `family in ("gating", "batch") or (family == "periodic" and env in ("stg", "prod"))`.
- **Window.** Place a run in a window by its `startedAt`, as the dashboard does, not by when it finished.
- **History as it was reported.** Certainty for a past window counts only the rows that had reached ADX a day after the window ended, judged by ingestion time, in every table it reads. A day covers a run still going when the window closed (the longest in-scope run from 2026-11-14 to 2026-12-14 took about 3.5 hours), its analysis, and the ten-minute copy. `analyzedAt` cannot be the cutoff, because a classification analyzed inside the window can be copied after it ends. With this cutoff, a reanalysis raises certainty from the window it lands in, not retroactively, and recomputing a window gives the figure that was reported. The 30-day target is judged only on windows that ended at least a day earlier. The report and the dashboard mark a younger window as provisional. Passing a later `asOf` shows history with every reanalysis applied, which suits the review queue but not the target.
- **Null confidence.** In KQL, `null >= 0.7` is null, not false, so `countif(confidence >= t) == n` and `countif(confidence < t) == 0` disagree about a null. Test for null explicitly: a null confidence makes the run not certain, has its own reason in the certainty function, and puts the test in the review queue.
- **Aborted runs.** Every aborted run has `failed == true`; there were 261 of them from 2026-11-14 to 2026-12-14. Exclude `overallResult == "ABORTED"`, as the dashboard does, or aborted runs will be counted as unexplained failures.
- **Unknown categories.** [`taxonomy.go`](../../tooling/utilitytypes/taxonomy/taxonomy.go) lists seven L2 values, Kube Applier among them. Older lists, including the Jira labels from [ARO-28139](https://redhat.atlassian.net/browse/ARO-28139), have six. The functions should report any value they do not recognize as it is, not drop it.
- **Validation.** The `ciTables` script depends only on the database, not on the other CI table scripts, and `make verify-kql` runs files in sorted order. Declare the functions with `skipvalidation = "true"`, as `ciFailurePatternActive()` is declared, so they can reference tables created by other scripts.

## The Run-Level Rule

Certainty is counted per run, but classifications are made per test, so the metric needs a rule for runs with several failed tests. There are three candidates. A run could count as certain when **every** failed test has a confident classification, when **any** of them does, or when the **first** one to fail does. This design picks **every**, because certainty is supposed to mean we understand why the run failed. A run with one failure nobody can explain is not understood.

Stated exactly, a failed run is certain when it has at least one failed test, and every distinct failed test (`buildId`, `source`, `testId`) has a latest classification whose confidence is not null and is at least the threshold. The "at least one" clause matters: without it, "every" is trivially true for a run that recorded no failed test.

The choice matters less than it sounds, and the data shows how much. From 2026-11-14 to 2026-12-14, leaving out aborted runs, there were 77 failed gating runs. 33 had exactly one failed test, 8 had two to five, 14 had more than five, and 22 had none recorded (see [What The Numbers Will Show At First](#what-the-numbers-will-show-at-first)). Of the 54 failed stage and prod periodic runs, 33 had one, 14 had two to five, 3 had more than five, and 4 had none. The rule only changes the result for runs with more than one failed test, which is a little over a third of the runs that recorded any failure. [How The Numbers Were Measured](#how-the-numbers-were-measured) has the query.

Here is a worked example. Gating run `2131806541760696320` is `branch-ci-Azure-ARO-HCP-main-e2e-integration-e2e-parallel`, which started 2026-12-12 at 17:41 UTC. It failed two `e2e` tests:

| Test | What failed | Classification (illustrative) |
| :--- | :---------- | :---------------------------- |
| Customer should be able to create node pools with ARM64-based VMs | `AuthorizationFailed` on `Microsoft.Compute/virtualMachines/reapply/action`, the missing permission tracked in [ARO-30590](https://redhat.atlassian.net/browse/ARO-30590) | Deployment Failures, 0.9 |
| Customer should upgrade and update a nodepool from 4.20.z to 4.20.zLatest | Node pool upgrade verification timed out with the release images unchanged | Product Failures / HyperShift, 0.6 |

Under the **every** rule, this run is not certain, because the upgrade failure falls below the 0.7 threshold. It appears in the review queue as one item. Under the **any** rule, the run would count as certain even though nobody has explained one of its two failures. The 0.7 default is where the prompt's confidence bands go from "plausible but evidence is indirect" to "evidence is clear". It is a function parameter, so a reader can try other thresholds without a deploy.

## The Breakdown

ARO-28142 asks for the count and share of failures in each L1 category. A run with 82 failed tests should not outweigh 82 runs with one failure each, so the breakdown counts failed runs, not failed tests. It borrows the weighting of the dashboard's "Where to start" table in [`failure-budget.kql`](../../tooling/tenant-quota/dashboards/ci-health/kql/overview/failure-budget.kql), with one change.

- Each in-scope failed run is worth 1.
- A run with failed tests splits its 1 evenly across its distinct failed tests. Each test's part goes to the L1 category of its latest classification, whatever the confidence. A test with no classification puts its part in *Unclassified*.
- A run with no failed test recorded puts its whole 1 in *No failed test recorded*. This is the change: the dashboard's weighting divides only by runs that have at least one failed test, so it leaves these runs out.

A category's weighted count is the sum of its parts, and its share is that count divided by the number of failed runs. The L1 categories, *Unclassified* and *No failed test recorded* then add up to 100%. In the example above, Deployment Failures and Product Failures each get 0.5 of the run. L2 shares are shares of the Product Failures count, not of all failed runs.

Confidence is deliberately left out of the breakdown. The breakdown answers "what kind of failures are we seeing" using the best guess available for each failure. Certainty answers "how sure are we". Applying the threshold in both would count low confidence twice. The weekly report shows each category's weighted count rounded to a whole number, its share, and how the share changed from the week before.

To cross-reference failure patterns, which ARO-28142 asks for, join on the same key. `ciFailurePatterns` has `buildId`, `source` and `testId` too, so each failed test's classification lands in the pattern of its failure. A classification belongs to a failed test in a run, so a pattern's L1 has to be built from its failures, and they are not spread evenly. When cluster creation stalled in a PROD gating run on 2026-11-18, about 50 tests failed under one pattern key. Weight them as the breakdown weights a run: each of the pattern's runs counts 1, split among the pattern's failed tests in that run. Tag the pattern with the L1 that carries most of that weight. Counted per failed test instead, one stalled run would decide the tag. Read patterns through `ciFailurePatternActive()`, as the dashboard does. `ciTaxonomyTopPatterns()` returns the tagged patterns, so the weekly report relays them instead of joining and weighting pattern rows itself.

## What The Numbers Will Show At First

Two gaps are already visible in the data, and the first reports will show them. Both reasons for grouping by environment and family come from here.

**Failed runs with no failed test.** From 2026-11-14 to 2026-12-14, 22 of the 77 failed gating runs had no failed row in `ciTestResults`. 13 of them came from the integration `e2e-parallel-all` job. A per-test classification cannot cover such a run, so under the rule above it is never certain, and that alone caps gating certainty at about 71%. The certainty function should report these runs as a separate reason ("no failed test recorded") so the cause is visible. Before the 95% target can mean anything, someone has to find out what these runs fail on. It could be a step the collector does not parse, or a run-level failure that needs a run-level classification.

**Run types without analysis.** Only gating runs are analyzed today. Periodic analysis is [ARO-28430](https://redhat.atlassian.net/browse/ARO-28430) and batch analysis is [ARO-28327](https://redhat.atlassian.net/browse/ARO-28327); neither has started. There is also no batch run data to measure against. `ciJobOutcomes` has 73 batch rows, all from 2026-09-16 to 2026-09-18, and none since. Yet Tide merges ARO-HCP pull requests in batches of up to five (`batch_size_limit` in `openshift/release` `core-services/prow/02_config/_config.yaml`), and the collector lists `pr-logs/pull/batch/`. Until analysis covers periodic runs and batch runs are collected again, periodic certainty will read close to zero and batch will have no row at all. Reporting per family shows this plainly instead of letting it drag down a blended figure.

## Where People Read It

**Dashboard.** The proposal is a Taxonomy page on the ADX CI Health dashboard in [`tooling/tenant-quota/dashboards/ci-health/`](../../tooling/tenant-quota/dashboards/ci-health/). It would show certainty by environment and family against the 95% target with the trend, L1 share by week, L2 share for Product Failures, and the review queue. Tiles would drill through to the existing Run log and Test detail pages. The dashboard is kept as code, with render tests and a live check against dev. Red Hat readers already have Viewer access through the cluster's viewer group in [`config/config.yaml`](../../config/config.yaml). Microsoft readers cannot open the page today. Giving them access is separate work, worth doing only if Microsoft stakeholders need the interactive page.

**Weekly report.** ChaiBot's aro_ops persona posts a daily CI Health report to Slack, read by both Red Hat and Microsoft. On Sundays and Mondays it covers the previous seven days. The proposal adds a taxonomy section to that weekly version. It would show certainty for each environment and family against the target, the L1 breakdown with its week-over-week change, and the top patterns tagged with their L1. The report reads CIHealth today, and [AROSLSRE-2404](https://redhat.atlassian.net/browse/AROSLSRE-2404) is moving it to Kusto. ChaiBot can already read the cluster. Two things must hold:

- The section must relay the functions' precomputed numbers. The model must not work them out itself.
- The section has to stay small. On 2026-12-15, ChaiBot ran read-only queries against `ServiceLogs`, and the figures it reported matched the cluster. Its queries return a limited number of rows and add minutes to a report that runs on a time budget. That suits a handful of precomputed function calls, not raw rows or work per pattern.

The Release Dashboard and Grafana were also considered as places to read these numbers, and both were rejected. A Release Dashboard page would have the same denominator gap and would compute certainty in a second place. INT, STG and PROD Grafana are not a dependable place for Red Hat readers ([ARO-28069](https://redhat.atlassian.net/browse/ARO-28069)), and dev Grafana has no ADX data source.

## How Classifications Get There

The Release Dashboard runs in the Microsoft tenant, and `hcp-dev-us-2` is in the Red Hat tenant. Classifications cross by pull. A proposed controller in the tenant-quota collector ([`tooling/tenant-quota`](../../tooling/tenant-quota/)) asks the Release Dashboard every 5 minutes for completed analyses it has not yet copied, and writes them into `ciTestClassifications` with the identity it already uses for the other CI tables. The Release Dashboard never writes to the cluster. The endpoint returns only the fields in [Data](#data), for completed analyses, and never raw analysis output or logs. Who may read it, and how, is part of ARO-31427.

Four properties of the copy matter to anyone reading it:

- **Freshness.** A row lands about ten minutes after its analysis finishes: the poll interval plus Kusto's queued-ingestion batching, which defaults to at most 5 minutes and is not overridden for `ServiceLogs`.
- **Backfill.** On an empty table, the controller starts 90 days back, the same as the table's retention.
- **No gaps.** The endpoint pages in the order analyses became visible on the Release Dashboard, not by `analyzedAt`, so an analysis committed late is still returned. The collector moves its checkpoint forward only after Kusto reports the batch ingested, so a failed ingestion or a restart replays the page instead of skipping it.
- **Duplicates.** A replay can write a row twice. Every reader keeps the latest row per key, so a duplicate changes nothing.

The Release Dashboard side is [ARO-31427](https://redhat.atlassian.net/browse/ARO-31427), and the controller is [ARO-31428](https://redhat.atlassian.net/browse/ARO-31428).

## Limits

- `hcp-dev-us-2` is a development cluster with no availability commitment. Schema and function changes reach it only through the `global-pipeline-postsubmit` Prow job, which is slower than editing a dashboard tile.
- Ninety days of retention covers the seven-day window and the 30-day target, but not year-over-year trends. A weekly summary table with longer retention can be added if anyone needs one.
- The copy trails the Release Dashboard by about ten minutes, the poll interval plus ingestion. A classification that is re-run shows its new value after the next poll.
- If the collector cannot read from the Release Dashboard, the copy stops growing, and certainty reads low rather than missing until the collector catches up.
- Classification is per test, so this design cannot attribute failed runs that recorded no failed test. It can only count them.
- Microsoft readers see the Slack numbers, not the dashboard, unless they are given access to it ([Where People Read It](#where-people-read-it)).
- An LLM writes the Slack report. Keeping the model to relaying precomputed figures limits the risk, but does not remove it.

## How The Numbers Were Measured

The run counts on this page come from this query, run against `hcp-dev-us-2`/`ServiceLogs` on 2026-12-14. Change the dates to re-derive them. Drop the `failed` filter and count `overallResult == "ABORTED"` to get the aborted-run figure.

```kql
let start = datetime(2026-11-14); let end = datetime(2026-12-14);
let envMap = ciJobOutcomes | distinct jobName | extend env = case(
    jobName matches regex @"integration(-canary-arm-endpoint)?-e2e-parallel", "int",
    jobName matches regex @"stage(-canary-arm-endpoint)?-e2e-parallel", "stg",
    jobName matches regex @"prod(-canary-arm-endpoint)?-e2e-parallel", "prod",
    jobName contains "e2e-parallel", "dev", "other");
ciJobOutcomes
| where startedAt between (start .. end) and failed and overallResult != "ABORTED"
| lookup envMap on jobName
| where family == "gating" or (family == "periodic" and env in ("stg", "prod"))
| join kind=leftouter (ciTestResults | where failed
    | summarize failedTests = dcount(strcat(source, "|", testId)) by buildId) on buildId
| extend failedTests = coalesce(failedTests, 0)
| summarize failedRuns = count(), none = countif(failedTests == 0), one = countif(failedTests == 1),
    twoToFive = countif(failedTests between (2 .. 5)), moreThanFive = countif(failedTests > 5) by family
```

For the batch figures, run `ciJobOutcomes | summarize runs = count(), firstSeen = min(startedAt), lastSeen = max(startedAt) by family`.

## Open Questions

1. Do Microsoft stakeholders need the interactive dashboard, or are the weekly Slack numbers enough? (report audience owners)
2. Does ARO-28153 accept the **every** rule and the 0.7 default? (ARO-28153)
3. What do the failed gating runs with no failed test actually fail on, and does the Release Dashboard analyze them? (collector and Release Dashboard owners)
4. Why has `ciJobOutcomes` had no batch rows since 2026-09-18? (collector owner)
5. Should [ARO-28304](https://redhat.atlassian.net/browse/ARO-28304), the earlier plan to merge CIHealth into the Release Dashboard, be closed as superseded by AROSLSRE-2778?

## Follow-Up Work

New work under ARO-28136:

- Taxonomy functions in `ServiceLogs`, bundled into the `ciTables` script and checked by `make verify-kql`, including the shared environment rule.
- The Taxonomy page on the ADX CI Health dashboard.
- The taxonomy section in ChaiBot's weekly report, after AROSLSRE-2404.
- Microsoft reader access to the dashboard, only if open question 1 calls for it.

Tickets to update:

- ARO-28153: compute certainty with the function above and show it on the dashboard and in the report, instead of the "Release Dashboard CI Health section". Record the run-level rule and the threshold.
- ARO-28142: the breakdown and the top patterns' L1 tags come from the functions, and the Slack export is ChaiBot's weekly report.

Already done: [ARO-31233](https://redhat.atlassian.net/browse/ARO-31233) now covers only the table ([Azure/ARO-HCP#8569](https://github.com/Azure/ARO-HCP/pull/8569)), and the Release Dashboard side and the collector controller are ARO-31427 and ARO-31428.
