# Post-Upgrade Alerts: Evidence Annex

The measurements behind the durations that decide when Backend reports an alert
as new since a control-plane upgrade, and the queries to repeat them. The
[HCPPostUpgradeNewAlert runbook](../alerts/post-upgrade-new-alert.md) describes
the rule. The durations are policy choices informed by these measurements.

## Scope

CI environments in development, 13 October to 15 December 2026. Integration,
stage and production were not measured.

- CI deletes an upgraded HCP about 40 seconds after its upgrade completes, so
  installations stand in for upgrades for the time after a rollout. An installed
  HCP lives on for about 10 minutes.
- The end-to-end tests fail an upgrade after 44 minutes.
- An HCP is observed until its provisioning state turns to `Deleting`. An alert
  that is still firing then counts as unknown.

## Settling time: 11 minutes

How long an alert that a rollout raised keeps firing after the rollout completed.

- **Measured.** Such alerts appeared on 55 of 11,756 installations and on one
  upgrade. A rollout still had one firing in 0.47% of cases at completion, in
  0.02% after 6 minutes, in one of about 8,000 after 7 to 10 minutes, and in none
  of 5,479 after 11 minutes. The slowest alert resolved after 10m16s.
- **Azure adds about 5 minutes.** It resolves an alert that long after its
  condition clears. The rule groups set no resolve time.
- **Limit.** All of these alerts are `KubePodNotReady`, which fires after 5
  minutes. Rules with longer pending times and burn-rate rules are not covered.

## Kusto ingest: 6 minutes

How long after an alert resolves Backend can see the resolution.

- **Measured.** 6,355 resolutions reached Kusto after 3m28s in the median, 5m23s
  at the 99th percentile and 5m34s at most. A firing took up to 10m06s, which
  only delays a report.
- **Limit.** The table sets no ingestion batching policy, so the delay is the
  Kusto default. A slower resolution causes one incident that closes after the
  next refresh.

## Latest settle point: 60 minutes after start

When an upgrade that has not completed stops counting as a rollout in progress.

- **Measured.** 2,926 completed upgrades took 17m02s in the median, 23m16s at the
  99th percentile and 33m42s at most. None of the 71 upgrades that were still
  running after 35 minutes completed later: 19 ran in CI and were observed for at
  most 44 minutes, 52 ran in personal environments for hours.
- **Choice.** An upgrade of up to 49 minutes keeps its full settling time. The
  update operation itself fails after 90 minutes by default; waiting that long
  would delay the report on a stuck upgrade.
- **Limit.** Control planes in development are small and empty.

## Reporting window and lookback: 24 hours each

Policy choices, not measured. The lookback does not ask what an earlier alert
meant: one that only accompanied an earlier upgrade to another version still
counts, so the same alert after a second upgrade within a day is not reported.

## Queries

Run these against the Kusto cluster of the environment and join the results
offline: an alert to its HCP by namespace, an HCP to its end of observation by
resource ID.

Upgrade history and namespaces of each HCP (`ServiceLogs`). The entry with the
earliest start is the installation.

```kusto
cosmosResourceSnapshots
| where timestamp between (datetime(<from>) .. datetime(<to>))
| where resourceType =~ "microsoft.redhatopenshift/hcpopenshiftclusters/serviceProviderClusters"
| extend status = content.properties.status
| mv-expand entry = status.controlPlaneVersionHistory
| where isnotempty(tostring(entry.version))
| project timestamp, resourceID, controlPlaneNamespace = tostring(status.controlPlaneNamespace),
          hostedClusterNamespace = tostring(status.hostedClusterNamespace), version = tostring(entry.version),
          started = todatetime(entry.startedTime), completed = todatetime(entry.completionTime), state = tostring(entry.state)
| summarize arg_max(timestamp, state, completed, controlPlaneNamespace, hostedClusterNamespace) by resourceID, version, started
```

End of observation of each HCP (`ServiceLogs`).

```kusto
cosmosResourceSnapshots
| where timestamp between (datetime(<from>) .. datetime(<to>))
| where resourceType =~ "Microsoft.RedHatOpenShift/hcpOpenShiftClusters" and cosmosContainer == "resources"
| where content has "Deleting"
| where tostring(content.properties.serviceProviderProperties.provisioningState) =~ "Deleting"
| summarize deletingAt = min(timestamp) by resourceID = tolower(resourceID)
```

Alerts of the HCP workspaces (`MonitoringEvents`). The workspaces are named
`hcps-…` in development. An alert became pending at its fired time less its
pending duration.

```kusto
alertEvents
| where firedDateTime > datetime(<from>) and monitoringService =~ "Prometheus"
| where targetResourceId has "/accounts/hcps-"
| where isnotempty(alertId) and monitorCondition in~ ("Fired", "Resolved")
| extend labels = alertContext.labels
| summarize fired = min(firedDateTime),
            resolved = maxif(resolvedDateTime, monitorCondition =~ "Resolved"),
            pendingDuration = take_anyif(tostring(alertContext["for"]), isnotempty(tostring(alertContext["for"]))),
            name = take_anyif(tostring(labels.alertname), monitorCondition =~ "Fired"),
            namespace = take_anyif(tostring(labels.namespace), monitorCondition =~ "Fired")
    by id = tolower(alertId)
```

Delay between an event and its arrival in Kusto (`MonitoringEvents`).

```kusto
alertEvents
| where firedDateTime > datetime(<from>) and monitoringService =~ "Prometheus"
| where targetResourceId has "/accounts/hcps-"
| extend delay = ingestion_time() - iff(monitorCondition =~ "Resolved", resolvedDateTime, firedDateTime)
| summarize events = count(), percentiles(delay, 50, 99), max(delay) by monitorCondition
```
