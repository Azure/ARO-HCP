# HCPPostUpgradeNewAlert

An alert on a customer HCP started during or after a control-plane upgrade and did not clear when the upgrade settled. The timing establishes an association, not a cause. Investigate the source alert before attributing the failure to the release.

The alert identifies the customer HCP in `resource_id`, the exact target `version`, the `region`, the service `cluster`, and the Fleet `management_cluster_resource_id`.

## When an alert is reported

Backend considers every Prometheus alert in the regional HCP workspace that it can attribute to an HCP, whatever its rule. For every upgrade in the HCP's history, whatever its state:

- **Settle point.** The upgrade settles 11 minutes after it completed, at the latest 60 minutes after it started. No upgrade has been seen to complete after more than 35 minutes.
- **New alert.** The alert became pending at or after the upgrade started and before the next upgrade started. Its rule was not pending or firing for the same workload of the HCP during the lookback, the 24 hours before the start; an earlier alert that arose under an earlier attempt at the same version does not count. It is still firing at the settle point, or starts after it.
- **Workload.** The workload is the Deployment, StatefulSet, DaemonSet or Job that the alert names. If it names only a pod, the workload is the pod name without its generated suffix, so `olm-operator-695ddbf74c-47k8x` belongs to `olm-operator`. An alert that names neither only matches other alerts of its rule that name neither.
- **Reporting window.** Backend reports the alert from 6 minutes after the settle point until 24 hours after the upgrade started, even if the alert resolves in between. A resolution reaches Backend up to 6 minutes late, and without the wait an alert that resolved just before the settle point would be reported.

An upgrade that completes:

```
                      start               completed       settled                           start + 24h
                      │                   │               │         │                       │
lookback ├─── 24h ────┤
upgrade               ╞═══════════════════╡
settling                                  ├─── 11 min ────┤
kusto ingest                                              ├─ 6 min ─┤
reported                                                            ├───────────────────────┤

A  reported                   ██████████████████████████████████████████████
B  no                         ██████████████████████
C  reported                                                               ████████████
D  no         ████████████████████████████████████
E  no      ███████            ██████████████████████████████████████████████
```

- A outlasts the settle point.
- B clears before it.
- C starts after it.
- D started before the upgrade.
- E is new, but its rule was already firing for the same workload during the lookback.

An upgrade that is slow or stuck settles 60 minutes after its start:

```
                      start                               start + 60 min                    start + 24h
                      │                                   │         │                       │
upgrade               ╞════════════════════════════════════════════════════════════ …
kusto ingest                                              ├─ 6 min ─┤
reported                                                            ├───────────────────────┤
```

Two upgrades in a row. An alert belongs to the upgrade that was running when it became pending:

```
                      1 starts                2 starts
                      │                       │
upgrade 1             ╞═══════════════════════╡
upgrade 2                                     ╞═════════════════╡

F  for 1                      ████████████████████████████████████████████████
G  for 2                                            ██████████████████████████████████
```

## Delays

Backend learns about an alert later than it happens. The values below come from historical data; the [evidence annex](../controllers/post-upgrade-alert-evidence.md) explains them and the durations of the rule.

- **Azure resolves late.** Azure reports an alert as resolved about 5 minutes after its condition clears. The resolved time in Kusto includes this delay.
- **Events arrive late.** An event reaches Kusto about 3 minutes after it happened. A resolution took at most 6 minutes, a firing at most 10.
- **Backend refreshes every minute.**

What follows from this:

- An alert that the rollout raised is ignored if its condition clears within about 6 minutes after the upgrade completed. That is the 11 minutes of settling less the 5 minutes Azure takes to resolve it.
- At the settle point Backend can lack a resolution from the last 6 minutes. That is why it reports on an upgrade only 6 minutes after the settle point.
- A finding appears 6 to 8 minutes after the settle point, because the refresh and the metric each run every minute. For an alert that starts later, it appears up to 12 minutes after the alert fired.

## Investigate

1. Find the source rules that qualified. Query the service workspace with the HCP ID and version from the alert. Multiple episodes of the same source rule share one name.

   ```promql
   max by (source_alert_name) (
     backend_cluster_upgrade_new_alert_info{resource_id="<hcp-arm-id>", version="<target-version>"}
   )
   ```

2. Find the upgrade. Read the HCP's ServiceProviderCluster (SPC) and look up the reported version in `status.controlPlaneVersionHistory`. Record its start time and work out its settle point. If the same version was attempted twice, examine both attempts.

3. Find the underlying alerts. Look for the source rules from step 1 in the alerts of the regional HCP Azure Monitor workspace, or in the `alertEvents` table of the MonitoringEvents database. An alert belongs to the HCP when it carries the HCP's `resource_id`, or one of the SPC's hosted-cluster and control-plane namespaces. If it carries both a `resource_id` and a namespace, both have to be the HCP's. Backend counted the alerts that became pending at or after the start of the upgrade and were still firing at the settle point, or that started after it. An alert became pending at its firing time less the pending time of its rule.

4. Inspect the source alert. Read its labels to find the affected component. A source rule that raises its own incident is handled there; this alert adds the link to the upgrade.

If an alert you expect is not reported, check whether its rule already fired for the same workload under another version in the 24 hours before the start. Backend does not count it then.

## Not reported

- Alerts during the installation of the HCP.
- Alerts on an HCP that is being deleted.
- Alerts about objects inside the customer's cluster. They carry a `hostedcontrolplane` label.
- An alert whose rule was pending or firing for the same workload under another version in the 24 hours before the upgrade started. This also holds when that earlier alert only accompanied the rollout of an earlier upgrade and cleared with it.
- Alerts that Backend cannot attribute to the HCP: they carry neither one of its two namespaces nor its `resource_id`.
- Anything later than 24 hours after an upgrade started, even if that upgrade is still running.
- Anything while the alerts of the HCP workspace are not delivered to Kusto. [BackendHCPAlertRefreshStale](hcp-alert-refresh-stale.md) does not fire then, because the refresh succeeds without alerts.

The Backend gauge keeps its last value while [BackendHCPAlertRefreshStale](hcp-alert-refresh-stale.md) fires, so this alert can stay open past its reporting window.
