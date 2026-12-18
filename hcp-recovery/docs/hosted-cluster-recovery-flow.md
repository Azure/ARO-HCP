# Hosted cluster recovery: implemented controller flow

This guide describes the implementation in the current source tree, including the
in-place etcd restore pipeline. It is an engineering walkthrough, not evidence of a
successful live recovery or a replacement for the [manual restore SOP](../../docs/etcd-restore.md).

Recovery rebuilds **three etcd members from a selected Velero backup**, then hands
control back to HyperShift. It does not recreate the HostedCluster, its namespaces,
worker nodes, or Azure infrastructure. The existing HostedCluster and etcd StatefulSet
must be present. The operator selects the backup; the controllers do not choose a
backup based on incident time or determine whether its contents are application-correct.

## 1. Two controllers, two progress models

| Component | Responsibility | Persistent progress |
|---|---|---|
| Admin API, service cluster | Accept a backup ID, reject concurrent recovery/deletion, assign a positive integer recovery ID. | Append to Cosmos `ServiceProviderCluster.spec.recoveryRequests`. |
| Backend `Recovery` controller | Pause backup schedules, submit the operation through kube-applier, mirror its outcome, and restore schedule policy on success. | `ServiceProviderCluster.status.recoveries` and `spec.backupScheduleState`. |
| Backend `BackupSchedule` controller and kube-applier | Apply desired Schedule/HCPRecovery resources and report observed resources through ReadDesires. | Cosmos ApplyDesires/ReadDesires; Kubernetes resources on the management cluster. |
| Management-cluster `HCPRecovery` controller | Quiesce the control plane, restore volumes, rebuild etcd, verify, and resume HyperShift. | `HCPRecovery.status.phase`, conditions, snapshot details, and timestamps. |
| Velero and short-lived recovery Pods | Perform volume restoration and the filesystem/etcd operations. | Velero Restore status and Pod status/termination messages. |

`ServiceProviderCluster` is a **Cosmos document**, not a Kubernetes CR.
ApplyDesires describe resources kube-applier should apply; ReadDesires carry observed
Kubernetes content back to the backend. The backend does not run the offline restore
steps itself.

### Request and cross-cluster handoff

Controller labels use the value of the Go controller-name constant and show the
owning directory. For example, `RecoveryControllerName` is
[`Recovery` in `backend/`](../../backend/pkg/controllers/cluster/recovery/recovery_controller.go)
but [`HCPRecovery` in `hcp-recovery/`](../pkg/controller/recovery_controller.go).

```mermaid
sequenceDiagram
    autonumber
    actor Operator
    participant Admin as Admin API
    participant SPC as Cosmos ServiceProviderCluster
    participant Recovery as Recovery controller<br/>(backend/)
    participant BackupSchedule as BackupSchedule controller<br/>(backend/)
    participant KA as kube-applier/<br/>ApplyDesireController<br/>ReadDesireKubernetesController
    participant RD as Cosmos recovery ReadDesire
    participant MC as Management-cluster API
    participant HCPRecovery as HCPRecovery controller<br/>(hcp-recovery/)

    Operator->>Admin: POST cluster restore, body backupID
    Note over Admin,SPC: Reject deletion or an existing queued/nonterminal recovery
    Admin->>SPC: Append recoveryRequests entry with integer recovery ID
    Admin-->>Operator: HTTP 200, id and Pending
    Recovery->>SPC: Record Pending and startedAt
    Recovery->>SPC: Set backupScheduleState Disabled
    BackupSchedule->>KA: Reconcile schedule ApplyDesires/ReadDesires
    KA->>MC: Set Velero Schedules paused
    MC-->>KA: Observe Schedule spec.paused=true
    KA-->>Recovery: Successful schedule ReadDesires
    Note over Recovery,KA: Wait for every configured schedule to be observed paused
    Recovery->>KA: Ensure HCPRecovery ReadDesire, then ApplyDesire
    Recovery->>SPC: Record RecoveryCRCreated
    KA->>MC: Server-side apply HCPRecovery named hostedClusterNamespace-recoveryID
    MC-->>HCPRecovery: HCPRecovery informer event
    HCPRecovery->>MC: Execute phase pipeline and persist status
    MC-->>KA: Observe HCPRecovery status
    KA->>RD: Mirror observed HCPRecovery content
    RD-->>Recovery: HCPRecovery content
    alt HCPRecovery nonterminal
        Recovery->>SPC: Record InProgress and keep observing
    else HCPRecovery Completed
        Recovery->>SPC: Record InProgress and set backupScheduleState Enabled
        BackupSchedule->>KA: Reconcile schedules under deployment policy and cluster override
        KA->>MC: Apply effective pause state
        KA-->>Recovery: All Schedule ReadDesires match policy
        Recovery->>SPC: Record Completed and completedAt
    else HCPRecovery Failed or confirmed gone while InProgress
        Recovery->>SPC: Record Failed and completedAt, keep schedules disabled
    end
    Note over Recovery,KA: Once InProgress or terminal, purge the Successful ApplyDesire on a subsequent pass
    Operator->>Admin: GET cluster restore with ID
    Admin->>SPC: Read request and backend progress
    Admin->>RD: Read observed HCPRecovery, if available
    Admin-->>Operator: Recovery state, timestamps, and observed CR status
```

