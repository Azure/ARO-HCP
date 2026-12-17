# CI Failure Taxonomy Reporting

**Status:** proposed design for [ARO-31234](https://redhat.atlassian.net/browse/ARO-31234), written to guide [ARO-28153](https://redhat.atlassian.net/browse/ARO-28153) (classification certainty) and [ARO-28142](https://redhat.atlassian.net/browse/ARO-28142) (weekly taxonomy breakdown). Anything this page calls proposed does not exist yet. Filing and routing tickets is a separate design: [Automated CI Failure Triage And Routing](taxonomy-auto-routing.md).

## Why This Exists

Each analyzed CI failure gets a taxonomy classification ([definitions](../../tooling/hcpctl/pkg/agent/prompts/system/45_taxonomy_classification.md)):

- an L1 category: Azure Problems, Deployment Failures, Product Failures or Test Reliability;
- for a Product Failure, an L2 naming the component at fault;
- a confidence from 0 to 1.

Two tickets ask for reports on these classifications:

- ARO-28153 asks for **classification certainty**: the share of failed in-scope runs whose failures are confidently classified. It is reported per environment over seven days, against a target of 95% sustained for 30 days.
- ARO-28142 asks for a **weekly breakdown** in the Slack report: the failures in each L1, the change from the week before, and the L1 of the top failure patterns.

Certainty is measured over the **in-scope** runs: gating runs, which gate a rollout, Tide batch runs, and stage and prod periodic runs. Presubmits are left out, because analyzing them would cost too much ([ARO-28136](https://redhat.atlassian.net/browse/ARO-28136)). Both tickets assume the Release Dashboard computes these numbers. But it knows only the gating runs it analyzes, so it cannot count the failed in-scope runs that certainty divides by.

ADX can count it. The tenant-quota collector on the [opstool cluster](opstool.md) writes to the `ServiceLogs` database in `hcp-dev-us-2`:

- every `e2e-parallel` run, to `ciJobOutcomes`;
- every test result, to `ciTestResults`.

The ADX CI Health dashboard, which is replacing the CIHealth service, already reads these tables ([AROSLSRE-2778](https://redhat.atlassian.net/browse/AROSLSRE-2778)).

## How It Fits Together

```mermaid
flowchart LR
  RD["Release Dashboard<br/>(runs the analysis)"]
  subgraph adx["ADX: hcp-dev-us-2 / ServiceLogs"]
    CLS[("ciTestClassifications")]
    RUNS[("ciJobOutcomes<br/>ciTestResults<br/>ciFailurePatterns")]
    FN["taxonomy functions<br/>(proposed)"]
  end
  COL["tenant-quota collector<br/>(opstool)"]
  DASH["ADX CI Health dashboard<br/>Taxonomy page (proposed)"]
  BOT["ChaiBot weekly report<br/>(follow-on)"]
  RD -. "classifications of the runs it analyzed<br/>(gating only, today), pulled every 5 minutes" .-> COL
  COL -. "writes classifications" .-> CLS
  COL -- "writes every run and test" --> RUNS
  CLS --> FN
  RUNS --> FN
  FN -- "tile queries" --> DASH
  FN -. "queries" .-> BOT
```

*Classifications are copied once, when the collector pulls them, and every reader then uses the same functions. The dashboard page is the main deliverable; the weekly report is a follow-on step. Dotted arrows and boxes marked proposed or follow-on do not exist yet.*

## How Classifications Get There

A proposed controller in the tenant-quota collector polls the Release Dashboard every 5 minutes and copies the completed analyses it has not copied yet. [ARO-31427](https://redhat.atlassian.net/browse/ARO-31427) covers the Release Dashboard's endpoint, and [ARO-31428](https://redhat.atlassian.net/browse/ARO-31428) covers the controller.

**What the collector writes.** Each row of [`ciTestClassifications`](../../dev-infrastructure/modules/logs/kusto/tables/ciTestClassifications.kql) is one completed analysis of one failed test in one run: its L1, L2 and confidence, and when it was analyzed. Only completed analyses are copied, so a missing row always means "not classified". `l2Subcategory` is set only for Product Failures. A null confidence means the model reported none, which is not the same as 0.

**How a row names its test.** Three columns say which failed test a row classifies:
- `buildId`, the Prow run;
- `source`, the part of the run the test result came from;
- `testId`, a hash of the test or step name.

The functions use them to find the same test in `ciTestResults`, which the collector also writes. So the Release Dashboard has to fill them in exactly the way the collector does there. `source` is `e2e` for every run the Release Dashboard analyzes today, because the collector's other labels come from steps that run only in DEV. Rows the collector wrote before 2026-11-03 have an empty `source`, so a backfilled classification of a run that old matches nothing; those rows leave the 90-day retention around 2027-02-01. `testId` must be the hex SHA-256 of the test or step name, as recorded in `ciTestNames`. A row that differs matches no test result, and its classification is silently lost.

**How the copy behaves.** Rows land about ten minutes after analysis. The controller works like the collector's other controllers, with no checkpoint: a checkpoint assumes everything before it is done, so it would miss forever an analysis that failed to copy or appeared late. Instead, an incremental pass fetches the newest page every 5 minutes, and a full sweep re-reads every page when the controller starts and every 24 hours, picking up anything skipped, failed or late. Rows are only appended, and the controller writes only analyses it does not already have. A reanalysis adds a row, and readers keep the one with the latest `analyzedAt`, so a row written twice is harmless. On an empty table, the first sweep backfills 90 days. The Release Dashboard stays the source of truth, so a lost or broken copy can be rebuilt by pulling again.

## Computing The Numbers

KQL stored functions in `ServiceLogs`, deployed from this repository, compute the numbers, so the dashboard, and later the weekly report, get the same answer. None of them exist yet. Together they provide:

- **one row per failed run**, `ciRunCertainty()`: its environment, run type and start time, whether it is certain, and if not, which of the reasons below apply. The certainty figures below, for a window and for the trend, are summaries of it;
- **certainty** for a window, with the counts behind it (the failed runs, and those that were certain), and how many runs were not certain for each reason: no failed test recorded, a test with no classification, a test with no confidence, or a confidence below the threshold;
- the same certainty for a seven-day window ending on each day, for the trend, with each window's count of all in-scope runs, failed or not, so a window with runs but no failed run can be told apart from one with no runs;
- the **breakdown**: weighted counts and shares for each L1, and for each L2 within Product Failures, in the window and in the window before it;
- the **top failure patterns**, each tagged with an L1;
- a **review queue** of failed tests with no classification, no confidence, or a confidence below the threshold, plus one entry for each failed run with no failed test recorded.

Other reports can aggregate `ciRunCertainty()` with their own windows and groupings rather than add up the window figures. Each run then counts as certain or not by the same rule everywhere, and a run is counted once: summing the daily seven-day figures would count each run seven times.

The confidence threshold is a parameter, with a default of 0.7. Every function reads the latest classification of each failed test through one shared function, `ciTestClassificationsLatest()`, which the triage design also uses.

Every figure is per environment and run type, never blended. Run types are analyzed on different schedules, and a blended figure would hide the gaps. To agree with the dashboard, the functions use its environment rule ([`_envMap.kql`](../../tooling/tenant-quota/dashboards/ci-health/base/_envMap.kql)), place a run in a window by when it started, and leave out aborted runs. They differ from the dashboard in one way. The dashboard works out a run's type from the job name, so it counts batch runs as presubmits. The functions use the run type the collector records, which tells the two apart.

## The Run-Level Rule

A run counts as certain only when **every** failed test is confidently classified. The alternatives were **any** failed test, or the **first** one to fail. A run with one unexplained failure is not understood, so this design picks **every**. A run with no failed test recorded is never certain. The choice matters only for runs with several failed tests, which from 2026-11-14 to 2026-12-14 were a little over a third of the failed in-scope runs that recorded a failed test.

For example, gating run `2131806541760696320` on 2026-12-12 failed two tests:

- an `AuthorizationFailed` error, say Deployment Failures at 0.9;
- a node pool upgrade timeout, say HyperShift at 0.6.

Under **every**, the run is not certain, and the upgrade test goes to the review queue. Under **any**, it would count as certain with one failure unexplained. The 0.7 default is the edge between two of the prompt's confidence bands, and it is a parameter, so it can be tuned.

## The Breakdown

The breakdown counts failed runs, not failed tests, so one run with 82 failures does not outweigh 82 runs with one each. It uses the weighting of the dashboard's "Where to start" table ([`failure-budget.kql`](../../tooling/tenant-quota/dashboards/ci-health/kql/overview/failure-budget.kql)):

- Each in-scope failed run is worth 1, split evenly across its failed tests.
- Each part goes to its test's latest L1, whatever the confidence, or to *No classification* if the test has none.
- A run with no failed test recorded goes to *No failed test recorded*.

L1 shares add up to 100%, and L2 shares are shares of Product Failures. Confidence is left out, because certainty already measures it.

A failure pattern groups one way of failing across runs, by the pattern key the collector's extractor gives each failed test. Patterns are tagged with an L1 the same way. Each of a pattern's runs counts 1, split among its failed tests in that run, and the pattern takes the L1 that carries the most weight. If *No classification* carries the most, the pattern is shown as unclassified, and a tie shows each tied L1. A single stalled run, such as either of the two PROD runs on 2026-11-18 that each failed 50 or more tests under one pattern key, therefore cannot decide the tag on its own. This tag is for display; routing uses a stricter rule that requires a confident classification ([Where Classifications Come From](taxonomy-auto-routing.md#where-classifications-come-from)).

The top-patterns function groups and ranks patterns as the dashboard's Top patterns tile does, but counts in-scope runs only and keeps run types apart:

- grouped by environment, run type, source and key;
- ranked by impact per run type, the share of that environment's runs of that type a pattern failed;
- leaving out the extractor's `fallback` and `pending` outcomes, which the tile hides unless asked to show them.

## What The Numbers Will Show At First

- **Runs with no failed test.** From 2026-11-14 to 2026-12-14, 22 of the 77 failed gating runs recorded no failed test, 13 of them in the integration `e2e-parallel-all` job. These runs can never be certain. Until someone finds out what they fail on, gating certainty is capped at about 63% in int, 67% in stg and 91% in prod.
- **Unanalyzed run types.** Only gating runs are analyzed today. Periodic analysis is [ARO-28430](https://redhat.atlassian.net/browse/ARO-28430) and batch analysis is [ARO-28327](https://redhat.atlassian.net/browse/ARO-28327). `ciJobOutcomes` has also had no batch runs since 2026-09-18. Periodic certainty will read close to zero, and batch will have no row.

## Where People Read It

**The dashboard is the main deliverable.** A Taxonomy page on the ADX CI Health dashboard shows:

- certainty against the 95% target, with its trend;
- L1 and L2 shares by week;
- the top failure patterns, with their L1 tags;
- the review queue.

It drills into the existing Run log and Test detail pages. Giving Microsoft readers access would be separate work.

**Judging the 30-day target.** ARO-28153's target is judged on the dashboard's trend. An environment and run type meets it when its seven-day certainty stays at 95% or more for 30 days in a row. A seven-day window with runs but no failed run has nothing to explain, so it counts toward the 30 days. A window with no runs at all pauses the count: it neither adds to it nor resets it.

**The weekly report is a follow-on step.** ARO-28142 also asks for the breakdown in the weekly Slack report, which reaches Microsoft readers who cannot open the dashboard. Once the dashboard works, ChaiBot's Sunday and Monday CI Health report can add a taxonomy section that relays the same functions' figures. ChaiBot's model would compute nothing itself. The section should cover the seven days that ended at midnight UTC at least a day before the report, so that the window's last runs, which take up to about 3.5 hours, have been analyzed and copied. It depends on the report reading from Kusto, which is [AROSLSRE-2404](https://redhat.atlassian.net/browse/AROSLSRE-2404).

## Limits

- `hcp-dev-us-2` is a development cluster with no availability commitment. Function changes deploy through the `global-pipeline-postsubmit` job.
- The CI tables keep 90 days of data, the `ServiceLogs` retention policy, so the dashboard cannot show trends longer than that.
- If analysis or the copy stops, certainty reads low until it catches up.
- A reanalysis adds a newer classification, so a past window's certainty can change after people have seen it.
- Once the weekly report carries the figures, an LLM writes them. Having it relay precomputed figures limits that risk but does not remove it.

## How The Numbers Were Measured

The run counts come from this query, run against `hcp-dev-us-2`/`ServiceLogs` on 2026-12-14, and again on 2026-12-18 with the same results. For the no-failed-test jobs, count `failedTests == 0` rows by `jobName`. For the longest run, drop the `failed` filter, add `batch` to the family filter, and take the largest `finishedAt - startedAt` (3.46 hours). For the last batch run, take the latest `startedAt` of all rows with `family == "batch"`. For the stalled runs, count the distinct failed tests under each key in `ciFailurePatternActive()` for each PROD gating run that started on 2026-11-18 (56 and 50).

```kql
let start = datetime(2026-11-14); let end = datetime(2026-12-14);
let envMap = ciJobOutcomes | distinct jobName | extend env = case(
    jobName matches regex @"integration(-canary-arm-endpoint)?-e2e-parallel", "int",
    jobName matches regex @"stage(-canary-arm-endpoint)?-e2e-parallel", "stg",
    jobName matches regex @"prod(-canary-arm-endpoint)?-e2e-parallel", "prod",
    jobName contains "e2e-parallel", "dev", "other");
ciJobOutcomes
| where startedAt >= start and startedAt < end and failed and overallResult != "ABORTED"
| lookup envMap on jobName
| where family == "gating" or (family == "periodic" and env in ("stg", "prod"))
| join kind=leftouter (ciTestResults | where failed
    | summarize failedTests = dcount(strcat(source, "|", testId)) by buildId) on buildId
| extend failedTests = coalesce(failedTests, 0)
| summarize failedRuns = count(), none = countif(failedTests == 0), one = countif(failedTests == 1),
    twoToFive = countif(failedTests between (2 .. 5)), moreThanFive = countif(failedTests > 5) by family, env
```

## Open Questions And Follow-Up Work

1. Do Microsoft stakeholders need dashboard access, or is the weekly report enough once it ships?
2. Does ARO-28153 accept the **every** rule, the 0.7 default, and judging the target on the dashboard's trend?
3. What do the failed gating runs with no failed test fail on?
4. Why has `ciJobOutcomes` had no batch rows since 2026-09-18?
5. Who works the review queue, how often, and what closes an entry: a reanalysis, a classification by hand, or accepting it as unknown? The queue is the only place uncertain failures show up, so without an owner, certainty can stay under 95% with nobody responsible for raising it.
6. Should the other three L1s get L2 values for reporting? The taxonomy as first proposed defines them, such as throttling or quota under Azure Problems, but hcpctl and [`taxonomy.go`](../../tooling/utilitytypes/taxonomy/taxonomy.go) allow an L2 only for Product Failures, so the breakdown cannot show what fills each of those buckets. Either an optional L2 is added for them, used for reporting and never for routing, or it is declared out of scope and the taxonomy documents outside this repository are updated to match.

New work under ARO-28136:

- the taxonomy functions, bundled into the `ciTables` script that created `ciTestClassifications`, and tested against `hcp-dev-us-2`;
- the Taxonomy page;
- as a follow-on, the weekly report section, after AROSLSRE-2404.
