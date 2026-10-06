# KSM HCP Controller

The KSM HCP controller enables monitoring of customer worker nodes and selected guest-cluster custom resources across Hosted Control Planes. In the HyperShift architecture, these resources are registered with the HCP's own API server and are invisible to the management cluster's KSM. This controller deploys a [kube-state-metrics](https://github.com/kubernetes/kube-state-metrics) instance into each HCP's control plane namespace, scraping metrics directly from the HCP API server and forwarding them to the HCP Azure Managed Prometheus workspace.

## How It Works

The controller runs inside mgmt-agent alongside the SwiftNIC controller under a single leader election. It watches `HostedControlPlane` CRs and, once the kube-apiserver is available, creates a KSM Deployment, Service, and ServiceMonitor in the HCP's control plane namespace. KSM connects to the HCP API server using the `service-network-admin-kubeconfig` secret. The ServiceMonitor injects the `namespace` label so metrics route to the HCP Azure Monitor Workspace via the existing remote write filter. The `region` and `environment` labels are provided globally via Prometheus external labels.

Resources are owned by the HostedControlPlane CR and cleaned up automatically by Kubernetes garbage collection when the HCP is deleted.

Enabled via the `--ksm-image` flag. The collected metrics are controlled via `--metric-allowlist` in [`resources.go`](resources.go).

## Collected Karpenter State

The per-HCP KSM custom-resource configuration collects:

| Resource | Metrics | Retention |
|---|---|---|
| `karpenter.sh/v1` `NodePool` | Unhealthy or unresolved conditions and managed node count | Only `False` and `Unknown` conditions are retained |
| `karpenter.sh/v1` `NodeClaim` | Conditions that require SRE attention | `False` and `Unknown`, plus `InstanceTerminating=True` |
| `karpenter.hypershift.openshift.io/v1alpha1` `OpenShiftAzureNodeClass` | Unhealthy or unresolved conditions | Only `False` and `Unknown` conditions are retained |

The guest cluster holds two NodeClass kinds. The customer applies the
`OpenShiftAzureNodeClass`; the operator derives the provider-owned
`AKSNodeClass` from it. The KSM watches the customer-facing
`OpenShiftAzureNodeClass`, which also carries the readiness condition the
e2e tests gate on. This choice also covers a broken karpenter-operator:
if the operator never derives the `AKSNodeClass`, the wrapper still
reports `Ready=False` or `Unknown`, while the derived object would
export nothing.

The exported metrics are:

- `karpenter_nodepool_status_condition_transition_time_seconds`
- `karpenter_nodepool_status_nodes`
- `karpenter_nodeclaim_status_condition_transition_time_seconds`
- `karpenter_openshiftazurenodeclass_status_condition_transition_time_seconds`

### Namespace scope

Do not add `--namespaces=openshift-ingress-operator` to this KSM deployment.
KSM applies its global namespace selection to custom-resource-state clients
as well as native Kubernetes resources. The Karpenter resources are
cluster-scoped. A forced namespace would make KSM use namespaced API
requests, and no Karpenter metrics would be collected.

When `--namespaces` is unset, KSM uses its all-namespaces default. The
namespaced `IngressController` in `openshift-ingress-operator` stays visible.
`--resources=nodes`, the metric allowlist, and the custom-resource-state
configuration still limit the exported metrics to Nodes, IngressController,
and the selected Karpenter resources.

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

Before ingestion, the ServiceMonitor drops every Karpenter condition with
`status=True`. The only exception is NodeClaim `InstanceTerminating=True`,
which marks deletion that stays in progress for too long. Other
`True`-valued NodeClaim signals, including `Ready`, `Drifted`,
`Consolidatable`, and `DisruptionReason`, stay filtered.

NodeClaims are the highest-cardinality resource. Filtering completed and
healthy conditions keeps them from dominating ingestion. The terminating
exception adds at most one series per terminating NodeClaim. The design
ceiling is 250,000 retained NodeClaim condition series per management
cluster:

100 HCPs × 500 affected NodeClaims × 5 retained conditions = 250,000 series

To retain another `True`-valued NodeClaim condition, add its type to the
alternation in `retainedTrueNodeClaimConditionRE` in
[`resources.go`](resources.go). Keep the unmarked-`True` drop rule and the
temporary-label cleanup in place. Extend
`TestBuildServiceMonitorFiltersKarpenterConditions` and document why the
condition needs SRE attention.

KSM reports current API state only. When a Karpenter resource is deleted,
its series becomes stale and disappears. Use Karpenter events, controller
metrics, and logs when historical evidence is required.

Do not add guest-cluster Karpenter resources to
`observability/prometheus/values-mgmt.yaml`. That KSM instance connects to
the management-cluster API and cannot observe these resources.
