Load all of CLAUDE.md for context

## Image Bumps

For all image bump related tasks, see [tooling/imgctl/AGENTS.md](tooling/imgctl/AGENTS.md).

## Component version bumps

For shared version bumps via `tooling/component-updater` (Istio mesh revision
today; AKS/Grafana later), see
[tooling/component-updater/AGENTS.md](tooling/component-updater/AGENTS.md).

## Operational Troubleshooting Context

When assisting with operational troubleshooting tasks (stuck clusters, deletion issues, resource cleanup), the following context is essential.

### Cluster Access

- **Management Cluster**: `hcpctl mc breakglass <mc-name>` — writes kubeconfig to a temp file, you must `export KUBECONFIG=<path>` from the output
- **Service Cluster**: `hcpctl sc breakglass <svc-name>` — same pattern, separate kubeconfig file
- The kubeconfig paths are temporary and expire. If you get connection errors, the user needs to re-authenticate.
- Context names follow the pattern: `int-uksouth-mgmt-1`, `int-uksouth-svc-1`, etc.

### Architecture: Deletion Flow

The backend ClusterResources controller translates Clusters Service manifests into ApplyDesires in Cosmos DB. Kube-applier reconciles those desires on the management cluster. Check the desired state before removing objects that a controller could recreate.

```
Clusters Service manifests → ClusterResources → ApplyDesire → kube-applier → HostedCluster → HyperShift
```

### Service Cluster APIs

These are REST APIs accessed via `kubectl exec`, not CRDs:

- **Clusters Service** (ns: `clusters-service`, deployment: `clusters-service`, port 8000):
  - List clusters: `GET /api/clusters_mgmt/v1/clusters`
  - Get cluster: `GET /api/clusters_mgmt/v1/clusters/<id>`
  - Delete cluster: `DELETE /api/aro_hcp/v1alpha1/clusters/<id>` (MUST use `aro_hcp` endpoint, NOT `clusters_mgmt`)
  - Container name: `clusters-service-server` (use with `kubectl exec -c clusters-service-server`)

### Management Cluster Resources

- **Namespaces**: `ocm-${CLUSTER_PREFIX}-${CLUSTER_ID}` (HostedCluster ns) and `ocm-${CLUSTER_PREFIX}-${CLUSTER_ID}-${CLUSTER_NAME}` (Control Plane ns)
- **CLUSTER_PREFIX**: `arohcpint` (int), `arohcpstg` (stage), `arohcpprod` (prod)

### Common Finalizers That Block Deletion

| Finalizer | Resource | Controller |
|---|---|---|
| `hypershift.openshift.io/finalizer` | HostedCluster, HostedControlPlane | Hypershift Operator |
| `hypershift.openshift.io/component-finalizer` | Deployments in CP namespace | Hypershift Operator |
| `cluster.cluster.x-k8s.io` | Cluster (CAPI) | Cluster API |

### Known Issues

- **Azure resources already gone**: If the Azure resource group was deleted externally, the Hypershift operator will loop endlessly trying to clean up non-existent resources. The `hypershift.openshift.io/finalizer` must be removed manually.
- **CP namespace stuck Terminating**: Check `kubectl get namespace <ns> -o json | jq '.status.conditions'` — the `NamespaceContentRemaining` condition lists exactly which resources and finalizers are blocking.

### Operational Docs

- [Cleanup Stuck Cluster Deletion](docs/ops/cleanup-stuck-cluster-deletion.md) — includes historical Maestro-specific procedures
- [HCP Cluster Creation Flow](docs/ops/hcp-cluster-creation-flow.md) — includes component debug commands
- [Postgres Breakglass](docs/ops/postgres-breakglass.md)
