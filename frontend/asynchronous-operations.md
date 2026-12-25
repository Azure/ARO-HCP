# Asynchronous Operations in the ARO-HCP Resource Provider

This document captures how asynchronous operations work in the ARO-HCP frontend
and backend. It assumes a basic understanding of ARM's asynchronous operations
contract. The [Azure Resource Manager Resource Provider
Contract](https://eng.ms/docs/products/arm/api_contracts/resource-provider-contract/intro)
is the best reference for that contract.

## Roles

| Component | Responsibility for async ops |
|---|---|
| **Frontend** | Admit/validate ARM requests, create/cancel Cosmos operation + resource documents in a transactional batch, return ARM async headers, serve operation status/result GETs |
| **Backend (leader)** | Call Cluster Service and other provisioning systems, reconcile operation status from multiple observations, clear `activeOperationId` on terminal states, delete resource documents after deletion completes |

The frontend never creates or deletes Cluster Service resources for cluster /
node pool / external auth lifecycle. That work belongs to backend controllers
(for example `ClusterClusterServiceCreate` and
`ClusterClusterServiceDeleteDispatch`).

Backend controllers run only on the elected leader, using a Kubernetes lease
(`backend-leader`).

## Design constraints that remain

1. Cluster Service still has no push notification mechanism for clients. Backend
   operation controllers therefore observe CS status (and other signals) while an
   operation is non-terminal.
2. Concurrency across frontend and backend writers is handled with Cosmos
   **transactional batches** on a single subscription partition, optimistic
   concurrency (`_etag`), and soft `activeOperationId` ownership checks.

## Cosmos DB data model

Documents live primarily in the **Resources** container, partitioned by Azure
subscription ID (`/partitionKey`). The container default TTL is `-1` (no
automatic expiry). Operation documents override TTL to **7 days** (`604800`
seconds).

> [!NOTE]
> A `Locks` Cosmos container is still provisioned (default TTL 10 seconds) for
> historical reasons, but frontend and backend Go code no longer acquire or
> renew locks. Treat it as unused infrastructure.

Documents are heterogeneous typed objects. On the wire they are serialized as a
`GenericDocument`:

```
{
  "id":           <deterministic UUID from resource ID>,
  "partitionKey": <lowercased Azure subscription ID>,
  "resourceID":   <Azure resource ID>,
  "resourceType": <lowercased Azure resource type>,
  "ttl":          <optional; set for operations>,
  "properties": { ... typed payload ... },
  "_etag" and other Cosmos system fields
}
```

Internally the typed payload is a Go struct such as `coreapi.Cluster`,
`coreapi.NodePool`, `coreapi.ExternalAuth`, `coreapi.Operation`, or
`coreapi.Subscription`, each embedding `CosmosMetadata`.

### Subscriptions

Resource type: `microsoft.resources/subscriptions`

One subscription document per logical partition. The subscription state from the
ARM subscription PUT body drives request handling and implicit cleanup when a
subscription is deleted.

### Tracked resources (clusters, node pools, external auths)

Resource types:

* `microsoft.redhatopenshift/hcpopenshiftclusters`
* `microsoft.redhatopenshift/hcpopenshiftclusters/nodepools`
* `microsoft.redhatopenshift/hcpopenshiftclusters/externalauths`

These are full desired/observed resource documents, not thin cross-reference
rows. The async-operation-relevant fields are:

| Field | Location | Purpose |
|---|---|---|
| `provisioningState` | `serviceProviderProperties` for clusters; `properties` for node pools and external auths | Mirrors the latest PUT/PATCH/DELETE operation status for the resource |
| `activeOperationId` | `serviceProviderProperties` | Name (UUID) of the current non-terminal operation; cleared when that operation becomes terminal |
| `clusterServiceID` | `serviceProviderProperties` | Cluster Service internal ID (`/api/aro_hcp/v1alpha1/...`); often empty at create time and filled by a backend controller |
| `deletionTimestamp` | `serviceProviderProperties` | Set by frontend when a delete is accepted |

> [!NOTE]
> The `deletionTimestamp` is a workaround for the Cosmos DB Go SDK only
> supporting the ["latest version" change feed
> mode](https://docs.azure.cn/en-us/cosmos-db/change-feed-modes?tabs=latest-version),
> where actual deletions are not emitted as change feed events since there would
> be no "latest version" of a deleted item. If the Go SDK ever supports "all
> versions and deletes" mode then the `deletionTimestamp` field could
> potentially be dropped.

System data and customer desired state are also persisted on the resource
document. Clusters and node pools additionally persist Azure tags and managed
identity (they are tracked resources); external auths are proxy resources with
neither. Cluster Service does not own Azure system metadata or tags, so the RP
must store them.

### Asynchronous operations

Resource type: `microsoft.redhatopenshift/hcpoperationstatuses`

Operation documents expire 7 days after their last write. After expiry, ARM status polling
against the former `Azure-AsyncOperation` / `Location` URLs returns 404.

Typed fields (`coreapi.Operation`):

| Field | Meaning |
|---|---|
| `tenantId` | From `x-ms-home-tenant-id`; used for status visibility checks on explicit ops |
| `clientId` | From `x-ms-client-object-id`; used for status visibility checks on explicit ops |
| `request` | `Create`, `Update`, `Delete`, `RequestCredential`, or `RevokeCredentials` |
| `externalId` | Azure resource ID of the target resource |
| `internalId` | Cluster Service path, when the operation was created with one. Lifecycle operations leave it empty and it is not backfilled; controllers read `serviceProviderProperties.clusterServiceID` from the target resource document instead |
| `operationId` | Azure resource ID of the operation status endpoint (always set by `NewOperation`) |
| `clientRequestId` / `correlationRequestId` | Correlation headers, when present |
| `notificationUri` | From `Azure-AsyncNotificationUri` when ARM async callbacks are used |
| `startTime` / `lastTransitionTime` | RFC 3339 timestamps |
| `status` | Current provisioning state |
| `error` | OData error body when status is `Failed` or `Canceled` |

#### Provisioning / operation status values

Non-terminal (ARO-HCP-defined): `Accepted`, `Deleting`, `Provisioning`,
`Updating`, and (ExternalAuth only) `AwaitingSecret`.

Terminal (ARM-mandated): `Succeeded`, `Failed`, `Canceled`.

Create/Update/POST operations start as `Accepted`. Delete operations start as
`Deleting` so a second concurrent delete is rejected with 409 Conflict.

## Explicit vs implicit operations

All operation documents are created through `cosmosstorageutils.NewOperation`,
which always assigns an `operationId`.

**Explicit** operations are ones the ARM client can poll:

* `tenantId` / `clientId` (and optional `notificationUri`) are copied from the
  inbound request headers
* On successful transaction commit, the frontend adds async response headers

**Implicit** operations are bookkeeping only (child deletes during parent
delete, or subscription-wide deletes):

* Created with empty `tenantId` / `clientId`
* No `Azure-AsyncOperation` / `Location` headers are emitted for them
* Backend processes them the same way as explicit operations

Status GET visibility (`OperationIsVisible`) requires a matching subscription
and checks the tenant and client IDs when they are set on the operation. New
implicit operations have an `operationId`, but ARM receives no polling URL for
them.

The tenant and client ID checks are an [RPC
requirement](https://eng.ms/docs/products/arm/api_contracts/resource-provider-contract/v10/async-api-reference.html#operation-result-rules)
to ensure only the client that initiated the async operation can poll its
status.

## ARM response headers

After a successful Cosmos transaction, `addOperationResponseHeaders` sets:

| HTTP method | Headers |
|---|---|
| `PUT` | `Azure-AsyncOperation` |
| `DELETE` / `PATCH` / `POST` | `Location` and `Azure-AsyncOperation` |

If `Azure-AsyncNotificationUri` was supplied, the response also includes
`Azure-AsyncNotification: Enabled`.

See [Resource Provider Contract / Asynchronous API
Reference](https://eng.ms/docs/products/arm/api_contracts/resource-provider-contract/v10/async-api-reference.html#creating-replacing-or-updating-resources-asynchronously)
for the `Azure-AsyncOperation` and `Location` headers, and [Async Operation
Callbacks](https://eng.ms/docs/products/arm/api_contracts/asyncoperationcallback)
for the `Azure-AsyncNotificationUri` and `Azure-AsyncNotification` headers. The
async callback contract is implemented in the RP, but the opt-in feature is not
enabled in our ARM manifest, so it is unused today.

## Backend architecture

Active (non-terminal) operations are watched through a Cosmos **change-feed**
informer (`ActiveOperationInformer`), with periodic relist as a safety net.
Per-request-type controllers (for example `OperationClusterCreate`,
`OperationClusterDelete`, and the node pool / external auth analogs) reconcile
those operations via `NewGenericOperationController` (default handler resync
10s).

Status updates go through `UpdateOperationStatus`, which atomically replaces
the operation document and — when the resource still exists and still lists this
operation as `activeOperationId` — the resource's `provisioningState`. On
terminal success/failure/cancel, `activeOperationId` is cleared.

Cluster create status is **not** a pure Cluster Service poll. `OperationClusterCreate`
merges multiple calculators (validation, HostedCluster observation, Cluster
Service, placement, certificates, role assignments, OIDC federation, and
others). Cluster Service state mapping still includes:

| Cluster Service state | ARM provisioning state |
|---|---|
| `installing` | `Provisioning` |
| `updating` | `Updating` |
| `ready` | `Succeeded` (for non-delete ops) |
| `uninstalling` | `Deleting` |
| `error` | `Failed` |

## Create an HCP OpenShift cluster

### Frontend

```mermaid
sequenceDiagram
    participant ARM
    participant FE as RP Frontend
    participant DB as Cosmos DB
    ARM->>FE: PUT .../hcpOpenShiftClusters/myCluster
    FE->>FE: Admit + validate
    FE->>DB: Transactional batch
    Note right of FE: Create Operation (Create, Accepted)<br/>Create Cluster (activeOperationId set)
    DB-->>FE: 200 OK (batch)
    FE-->>ARM: 201 Created + Azure-AsyncOperation
```

1. Frontend loads any existing cluster document. Absence means create.
2. Request body is decoded, mutated, and validated/admitted.
3. A Cosmos transactional batch creates:
   * an `Operation` with `request=Create`, `status=Accepted`, and tenant/client
     from the request (explicit)
   * a `Cluster` with `provisioningState=Accepted` and
     `activeOperationId=<operation name>`
   * `clusterServiceID` is typically empty at this point
4. On success the frontend returns **201 Created** and
   `Azure-AsyncOperation`. It does **not** call Cluster Service.

### Backend

```mermaid
sequenceDiagram
    participant BE as RP Backend (leader)
    participant DB as Cosmos DB
    participant CS as Cluster Service
    Note over BE: ActiveOperation change feed / resync
    BE->>CS: PostCluster (ClusterClusterServiceCreate)
    CS-->>BE: 201 + cluster ID
    BE->>DB: Set clusterServiceID on Cluster
    loop until terminal
      BE->>BE: Merge status calculators
      BE->>DB: Update Operation + Cluster provisioningState
    end
```

1. `ClusterClusterServiceCreate` posts the cluster to Cluster Service once
   prerequisites are met, then persists `clusterServiceID`.
2. `OperationClusterCreate` reconciles the active create operation. When
   `activeOperationId` no longer matches, it stops touching the resource.
3. When status reaches a terminal value, the operation document remains until
   TTL expiry so ARM can keep polling.

## Delete an HCP OpenShift cluster (with children)

A delete can supersede another in-progress operation unless the cluster is
already `Deleting`. Superseded operations are canceled in Cosmos; Cluster
Service cancels underlying work when the delete is dispatched.

### Frontend

```mermaid
sequenceDiagram
    participant ARM
    participant FE as RP Frontend
    participant DB as Cosmos DB
    ARM->>FE: DELETE .../hcpOpenShiftClusters/myCluster
    FE->>DB: Get Cluster
    FE->>DB: Transactional batch
    Note right of FE: Cancel active cluster ops<br/>Create explicit cluster Delete op<br/>Mark cluster Deleting<br/>Create implicit child Delete ops
    DB-->>FE: 200 OK (batch)
    FE-->>ARM: 202 Accepted + Location + Azure-AsyncOperation
```

1. Missing cluster → **204 No Content**.
2. Already `Deleting` → **409 Conflict**.
3. Otherwise, in one subscription-scoped transaction:
   * cancel non-terminal operations for the **cluster only**
     (`IncludeNestedResources: false`)
   * create an explicit cluster `Delete` operation (`status=Deleting`) when the
     call came from an ARM DELETE (headers present)
   * set cluster `deletionTimestamp`, `activeOperationId`, and
     `provisioningState=Deleting`
   * for each child node pool / external auth without a deletion timestamp,
     create an **implicit** delete operation and mark that child deleting
4. Return **202 Accepted** with async headers for the **cluster** operation
   only.

Subscription deletion reuses the same helper with `writer/request = nil`, so
every resulting delete operation stays implicit.

### Backend

Deletion is a controller pipeline, not “CS 404 ⇒ mark Succeeded ⇒ delete
resource” in one loop:

1. `ClusterClusterServiceDeleteDispatch` issues `DeleteCluster` to Cluster
   Service and records CS deletion timestamps.
2. `OperationClusterDelete` updates operation/resource status while the Cluster
   document still exists. A CS 404 while the Cosmos cluster remains means CS
   finished deleting; other controllers clear `clusterServiceID`.
3. `ClusterDeletionController` deletes the Cosmos cluster document only after
   children and related desires/resources are gone and `clusterServiceID` is
   cleared.
4. Once the Cluster document is gone, `OperationClusterDelete` marks the
   operation **`Succeeded`**.

Child node pool / external auth deletes follow the same explicit/implicit and
controller pattern for their own resource types.

## Canceling superseded operations

When a delete (or certain other flows) supersedes an in-progress operation,
`CancelActiveOperations` replaces matching non-terminal operation documents with
`status=Canceled` and an error such as “This operation was superseded by
another”. `Canceled` is terminal and requires an error body.

## Serving operation status and result

Both frontend handlers load the operation document by ID and enforce
`OperationIsVisible`, but they return different things.

**`OperationStatus`** (the `Azure-AsyncOperation` URL) converts the document
with `cosmosstorageutils.ToStatus` into the ARM async operation resource format
(including `endTime` once terminal). This is the only endpoint that returns a
status JSON body.

**`OperationResult`** (the `Location` URL) never returns the status resource.
While the operation is non-terminal it returns **202 Accepted** with a refreshed
`Location` header. Once the operation has succeeded it responds exactly as the
synchronous call would have: 201/200 with the resource or credential body for
create/update/credential-request, and **204 No Content** for delete and
credential revocation. ARM only calls this endpoint after it has seen
`Succeeded`, so a `Failed` / `Canceled` document here is treated as an internal
error.
