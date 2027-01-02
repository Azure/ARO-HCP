# Alert Suppression

Operator-invoked, audited, time-bounded suppression of alert *notifications*
for ARO HCP. ICM tickets are withheld while the underlying alerts keep firing
and stay visible in Azure Monitor and Grafana. This is the ARO-HCP
equivalent of the suppression capability ARO Classic has via Geneva Monitor,
designed by the *alert-notification-suppression-via-geneva-actions*
enhancement (ARO-28932).

## Overview

An operator (SRE) declares *what* to suppress — which alert rule, an optional
filter on the alert context, for how long, and why — through Geneva Actions.
The regional Admin API validates the request against the alert rule catalog
and writes it as the `suppression` member of the alert rule's
`AlertRuleCatalogEntry` document in the regional CosmosDB. The alert
suppression controller in the fleet controller-manager reconciles that
desired state into actual state: Azure alert processing rules (APRs) that
use `RemoveAllActionGroups` for matching alerts, scoped to the region's
Azure Monitor Workspaces. The suppression window is carried as the APR's own
schedule, so Azure enforces expiry independently of the controller.

Components:

| Component | Role |
|---|---|
| Admin API routes (`/admin/v1/alertrules`) | read the alert rule catalog, write the suppression member of the catalog entry; hold no Azure or ICM suppression permission |
| CosmosDB (regional) | `AlertRuleCatalogEntry` documents: the catalog (controller-owned `status`) with the suppression desired state (Admin-API-owned `suppression` member) on the same document |
| fleet controller-manager | the alert suppression controller: one reconcile pass every poll interval (default 30s) that catalogs new alert rules, renders suppressions, corrects drift, retires entries of rules missing upstream past the grace period (`retireAfter`, default 2h), and deletes orphaned rules |
| Azure (dedicated APR resource group, `aprRG` config key) | rendered alert processing rules, tagged `aroHCPPurpose: fleet-alertsuppression-controller` |

## Usage

Suppressions are addressed by their scope (the Azure Monitor Workspace the
alert rule belongs to, e.g. `hcps`) and the fully qualified alert rule name
as Azure Monitor reports it (for example `kubernetes-apps/KubePodNotReady`;
names may contain any number of `/` separators); both are route segments.

```
# Declare (create or replace) a suppression for one alert rule, filtered to
# one cluster, for a 24h window tied to a Jira follow-up:
PUT /admin/v1/alertrules/hcps/kubernetes-apps/KubePodNotReady
{
  "suppression": {
    "filters": ["ocm-arohcpint-2tp8ergr17b7anmbk8c6csepetd3lidg"],
    "jira": "ARO-1234",
    "reason": "Noisy customer during known-issue investigation",
    "start": "2026-11-30T00:00:00Z",
    "end": "2026-12-01T00:00:00Z"
  }
}

# Whole-alert suppression (every instance of the alert rule) omits "filters".

# Clear a suppression before its window elapses (the catalog entry survives):
PUT /admin/v1/alertrules/hcps/kubernetes-apps/KubePodNotReady
{
  "suppression": null
}

GET /admin/v1/alertrules/{scope}                       # list the scope's entire catalog
GET /admin/v1/alertrules/{scope}/{alertRuleName...}    # inspect one rule (incl. render status)
```

Expect **5–15 minutes** of propagation between a successful PUT and
notifications actually being withheld: the request passes the Admin API, a
controller reconcile (every 30s by default), and an Azure write, after
which Azure propagates the alert processing rule. The API returns the entry's
`generation`, which increases on each PUT. To check the outcome of your PUT,
poll GET until the `Rendered` condition's `observedGeneration` matches the
generation returned by the PUT. Until then, the condition may still describe
the previous declaration. A matching condition reports success or failure
for your generation. The response also carries `missingSince` when the
controller has observed the alert rule missing upstream: the entry — and the
suppression declared on it — is retired once the rule has been missing for
the retirement grace period, so check it before relying on a declaration.

Suppressions are rendered as soon as they are declared, including ones
whose window has not opened yet: the rendered APRs carry the window as
their schedule, so Azure starts and stops withholding notifications at the
window bounds without any controller action. Declaring a suppression ahead
of time therefore needs no propagation allowance at the window start.
`Rendered=True` means the APRs exist, not that the window is open.

Any alerts that fire when a suppression window is open will not page, even
after the window ends or the suppression is cleared by an operator, until
it resolves and fires again.

## Safeguards

