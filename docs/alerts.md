# Writing Alerts

This guide describes how to create, test, and deploy Prometheus alerting rules for ARO-HCP services.

## How alerts work

Alerts are authored as standard Prometheus `PrometheusRule` CRDs in YAML. A code generator (`tooling/prometheus-rules/`) converts them into Azure Bicep resources (`Microsoft.AlertsManagement/prometheusRuleGroups`), which get deployed to Azure Monitor Workspaces. When an alert fires, Azure Monitor routes it through an IcM action group to create an incident.

```Text
PrometheusRule YAML
  --> promtool validates + runs tests
  --> generator produces Bicep
  --> Bicep deployed to Azure Monitor Workspace
  --> alert fires --> IcM action group --> incident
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

**Why:** INT and Stage environments often lack sufficient data volume to validate alert thresholds. The
[Alert Verification Guide](./alert-verification.md) and [alert-tester](https://github.com/mmazur/alert-tester) let you tune an alert against real PROD data - but only if the metric is already emitting there.

**Workflow:**

1. **Metric PR** - Introduce the new metric and merge it. Wait for it to deploy to PROD and
   accumulate data (typically a day or more, depending on the signal).
2. **Alert PR** - Once the metric is present in PROD, author your alert rule,
   verify it with [alert-tester](https://github.com/mmazur/alert-tester), and open a
   separate PR.

Keeping the metric and the alert in separate PRs ensures an untested alert is
never deployed to production alongside the metric it depends on.

#### The alert metric gate

CI enforces this policy. `make -C observability alerts` first runs
`make -C observability verify-alert-metrics`, so the `observability-prometheus`
presubmit fails when an alerting rule that is **new, or whose `expr` changed**,
uses a metric that does not exist on the base branch. Changes to labels,
annotations, `for` or severity, and formatting-only `expr` changes, are not
checked. Deleted alerts are ignored.

A metric exists on the base branch when a rule there records it (`record:`), a
hand-written Bicep recording rule declares it (such as `underlay_clusters`), or
any rule there references it in its `expr`. Histogram, summary and counter
series of the same family count as the same metric: if `foo_count` exists,
`foo_bucket` does too. Only the rule files listed in the
`observability/alerts-*.yaml` and `observability/recording-rules-*.yaml` configs
count, and each `expr` is read before any generator rewrite.

Each failing metric is reported with one of these codes:

| Code | Meaning | What to do |
|---|---|---|
| `recorded-in-same-pr` | The metric is a recording rule that this PR adds. | Land the recording rule in its own PR first. |
| `introduced-in-same-pr` | The metric name first appears in this PR, for example in new instrumentation or exporter config. | Land the metric in its own PR first and wait for it to reach PROD. |
| `unknown-metric` | No rule on the base branch records or references the metric, and this PR does not obviously add it. | Confirm that the metric is emitted in PROD, then add an exemption (see below). |

Only files that can emit a metric count for `introduced-in-same-pr`. Rule files
and the files next to them, rule tests, Grafana dashboards and docs use metrics
without emitting them, so a name that first appears there is `unknown-metric`.

The base commit is Prow's `PULL_BASE_SHA` in presubmit and batch jobs.
Rehearsals, periodics and postsubmits skip the check. Locally the base is the
merge base of `HEAD` with `upstream/main` or `origin/main`, whichever is newer,
so a stale `main` in your fork does not widen the comparison. If neither exists,
the check prints a warning and is skipped. Set `BASE_REF` to compare against
another revision, for example
`make -C observability verify-alert-metrics BASE_REF=upstream/main`. The check
reads the base revision with `git show` and never writes to the repository.

##### Exemptions

If a metric already exists in PROD but no rule has used it so far (typically an
upstream exporter metric), add it to
[`observability/alert-metric-exemptions.yaml`](../observability/alert-metric-exemptions.yaml)
in the same PR as the alert. The file is reviewed like any other change:

```yaml
exemptions:
- metric: kube_pod_container_status_restarts_total  # exact name, or use `regex:`
  reason: Upstream kube-state-metrics metric, already emitted in PROD
  jira: ARO-12345  # optional
