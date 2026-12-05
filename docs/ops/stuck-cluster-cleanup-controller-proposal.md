# Stuck cluster cleanup: NamespaceDeletion

`NamespaceDeletion` records an operator request for a HostedCluster namespace stuck in `Terminating` after its cluster record is gone. The admin API stores the intent in Fleet Cosmos. The backend checks eligibility and reports what it observes through the existing kube-applier ReadDesire mechanism. This change performs no Kubernetes mutations.

The request accepts the exact HostedCluster namespace (`ocm-<environment>-<id>`) and HostedCluster name. The backend derives the control-plane namespace for observation and ownership checks. A control-plane namespace is not a valid request target.

## Target population

The 19 October 2026 fleet sweep found 20 HostedCluster namespaces stuck in `Terminating`: 12 in stage and eight in production. Sixteen lacked an ARM Cosmos cluster document and a Clusters Service record in that sweep; four retained records and belong to normal deletion. A 12 November Kubernetes snapshot showed seven production HostedClusters already deleting, two of which still had NodePools and worker CAPI objects. These are candidates, not proof that all live safety checks pass. The current state of the 12 stage cases is not established by that snapshot.

## Request and response

```http
POST /admin/v1/stamps/{stampIdentifier}/managementclusters/default/namespacedeletions
Content-Type: application/json

{
  "hostedClusterNamespaceName": "ocm-arohcpprod-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
  "hostedClusterName": "hcp1",
  "requestReason": "AROSLSRE-2477 cleanup"
}
```

The request name is the exact HostedCluster namespace name. The Fleet document is nested under the `default` management cluster, and its immutable target contains `managementClusterName`, `hostedClusterNamespaceName`, `hostedClusterName`, and the original `requestReason`. The management cluster name comes from the route; the controller checks the explicit spec value. The operator does not provide an ID for a missing cluster, a namespace UID, or a separate deletion flag. Unknown JSON fields are rejected.

```http
GET /admin/v1/stamps/{stampIdentifier}/managementclusters/default/namespacedeletions/{hostedClusterNamespaceName}
```

GET returns the request identity and reason, conditions, pinned namespace and HostedCluster UIDs, the current attempt generation, previous stopped attempts, and `completedAt` after it settles. The controller owns these status fields and stops if a replacement object has a different UID.

```http
POST /admin/v1/stamps/{stampIdentifier}/managementclusters/default/namespacedeletions
Content-Type: application/json

{
  "hostedClusterNamespaceName": "ocm-arohcpprod-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
  "hostedClusterName": "hcp1",
  "requestReason": "removed the foreign ApplyDesire"
}
```

The same POST route retries an existing, settled `Stopped` request with a matching namespace and HostedCluster name. Active and completed requests return the stored request without restarting work. The retry `requestReason` is recorded separately from the original reason. A duplicate POST while a retry is pending returns that pending attempt when the reason matches; a different reason conflicts. Once a later attempt stops and settles, another matching POST starts another retry. The backend retires the old ReadDesires, waits for their cached observations to disappear, archives the stop reason, and starts the next attempt with fresh ReadDesires under the same names. The pinned namespace and HostedCluster UIDs remain unchanged: a replacement object cannot inherit the request. Retries do not change the namespace or HostedCluster name, and a `Complete` request cannot be retried. At most ten retries are supported for one retained document.

The status has `Complete`, `Degraded`, and `Stopped` conditions. Condition reasons and messages describe current observations; their exact strings are not a stable API for automation. Admin API CloudError codes are the stable error contract. A successful POST records intent. GET reports the eligibility result.

## Admission and reconciliation

The admin API validates the stamp, singleton management cluster, exact namespace grammar, HostedCluster relationship, and protected namespace denylist. It checks live Cosmos ownership before creating the request. A cluster record, or an ApplyDesire that still owns either related namespace, blocks creation. An unavailable or indeterminate ownership lookup never counts as absence.

The backend repeats the ownership check and creates three ReadDesires for the HostedCluster namespace, HostedCluster, and derived control-plane namespace. Missing or failed observations are pending until kube-applier reports a successful read. The backend validates the environment-specific namespace grammar and pins the observed UIDs. A changed UID stops the attempt.

Any target namespace that still exists must already be Terminating. The HostedCluster namespace must also meet the configured minimum dwell. A HostedCluster that still exists must already be deleting. When it exists, the backend performs a live Azure read of its managed resource group. A present group keeps the request incomplete and prevents it from reaching `AwaitingExecutor`, including when Azure reports `Failed` or `Canceled`. The backend checks again without marking the request `Stopped`. A read error is retryable. An absent group passes this eligibility check.

An eligible request reports `Complete=False` with reason `AwaitingExecutor`. Its message names the two namespaces, describes the first check the executor would make, and includes the observed control-plane namespace conditions when available. The controller keeps observing eligible requests. `Complete=True` is reported only when both namespaces are observed absent.

## Lifecycle and limits

Retryable observation and database errors set `Degraded`. A safety stop latches `Stopped` until the operator explicitly retries. The controller persists the outcome before retiring its ReadDesires. Once observation retirement succeeds, stopped and completed requests are retained for 14 days. The admin API audit middleware records the caller, and the request stores the operator's reason.

## Cleanup execution

A follow-up change will add a management cluster request and an mgmt-agent controller to execute cleanup. The backend will convey eligibility using existing kube-applier ApplyDesire and ReadDesire operations for that request. The mgmt-agent controller will own the ordered teardown and check live prerequisites before changing finalizers. The existing admin API remains the operator entry point.
