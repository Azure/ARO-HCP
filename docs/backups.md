# HCP Backups

## Overview

ARO-HCP uses [Velero](https://velero.io/) to perform automated backups of Hosted Control Plane (HCP) resources. The backup system is composed of:

- A **backup schedule controller** in the backend service that creates and manages Velero Schedule resources on management clusters via kube-applier desires.
- Management-agent **backup and repository cleanup controllers** that retire orphaned backups and their Kopia storage independently of ARM deletion completion.
- An **admin API** that exposes endpoints for inspecting backup schedule status and pause/resume of backup schedules.
- **Velero** deployed on each management cluster with the Azure and HyperShift plugins.
- **Azure Blob Storage** as the backup storage backend.

Backups capture the Kubernetes resources that define a hosted control plane, along with volume snapshot data. This allows disaster recovery by recreating the control plane from backed-up manifests and restoring persistent volumes from snapshots.

## Architecture

```mermaid
flowchart LR
    subgraph SVC["Service Cluster"]
        BC["Backup Schedule\nController\n(backend)"]
        Admin["Admin API\n(admin server)"]
    end

    subgraph Cosmos["Cosmos DB"]
        SPC["ServiceProviderCluster"]
        AD["ApplyDesires"]
        RD["ReadDesires"]
    end

    subgraph KA["kube-applier"]
        KAC["kube-applier\n(management cluster)"]
    end

    subgraph MGMT["Management Cluster"]
        VS["Velero Schedule"]
        VB["Velero Backups"]
    end

    Blob["Azure Blob Storage"]

    BC -- "creates / updates" --> AD
    BC -- "creates" --> RD
    BC -- "reads backup state" --> SPC
    AD -- "read by" --> KAC
    KAC -- "applies" --> VS
    VS -- "creates on cron" --> VB
    VB -- "uploads to" --> Blob
    KAC -- "writes observed status" --> RD
    BC -- "reads status from" --> RD
    Admin -- "reads/writes backup state" --> SPC
```

### Data Flow

1. The backup schedule controller watches clusters in Cosmos DB. Once a cluster has a billing document (created after it first reaches Succeeded state) and is not marked for deletion, the controller writes Velero Schedule definitions into the kube-applier Cosmos container as ApplyDesires, and creates corresponding ReadDesires to observe their status.
2. kube-applier reads the ApplyDesires and applies the Velero Schedule resources to the appropriate management cluster in the `velero` namespace.
3. Velero executes backups according to each schedule's cadence, uploading backup data to Azure Blob Storage.
4. kube-applier reads the Velero Schedule status and writes it back into ReadDesire status in Cosmos DB.
5. The admin API reads ReadDesire statuses to serve per-schedule backup time and phase. The ServiceProviderCluster record stores only the per-cluster backup schedule state (`spc.Spec.BackupScheduleState`, `Enabled` or `Disabled`).

## What Gets Backed Up

Each backup targets the two namespaces associated with a hosted control plane: the hosted cluster namespace and the hosted control plane namespace.

Captured resources include:

- HyperShift resources: `hostedcluster`, `nodepool`, `hostedcontrolplane`
- Cluster API resources: `cluster`, `machinedeployment`, `machineset`, `machine`, `clusterdeployment`
- Azure-specific resources: `azurecluster`, `azuremachine`, `azuremachinetemplate`
- Standard workload resources: `deployments`, `statefulsets`, `pods`, `configmap`, `secrets`, `services`, `sa`, `role`, `rolebinding`, `secretproviderclass`, `route`
  - `pods` must be included for the [etcd snapshot hooks](#etcd-snapshot-hooks) to fire — Velero only runs exec hooks against pods that are part of the backup.
- Policy resources: `priorityclasses`, `pdb`
- Storage resources: `pvc`, `pv`
- Swift Networking resources: `multitenantpodnetworkconfigs`, `podnetworks`,

Volume snapshots are enabled. Snapshot data is moved to the backup storage location so it is durable outside of the originating Azure region.

### Snapshot instant access

`velero.enableInstantAccess` controls whether `azure-disk-snapclass` requests
60 minutes of Azure instant access. It defaults to `true`, but is `false` for
the dev `ci00`, `ci01` and `ci02` e2e environments. When disabled, the snapshot class
omits `instantAccessDurationMinutes`; it does not set a zero duration.

Velero's CSI data mover restores snapshots into temporary PVCs before uploading
their data. Azure charges a one-time, provisioned-capacity-based fee for each
instant-access disk restore, even when that temporary disk is short-lived.
Disabling instant access avoids opting into that restore path, but normal snapshot
copy completion must precede restore, so backups may take longer. See
[Azure instant-access snapshot billing](https://learn.microsoft.com/en-us/azure/virtual-machines/disks-instant-access-snapshots#billing-for-ultra-disk-and-premium-ssd-v2-instant-access-snapshots).

This e2e opt-out leaves backup schedules, CSI snapshots, snapshot data movement,
timeouts, and existing e2e tests unchanged. The current tests check scheduling and
backup creation, not completed data uploads or full restores, so those outcomes
must also be inspected when validating the slower path against existing timeouts.
The setting does not disable backup coverage. Other environments retain instant access.

### etcd snapshot hooks

A raw block-level snapshot of etcd PVCs does not provide a method to reset informer/kubelet caches on the dataplane, therefore backup hooks
are used to capture an etcd snapshot. Each backup carries a Velero exec hook (`etcd-snapshot`), scoped to the control-plane namespace and
selecting pods labeled `app=etcd`, with both a pre-backup and a post-backup phase that run inside the `etcd` container.

**Pre-backup hook** (`onError: Fail`, 10-minute timeout) — takes the logical snapshot and flushes it to the underlying block device:

```sh
ETCDCTL_API=3 etcdctl \
  --endpoints=https://etcd-client.<control-plane-ns>.svc:2379 \
  --cacert /etc/etcd/tls/etcd-ca/ca.crt \
  --cert /etc/etcd/tls/client/etcd-client.crt \
  --key /etc/etcd/tls/client/etcd-client.key \
  snapshot save /var/lib/backup.db \
  && sync -f /var/lib/backup.db
```

The trailing `sync -f` is required for restore correctness. `etcdctl snapshot save` writes to `<path>.part`, fsyncs that file, then atomically renames it to `<path>` — but it does **not** fsync the parent directory. Because the CSI snapshot captures block-device state, the rename (a directory metadata operation still sitting in page cache / the filesystem journal) can be missing from the snapshot, leaving only `backup.db.part` on the restored PVC. `sync -f <path>` issues `syncfs()` on the data PVC, committing the file data **and** the rename to the block device before Velero snapshots the volume. Velero runs the pre-hook to completion before snapshotting the pod's volumes, so the flush is guaranteed to land first.

**Post-backup hook** (`onError: Continue`, 2-minute timeout) — deletes the snapshot to reclaim space on the data PVC once Velero has finished snapshotting the pod's volumes:

```sh
rm -f /var/lib/backup.db /var/lib/backup.db.part
```

The post-hook uses `onError: Continue` because the snapshot has already been captured by the time it runs; a failed cleanup should not fail the backup. (This replaces the previous behavior of leaving `/var/lib/backup.db` in place to be overwritten on the next run.)

The pre-backup hook plays two independent roles:

- **Where the snapshot data comes from** — the `--endpoints` value is the `etcd-client` ClusterIP Service, not a pod or the headless discovery service. `etcd-client` leaves `publishNotReadyAddresses` unset (false), so it routes only to Ready endpoints; the etcd `readinessProbe` (`readyz` on port 9980) reflects serving health, so the Service load-balances to a healthy member. `etcdctl snapshot save` opens a single gRPC connection, so the snapshot is pulled from exactly one healthy member — the readiness semantics do the "pick a healthy member" for us. The headless `etcd-discovery` service must **not** be used here: it sets `publishNotReadyAddresses: true` and could hand back a crash-looping member.
- **Which pods Velero execs into** — the hook selects all etcd members via the `app=etcd` label. Velero runs the exec once per matched pod, so every running member writes a `backup.db` to its own PVC. This is deliberately independent of any single pod's health: the backup does not hinge on `etcd-0` being up. The snapshot *data* in every case still comes from a healthy member via the Service, so each member's `backup.db` is equally consistent.

`/var/lib/backup.db` sits on the member's data PVC (mounted at `/var/lib`) but outside etcd's live data directory (`/var/lib/data`, set via `ETCD_DATA_DIR`), so live etcd ignores the file while the CSI snapshot of that PVC still captures it. Velero runs the pod pre-hook before snapshotting that pod's volumes, so the clean snapshot is present when the volume snapshot is taken. The post-hook removes the file after the volume snapshot completes, so it does not accumulate on the data PVC between runs.

The pre-hook uses `onError: Fail`. If a member's exec fails, Velero records the error, skips that pod, and continues — the other members' snapshots and all CSI volume snapshots are still taken, and the backup is marked **PartiallyFailed** (it does *not* abort the whole backup). This makes a failing member visible rather than letting a total failure (e.g. a bad cert path on every member) silently pass as it would with `onError: Continue`.

### Restoring from the etcd snapshot

All etcd PVCs (`data-etcd-0/1/2`) are CSI-snapshotted, and each running member's snapshot contains its own `backup.db`. Because the pre-hook fires per-pod at slightly different instants, those files are individually consistent but usually captured at different revisions, so there is no single designated "primary" snapshot.

The full restore procedure — selecting a backup, picking the freshest snapshot, and rebuilding a 3-member etcd cluster from it — is documented in [etcd-restore.md](etcd-restore.md).

### Customer-managed key rotation

After customer-managed KMS key rotation completes (the HostedCluster's target key is cleared and its latest rotation history entry is `Completed`), the backend creates a one-shot Velero backup for the newly active key, using the shortest-lived schedule's TTL. If backups are effectively paused before that backup starts, the controller records the key fingerprint as handled and skips it permanently; resuming schedules does not retry that rotation, although an already-started backup is allowed to finish. Scheduled and one-shot backups record the active key fingerprint in `azure.microsoft.com/hcp-cluster-kms-key-fingerprint`: the SHA-256 hash of `<key-vault-name>/<key-name>/<key-version>`, derived from the observed `HostedCluster.status.secretEncryption.activeKey`, never from desired customer properties. Recovery requires this annotation to match the currently observed active key exactly and rejects recovery while rotation is in progress or required key information is missing. Backup producers and recovery validation share the fingerprint derivation within this repository; a skipped rotation backup is not evidence that a compatible restore point exists.

## Components

### Backup Schedule Controller

The controller runs as part of the backend service and reconciles on a periodic basis. Its responsibilities are:

- **Schedule lifecycle** — Creates and maintains Velero Schedule resources for each cluster by writing ApplyDesires to kube-applier. When schedule configuration changes (cadence, pause state), the controller updates the corresponding desires.
- **Cluster eligibility** — Only clusters that have previously reached Succeeded state (indicated by a billing document being present) and are not being deleted receive backup schedules. Clusters that have never reached Succeeded state, or that have a deletion timestamp set, are skipped.
- **Stale cleanup** — When a schedule is no longer configured, the controller replaces the existing ApplyDesire with a Delete-type desire, signaling kube-applier to remove the Velero Schedule from the management cluster. Once the Delete-type desire reports success, both the ApplyDesire and ReadDesire are removed from Cosmos.

### Cluster Deletion

Backup teardown on deletion is handled by the **backup schedule controller itself**, not the generic cluster child resources cleanup controller. In fact, the cluster child resources cleanup controller explicitly *skips* any desire whose name carries the `backupschedule-` prefix, so as not to interfere with the graceful teardown in progress.

When a cluster is marked for deletion (its `DeletionTimestamp` is set) and its management-cluster placement is known, the backup schedule controller's deletion path drives each backup desire through an Apply→Delete→Wait→Purge lifecycle:

1. Each backup schedule ApplyDesire is converted from `ServerSideApply` type to `Delete` type (clearing its `ServerSideApply` content), signaling kube-applier to remove the Velero Schedule from the management cluster.
2. Once the Delete-type desire reports success (and its observed status is cleared), the ApplyDesire is purged from Cosmos.
3. After all ApplyDesires are gone, the corresponding backup schedule ReadDesires are deleted from Cosmos.

### Orphaned Backup Cleanup

The management agent's `BackupCleanup` controller requests deletion of ARO-HCP
backups after their HostedCluster is absent. It also reconciles existing backups
at startup, so it can clean up backups left by clusters deleted before the
controller was deployed. A HostedCluster that is still terminating is preserved.

The controller recognizes backups in `velero` by their HCP ARM-resource-ID
annotation and explicit HostedCluster/control-plane namespace pair. Legacy
association uses the Cluster Service naming contract
`ocm-<environment-identifier>-<32-character-cluster-id>` and its control-plane
namespace suffix. It never reconstructs a HostedCluster name from that suffix:
any HostedCluster in the source HostedCluster namespace protects the backup.
Unrecognized or ambiguous backup shapes are left untouched.

Cleanup server-side applies Velero `DeleteBackupRequest` objects instead of
directly deleting Backup CRs. It waits for terminal backup phases and associated uploads,
restores and downloads to finish. It rechecks the backup, repository opt-outs, and
HostedCluster absence through the Kubernetes API before submitting a request;
API errors do not authorize deletion. Failed processed requests are retried while
the backup remains. Backend schedule teardown is still responsible for stopping
new scheduled backups.

To opt out, add this annotation to a Backup or its BackupRepository **before the
HostedCluster disappears**, including before making backups visible on a recovery
management cluster. It can also preserve a `BackupRepositoryCleanup` obligation:

```yaml
metadata:
  annotations:
    mgmt-agent.aro-hcp.azure.com/preserve-backup: ""
```

Presence is sufficient, regardless of value. On a BackupRepository it protects
both retirement and backups that include its volume namespace and use the same
backup storage location. A preserved Backup that remains also blocks repository
retirement. On a cleanup CR it blocks further retirement/cleanup steps, not backup
deletion by `BackupCleanup`. These opt-outs do not change Velero TTL expiration
and **cannot cancel deletion already underway**, whether a request handed to
Velero or an Azure sweep. Schedule annotations propagate to newly scheduled
Backups; an annotation on a HostedCluster alone does not protect backups.

### Repository Retirement

The management agent's `RepositoryCleanup` controller retires recognized ARO
Kopia repositories in `velero`, including existing ones observed at startup.
Both cleanup controllers separate pure plans from API execution. Repository cleanup
reads inventories from shared informer caches and indexes maintenance Jobs/Pods by
repository, source volume and Job ownership. Lifecycle targets and handoff records
are read directly; destructive steps additionally confirm HostedCluster absence
and the repository's label-selected maintenance Jobs/Pods. Workers re-read/replan
before mutations. Writes use non-forced server-side apply (SSA); Kubernetes
deletes use UID/resourceVersion preconditions. Errors or ambiguous evidence block
cleanup, rather than expanding its scope.

1. The controller adds `mgmtagent.aro-hcp.azure.com/repository-cleanup` to supported,
   non-preserved repositories by default, before deletion. It does not add the
   finalizer retroactively to an already-terminating, unprotected repository.
2. Retirement requires no HostedCluster in the base namespace (even terminating),
   no matching or unscoped Schedules or Backups, no potentially associated active
   uploads/downloads/restores or pod-volume operations, and no repository sharing
   or ambiguously aliasing the physical prefix. A paused Schedule still blocks.
   `Canceled` uploads, downloads, PodVolumeBackups and PodVolumeRestores are
   terminal; `Canceling`, missing and unknown phases continue to block retirement.
3. The controller requests repository deletion, then applies a
   `mgmtagent.aro-hcp.azure.com/v1alpha1` `BackupRepositoryCleanup` named
   `repo-<repository-UID>` in `velero`. Its whole spec is immutable: repository
   name/UID/volume namespace and resolved account URL/container/prefix. It has the
   same finalizer by default and **no owner reference**. A separate live GET must
   confirm the matching protected obligation before the repository finalizer is
   released. **The repository finalizer only holds the handoff, not storage cleanup.**
4. After the repository name is absent (any replacement UID blocks), the cleanup
   CR drives maintenance draining. Active or ambiguous maintenance Jobs/Pods
   block, including active foreign maintenance for the same volume regardless of
   the current BSL: a worker may still use its old storage target. Only recognized
   terminal Jobs and terminal orphan Pods associated with this repository are
   removed. Terminal foreign Jobs are ignored, never deleted, but their active
   Pods still block. Terminating is not terminal.
5. With dependencies rechecked and writers drained, mgmt-agent directly sweeps
   only `<BSL-prefix>/kopia/<volumeNamespace>/` in Azure. It does not rely on a
   maintenance success or elapsed time as proof of Kopia garbage collection.
   Bounded sweeps retry until a fresh listing is empty, then recheck Kubernetes
   dependencies before reporting `Complete=True`, reason `CleanupComplete`.

Only the current Azure public-cloud BSL/Kopia shape is supported, using
`https://<account>.blob.core.windows.net` and a nonempty BSL prefix. Custom or
sovereign endpoints and unsupported configurations block retirement. The sweep
uses normal Azure APIs to delete live blobs, versions and snapshots; **completion
is not permanent purge of soft-deleted history**, which remains subject to Azure
retention. It never deletes the entire container or account.

Completed cleanup CRs remain as finalizer-protected tombstones with no owner
references. Events and a **10-minute completed recheck** revalidate dependencies
and sweep again, catching late maintenance work or writes. Pending/blocked work
normally rechecks after one minute; API/sweep errors use rate-limited retries.
Live checks are not an atomic lock across Kubernetes and Azure. Explicit cleanup
CR deletion requires another successful sweep and fresh dependency checks before
finalizer release, and ends future late-writer protection; a stored Complete
condition alone never authorizes removal.

Keep completed tombstones by default. **Do not remove the `velero` namespace or
cleanup CRD until all cleanup obligations are settled**, including late-writer
risk; do not bypass finalizers to make teardown appear complete. Neither backup
cleanup nor repository retirement gates the ARM delete result.

### Admin API

The admin API exposes HTTP endpoints for operators to inspect and control backup behavior per cluster. It reads schedule state from Cosmos DB and surfaces per-schedule status from ReadDesires.

### kube-applier

kube-applier bridges the service cluster and each management cluster. It reads ApplyDesires from Cosmos DB and applies the corresponding Velero resources on the management cluster. It also reads Velero Schedule status and writes it back to ReadDesire status, making it visible to the backup controller and admin API.

### Velero

Velero runs on each management cluster and performs the actual backup and restore operations. It is configured with the Azure plugin (Blob Storage backend) and the HyperShift plugin (HyperShift-aware backup and restore logic).

## Schedule Cadences

Two cadence tiers are available, selected at backend deployment time:

- **production** — Three overlapping schedules with progressively longer retention:
  - `6-hourly` — cron `0 */6 * * *`, TTL 48 hours (2 days)
  - `daily` — cron `0 2 * * *`, TTL 720 hours (30 days)
  - `weekly` — cron `0 3 * * 0`, TTL 2160 hours (90 days)
- **testing** — A single accelerated schedule suitable for CI and development environments:
  - `10min` — cron `*/10 * * * *`, TTL 1 hour

All schedules run with volume snapshots enabled. Cadence and retention are selected via `backend.backupCadenceProfile` in [`../config/config.yaml`](../config/config.yaml), set to one of the tier names above (`production` or `testing`, lowercase).

Cadence is independent of whether the schedules actually run. Some environments deploy with `backend.backupScheduleState: Disabled` so that clusters do not pay for instant-access snapshots and datamover restores by default; there the schedules are created but paused, and an individual cluster opts back in with the [backup schedule override tag](#pause-and-resume). See [`../config/config.yaml`](../config/config.yaml) for which environments do this.

## Pause and Resume

Three levers govern whether a cluster's Velero Schedules actually run. The first two are expressed as a `BackupScheduleState` of `Enabled` or `Disabled`; the third is an experimental ARM tag that only ever force-enables.

- **Global pause** — Controlled by the backend deployment configuration value `backend.backupScheduleState` in [`../config/config.yaml`](../config/config.yaml). Its default is `Enabled`; setting it to `Disabled` pauses all schedules for all clusters. Takes effect on the next reconciliation cycle after the backend is redeployed.
- **Per-cluster pause** — Controlled via the [Admin API](#admin-api-reference) for a specific cluster, which sets `spc.Spec.BackupScheduleState` on the cluster's ServiceProviderCluster document in Cosmos DB. The controller picks up the change on its next sync and updates the Velero Schedule accordingly.
- **Per-cluster override** — The ARM resource tag `aro-hcp.experimental.cluster.backup-schedule-override`, honored only on subscriptions with the `Microsoft.RedHatOpenShift/ExperimentalReleaseFeatures` AFEC registered. The only accepted value is `Enabled`; absent or empty means no override, and any other value is rejected at admission. It lifts the **global** pause for that one cluster and nothing else — it cannot pause a cluster, and it does not defeat the per-cluster admin API pause. This is a test affordance, letting an individual test opt its own cluster into active backups where the deployment keeps schedules off; it is not an SRE tool. Admission projects the tag onto `ExperimentalFeatures.BackupScheduleOverride` on the cluster document, so retracting the tag via an ARM PATCH clears it.

The controller computes the Velero Schedule's pause flag as `clusterState == Disabled || (globalState == Disabled && override != Enabled)` — the admin API pause always wins, and the override only outranks the global pause. Existing backups and their retention are unaffected by a pause.

### Pause independence and operational impact

The pause levels have no knowledge of each other. Removing the global pause does **not** clear per-cluster pauses, and pausing or unpausing a cluster via the admin API has no effect on the global pause.

Practical consequence for incident response:

1. **SRE pauses specific clusters via the admin API** — sets `spc.Spec.BackupScheduleState = Disabled` for those clusters.
2. **Global pause is activated** (`backend.backupScheduleState: Disabled` config change + redeploy) — all clusters, including newly created ones, have their schedules paused. The previously admin-paused clusters remain paused by both levers.
3. **Incident resolves; global pause is removed** (`backend.backupScheduleState: Enabled` config change + redeploy) — all clusters that were only globally paused resume. Clusters that were also paused via the admin API remain paused because `spc.Spec.BackupScheduleState` is still `Disabled`. The controller sees `globalState == Disabled` is now false but `clusterState == Disabled` is still true, and keeps their Velero Schedules paused.
4. **To resume those clusters**, each one requires an explicit admin API call: `PATCH .../backupschedules {"state": "Enabled"}`.

An overridden cluster is the one asymmetry: it keeps backing up straight through a global pause. To stop it, either pause it via the admin API (which outranks the override) or retract the tag with an ARM PATCH.

Additionally, the `GET /backupschedules` response surfaces only `spc.Spec.BackupScheduleState` (the per-cluster value). It does not indicate whether the global pause is active, nor whether an override is in play. During a global pause, clusters that were not individually paused will show `state: Enabled` in the API response even though their Velero Schedules are paused on the management cluster; conversely an overridden cluster can show `state: Enabled` with schedules genuinely running while its untagged neighbors are paused. The per-schedule `backupExecutionState` field, mirrored back from the management cluster via ReadDesire, is ground truth for whether a given Velero Schedule is `Active` or `Paused`.

## Admin API Reference

All endpoints are scoped to a specific HCP cluster identified by its ARM resource path. The base path for all backup endpoints is:

```
/admin/v1/hcp/subscriptions/{subscriptionId}/resourcegroups/{resourceGroupName}/providers/microsoft.redhatopenshift/hcpopenshiftclusters/{resourceName}
```

> **Note:** These endpoints are not yet wired up to Geneva Actions and are currently accessible only via direct HTTP calls to the admin service.

| Method | Path (relative to base) | Description |
|--------|--------------------------|-------------|
| GET | `/backupschedules` | Returns the backup schedule state and per-schedule status for the cluster. |
| PATCH | `/backupschedules` | Sets the backup schedule state for the cluster (`Enabled` or `Disabled`). Returns updated state. |

### Example: Get backup schedules

```
GET .../backupschedules
```

```json
{
  "state": "Enabled",
  "schedules": [
    {"name": "...-6-hourly", "lastBackupTime": "2026-05-27T00:00:15Z", "phase": "Enabled", "backupExecutionState": "Active"},
    {"name": "...-daily",  "lastBackupTime": "2026-05-27T02:00:00Z", "phase": "Enabled", "backupExecutionState": "Active"},
    {"name": "...-weekly", "lastBackupTime": "2026-05-25T03:00:00Z", "phase": "Enabled", "backupExecutionState": "Active"}
  ]
}
```

### Example: Pause backups for a cluster

```
PATCH .../backupschedules
{"state": "Disabled"}
```

Response:
```json
{"state": "Disabled"}
```

## Infrastructure

### Storage

Backup data is stored in Azure Blob Storage. The storage account is provisioned via Bicep templates and uses Cool access tier for cost optimization and zone-redundant storage (ZRS) where available, falling back to locally-redundant storage (LRS).

### Velero Deployment

Velero is deployed to each management cluster via a Helm chart that wraps Velero's CLI-based installation in a Kubernetes Job. Two plugins are included:

- **[Azure plugin](https://github.com/vmware-tanzu/velero-plugin-for-microsoft-azure)** — Provides the Azure Blob Storage backend.
- **[HyperShift plugin](https://github.com/openshift/hypershift-oadp-plugin)** — Handles HyperShift-specific backup and restore logic.

### Authentication

Velero authenticates to Azure Blob Storage using workload identity. The Velero service account is annotated with the managed identity's client ID. The identity holds Storage Blob Data Contributor, Storage Account Key Operator, and Reader roles on the backup storage account.

Repository cleanup uses the **mgmt-agent identity**, with Storage Blob Data
Contributor scoped to this management cluster's backup **container**, not the
whole storage account. The shared Azure credential requires explicit
`AZURE_TOKEN_CREDENTIALS` configuration; the deployment selects
`WorkloadIdentityCredential`.
Deploy the management-cluster infrastructure role
assignment first and allow Azure RBAC propagation before rolling out the agent.
The cleanup CRD (including whole-spec immutability) and Kubernetes permissions
must also be installed before the controller starts. Preserve Velero's existing
roles; its permissions do not authorize mgmt-agent's direct sweep. For public
environments, apply the infrastructure and service changes through the normal
[deployment pipelines](https://aka.ms/arohcp-pipelines) in that order.

## Operational Procedures

HTTP examples below use the admin base path defined in [Admin API Reference](#admin-api-reference).

### Check backup status for a cluster

```
GET .../backupschedules
```

A healthy cluster shows each schedule with a recent `lastBackupTime` consistent with the configured cadence tier, `phase: Enabled`, and `backupExecutionState: Active`.

### Pause backups for a single cluster

```
PATCH .../backupschedules
{"state": "Disabled"}
```

Backups stop after the next reconciliation cycle. Existing backups and their retention are unaffected.

### Resume backups for a single cluster

```
PATCH .../backupschedules
{"state": "Enabled"}
```

### Pause all schedules for all clusters

Set `backend.backupScheduleState` to `Disabled` in the backend deployment configuration and redeploy. All clusters will have their schedules paused on the next reconciliation cycle.

### Investigate missing or failed backups

1. Check the backup schedule — is the cluster or a global pause active?
2. Check the backend logs for backup schedule controller errors.
3. Verify that ApplyDesires and ReadDesires exist in the kube-applier Cosmos container for the cluster's management cluster.
4. On the management cluster, check Velero Schedule and Backup objects in the `velero` namespace.

### Inspect Retirement Progress

Use read-only inspection on the relevant management cluster:

```sh
kubectl -n velero get backuprepositorycleanups.mgmtagent.aro-hcp.azure.com
kubectl -n velero get backuprepositorycleanups.mgmtagent.aro-hcp.azure.com <cleanup-name> -o yaml
kubectl -n velero get backuprepositories.velero.io,backups.velero.io,deletebackuprequests.velero.io
```

Inspect the cleanup's immutable target, finalizer and `status.conditions` of type
`Complete`, including `reason`, `message` and `observedGeneration`:

| Reason | Meaning |
|---|---|
| `Blocked` | Preservation, live consumers, or ambiguous storage/identity needs attention. |
| `WaitingForRepository` | The repository name still exists, including a replacement with a different UID. |
| `DrainingMaintenance` | Maintenance is active/ambiguous or terminal Jobs/Pods are being removed. |
| `DeletingBlobs` | The scoped Azure prefix sweep is pending/in progress. |
| `SweepFailed` | Sweep failed or exhausted its bounded work budget; it will retry. Inspect agent logs for the error, including authorization failures. |
| `CleanupComplete` | `Complete=True`: last sweep and dependency checks succeeded; the retained tombstone remains monitored. |

Before a cleanup CR exists, retirement blockers are logged by `RepositoryCleanup`.
Inspect matching Schedules, Backups, transfers/restores and maintenance Jobs/Pods
rather than deleting them in bulk or removing protection. An existing
`DeleteBackupRequest` stuck `InProgress` is **not fixed by repository retirement**:
`BackupCleanup` waits for Velero, and the retained Backup blocks retirement.
