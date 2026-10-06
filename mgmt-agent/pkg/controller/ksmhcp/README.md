# KSM HCP Controller

The KSM HCP controller enables monitoring of customer worker nodes and selected guest-cluster custom resources across Hosted Control Planes. In the HyperShift architecture, these resources are registered with the HCP's own API server and are invisible to the management cluster's KSM. This controller deploys [kube-state-metrics](https://github.com/kubernetes/kube-state-metrics) collectors into each HCP's control plane namespace, scraping metrics directly from the HCP API server and forwarding them to the HCP Azure Managed Prometheus workspace.

## How the collectors work

The controller runs inside mgmt-agent alongside the SwiftNIC controller under a single leader election. It watches `HostedControlPlane` CRs and, once the kube-apiserver is available, reconciles one or two collectors in the HCP's control plane namespace.

Both collectors are [kube-state-metrics](https://github.com/kubernetes/kube-state-metrics) instances with the same plumbing:

- The same pinned image, enabled through the `--ksm-image` flag.
- The `service-network-admin-kubeconfig` secret to reach the HCP API server.
- Relabeling that routes metrics to the HCP's workspace. Every series carries `hostedcontrolplane` set to the HCP's control-plane namespace. The remote write filter keeps series whose `namespace` or `hostedcontrolplane` matches that namespace and sends them to the HCP Azure Monitor Workspace. The `microsoft_metrics_include_label=hcp` target label admits every series, including `up`, to the workspace ingestion filter. The `region` and `environment` labels come from Prometheus external labels.
- Ownership by the HostedControlPlane CR. Kubernetes garbage collection removes them when the HCP is deleted.
- Separate processes, selectors, and failure domains. A failure in one leaves the other running.

Both collectors control their exports through `--metric-allowlist`. The namespaced collector's list is fixed in [`resources.go`](resources.go); the cluster collector derives its list from the selected sets in [`resourcesets.go`](resourcesets.go).

### Cluster collector

**Why it exists:** kube-state-metrics applies its `--namespaces` flag to *every* watch, including custom resources. The namespaced collector needs that flag to stay scoped to `openshift-ingress-operator`. Cluster-scoped CRs like Karpenter's would be requested through an invalid namespaced path and collect nothing. So they get their own flagless collector.

**How it works:**

1. **Catalog load (agent startup).** The controller reads embedded YAML files from `mgmt-agent/pkg/controller/ksmhcp/resourcesets/` (today: `karpenter.yaml`). Loading is strict — `sigs.k8s.io/yaml` `UnmarshalStrict` rejects unknown fields and duplicate keys. An invalid catalog is a hard error, never an empty selection.

2. **Validation.** Every resource must declare `scope: Cluster`. The loader rejects the namespaced collector's reserved pairs (`nodes`, `ingresscontrollers`), duplicate group/plurals, family collisions, and any relabel regex whose raw `regexp/syntax` parse tree doesn't start with an owned family followed by `;` (kills the wrapped-regex bypass).

3. **Selection per HCP.** Each entry's `select` matches the HCP spec — `karpenter.yaml` selects on `spec.autoNode.provisionerConfig.name == Karpenter`. Old HCPs match nothing.

4. **Composition.** All matching entries merge into **one** collector config (see [Resource sets](#resource-sets)): CRS definitions concatenated in entry order, the metric allowlist derived as `prefix + "_" + metric name` (sorted, comma-joined), and per-entry retention rules appended in set order.

5. **Rendering.** A non-empty selection creates four owned objects in the HCP's control-plane namespace: a `kube-state-metrics-hcp-cluster` Deployment, Service, ServiceMonitor, and a CRS ConfigMap, labeled `app.kubernetes.io/name=kube-state-metrics-hcp-cluster`. One replica, ports 8080/8081 (scrape 8080 every 30s). The CRS bytes are SHA-256 hashed into a Pod annotation, so a change to the CRS configuration rolls the Pod; retention-only changes do not.

6. **Scraping.** It runs with `--custom-resource-state-only` and **no** `--namespaces`, so it watches no native resources and cannot duplicate the node export. It watches only the configured cluster-scoped kinds (NodePool, NodeClaim, OpenShiftAzureNodeClass) and exports only the derived allowlist. The controller never creates this collector with an empty watch list or an empty metric allowlist.

7. **Retention at ingestion.** The ServiceMonitor's metricRelabelings drop `status=True` conditions — except NodeClaim `InstanceTerminating=True`, kept via a temporary marker — then strip the marker. Routing labels (`hostedcontrolplane`, `microsoft_metrics_include_label=hcp`) send the series to that HCP's Azure Monitor Workspace.

8. **Lifecycle.** The collector runs only while at least one resource set selects the HCP. An empty selection removes its objects, with an owner-UID check before delete.

**What differs from the namespaced collector:** it is created and removed by HCP selection, its allowlist is derived from the selected sets, and its ServiceMonitor applies retention rules at ingestion.

**In short:** it's data-driven — a new cluster-scoped resource needs a new YAML entry and an agent release, not a new deployment shape.

### Namespaced collector

**Why it exists:** it keeps the upstream kube-state-metrics deployment shape unchanged. It exports the worker node metrics, which the cluster collector cannot provide. Its `--namespaces` flag also bounds the custom-resource watch to `openshift-ingress-operator`, where the ingress operator runs.

**How it works:**

1. It runs on every HCP once the kube-apiserver is available. Its Deployment, Service, and ServiceMonitor are named `kube-state-metrics-hcp`; its ConfigMap is `kube-state-metrics-hcp-crs-config`.

2. It passes `--namespaces=openshift-ingress-operator` and `--resources=nodes`. KSM applies the namespace flag to native and custom-resource clients alike, so the IngressController watch stays inside the operator namespace. Nodes are cluster-scoped; the flag does not filter them.

3. Its metric allowlist is fixed: the node families and the IngressController families.

4. Its ServiceMonitor adds the owning cluster's identity (`_id`, `resource_id`) to the five IngressController families.

**What differs from the cluster collector:** it has no catalog, no per-HCP selection, and no retention rules. It always runs and always exports the same families.

## IngressController Conditions

The custom resource state configuration exports the `Available`, `LoadBalancerReady`, `DNSReady`, `DeploymentAvailable` and `Degraded` conditions of the guest cluster's IngressControllers as the StateSets `ingresscontroller_available`, `ingresscontroller_load_balancer_ready`, `ingresscontroller_dns_ready`, `ingresscontroller_deployment_available` and `ingresscontroller_degraded`. Each condition is selected by its type. A present condition produces one series per status (`True`, `False`, `Unknown`), with value 1 for the observed status. An absent condition produces no series, so it is never reported as `False`. The ingress operator derives `Degraded` from the other conditions, with a grace period for most of them.

The ServiceMonitor adds the identity of the owning cluster to these five families only, using the same labels as the `hostedClusterAPI_*` series of the management cluster kube-state-metrics:

- `_id` comes from the HostedControlPlane `spec.clusterID`, which HyperShift copies from the HostedCluster `spec.clusterID`.
- `resource_id` comes from the `azure.microsoft.com/hcp-cluster-azure-resource-id` annotation on the control plane namespace, which HyperShift propagates from the HostedCluster.

Both values come from management cluster objects. If a value is not set yet, its label is omitted, and the controller updates the ServiceMonitor when the HostedControlPlane or the namespace changes.

## Collected Karpenter State

The `karpenter` resource set is the first entry of the catalog. It selects HCPs with `spec.autoNode.provisionerConfig.name == Karpenter`. The cluster collector collects:

| Resource | Metrics | Retention |
|---|---|---|
| `karpenter.sh/v1` `NodePool` | Unhealthy or unresolved conditions and managed node count | Only `False` and `Unknown` conditions are retained |
| `karpenter.sh/v1` `NodeClaim` | Conditions that require SRE attention | `False` and `Unknown`, plus `InstanceTerminating=True` |
| `karpenter.hypershift.openshift.io/v1alpha1` `OpenShiftAzureNodeClass` | Unhealthy or unresolved conditions | Only `False` and `Unknown` conditions are retained |

The guest cluster holds two NodeClass kinds. The customer applies the
`OpenShiftAzureNodeClass`; the operator derives the provider-owned
`AKSNodeClass` from it. The set watches the customer-facing
`OpenShiftAzureNodeClass`, which also carries the readiness condition the
e2e tests gate on. This choice also covers a broken karpenter-operator:
if the operator never derives the `AKSNodeClass`, the collector still
reports `Ready=False` or `Unknown`, while the derived object would
export nothing.

The exported metrics are:

- `karpenter_nodepool_status_condition_transition_time_seconds`
- `karpenter_nodepool_status_nodes`
- `karpenter_nodeclaim_status_condition_transition_time_seconds`
- `karpenter_openshiftazurenodeclass_status_condition_transition_time_seconds`

### Condition semantics

Condition metrics carry the Unix timestamp from `lastTransitionTime`. Their
labels are the resource `name`, `condition`, `status`, and `reason`, plus the
standard KSM and scrape-target labels. Dashboards subtract the timestamp from
the current time to show how long a condition has held. NodeClaim provider
IDs, node names, UIDs, and arbitrary labels or annotations are not exported.

`False` means the condition is not satisfied. `Unknown` means the controller
cannot determine it. Both can be transient during normal provisioning or
deletion, so use the duration, not the status alone, to find stuck
resources. Provisioning problems surface as `Launched`, `Registered`, or
`Initialized` at `False` or `Unknown`.

Before ingestion, the cluster collector's ServiceMonitor drops every Karpenter
condition with `status=True`. The only exception is NodeClaim
`InstanceTerminating=True`, which marks deletion that stays in progress
for too long. Other `True`-valued NodeClaim signals, including `Ready`,
`Drifted`, `Consolidatable`, and `DisruptionReason`, stay filtered.

NodeClaims are the highest-cardinality resource. Filtering completed and
healthy conditions keeps them from dominating ingestion. The terminating
exception adds at most one series per terminating NodeClaim.

KSM reports current API state only. When a Karpenter resource is deleted,
its series becomes stale and disappears. Use Karpenter events, controller
metrics, and logs when historical evidence is required.

To retain another `True`-valued NodeClaim condition, add its type to the
mark rule regex in [`resourcesets/karpenter.yaml`](resourcesets/karpenter.yaml).
Keep the unmarked-`True` drop rule and the temporary-label cleanup in
place. Extend `TestSecondaryRetentionRules` and document why the
condition needs SRE attention.

Do not add guest-cluster Karpenter resources to
`observability/prometheus/values-mgmt.yaml`. That KSM instance connects to
the management-cluster API and cannot observe these resources.

## Resource sets

Each reviewed resource set is one YAML file under [`resourcesets/`](resourcesets/). The agent embeds the catalog at build time. A catalog change needs an agent release. A rendered ConfigMap is output, not input. There is no Helm value, ARM field, guest annotation, or writable runtime catalog.

An entry declares:

| Field | Meaning |
|---|---|
| `id` | Unique DNS label. It must match the file name. |
| `select` | Exactly one of `all: true` or `specEquals`. The `specEquals` path lists JSON field names under the HCP spec and matches one scalar string exactly. A missing field on an older object selects nothing. |
| `resources[]` | Each entry requires `scope: Cluster` and one `crs` block with an exact group, version, kind, plural, metric prefix, and generators. |
| `metricRelabelings[]` | Ordered, literal ServiceMonitor metric relabel rules. An empty list retains all declared families. |

The loader rejects invalid data loudly: duplicate keys, unknown fields, invalid selectors, missing scope, reserved namespaced-collector watches, duplicate group/plurals, empty generator lists, wildcard identifiers, family collisions with the namespaced collector's or synthetic names, and unsafe rule shapes. On invalid data the controller reconciles the namespaced collector and reports the error. It never treats invalid data as deselection.

Two `(group, plural)` pairs are reserved across all versions, kinds, and prefixes — the pairs the namespaced collector watches: `("", "nodes")` and `("operator.openshift.io", "ingresscontrollers")`. A set must not watch them.

Retention rules accept only three actions: `drop`, `replace` into a set-private `__tmp_` marker, and `labeldrop` of that exact marker. Every `drop` or `replace` regex is parsed alone with Go `regexp/syntax` before any Prometheus wrapper. Its parse tree must start with an owned family, or a group of owned families, followed by a literal `;`. Top-level alternation, case folding, unbalanced input, and any other unverified prefix are rejected. Rules must not change routing or identity labels, and replacements must be literal text.

The renderer contains no Karpenter names. It sorts the selected IDs, concatenates their custom resource state blocks, derives the metric allowlist from the generators, and appends the rules after the fixed `hostedcontrolplane` label. The Deployment carries the SHA-256 of the rendered configuration bytes in the `aro-hcp.azure.com/crs-config-hash` Pod annotation.

### Hot reload

The ConfigMap volume has no `subPath`. The kubelet projects new bytes into a running Pod, and the pinned KSM watches the file and reloads in-process. On a catalog addition, an old Pod reads the new bytes, but its old allowlist suppresses the new families until the replacement Pod starts. On a removal, the old allowlist names families that no longer generate, so no wrong sample appears. Retention-only changes do not restart the Pod, because the hash covers only the custom resource state bytes. Previously ingested samples may stay queryable. An agent upgrade can briefly mix old watches with new rules; accept eventual convergence for these health metrics. Never rely on scrape retention to remove confidential data.

### Per-set budget

Record owner, counts, and estimates per set. Sum estimates across the selected sets and HCPs before adding another entry. Stop expansion without measured headroom.

| Set | Owner | Normal objects | Peak objects | Retained tuples | Churn window | Replicas | Estimated series per HCP |
|---|---|---|---|---|---|---|---|
| `karpenter` | ARO-HCP platform | 3 NodePools, 1 NodeClass, up to 3 NodeClaims per test | About 100 HCPs x 500 NodeClaims | 5 conditions per NodeClaim | Node lifetime, minutes to hours | 1 | See the sizing scenario below |

The sizing scenario per management cluster is 250,000 retained NodeClaim
condition series: 100 HCPs x 500 affected NodeClaims x 5 retained
conditions. No rule enforces five conditions. At default sizing, one
cluster collector Pod requests 10m CPU and 64 MiB, with a 256 MiB limit.

### Manual admission gates

A YAML declaration cannot prove live scope. Before a new set merges, an
operator must verify, in an authorized personal dev guest, that each CRD
is served and `spec.scope: Cluster`. The operator must also run the
missing-kind test with the exact pinned image, in both entry orders, and
record the result. The admission record for `karpenter` is tracked in
[ARO-XXXXXX](https://example.invalid/aro-xxxxxxx-karpenter-set-admission)
(author fills the tested head, digest, GVRs, environment, samples, date,
and artifacts after push). An empty link target or a pending record does
not satisfy admission.

The cluster collector's object names are reserved in every HCP control plane
namespace. Before rollout, the operator checks those names and stops on a
foreign occupant. The controller itself does not read before it applies;
it checks ownership only before it deletes.

### Rollback

An older agent cannot clean up the cluster collector's objects. Before a binary
rollback, disable the cluster collector's selection through a reviewed agent
release, or stop the new reconciler and remove its objects with
owner-checked operational cleanup. Verify both monitor groups. Otherwise
old HCPs can retain a supplemental scrape until deletion.
