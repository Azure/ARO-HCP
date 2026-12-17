# Automated CI Failure Triage And Routing

**Status:** proposed design for [ARO-28146](https://redhat.atlassian.net/browse/ARO-28146). Anything this page calls proposed does not exist yet.

Recurring CI failures become Jira tickets by hand or through one-off agentic skill runs today. This page proposes a ChaiBot scheduled task that reads failure patterns from ADX and, for each pattern that keeps failing, updates the ticket that tracks it or files a new one. It then routes confident Product Failures and Test Reliability failures to the owning team's Jira component. Storing and reporting classifications is covered in [CI Failure Taxonomy Reporting](taxonomy-reporting.md).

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

A **candidate** is a pattern key that failed at least 2 runs, and at least 2% of its environment's non-aborted runs (its **impact**), in the last seven days, counting each failure once as the dashboard's [`_failures.kql`](../../tooling/tenant-quota/dashboards/ci-health/base/_failures.kql) does. From 2026-11-16 to 2026-12-13 that gave about 11 candidates a week, most already ticketed. In shadow mode the task also reports, per environment, which candidates two other rules would add and which they would drop, so they can be compared with this one before anything changes. One is the current agent's bar, more than 2 runs and at least 1%, which adds low-impact keys in DEV but drops 2-run keys in INT, STG and PROD. The other is a persistence rule that makes a pattern a candidate if it fails in at least 3 of the last 4 weeks, even under the weekly bar. From 2026-11-16 to 2026-12-13, 16 DEV keys met the persistence rule without ever crossing the bar. A key over the threshold in several environments is one candidate, unless the key is coarse, because a coarse key can cover different failures. A coarse candidate is the key in one environment, and its ticket names that environment next to the `keyId`; such candidates are handled in turn, each seeing tickets filed earlier in the run. Candidates are handled PROD first, then by their highest impact across environments, and at most three new tickets are filed per run, so an outage cannot file a burst of tickets.

Harness-only signals, such as the "Interrupted by User" that every running test reports when Prow kills a job at its time limit, are never ticketed ([ARO-31447](https://redhat.atlassian.net/browse/ARO-31447)).

```mermaid
flowchart TD
  C["Candidate: a pattern key over the threshold<br/>in one or more environments"] --> S{"In the rules' suppression<br/>list, before its end date?"}
  S -- "yes" --> SUP["Do nothing, and list it<br/>as suppressed in the report"]
  S -- "no" --> M{"Best matching ticket,<br/>leaving out rejected matches"}
  M -- "open or Release Pending,<br/>exact or strong match" --> U{"Did the task update it<br/>in the last 7 days?"}
  U -- "no, or the pattern reached a new<br/>environment or a higher tier" --> UP["Post an update, and add missing<br/>taxonomy labels and aro-hcp-ci"]
  U -- "yes" --> SKIP["Post no update"]
  SKIP --> R
  M -- "open, tentative match only" --> TENT["Comment on what is unsure,<br/>at most weekly. No labels,<br/>never routed"]
  M -- "otherwise, exact or strong match resolved<br/>in the last 30 days, with runs failing since" --> REC["Reopen it with a recurrence<br/>comment, once per resolution"]
  M -- "exact or strong match declined<br/>after a reopen, at any age" --> DECL{"Since the most recent decline,<br/>did a suppression of it end, or did<br/>runs reach a higher tier or new environment?"}
  DECL -- "suppression ended,<br/>first time" --> FILE
  DECL -- "otherwise, higher tier<br/>or new environment" --> REC
  DECL -- "neither" --> ESC["Never reopen or file. List it for<br/>the CI tiger team to suppress<br/>or hand back to the owning team"]
  M -- "exact or strong match resolved in the<br/>last 30 days, no runs failing since" --> QUIET["Post nothing, and list it<br/>in the report as possibly fixed"]
  M -- "none, only weak matches, a tentative match<br/>on a resolved ticket, or only resolved<br/>over 30 days ago" --> FILE["File an ARO bug in CI triage,<br/>naming any weak matches<br/>(at most 3 per run)"]
  UP --> R{"Can it be routed?<br/>(see Routing)"}
  FILE --> R
  R -- "yes" --> ROUTE["Add the team component"]
  R -- "no" --> STAY["Leave it in CI triage"]
```

*What happens to one candidate. A ticket in Release Pending counts as open, at any age, and an exact or strong match that is open or in Release Pending comes before any declined one. A ticket declined after a reopen is checked before the other resolved branches, and only the most recent decline counts. The task never resolves, closes or links a ticket, reopens one only on a recurrence, and after filing never edits a description, assignee or priority.*

For example, from 2026-12-01 to 2026-12-07 the DEV key `alert:"svc":"KubePodNotReady":"pod":"clusters-service"` failed 9 of 435 runs, 2.07%. DEV runs are not analyzed, so the task classifies the pattern itself: Cluster Service, at low confidence. No ticket quotes the key, so the task files one quoting the key and its `keyId` (a short hash, [below](#finding-the-existing-ticket)), and does not route it, because the confidence is below 0.7.

The task updates a ticket at most weekly, sooner if the pattern spreads to a new environment or its highest impact reaches a higher tier. The tiers match the daily CI report (Critical at an impact of 10% or more, Major from 5%, Normal below) and set the priority of tickets the task files. It never changes a ticket's priority after filing. In shadow mode the task also reports each candidate's tier under the current agent's tiers (Critical from 5%, Major from 3%, Normal from 2%, Minor from 1%), and one scheme is kept at the end. INT, STG and PROD see 23 to 42 runs a week, so two failed runs there are already an impact of 4.8% or more, and under the agent's tiers nearly every candidate there would be Critical: from 2026-11-16 to 2026-12-13, about 6.5 of the 8 candidates a week in those environments, against about 2 under the report's tiers. If neither scheme fits, a tier by run count in those environments is the fallback.

**Recurrences.** If a pattern keeps failing after its ticket was resolved, either the fix did not work or the decision needs another look, and a comment on a resolved ticket reaches no board or queue. So when an exact or strong match was resolved in the last 30 days and runs have failed since, the task reopens the ticket, whatever its resolution other than Duplicate (a duplicate is judged by the ticket it points to, [below](#finding-the-existing-ticket)), at most once per resolution. The recurrence comment names the original resolution, its date and the runs that failed after it, and the label `CIHealth-auto-reopen` lets reopened tickets be filtered and reported. Priority and assignee stay as they are.

The team gets the last word on work it chooses not to do. A ticket the task has reopened and that the team then resolves as Won't Do, Not a Bug, Can't Do or Declined is **declined after a reopen**: the team decided with the recurrence in front of it, so reopening again would only repeat the exchange. Without this, each new resolution would allow one more reopen, and the task and the team could trade reopens indefinitely. The task does not reopen such a ticket or file a new one for the key, at any age. An open or Release Pending ticket that matches exactly or strongly still gets its update, and when several declined tickets match, only the most recent decline counts. A failure that keeps failing still costs test signal, though, so the task lists it in its report as an item the CI tiger team must act on: add it to the suppression list, with a reason and an end date, or take it back to the owning team. It posts nothing on the closed ticket, where nobody would see it.

Two things lift the block:

- **The failure grows.** If runs that failed after the decline reach a higher tier or a new environment than when the team declined, the decision was made at a lower cost, so the task reopens the ticket, at any age and at most once per resolution. The comment says the ticket was declined after an earlier reopen, and what grew. Growth is computed from ADX before the model starts, like the key lookup [below](#finding-the-existing-ticket): the environments and highest tier in the seven days before the decline, against those of the runs since, over at most the last seven days. A higher tier counts only once the decline is at least seven days old, so both are full weeks: right after a decline, two failures in a handful of runs would otherwise read as Critical. An environment counts as new only if the pattern meets the candidate bar there. The result goes to the policy rule, so the model cannot claim growth that did not happen. A decline too old for the full week before it to still be in ADX, about 83 days, has no baseline, so the task only lists it for the CI tiger team; a partial week could make an environment or tier look new.
- **Its suppression ends.** A suppression's end date is when the CI tiger team wants the failure back. If a suppression entry for the key reached its end date after the most recent decline, the failure counts as new again: the task files a new ticket in CI triage that names the declined one, and says what grew if the failure also grew, rather than reopening the team's ticket. An expiry is used once: after the task has filed a ticket for the key since the end date, the declined ticket and the expired entry no longer count, and later runs match the new ticket like any other. The list keeps an expired entry until someone removes it, so the task can tell that a suppression ended. If the new ticket is in turn declined after a reopen, that is now the most recent decline, and it blocks again.

Other resolutions never stick. A Done after a reopen is another fix attempt. Cannot Reproduce and Obsolete say the failure is gone or no longer matters, and a recurrence shows otherwise, with fresh runs to work from. Each of these still allows one reopen per resolution.

A ticket in Release Pending is not resolved for this purpose, because its fix may not have shipped yet and failures until then are expected. At any age, it is treated like an open ticket: it gets the update at most weekly, is never reopened, and never causes a new ticket.

**What every write says.** Every ticket the task files, and every comment it posts, shows how bad the failure is, so a reader can judge it without opening the dashboard:

- **Impact:** the highest impact, the environment it is in, and its tier.
- **Per environment:** failed runs out of all runs, and the impact, for each environment the pattern hit.
- **Totals:** failed runs and failed tests across environments in the seven days.
- **Tests:** the 3 to 5 tests that failed most often with the key.
- **Failure text:** the extractor's readable form of the failure, cut to a few hundred characters, so the failure is recognisable without opening a run.
- **Runs:** links to the 2 to 5 most recent failed Prow runs, with their dates and environments, so whoever picks it up can start reading logs.

When a weak match looks like a tracker, a ticket for an environment-wide outage or a root cause that does not quote the key, the new ticket asks the reader to resolve it as a duplicate of the tracker or to quote the key there. The task never links tickets itself, but once a person does either, the tracker becomes a strong match and later occurrences go to it.

The write ends with a short footer, one line each, so a reader can check the decision without rerunning anything:

- **Action:** filed, updated, reopened, tentative match, labels added or routed.
- **Match:** the strength and its evidence, such as the quoted key or the shared run and test.
- **Classification:** the source, the confidence and what it was based on. When no run was analyzed or the confidence is below 0.7, it suggests a first step: `hcpctl snapshot from-prow-job` on the most recent run (its `--help` lists the flags each kind of run needs).
- **Routing:** why it was or was not routed, such as "not routed: confidence 0.55, below 0.7".

For Azure Problems, the footer also carries the run analysis's resilience gap, once hcpctl provides it ([ARO-31446](https://redhat.atlassian.net/browse/ARO-31446)): whether a retry, fallback or circuit breaker in our services, or in the setup we recommend, could have kept the test passing. When the task classified the failure itself, it leaves that line out rather than guess from failure text.

**Titles.** Every ticket the task files has a title of the form `[CIHealth][PROD,STG] <failure summary>`: a fixed prefix, so an automated CI triage ticket can be told apart in a board or search result (the prefix, like the labels below, is kept from today's agent, whose manual runs stop at rollout step 2); the environments the pattern hit at filing, in PROD, STG, INT, DEV order; and a short summary written from the extractor's failure text, so the same kind of failure reads the same way. The task does not edit a title after filing, so when a pattern spreads, the environments in the title fall behind; each update gives the current ones.

The task keeps the labels today's agent adds, because existing reports are built on them: `CIHealth-auto-triage` on tickets it files, `CIHealth-auto-enhance` on existing tickets it updates after an exact or strong match, and `CIHealth-auto-reopen` on tickets it reopens.

## Finding The Existing Ticket

If the task misses an existing ticket, it files a duplicate, and routing that duplicate gives a team work it already has and erodes trust in routing.

Failures that share a pattern key are the same failure, unless the key is **coarse**: built from a test name with no failure text, an alert without its pod or controller, or generic evidence like "context deadline exceeded". Coarse keys are rare (42 of 2,248 on 2026-12-17), and a match on one is only tentative, except the task's own ticket for the same key and environment. Its own ticket for the same coarse key in another environment is only a weak match, so a distinct failure there still gets a ticket.

Every ticket the task files quotes the key, the extractor version that produced it, and its `keyId`, the first 12 hex digits of the key's SHA-256, so one Jira search finds it. Other tickets need weaker signals:

| The ticket… | Strength |
| :---------- | :------- |
| was filed by the task, and its description quotes the `keyId` (and, for a coarse key, the environment) | Exact |
| quotes the pattern key, lists a run in which its test failed with that key, or is the target of a duplicate link that a person, not ChaiBot's Jira account, made from an exact or strong match | Strong |
| names the same test and the same classification | Tentative |
| lists a shared run for another test, names the same error, or was filed by the task for the same coarse key in another environment | Weak |

Only an exact or strong match lets the task update, reopen, label or route a ticket. Comments written by ChaiBot's Jira account, the task's own included, never count as evidence, so a tentative match stays tentative until someone else quotes the key, or a run and the test that failed in it, on the ticket.

The searches cover ARO and AROSLSRE: open tickets and tickets resolved in the last 30 days, plus, at any age, tickets in Release Pending, tickets resolved as duplicates, and tickets declined after a reopen. The task never writes to a ticket resolved as a duplicate; it judges the ticket at the other end of the link instead, which the person's duplicate link makes a strong match.

A tentative match on an open ticket gets a comment, not a new ticket, because a wrong comment is cheap; the comment adds no labels and never routes. Every update says how to reject the match: the label `ci-triage-rejected:<keyId>` makes later searches for that key skip the ticket. Failures deliberately left untracked go in the rules' suppression list, each with a reason and an end date, after which the failure counts as new again.

**When the extractor changes.** A new extractor version can change keys, so a ticket can quote a key the active version no longer produces. The task handles that in four steps:

- **Record the version.** Every ticket the task files quotes the extractor version next to the key.
- **Look up the new keys.** Every version's results stay in `ciFailurePatterns` until the 90-day retention removes them; `ciFailurePatternActive()` only hides the older ones. So the task finds which active-version keys the same failures now have. This covers nearly every stored failure, because the collector activates a new version only once at most 1% of the failures already stored lack its result. A missing result can hide a split or a merge, so the check runs both ways over the failures stored no later than the latest one the old version processed: if one of the old key's failures has no key in the active version, or one of the new key's failures has no key in the old version, the pair is **incompletely mapped**. Failures stored later are left out: the collector processes new failures only with the version it runs, so once a newer version is deployed, even before it is activated, the old version never processes them. The boundary is taken from when failures were stored, not when results were computed, so a failure the old version was still finishing cannot make a newer, unprocessed one look like a gap. The lookup runs before the model starts, and its result is handed to the policy rule that enforces the rollout limits, so those checks need no query of their own.
- **Act on the kind of change:**
  - *renamed* (the pair is completely mapped, the old key maps to one new key, and no other old key maps to that new key): the ticket is a strong match for the new key, and a rejection or suppression list entry for the old key carries over, with the entry's reason and end date. Wherever this page, including the rollout limits, requires a ticket to quote the key, the old key counts;
  - *split* (one old key, several new): the ticket covered failures with different causes, so it is only a tentative match for each new key;
  - *merged* (several old keys, one new): several tickets describe one failure, so the task comments on each as a tentative match, naming the others as possible duplicates, instead of choosing;
  - *anything else*, such as an incompletely mapped pair, or an old key that splits while one of its new keys also takes failures from another old key: only a tentative match, and no rejection carries over.
- **Fall back after 90 days.** A key whose version has aged out can't be mapped, so the ticket is found only through the weaker signals in the match table above.

## Where Classifications Come From

A pattern's classification comes from one of two sources, and the task prefers the first.

**The Release Dashboard's run analysis.** The Release Dashboard runs hcpctl on failed gating runs. hcpctl classifies each failed test from that run's own artifacts and logs, which is more context than the task has. The analysis reaches ADX once the collector copies it into `ciTestClassifications` ([How Classifications Get There](taxonomy-reporting.md#how-classifications-get-there)), which needs the Release Dashboard's endpoint ([ARO-31427](https://redhat.atlassian.net/browse/ARO-31427)) and the collector's controller ([ARO-31428](https://redhat.atlassian.net/browse/ARO-31428)). It covers only analyzed runs, so DEV presubmits never get it.

The task counts the analysis in runs, not failed tests, so one stalled run with dozens of failed tests cannot outvote the others. A pattern takes an L1 and L2 when at least one run has a failure classified that way at a confidence of 0.7 or more, and no run has a confident classification that differs. A null confidence counts as analyzed, not confident. This is stricter than the reporting design's pattern tag because routing acts on the result. If confident classifications disagree, or none reached 0.7, the ticket shows the analysis as it is and is not routed; the task does not substitute its own guess.

**The task's own classification.** When none of a pattern's failures was analyzed, the task classifies it with the same definitions, from the failure text, tests and sample evidence in ADX. That costs one model call per candidate, about 11 a week, and does not count towards [classification certainty](taxonomy-reporting.md).

Every ticket says which source its classification came from. Taxonomy labels are added only for a confident classification; when confident classifications disagree, only the labels they share.

## Routing

Routing starts with four routes, each to a team's triage component: the L2 values Cluster Service to the Clusters Service team, and Frontend and Backend to the 1P team; and Test Reliability, an L1 with no L2, to QE (`aro-hcp-qe`). The 1P team and QE confirm theirs first. The other L2 values wait: HyperShift bugs are filed in OCPBUGS, RH Upstream bugs in each upstream project's tracker, and Maestro and Kube Applier have no agreed route yet (open question 4).

The task adds a team's component to a ticket when all four of these hold:

- the classification is confident and has a route: a Product Failure with a routed L2, or Test Reliability;
- the key is not coarse;
- no taxonomy label on the ticket contradicts the classification;
- the task is filing the ticket, or the ticket is unassigned in CI triage (it has no assignee, and its only components are `aro-hcp-ci` and, optionally, the project-wide `ARO HCP`, which names no specific team) and matched exactly or strongly.

Routing keeps `aro-hcp-ci`, so the CI tiger team keeps sight of the ticket, and never sets an assignee. Routing also adds the label `taxonomy-route-checked`, which stops the task adding back a component that a team removed.

Separately, the task adds `aro-hcp-ci` to an exactly or strongly matched ticket in ARO or AROSLSRE that lacks it. Many recurring CI failures are tracked in other teams' tickets, and without the component the CI tiger team cannot see them from its board or queries. Owner and assignee stay as they are. Every ticket the task files, adds `aro-hcp-ci` to, or matches exactly or strongly while it already has `aro-hcp-ci`, also gets the label `ci-triage-tracked`, and the task never adds `aro-hcp-ci` to a ticket that carries it. So once a team removes the component, or routing does (open question 3), it stays removed.

**Where the rules live.** The settings start in the task's prompt, to be tuned during shadow mode: the candidate bar and the persistence rule, the impact tiers, the confidence threshold, the ticket budget, the title convention, the routes and the suppression list. When routing is turned on, they move to `triage.yaml` next to [`taxonomy.go`](../../tooling/utilitytypes/taxonomy/taxonomy.go), which the task reads from `main` on every run, with a unit test that requires a route decision for every L1 and every L2 value. The query moves to a KQL function, `ciTriageCandidates()`, that takes the thresholds as parameters. A rule change then takes effect when it merges, not at the next ChaiBot deploy. The CI tiger team owns the rules as part of CI triage, each receiving team agrees to its route, and the Service Lifecycle team owns the task.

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
   - writes to existing tickets go only to tickets that run's searches returned, the targets of their duplicate links, or tickets the task filed;
   - a new ticket or a comment needs at least one Prow run link;
   - a comment needs the ticket to name one of the candidate's failed tests, its key or its `keyId`, or an old key that `ciFailurePatterns` maps to its key;
   - labels, a component or a reopen need either the task's own ticket with the `keyId` in its description, or the key (or an old key that `ciFailurePatterns` shows was renamed to it), or one of the candidate's runs together with the test that failed in it, quoted in the ticket's description or in a comment not written by ChaiBot's Jira account;
   - a ticket that a person, not ChaiBot's Jira account, marked as the duplicate target of a ticket meeting the two conditions above meets them too, as Jira's link history shows;
   - a ticket is reopened only if one of the candidate's runs failed after the resolution, at most once per resolution, never from Release Pending, and never when resolved as Duplicate. It must also be either resolved in the last 30 days and not declined after a reopen, or, at any age, declined after a reopen (it carries `CIHealth-auto-reopen` and is resolved as Won't Do, Not a Bug, Can't Do or Declined). In the second case, the runs since the decline must reach a new environment, meeting the candidate bar there, or, once the decline is at least seven days old, a higher tier than the seven days before it, as computed from ADX before the model starts;
   - for a coarse key, labels, components and reopens go only on the task's own ticket for the same environment;
   - no write goes to a ticket that, at the time of the write, carries `ci-triage-rejected:<keyId>` for the candidate's key or for an old key that `ciFailurePatterns` shows was renamed to it.
3. **Routing is turned on.** Once the receiving teams confirm their routes, the rules and the KQL function move to this repository, and the task starts adding team components, taken from the rules rather than chosen by the model.
4. **The results are reviewed two weeks after routing is turned on**: the duplicates filed, the routed tickets teams sent back, the failures missed, and, separately, the tickets routed as Test Reliability.

## Limits

- **It depends on ChaiBot.** If ChaiBot is down, triage waits for the next run; if ChaiBot goes away, the fallback is the collector controller.
- **A lost create can still leave a duplicate.** If Jira accepts a ticket but the reply is lost and the ticket is still not searchable at the next run, that run files another; the task then reports the pair.
- **Matching is best-effort.** A failure whose message varies can be split over several keys that each stay under the threshold, and two failures can share a ticket until someone rejects the match.
- **It reads text that outsiders can influence.** Presubmit output and Jira comments could steer the model, so the limits in rollout steps 2 and 3, including which tickets it writes to, are enforced outside the model, and every write is visible.
- **Until classifications reach ADX, routing rests on the task's own classification**, which has less context.
- **Reopening overrides other teams' decisions.** A recurrence reopens a ticket even if its team resolved it as Won't Do or Not a Bug, and a key that comes back after a fix can be a different cause. The comment names the original resolution, so the team can close it again with a reason. If the team then declines it as Won't Do or Not a Bug, the task stops reopening it unless the failure grows, and asks the CI tiger team to suppress it or hand it back. Cannot Reproduce and Obsolete never stick, so a team that keeps closing a recurring failure that way keeps getting it back.
- **A Test Reliability route can hide a product bug.** Telling a test problem from a product problem is the hardest call in the taxonomy, since a timeout can be a slow product. A product bug routed to QE is out of sight of the team that owns it, which is why rollout step 4 reviews those routes separately.
- **Routing is narrow.** Three L2 values and Test Reliability are routed at first, new tickets go only to ARO, and AROSLSRE tickets are updated but not routed.
- **An extractor release can change keys.** Old keys can be mapped to new ones only while their version is still in ADX, and an incompletely mapped pair is only a tentative match. Releases are expected to become more frequent. The upgrade from `fp-1` to `fp-2` changed 70 of 1,972 keys (measured 2026-12-18).

## Open Questions

1. Do the Clusters Service, 1P and QE teams triage from their Jira components, and should the 1P team receive Frontend and Backend failures? (team leads)
2. Are 2 runs and 2%, or the agent's 1%, the right candidate bar, are the impact tiers right, is 3 new tickets per run right, and how often should the task run? (shadow period)
3. Should routing remove `aro-hcp-ci`? (CI tiger team)
4. Who receives HyperShift, Maestro and Kube Applier failures, Azure Problems and Deployment Failures? And what happens to Product Failures filed in AROSLSRE?
5. Should the rejection label follow the `cihealth-fpid-rejected:<id>` proposed in [ARO-30478](https://redhat.atlassian.net/browse/ARO-30478)?
6. Should the task's own classifications be written to ADX, so reports can show them next to the run analysis's?

## Follow-Up Tickets

1. **The triage task in ChaiBot** (Service Lifecycle team): shadow mode, then writing to Jira without routing. Once classifications reach ADX, its candidate query reads them. It covers [AROSLSRE-2565](https://redhat.atlassian.net/browse/AROSLSRE-2565) and ARO-30478's rejection flag.
2. **The rules in ARO-HCP, then routing:**
   - `ciTriageCandidates()`, deployed and checked against `hcp-dev-us-2` together with `ciTestClassificationsLatest()`;
   - `triage.yaml` and its test;
   - routing, once open question 1 is answered.

## How The Numbers Were Measured

The figures come from `hcp-dev-us-2`/`ServiceLogs`, on the dates given. The ADX queries read `ciFailurePatternActive()`, use the dashboard's environment rule ([`_envMap.kql`](../../tooling/tenant-quota/dashboards/ci-health/base/_envMap.kql)) and leave out aborted runs. Change the dates to re-derive them.

- **Candidates:** for each week, the keys over the candidate threshold, each counted once.
- **Persistent keys:** keys that failed in at least 3 of the 4 weeks in one environment and were never over the threshold in any of them.
- **Coarse keys:** keys whose `findings[].outcome` is `missing_evidence`, or whose `quality_reasons` include `generic_evidence`, `coarse_alert_grouping`, `upstream_missing_detail`, or a reason that marks an alert's pod or controller as unknown (`missing_subject_evidence`, `malformed_subject_evidence`, `ambiguous_subject_evidence` or `unsupported_owner_kind`). On 2026-12-18 no finding had one of those four reasons.
- **Key changes:** from `ciFailurePatterns`, which keeps every version, over the failed tests both extractor versions computed, the `fp-1` keys that are missing from the same tests' `fp-2` keys.
