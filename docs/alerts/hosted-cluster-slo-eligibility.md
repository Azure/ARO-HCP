# HostedCluster SLO eligibility

`hostedClusterAPI:slo_eligible` is evaluated every minute in the HCP Azure
Monitor workspace. It retains the HostedCluster identity labels `cluster`,
`namespace`, `name`, `_id` and `resource_id`, where `cluster` identifies the
management cluster and `namespace` is the HostedCluster object's namespace.
The Azure rule generator also preserves the workspace's `region` label when
the inputs include it.

| Recorded value | Meaning |
| --- | --- |
| `1` | HyperShift has marked the HostedCluster available at least once, a control plane rollout has completed, and deletion has yet to start. |
| `0` | All three inputs are present and at least one lifecycle condition is unmet. A positive deletion timestamp takes precedence over a replica still reporting zero. |
| Absent | At least one input series is missing for that identity. |

[Management KSM](../../observability/prometheus/values-mgmt.yaml) publishes
`hostedClusterAPI_has_been_available` as `1` when the
`hypershift.openshift.io/HasBeenAvailable` annotation is the string `true` and
as `0` when it is absent or has a different value. The
[recording rule](../../observability/recording-rules/hosted-cluster-slo-eligible-recordingRule.yaml)
takes the maximum of each input across replicas for each HostedCluster before
applying the lifecycle checks. Its install completion input,
`hostedClusterAPI_install_completed_time_seconds`, depends on
[ARO-31238 and PR #8589](https://github.com/Azure/ARO-HCP/pull/8589). Deploy and
verify both gauges in the HCP workspace before using the eligibility rule.

The annotation and completed rollout history keep the HCP eligible through
later outages and upgrades. The rollout history can advance after a successful
upgrade. Both signals can appear before ARM finishes the create operation.
A missing annotation on an older or restored object yields a zero gauge.
Scrape gaps or unavailable rollout history can leave the rule without a sample.

Deletion takes effect when the rule observes a positive Kubernetes deletion
timestamp. A fast teardown can finish between scrapes. In that case the last
`1` can remain visible until the series goes stale, then disappear without an
intermediate `0`. Consumers should require a matching workload sample at each
evaluation and allow for scrape and recording delays.

## Join with control plane metrics

Filter on `== 1` to select eligible observations. For control plane metrics
labeled with their workload namespace, compute the control plane namespace from
the HostedCluster namespace and name. HyperShift joins them with a hyphen and
replaces dots in the HostedCluster name with hyphens. The following query
assumes HostedCluster names without dots. It keeps router Deployment samples
for eligible HCPs, matching within the same management cluster.

```promql
kube_deployment_spec_replicas{job="kube-state-metrics", deployment="router"}
and on (cluster, namespace)
label_join(hostedClusterAPI:slo_eligible == 1, "namespace", "-", "namespace", "name")
```

Apply this filter while the control plane namespace is still available, before
aggregating across HCPs. For a historical SLI, apply it at each observation's
evaluation time so changes in eligibility take effect at the correct time.