```

Each entry needs either `metric` (an exact name) or `regex` (an RE2 expression
matched against the whole metric name), and a `reason`. Unknown keys, a missing
`reason` and duplicate entries fail the check. An exemption also overrides the
other codes, so only add one when you are sure the metric is in PROD. Once
a rule on `main` references an exempted metric, the exemption is no longer
needed and the check prints a "stale exemption" warning. Remove the entry when
you see it.

##### Limitations

- Go metrics whose names are assembled from `Namespace`, `Subsystem` and `Name`
  never appear as a full name in the code. An alert on such a metric reports
  `unknown-metric` unless a rule already uses it, even when it exists in PROD.
  Add an exemption in that case.
- The check works on metric names only. A new label value on an existing metric
  (for example a new `job` on `up`) is not detected.
- Selectors without a static metric name (`{__name__=~"..."}`) are not checked;
  the check prints a warning for them.
- Only alerting rules are gated. Changing a recording rule's `expr` is not checked.
- Tide tests batches of PRs together, so a batch containing both a metric PR and
  an alert PR that uses it can fail. Merge the metric PR first.
- The check cannot tell whether a metric that is merged on `main` has reached
  PROD yet. Verify that before you open the alert PR.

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
| `annotations.runbook_url` | Link to the troubleshooting guide for this alert |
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

This means that all firings of the same alert on the same cluster are grouped together. For example, if `BackendControllerQueueDepthHigh` fires for two different workqueues on the same cluster, they become one incident. The specific workqueue name is still visible in the alert `description`.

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

Use this sparingly — only when distinct instances genuinely need independent incident tracking (e.g. different hosted clusters on the same management cluster).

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
| `observability/alerts-sre-hcps.yaml` | HCP namespace alerts (SRE queue) | Alerts specific to hosted control planes |
| `observability/alerts-rp-services.yaml` | Resource provider alerts (RP queue) | RP-specific alerts |
| `observability/alerts-rp-hcps.yaml` | HCP namespace alerts (RP queue) | RP-specific alerts using HCP metrics |
| `observability/alerts-msft-services.yaml` | MSFT-filtered alerts (MSFT queue) | Subset of alerts for MSFT environments (uses `includedAlertsByGroup`) |
| `observability/alerts-dev-services.yaml` | Service alerts (DEV queue) | Alerts routed to the shared DEV queue |
| `observability/alerts-dev-hcps.yaml` | HCP namespace alerts (DEV queue) | HCP alerts routed to the shared DEV queue |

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

### 5. Generate Bicep & Run Tests

The rules need to be converted from the `.yaml` representation and merged into `.bicep` files (located in [/dev-infrastructure/modules/metrics/rules](/dev-infrastructure/modules/metrics/rules)). Use the following command before committing — it will also run the [alert metric gate](#the-alert-metric-gate) and Prometheus rule tests via promtool:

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
its own series, and tearing a stamp down removes only that stamp's entry. The cluster name is
the same value that sets the cluster's Prometheus `cluster` external label
(`observability/prometheus/values-{svc,mgmt}.yaml`), so the inventory lines up exactly with the
`cluster` label on real metrics. The `source="bicep"` label marks the series as
deploy-time-declared inventory, distinct from anything a cluster reports about itself; the series
is evaluated independently of whether the cluster is actually reachable.

### Alerting on absent clusters

Alerts that watch a per-cluster signal (e.g. `up`) can only fire for clusters that are
**still reporting**. A cluster that has gone completely absent -- its Prometheus stopped
remote-writing, or the cluster was never provisioned -- produces no series at all, so there is
nothing for the alert to evaluate and nothing fires. PromQL `absent()` does not solve this on
its own: the synthetic series it returns carries only the labels written literally in the
selector, so it has no `cluster` label to key an incident on. This is why the tier configs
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

## Merge gate

Production alerts feed back into development through the **merge gate**, a CI check
that blocks a PR when it touches a component with unresolved production alerts. If
your merge is blocked, see
[Unblocking a merge blocked by the merge gate](alerts/merge-gate.md) for how to
declare a
fix with an `Ameliorates-Alert:` commit trailer.
