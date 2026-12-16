# Cleanup Procedure for HCP Clusters Stuck on Deletion

## Overview

This document provides a systematic procedure for manually cleaning up ARO HCP clusters that become stuck during deletion. Stuck deletions occur when Kubernetes controllers fail to complete cleanup operations and remove resource finalizers, causing the deletion chain to halt indefinitely.

For the current deletion path, check the backend ClusterResources controller, persisted desires and kube-applier reconciliation. Clusters Service can also wait on the HostedCluster mirrored by its ReadDesire. The [ClusterResources controller description](../generated/service-provider-control-flow.md#clusterresources) and [Clusters Service deletion diagnostics](../../tooling/hcpctl/pkg/snapshot/queries/clustersService/phases/README.md) describe these dependencies.

## Prerequisites

- Access to the Management Cluster where the HCP cluster is hosted (via `hcpctl mc breakglass <mc-name>`)
- Access to the Service Cluster (via `hcpctl sc breakglass <svc-name>`)
- `kubectl` access configured with appropriate permissions
- `jq` installed locally (and `curl` if you use the provided API examples)
- Cluster ID or cluster name of the stuck cluster

## Understanding the Resource Hierarchy

### Service Cluster Layer

Clusters Service exposes the cluster record and its state through the REST API in the `clusters-service` namespace.

### Management Cluster Layer

```
Management Cluster (MGMT)
│
├── Namespace: ocm-${CLUSTER_PREFIX}-${CLUSTER_ID} (HostedCluster namespace)
│   ├── HostedCluster (Primary HCP resource)
│   │   └── Finalizer: hypershift.openshift.io/finalizer
│   ├── NodePool(s) (one per worker pool)
│   │   └── Finalizer: hypershift.openshift.io/finalizer
│   ├── Secrets (credentials, certificates, pull secrets)
│   ├── ConfigMaps (configuration data)
│   └── Other Hypershift-managed resources
│
└── Namespace: ocm-${CLUSTER_PREFIX}-${CLUSTER_ID}-${CLUSTER_NAME} (Control Plane namespace)
    ├── Deployments (capi-provider, cluster-api, control-plane-operator)
    │   └── Finalizer: hypershift.openshift.io/component-finalizer
    ├── Cluster (cluster.x-k8s.io)
    │   └── Finalizer: cluster.cluster.x-k8s.io
    ├── HostedControlPlane
    │   └── Finalizer: hypershift.openshift.io/finalizer
    ├── MachineDeployment / MachineSet / Machine (cluster.x-k8s.io)
    │   └── Finalizers: cluster.x-k8s.io/machinedeployment,
    │                   cluster.x-k8s.io/machineset,
    │                   machine.cluster.x-k8s.io
    ├── AzureMachine (infrastructure.cluster.x-k8s.io)
    │   └── Finalizer: azuremachine.infrastructure.cluster.x-k8s.io
    ├── StatefulSets (etcd, control plane components)
    ├── Services, Pods, Secrets, ConfigMaps
    └── PersistentVolumeClaims (etcd storage)
```

> **Note**: `HostedControlPlane` lives in the **Control Plane namespace** (the `ocm-${CLUSTER_PREFIX}-${CLUSTER_ID}-${CLUSTER_NAME}` namespace), not in the `HostedCluster` namespace.

## Systematic Troubleshooting Procedure

### Phase 1: Identify Stuck Resources (Management Cluster)

Connect to the management cluster:

```bash
hcpctl mc breakglass <mc-name>
export KUBECONFIG=<path-from-output>
```

#### Step 1: Find the Cluster Namespaces

```bash
# Find the HostedCluster prefix
kubectl get namespaces | grep ocm-
export CLUSTER_PREFIX="arohcpint"  # arohcpprod, arohcpstg,...

# Find namespaces for a specific cluster ID
export CLUSTER_ID="your-cluster-id"
kubectl get namespaces | grep ${CLUSTER_ID}
```

#### Step 2: Check Resource State

```bash
# Check HostedClusters with deletionTimestamp (stuck deleting)
kubectl get hostedcluster -A -o json | \
  jq -r '.items[] | select(.metadata.deletionTimestamp != null) |
  "\(.metadata.namespace)\t\(.metadata.name)\t\(.metadata.deletionTimestamp)"'

# Check for namespaces stuck in Terminating
kubectl get namespaces -o json | \
  jq -r '.items[] | select(.status.phase == "Terminating") |
  "\(.metadata.name)\t\(.metadata.deletionTimestamp)"'

# Check all HostedClusters and their status
kubectl get hostedcluster -A
```

#### Step 3: Identify Orphaned Resources

Look for mismatches indicating partial deletion:

```bash
# Namespaces without a HostedCluster (orphaned)
# Compare namespace list with HostedCluster list
kubectl get namespaces | grep ocm-${CLUSTER_PREFIX}
kubectl get hostedcluster -A
```

#### Step 4: Investigate Why Resources Are Stuck

```bash
# Check HostedCluster conditions (look for errors)
kubectl get hostedcluster <name> -n <namespace> \
  -o jsonpath='{.status.conditions}' | jq .

# Check what's blocking a Terminating namespace
kubectl get namespace <namespace> -o json | jq '.status'

# Show deletion timestamps explicitly (the default kubectl table omits them)
kubectl get <kind> -n <namespace> -o json | \
  jq -r '.items[] | "\(.metadata.name)\tdel=\(.metadata.deletionTimestamp)"'

# Check whether CAPI/CAPZ can still reconcile machine deletion
kubectl get deployment capi-provider cluster-api -n <cp-namespace>

# Check Hypershift operator logs
kubectl logs -n hypershift deployment/operator --tail=50 | grep <cluster-name-or-id>

# Check resources with finalizers in a namespace (core/built-in kinds only)
kubectl get all -n <namespace> -o json | \
  jq '[.items[] | select(.metadata.finalizers != null) |
  {kind, name: .metadata.name, finalizers: .metadata.finalizers}]'

# NOTE: `kubectl get all` does NOT return many namespaced CRDs (including common blockers
# like HostedControlPlane and CAPI Cluster). Also check key Hypershift/CAPI CRDs:
kubectl get hostedclusters.hypershift.openshift.io,hostedcontrolplanes.hypershift.openshift.io,clusters.cluster.x-k8s.io \
  -n <namespace> -o json | \
  jq '[.items[] | select(.metadata.finalizers != null) |
  {kind, name: .metadata.name, finalizers: .metadata.finalizers}]'
```

### Phase 2: Check the Service Cluster

Check the cluster record and persisted desires before patching or deleting management-cluster resources. Kube-applier can recreate an object while its ApplyDesire still requests it.

Connect to the service cluster:

```bash
hcpctl sc breakglass <svc-name>
export KUBECONFIG=<path-from-output>
```

#### Step 5: Check Clusters Service

```bash
# List all clusters known to CS
kubectl exec -n clusters-service deployment/clusters-service -- \
  curl -s 'http://localhost:8000/api/clusters_mgmt/v1/clusters' | \
  jq '[.items[] | {id, name, state}]'

# Get details for a specific cluster
kubectl exec -n clusters-service deployment/clusters-service -- \
  curl -s "http://localhost:8000/api/clusters_mgmt/v1/clusters/${CLUSTER_ID}" | \
  jq '{id, name, state, azure: {subscription_id: .azure.subscription_id, resource_group_name: .azure.resource_group_name, resource_name: .azure.resource_name}}'
```

#### Step 6: Check Desired and Observed State

Review `logs/kubeApplier/logs.md` in the snapshot for deletion attempts and finalizer errors. If the HostedCluster is gone but CS is still waiting, check the mirrored HostedCluster in its ReadDesire. See the [Clusters Service deletion diagnostics](../../tooling/hcpctl/pkg/snapshot/queries/clustersService/phases/README.md).

### Phase 3: Resolution

#### Strategy 1: Delete via Clusters Service API (Preferred)

If the cluster still exists in CS, trigger deletion through the proper API:

```bash
# Delete cluster via the ARO-HCP API endpoint
kubectl exec -n clusters-service deployment/clusters-service -- \
  curl -s -X DELETE \
  "http://localhost:8000/api/aro_hcp/v1alpha1/clusters/${CLUSTER_ID}"
```

> **Note**: The endpoint is `/api/aro_hcp/v1alpha1/clusters/<id>`, NOT `/api/clusters_mgmt/v1/clusters/<id>`. The latter will reject the request with "ARO-HCP related clusters operation can only be performed using ARO-HCP endpoint".

Monitor the cluster state:

```bash
kubectl exec -n clusters-service deployment/clusters-service -- \
  curl -s "http://localhost:8000/api/clusters_mgmt/v1/clusters/${CLUSTER_ID}" | \
  jq '{id, name, state}'
# Expected: state should change to "uninstalling"
```

#### Strategy 2: Manual Finalizer Removal on Management Cluster (Last Resort)

Reconnect to the management cluster. Before clearing a finalizer, confirm the object is being deleted, its controller cannot complete cleanup, and its ApplyDesire no longer requests it. Remove finalizers **bottom-up**.

> **Azure resource safety**: Before clearing an `AzureMachine` finalizer, verify that its Azure VM, NIC, disks, and other managed-resource-group dependencies are gone. Clearing the finalizer only removes Kubernetes bookkeeping; it does not delete Azure resources and can leave a costly resource leak. If access is blocked by a deny assignment, coordinate the Azure deletion with the subscription owner first.

```bash
# 1. Check what's blocking the CP namespace (if Terminating):
kubectl get namespace <cp-namespace> -o json | jq '.status.conditions[] | select(.type == "NamespaceContentRemaining")'

# 2. Remove finalizers from CP namespace resources (bottom-up, leaf resources first).
# AzureMachines (infrastructure.cluster.x-k8s.io)
# Uses a merge patch so the command is idempotent even if .metadata.finalizers is absent
# on some items (JSONPatch `replace` would fail on those).
for name in $(kubectl get azuremachines.infrastructure.cluster.x-k8s.io -n <cp-namespace> -o jsonpath='{.items[*].metadata.name}'); do
  kubectl patch azuremachines.infrastructure.cluster.x-k8s.io $name -n <cp-namespace> \
    --type=merge -p='{"metadata":{"finalizers":null}}'
done

# Machines / MachineSets / MachineDeployments (cluster.x-k8s.io)
for kind in machines.cluster.x-k8s.io machinesets.cluster.x-k8s.io machinedeployments.cluster.x-k8s.io; do
  for name in $(kubectl get $kind -n <cp-namespace> -o jsonpath='{.items[*].metadata.name}'); do
    kubectl patch $kind $name -n <cp-namespace> \
      --type=merge -p='{"metadata":{"finalizers":null}}'
  done
done

# Deployments with hypershift.openshift.io/component-finalizer
# Only the Deployments actually holding that finalizer -- a CP namespace has dozens of
# Deployments and stripping finalizers from all of them is far broader than intended.
for name in $(kubectl get deployment -n <cp-namespace> -o json | \
  jq -r '.items[] | select((.metadata.finalizers // []) |
    index("hypershift.openshift.io/component-finalizer")) | .metadata.name'); do
  kubectl patch deployment $name -n <cp-namespace> \
    --type=merge -p='{"metadata":{"finalizers":null}}'
done

# Cluster CRD with cluster.cluster.x-k8s.io finalizer
kubectl patch clusters.cluster.x-k8s.io <name> -n <cp-namespace> \
  --type=merge -p='{"metadata":{"finalizers":null}}'

# HostedControlPlane with hypershift.openshift.io/finalizer
kubectl patch hostedcontrolplanes.hypershift.openshift.io <name> -n <cp-namespace> \
  --type=merge -p='{"metadata":{"finalizers":null}}'

# 3. Remove NodePool finalizers in the HostedCluster namespace
# Uses a merge patch (idempotent when .metadata.finalizers is absent).
for name in $(kubectl get nodepool -n ocm-${CLUSTER_PREFIX}-${CLUSTER_ID} -o jsonpath='{.items[*].metadata.name}'); do
  kubectl patch nodepool $name -n ocm-${CLUSTER_PREFIX}-${CLUSTER_ID} \
    --type=merge -p='{"metadata":{"finalizers":null}}'
done

# 4. Remove HostedCluster finalizer (only after CP namespace resources and NodePools are cleared)
kubectl patch hostedcluster <name> -n ocm-${CLUSTER_PREFIX}-${CLUSTER_ID} \
  --type=merge -p='{"metadata":{"finalizers":null}}'

# 5. Delete orphaned namespaces (only after all resources are cleared)
kubectl delete namespace <namespace>
```

### Phase 4: Verify Cleanup

```bash
# On the Management Cluster
kubectl get namespaces | grep ${CLUSTER_ID}
kubectl get hostedcluster -A | grep ${CLUSTER_ID}

# On the Service Cluster - verify CS no longer has the cluster
kubectl exec -n clusters-service deployment/clusters-service -- \
  curl -s 'http://localhost:8000/api/clusters_mgmt/v1/clusters' | \
  jq '[.items[] | {id, name, state}]'
```

If CS still reports `uninstalling` after management-cluster cleanup, recheck the mirrored HostedCluster and the CS destructor logs in Step 6.

## Common Stuck Scenarios

### Scenario 1: HostedCluster Stuck Deleting - Azure Resources Already Gone

**Symptoms**: Hypershift operator logs show "hostedcluster is still deleting" in a tight loop every ~5 seconds. HostedCluster conditions show `ResourceGroupNotFound` or similar Azure errors.

**Cause**: The Azure resource group was deleted externally, so the Hypershift operator can't clean up cloud resources and won't remove its finalizer.

**Fix**: Remove the `hypershift.openshift.io/finalizer` from the HostedCluster. This is safe because the Azure resources are already gone.

### Scenario 2: CP Namespace Stuck Terminating

**Symptoms**: `kubectl get namespace <cp-namespace>` shows `Terminating` but never completes.

**Cause**: Resources with finalizers remain in the namespace. Common blockers:
- `clusters.cluster.x-k8s.io` with `cluster.cluster.x-k8s.io` finalizer
- `hostedcontrolplanes.hypershift.openshift.io` with `hypershift.openshift.io/finalizer`
- `deployments` with `hypershift.openshift.io/component-finalizer`
- Deleting PVCs with `snapshot.storage.kubernetes.io/pvc-as-source-protection`

**Fix**: Check `kubectl get namespace <ns> -o json | jq '.status.conditions'` to identify blocking resources. If deleting PVCs are held by the snapshot source-protection finalizer, check for VolumeSnapshots still referencing each PVC and for errors from the management-agent's [SnapshotPVCFinalizerCleanupController](../generated/service-provider-control-flow.md#snapshotpvcfinalizercleanupcontroller). It removes only that finalizer after the PVC has been deleting for at least one minute and no cached or live VolumeSnapshot references it; a remaining snapshot must not be bypassed. The controller runs in all namespaces, not just the control-plane namespace. Allow it to reconcile before considering manual finalizer removal (Strategy 2) for other blockers.

### Scenario 3: CAPI Machine Deletion Cannot Finish

**Symptoms**: The CP namespace remains `Terminating`; Machine conditions remain at `WaitingForInfrastructureDeletion`; and `kubectl get deployment capi-provider cluster-api -n <cp-namespace>` shows one or both controllers at `0/N` replicas. Namespace conditions may reference infrastructure or machine kinds, or may only show the parent `Cluster`, `HostedControlPlane`, and Deployments that are waiting on them.

**Cause**: CAPI machine resources hold their own finalizers, but CAPI/CAPZ is no longer running to process them. The stale `WaitingForInfrastructureDeletion` condition cannot self-resolve. Common blockers in the CP namespace:

- `azuremachines.infrastructure.cluster.x-k8s.io` (`azuremachine.infrastructure.cluster.x-k8s.io`)
- `machines.cluster.x-k8s.io` (`machine.cluster.x-k8s.io`)
- `machinesets.cluster.x-k8s.io` (`cluster.x-k8s.io/machineset`)
- `machinedeployments.cluster.x-k8s.io` (`cluster.x-k8s.io/machinedeployment`)

**Fix**: First verify that the corresponding Azure resources are gone, then patch all four machine-resource kinds before clearing Deployment, CAPI `Cluster`, or `HostedControlPlane` finalizers (see Strategy 2, step 2). Clearing parent finalizers first can hide the actual blockers and leave cluster-scoped or cloud resources orphaned.

## Quick Reference: Key API Endpoints

| Component | Endpoint | Notes |
|---|---|---|
| CS - List clusters | `http://localhost:8000/api/clusters_mgmt/v1/clusters` | Via exec into CS pod |
| CS - Delete cluster | `http://localhost:8000/api/aro_hcp/v1alpha1/clusters/<id>` | Must use `aro_hcp` endpoint |

## Quick Reference: Common Finalizers

| Finalizer | Resource | Controller |
|---|---|---|
| `hypershift.openshift.io/finalizer` | HostedCluster, HostedControlPlane | Hypershift Operator |
| `hypershift.openshift.io/component-finalizer` | Deployments in CP namespace | Hypershift Operator |
| `cluster.cluster.x-k8s.io` | Cluster (CAPI) | Cluster API |
| `machine.cluster.x-k8s.io` | Machine (CAPI) | Cluster API |
| `cluster.x-k8s.io/machineset` | MachineSet (CAPI) | Cluster API |
| `cluster.x-k8s.io/machinedeployment` | MachineDeployment (CAPI) | Cluster API |
| `azuremachine.infrastructure.cluster.x-k8s.io` | AzureMachine | CAPZ (Cluster API Provider Azure) |
| `snapshot.storage.kubernetes.io/pvc-as-source-protection` | PersistentVolumeClaim | External snapshot controller; management-agent removes a stale finalizer on deleting PVCs only after its grace period and snapshot checks |

## Quick Reference: Key Controller Logs

```bash
# Hypershift operator (manages HostedCluster deletion)
kubectl logs -n hypershift deployment/operator --tail=100 | grep <cluster-name>
```
