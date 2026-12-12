# Investigating kube-applier ApplyDesire Stuck Alerts

## Overview

`KubeApplierApplyDesireStuck` (severity: warning) fires when the oldest
`kube_applier_apply_desire_stuck_max_age_seconds` series on a management cluster
exceeds 600 s — an ApplyDesire whose `SuccessfullyApplied` condition has been
`False` continuously for more than 10 minutes. The target is not converging, so
any ARM operation waiting on it is at risk of missing its completion deadline —
surfacing to the caller as a `DeadlineExceeded` failure naming whatever it was
waiting for, e.g. `[hypershiftNodePool] hypershift node pool not cached yet`.

How much time you have depends on the operation. Cluster and node pool creates
default to a 60-minute completion deadline, but a caller can shorten it with the
`max-creation-duration` resource tag — the e2e suite sets 19 minutes, which is
why ARO-30527's CI reproducer died at ~20 minutes. Treat 10 minutes as the point
where you still have room on the short deadlines, not as half of the budget.

The age is computed from the condition's `LastTransitionTime`, which
`meta.SetStatusCondition` only moves when the condition status flips, so a
desire that is actively retrying — or that recovered and failed again — always
measures its *current* continuous stuck period.

Two supporting metrics are exported per condition reason (`KubeAPIError`,
`PreCheckFailed`):

- `kube_applier_apply_desires_stuck` — number of ApplyDesires currently stuck
- `kube_applier_apply_desire_stuck_max_age_seconds` — age of the oldest one

## What this alert is not

Every cluster creation produces a brief, benign burst of
`server-side apply: namespaces "ocm-.." not found` errors: the backend writes a
cluster's desires in one unordered pass, so namespaced desires can be applied
before the `hostedclusternamespace` desire creates the namespace. Measured on
dev (n=2110), the burst is seconds long (p50 2.4 s, max 53 s) and self-heals.
It can never trip this alert: the condition flips back to `True` within the
first minute. If you are looking at `namespaces ... not found` errors without
this alert firing, that is the creation race, and it needs no action.

## The failure this alert exists for

ARO-30527's reproducer: the kube-apiserver silently rejected the desire's
manifest with a non-retryable 4xx. kube-applier records that only in the
desire's `status.conditions` — no retry, no sync-error log line — so nothing was
visible until the operation's deadline expired. This alert makes that state
visible at 10 minutes.

## Investigation

1. Find the stuck target. kube-applier logs `apply desire stuck` (with `name`,
   `namespace`, `reason` and `age_seconds`) every 30 s once a desire has been
   stuck for 5 minutes, so use the most recent line:

   ```kql
   kubeApplierLogs
   | where msg == "apply desire stuck"
   | where timestamp > ago(30m)
   | project timestamp, name=log.name, namespace=log.namespace,
             reason=log.reason, age_seconds=log.age_seconds
   | take 20
   ```

   Note: the table's `namespace_name` column is the kube-applier pod's own
   namespace, not the stuck target's namespace. Use the `log.*` fields.

   This line deliberately carries no rejection message. The apiserver's error
   can echo the rejected manifest's own field values, so it is not copied into
   centralized logs; the log identifies *which* desire is stuck, and step 2
   gets *why*.

   Each pass names at most 10 desires, oldest first. If more are stuck you will
   also see `apply desires stuck, further targets not listed` carrying `logged`
   and `total` — treat `total` as the real blast radius and the named ten as a
   sample. A large `total` points at a cluster-wide fault (apiserver health,
   webhook, RBAC) rather than any one desire; `kube_applier_apply_desires_stuck`
   gives the same count per reason as a metric.

2. Get the rejection message from the ApplyDesire's
   `status.conditions[SuccessfullyApplied].message` in Cosmos — that is the only
   place it is recorded. Use the `name`/`namespace` from step 1 to find the
   desire. The reason narrows it before you look: `reason=KubeAPIError` means the
   apiserver rejected the manifest, `reason=PreCheckFailed` means kube-applier
   could not even issue the request (malformed spec, unknown GVR).

3. Identify who is waiting. Backend logs for the operation report what failed
   to converge, e.g. `[hypershiftNodePool] hypershift node pool not cached yet`
   in the deadline failure message.

## Remediation

- **KubeAPIError with a persistent Invalid message** (the reproducer profile):
  the manifest is wrong, and the backend rewrites the same content on every
  reconcile as long as Cluster Service serves it. Compare the desire's
  `serverSideApply.kubeContent` with what Cluster Service `/resources` serves
  for the target; fix the content at its source. Deleting the HCP cluster tears
  its desires down and stops the alert.
- **Many desires stuck at once with connection/timeout messages**: suspect the
  management cluster's apiserver health rather than any single desire. Triage
  the apiserver first; the alert clears when applies converge again.
- **A single stuck desire with no operation waiting on it** (e.g. left behind
  after a failed operation): confirm the desire should still exist; if its
  source document is gone, it is safe to clean up.
