# HCPPostUpgradeWorkloadAlert

Backend found a new workload alert associated with a completed control-plane upgrade. The alert identifies the customer HCP in `resource_id`, the exact target `version`, the `region`, the service `cluster`, and the Fleet `management_cluster_resource_id`. Timing establishes an association. Investigate the workload before attributing the failure to the release.

To see which source rules qualified, query the service workspace with the HCP ID and version from the alert. Multiple episodes of the same source rule share one name.

```promql
max by (source_alert_name) (
  backend_cluster_upgrade_new_alert_info{resource_id="<hcp-arm-id>", version="<target-version>"}
)
```

Read the HCP's ServiceProviderCluster (SPC). In `status.controlPlaneVersionHistory`, find the completed attempt for the reported version and record its start and completion times. If the same version was attempted twice, examine both attempts. Check `status.alerts.firing` for currently affected workloads. The Backend gauge can remain set for 24 hours after completion even if every underlying episode has resolved, and longer while [BackendHCPAlertRefreshStale](hcp-alert-refresh-stale.md) fires.

To find the underlying Azure alert instances, run the following query in the regional MonitoringEvents database. Supply the HCP workspace ARM ID, the HCP ARM ID, the SPC's hosted-cluster and control-plane namespaces, the alert region, and the attempt timestamps. An alert that carries the HCP's `resource_id` belongs to it, provided that a namespace it also carries is one of the two. An alert without a `resource_id` belongs to the HCP of its namespace. The query includes resolutions with missing labels by joining on the alert ID.

```kusto
declare query_parameters(workspace:string, targetRegion:string, hcp:string, hostedNamespace:string,
                         controlPlaneNamespace:string, started:datetime, completed:datetime);
let events = alertEvents | where targetResourceId =~ workspace;
let candidates = events
    | where region =~ targetRegion
    | extend labels = alertContext.labels
    | extend ns = tostring(labels.namespace), owner = tostring(labels.resource_id)
    | where (owner =~ hcp and (isempty(ns) or ns in (hostedNamespace, controlPlaneNamespace)))
         or (isempty(owner) and ns in (hostedNamespace, controlPlaneNamespace))
    | where monitoringService =~ "Prometheus" and isempty(tostring(labels.hostedcontrolplane))
    | where coalesce(tostring(split(tostring(alertContext.ruleGroup), "/")[-1]), tostring(split(alertRule, "/")[0])) == "kubernetes-apps"
    | extend name = coalesce(tostring(labels.alertname), tostring(split(alertRule, "/")[-1]))
    | where name in ("KubeDeploymentReplicasMismatch", "KubeContainerWaiting", "KubePodNotReady", "KubePodCrashLooping", "KubeDeploymentRolloutStuck")
    | where firedDateTime >= started and firedDateTime < completed + 1d
    | distinct id = tolower(alertId), namespace = ns, name;
events
| extend id = tolower(alertId)
| join kind=inner candidates on id
| summarize fired = min(firedDateTime), resolved = maxif(resolvedDateTime, monitorCondition =~ "Resolved"),
            hold = take_anyif(tostring(alertContext["for"]), isnotempty(tostring(alertContext["for"])))
    by id, namespace, name
| where isnull(resolved) or resolved > completed
| order by fired asc
```

For each candidate, subtract the rule's pending duration (`hold`) from its firing time. Activation must be at or after upgrade start and before the next attempt in the history started, whatever that attempt's state. A rule that was already firing for the HCP during the 24 hours before the start is excluded. To list those episodes, replace the `firedDateTime` filter with `firedDateTime < started` and the final filter with `isnull(resolved) or resolved > started - 1d`. Use the full Azure alert ID to inspect its labels and the affected workload.