The same handoff as a rendered diagram:
[Full PNG](images/recovery-request-flow.png) · [Graphviz source](images/recovery-request-flow.dot)
(regenerate with `bash hcp-recovery/docs/images/render.sh`).

The routes are `POST` and `GET` on the admin HCP resource's `/restore` suffix;
GET reports one recovery with `?ID=<id>` or lists all recoveries newest first without it;
POST accepts `{"backupID":"<velero-backup-name>"}`.
HTTP 200 means **queued**, not restored. Likewise, `RecoveryCRCreated` means the
desires were ensured, not that Kubernetes creation has already been observed.
`recoveryState` is the backend's coarse state. GET also returns the last observed CR
`status` once available; its absence means there is no observation to report, not that recovery failed.

`recoveryState` can lag `status.phase`. When the CR reports `Completed`, the backend
sets `spec.backupScheduleState=Enabled` and records `InProgress`. It records `Completed`
only when every configured Velero Schedule has a successful ReadDesire showing the
expected name, namespace, and `spec.paused` value. **Completed does not necessarily
mean backups are running.** Under the [schedule policy](../../backend/pkg/controllers/cluster/backups/config.go),
a deployment-wide `Disabled` setting keeps schedules paused unless the cluster has
`BackupScheduleOverride=Enabled`. Before submission, the per-cluster `Disabled`
setting always forces a pause, even with that override.

The backend creates the CR in `hcp-recovery`, named
`<hosted-cluster-namespace>-<recovery-id>`, distinct from the API's integer `id`.
The Velero Restore uses the same name, `<hosted-cluster-namespace>-<recovery-id>`,
in the `velero` namespace.
It uses the management cluster and namespaces recorded on the ServiceProviderCluster.
It takes the HostedCluster name from the cluster's DNS base-domain prefix. Its
prerequisites also exclude a deleting cluster and require this placement information.

### The ApplyDesire is one-shot; the ReadDesire is not

Submission is a **delivery**, not a continuously reconciled desired state. Once the
backend has durably acknowledged the CR — that is, once the recovery has reached
`InProgress` or a terminal state — it purges the recovery ApplyDesire, provided
kube-applier reported it `Successful`. Only the ReadDesire survives, and the rest of
the recovery is driven by the HCPRecovery itself on the management cluster. The purge
is what stops a replayed desire from resubmitting a finished recovery; the
acknowledgement is kept even if the observation later disappears, so a retried purge
cannot resurrect it.

That also changes what a vanished CR means. While a recovery is `InProgress`, a
recovery ReadDesire that kube-applier reports `Successful` with **no** kubeContent means
the HCPRecovery is gone from the management cluster. The backend cannot resubmit — the
delivery is already acknowledged and the etcd volumes may be half-rewritten — so it records
`Failed` and disables backup schedules. A missing ReadDesire is not proof of deletion:
the backend ensures the observer again without resubmitting the CR.

Cluster deletion cancels a recovery rather than waiting for it. The backend requests
deletion through the existing ApplyDesire or, if already purged, builds a `Delete`
desire from the ReadDesire's persisted target. After kube-applier reports
`SuccessfullyDeleted`, the backend removes the ReadDesire before purging the delete
desire. The control plane may still be paused and scaled down.

Sources: [admin handlers](../../admin/server/handlers/hcp/restore.go),
[route registration](../../admin/server/server/admin.go),
[`Recovery`](../../backend/pkg/controllers/cluster/recovery/recovery_controller.go),
[`BackupSchedule`](../../backend/pkg/controllers/cluster/backups/schedule_controller.go),
[`ApplyDesireController`](../../kube-applier/pkg/controllers/apply_desire/controller.go),
and [`ReadDesireKubernetesController`](../../kube-applier/pkg/controllers/read_desire_kubernetes/controller.go).

## 2. Management-cluster phase pipeline

The phase names below are the literal `status.phase` values. Each box summarizes
many reconciliations, not one long-running controller call. The CR spec is immutable;
the controller and CRD enforce forward-only transitions.

