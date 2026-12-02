# BackendHCPAlertRefreshStale

Backend has not completed a refresh of HCP alert episodes from Kusto for 30 minutes, or for 15 minutes since it started. The `cluster` label names the service cluster. Backend refreshes every five minutes and keeps its last complete result when a refresh fails, so nothing is lost, but two outputs stop changing:

- `status.alerts.firing` on every ServiceProviderCluster (SPC) in the region no longer gains or loses alerts.
- `backend_cluster_upgrade_new_alert_info` keeps its last value. New post-upgrade findings are not reported, and an open `HCPPostUpgradeWorkloadAlert` stays open past its 24-hour reporting window.

After a Backend restart without a successful refresh, SPC reconciliation does not start and `backend_cluster_upgrade_new_alert_info` is not exposed at all.

Find the cause in the Backend logs of the leader pod. Each failed refresh logs `Failed to refresh HCP alert episodes` with the error from Kusto.

```promql
time() - max by (pod) (backend_hcp_alerts_last_refresh_time_seconds{namespace="aro-hcp"})
```

The pod with the smallest value was the last to refresh. A value equal to the current Unix time means that pod never completed one.

Common causes:

- The Kusto cluster is unavailable or throttling queries.
- The Backend managed identity lost `Viewer` access to the MonitoringEvents database.
- The Kusto endpoint or database name in the Backend runtime configuration does not match the deployed cluster.
- The query exceeds its four-minute limit.

The alert resolves on its own after the next successful refresh.
