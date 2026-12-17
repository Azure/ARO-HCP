# Automated CI Failure Triage And Routing

**Status:** proposed design for [ARO-28146](https://redhat.atlassian.net/browse/ARO-28146). Anything this page calls proposed does not exist yet.

Today, recurring CI failures become Jira tickets by hand: someone runs an agent every week or two. This page proposes doing that job automatically. A ChaiBot scheduled task reads failure patterns from ADX. For each pattern that recurs, it updates the ticket that already tracks it, flags a recurrence on a ticket that was resolved, or files a new one. It then routes confident Product Failures to the owning team's Jira component. The task's query, thresholds and team mapping start in its prompt, in ChaiBot's repository, and move to this repository as a KQL function and a rules file when routing is turned on ([Where The Rules Live](#where-the-rules-live)). How classifications are stored and reported is covered in [CI Failure Taxonomy Reporting](taxonomy-reporting.md).

Earlier drafts routed tickets only after someone else had filed them, first from the Release Dashboard and then from Jira. That got the direction backwards. The work starts from a failure, and routing after filing still depends on someone filing first.

```mermaid
flowchart LR
  subgraph msft["Microsoft tenant"]
    RD["Release Dashboard"]
  end
  COL["tenant-quota collector<br/>(opstool)"]
  subgraph adx["ADX: hcp-dev-us-2 / ServiceLogs"]
    RUNS[("ciJobOutcomes<br/>ciTestResults<br/>ciFailurePatterns")]
    CLS[("ciTestClassifications")]
    FN["ciTriageCandidates()"]
  end
  subgraph git["ARO-HCP repository, main"]
    YAML["triage.yaml"]
  end
  subgraph rh["ChaiBot"]
    TASK["ChaiBot aro_ops<br/>triage task"]
  end
  JIRA["Jira: ARO and AROSLSRE"]
  SLACK["CI channel"]
  RD -. "each failed test's classification,<br/>pulled by the collector" .-> COL
  COL -- "writes every run, test<br/>and pattern key" --> RUNS
  COL -. "writes classifications" .-> CLS
  RUNS --> FN
  CLS --> FN
  YAML -- "read at the start<br/>of every run" --> TASK
  TASK -- "calls with the thresholds,<br/>gets one row per pattern" --> FN
  TASK -- "searches, files, comments<br/>and routes as ChaiBot's bot" --> JIRA
  TASK -- "posts what it did" --> SLACK
  classDef proposed stroke-dasharray: 5 5
  class FN,YAML,TASK proposed
```

*Every input the task reads is in ADX or in git, and the only thing writing to Jira is ChaiBot's registered bot. Classifications reach ADX through the collector, which pulls them from the Release Dashboard ([How Classifications Get There](taxonomy-reporting.md#how-classifications-get-there)). The figure shows the flow once routing is on. Before that, there is no `ciTriageCandidates()` or `triage.yaml`: the task's prompt carries the query and the rules, and the task runs the query against the tables directly. Dashed boxes and dotted arrows are proposed. `ciTestClassifications` exists, but nothing writes to it yet.*

## Why This Exists

Each analyzed CI failure is classified with an L1 category: Azure Problems, Deployment Failures, Product Failures or Test Reliability. A Product Failure also gets an L2 subcategory naming the component at fault, such as Cluster Service, Frontend or HyperShift. The definitions are in the hcpctl prompt [`45_taxonomy_classification.md`](../../tooling/hcpctl/pkg/agent/prompts/system/45_taxonomy_classification.md). On Jira tickets, the classification appears as labels from [ARO-28139](https://redhat.atlassian.net/browse/ARO-28139): `taxonomy:product` for the L1 and, for example, `taxonomy:product:cs` for the L2. The L2 exists so that the team that owns a component fixes that component's bugs.

A failure pattern is one way of failing, such as one alert firing for one pod, grouped across every run that failed that way. Today patterns become tickets when someone runs an agent by hand. It signs its output "CIHealth Triage Agent v2", but it is not part of the CIHealth service, which has no Jira integration. For each of the past week's patterns it acts on, it does one of three things:

| Action | When | What it writes | Label | Issues since 2026-04-30 |
| :----- | :--- | :------------- | :---- | :---------------------- |
| File | No ticket tracks the pattern | An ARO bug, `[CIHealth][<env>] <failure>`, with impact, tests, runs, evidence and a classification with a "Tentative assignment". Component `aro-hcp-ci`. | `CIHealth-auto-triage` | 57 |
| Update | An open ticket tracks it | A "CIHealth Triage Update" comment. Adds taxonomy labels and `aro-hcp-ci` when missing. | `CIHealth-auto-enhance` | 73 it did not file, in ARO and AROSLSRE |
| Recurrence | The ticket was resolved or is in Release Pending, and the pattern still fails | A "CIHealth Recurrence Alert" comment listing the runs since | `CIHealth-auto-reopen` | 9 |

That arrangement has five problems:

- **It runs by hand.** The agent runs in batches every one to two weeks, so a new failure can wait two weeks for a ticket.
- **Its rules are invisible.** Its output does not reveal its threshold, its matching or its tiers, so nobody can review or tune them.
- **It does not write as a bot.** Its Jira writes cannot be told apart from a person's.
- **It stops short of routing.** The only component it sets is `aro-hcp-ci`, the CI tiger team's. [ARO-31299](https://redhat.atlassian.net/browse/ARO-31299) is labelled `taxonomy:product:cs` and says "Tentative assignment: Clusters Service team", but that team's triage component, `aro-hcp-clusters-service`, never sees it unless someone moves it by hand. On 2026-12-14, only 9 of the 22 ARO issues labelled Cluster Service, Frontend or Backend carried that team's component.
- **It files duplicates**, as people and other bots do. See [Finding The Ticket That Already Tracks It](#finding-the-ticket-that-already-tracks-it).

ARO-28146, and Phase 2 of its epic [ARO-28136](https://redhat.atlassian.net/browse/ARO-28136), ask for this job to be done automatically: on a schedule, from rules reviewed in git, under a registered bot, and with routing. The agent's output does not reveal its threshold, matching or tiers, so this design sets each one explicitly, from measurements.

## Decisions

All of these are proposed and open for review.

| Question | Decision | Why |
| :------- | :------- | :-- |
| What the flow does | Starts from failure patterns: updates the tracking ticket, flags a recurrence, or files one. Then routes confident Product Failures. | That is the manual job. Routing alone would still depend on someone filing. |
| Which environments | DEV presubmits, INT, STG and PROD, as the agent covers | Most patterns are in DEV. The manual runs stop only if all of them are covered. |
| Where patterns come from | ADX: `ciFailurePatterns` and the run tables in `hcp-dev-us-2` | CIHealth's dashboard and API, which the agent reads, are expected to be turned off ([AROSLSRE-2778](https://redhat.atlassian.net/browse/AROSLSRE-2778)). |
| When a pattern gets attention | At least 2 runs and at least 2% of its environment's runs in seven days, as starting values. At most 3 new tickets per run. | About 12 patterns a week cross it, and most already have a ticket. The cap keeps an outage from filing a burst of tickets. |
| Finding the existing ticket | By pattern key, build ID, or test and classification, in ARO and AROSLSRE. When unsure, comment, without labels or a route. | A wrong comment can be ignored. A wrong filing is a duplicate that may be routed. |
| Correcting a wrong match | A person adds a rejection label for the pattern to the ticket, and the task never matches that ticket to that pattern again | Without it, "when unsure, comment" would post the same wrong comment every week. |
| Patterns nobody should ticket | A suppression list in the rules, each entry with a reason and an end date | Some failures are known and deliberately left untracked. Without the list, a pattern closed as won't-fix more than 30 days ago would be filed again. |
| Classification | The classification that the pattern's confidently classified failures agree on, counted in runs. Where none is confident, the flow classifies the pattern itself. Where they disagree, nothing is routed. | The run analysis classifies failed tests, not patterns, and does not cover DEV. |
| What gets routed | Tickets the flow files and, once, existing tickets still unassigned in CI triage | Tickets that someone has picked up stay with them. |
| What routing does | Adds the team component, keeps `aro-hcp-ci`, never sets an assignee | Easy to undo, and the CI tiger team keeps sight of the ticket. |
| Where it runs | A ChaiBot aro_ops scheduled task that queries ADX | The only existing component that reads ADX and writes to Jira as a registered bot. |
| Who owns the task | The Service Lifecycle team | It already owns CIHealth and every component the flow uses. |
| How often | Its own schedule, left open | Safe at any schedule. The shadow period will show what a run costs. |
| Where the rules live | In the task's prompt for shadow mode and the switch. From the routing phase, `triage.yaml` next to [`taxonomy.go`](../../tooling/utilitytypes/taxonomy/taxonomy.go), with a KQL function that takes its thresholds as parameters. | The thresholds get tuned during shadow mode, and the query stays fixed text until a function can take parameters. Routes need the receiving teams' review, and a test against `taxonomy.go` that only this repository can run. Until the move, a rule change needs a ChaiBot deploy, short of ARO-28146's ask. |
| Who owns the rules | The CI tiger team, with each receiving team agreeing to its row, then the Service Lifecycle team | Deciding which failures are a team's bugs is part of CI triage. Until the move, ChaiBot's maintainers approve the changes. |
| Labels | Keeps the three `CIHealth-auto-*` labels and adds taxonomy labels | Filters and the daily CI report search them. Covers [ARO-28141](https://redhat.atlassian.net/browse/ARO-28141). |
| Moving off the manual runs | Two weeks in shadow mode beside the manual runs, then switch | The team compares the two first. |

## How The Flow Works

Each run of the task does five things:

1. **Finds candidates.** It runs the candidate query, which returns one row per environment and pattern key that crossed the threshold in the trailing seven days. Until the routing phase, the query is written into the task's prompt. From then on, the task calls the proposed KQL function `ciTriageCandidates()` with the thresholds from `triage.yaml`.
2. **Classifies** each candidate, as in [Where Each Classification Comes From](#where-each-classification-comes-from). This comes before matching, because one of the matching signals compares classifications.
3. **Finds the ticket** that already tracks each candidate, as in [Finding The Ticket That Already Tracks It](#finding-the-ticket-that-already-tracks-it). Candidates whose runs overlap, and which it judges to be the same failure, are handled as one.
4. **Acts and routes**, as the figure shows.
5. **Reports** what it filed, updated, routed and left alone to the CI channel.

```mermaid
flowchart TD
  C["Candidate: one environment and pattern key<br/>over the threshold"] --> S{"In the rules'<br/>suppression list?"}
  S -- "yes" --> SUP["Do nothing, and list it<br/>as suppressed in the report"]
  S -- "no" --> M{"Best matching ticket,<br/>leaving out rejected matches"}
  M -- "open, exact or strong match" --> U{"Did the flow update it<br/>in the last 7 days?"}
  U -- "no, or the pattern reached a new<br/>environment or a higher tier" --> UP["Post an update and add<br/>missing taxonomy labels"]
  U -- "yes" --> SKIP["Post no update"]
  SKIP --> R
  M -- "open, tentative match only" --> TENT["Comment on what is unsure,<br/>at most weekly. No labels,<br/>never routed"]
  M -- "resolved or Release Pending in the<br/>last 30 days, with runs failing since" --> REC["Post a recurrence comment,<br/>once per resolution"]
  M -- "resolved or Release Pending in the<br/>last 30 days, no runs failing since" --> QUIET["Post nothing, and list it<br/>in the report as possibly fixed"]
  M -- "none, only weak matches, or only<br/>resolved over 30 days ago" --> FILE["File an ARO bug in CI triage,<br/>naming any weak matches<br/>(at most 3 per run)"]
  UP --> R{"Confident Product Failure with a mapped L2,<br/>no taxonomy label against it, on a ticket<br/>filed now or unassigned in CI triage?"}
  FILE --> R
  R -- "yes" --> ROUTE["Add the team component"]
  R -- "no" --> STAY["Leave it in CI triage"]
```

*What happens to one candidate. Only an exact or strong match can add labels or a team component to an existing ticket. No path resolves, closes, reopens or links a ticket.*

Here is a real candidate row, for the pattern behind ARO-31299, computed for DEV runs that started from 2026-12-01 to 2026-12-07:

```jsonc
{
  "env": "dev",                    // from the job name, as the CI Health dashboard does
  // The pattern key the extractor writes to ciFailurePatterns. It is the same
  // in every run that fails this way, and readable enough to quote in a ticket.
  "key": "alert:\"svc\":\"KubePodNotReady\":\"pod\":\"clusters-service\"",
  "keyId": "eb564e2d4f28",         // first 12 hex digits of the key's SHA-256; names the key in a rejection label
  "coarse": false,                 // true when the extractor marked the key as grouping loosely; see What Counts As The Same Failure
  "canonical": "alert [svc] KubePodNotReady fired for pod clusters-service",
  "tests": ["[aro-hcp-observability] [svc] alert KubePodNotReady does not fire"],
  "testCount": 1,                  // "tests" is capped; one stalled cluster creation can fail dozens
  "runsHit": 9,
  "envRuns": 435,                  // every DEV run that started in the window, aborted runs excluded
  "impactPercent": 2.07,           // 9 / 435: just over the 2% threshold
  "firstSeen": "2026-12-02T01:09:56Z",
  "lastSeen": "2026-12-07T18:30:03Z",
  "runs": ["2130006943794728960", "2129832387444477952", "2129660213672808448", "…"],
  // The run analysis of this pattern's failures, counted in runs.
  "analysis": {
    "runsAnalyzed": 0,             // DEV presubmits are never analyzed
    "confident": []
  }
}
```

The `analysis` field comes from the function. The query in the task's prompt returns the same fields without it, because there are no run-analysis classifications to join yet.

Notice what the row does not have: a ticket key. The query knows nothing about Jira. Matching a pattern to a ticket is the task's job, because it needs Jira search and judgment.

Follow that row through a run on 2026-12-08, as if ARO-31299 did not exist yet:

1. **Classify.** None of the nine runs was analyzed, so the task classifies the pattern itself. Suppose it agrees with the agent: Product Failures, Cluster Service, low confidence.
2. **Match.** No ticket lists any of its build IDs. A text search for the alert and the pod finds [ARO-30372](https://redhat.atlassian.net/browse/ARO-30372), an open umbrella issue for alert-test failures in the same job, which is a weak match. [AROSLSRE-1656](https://redhat.atlassian.net/browse/AROSLSRE-1656), about the same alert on the same pods, closed on 2026-08-03, too long ago to count as a recurrence.
3. **File.** The task files the ticket in CI triage with `CIHealth-auto-triage`, `taxonomy:product` and `taxonomy:product:cs`, puts the pattern key and its `keyId` in the description, and names ARO-30372 as possibly related. The Helm error that the agent also described is mentioned as evidence. It is not a candidate itself: that week it was split over two keys, in 5 runs and 2.
4. **No route.** The confidence is below 0.7, so the ticket names Cluster Service as the likely team and stays in CI triage. That is the right outcome: the agent itself noted that the failure "may be environmental".
5. **Next run.** The same row comes back, a search of descriptions for the `keyId` finds the new ticket, and the flow filed it less than seven days earlier, so the task does nothing.

## When A Pattern Gets Attention

A pattern needs attention when it fails at least 2 runs, and at least 2% of its environment's runs, in the trailing seven days. Both numbers are starting values, written into the task's prompt at first and kept in `triage.yaml` from the routing phase. In the four weeks from 2026-11-16 to 2026-12-13, that gave about 12 candidates a week: 4.5 in DEV, 2 in INT, 2 in STG and 3.8 in PROD ([measured](#candidates-per-week)). In INT, STG and PROD, two runs are already more than 2% of a week's runs, so the 2% rule matters only in DEV, where it cuts about 23 keys a week to between 4 and 5. Most candidates already have a ticket, so most of the flow's writes will be updates. The counts are upper bounds, because one failure can be split across several pattern keys.

Three more rules keep the flow from writing too much:

- **One update per ticket per week.** However often the task runs, it posts at most one update to a ticket in seven days, unless the pattern reaches a new environment or a higher impact tier. The agent posts weekly, so people are used to that pace.
- **Impact tiers from the daily CI report.** A pattern is Critical at 10% of its environment's runs or more, Major from 5% to 10%, and Normal below 5%. The report uses the same thresholds, although it applies them to INT, STG and PROD added together. The flow sets the priority from the tier on tickets it files, and states the tier in each update. It never changes the priority of a ticket someone else filed.
- **At most three new tickets per run.** Candidates are handled PROD first, then STG, INT and DEV, and by impact within each. Any that would be filed after the third are listed in the report as not filed. An outage that breaks many tests in new ways should not turn into a burst of tickets that people then close as duplicates. Candidates that still cross the threshold are filed on later runs.

## Finding The Ticket That Already Tracks It

Missing an existing ticket is the costly mistake. The flow would file a duplicate, and if it routed that duplicate, a team would get work it already has. Duplicates are common already. On 2026-12-15, 5 of the 22 ARO issues labelled Cluster Service, Frontend or Backend were on one side of a Duplicate link. The Triage Agent, ChaiBot's own Jira bot and people all file them, and the earlier ticket is often in the other project ([examples](#duplicates)).

### What Counts As The Same Failure

No ticket carries an identifier for its failure today. The best one available is the pattern key. The collector's extractor writes a normalized key for each failed test to `ciFailurePatterns`, as `findings[].key`, read through `ciFailurePatternActive()`. The same failure in different runs gets the same key, and all 2,300 failed tests ingested from 2026-11-15 to 2026-12-15 had one ([measured](#pattern-key-coverage)). Keys are strong evidence in one direction only. ARO-31299's alert has one key in all its runs, but the Helm error in the same runs was split over two keys that week, because its message varies. Two failures that share no key may still be the same.

Two failures that share a key are the same, unless the extractor marked the key as coarse. It does that in three cases. A test with no failure text gets a key built from the test name alone (outcome `missing_evidence`). A generic alert's key leaves out the pod (`coarse_alert_grouping`). And when the only evidence is generic, such as a bare "context deadline exceeded", unrelated failures get one key (`generic_evidence`, `upstream_missing_detail`). Coarse keys are rare: 42 of 2,248 keys, and 399 of 15,122 findings ([measured](#coarse-keys)). The candidate query says whether each key is coarse, and a coarse key alone is only a tentative match, even in the description of a ticket the flow filed for it.

Tickets the flow files carry their pattern keys, and each key's `keyId`, in the description. A `keyId` is twelve hex digits, a single search term, so a search of descriptions for it (`description ~`) finds those tickets exactly. Only the flow writes a `keyId` into a description, when it files the ticket, and it never edits a description afterwards. Updates quote the `keyId` too, so that people can reject the match. But a `keyId` found only in a comment, or a pattern key found only in the flow's own comments, proves nothing about the ticket: it shows that the flow matched the ticket before, perhaps tentatively, so the task weighs the ticket on its other signals. A search for the key itself is weaker, because Jira's text search splits a key into words at its quotes and colons. For older tickets, and tickets people file, the task falls back on weaker signals. The signals, strongest first:

| Signal | How the task finds it | Strength |
| :----- | :-------------------- | :------- |
| A ticket's description quotes one of the candidate's `keyId`s | Jira search of descriptions for the `keyId` | Exact, unless the key is coarse: then tentative |
| A ticket quotes one of the candidate's pattern keys | Jira phrase search for the key's words | Strong, unless the key is coarse: then tentative |
| In one of the ticket's runs, the test the ticket is about failed with one of the candidate's keys | Find the ticket by a Jira text search for each of the candidate's build IDs, or by the weaker signals below. A search for `2130006943794728960`, one of ARO-31299's runs, finds ARO-31299. Then look up the pattern keys of the ticket's runs in ADX, test by test. | Strong, unless the key is coarse or that test failed with more than one key in that run, as 25 of 1,248 failed presubmit tests did ([measured](#failed-tests-with-more-than-one-key)): then tentative |
| A ticket names the same test and the same classification | Jira text search for the test name | Tentative: enough to comment instead of filing, not to add labels or a team component |
| A ticket lists one of the candidate's runs, for a different test | Jira text search for each build ID | Weak. One run can fail many tests: 14 of the 77 failed gating runs from 2026-11-14 to 2026-12-14 failed more than five. |
| A ticket names the same alert, error code, or function | Jira text search, as the daily CI report does | Weak |

The searches cover ARO and AROSLSRE, including tickets resolved in the last 30 days:

```jql
project in (ARO, AROSLSRE) AND issuetype != Epic
  AND (statusCategory != Done OR resolutiondate >= -30d)
  AND (labels is EMPTY OR labels not in ("ci-triage-rejected:<keyId>"))
  AND text ~ "<a keyId, a pattern key, a build ID, a test name, or the error signal>"
```

The label clause leaves out tickets where a person rejected the match for the key being searched. It needs its `labels is EMPTY` half, because `labels not in` alone also drops every ticket that has no labels. A rejection belongs to one key, not to the whole ticket. For a candidate that groups several keys, each key is searched with only its own label, so rejecting one key does not hide a match on another and cause a duplicate. A search that is not about one key, by build ID, test name or error signal, leaves out only the tickets that rejected every one of the candidate's keys. A ticket matched through a group is never updated about a key rejected on it.

### What The Task Does With The Match

The figure in [How The Flow Works](#how-the-flow-works) shows the outcomes. Five rules sit behind it:

- **When unsure, comment.** If only a tentative signal links an open ticket to the candidate, the task comments on that ticket instead of filing a new one, and says what it is unsure about. The comment adds no labels, and the task never routes a ticket on a tentative match. A person can tell a wrong comment from its text, but a duplicate is noticed only after a team has started on it. With several strong open matches, it updates the most recently active one and names the others.
- **Flag a recurrence, never reopen.** A person decides whether the fix failed or has not rolled out yet. A recurrence needs a run that started after the ticket was resolved or moved to Release Pending. If every one of the candidate's runs started before that, the failures predate the fix, so the task posts nothing and lists the ticket in the report as possibly fixed.
- **Leave the ticket's shape alone.** The task never resolves, closes or reopens a ticket, never adds a link, and never edits a ticket's description, assignee or priority after filing. A link shows up on the other issue too, often another team's, so a wrong one is noise in their backlog.
- **Respect a rejected match.** Every update names the pattern key and its `keyId`, and says how to reject the match: add the label `ci-triage-rejected:<keyId>` to the ticket. A pattern key holds quotes and spaces, which a label cannot, so the label carries the short ID instead. Every later search for that pattern leaves the ticket out. A person who splits two failures that shared a ticket does the same.
- **Skip suppressed patterns.** A pattern in the rules' suppression list is not filed, updated or routed. The report lists it as suppressed, with the entry's reason. Every entry has an end date, so a pattern is never silenced for good by accident.

The daily CI report already searches Jira for each pattern's tickets. The two should take their matching rules from the same file in ChaiBot's repository, so that they cannot drift apart.

## Where Each Classification Comes From

A classification belongs to a failed test in one run, not to a pattern. The Release Dashboard analyzes a run and classifies each failed test in the context of that run, and `ciTestClassifications` keeps one row per failed test in a run, keyed by `buildId`, `source` and `testId` (see [Data](taxonomy-reporting.md#data) in the reporting design). A pattern groups the same failed tests across runs. So a pattern has no classification of its own, only the classifications of its failures, and those are not spread evenly:

```mermaid
flowchart LR
  R1["Run<br/>2122824774521458688"]
  R3["Run<br/>2123013201812525056"]
  R2["Run<br/>2122864843575791616"]
  P["Pattern error:1249a926…<br/>cluster creation did not complete<br/>3 runs, 158 failed tests<br/>tracked by ARO-29389"]
  Q["Core quota exceeded<br/>in swedencentral<br/>cited on ARO-30166"]
  R1 -- "52 failed tests" --> P
  R3 -- "56 failed tests" --> P
  R2 -- "50 failed tests" --> P
  R2 -- "2 failed tests" --> Q
```

*Three PROD gating runs from 2026-11-17 and 18. When cluster creation stalled, about 50 tests in each run failed with the same key, so one pattern holds 158 failed tests from 3 runs. One of those runs also failed 2 tests on a core quota, so it is cited on ARO-29389, labelled `taxonomy:product:cs`, and on ARO-30166, labelled `taxonomy:azure`. Both labels are right, about different tests. Other failed tests in these runs are not shown.*

There are two sources of classification:

| Source | What it classifies | Feeds the certainty metric |
| :----- | :----------------- | :------------------------- |
| The run analysis, in `ciTestClassifications` | Each failed test in an analyzed run: gating runs today, periodic and batch runs once [ARO-28430](https://redhat.atlassian.net/browse/ARO-28430) and [ARO-28327](https://redhat.atlassian.net/browse/ARO-28327) land | Yes |
| The flow's own classification, using the same taxonomy definitions | A whole pattern, from its failure text, its tests and a sample of the evidence. Any pattern, DEV included. It costs one model call per pattern, about 12 a week. | No |

The candidate function combines the run analysis of a pattern's failures in three steps, so until it exists, every classification is the flow's own:

1. **Join each classification to its pattern** on `buildId`, `source` and `testId`, reading through `ciTestClassificationsLatest()` so that a test analyzed twice counts once. Over 30 days, no failed test in a gating or periodic run carried more than one key, so the join is unambiguous where there are classifications ([measured](#failed-tests-with-more-than-one-key)). An analyzed test with two keys would be left out of both patterns, because the analysis does not say which error it judged.
2. **Count runs, not failed tests.** A run counts towards an L1 and L2 when at least one of the pattern's failures in it has that classification with a confidence of at least `minConfidence`, 0.7. Counted per failed test, the three runs above would weigh as much as 158 runs.
3. **Require agreement.** The pattern takes the run analysis's classification when at least one run counts towards a classification and no run counts towards a different one.

When there is no agreement, one of two things is true:

- **No failure has a confident classification**, because none was analyzed or none reached 0.7. The task classifies the pattern itself.
- **Confident classifications disagree.** The task does not classify the pattern itself to break the tie. The ticket shows the split and gets only the taxonomy labels the classifications share, such as `taxonomy:product` when they agree on the L1 but not the L2. It is not routed.

Every ticket and update states which source its classification came from, and shows the counts. For the pattern in the figure, the candidate row's `analysis` would look like this. The values are illustrative, because nothing writes to `ciTestClassifications` yet:

```jsonc
"analysis": {
  "runsAnalyzed": 3,          // runs with at least one of the pattern's failures classified
  "failuresAnalyzed": 158,    // shown in the ticket, never used to decide
  "confident": [              // one entry per L1 and L2 at minConfidence or more, counted in runs
    {"l1": "Product Failures", "l2": "Cluster Service", "runs": 3}
  ]
}
```

The three runs agree, so the task uses Product Failures, Cluster Service. Now break it. Had two of the 50 failures in run 2122864843575791616 come back as Test Reliability at 0.8, `confident` would gain `{"l1": "Test Reliability", "l2": "", "runs": 1}` and the task would not route, although 156 of 158 failures agree. That is deliberate: the team prefers to underreport rather than report falsely ([AROSLSRE-2404](https://redhat.atlassian.net/browse/AROSLSRE-2404), 2026-10-20). If strays block many patterns in the shadow period, the rule can take the majority within each run instead.

The weekly CI report tags each top pattern with a looser rule, the L1 that carries most of the pattern's weight ([The Breakdown](taxonomy-reporting.md#the-breakdown)), because a tag is a best guess and routing sends work to a team. Both count each run once.

## Routing

Routing adds a team's component to a ticket. It needs a confident Product Failure with an L2 the mapping routes: either a classification the run analysis agrees on, or the flow's own classification at a confidence of 0.7 or more. Two kinds of ticket are routed:

- **A ticket the flow files.** It sets the team component and the label `taxonomy-route-checked` at filing time. A ticket filed without a route gets neither, so a later run can still route it once its classification is confident.
- **An existing ticket still unassigned in CI triage, matched by an exact or strong signal.** Unassigned means the ticket has `aro-hcp-ci`, none of the mapped team components, and no assignee. A tentative match is never enough to route. The flow routes it once and adds the label `taxonomy-route-checked`, so that if a team removes the component, the flow never adds it back. This is how tickets filed before the switch, such as ARO-31299, reach their teams.

A ticket whose taxonomy labels contradict the classification is never routed, whoever added them. An update adds only the taxonomy labels that agree with those already on the ticket, never removes one, and states the disagreement instead. So when the flow files a ticket under Cluster Service at low confidence and later classifies the failure as Frontend, the ticket keeps `taxonomy:product:cs`, gains no Frontend label, and stays in CI triage until a person settles it.

Routing keeps `aro-hcp-ci`, so the CI tiger team keeps sight of the ticket, and never sets an assignee.

### Where The Rules Live

The flow's rules are its thresholds, its cap on new tickets, its update and recurrence intervals, its impact tiers, its confidence threshold, its suppression list and its team mapping. They live in two places during the rollout:

- **Shadow mode and the switch: in the task's prompt.** The prompt, in ChaiBot's repository, holds the candidate query, with the thresholds written into it, and the mapping as a table. A change is a ChaiBot pull request, and it takes effect after ChaiBot's next deploy.
- **From the routing phase: in this repository.** One pull request adds `ciTriageCandidates()`, which takes the thresholds as parameters, and `triage.yaml` next to `taxonomy.go`, with a unit test that requires a route for every L2 value in `taxonomy.go`. The task then reads the file from `main` at the start of each run and passes its thresholds to the function. Its prompt keeps only the decision rules. A merged change takes effect on the next run, with no deploy.

Three reasons not to start in this repository:

- **The thresholds will change during shadow mode.** Tuning them is what the shadow period is for, and a small ChaiBot change merges quickly.
- **The query stays fixed text.** The task sends the query exactly as written, and it was checked against ChaiBot's read-only query rules and against `hcp-dev-us-2` before it went into the prompt. Reading the numbers from a file before the function exists would mean the model writing them into the query on every run, which is a new way to get the query wrong. A function with parameters removes that.
- **Routes do nothing yet.** Every route stays off until the receiving teams confirm their rows of [the mapping](#the-mapping). That confirmation is the review this repository gives.

Three reasons to move:

- **The right reviewers.** Until the move, rule changes are reviewed in ChaiBot's repository, not by the CI tiger team and the receiving teams in this one.
- **The test.** A test that fails when `taxonomy.go` gains an L2 with no route can only run in the repository that holds `taxonomy.go`. When Kube Applier was added there on 2026-10-28, nothing prompted anyone to decide where its failures go, and it still has no label and no team.
- **No deploy.** ARO-28146 asks for rule changes that need no deploy. The first two phases fall short of that.

A proposed shape for the file:

```yaml
# tooling/utilitytypes/taxonomy/triage.yaml (proposed, from the routing phase)
# Read by the triage task from main at the start of every run.
# A unit test fails if an L2 value in taxonomy.go has no route.
triage:
  windowDays: 7
  # A pattern needs both: at least minRuns failed runs, and at least
  # minImpactPercent of its environment's runs, within the window.
  minRuns: 2
  minImpactPercent: 2.0
  # At most one update per ticket in this many days, unless the pattern
  # reaches a new environment or a higher impact tier.
  updateIntervalDays: 7
  # A ticket resolved within this many days still tracks the pattern.
  recurrenceDays: 30
  # Impact tiers, in percent of an environment's runs, as the daily CI report marks them.
  tiers: {critical: 10.0, major: 5.0}
  # Below this confidence, a classification is shown, but it does not count
  # towards a pattern's agreed classification and never routes.
  minConfidence: 0.7
  # New tickets per run. Candidates past the cap are reported, not filed.
  maxNewTicketsPerRun: 3
# Patterns that are not filed, updated or routed while their entry lasts.
# Each entry needs a key, a reason and an end date ("until", YYYY-MM-DD).
suppress: []
routes:
  - l2: "Cluster Service"
    label: "taxonomy:product:cs"
    component: "aro-hcp-clusters-service"
    # Already routed if the issue has any of these; nothing is added.
    alreadyRoutedBy: ["aro-hcp-clusters-service", "aro-hcp-clusters-service-east", "aro-hcp-clusters-service-west"]
  - l2: "Frontend"
    label: "taxonomy:product:frontend"
    component: "aro-hcp-1p"
  - l2: "Backend"
    label: "taxonomy:product:backend"
    component: "aro-hcp-1p"
  # Every L2 value needs an entry, even with no route, so that the unit test
  # forces a decision for each new one.
  - l2: "HyperShift"
    label: "taxonomy:product:hypershift"
    component: null
    reason: "HyperShift bugs are filed in OCPBUGS, not ARO"
  - l2: "RH Upstream"
    label: "taxonomy:product:rh-upstream"
    component: null
    reason: "Upstream projects track these bugs in their own trackers"
  - l2: "Maestro"
    label: "taxonomy:product:maestro"
    component: null
    reason: "No ARO component or receiving team yet"
  - l2: "Kube Applier"
    label: null
    component: null
    reason: "No label, ARO component or receiving team yet"
```

Look at what is not in it: no project key per route, no assignee, and no confidence per route. New tickets always go to ARO, assignment stays with the team, and one confidence threshold applies to every route. The candidate function takes `windowDays`, `minRuns`, `minImpactPercent` and `minConfidence` as parameters, so the file, not the function, holds the numbers.

**Ownership.** The CI tiger team owns the rules, in the prompt and then in the file, because deciding which failures count as a team's bugs is part of CI triage. A route is added or changed only with the receiving team's agreement. The `aro-hcp-ci` component describes the tiger team as temporary. When it ends, the file moves to the Service Lifecycle team, which owns the task.

### The Mapping

| Label | Component added | Evidence the team uses it |
| :---- | :-------------- | :------------------------ |
| `taxonomy:product:cs` | `aro-hcp-clusters-service` | The team's triage component, "set before being assigned to the east or west team". Tickets routed by hand already carry it or its east and west variants. |
| `taxonomy:product:frontend` | `aro-hcp-1p` (unconfirmed) | Described as "First Party services that make ARO part of Microsoft Azure cloud". Reading that as the RP frontend is this design's assumption. ARO-29608 was routed there by hand. |
| `taxonomy:product:backend` | `aro-hcp-1p` (unconfirmed) | Same component. [ARO-28029](https://redhat.atlassian.net/browse/ARO-28029) was routed there by hand. |

The Frontend and Backend rows need confirming before routing is turned on. Of the 10 ARO issues labelled frontend or backend on 2026-12-14, 2 carried `aro-hcp-1p` and 2 carried a Clusters Service component ([ARO-30179](https://redhat.atlassian.net/browse/ARO-30179), [ARO-25838](https://redhat.atlassian.net/browse/ARO-25838)). Either those were mislabelled, or the frontend and backend have more than one owning team.

The other L2 values are not routed at first:

- **HyperShift.** Its bugs are filed in OCPBUGS, under components such as `HyperShift / ARO`, and only 2 issues use ARO's `HyperShift` component. Routing would mean filing or linking an OCPBUGS bug.
- **RH Upstream.** The owners are upstream projects such as MCE, ACM and OLM, and the CI team files those bugs where each project tracks them.
- **Maestro and Kube Applier.** Neither has an ARO component or a named receiving team. Kube Applier has no label yet.

## Where The Flow Runs

ARO-28146 lists four candidates. Looking into them turned up two more.

| | Option | Can act on | Writes to Jira as | Verdict |
| :- | :----- | :--------- | :---------------- | :------ |
| A | Release Dashboard, after each analysis | Gating runs only | The Release Dashboard, from the Microsoft tenant | No. It cannot see DEV, where most patterns are. |
| B | Tide batch analyzer | Batch runs only | A service on opstool | No. It does not exist (ARO-28327), and [batch runs have not reached ADX since 2026-09-18](taxonomy-reporting.md#what-the-numbers-will-show-at-first). |
| C | Jira Automation rule | Nothing: it fires on issue changes, not failures | Jira itself | No. Its rules are not in git, and it could read ADX only with a secret stored in the rule. |
| D | The Triage Agent, on a schedule | All | A user account, not a bot | No. It reads CIHealth's API, which is expected to be turned off. Rebuilding it on ADX with a scheduler, a bot and reviewable rules is option E. |
| E | ChaiBot scheduled task, querying ADX | All | ChaiBot's registered bot | **Recommended.** |
| F | Controller in the tenant-quota collector | All | A new service account | Runner-up. No model needed, but much cruder matching, and a new Jira client and account. |

**E. ChaiBot scheduled task.** On 2026-12-15, ChaiBot's aro_ops persona ran read-only queries against `hcp-dev-us-2` for this design, and its figures matched the cluster exactly. It writes to Jira as a registered bot, and scheduled tasks are how it already produces the daily CI report. The costs:

- **A model runs the task.** Matching a pattern to a ticket and writing a useful description need judgment. Everything else is fixed: the candidate query, the thresholds, the update interval and the mapping. The model never chooses a team.
- **Query limits.** ChaiBot's Kusto queries return a limited number of rows and take minutes to come back. The candidate query returns about a dozen rows.
- **Dev cluster only.** That is where the CI tables and `ciTestClassifications` live.

Choose F instead if ChaiBot stops being available to the team, accepting a new service account and cruder matching.

## How Often It Runs

This design settles how the flow is triggered, by its own scheduled task, but leaves how often open (open question 3). The schedule is the task's cron entry in ChaiBot's persona configuration, so changing it is a reviewed change in ChaiBot's repository, not in `triage.yaml`.

Two other triggers were rejected:

- **A step in the daily CI report.** The report already reads patterns and searches Jira, but it shows only the top few patterns, runs once a day on a time budget that minutes-long Kusto queries would use up, and reads CIHealth's API rather than ADX. The two should share matching rules, not a run.
- **On each failed run.** Nothing announces a new run. The collector writes to ADX and sends no event.

Three facts bound the schedule:

- **Running much more often buys little.** A pattern has to fail two runs, and in DEV 2% of a week's runs, about eight, before it crosses the threshold. That takes hours, not minutes.
- **Running once a day is no faster than the report.**
- **Every run costs the same, even a quiet one:** a workspace, one Kusto query and a model turn. ChaiBot cannot check ADX for new candidates before it starts the model, so a quiet run cannot be cut short. If quiet runs cost too much, the fix is a cheap check before the model starts, not a slower schedule.

Whatever the schedule, the flow is safe to run again:

- **A rerun changes nothing.** It finds the same candidates and the same tickets, because the tickets the flow files carry their pattern keys and `keyId`s, and the one-update-per-week rule stops it from repeating itself.
- **Runs never overlap**, or two runs could file the same ticket twice. ChaiBot's scheduler already guarantees this: it never starts a scheduled task while an earlier run of it is still going. The task needs no lock of its own.
- **A create is never retried in the same run.** If Jira's answer to a create is lost or unclear, the ticket may exist anyway, so the task reports the candidate as uncertain instead of filing again. The next run's search of descriptions for the `keyId` finds the ticket if it was created, and files it if not.

## Moving Off The Manual Runs

1. **Shadow.** The task runs on its schedule, but posts the actions it would take to the CI channel instead of writing to Jira. A ChaiBot policy rule forbids every Jira write from the task, so the shadow phase holds even if the model tries to write. This lasts two weeks, while the manual runs continue. Comparing the two shows whether the threshold and the matching are right. The query and the rules are in the task's prompt, so the thresholds can be tuned with small ChaiBot changes.
2. **Switch.** The task starts writing to Jira, without routing, and the manual runs stop. The policy rule is narrowed, not removed: it permits only the Jira actions the flow uses, in the projects it uses them in, with a budget of three creates per run and a cap on comments. It keeps the `CIHealth-auto-*` labels, so existing filters and the daily CI report keep working.
3. **Route.** Once the receiving teams confirm their rows of the mapping, one pull request in this repository adds `ciTriageCandidates()` and `triage.yaml`, the task switches to them, and routing is turned on. From then on, an existing ticket still unassigned in CI triage is routed the next time its pattern is a candidate. Tickets whose patterns have stopped failing are not swept up; people route them as they do today.
4. **Review.** After two weeks of routing, check the duplicates filed, the routed tickets that teams sent back, and the patterns people ticketed by hand that the flow missed.

## Limits

- **It depends on ChaiBot.** If ChaiBot is down, triage waits for the next successful run. If ChaiBot stops being available to the team, the fallback is option F.
- **Until the routing phase, a rule change needs a ChaiBot deploy**, and ChaiBot's maintainers approve it ([Where The Rules Live](#where-the-rules-live)).
- **Matching is best-effort.** One failure can be split across several pattern keys, tickets without runs can only be matched by text, and the searches cover only ARO and AROSLSRE. Because the task leans towards commenting over filing, two different failures can share a ticket until a person rejects the match.
- **It reads text that outsiders can influence.** Presubmit failure output comes from any pull request, and Jira text from anyone who can comment. A crafted failure message could steer the model, and no prompt rule can prevent that. The policy rules bound the damage, because ChaiBot enforces the actions, projects and budgets they permit outside the model. What they cannot check, such as whether a comment went to the right ticket, stays visible to people, who can reject it.
- **A burst of new failures is filed over several runs.** With at most three new tickets per run, the fourth new failure in an outage waits for a later run. The report lists it in the meantime.
- **A pattern needs two runs.** A failure seen once is never ticketed. The daily CI report still shows it.
- **A split failure can stay below the threshold.** When one failure's message varies, its runs are spread over several keys, and each can fall short on its own. Grouping keys by test first would catch more, at the risk of merging different failures. The shadow period should show whether that is needed.
- **Agreement is strict.** One confident stray classification among a pattern's failures stops it from being routed.
- **The flow's own classifications do not count towards certainty.** Certainty is measured per run, from the classification of each failed test, and the flow classifies a pattern, from less evidence than the run analysis uses.
- **New tickets go only to ARO, and only three L2 values are routed.** Product Failures filed in AROSLSRE are updated but not routed, because AROSLSRE's components are Service Lifecycle work areas, not product teams.
- **It does not find root causes.** Investigating stays with people, and with ChaiBot's refinement pipeline when someone hands a ticket to it.
- **Data older than 90 days is gone.** ADX keeps 90 days, so the flow cannot match on older runs.

## Open Questions

1. Do the Clusters Service and 1P teams triage from these components, and is `aro-hcp-1p` the right home for Frontend and Backend failures? Each team should confirm before routing is turned on. (team leads)
2. Are 2 runs and 2% the right starting thresholds, and is 3 new tickets per run the right cap? The shadow period should answer this.
3. How often should the task run? Somewhere between every few hours and daily. The shadow period should show the cost of a run and how often new candidates appear.
4. Should the flow classify a pattern by running the full hcpctl analysis on one of its runs, instead of a lighter classification? That is the tool the Release Dashboard uses, but it costs more per pattern.
5. Should the flow's own classifications be written to ADX, so reports can show them separately? They do not fit `ciTestClassifications`, even with a `producer` column: its rows are failed tests in a run, and writing one row per failure would claim that each failure was analyzed. A separate table keyed by environment, pattern key and window would fit. ChaiBot has read access only today.
6. Should routing also remove `aro-hcp-ci`? This design keeps it. (CI tiger team)
7. Should HyperShift Product Failures lead to an OCPBUGS bug automatically?
8. Which team receives Maestro and Kube Applier failures, and should Kube Applier get a label?
9. What should happen to Product Failures filed in AROSLSRE?
10. Should the flow keep the `[CIHealth]` title prefix once CIHealth is turned off?
11. Who owns the matching rules shared with the daily CI report, given that the report has its own managers?
12. What should the rejection label be called? [ARO-30478](https://redhat.atlassian.net/browse/ARO-30478) already chose labels over a custom field, which would need Red Hat's Jira administrators, and proposed `cihealth-fpid-rejected:<id>` for CIHealth's pattern IDs. This design uses `ci-triage-rejected:<keyId>`, because its IDs are ADX pattern keys. Either way, labels are shared by every company-managed project, so each rejection adds one more label to everyone's list.

## Follow-Up Tickets

**1. Automate CI failure triage from a ChaiBot scheduled task (ChaiBot, owned by the Service Lifecycle team).** Acceptance criteria:

- An aro_ops task runs on a schedule set in its task definition, and never starts while an earlier run is still in progress.
- Its prompt holds the candidate query, the thresholds and the mapping, as in [Where The Rules Live](#where-the-rules-live). The query returns the rows described in [How The Flow Works](#how-the-flow-works), without `analysis`, uses the dashboard's environment rule, and excludes aborted runs.
- It acts as in [What The Task Does With The Match](#what-the-task-does-with-the-match), within the limits in [When A Pattern Gets Attention](#when-a-pattern-gets-attention). The model never chooses a team.
- It files at most three tickets per run, skips patterns in its suppression list, and leaves out tickets that carry a rejection label for the pattern. Before it starts writing to Jira, its query returns each key's `keyId` and whether the key is coarse.
- It treats a `keyId` as an exact match only in a ticket's description, never labels or routes a ticket on a tentative match, and never retries a create in the same run.
- It applies a rejection to the rejected key only, confirms a match by build ID through the keys of the test the ticket is about, and adds no taxonomy label that contradicts one on the ticket.
- Before the switch, ChaiBot's policy rules, not the prompt, bound its Jira writes: only the actions it uses, in the projects it uses them in, with a budget of three creates per run.
- Tickets it files carry their pattern keys and `keyId`s, the classification and its source, and the `CIHealth-auto-*` and taxonomy labels.
- Its matching rules come from the same file as the daily CI report's.
- It ships in shadow mode for two weeks, then writes to Jira without routing.

This ticket covers [AROSLSRE-2565](https://redhat.atlassian.net/browse/AROSLSRE-2565), and the pattern-to-ticket record and rejection flag that [ARO-30478](https://redhat.atlassian.net/browse/ARO-30478) asks for.

**2. Move the candidate query and rules into ARO-HCP, and turn on routing (ARO-HCP, then ChaiBot).** Acceptance criteria:

- `ciTriageCandidates(windowEnd, windowDays, minRuns, minImpactPercent, minConfidence)` is deployed with the CI tables. It returns the same rows as the query it replaces, and caps the test names it returns while giving their total.
- Each row's `analysis` is computed as in [Where Each Classification Comes From](#where-each-classification-comes-from).
- `triage.yaml` exists next to `taxonomy.go`, with a unit test that fails when an L2 value has no route or the file does not parse.
- The task reads `triage.yaml` from `main` at the start of each run and calls the function. Its prompt no longer holds the query, the thresholds or the mapping.
- It routes as in [Routing](#routing), only after both teams confirm open question 1.

## How The Numbers Were Measured

All queries ran against `hcp-dev-us-2`/`ServiceLogs` and Jira on the dates given. Change the dates to re-derive them. The environment rule is the one in the dashboard's [`_envMap.kql`](../../tooling/tenant-quota/dashboards/ci-health/base/_envMap.kql).

### Candidates Per Week

Weekly averages over the four weeks from 2026-11-16 to 2026-12-13. Every DEV run in those weeks was a presubmit, 1,530 of 1,530, so the environment rule alone selects the scope in [Decisions](#decisions). INT, STG and PROD count every run type.

| Environment | Runs | Failed runs | Distinct pattern keys | Keys in 2 or more runs | Keys in 2 or more runs and 2% or more of runs |
| :---------- | ---: | ----------: | --------------------: | ---------------------: | --------------------------------------------: |
| DEV | 382.5 | 141.2 | 94.0 | 23.2 | 4.5 |
| INT | 38.8 | 18.5 | 6.5 | 2.0 | 2.0 |
| STG | 23.2 | 10.8 | 7.8 | 2.0 | 2.0 |
| PROD | 41.5 | 11.2 | 18.2 | 3.8 | 3.8 |

```kusto
let envOf = (j:string) { case(
    j matches regex @"integration(-canary-arm-endpoint)?-e2e-parallel", "int",
    j matches regex @"stage(-canary-arm-endpoint)?-e2e-parallel", "stg",
    j matches regex @"prod(-canary-arm-endpoint)?-e2e-parallel", "prod",
    j contains "e2e-parallel", "dev", "other") };
let runs = ciJobOutcomes
  | where startedAt >= datetime(2026-11-16) and startedAt < datetime(2026-12-14) and overallResult != "ABORTED"
  | summarize arg_max(ingestion_time(), jobName, failed, startedAt) by buildId
  | extend env = envOf(jobName), week = bin(startedAt - datetime(2026-11-16), 7d)
  | where env != "other";
let totals = runs | summarize total = dcount(buildId), failedRuns = dcountif(buildId, failed) by env, week;
ciFailurePatternActive()
| join kind=inner (runs | where failed) on buildId
| mv-expand finding = findings
| extend key = tostring(finding.key)
| where isnotempty(key)
| summarize nruns = dcount(buildId) by env, week, key
| join kind=inner totals on env, week
| extend impact = 100.0 * nruns / total
| summarize keys = count(), in2plus = countif(nruns >= 2), candidates = countif(nruns >= 2 and impact >= 2.0),
            weeklyRuns = take_any(total), weeklyFailed = take_any(failedRuns) by env, week
| summarize avg(weeklyRuns), avg(weeklyFailed), avg(keys), avg(in2plus), avg(candidates) by env
```

### Pattern-Key Coverage

Measured on 2026-12-17, over the failed tests ingested from 2026-11-15 to 2026-12-15: all 2,300 had a key. Those tests carried 424 distinct keys, and 117 of the keys appeared in more than one run. Count keys through the failed tests, as here, and not by when their patterns were computed. A new extractor version recomputes every retained result, so the patterns computed in any 30 days can cover the whole 90-day retention.

```kusto
let failedTests = ciTestResults
  | where failed and ingestion_time() >= datetime(2026-11-15) and ingestion_time() < datetime(2026-12-15)
  | distinct buildId, source, testId;
let keyed = ciFailurePatternActive()
  | mv-expand finding = findings
  | extend key = tostring(finding.key)
  | where isnotempty(key)
  | distinct buildId, source, testId, key;
let coverage = failedTests
  | join kind=leftouter (keyed | distinct buildId, source, testId | extend hasKey = true) on buildId, source, testId
  | summarize failedTests = count(), withKey = countif(hasKey == true);
let keys = keyed
  | join kind=inner failedTests on buildId, source, testId
  | summarize runs = dcount(buildId) by key
  | summarize distinctKeys = count(), inMoreThanOneRun = countif(runs > 1);
coverage | extend k = 1
| join kind=inner (keys | extend k = 1) on k
| project failedTests, withKey, distinctKeys, inMoreThanOneRun
```

### Coarse Keys

Measured on 2026-12-17, over every pattern the active extractor version had computed, which covers the 90-day retention: 399 of 15,122 findings, and 42 of 2,248 distinct keys, were coarse. The markers are the extractor's own, from `findings[].outcome` and `findings[].quality_reasons`.

```kusto
ciFailurePatternActive()
| mv-expand finding = findings
| extend key = tostring(finding.key), outcome = tostring(finding.outcome), reasons = finding.quality_reasons
| where isnotempty(key)
| extend coarse = outcome == "missing_evidence"
    or set_has_element(reasons, "generic_evidence")
    or set_has_element(reasons, "coarse_alert_grouping")
    or set_has_element(reasons, "upstream_missing_detail")
| summarize findings = count(), coarseFindings = countif(coarse),
            keys = dcount(key), coarseKeys = dcountif(key, coarse)
```

### Failed Tests With More Than One Key

Failed tests in failed runs that started from 2026-11-14 to 2026-12-13, measured on 2026-12-15:

| Run type | Failed tests | With more than one key | Most keys on one test |
| :------- | -----------: | ---------------------: | --------------------: |
| Gating | 659 | 0 | 1 |
| Periodic | 249 | 0 | 1 |
| Presubmit | 1,248 | 25 (2.0%) | 17 |

```kusto
let fam = ciJobOutcomes
  | where startedAt >= datetime(2026-11-14) and startedAt < datetime(2026-12-14) and overallResult != "ABORTED" and failed
  | summarize arg_max(ingestion_time(), family) by buildId;
ciFailurePatternActive()
| join kind=inner fam on buildId
| mv-expand finding = findings
| extend key = tostring(finding.key)
| where isnotempty(key)
| summarize keys = dcount(key) by family, buildId, source, testId
| summarize failedTests = count(), multiKey = countif(keys > 1), maxKeys = max(keys) by family
```

### Duplicates

On 2026-12-15, 5 of the 22 ARO issues labelled Cluster Service, Frontend or Backend were on one side of a Duplicate link: [ARO-28755](https://redhat.atlassian.net/browse/ARO-28755), ARO-29202, [ARO-29505](https://redhat.atlassian.net/browse/ARO-29505), [ARO-29608](https://redhat.atlassian.net/browse/ARO-29608) and [ARO-30232](https://redhat.atlassian.net/browse/ARO-30232). Every kind of filer produces them:

- The Triage Agent filed [ARO-27957](https://redhat.atlassian.net/browse/ARO-27957) and [ARO-30014](https://redhat.atlassian.net/browse/ARO-30014), both closed as duplicates of AROSLSRE issues that already tracked the failure: [AROSLSRE-989](https://redhat.atlassian.net/browse/AROSLSRE-989) and [AROSLSRE-2253](https://redhat.atlassian.net/browse/AROSLSRE-2253). It also filed [ARO-27955](https://redhat.atlassian.net/browse/ARO-27955), a duplicate of its own [ARO-27283](https://redhat.atlassian.net/browse/ARO-27283).
- ChaiBot's Jira bot filed three issues for one 401 Unauthorized failure in five days: [ARO-30782](https://redhat.atlassian.net/browse/ARO-30782), [ARO-30852](https://redhat.atlassian.net/browse/ARO-30852) and [ARO-31027](https://redhat.atlassian.net/browse/ARO-31027). All three were closed as duplicates, and the second is a clone of the Triage Agent's [ARO-30015](https://redhat.atlassian.net/browse/ARO-30015).
- People file duplicates of the agent's tickets too. [ARO-30358](https://redhat.atlassian.net/browse/ARO-30358) duplicates ARO-29202.

```jql
project in (ARO, AROSLSRE) AND issuetype != Epic
  AND labels in (<the taxonomy labels>, "CIHealth-auto-triage", "E2E_Failure")
  AND (resolution = Duplicate OR issueLinkType in (duplicates, "is duplicated by"))
```
