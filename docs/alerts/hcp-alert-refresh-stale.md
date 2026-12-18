# BackendHCPAlertRefreshStale

Backend keeps a copy of the alerts on customer HCPs, which it reads from Kusto every minute. That read has not succeeded for 30 minutes, or for 15 minutes since Backend started. The `cluster` label names the service cluster. The alerts themselves are not affected. Backend keeps its last complete copy when a read fails, so nothing is lost, but `backend_cluster_upgrade_new_alert_info` keeps its last value. New post-upgrade findings are not reported, and an open `HCPPostUpgradeNewAlert` stays open past its 24-hour reporting window.

After a Backend restart without a successful refresh, `backend_cluster_upgrade_new_alert_info` is not exposed at all.

In an environment without a Kusto cluster, Backend reads no alert episodes and exposes neither metric, so this alert does not fire there.

Find the cause in the Backend logs of the leader pod. Each failed refresh logs `Failed to refresh HCP alert episodes` with the error from Kusto.

```promql
time() - max by (pod) (backend_hcp_alerts_last_refresh_time_seconds{namespace="aro-hcp"})
```

The pod with the smallest value was the last to refresh. A value equal to the current Unix time means that pod never completed one.

Common causes:

- The Kusto cluster is unavailable or throttling queries.
- The Backend managed identity lost `Viewer` access to the MonitoringEvents database.
- The Kusto endpoint in the Backend runtime configuration does not point to the deployed cluster.
- The query exceeds its 30-second limit.

The alert resolves on its own after the next successful refresh.
