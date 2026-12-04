# Bug Health Definitions

This document defines what a healthy ARO HCP bug backlog looks like. It is
the shared reference for people triaging bugs and for any automation that
tracks backlog health (for example scheduled reports and notifications).

Scope: bugs in the primary ARO HCP bug tracker, see
[bug-reporting.md](bug-reporting.md).

## Triaged

A bug is considered triaged when all of the following are true:

- Priority is set (not `Undefined`).
- It has a taxonomy classification, see [bug-taxonomy.md](bug-taxonomy.md):
  an L1 category, plus an L2 subcategory only when L1 is Product Failures.
  In Jira the classification is recorded with labels following the pattern
  `taxonomy:<l1>` and, for Product Failures, `taxonomy:product:<l2>`
  (for example `taxonomy:deployment`, `taxonomy:product` with
  `taxonomy:product:backend`, or `taxonomy:product:rh-upstream`). The exact
  L1/L2 label names are defined by the maintainers of the taxonomy.
- It has an owner: an assignee or a `team-*-backlog` label.

## Triage SLO

| Bug | Target |
|---|---|
| `CustomerImpact` label, or priority Critical / Blocker | Triaged within 1 business day |
| All other new bugs | Triaged within 2–3 business days |

## Stale Bugs

| Status | Stale when |
|---|---|
| `New` / `Backlog` | No human activity for 30 days |
| `In Progress` | No activity for 21 days |
| `Review` | In `Review` for 14 days or more |
| Blocked by another bug | Re-checked when the linked blocker (e.g. an OCPBUGS bug) is closed |

Human activity means a status change or a comment made by a person. The Jira
`Updated` field is not a reliable staleness signal, because bulk edits and
automation update it without any real progress on the bug.

## Obsolete Candidates

The following bugs are candidates for closure:

- `E2E_Failure` / `ci-flake` bugs with no recurrence in CI for 30 days,
  only after checking that:
  - the lack of failures is not caused by a lack of runs (for example, the
    test was disabled or skipped while it was failing), and
  - the failure is unlikely to be caused by the product or service under
    test. A flake that revealed a real product gap (for example missing
    validation) stays open until that gap is closed, even if it did not
    recur.
- Likely duplicates (see [bug-searching.md](bug-searching.md)).

Obsolete candidates are proposed for closure; a person makes the final
decision.

Tracker bugs whose blocking upstream bug is resolved (see
[bug-reporting.md](bug-reporting.md)) are not closure candidates. Instead,
update the ARO bug with the component and version that contain the fix, and
raise that a dependency update is needed, so that ARO HCP can update the
dependency and plan how to test it and when to roll it out.

## Velocity KPIs

Backlog health is tracked with the following KPIs:

- Weekly inflow vs. outflow (bugs created vs. resolved).
- Median time-to-triage.
- Median time-to-resolve.
- Age distribution of open bugs by component and team.