- **Scoped to a single alert rule.** Every PUT is validated against the alert
  rule catalog (maintained from the region's Prometheus rule groups); there is
  no way to suppress "all alerts" or an unknown rule. Filters are trimmed and
  must be at least 3 characters: they are a `contains` match on the alert
  context, which every instance of the rule shares, so a blank or
  one-character filter would suppress every instance — whole-alert
  suppression is expressed by omitting `filters`.
- **Time-bounded.** `end` must be in the future, the window may span at
  most 30 days, and `start` may be at most 30 days in the future (scheduled
  suppressions hold APR capacity from declaration). Extending a suppression
  requires re-declaring it, which re-anchors the follow-up.
- **Self-liquidating.** `jira` and `reason` are mandatory. Azure enforces the
  window through the APR schedule, and the controller deletes rendered rules
  once the window elapses.
- **Signal is preserved.** Suppressed alerts keep firing and stay visible in
  Azure Monitor and Grafana.
- **Self-cleaning.** When an alert rule has been missing upstream for the
  retirement grace period (`retireAfter`, default 2 hours), the controller
  deletes the rendered actual state first, then the catalog entry — which
  retires the suppression declared on it with it — so no orphaned
  suppression outlives its alert rule. The grace period keeps a deployment
  that briefly removes a rule (a rename, a move between groups) from
  destroying its suppression; the entry's `status.missingSince` records
  when the absence was first observed, and is cleared if the rule returns.
  A rule group listing that holds no alert rule at all for a scope (more
  likely an RBAC or configuration problem than every rule being removed)
  skips retirement for that scope entirely. An upstream case-only rename of
  an alert rule (e.g. `group/MyAlert` to `group/MYAlert`) is refreshed on
  the catalog entry and re-rendered in place, since Azure matches the alert
  rule name case-sensitively. Rendered rules of ended windows
  are removed, and rules that drifted from their declared form are
  re-rendered, within one poll interval.
- **Least privilege.** Only the fleet controller's workload identity holds
  suppression write access, and only on the resources it owns: Monitoring
  Contributor on the dedicated APR resource group and Monitoring Reader on
  the regional resource group (catalog source). The Admin API and the
  operator path hold none.

## Audit behavior

All suppression operations flow through the Geneva Actions → Admin API path,
which reuses the existing MISE authentication and audit-log middleware: every
GET/PUT is attributed to the invoking client principal and recorded in
the audit pipeline (DGrep/Kusto). Rendered Azure resources carry the
declaration's Jira reference and reason as tags, and every ARM write is
visible in the ARM activity log.

## Metrics and alerts

The controller exposes (in addition to its workqueue and leader-election
metrics):

| Metric | Purpose |
|---|---|
| `alertsuppression_window_start_timestamp_seconds` / `alertsuppression_window_end_timestamp_seconds` | window bounds (Unix seconds) of each declared suppression whose window has not ended (labels: scope, alert_rule). Derive state at query time: active is `start <= time() < end`, scheduled is `start > time()`; series are removed by the next reconcile after the window ends, so filter on `end > time()` |
| `alertsuppression_actual_rules` | controller-owned alert processing rules present in the APR resource group (tracked against the 1000-per-subscription APR cap; rules the controller does not own are not counted) |
| `alertsuppression_stuck_rules` | rules persisting past their window that could not be deleted |
| `alertsuppression_catalog_rules` | alert rules discovered per workspace (catalog size) |
| `alertsuppression_reconcile_total` / `alertsuppression_reconcile_duration_seconds` | reconcile outcomes and latency; one pass (`task="reconcile"`) runs every poll interval |
| `alertsuppression_api_requests_total` | Azure API request attempts by HTTP status code — each retried attempt included; attempts that fail without an HTTP response are recorded as `no_response` (recorded automatically by a per-retry pipeline policy in the ARM clients, not by call-site telemetry) |

Alerts (in `fleet/alerts/fleet-prometheusRule.yaml`):
`AlertSuppressionRuleCountNearCap` (warning — fires at 80% of the
1000-per-subscription APR cap, so new suppressions fail loudly before the
cap is hit).

## Removal / rollback

Suppressions are cleared early by a PUT with a null `"suppression"`
member, or retire automatically when their window elapses (Azure enforces
the schedule the controller renders) or when their alert rule disappears
upstream for the retirement grace period — the controller's retirement
sequence removes the catalog entry and the suppression declared on it
together after deleting their rendered APRs.
