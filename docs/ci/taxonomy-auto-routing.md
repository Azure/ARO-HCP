# Automated CI Failure Triage And Routing

**Status:** proposed design for [ARO-28146](https://redhat.atlassian.net/browse/ARO-28146). Anything this page calls proposed does not exist yet.

Recurring CI failures become Jira tickets by hand or through one-off agentic skill runs today. This page proposes a ChaiBot scheduled task that reads failure patterns from ADX and, for each pattern that keeps failing, updates the ticket that tracks it or files a new one. It then routes confident Product Failures to the owning team's Jira component. Storing and reporting classifications is covered in [CI Failure Taxonomy Reporting](taxonomy-reporting.md).

```mermaid
flowchart LR
  RD["Release Dashboard"]
  COL["tenant-quota collector<br/>(opstool)"]
  subgraph adx["ADX: hcp-dev-us-2 / ServiceLogs"]
    RUNS[("ciJobOutcomes<br/>ciTestResults<br/>ciFailurePatterns")]
    CLS[("ciTestClassifications")]
    FN["ciTriageCandidates()"]
  end
  YAML["triage.yaml<br/>(this repository)"]
  TASK["ChaiBot<br/>triage task"]
  JIRA["Jira: ARO and AROSLSRE"]
  SLACK["CI channel"]
  RD -. "classifications of the runs it analyzed<br/>(gating only, today), pulled by the collector" .-> COL
  COL -- "writes every run, test<br/>and pattern key" --> RUNS
  COL -. "writes classifications" .-> CLS
  RUNS --> FN
  CLS --> FN
  YAML -- "read at the start<br/>of every run" --> TASK
  TASK -- "calls with the thresholds" --> FN
  TASK -- "searches, files, comments<br/>and routes as a bot" --> JIRA
  TASK -- "posts what it did" --> SLACK
  classDef proposed stroke-dasharray: 5 5
  class FN,YAML,TASK proposed
```

*The system once routing is on. `ciTestClassifications` stays empty until classifications reach ADX. Dashed boxes and dotted arrows are proposed.*

## Why This Exists

A failure pattern is one way of failing, such as one alert firing for one pod, grouped across runs. The tenant-quota collector's extractor gives each failed test a **pattern key**, the same in every run that fails the same way, and writes it to `ciFailurePatterns` in ADX. Separately, the Release Dashboard's LLM analysis (`hcpctl`) gives each failure a taxonomy classification ([definitions](../../tooling/hcpctl/pkg/agent/prompts/system/45_taxonomy_classification.md)): an L1 category such as Product Failures; for a Product Failure, an L2 naming the component at fault, such as Cluster Service; and a confidence from 0 to 1. On Jira, classifications appear as labels such as `taxonomy:product:cs` ([ARO-28139](https://redhat.atlassian.net/browse/ARO-28139)), which today only people or the hand-run agent add.

Every week or two, someone runs an agent by hand ("CIHealth Triage Agent v2") over the past week's patterns. It files tickets for new ones, comments on tickets that track known ones, and flags recurrences on resolved ones. New tickets go to `aro-hcp-ci`, the CI tiger team's triage component, called CI triage here. That has four problems:

- A new failure can wait two weeks for a ticket.
- Nobody can review its threshold or its matching.
- It writes to Jira under a person's account, so its changes cannot be told apart from a human's.
- It never routes a ticket to the owning team. A ticket labelled `taxonomy:product:cs` stays in CI triage, and the Clusters Service team never sees it unless someone moves it.

ARO-28146 asks for the same job on a schedule, from rules reviewed in git, under a registered bot, and with routing.

## How It Works

The task covers the same runs as the agent: presubmits in DEV, and every run in INT, STG and PROD. Each time it runs, it finds candidate patterns in ADX, acts on each, and reports to the CI channel.

A **candidate** is a pattern key that failed at least 2 runs, and at least 2% of its environment's non-aborted runs (its **impact**), in the last seven days, counting each failure once as the dashboard's [`_failures.kql`](../../tooling/tenant-quota/dashboards/ci-health/base/_failures.kql) does. From 2026-11-16 to 2026-12-13 that gave about 11 candidates a week, most already ticketed. A key over the threshold in several environments is one candidate, unless the key is coarse, because a coarse key can cover different failures. A coarse candidate is the key in one environment, and its ticket names that environment next to the `keyId`; such candidates are handled in turn, each seeing tickets filed earlier in the run. Candidates are handled PROD first, then by their highest impact across environments, and at most three new tickets are filed per run, so an outage cannot file a burst of tickets.

```mermaid
flowchart TD
  C["Candidate: a pattern key over the threshold<br/>in one or more environments"] --> S{"In the rules'<br/>suppression list?"}
  S -- "yes" --> SUP["Do nothing, and list it<br/>as suppressed in the report"]
  S -- "no" --> M{"Best matching ticket,<br/>leaving out rejected matches"}
  M -- "open, exact or strong match" --> U{"Did the task update it<br/>in the last 7 days?"}
  U -- "no, or the pattern reached a new<br/>environment or a higher tier" --> UP["Post an update and add<br/>missing taxonomy labels"]
  U -- "yes" --> SKIP["Post no update"]
  SKIP --> R
  M -- "open, tentative match only" --> TENT["Comment on what is unsure,<br/>at most weekly. No labels,<br/>never routed"]
  M -- "exact or strong match resolved in the<br/>last 30 days, with runs failing since" --> REC["Post a recurrence comment,<br/>once per resolution"]
  M -- "exact or strong match resolved in the<br/>last 30 days, no runs failing since" --> QUIET["Post nothing, and list it<br/>in the report as possibly fixed"]
  M -- "none, only weak matches, a tentative match<br/>on a resolved ticket, or only resolved<br/>over 30 days ago" --> FILE["File an ARO bug in CI triage,<br/>naming any weak matches<br/>(at most 3 per run)"]
  UP --> R{"Can it be routed?<br/>(see Routing)"}
  FILE --> R
  R -- "yes" --> ROUTE["Add the team component"]
  R -- "no" --> STAY["Leave it in CI triage"]
```

*What happens to one candidate. "Resolved" includes Release Pending. The task never resolves, closes, reopens or links a ticket, and after filing it never edits a description, assignee or priority.*

For example, from 2026-12-01 to 2026-12-07 the DEV key `alert:"svc":"KubePodNotReady":"pod":"clusters-service"` failed 9 of 435 runs, 2.07%. DEV runs are not analyzed, so the task classifies the pattern itself: Cluster Service, at low confidence. No ticket quotes the key, so the task files one quoting the key and its `keyId` (a short hash, [below](#finding-the-existing-ticket)), and does not route it, because the confidence is below 0.7.

The task updates a ticket at most weekly, sooner if the pattern spreads to a new environment or its highest impact reaches a higher tier. The tiers match the daily CI report (Critical at an impact of 10% or more, Major from 5%, Normal below) and set the priority of tickets the task files. It never changes a ticket's priority after filing.

## Finding The Existing Ticket

If the task misses an existing ticket, it files a duplicate, and routing that duplicate gives a team work it already has and erodes trust in routing.

Failures that share a pattern key are the same failure, unless the key is **coarse**: built from a test name with no failure text, an alert without its pod or controller, or generic evidence like "context deadline exceeded". Coarse keys are rare (42 of 2,248 on 2026-12-17), and a match on one is only tentative, except the task's own ticket for the same key and environment. Its own ticket for the same coarse key in another environment is only a weak match, so a distinct failure there still gets a ticket.

Every ticket the task files quotes the key and its `keyId`, the first 12 hex digits of the key's SHA-256, so one Jira search finds it. Other tickets need weaker signals:

| The ticket… | Strength |
| :---------- | :------- |
| was filed by the task, and its description quotes the `keyId` (and, for a coarse key, the environment) | Exact |
| quotes the pattern key, or lists a run in which its test failed with that key | Strong |
| names the same test and the same classification | Tentative |
| lists a shared run for another test, names the same error, or was filed by the task for the same coarse key in another environment | Weak |

Only an exact or strong match lets the task update a ticket, add labels to it, or route it. Comments written by ChaiBot's Jira account, the task's own included, never count as evidence, so a tentative match stays tentative until someone else quotes the key, or a run and the test that failed in it, on the ticket.

The searches cover ARO and AROSLSRE: open tickets, tickets resolved in the last 30 days, and tickets resolved as duplicates, at any age. The task never writes to a ticket resolved as a duplicate; it judges the ticket at the other end of the link instead.

A tentative match on an open ticket gets a comment, not a new ticket, because a wrong comment is cheap; the comment adds no labels and never routes. Every update says how to reject the match: the label `ci-triage-rejected:<keyId>` makes later searches for that key skip the ticket. Failures deliberately left untracked go in the rules' suppression list, each with a reason and an end date.

## Where Classifications Come From

A pattern's classification comes from one of two sources, and the task prefers the first.

**The Release Dashboard's run analysis.** The Release Dashboard runs hcpctl on failed gating runs. hcpctl classifies each failed test from that run's own artifacts and logs, which is more context than the task has. The analysis reaches ADX once the collector copies it into `ciTestClassifications` ([How Classifications Get There](taxonomy-reporting.md#how-classifications-get-there)), which needs the Release Dashboard's endpoint ([ARO-31427](https://redhat.atlassian.net/browse/ARO-31427)) and the collector's controller ([ARO-31428](https://redhat.atlassian.net/browse/ARO-31428)). It covers only analyzed runs, so DEV presubmits never get it.

The task counts the analysis in runs, not failed tests, so one stalled run with dozens of failed tests cannot outvote the others. A pattern takes an L1 and L2 when at least one run has a failure classified that way at a confidence of 0.7 or more, and no run has a confident classification that differs. A null confidence counts as analyzed, not confident. This is stricter than the reporting design's pattern tag because routing acts on the result. If confident classifications disagree, or none reached 0.7, the ticket shows the analysis as it is and is not routed; the task does not substitute its own guess.

**The task's own classification.** When none of a pattern's failures was analyzed, the task classifies it with the same definitions, from the failure text, tests and sample evidence in ADX. That costs one model call per candidate, about 11 a week, and does not count towards [classification certainty](taxonomy-reporting.md).

Every ticket says which source its classification came from. Taxonomy labels are added only for a confident classification; when confident classifications disagree, only the labels they share.

## Routing

Routing starts with three L2 values, each sent to its team's triage component: Cluster Service to the Clusters Service team, and Frontend and Backend to the 1P team, once it confirms. The rest wait: HyperShift bugs are filed in OCPBUGS, RH Upstream bugs in each upstream project's tracker, and Maestro and Kube Applier have no agreed route yet (open question 4).

The task adds a team's component to a ticket when all four of these hold:

- the classification is a confident Product Failure with a routed L2;
- the key is not coarse;
- no taxonomy label on the ticket contradicts the classification;
- the task is filing the ticket, or the ticket is unassigned in CI triage (its only component is `aro-hcp-ci`, and it has no assignee) and matched exactly or strongly.

Routing keeps `aro-hcp-ci`, so the CI tiger team keeps sight of the ticket, and never sets an assignee. Routing also adds the label `taxonomy-route-checked`, which stops the task adding back a component that a team removed.

**Where the rules live.** The thresholds, routes and suppression list start in the task's prompt, to be tuned during shadow mode. When routing is turned on, they move to `triage.yaml` next to [`taxonomy.go`](../../tooling/utilitytypes/taxonomy/taxonomy.go), which the task reads from `main` on every run, with a unit test that requires a route decision for every L2 value. The query moves to a KQL function, `ciTriageCandidates()`, that takes the thresholds as parameters. A rule change then takes effect when it merges, not at the next ChaiBot deploy. The CI tiger team owns the rules as part of CI triage, each receiving team agrees to its route, and the Service Lifecycle team owns the task.

## Where It Runs

The task runs on ChaiBot, which already reads ADX, writes to Jira as a registered bot, and produces the daily CI report. A model judges whether a ticket describes the same failure and writes the ticket; the thresholds and routes are fixed. The alternatives were:
- **A controller in the tenant-quota collector**, the runner-up: no model, but cruder matching and a new Jira account.
- **The Release Dashboard**, which sees only gating runs and would need its own Jira integration.
- **A Jira Automation rule**, which fires on issue changes, not failures, and whose rules are not kept in source control, so they would be hard to review and maintain.

The schedule, between every few hours and daily, is open question 2. Reruns are serialized, and duplicate protection is best-effort: ChaiBot never runs two copies of a task at once, and a rerun finds its own tickets by `keyId`. If Jira's reply to a create is lost, the task does not retry in that run; the next run either finds the ticket or files it. If two of its own tickets quote one `keyId`, and for a coarse key one environment, the task reports both instead of choosing.

## Rollout

1. **The task runs in shadow mode for two weeks.** It posts what it would do to the CI channel while people keep running the agent, so the two can be compared. A ChaiBot policy rule blocks all of the task's Jira writes, whatever the model tries.
2. **The task takes over filing, without routing.** It starts writing to Jira, and the manual runs stop. The policy rule is narrowed to the Jira actions and projects the task uses, and enforces these limits outside the model:
   - at most three new tickets per run;
   - writes to existing tickets go only to tickets that run's searches returned or that the task filed;
   - a comment needs the ticket to name one of the candidate's failed tests, its key or its `keyId`;
   - labels or a component need either the task's own ticket with the `keyId` in its description, or the key, or one of the candidate's runs together with the test that failed in it, quoted in the ticket's description or in a comment not written by ChaiBot's Jira account;
   - for a coarse key, labels and components go only on the task's own ticket for the same environment;
   - no write goes to a ticket that carries `ci-triage-rejected:<keyId>` at the time of the write.
3. **Routing is turned on.** Once the receiving teams confirm their routes, the rules and the KQL function move to this repository, and the task starts adding team components, taken from the rules rather than chosen by the model.
4. **The results are reviewed two weeks after routing is turned on**: the duplicates filed, the routed tickets teams sent back, and the failures missed.

## Limits

- **It depends on ChaiBot.** If ChaiBot is down, triage waits for the next run; if ChaiBot goes away, the fallback is the collector controller.
- **A lost create can still leave a duplicate.** If Jira accepts a ticket but the reply is lost and the ticket is still not searchable at the next run, that run files another; the task then reports the pair.
- **Matching is best-effort.** A failure whose message varies can be split over several keys that each stay under the threshold, and two failures can share a ticket until someone rejects the match.
- **It reads text that outsiders can influence.** Presubmit output and Jira comments could steer the model, so the limits in rollout steps 2 and 3, including which tickets it writes to, are enforced outside the model, and every write is visible.
- **Until classifications reach ADX, routing rests on the task's own classification**, which has less context.
- **Routing is narrow.** Three L2 values are routed at first, new tickets go only to ARO, and AROSLSRE tickets are updated but not routed.
- **An extractor release can change keys**, which breaks description matches and rejections for those keys. The upgrade from `fp-1` to `fp-2` changed 70 of 1,972 keys (measured 2026-12-18).

## Open Questions

1. Do the Clusters Service and 1P teams triage from their Jira components, and should the 1P team receive Frontend and Backend failures? (team leads)
2. Are 2 runs, 2% and 3 new tickets per run right, and how often should the task run? (shadow period)
3. Should routing remove `aro-hcp-ci`? (CI tiger team)
4. Who receives HyperShift, Maestro and Kube Applier failures, and what happens to Product Failures filed in AROSLSRE?
5. Should the rejection label follow the `cihealth-fpid-rejected:<id>` proposed in [ARO-30478](https://redhat.atlassian.net/browse/ARO-30478)?
6. Should an extractor release ship a mapping from old keys to new ones?
7. Should the task's own classifications be written to ADX, so reports can show them next to the run analysis's?

## Follow-Up Tickets

1. **The triage task in ChaiBot** (Service Lifecycle team): shadow mode, then writing to Jira without routing. Once classifications reach ADX, its candidate query reads them. It covers [AROSLSRE-2565](https://redhat.atlassian.net/browse/AROSLSRE-2565) and ARO-30478's rejection flag.
2. **The rules in ARO-HCP, then routing:**
   - `ciTriageCandidates()`, deployed and checked against `hcp-dev-us-2` together with `ciTestClassificationsLatest()`;
   - `triage.yaml` and its test;
   - routing, once open question 1 is answered.

## How The Numbers Were Measured

The figures come from `hcp-dev-us-2`/`ServiceLogs`, on the dates given. The ADX queries read `ciFailurePatternActive()`, use the dashboard's environment rule ([`_envMap.kql`](../../tooling/tenant-quota/dashboards/ci-health/base/_envMap.kql)) and leave out aborted runs. Change the dates to re-derive them.

- **Candidates:** for each week, the keys over the candidate threshold, each counted once.
- **Coarse keys:** keys whose `findings[].outcome` is `missing_evidence`, or whose `quality_reasons` include `generic_evidence`, `coarse_alert_grouping`, `upstream_missing_detail`, or a reason that marks an alert's pod or controller as unknown (`missing_subject_evidence`, `malformed_subject_evidence`, `ambiguous_subject_evidence` or `unsupported_owner_kind`). On 2026-12-18 no finding had one of those four reasons.
- **Key changes:** over the failed tests both extractor versions computed, the `fp-1` keys that are missing from the same tests' `fp-2` keys.