```mermaid
flowchart TD
    New["HCPRecovery created: phase unset"] --> Preparing
    Preparing["Preparing<br/>Validate inputs; wait for NoConflictingRecovery<br/>Request pause; check both HyperShift reconcilers<br/>Scale KAS and etcd to zero; delete PVCs; verify quiescence"]
    Preparing -->|"Live safety checks pass"| Restoring
    Restoring["Restoring<br/>Create Velero Restore; wait for Completed<br/>Stop restored etcd Pods; distribute one canonical snapshot<br/>Rebuild every member; remove recovery Pods"]
    Restoring -->|"Members rebuilt; volumes released"| Resuming
    Resuming["Resuming<br/>Start three etcd members; verify readiness and health<br/>Clear HostedCluster pause<br/>Wait for EtcdAvailable=True and Available=True"]
    Resuming --> Completed["Completed<br/>HealthChecked=True; completedAt set"]

    Preparing -.->|"Invalid inputs or permanent error"| Failed
    Restoring -.->|"Permanent error"| Failed
    Resuming -.->|"Permanent error"| Failed
    Failed["Failed<br/>completedAt set; reap this recovery's worker Pods<br/>WorkerPodsCleanedUp=True; no further reconciliation"]
```

The pipeline with its gates and selected failure paths, including the etcd rebuild
covered in [section 3](#3-how-one-snapshot-becomes-one-etcd-cluster):
[Full PNG](images/etcd-recovery-deep-dive.png) · [Graphviz source](images/etcd-recovery-deep-dive.dot)

### Phase gates and the reasons for them

| Phase | Ordered work and exit gate |
|---|---|
| `Preparing` | Validate the backup and target, then confirm no other recovery is still working on this control plane and nothing it left behind still holds the etcd volumes (`NoConflictingRecovery`, see [below](#a-recovery-will-not-start-on-a-control-plane-another-one-has-not-finished-with)). Then request the HostedCluster pause. Check both HyperShift reconcilers before scaling `deployment/kube-apiserver` and then `statefulset/etcd` to zero. Wait for zero reported replicas, delete PVCs labeled `app=etcd`, and verify quiescence against the live API. See the [preparation gates](#preparation-gates) below. |
| `Restoring` | Persist `<recovery-name>` as `status.restoreName` before creating the Restore in `velero`. Request `restorePVs=true`, `existingResourcePolicy=update`, resource kinds `pvc`, `pv`, `statefulsets`, and a 15-minute item-operation timeout. Wait for Velero `Completed`; `Failed`, `FailedValidation`, or `PartiallyFailed` fail the recovery. Velero brings the StatefulSet back at its backed-up size, allowing WaitForFirstConsumer volume binding/restoration. Scale etcd to zero **again** and confirm `app=etcd` Pods are absent from cache and live API. Create `etcd-holder-0/1/2`, each mounting its own `data-etcd-N` claim, and wait for Ready. A holder or restore Pod already occupying one of those fixed names that this recovery did not create — or that runs a command this controller would not run — is deleted and recreated rather than adopted, surfacing `EtcdHolderStalePod` or `EtcdRestoreStalePod`. Run the snapshot transfer Pod; require success and persist `status.etcdSnapshot` and `EtcdSnapshotDistributed=True`. Delete holders and confirm absence, then create `etcd-restore-0/1/2` to rebuild every member. Require all three Pods to succeed, record `EtcdSnapshotRestored=True`, and delete them. Advance only after the restore Pods are absent. KAS remains down and the HostedCluster paused throughout. |
| `Resuming` | Set etcd replicas directly to **three**, not 1, then 2, then 3. Require three Ready etcd Pods (`EtcdScaledUp=True`), then run the health-check Pod. Record `EtcdHealthy=True` only on success and request health-check Pod cleanup. Only then clear the HostedCluster pause with a merge patch setting `pausedUntil=null` and record `HostedClusterUnpaused=True`. Wait for HostedCluster conditions `EtcdAvailable=True` and `Available=True`, then set `HealthChecked=True`, phase `Completed`, and `completedAt`. HyperShift, not this controller, brings KAS and its dependents back. |
| `Failed` | Delete this recovery's transfer and health-check Pods, then its holder and restore Pods, one per pass. Record `WorkerPodsCleanedUp=True` once none remain. Cleanup can retry; the restore does not restart or roll back. |

These are three active phases, plus terminal `Completed` and `Failed`. The volume,
snapshot, and health operations remain ordered steps within their phase; their
conditions expose progress without additional phase values. The **second** etcd
scale-down belongs to `Restoring`, while startup belongs to `Resuming`, so later
reconciliations do not undo startup by replaying the post-Velero scale-down.

### Preparation gates

1. On the first reconcile, record `Preparing` and `startedAt`. Then validate the
   named Backup in `velero`: it must be `Completed`, not deleting, and carry the
   same Azure resource ID as the spec, HostedCluster, and control-plane Namespace
   (case-insensitive). The backup must include exactly the HostedCluster and
   control-plane namespaces; `excludedNamespaces` must not contain either name or `*`.
   For a customer-managed key (CMK), validate the observed active key as described below.
2. Wait for [`NoConflictingRecovery=True`](../pkg/controller/conflicting_recovery.go).
   An active recovery or one still cleaning up blocks this step. Remove leftover
   holder and restore Pods from finished or missing recoveries before proceeding.
3. Patch **only the HostedCluster** to `spec.pausedUntil="true"`.
   Look up the same-named HostedControlPlane in `spec.controlPlaneNamespace`.
   If either object reports `ReconciliationActive=True`, record
   `HostedClusterPaused=False` with reason `HostedClusterPausePending` and wait
   before scaling workloads or deleting claims. A missing HostedControlPlane
   triggers a retry; a missing, `Unknown`, or `False` **condition** on an existing
   object does not block this check. Two explicit `False` acknowledgements are
   not required.
4. Before entering `Restoring`, require no KAS/etcd Pods or etcd PVCs in either
   cache or live lists. Also re-read the HostedCluster pause field, the
   HostedControlPlane's `ReconciliationActive` condition, and both workloads'
   desired and reported replica counts from the API. A live active HostedControlPlane
   blocks `ScaledDownValidated` with reason `HostedControlPlanePausePending`, even
   if the cache showed it paused. Preparation checks run again on each pass;
   earlier `True` recovery conditions do not override drift.

During both the initial quiescence check and the post-Velero etcd Pod check,
the controller can delete a leftover `Failed` or `Succeeded` workload Pod (one per
pass, with a UID precondition). It waits for nonterminal or already-deleting Pods
to drain; a zero workload replica count alone does not release the volumes.

For CMK recoveries, the Backup annotation
`azure.microsoft.com/hcp-cluster-kms-key-fingerprint` must exactly match the
fingerprint derived from `HostedCluster.status.secretEncryption.activeKey.azure`.
A desired key or a matching rotation-history fingerprint cannot authorize an
old-key restore: the customer controls the Key Vault key, and this flow does not
restore keys or encryption configuration. A rotation target or an in-progress
latest history entry rejects recovery before pause, scale-down, or PVC deletion.
With a cleared target, empty history and terminal `Completed`/`Interrupted` entries
are allowed, but the active-key match is still required. Missing observed key
identity or unknown rotation state also rejects recovery. These failures set
`RecoveryInputsValidated=False` and phase `Failed`; after resolving the issue,
select a compatible backup and create a new HCPRecovery. Non-CMK behavior is
unchanged, but a CMK-stamped backup is incompatible with a non-CMK target.
Fingerprint validation does not probe Key Vault access or availability.

The restore resource-kind filter is **not an object-name or namespace filter**.
The created Restore has no `includedNamespaces` or label selector; its effective
scope is those resource kinds within the selected backup. Do not assume the
controller narrows an arbitrary backup to just three etcd PVCs.

Sources: [phase dispatch and ordering](../pkg/controller/recovery_controller.go).
Each active phase has its own file, with steps in execution order:

- [Preparing](../pkg/controller/preparing.go): validate inputs, pause the HostedCluster,
  scale down KAS and etcd, delete PVCs, and verify quiescence.
- [Restoring](../pkg/controller/restoring.go): run the Velero restore, scale etcd down
  again, wait for its volumes to be released, distribute the snapshot, and restore each member.
- [Resuming](../pkg/controller/resuming.go): start etcd, check its health, unpause the
  HostedCluster, and verify it is healthy.

## 3. How one snapshot becomes one etcd cluster

The backup hook produces `/var/lib/backup.db` independently on each etcd volume.
Those snapshots can differ. Restoring each member from its own snapshot is not the
recovery algorithm: every member must use the **same snapshot and membership**.
The PVCs are zonal, ReadWriteOnce volumes, so one Pod cannot mount all three.

```mermaid
sequenceDiagram
    autonumber
    participant C as HCPRecovery controller<br/>(hcp-recovery/)
    participant T as Transfer Pod<br/>app=etcd-snapshot-transfer
    participant H0 as etcd-holder-0<br/>data-etcd-0
    participant H12 as etcd-holder-1 / etcd-holder-2<br/>one PVC each
    participant R as Restore Pods<br/>app=etcd-restore
    participant E as StatefulSet/etcd
    participant V as Health-check Pod<br/>app=etcd-health-check
    participant HC as HostedCluster / HyperShift

    Note over C,HC: HostedCluster paused, KAS down, etcd Pods gone after Velero
    C->>H0: Create holder mounting data-etcd-0
    C->>H12: Create holders, one PVC each
    C->>T: Start once all holders are Ready
    T->>H0: Exec checksum and snapshot revision
    H0-->>T: Canonical snapshot metadata
    opt At least one other holder needs a copy
        T->>H0: Exec cat without TTY to stage snapshot on emptyDir
        T->>T: Verify staged SHA-256
    end
    loop Each noncanonical holder needing a copy
        T->>H12: Stream to backup.db.copy
        T->>H12: Verify copied checksum before renaming to backup.db
    end
    T->>H0: Verify final SHA-256 and revision
    T->>H12: Verify final SHA-256 and revision
    T-->>C: Pod Succeeded, JSON result in termination message
    C->>C: Persist sourceMember, sha256, revision
    C->>H0: Delete holder
    C->>H12: Delete holders
    Note over C,R: Wait until holders are absent before reusing volumes
    C->>T: Request transfer Pod deletion without waiting for absence
    C->>R: Create one offline restore Pod per PVC
    R->>R: Remove old data, etcdutl restore with shared membership
    R->>R: Check member directory exists, consume backup.db
    R-->>C: All three Pods Succeeded
    C->>R: Delete restore Pods, wait until absent
    C->>C: Enter Resuming
    C->>E: Scale directly to three members
    E-->>C: Three etcd Pods Ready
    C->>V: Start health-check Pod
    V->>E: Exec etcdctl through etcd-0, query all endpoints
    V-->>C: Succeeded with health summary
    C->>V: Record EtcdHealthy and request Pod cleanup
    C->>HC: Clear pausedUntil
    HC->>HC: Resume control-plane reconciliation, including KAS
    HC-->>C: EtcdAvailable=True and Available=True
    C->>C: Mark Completed
```

The `Restoring` band of
[Full PNG](images/etcd-recovery-deep-dive.png) · [Graphviz source](images/etcd-recovery-deep-dive.dot)
carries the same sequence alongside the phases either side of it.

### Worker contracts

These are standalone **Pods with `restartPolicy: Never`**, not Jobs.
The controller creates/deletes Kubernetes objects; it does not stream snapshots or
poll etcd itself. Long-running work happens inside the transfer/health Pods.

| Pod | Location, tools, and result |
|---|---|
| `etcd-holder-N` | Control-plane namespace, one PVC, restored StatefulSet's etcd image and pod identity. Sleeps to make the volume available for exec. The transfer Pod drives `sha256sum`, `etcdutl`, `cat`, `tee`, and `mv` inside it, so the restored etcd image must carry them. Identified by the recovery-name label and its command, not by name alone. |
| `<recovery-name>-snapshot-transfer` | Recovery namespace; recovery image running `distribute-snapshot` over client-go exec; stages on `emptyDir`, not an etcd PVC. Checksums are taken **inside the holders** with `sha256sum`. The worker downloads the canonical snapshot once if any volume needs a copy, then uploads it to each mismatched volume. Each upload crosses the API server twice: `tee` echoes the snapshot, and the worker drains stdout so `tee` can finish writing. Uses **etcd-0**, not the highest-revision member, as canonical. Retries transfer operations with a 30-minute deadline. Success requires matching SHA-256 **and revision on all three volumes**. Writes `{sourceMember, sha256, revision}` to `/dev/termination-log`. |
| `etcd-restore-N` | Control-plane namespace, one PVC, restored StatefulSet's etcd image and pod identity. Uses `etcdutl snapshot restore` with the same three-member `--initial-cluster`, token `etcd-cluster`, `--bump-revision 1000000000`, and `--mark-compacted`. Only `--name` and the member's advertised peer URL differ. Identified by the recovery-name label and its command and environment, not by name alone, so a previous recovery's failed restore Pod cannot fail this one. |
| `<recovery-name>-etcd-health-check` | Recovery namespace; recovery image running `check-etcd-health`. Execs `etcdctl` in `etcd-0` using that member's existing TLS files and addresses all three endpoints. Retries health checks with a 10-minute deadline. Parses IDs as 64-bit integers and requires every endpoint to clear the revision floor. Success writes `{clusterID, raftTerm, revision, members}` JSON to the termination log. |

When creating each missing holder or restore Pod, the controller reads the live
StatefulSet restored by Velero for its image, pod-level `runAsUser`/`fsGroup`, and
scheduling settings. Recovering a pre-upgrade backup therefore uses the backed-up
etcd tools and file ownership, not the runtime that was present before recovery.
StatefulSet read failures are retried; a missing etcd container or image fails
the recovery without creating that worker.

The revision bump avoids reusing old revisions; marking the bumped history compacted
forces stale Kubernetes watches to relist. The fixed bump is not proof that the
restored revision exceeds every revision observed before the outage.

Offline restore must not treat a pre-existing `/var/lib/data/member` directory
alone as success: Velero restores that old directory too. The script first checks
for `backup.db`; when present, it discards old data and performs the restore. Only
after a successful restore and a member-directory check does it delete `backup.db`.
A replacement Pod skips work only when the snapshot is absent **and** the member
directory exists; absent snapshot plus absent member directory fails.

Holder/restore Pods have no mounted API token. Transfer/health Pods use a separate
worker ServiceAccount with exec access to the named holder Pods and `etcd-0`.
The Go workers use client-go WebSocket exec streaming, whose connection setup
honors the worker deadline; its GET requests use the scoped `get` grant on `pods/exec`.
Only the latter Pods have HCPRecovery owner references, because they share its
namespace. Cross-namespace holder/restore cleanup is explicit.

Sources: [Pod definitions, constants, and cleanup](../pkg/controller/etcd_recovery_pods.go),
[transfer worker](../pkg/worker/distribute_snapshot.go),
[health worker](../pkg/worker/check_etcd_health.go),
[restore script](../pkg/controller/etcd/restore-member.sh), and
[worker RBAC](../deploy/templates/worker-rbac.yaml).

### What the health gate actually proves

The [health worker](../pkg/worker/check_etcd_health.go) checks:

- Exactly three members, all named, with peer/client URLs, and none marked learner.
- Exactly three distinct endpoint-status results matching the voting membership,
  with one cluster ID, one Raft term, one agreed leader, and no reported errors.
- **Every endpoint-status result's** revision is at least `1000000000`.
- Exactly three distinct endpoint-health results matching the configured endpoints,
  all healthy.

This is stronger than Pod readiness, but is not a comparison of restored member IDs
before startup, nor a check of equal Raft indexes or equal revisions on all endpoints.
The controller accepts successful offline restore Pods without parsing their etcdutl
logs for cluster/member IDs. The live health gate runs **after** etcd starts and
**before** the HostedCluster is unpaused.

## 4. Reconciliation, persistence, and failures

```mermaid
flowchart TD
    Event["Relevant informer event or recovery resync"] --> Queue["Enqueue recovery namespace/name"]
    Queue --> Read["Read recovery from synced cache"]
    Read --> Terminal{"Terminal phase?"}
    Terminal -->|"Completed"| Stop["No recovery actions"]
    Terminal -->|"Failed"| Reap["Reap this recovery's worker Pods<br/>until WorkerPodsCleanedUp=True"]
    Terminal -->|"No"| Step["Run ordered steps for current phase"]
    Reap -->|"Cleanup pending"| Wait
    Reap -->|"Cleanup recorded"| Stop
    Step -->|"Mutation or status write"| Wait["Return; observe next event"]
    Step -->|"Waiting for resource change"| Wait
    Step -->|"API/cache error"| Retry["Set diagnostic condition if changed<br/>Otherwise return error for rate-limited retry"]
    Retry --> Queue
    Step -->|"Permanent error in any active phase"| Fail["Set Failed and completedAt<br/>Stop the restore pipeline"]
    Fail --> Wait
    Wait --> Event
```

The controller runs under leader election and waits for all configured informer
caches to sync. Steps return an outcome after an action, status change, or unmet
gate. Successful paths normally perform one mutation per reconcile, allowing the
cache to observe it before the next step. Status uses server-side apply with field
manager `hcp-recovery`, UID/resource-version preconditions, conditions merged by
type, and unchanged condition content preserving its timestamp.

The controller waits for nine informer caches. An event does not necessarily
enqueue a recovery: the handlers use the following scopes and filters.

| Resource | Watch scope | What enqueues a recovery |
|---|---|---|
| HCPRecovery | Controller namespace | Adds, updates (including status), and deletes enqueue the recovery and others targeting the same control-plane namespace. |
| HostedCluster / HostedControlPlane | All namespaces | HostedCluster updates; HostedControlPlane adds, updates, and deletes. Both use the recovery index on HostedCluster and control-plane namespaces. |
| Deployment / StatefulSet | All namespaces | Deployment adds, or updates where desired or reported replicas change; `etcd` StatefulSet updates when desired, reported, or ready replicas change. Other StatefulSets are ignored. |
| Pod / PVC | All namespaces | Updates and deletes. KAS, etcd, holder, and restore Pods map by namespace; transfer and health Pods map by recovery-name label. PVC events map by namespace. |
| Velero Restore / Backup | `velero` | Restore adds, updates, and deletes map by the `hcprecovery.aro-hcp.azure.com/control-plane-namespace` label. Backup is a validation cache with **no** enqueue handler. |

Factories resync every ten minutes. The controller reads the control-plane
Namespace directly; it does not watch Namespaces or Velero Schedules. Observing
schedule pause is the backend's responsibility before it submits the recovery.

Durable checkpoints prevent normal controller restarts from redoing finished work:
`restoreName` is stored before Velero creation, `etcdSnapshot` before holder cleanup,
`EtcdSnapshotRestored=True` before restore-Pod cleanup, and `EtcdHealthy=True` before
health-Pod cleanup. Resources have deterministic names and are reused when present.
Cleanup gates for volume-bearing Pods confirm absence against the live API when the
cache is empty. Failed or evicted holders can be recreated while distribution is
unfinished; a failed transfer, offline restore, or health-check Pod is terminal.

**Failure does not mean rollback.** Invalid preparation inputs set `Failed` and
`completedAt`; the immutable spec cannot be corrected on the same recovery request.
Retryable API/cache errors remain retryable in every active phase. A permanent error
in `Preparing`, `Restoring`, or `Resuming` sets `Failed` and `completedAt`; both `Failed` and
`Completed` are terminal. There is no automatic unpause on failure, and etcd may already
be running if the health gate failed. The backend keeps backup schedules disabled on
failure. Diagnose the last condition and resource state before planning another attempt;
do not reset phase or delete the CR as a substitute for cleanup.

**[Worker Pods are reaped on failure](../pkg/controller/failed.go).** A permanent error stops the pipeline where it
stood, so the step that would have deleted the current stage's worker Pods never runs.
The `Failed` phase therefore runs one more step of its own: it deletes every Pod
labelled with this recovery's name — `snapshot-transfer` and `etcd-health-check` in the
controller's namespace, `etcd-holder-N` and `etcd-restore-N` in the control-plane
namespace — one per pass like every other cleanup step, then records
`WorkerPodsCleanedUp=True`. That condition is also the stopping point: a terminal
recovery is still enqueued by every Pod event in its control-plane namespace, and
without it each wake-up would repeat the live API confirmation for the lifetime of the
object. Only the two Pods in the controller's namespace carry an owner reference, so
without this step the cross-namespace holder and restore Pods outlive even deletion of
the HCPRecovery, while holding the ReadWriteOnce etcd PVCs that the StatefulSet needs
back. Deleting them loses no evidence: worker Pod logs are in Kusto and stay reachable
through the `hcpRecoveryLogs` must-gather query, and the failing Pod's termination
message is already in the condition that failed the recovery.

Every worker Pod gets a staleness check before it is reused, because a Pod found under
an expected name proves nothing about whose work it is. What establishes identity
differs by location. The transfer and health-check Pods live in the controller's
namespace, so they carry a controller owner reference; that plus the recovery-name
label is required, and the controller also compares image, command, and arguments
against the Pod it would build now. The holder and restore Pods are cross-namespace,
where owner references are neither set nor honoured by garbage collection, so the
recovery-name label is their only identity; for them the controller compares the
container's command and environment, which it derives from constants and the member
index, but **not** the image, which comes from the StatefulSet Velero restored and
cannot change mid-recovery.

A Pod that fails either check is deleted — always with a UID precondition, so a stale
cache read cannot remove a replacement that has already taken the name — and the step
waits for the replacement rather than reading the old Pod's result. This is what keeps
a Pod left by a previous controller image, which reports its result in a format the
current code cannot read, from having its verdict recorded. It is equally what keeps a
Pod left by a *previous recovery* from being adopted: the operator flow creates a new
HCPRecovery straight after a failed one, and because the holder and restore Pods carry
no owner reference they outlive even deletion of the recovery that made them. Adopting
a previous attempt's `etcd-restore-N` would otherwise fail the new recovery with the
old one's error.

Reusing a recovery name could still cause matching cross-namespace holder or restore
Pods to be adopted. Transfer and health-check Pods must also match the new CR's UID.

## A recovery will not start on a control plane another one has not finished with

The admin API rejects a second recovery while one is in flight, but it gates on the
Cosmos recovery state. The backend can observe `Failed` and record it in Cosmos
*before* the management-cluster controller finishes cleaning up worker Pods.
The admin API also runs on the service cluster against Cosmos,
with no view of Pods or volumes here. So `Preparing` has its own gate,
`NoConflictingRecovery`, which runs after input validation (an unusable backup still
fails fast) and before the pause (nothing destructive happens behind it).

The gate uses the HCPRecovery namespace index to find every other recovery targeting
this control-plane namespace, then:

| Other recovery | Meaning | Gate |
|---|---|---|
| `Preparing`/`Restoring`/`Resuming`, or not yet started | may act on these objects at any moment | wait, `ConflictingRecoveryActive` |
| `Failed`, `WorkerPodsCleanedUp` not `True` | its own reap owns the Pods it is deleting | wait, `ConflictingRecoveryCleaningUp` |
| `Failed` with cleanup recorded, or `Completed` | finished; anything left is a leak | reap it, `ConflictingWorkerPodsPresent` |
| no such recovery | orphan; nothing will ever remove it | reap it, `ConflictingWorkerPodsPresent` |

The rule is that a Pod a live recovery may still be driving is never deleted by another
recovery — only Pods whose owner is gone, or has declared itself finished, are reaped,
one per pass with a UID precondition. Waiting is not a dead end: HCPRecovery events now
enqueue every recovery sharing the control-plane namespace, so a predecessor recording
`WorkerPodsCleanedUp` or being deleted wakes whatever is waiting on it, and Pod events
in that namespace already do the same.

The blocking condition names the other recovery and the Pods still holding the volumes,
so `NoConflictingRecovery=False` says exactly what to chase — rather than the recovery
parking later at `ScaledDownValidated=False`/`ScaledDownCachedPVCsRemaining`, where the
message does not say which Pod holds the claim.

There is no overall recovery timeout. The worker deadlines apply once their
commands are running, not to Pod scheduling, volume attachment, or the final
HostedCluster health wait; those waits can leave the recovery nonterminal.

Sources: [controller loop, transition validation, error policy](../pkg/controller/recovery_controller.go),
[informer routing](../pkg/controller/recovery_controller_informers.go),
[runtime wiring](../cmd/options.go), [status helper](../pkg/controller/status.go),
and [API types and phase validation](../pkg/apis/hcprecovery/v1alpha1/types.go).

## 5. Reading progress during development or diagnosis

Start with `GET /restore?ID=<id>` on the admin HCP resource. Look at
`recoveryState` for the backend handoff, then `status.phase` and each condition's
`reason` and `message` for the management-cluster step. The status in this response
is a mirrored observation, not a live Kubernetes read.

The [mgmt-agent resource watcher](../../mgmt-agent/pkg/controller/resourcewatcher.go)
also logs HCPRecovery events as `resource event` with the namespace, name, and
object. These logs are for diagnosis; kube-applier supplies the admin API's observation.

With the management-cluster context selected, list the HCPRecoveries to find the
HostedCluster namespace for the target cluster resource ID. Set `RECOVERY_ID` to
the integer returned by the admin API and construct `RECOVERY_NAME` from that
namespace and ID. The integer ID alone is not a Kubernetes object name. Inspect
the live objects without changing the recovery:

```bash
kubectl -n hcp-recovery get hcprecovery \
  -o custom-columns=NAME:.metadata.name,RESOURCE_ID:.spec.hcpClusterAzureResourceId,HC_NAMESPACE:.spec.hostedClusterNamespace,PHASE:.status.phase
HOSTED_CLUSTER_NAMESPACE='<hosted-cluster-namespace>'
RECOVERY_ID='<integer-recovery-id>'
RECOVERY_NAME="${HOSTED_CLUSTER_NAMESPACE}-${RECOVERY_ID}"
kubectl -n hcp-recovery get hcprecovery "$RECOVERY_NAME" -o yaml
HCP_NS=$(kubectl -n hcp-recovery get hcprecovery "$RECOVERY_NAME" -o jsonpath='{.spec.controlPlaneNamespace}')
HC=$(kubectl -n hcp-recovery get hcprecovery "$RECOVERY_NAME" -o jsonpath='{.spec.hostedClusterName}')
HC_NS=$(kubectl -n hcp-recovery get hcprecovery "$RECOVERY_NAME" -o jsonpath='{.spec.hostedClusterNamespace}')
kubectl -n "$HC_NS" get hostedcluster "$HC" -o yaml
kubectl -n "$HCP_NS" get hostedcontrolplane "$HC" -o yaml
kubectl -n "$HCP_NS" get pods,pvc
kubectl -n hcp-recovery get pods \
  -l "hcprecovery.aro-hcp.azure.com/recovery-name=$RECOVERY_NAME"

# The name is assigned during Restoring, before the Restore is created.
RESTORE=$(kubectl -n hcp-recovery get hcprecovery "$RECOVERY_NAME" -o jsonpath='{.status.restoreName}')
if [ -n "$RESTORE" ]; then kubectl -n velero get restores.velero.io "$RESTORE" -o yaml; fi
```

`startedAt`/`completedAt` on the CR describe management-cluster execution; the
backend's start time can precede CR creation. `status.etcdSnapshot` records the
source member, checksum, and **pre-bump** revision, not a wall-clock recovery point.
Although `restoredToTimestamp` exists in the API, this pipeline does not populate it.

Unlike the manual SOP, the controller uses `etcd-0` rather than the freshest
snapshot, streams it without a TTY and verifies the checksum rather than using
tar, and rebuilds members in standalone Pods rather than Jobs. It checks live
cluster health after startup; it does not compare cluster/member IDs before startup.
