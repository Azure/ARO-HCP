# Writing Alerts

This guide describes how to create, test, and deploy Prometheus alerting rules for ARO-HCP services.

> [!NOTE]
>
> Have a look at the alerting strategy proposed by SRE, currently WIP: [ARO HCP Alerting Recommendation for SRE by swiencki · Pull Request #79 · openshift-online/architecture](https://github.com/openshift-online/architecture/pull/79) (internal Red Hat repo) — it contains many helpful approaches and sensible guidelines.

## How alerts work

Alerts are authored as standard Prometheus `PrometheusRule` CRDs in YAML. A code generator (`tooling/prometheus-rules/`) converts them into Azure Bicep resources (`Microsoft.AlertsManagement/prometheusRuleGroups`), which get deployed to Azure Monitor Workspaces. When an alert fires, Azure Monitor routes it through an IcM action group to create an incident. Alerts in the Kusto-only lane are evaluated in the same workspace but only delivered to Event Hub, so they are visible in Kusto without creating an incident.

```Text
PrometheusRule YAML
  --> promtool validates + runs tests
  --> generator produces Bicep
  --> Bicep deployed to Azure Monitor Workspace
  --> alert fires --> IcM action group --> incident
                  --> Event Hub --> Kusto (Kusto-only lane, no incident)
```

## File layout

Each service keeps its alerts under an `alerts/` directory. Every rule file must have a corresponding test file:

```
<service>/alerts/
  <service>-prometheusRule.yaml            # alert definitions
  <service>-prometheusRule_test.yaml        # required tests
```

Cross-service and platform alerts live in `observability/alerts/`.

## Backend queue-depth thresholds

`BackendControllerQueueDepthHigh` normally fires when a controller's workqueue
stays above 10 items for 15 minutes. The backend exposes
`backend_insecure_mock_managed_identities_enabled` as a gauge on every replica:
1 when `InsecureIgnoreUserAzureManagedIdentitiesThatNeedManagedIdentitiesDataplaneAvailableAndUseMock`
is enabled, otherwise 0. This uses the inverse of `BackendOptions.HasRealFPA`,
which is wired directly from that flag.

When any backend replica in the same cluster reports 1, the alert waits 90 minutes
for these controllers, which receive `CheckAccessV2ClientBuilder`. Alert selectors
match the lowercase workqueue `name` labels:

- `clustervalidationcontrolplaneidentitiespermissionsclustervalidation`
- `clustervalidationdataplaneidentitiespermissionsvalidation`
- `clustervalidationcontainerregistrypullcredentialspermissionvalidation`

This exception accounts for limited CheckAccessV2 throughput in insecure mock mode:
[`CheckAccessV2InsecureARMPermissionsManagerRateLimiterQPS`](../backend/pkg/azure/client/rate_limited_check_access_v2_client.go)
is set to **4.5 requests per second**, shared by callers for each tenant within a
backend replica. Queue draining can therefore take substantially longer. The
queue depth threshold remains 10, and the 90-minute window still requires a
continuously high queue.

All other controllers retain 15 minutes. These three controllers also retain
15 minutes with real FPA identities or when the mode metric is absent, including
during deployment of this metric to older backends. The two alert rules are
mutually exclusive for each queue/cluster and share the same alert name and labels.
When adding a controller that takes `CheckAccessV2ClientBuilder`, update both name
selectors in the [rule file](../backend/alerts/backend-prometheusRule.yaml) and its
[tests](../backend/alerts/backend-prometheusRule_test.yaml).

### Troubleshooting a high backend queue

1. Use the alert's `cluster` and `name` labels to select the affected queue.

   Check `backend_insecure_mock_managed_identities_enabled{namespace="aro-hcp"}`
     for that cluster to determine whether the 15-minute or 90-minute window applies.
     An absent metric uses the 15-minute window.
2. Inspect `workqueue_depth`, `workqueue_adds_total`, and `workqueue_retries_total`

   for the same queue and cluster. Compare queue growth with incoming work and
     retries; a growing queue with repeated failures needs investigation even in
     mock mode. The longer window only accommodates the expected 4.5 QPS limit.
3. Inspect the corresponding backend controller logs and cluster validation

   conditions for failed permission checks, authentication errors, or throttling.
     Resolve the reported errors or reduce incoming work, then confirm queue depth
     falls to 10 or below. Do not increase the CheckAccessV2 limiter to clear the
     alert: its configured rate protects the ARM Permissions Manager request quota.

## Writing an alert rule

### New metrics: use a separate PR

If your alert relies on a metric that *does not yet exist in production*, land
the metric in its own PR first, separately from the alert rule.

**Why:** INT and Stage environments often lack sufficient data volume to validate alert thresholds. The
[Alert Verification Guide](./alert-verification.md) and [alert-tester](https://github.com/mmazur/alert-tester) let you tune an alert against real PROD data - but only if the metric is already emitting there.

**Workflow:**

1. **Metric PR** - Introduce the new metric and merge it. Wait for it to deploy to PROD and

   accumulate data (typically a day or more, depending on the signal).
2. **Alert PR** - Once the metric is present in PROD, author your alert rule,

   verify it with [alert-tester](https://github.com/mmazur/alert-tester), and open a
     separate PR.

Keeping the metric and the alert in separate PRs ensures an untested alert is
never deployed to production alongside the metric it depends on.

The `observability-prometheus` presubmit runs `make -C observability test-alerts`.
Its `verify-alert-metrics` prerequisite compares the committed alertdiagnostics
corpus at the PR base and HEAD, separately for the service and
HCP Azure Monitor workspaces. It asks you to split a PR when an alert starts
selecting a recording rule introduced in that PR. It also reports a path through
an existing recording rule whose inputs changed, even if the alert file stayed
the same. Each finding gives the workspace, selection chain and source files.

Adding a recording rule by itself passes. If the base alert already selected
the name, changing its threshold while adding a producer also passes. The check
reads exact metric selectors from the deployed Bicep entries whose workspaces
are known. Authored YAML copies, unclassified deployments, upstream bundles,
raw Go metrics and uncertain selectors are left to review. Verify production rollout separately before opening the alert PR.

Regenerate the shared corpus with
`cd test && UPDATE=1 go test ./util/alertdiagnostics -run '^TestRepositoryCorpus$' -count=1`.
The corpus test checks it against the authored YAML and Bicep. Locally the gate
uses the merge base with `origin/main`; set `BASE_REF` to select another base.
A base predating dependency fields in the corpus is reported as a skip.

### 1. Create the rule file

Create `<service>/alerts/<service>-prometheusRule.yaml` following the `PrometheusRule` CRD format:

```yaml
apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  labels:
    app.kubernetes.io/name: kube-prometheus
    app.kubernetes.io/part-of: kube-prometheus
    prometheus: k8s
    role: alert-rules
  name: <service>-monitoring-rules
  namespace: monitoring
spec:
  groups:
  - name: <service>
    rules:
    - alert: MyAlertName
      expr: |
        sum by (cluster) (rate(errors_total{namespace="aro-hcp"}[5m])) > 0.05
      for: 10m
      labels:
        severity: "3"
      annotations:
        summary: 'Short title for the alert'
        description: 'Detailed description. Can reference labels: {{ $labels.cluster }} and value: {{ $value }}.'
        runbook_url: 'https://eng.ms/docs/.../troubleshooting/<service>-tsg.html'
```

#### Required fields

| Field | Description |
|---|---|
| `alert` | Alert name in PascalCase (e.g. `BackendControllerPanic`) |
| `expr` | PromQL expression that evaluates to true when the alert should fire |
| `labels.severity` | One of `2`, `2.5`, `3`, `4` (canonical, the IcM Sev number); `critical`, `warning`, `info` accepted but deprecated |
| `annotations.summary` | Short title -- becomes the IcM incident title |
| `annotations.description` | Detailed explanation, can use `{{ $labels.X }}` and `{{ $value }}` |
| `annotations.runbook_url` | Link to the troubleshooting guide for the alert |
| `for` | (Optional) How long the condition must hold before firing (e.g. `5m`, `10m`). Defaults to the group's evaluation interval. |

#### Severity mapping

Severity follows the Azure Common Engineering Naming (CEN) standard so alerts route cleanly into Microsoft IcM. It is set independently of burn rate: burn rate decides *when* an alert fires, severity decides *who* is paged at what urgency.

Use the explicit `2` / `2.5` / `3` / `4` values (the severity label is the IcM Sev number). The legacy `critical` / `warning` / `info` values are still accepted (deprecated). `1` is intentionally rejected by the generator: Azure CEN reserves Sev 1 for declared major incidents, so alerts must not self-classify as Sev 1. Any other value fails generation. The label is a string, so both `severity: "3"` and `severity: 3` are accepted (the generator parses the value as a string).

| Label | IcM Severity | Urgency |
|---|---|---|
| `2` (or `critical`) | SEV 2 | Needs immediate attention. |
| `2.5` (or `25`) | SEV 2.5 | Needs attention at start of next shift. |
| `3` (or `warning`) | SEV 3 | Needs prompt investigation. |
| `4` (or `info`) | SEV 4 | Can wait; no immediate action required. |

#### The `summary` annotation and IcM titles

The `summary` annotation becomes the IcM incident title (prefixed with the cluster name). Keep it short and static -- avoid embedding `{{ $labels.X }}` template variables in `summary`.

The IcM title is rendered as: `<cluster>: <summary>`.

Use `description` for dynamic detail with template variables. The `description` is also duplicated into an `info` annotation by the generator (Azure Monitor strips `description` from the alert context, so `info` preserves it for IcM).

#### CorrelationID behavior

The generator automatically sets a `correlationId` annotation on every alert unless the source rule already defines one:

```
<AlertName>/{{ $labels.cluster }}
```

IcM uses the correlation ID to group alerts into incidents. Alerts with the same correlation ID on the same cluster are merged into a single incident. Different alert names or different clusters produce separate incidents.

This means that all firings of the same alert on the same cluster are grouped together. For example, if `BackendControllerQueueDepthHigh` fires for two different workqueues on the same cluster, they become one incident. The specific workqueue name is still visible in the alert's `description`.

This default is intentional: fine-grained correlation IDs (per-pod, per-queue, etc.) were found to cause excessive incident fragmentation. If you need to distinguish between instances in the incident, include the relevant labels in the `description` annotation where they are visible to the responder.

##### Overriding the correlationId

If the default per-infra-cluster grouping is too coarse, you can set a custom `correlationId` annotation directly in the source `PrometheusRule` YAML. The generator will preserve it instead of applying the default.

For example, to create a separate IcM incident per hosted cluster:

```yaml
annotations:
  summary: "High KubeAPIServer error budget burn for HostedCluster {{ $labels.name }}"
  description: "..."
  correlationId: "hostedcluster-KubeAPIServer-ErrorBudgetBurn/{{ $labels.cluster }}/{{ $labels._id }}"
```

Use this sparingly — only when distinct instances genuinely need independent incident tracking (e.g. different hosted clusters on one management cluster).

### 2. Write tests

Every rule file must have a corresponding `_test.yaml` file in the same directory. The generator will refuse to process rule files without tests.

Tests use the [promtool unit testing format](https://prometheus.io/docs/prometheus/latest/configuration/unit_testing_rules/):

```yaml
rule_files:
- <service>-prometheusRule.yaml
evaluation_interval: 1m
tests:
# Test: alert fires when condition is met
- interval: 1m
  input_series:
  - series: 'errors_total{namespace="aro-hcp"}'
    values: "0+100x20"  # starts at 0, increments by 100 each minute, 20 steps
  alert_rule_test:
  - eval_time: 15m
    alertname: MyAlertName
    exp_alerts:
    - exp_labels:
        severity: warning
      exp_annotations:
        summary: 'Short title for the alert'
        description: 'Detailed description. Can reference labels:  and value: ...'
        runbook_url: 'https://eng.ms/docs/.../troubleshooting/<service>-tsg.html'

# Test: alert does NOT fire below threshold
- interval: 1m
  input_series:
  - series: 'errors_total{namespace="aro-hcp"}'
    values: "0+1x20"  # low error rate
  alert_rule_test:
  - eval_time: 15m
    alertname: MyAlertName
    exp_alerts: []
```

### 3. Register the rule file

Add your rule file to the appropriate configuration in `observability/`:

| Config file | Purpose | When to use |
|---|---|---|
| `observability/alerts-sl-services.yaml` | Service and platform alerts (SL queue) | Most alerts go here |
| `observability/alerts-sl-hcps.yaml` | HCP namespace alerts (SL queue) | SL alerts using HCP metrics |
| `observability/alerts-sre-services.yaml` | Deprecated SRE queue | Do not add alerts; this queue is being removed |
| `observability/alerts-sre-hcps.yaml` | Deprecated SRE queue | Do not add alerts; this queue is being removed |
| `observability/alerts-rp-services.yaml` | Resource provider alerts (RP queue) | RP-specific alerts |
| `observability/alerts-rp-hcps.yaml` | HCP namespace alerts (RP queue) | RP-specific alerts using HCP metrics |
| `observability/alerts-msft-services.yaml` | MSFT-filtered alerts (MSFT queue) | Subset of alerts for MSFT environments (uses `includedAlertsByGroup`) |
| `observability/alerts-dev-services.yaml` | Service alerts (DEV queue) | Alerts routed to the shared DEV queue |
| `observability/alerts-dev-hcps.yaml` | HCP namespace alerts (DEV queue) | HCP alerts routed to the shared DEV queue |
| `observability/alerts-kusto-services.yaml` | Service alerts (Kusto only, no IcM) | Alerts that should be visible in Kusto but not create incidents |
| `observability/alerts-kusto-hcps.yaml` | HCP namespace alerts (Kusto only, no IcM) | HCP alerts that should be visible in Kusto but not create incidents |

Alerts in the IcM queues above can create IcM tickets when the target environment has an IcM action group configured and `monitoring.icm.<lane>.enabled` is true. Whether an incident pages on-call SREs depends on the queue's escalation policy and the alert's severity. The Kusto-only configurations are evaluated in the same Azure Monitor Workspace but only forward to Event Hub when configured, so they never create IcM incidents.

Edit the relevant YAML file and add your rule file path to `rulesFolders`:

```yaml
prometheusRules:
  rulesFolders:
  - ../backend/alerts/backend-prometheusRule.yaml
  - ../myservice/alerts/myservice-prometheusRule.yaml  # <-- add here
```

If your alert should also appear in the MSFT environment, add it to `observability/alerts-msft-services.yaml` under `includedAlertsByGroup`.

### 4. Verify Alerts

If the metrics are already present in PROD, you can verify your alerts:

* [Alert Verification Guide](./alert-verification.md)

If not, make sure that the metrics are available in PROD first. See [New metrics: use a separate PR](#new-metrics-use-a-separate-pr).

### 5. Generate Bicep & Run Tests

The rules need to be converted from the `.yaml` representation and merged into `.bicep` files (located in [/dev-infrastructure/modules/metrics/rules](/dev-infrastructure/modules/metrics/rules)). Use the following command before committing — it will also run Prometheus rule tests via promtool:

```bash
make -C observability/ alerts
```

## Underlay clusters

### Authoritative list of underlay clusters

Every underlay cluster declares itself in an inventory of which clusters **should** be running.
The `underlay-clusters-metric` Bicep module
(`dev-infrastructure/modules/metrics/underlay-clusters-metric.bicep`) writes a single static
recording rule into the services Azure Monitor Workspace:

```
underlay_clusters{cluster="<cluster-name>", source="bicep"} = 1
```

The module is instantiated from each cluster's own template -- `svc-cluster.bicep` for the
service cluster and `mgmt-cluster.bicep` for each management cluster -- using that deployment's
`aksClusterName`. Because management clusters are deployed once per EV2 stamp, each stamp emits
its own series, and tearing a stamp down removes only that stamp's entry. The cluster name is the
same value that sets the cluster's Prometheus `cluster` external label
(`observability/prometheus/values-{svc,mgmt}.yaml`), so the inventory lines up exactly with the
`cluster` label on real metrics. The `source="bicep"` label marks the series as deploy-time-declared inventory, distinct from anything a cluster reports about itself; the series
is evaluated independently of whether the cluster is actually reachable.

### Alerting on absent clusters

Alerts that watch a per-cluster signal (e.g. `up`) can only fire for clusters that are
**still reporting**. A cluster that has gone completely absent -- its Prometheus stopped
remote-writing, or the cluster was never provisioned -- produces no series at all, so there is
nothing for the alert to evaluate and nothing fires. PromQL `absent()` does not solve this on its
own: the synthetic series it returns carries only the labels written literally in the selector,
so it has no `cluster` label to key an incident on. This is why the tier configs
rewrite `absent(up{job="..."} == 1)` into `count by (cluster) (up{job="..."} == 1) == 0` via
`regexOutputReplacements` (see `observability/alerts-sre-hcps.yaml` and
`observability/alerts-msft-services.yaml`) -- but that still only covers clusters whose `up` is
present and `0`, not ones that have vanished entirely.

The authoritative inventory closes that gap: an alert compares "should exist" against "is
reporting" and fires -- with a real `cluster` label -- for any cluster present in the inventory
but missing from the live signal:

```yaml
- alert: UnderlayClusterMetricsAbsent
  expr: |
    underlay_clusters unless on (cluster)
      group by (cluster) (up{job="prometheus/prometheus", namespace="prometheus"})
  for: 10m
  labels:
    severity: warning
  annotations:
    summary: 'No metrics received from underlay cluster'
    description: 'Cluster {{ $labels.cluster }} is declared in the underlay inventory but is reporting no Prometheus self-metrics.'
    runbook_url: 'https://eng.ms/docs/.../troubleshooting/prometheus.html'
```

Because the result keeps the `cluster` label, the generator's default
`correlationId: <AlertName>/{{ $labels.cluster }}` and the `<cluster>: <summary>` IcM title
resolve correctly -- one incident per genuinely-absent cluster.

### Known limitation: new cluster bring-up

A cluster declares itself in the inventory as part of its own deployment, before that cluster is
fully up and its Prometheus is hooked up and remote-writing. There is therefore a window during
the stand-up of a new (e.g. freshly stamped) management cluster where the inventory says the
cluster should exist but no metrics are flowing yet, so an absence alert can fire transiently
until all components are up. If this turns out to be a real problem in practice it will likely
need a more comprehensive approach than adjusting this one metric -- other alerts may fire during
bring-up too -- and we will only know once a few more management clusters have been stamped.

## Best Practices

### Design / Review

Here's a few questions that can help complete your design or guide a review:

- Is everything covered?
  - All error cases?
    - Is manual intervention required in case of an error?
      - What kind?
    - Can they be resolved by an automated mechanism, making an alert superfluous?
  - Do we have indicators for proper functioning?
    - Consider whether there are invariants you can check (e.g., at least one node up and at most 5).
    - Alerts that occur during e2e tests can fail the observability check in CI. This is something you might be able to use for feature validation as well, in case it's difficult to test otherwise.
- Can the rule query every input in the same workspace (`hcps` or `services`)? Check the [Prometheus remote-write relabeling](../observability/prometheus/deploy/templates/prometheus.yaml) and / or query each input in the target PROD data source before registering the rule.
- Are the alerts producing no false positives when there is no HCP in a management cluster? Do we need gating for deleting clusters?
- Can the alert be simplified any further? Can a human understand it?
- Is the documentation concise, helpful — and actually required?

### Prefer raw metrics to recording rules

As a rule of thumb, recording rules are not a good fit for alerts. You can still use them if there is a compelling reason, but be aware of the following trade-offs:

- Recording rules are not cost-free "function calls" or "aliases" — they create additional time series that cache values.
- That cache can lag behind live metrics, which can lead to stale values or missed/delayed firings when the recording rule and alert rule evaluate on different cycles.
- Recording rules add scheduled evaluations and writes. They can still reduce total query cost when several alerts reuse the same expensive expression.
- With high cardinality, every output label combination becomes a stored time series, increasing storage usage.
- Alerts rarely benefit from precomputation the way dashboards do: a slightly slower alert query (e.g., triggering a few seconds later) is usually acceptable, whereas dashboards rely on cached queries for interactive responsiveness.

> [!NOTE]
>
> The [alert-tester skill](./alert-verification.md#ai-generated-reports) can inline recording rules before testing. Review the expanded queries and remember that they do not capture recording-rule evaluation delays or gaps.

### Cluster Deletion Gating

There are cases where metrics enter an error state as soon as a HostedCluster is deleted or its deletion process has started.

> Example: When a Velero backup runs for a cluster that is already being decommissioned, it can eventually fail to connect to KAS (because it is already gone). This can cause an error state reflected in the metrics that can trigger alerts. See [#7785](https://github.com/Azure/ARO-HCP/pull/7785).

You can approach this by gating on `hostedClusterAPI_deletion_timestamp_seconds` (emitted in the HCP workspace), which has three states:

1. `== 0` -> cluster exists and has not been marked for deletion
2. `> 0` -> cluster exists, but has been marked for deletion
3. No series → the HostedCluster has been deleted (or its telemetry is missing)

#### Exclude HostedClusters marked for deletion

```promql
(
  time() - min by (cluster, region) (
    max by (cluster, schedule, region) (velero_hcp_backup_last_successful_timestamp{schedule=~".+-6-hourly"}
    unless on (cluster, namespace) max by (
      cluster, namespace, region) (hostedClusterAPI_deletion_timestamp_seconds > 0)
    )
  )
) > 13 * 3600
```

- Excludes backup series for HostedClusters marked for deletion. Other HostedClusters can still trigger the alert.
- Possible disadvantage: once the cluster has been deleted and the timestamp metric disappears, the alert can still fire if the underlying condition persists.

#### Exclude HostedClusters marked for deletion - and those not present

```promql
(
  time() - min by (cluster, region) (
    max by (cluster, schedule, region) (velero_hcp_backup_last_successful_timestamp{schedule=~".+-6-hourly"}
    and on (cluster, namespace) max by (
      cluster, namespace, region) (hostedClusterAPI_deletion_timestamp_seconds == 0)
    )
  )
) > 13 * 3600
```

- Excludes backup series for HostedClusters marked for deletion or already deleted / not present 
- Possible disadvantage: Missing telemetry can also suppress the alert.
  - Add a watchdog for the gate metric. For example, `userJourneyBackupDeletionGaugeAbsent` in [observability/alerts/backup-slo-hcp-prometheusRule.yaml](../observability/alerts/backup-slo-hcp-prometheusRule.yaml) detects when a management cluster reports Velero schedules and HostedCluster availability but no deletion timestamp series. 

## Merge gate

Production alerts feed back into development through the **merge gate**, a CI check
that blocks a PR when it touches a component with unresolved production alerts. If
your merge is blocked, see
[Unblocking a merge blocked by the merge gate](alerts/merge-gate.md) for how to
declare a
fix with an `Ameliorates-Alert:` commit trailer.
