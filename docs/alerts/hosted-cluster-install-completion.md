# HostedCluster install completion

[ARO-31238](https://redhat.atlassian.net/browse/ARO-31238) supplies
`hostedClusterAPI_install_completed_time_seconds` to the HCP Azure Monitor
workspace. KAS and ingress consumers must wait for workspace validation.

| Published sample | Meaning for availability rules |
| --- | --- |
| Positive Unix seconds | At least one control-plane rollout completed. Keep the HCP eligible even during a failed upgrade or KAS outage. |
| Zero | The oldest retained control-plane entry is a supported Partial and neither history shows a Completed entry. Only this value is eligible for first-install suppression. |
| Absent | Leave existing eligibility unchanged. Examples include unknown history, an unverified version, a missing completion timestamp, scrape loss and object removal. |

The [RP create check](../../backend/pkg/controllers/cluster/operations/operation_cluster_create_checks.go)
looks for any Completed entry in `status.controlPlaneVersion.history`. Guest
`status.version.history` can lag on clusters without workers. A guest completion
vetoes a zero but a missing guest completion cannot override a control-plane
completion. The gauge measures rollout history. The RP also checks the endpoint,
certificates and other prerequisites before it reports a successful create.

[Management KSM](../../observability/prometheus/values-mgmt.yaml) takes the first
Completed entry in newest-first history. A successful update advances the
timestamp. Never use it as an immutable first-install cutoff or apply today's
value to historical samples. A Partial entry can have a completion time when
superseded, so the state selector matters.

KSM emits a private `_raw` gauge. Its `nilIsZero` option also returns zero for
missing history and Completed entries without a timestamp. The ServiceMonitor
publishes only timestamped completions and the explicit Partial case above.
For zero, it requires stable 4.20.15+, 4.21.1+ or 4.22+ within 4.x, aligned with
[the RP version thresholds](../../backend/pkg/controllers/cluster/operations/operation_cluster_create.go).
Review these together when release support changes. Earlier versions can skip
the RP completion check. All `aro_install_*` labels are removed before ingestion.
The existing namespace routing sends the same identities as the deletion gauge
to the HCP workspace.

## Consumer query

Deduplicate **before** comparing. Use the filtered result on the right side of
`unless on (name, namespace, _id, resource_id, cluster)` at each evaluation time.
Preserve the existing deletion filter. Never substitute zero for a missing series.

```promql
max by (name, namespace, _id, resource_id, cluster) (
  hostedClusterAPI_install_completed_time_seconds
) == 0
```

Example identity with synthetic values
`{name="example", namespace="ocm-arohcpdev-example", _id="example-id", resource_id="/example/cluster", cluster="example-mgmt-1"}`.

## Verification and rollout

Local checks used synthetic HostedClusters with the pinned KSM v2.21.0 image
(`sha256:077280d04bdd3b31cbdde08f17734c4dd0a23e006a6bea9787466267ad3858c3`)
and Prometheus v3.17.0. With two replica inputs, five identities had positive
timestamps, four had explicit zero and nine ambiguous histories had no sample.
Checks covered missing and empty history, Partial only, a superseded Partial,
zero workers, KAS down, in-progress and failed upgrades, multiple completions,
missing time, release boundaries, stale replica zero and object removal.
Run `make -C observability/prometheus test` for the relabel regression cases.
The [workspace E2E](../../test/e2e/metrics_amw_hcp_ksm.go) requires a positive
sample matching a deletion gauge at the same evaluation step.

Before enabling consumers, record the workspace, image digest, first verified
UTC interval and counts by management cluster. Run this query and reverse the
operands to check both directions. Investigate every gap, including missing
identity labels, partial rollout and unsupported histories.

```promql
count by (cluster) (
  max by (name, namespace, _id, resource_id, cluster) (
    hostedClusterAPI_deletion_timestamp_seconds
  )
  unless
  max by (name, namespace, _id, resource_id, cluster) (
    hostedClusterAPI_install_completed_time_seconds
  )
)
```

Compare both histories with real RP create outcomes for failed first installs,
zero-worker clusters, installed clusters with KAS down and in-progress or failed
upgrades. Stop rollout if a successful create emits zero. If history is lost or
reset, the durable alternative is a write-once RP create-success timestamp
mirrored onto the management cluster, with existing HCPs backfilled from
authoritative records. Keep unknowns eligible until verified.

Record results without customer identifiers in ARO-31238 and share the verified
start date and exceptions with [ARO-31239](https://redhat.atlassian.net/browse/ARO-31239)
and ARO-31399 through ARO-31402. No workspace rollout is established by local tests.
