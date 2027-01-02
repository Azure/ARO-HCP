# Controller and Resource Data Flow

This reference covers the concrete controllers in backend, fleet, kube-applier,
management-agent and sessiongate, their shared informer management, and SWIFT recorder diagnostics.
It maps their inputs, decisions and effects across Cosmos DB, Azure, Cluster Service
and Kubernetes. The source revision is
`a6b9c9068fe223f58556521481adc5d8d59ba265`. The catalog contains 170 concrete
controller entries, with source-to-startup evidence, endpoint/admission and storage
contracts, shared ownership, and nine primary plus seventeen focused lifecycle diagrams.
External components are boundaries: repository configuration and observed-state
contracts do not establish the behavior or health of a live deployment.

Intent and external convergence remain distinct throughout. Legacy ACM ingress
manifests are unconditionally suppressed. During live reconciliation, ClusterResources
retires its existing legacy desires through explicit Kubernetes Delete intents. If the
stale cached ApplyDesire is absent on live GET, the controller can remove the paired ReadDesire in that pass. Deny assignments wait for all required legacy
principal metadata. Active control-plane versions come only from HostedCluster
`status.controlPlaneVersion.history`; desired update channels remain independent.
The [frontend registry](../../frontend/pkg/frontend/frontend.go#L111-L117) serves
the stable versions `2026-10-01` and `2027-02-01` and four preview versions. The [route middleware](../../frontend/pkg/frontend/routes.go#L381)
[looks up the requested version](../../frontend/pkg/frontend/middleware_validateapi.go#L40-L64)
before handing the versioned interface to the endpoint.

Management-agent drains non-local ManagedClusters before removing MCE so that
its cleanup controllers can process their finalizers. ClusterResources and
kube-applier deliver manifests. Fleet readiness depends on Cluster Service
registration and shared ingress. The [manifest delivery panel](#manifest-delivery-boundaries)
describes the external boundaries and field-manager compatibility.

No live Azure or Kubernetes resources were contacted. Generation instructions are
maintained in [controller-data-flow.md](../prompts/controller-data-flow.md); the
reference lives at `docs/generated/service-provider-control-flow.md`.

- [Cosmos request attribution](#request-unit-ru-attribution)
- [Endpoint writes](#1-frontend-endpoint-writes)
- [Controller catalog](#2-complete-controller-catalog)
- [External effects and ownership](#external-effects-and-ownership)
- [Resource lifecycle digraphs](#3-resource-lifecycle-digraphs)
- [Shared fields and ownership](#4-shared-fields-and-ownership)

Cosmos persistence spans the **Resources**, **Billing**, **Fleet**, **AzureResources**, and
**per-management-cluster kube-applier** containers. Resource replacements generally
use ETag optimistic concurrency and advance `InstanceVersion`; creates, deletes
and transactional batches have their own semantics. A successful Cosmos write of
an intent does not establish that an Azure or Kubernetes resource exists.

The [Cosmos client module](../../arohcp-cosmos-client/go.mod) owns the stored API
types, document conversions, partitioning and typed storage clients. The
[versioned ARM adapters](../../internal/azureapi/) convert the wire models, while
the [service informers](../../internal/database/informers/) list and watch stored
objects. An operation’s `ExternalID` identifies its ARM target. Its `InternalID`
([`metadataapi.InternalID`](../../arohcp-cosmos-client/api/metadataapi/types_internalid.go#L52))
is set to the cluster’s Cluster Service ID for credential revocation. Cluster,
node-pool and external-auth CRUD and credential requests leave this field empty.
The [operation constructor](../../arohcp-cosmos-client/storage/cosmosstorageutils/types_operation.go#L41)
accepts that type directly, and the [OCM adapter](../../internal/ocm/internalid.go#L77)
uses the same type through an alias.

Subscriptions, ARM resources, operations and provider documents all use the
[Resources client](../../arohcp-cosmos-client/storage/corecosmosstorage/database.go);
`Subscriptions()` is a typed CRUD accessor, not a separate Cosmos container.
Billing documents use Billing, Fleet documents use Fleet, and Kubernetes desire
documents use the container recorded on their management cluster.
[DeploymentStackDesire](../../arohcp-cosmos-client/api/azureresourcesapi/types_deployment_stack_desire.go)
documents use the separate [AzureResources container](../../arohcp-cosmos-client/storage/azureresourcescosmosstorage/client.go),
partitioned by subscription and currently scoped under Cluster parents. A stack
desire is neither an ARM resource document nor a kube-applier desire. Publishing
provider state in Resources and a stack desire in AzureResources uses separate
writes; there is no cross-container transaction. These client constructors
create SDK handles; they do not provision the Cosmos containers.

The [shared CRUD helpers](../../arohcp-cosmos-client/storage/cosmosstorageutils/crud_helpers.go)
require a zero `InstanceVersion` on create, and a nonempty ETag plus nonzero
`InstanceVersion` on replace; replacements increment the version and use
`IfMatchEtag`. Transactional replacements additionally require the object's
partition key to match the batch. Generic resource deletion is an ETag-protected
soft delete with a 30-second TTL, not an immediate physical removal; ordinary
GET/list paths hide the tombstone. These storage semantics do not execute a
Kubernetes Delete intent.

The shared `PrepareForCreate` and `PrepareForReplace` helpers also derive
`CosmosMetadata.ParentResourceID` (a `*azcorearm.ResourceID`) from the resource
ID's parent on every successful preparation. The parent is lower-cased before it
is re-parsed, so stored resource names and the provider namespace are lower-cased
while the Azure SDK keeps reserved segment keywords such as `resourceGroups`
canonical. A nil resource ID, a nil parent, or a subscription-level resource
(whose parent is the SDK root sentinel with an empty string form) clears the
field to nil, and any stale value is always reset first; a nil field is omitted
from JSON. Legacy documents may omit it; it is populated when they are next
written through these helpers. This metadata does not change controller
dependencies or the resource lifecycle diagrams.

## Cosmos snapshots from informer lists

Sources: [shared list/watch](../../internal/database/informers/informerutils/changefeed_list_watch.go),
[per-item snapshot logging](../../internal/database/informers/informerutils/snapshot.go#L68-L101), and
[polling informers](../../internal/database/informers/coreinformers/informers.go).

Initial lists and relists attempt a snapshot for each returned object, including
unchanged objects. The Resources, Fleet, AzureResources and kube-applier change
feeds also log snapshots as documents change. Billing and management-cluster-content polling lists
also emit snapshots. Logging reuses the objects already read by the informer and
makes no additional Cosmos queries. The backend [CSStateDump](#csstatedump)
logs Cluster Service state on cluster reconciliation. The [admin dump routes](#other-admin-writes-and-external-actions)
read Cosmos on request.

Snapshots retain `snapshotType=cosmos`, `currentResourceID`, `objectMetadata`, and
`content`, plus the inherited context fields and per-item `subscription_id`,
`resource_group`, `resource_id`, `resource_type`, `resource_name`, `hcp_cluster_name`,
and `cluster_id` where applicable. Operations derive their cluster and resource group
from `ExternalID`; kube-applier desires carry `managementCluster`. List snapshots
use the Cosmos document envelope already used by change-feed snapshots; billing
keeps its billing document shape. For typed documents, the snapshot redactor masks
`systemData.createdBy` and `systemData.lastModifiedBy`. It recognizes a core/v1
Secret by its desire target or embedded manifest and sanitizes both the desired
apply content and the observed content when present.
It also removes condition messages from the diagnostic copy, including when a
Delete intent has cleared the manifest. Redaction changes neither the stored
desire nor the object delivered to informer consumers.
[Document redaction](../../arohcp-cosmos-client/storage/cosmosstorageutils/redact.go#L38-L150) ·
[Secret content and condition tests](../../arohcp-cosmos-client/storage/cosmosstorageutils/redact_test.go#L158-L213)

If redaction fails, the list logger omits that item's snapshot and continues the
list. The change-feed watcher reports the error and uses nil log content while
its normal event processing continues. Unit tests supply the shared dump helper with both management-cluster inventory
and kube-applier clients. In that configuration it redacts each desire before
logging, skips an unreadable record and includes the error in its result.
The admin Cosmos dump route is the helper’s only production caller and passes
nil for both clients.
[List logging](../../internal/database/informers/informerutils/snapshot.go#L78-L101) ·
[Change-feed delivery](../../internal/database/informers/informerutils/changefeed_list_watch.go#L460-L501) ·
[Per-cluster dump](../../internal/serverutils/dump_data.go#L141-L202) ·
[Dump test](../../internal/serverutils/dump_kube_applier_test.go#L40-L80) ·
[Admin handler](../../admin/server/handlers/cosmosdump/dump_cosmos.go#L35-L50)

Snapshot cadence follows the informer relist base durations: typically 30 minutes
for Resources, AzureResources and kube-applier, 2 minutes for Fleet, and 30 seconds for billing and
management-cluster contents, with change-feed updates between relists. Both
change-feed and polling watches add fresh one-sided jitter of up to 30% to each
expiry (for example, a 30-minute base expires in 30–39 minutes). Expiry requests a
relist; these timers are not a maximum cache-age guarantee.
Informer resyncs that replay the cache do not produce additional snapshots.

Emission is distinct from ingestion. With Kusto forwarding enabled, the checked-in
[arobit forwarder](../../observability/arobit/deploy/templates/forwarder-configmap.yaml)
routes frontend, backend and Fleet Cosmos snapshots to `cosmosResourceSnapshots`
in its configured service-logs database (`ServiceLogs` by default). Fleet also
retains its ordinary log copy. The forwarder drops kube-applier records carrying
`snapshotType=cosmos` or `snapshotType=kubernetes`; a snapshot emitted by that
process therefore does not imply a record in either snapshot table.

The [Kusto deployment](../../dev-infrastructure/modules/logs/kusto/main.bicep)
also declares the consolidated `AllAroHcpLogs` database, its `rawLogs` landing
table, typed routing tables and compatibility views. Its
[Cosmos routing policy](../../dev-infrastructure/modules/logs/kusto/tablesv2/routing/cosmosResourceSnapshots.kql)
selects `log.snapshotType=cosmos`, excludes kube-applier containers and projects
`log.objectMetadata` plus `log.content` into `tab_cosmosResourceSnapshots` through
a non-transactional update policy. The
[compatibility view](../../dev-infrastructure/modules/logs/kusto/tablesv2/views/cosmosResourceSnapshots.kql)
unions that table with `ServiceLogs.cosmosResourceSnapshots`. These deployment-schema
definitions do not switch the checked-in forwarder to `rawLogs`, prove live
ingestion, or add a controller or lifecycle completion gate.

## Request Unit (RU) attribution

Sources: [Cosmos metrics policy](../../arohcp-cosmos-client/storage/cosmosmetrics/policy.go),
[client wiring](../../arohcp-cosmos-client/storage/cosmosclient/database.go), and
[informer attribution](../../internal/database/informers/informerutils/context.go).

Clients constructed through `cosmosclient.NewCosmosDatabaseClient` record two
shared, process-wide counters through the same per-retry pipeline policy:

- `cosmos_request_units_total` sums the `x-ms-request-charge` response header
  once per HTTP attempt, including charged failures, query pages, and idle
  changefeed responses. Missing, malformed, negative, or non-finite charges
  are ignored, so this measures reported RUs, not request count.
- `cosmos_requests_total` counts every HTTP attempt that received a response,
  including a `429` with an absent, zero or positive charge. For example, two
  `429` responses charged 1.25 and 1.5 RUs add two requests and 2.75 RUs under
  the `429` label. A subsequent successful retry counts under its own status.
  [Per-attempt policy](../../arohcp-cosmos-client/storage/cosmosmetrics/policy.go#L70-L90) · [Retry example](../../arohcp-cosmos-client/storage/cosmosmetrics/policy_test.go#L223-L280)

Neither instruments Azure token acquisition in the credential pipeline. Cosmos
reads/writes for customer admin-credential operations are still counted like
other Cosmos requests. Both share the same labels:

| Label | Meaning |
|-------|---------|
| `source_kind` | `controller`, `informer`, or `unattributed` |
| `source` | Explicit informer name, otherwise the existing controller context name, otherwise `unknown` |
| `cosmosdb_container` | Actual Cosmos container name, preserving casing; `unknown` when the request has no identifiable container |
| `operation` | `read`, `create`, `upsert`, `replace`, `patch`, `delete`, `query`, `query_plan`, `batch`, `change_feed`, `feed_ranges`, `metadata`, or `unknown` |
| `status_code` | HTTP response status, including failures and `304` |

Cosmos requests made by an informer’s List/Watch operations are attributed to that
informer, even if the context also contains a controller name. The informer wrapper
and service logger use the [shared context keys](../../arohcp-cosmos-client/utils/context.go).
The [label selector](../../arohcp-cosmos-client/storage/cosmosmetrics/labels.go#L35)
reads the nonempty informer name first, then the nonempty controller name.
The [cross-package test](../../internal/database/informers/informerutils/context_test.go#L28)
checks that the wrapper and client can read each other’s names. Initial lists,
relists, query pages, and asynchronous feed polls belong to the informer, not
to each consuming controller. `ActiveOperations` and `AllOperations` have separate
identities. Looking up a cached request, revocation, Cluster or NodePool to decide
whether work is needed issues no Cosmos request. The [scoped read publishers](#createclusterscopedreaddesires--createnodepoolscopedreaddesires)
can still write desires, and the [credential controllers](#backend-system-admin-credentials)
can still replace or delete domain documents. Controller CRUD, including the watching
wrapper’s child `Controller` status write, retains the controller’s context.

Background SDK requests without an informer or controller identity land in
`unattributed` / `unknown`, as do other callers without identity. Their RU share
depends on the workload; the instrumentation does not establish that it is small.
Requests whose responses
never reach the client cannot contribute to either counter; compare with Cosmos
platform metrics when investigating discrepancies.

The frontend, backend, Fleet and kube-applier expose the process counters at
`/metrics`. Admin registers the same collectors in its private registry. On a
successful scrape, the Prometheus handler negotiates the format from `Accept`
and compression from `Accept-Encoding`, and lists both headers in `Vary`.
Each representation reports the request counts and RU charges already recorded
by the Cosmos client policy.
[Frontend route](../../frontend/pkg/frontend/routes.go#L527-L531) ·
[Backend handler](../../backend/pkg/app/backend.go#L382-L389) ·
[Fleet handler](../../fleet/pkg/manager/manager.go#L107-L113) ·
[Kube-applier handler](../../kube-applier/pkg/app/kube_applier.go#L86-L92) ·
[Admin registry](../../admin/server/cmd/server/options.go#L263-L273) and [handler](../../admin/server/server/admin.go#L198-L199) ·
[Scrape negotiation](../../vendor/github.com/prometheus/client_golang/prometheus/promhttp/http.go#L319-L351) ·
[Counter registration test](../../arohcp-cosmos-client/storage/cosmosmetrics/policy_test.go#L804-L843)

Average RU/s by source, deduplicating HA scrapes before summing targets:

```promql
sum by (source_kind, source) (
  max without (prometheus_replica) (
    rate(cosmos_request_units_total[5m])
  )
)
```

Rate of `429` responses by source — a request count, not RU cost:

```promql
sum by (source_kind, source) (
  max without (prometheus_replica) (
    rate(cosmos_requests_total{status_code="429"}[5m])
  )
)
```

### RU rate limiting and storage construction

The backend derives storage consumer names from its controller launch registry,
using the registry's lowercase keys for RU budgets. The metrics controllers, Azure SKU cache and alert-episode cache are [excluded from storage allocation](../../backend/pkg/app/storage_controller_names.go#L38-L44). Each remaining controller receives
a copy of the shared context with its own Resources, Billing, Fleet, AzureResources, and
kube-applier clients. Shared informer clients are constructed separately.

Each container storage constructor (`NewResourcesDBClient`, `NewBillingDBClient`,
`NewFleetDBClient`, `NewAzureResourcesDBClient`, and `NewKubeApplierDBClient`) requires a
[`cosmosratelimit.TokenBucket`](../../arohcp-cosmos-client/storage/cosmosratelimit/bucket.go)
and creates its own Cosmos client and HTTP pipeline. The shared
[`NewCosmosDatabaseClient`](../../arohcp-cosmos-client/storage/cosmosclient/database.go)
helper installs metrics and a policy bound directly to that bucket. Connection
options can be reused; constructed database clients are not passed between
container interfaces. `NewKubeApplierDBClients` retains the connection options and a bucket provider.
Once Fleet resolves a management cluster's actual container name and registered
`Status.KubeApplierCosmosContainerMaxScale`, the registry asks the provider for
that container's bucket and constructs its client. It caches
those clients for subsequent lookups.

The per-MC registry checks its cache before consulting Fleet: after constructing
a client for a lower-cased management-cluster resource ID, later lookups do not
re-read its container name or maximum throughput, or notice removal from the lister. The
[`For` lookup](../../arohcp-cosmos-client/storage/kubeappliercosmosstorage/kube_applier_client.go)
returns `(nil, nil)` only for a nil resource ID or an unmatched management cluster.
Lister failures, an existing cluster with an empty container name, budget resolution
failures and client construction failures return errors; failed clients are not
cached. This is client discovery, not proof that a management cluster or its Cosmos
container is ready.

Callers distinguish absent registration from operational failure. Desire producers,
certificate delivery, backup reconciliation, credential cleanup, and Fleet read-desire
creation return lookup errors before using the client; a nil client still defers
their work. [Cluster child cleanup](../../backend/pkg/controllers/cluster/deletion/cluster_child_resources_cleanup_controller.go)
and [node-pool child cleanup](../../backend/pkg/controllers/nodepool/deletion/node_pool_child_resources_cleanup_controller.go)
retain their nil-client fallback, but lookup errors stop that pass rather than
permitting provider removal. Final resource deletion waits while the client is nil when
placement is known and returns lookup errors. The
[union informer factory](../../internal/database/unioninformers/kubeapplier/factory.go)
propagates lookup errors; its controller retries both errors and nil informers.
The [migration resolver](../../backend/pkg/controllers/cosmosmigration/cosmos_migration.go)
also distinguishes missing provider/placement/registration from failure: a resolution
error is accumulated and skips the rest of that cluster's nested migration, rather
than being treated as an absent kube-applier container. The
[orphan sweep](../../backend/pkg/controllers/mismatch/delete_orphaned_cosmos.go) and
[data dump](../../internal/serverutils/dump_data.go) accumulate resolution errors
while continuing with other management clusters. None of these outcomes proves
the absence of Kubernetes resources.

The bucket starts full and refills continuously up to capacity. Requests may
start while its RU balance is **at least zero**. After each HTTP attempt, the
[`cosmosratelimit` policy](../../arohcp-cosmos-client/storage/cosmosratelimit/policy.go)
subtracts the response's `x-ms-request-charge`, including fractional charges and
charged failures. Negative balances hold subsequent requests until refill repays
the debt. A charge larger than capacity is retained in full. Invalid charges are
ignored using the same rules as metrics. In-flight requests can overshoot the
budget because their actual costs are only known on completion.

All requests through a container client use its bucket: CRUDs, nested clients,
transaction execution, global queries, change feeds, individual pages, and SDK
retries. No token bucket is carried in context. Context still supplies cancellation,
logging, and source attribution. Canceled waits return the context error without
dispatching. Blocked calls log the bucket name, RU balance, refill rate, and an
estimated wait on every wait iteration; later in-flight charges can extend that
estimate and produce another log. Wait metrics count the entire blocked call
once. A transaction pays the batch's reported RU charge once per HTTP attempt,
independently of its step count.

[CRUD layers](../../arohcp-cosmos-client/storage/cosmosstorageutils/crud_layer.go)
remain available for `ResourceCRUD` and `ValidatingResourceCRUD`; a bucket can
provide an optional earlier admission check. `List` remains lazy and uses the
`Items` context when iterated. The
[`transaction layer`](../../arohcp-cosmos-client/storage/cosmosstorageutils/transaction_layer.go)
applies a layer to `Execute` while preserving step assembly, callbacks, options,
and results. Charge accounting always belongs to the bucket bound to the client.

The [AzureResources informer](../../internal/database/informers/azureresourcesinformers/informers.go#L31-L49)
uses a 30-minute relist base and a one-hour cache resync. It supplies
`DeploymentStackDesires` as the [informer name on List and Watch requests](../../internal/database/informers/informerutils/list_watch.go#L43-L54),
so RU metrics carry `source=DeploymentStackDesires`. The database client [opens](../../arohcp-cosmos-client/storage/azureresourcescosmosstorage/client.go#L79-L87)
the [AzureResources container](../../arohcp-cosmos-client/storage/azureresourcescosmosstorage/client.go#L31).
Snapshot logs use `azureResources` for [objectMetadata.cosmosContainer](../../internal/database/informers/informerutils/changefeed_list_watch.go#L78-L89).
[Backend startup context](../../backend/pkg/app/controller_context.go) constructs its client through
the unlimited backend-informer storage consumer; controller-scoped writes retain
their own budgets and controller attribution. Its `RunWithContext` is an informer
runner, not another concrete business controller. Cache tracking adds each
requested DeploymentStackDesire informer barrier to the constructor wrapper.

### Per-controller and per-container RU budgets

[`BackendOptions.StorageFactory`](../../backend/pkg/app/cosmos_wiring.go) requires a
controller name for every Resources, Billing, Fleet, AzureResources, or kube-applier client lookup.
It owns a separate `ControllerRateLimits` instance for each physical Cosmos
container and passes the corresponding controller's bucket to each container
constructor. Repeated lookups return the same clients and buckets. CRUDs,
transactions, and workers share debt only when both their controller and container
match. Different containers, including different management clusters' kube-applier
containers, have independent allocations and debt.

The factory initializes Resources, Billing, Fleet, and AzureResources clients for the
[registered storage consumers](../../backend/pkg/app/storage_controller_names.go)
before startup. Shared backend, AzureResources, Fleet, and union kube-applier informers use
unlimited buckets for their lists, change-feed polls, and Fleet discovery reads.
These informer clients retain request metrics but do not reserve a controller
budget share or wait for RU refill. [AcceptControlPlaneMinorVersion](#acceptcontrolplaneminorversion) receives a normal controller share for its Resources replacement and wrapper status write. Its Cluster, provider, rollout and HostedCluster observations come from informer caches. [HostedClusterReleaseImagesManagement](#hostedclusterreleaseimagesmanagement) participates as a storage consumer. Its provider replacement uses the controller’s Resources client, while cached cluster, Fleet rollout and union desire lookups use data populated by informer requests. The Cincinnati lookup is outside Cosmos attribution.
Only limited consumers count toward the
per-controller allocation; FPA-only and mock-FPA-only controllers are included only when enabled.
Each MC container's limiter set is created lazily and cached when its name is
resolved through Fleet. Fleet lookups themselves use the controller's Fleet bucket.

The [backend startup](../../backend/cmd/root.go) requires
`--cosmos-account-resource-id`, not a supplied database name or endpoint.
[ARM discovery](../../backend/cmd/cosmos_discovery.go), using the backend's
[default Azure credential](../../backend/cmd/backend_identity.go) and configured
cloud, validates the returned account identity and HTTPS document endpoint, then
requires a SQL database whose name exactly matches the account name. Account and
database discovery share a one-minute timeout. Each container-throughput read has
its own one-minute timeout. [Storage-option discovery](../../backend/cmd/cosmos.go)
reads Resources, Billing, Fleet and AzureResources sequentially, requiring positive finite RU/s.
Autoscale uses its configured maximum; manual throughput uses provisioned RU/s.
Missing or invalid throughput fails startup rather than falling back to a constant.
These ARM GETs observe account configuration. The backend labels the account,
database and throughput lookups with `arm_call_origin=cosmos_startup_discovery`.
[Discovery context](../../backend/cmd/root.go#L573-L585)

For backend clients built with [ARM client options](../../backend/pkg/azure/config/azure_cloud_environment.go#L140-L146),
each HTTP attempt that receives a 429 emits `arm_request_throttled` when the request
context carries a logger. Two throttled attempts followed by a successful retry
produce two events. [Controller workers](../../internal/controllerutils/generic_watching_controller.go#L143-L146)
supply the [lowercase controller name](../../arohcp-cosmos-client/utils/context.go#L159-L162)
through the request logger. The [policy](../../internal/azsdk/arm_throttling.go#L30-L49)
returns the SDK response and error to the caller. These events count throttled
ARM attempts independently of Cosmos request charges and controller outcomes.
The [service-managed identity builder](../../backend/pkg/app/fpa_wiring.go#L69-L75)
passes separate options for [credential acquisition and ARM resource calls](../../backend/pkg/azure/client/smi_client_builder.go#L122-L137).
[Backend ARM throttling diagnostics](../ops/arm-throttling.md)

The [Cosmos deployment module](../../dev-infrastructure/modules/rp-cosmos.bicep)
grants the backend identity Reader at the account scope for discovery, separately
from Cosmos data-plane access. [Backend deployment](../../backend/deploy/templates/backend.deployment.yaml)
supplies the account resource ID; [kube-applier deployment](../../kube-applier/deploy/templates/deployment.yaml)
supplies its configured container maximum. Neither deployment input is a live
throughput observation by kube-applier.

`BackendStorageFactoryOptions` retains fixed utilization fractions while the
container maxima come from discovery or registration:

| Container | Maximum/provisioned RU/s source | Backend share | Kube-applier binary share |
|---|---:|---:|---:|
| Resources | ARM container throughput | 80% | — |
| Billing | ARM container throughput | 80% | — |
| Fleet | ARM container throughput | 80% | — |
| AzureResources | ARM container throughput | 80% | — |
| Each kube-applier MC container | Backend: Fleet registration; binary: required `--cosmos-container-max-scale` | 30% | 50% |

For the backend, each container's share is divided by the number of registered
limited storage consumers. Both bucket capacity (RUs) and refill rate (RU/s) equal
that per-controller allocation, allowing one second of burst capacity. The
kube-applier binary shares its bucket across its controllers and informers.
The 30% and 50% limited shares together leave 20% headroom for unrestricted informer
and other traffic; no additional 80% factor is applied to those shares.
The [kube-applier flag](../../kube-applier/cmd/root.go) must be positive and supplies
the maximum, not a utilization override. The backend's first limited lookup of
an MC container likewise rejects nonpositive registered maxima and requests
management-cluster re-registration. Unlimited informer/Fleet/admin providers do
not enforce that budget gate. Successfully constructed clients and per-container
budgets are process-lifetime snapshots; registration changes do not refresh them
or reset accumulated debt. There is no periodic ARM-throughput refresh.

The backend reduces orphaned Cosmos, orphaned billing, placement pending, orphaned
managed resource group, revoked credential garbage collection, and
[rollout retirement](#controlplaneversionrolloutretirement) budgets to 10%
of a normal controller's share in **each** container. All six overrides come from
`BackendCleanupControllerFractions`. Customer deletion controllers
retain normal shares. Unused shares are not redistributed. Use controller name
constants for lookups and metric identity. Invalid names, duplicate registrations,
unknown fraction overrides, and invalid rates are rejected at construction.
Looking up an unregistered controller name panics as a wiring error.

These are process-local budgets, so additional active processes can multiply the
allocation. Frontend, Fleet, and admin currently pass explicit unlimited buckets,
preserving their existing throughput behavior while emitting request metrics.
Controller field ownership is unchanged by this wiring. Limited backend clients
cannot perform desire work until a positive registered maximum can be resolved;
the existing lookup-error retry and deletion-blocking paths described above apply.

### Limiter metrics

[Limiter metrics](../../arohcp-cosmos-client/storage/cosmosratelimit/metrics.go)
use exactly the same base labels and source precedence as `cosmosmetrics`:
`source_kind`, `source`, `cosmosdb_container`, `operation`, and `status_code`.
Informer identity takes precedence over controller identity. Wait metrics have
`status_code="unknown"` because no response exists yet. Optional early CRUD or
transaction waits also have unknown container and operation labels. HTTP policy
waits classify the pending request's container and operation.

| Metric | Meaning |
|---|---|
| `cosmos_rate_limiter_requests_total` | HTTP attempts dispatched, counted by outcome after completion; includes retries and unlimited clients. A transport failure has unknown status. |
| `cosmos_rate_limiter_waits_total` | Calls that begin waiting for a bucket, including subsequently canceled waits; rechecking or extending the same wait does not count again. |
| `cosmos_rate_limiter_waiting_requests` | Calls currently blocked on a bucket; returns to zero after admission or cancellation. |
| `cosmos_rate_limiter_wait_duration_seconds` | Histogram of time spent waiting, including canceled waits; excludes network time and calls that never waited. |

Metrics are exposed through the services' metrics endpoints, including the admin
server's private registry. A canceled wait increments waiting metrics but does not
count as a dispatched HTTP attempt. Local budget waits are separate from Cosmos
HTTP 429 responses.

Request rate by controller:

```promql
sum by (source) (
  max without (prometheus_replica) (
    rate(cosmos_rate_limiter_requests_total{source_kind="controller"}[5m])
  )
)
```

An alert expression identifying controllers that started waiting in the last five
minutes (choose the duration and threshold to match the controller's latency needs):

```promql
sum by (source) (
  max without (prometheus_replica) (
    increase(cosmos_rate_limiter_waits_total{source_kind="controller"}[5m])
  )
) > 0
```

To detect controllers currently blocked, including a single long wait:

```promql
sum by (source) (
  max without (prometheus_replica) (
    cosmos_rate_limiter_waiting_requests{source_kind="controller"}
  )
) > 0
```

---

## 1. Frontend Endpoint Writes

Request-body merging and response helpers live under
[coreapihelpers](../../arohcp-cosmos-client/apihelpers/coreapihelpers/); resource-ID and Cosmos
metadata helpers live under [metadataapihelpers](../../arohcp-cosmos-client/apihelpers/metadataapihelpers/),
[fleetapihelpers](../../arohcp-cosmos-client/apihelpers/fleetapihelpers/) and
[kubeapplierapihelpers](../../arohcp-cosmos-client/apihelpers/kubeapplierapihelpers/).

The frontend records the ARM target, operation ID, request type, tenant and start time on explicit asynchronous operations. Backend operation controllers persist reconciliation results. A later frontend delete or credential revocation can also cancel active operations. [OperationPhaseMetrics](#operationphasemetrics) selects a representative operation for each target and request type. [OperationLifecycleMetrics](#operationlifecyclemetrics) counts eligible operation documents individually, including credential requests and revocations. Both observe stored state after the write. [Operation constructor](../../arohcp-cosmos-client/storage/cosmosstorageutils/types_operation.go#L41)

### Admission Caches and Startup

The frontend owns exactly four read-only, in-memory admission caches backed by the
**Resources** container: `Clusters` (`Cluster`), `NodePools` (`NodePool`),
`ServiceProviderClusters` (`ServiceProviderCluster`, SPC) and
`ServiceProviderNodePools` (`ServiceProviderNodePool`, SPNP).
[Command wiring](../../frontend/cmd/cmd.go) constructs the
[`FrontendInformers` bundle](../../internal/database/informers/coreinformers/frontend.go),
not the backend informer bundle. Its [core informers](../../internal/database/informers/coreinformers/informers.go)
use initial global lists, Cosmos changefeed
updates and periodic relists (30-minute base with up to 30% additive expiry jitter);
the one-hour informer resync is
not a live database refresh. Cluster subscription lookup uses a lower-cased
subscription index across resource groups; node-pool inventory uses the owning
cluster index. Cached objects are read-only inputs, not mutation targets.

[`Frontend.Run`](../../frontend/pkg/frontend/frontend.go) starts the informer bundle and
the metrics server, then waits for the bundle's aggregate `HasSynced` (**all four** caches) through
`cache.WaitForNamedCacheSyncWithContext` before serving the API. Aborted warmup
returns an error without serving API requests; shutdown cancels and joins the
informer/server goroutines and closes listeners, including an unserved API listener.

| Admission consumer | Cached inputs | Live inputs / effects retained |
|---|---|---|
| Cluster PUT create and deployment preflight | `newClusterAdmissionContext` lists clusters in the request subscription, then node pools under those cached clusters. [Collision checks](../../internal/admission/admit_cluster.go) use these inventories for managed-resource-group name, subnet and NSG reuse. | Cluster PUT reads the target to determine whether it exists. Preflight uses the subscription from request context and validates proposed resources without reading or persisting the cluster target. |
| Cluster PUT/PATCH update | The same [context builder](../../frontend/pkg/frontend/cluster.go) gets SPC and lists the cluster's node pools, pairing every cached pool, including deleting pools, with its cached SPNP for version-skew admission. | Subscription and target-cluster reads remain live; the resource/operation transaction is unchanged. |
| Node-pool PUT create | [Node-pool admission setup](../../frontend/pkg/frontend/node_pool.go) gets the parent SPC for control-plane version state; no SPNP is required for create. | Subscription, parent-cluster and target-existence reads remain live; the resource/operation transaction is unchanged. |
| Node-pool PUT/PATCH update | The same node-pool context builder gets the parent SPC and target SPNP for version validation, and the cluster's node-pool inventory for the [best-effort zero-worker admission gate](../../internal/admission/admit_nodepool.go) | Subscription, parent-cluster and target-node-pool reads remain live; the resource/operation transaction is unchanged. |
| Explicit node-pool DELETE | [DeleteNodePool](../../frontend/pkg/frontend/node_pool.go) lists sibling pools for the [best-effort last-pool check](../../internal/admission/admit_nodepool.go), requiring another pool without deletion intent unless the target already has a deletion timestamp. | The target node pool and provisioning-state conflict checks remain live and run before admission; target `Deleting` still returns 409. The delete transaction is unchanged. |


All SPC/SPNP reads for admission come from the caches. Admission setup does not
call GetOrCreate, create provider documents, or fall back to a live parent-resource
read on a cache miss. A missing required SPC/SPNP fails setup with a contextual
internal error (HTTP 500), not an ARM target NotFound (HTTP 404); the diagnostic
identifies the dependency and admission context. The backend initializes these documents through
[CreateServiceProviderCluster](#createserviceprovidercluster) and
[CreateServiceProviderNodePool](#createserviceprovidernodepool). The real-FPA
[deny-assignment reconciler](../../backend/pkg/controllers/cluster/denyassignments/deny_assignment_controller.go#L200) and the admin
[desired-size handler](../../admin/server/handlers/hcp/desiredcontrolplanesize.go#L71) can also initialize the cluster singleton.

Cluster-update admission includes cached node pools whose
`ServiceProviderProperties.DeletionTimestamp` is non-nil: deletion intent does not
mean the pool is gone, so its version still constrains admission.
Any cached pool with missing SPNP is an error, even if its parent
node-pool resource has already disappeared from Cosmos.

These inputs are **best effort and eventually consistent**, not uniqueness
locks or a consistent snapshot across the four caches and direct resource reads.
Initial sync prevents admission against cold caches; it imposes **no ongoing
freshness limit** or request-time freshness gate. Cache lag and concurrent requests
can miss conflicts or temporarily reject valid requests. All other frontend reads
remain live, including ordinary GET/LIST responses, subscriptions, target-resource
and existence checks, operations, credentials (including SPC reads outside admission), and
cluster/subscription cascade-deletion inventories. The frontend still obtains
management-cluster observations only through backend-mirrored service-provider
state, never through management-cluster or kube-applier access.

The integration-test [cache convergence helper](../../test-integration/utils/integrationutils/frontend_cache.go)
compares membership, versions and serialized content in all four frontend caches
against global database lists. Production request handling uses the informer cache.

### Why management-cluster state is mirrored onto ServiceProviderCluster

The frontend and admission have no management-cluster or kube-applier access.
[ActualHostedCluster](#actualhostedcluster) and
[ControlPlaneActiveVersions](#controlplaneactiveversions) mirror observed
HostedCluster fields into the Resources service-provider document. The frontend
loads that document into admission context; [admission](../../internal/admission/admit_cluster.go)
uses the mirrored observations, not `Spec.DesiredHostedCluster` as proof that
configuration exists. A missing observation fails safety-critical admission closed;
a retained observation can lag reality while Kubernetes reads fail.

### Read-Only Create Fields

Sources: [cluster](../../frontend/pkg/frontend/cluster.go),
[node pool](../../frontend/pkg/frontend/node_pool.go),
[external auth](../../frontend/pkg/frontend/external_auth.go), and
[deployment preflight](../../frontend/pkg/frontend/frontend.go).

For cluster, node-pool and external-auth creates in every supported API version,
the frontend calls `ClearReadOnlyFields()` after successful JSON unmarshaling and
before `ConvertToInternal(nil)`. Supplied `readOnly` fields are discarded rather
than converted or persisted: resource `id`, `type`, `systemData`, provisioning
state, status/conditions where exposed, cluster API/console/issuer URLs and DNS
`baseDomain`, and managed-identity principal/tenant IDs and user-assigned identity
client/principal IDs. `name` is retained for the existing request-path mismatch
check; persisted resource identity still comes from the request path. JSON decode
errors retain their existing handling; clearing does not bypass unmarshaling.

Deployment preflight applies the same clearing before conversion for all three
resource types. It retains `name` for resource routing and restores `type` from
the preflight envelope before validation; it does not persist resources.

Writable customer inputs and their defaulting/validation are unchanged, including
DNS `baseDomainPrefix`, external-auth issuer URL/client IDs, and managed-identity
type/resource-ID selections. The frontend still generates resource metadata,
operation records, active-operation references and initial `Accepted` provisioning
state. Backend controllers remain authoritative for observed endpoints, resolved
identity values and status. This is preventive create-input handling, not a repair
or migration of existing Cosmos documents; PUT-update/PATCH read-only preservation
is unchanged.

### Operator identity role-set discovery

These location-scoped GET routes expose identity requirements, not installed
identities or confirmed Azure role assignments. [Routing and advertised read
operation](../../frontend/pkg/frontend/routes.go) bind both to the normal resource
middleware; they are not cluster lifecycle actions or additional controllers.

| Method / path | Handler and result |
|---|---|
| `GET /subscriptions/{subscriptionId}/providers/Microsoft.RedHatOpenShift/locations/{location}/hcpOperatorIdentityRoleSets` | [ArmResourceListOperatorIdentityRoleSets](../../frontend/pkg/frontend/frontend.go): HTTP 200 with one response value per distinct catalog major.minor version. |
| `GET /subscriptions/{subscriptionId}/providers/Microsoft.RedHatOpenShift/locations/{location}/hcpOperatorIdentityRoleSets/{operatorIdentityRoleSetName}` | [GetOperatorIdentityRoleSet](../../frontend/pkg/frontend/frontend.go): HTTP 200 for an exact available major.minor name; invalid syntax or an unavailable name returns 404. |

Both require a registered `api-version` through [API-version middleware](../../frontend/pkg/frontend/middleware_validateapi.go)
and a live Resources subscription read through [subscription middleware](../../frontend/pkg/frontend/middleware_validatesubscription.go).
Registered, Warned and Suspended subscriptions allow these GETs; absent,
Unregistered or Deleted subscriptions are rejected. Neither handler reads a
cluster/provider document or has an ETag/transactional write precondition.
The location and subscription form response IDs; they do not filter the
[Cluster Service versions query](../../internal/ocm/client.go). The handlers do
not use a customer cluster's selected version, feature enablement or placement.

List consumes the [paged CS iterator](../../internal/ocm/iterators.go), converts
catalog IDs with [GetMinorOpenShiftVersion](../../arohcp-cosmos-client/api/metadataapi/utils.go)
(removes the first `openshift-v` occurrence, parses semver, returns major.minor),
and deduplicates minor versions in encounter order. A malformed catalog ID or
iterator error aborts the list; success returns one accumulated response with no
next link. Get first parses the requested name tolerantly, but then requires an
exact string match to a catalog major.minor: accepting semver syntax alone does
not make a patch-version name available. Get skips malformed catalog IDs, stops
at the first match and checks the iterator error before responding.

[marshalClusterScopedIdentitiesConfig](../../frontend/pkg/frontend/frontend.go)
projects the [startup-selected identity configuration](../../frontend/cmd/cmd.go),
not a live Azure role lookup. Control-plane and data-plane operators are filtered
by [inclusive version bounds](../../internal/azure/cluster_scoped_identities_config.go)
against the requested minor version with patch zero; prerelease/build metadata is
excluded from the bounds comparison. Operator array order is not guaranteed
because the configuration uses maps. Each operator has its configured name,
`required` (defaults to `Always`, or `OnEnablement` for that configured requirement),
and role definitions with descriptive name/resource ID; nil definitions or nil
resource IDs are omitted. `OnEnablement` reports a requirement, not whether a
feature is enabled on any cluster.

For the disk CSI, file CSI and image registry data-plane identities, DEV and public
discovery return the same three role definition IDs from the Go catalog. The
frontend filters the selected catalog by version and returns its IDs. The backend
looks up each requested operator in its selected catalog, resolves the principal
and creates missing assignments at managed-resource-group scope. A new assignment
stays pending until a later Azure GET confirms it.
[Catalog entries](../../internal/azure/cluster_scoped_identities_config.go#L608-L744) · [Discovery response](../../frontend/pkg/frontend/frontend.go#L1431-L1455) · [Assignment lookup](../../backend/pkg/controllers/cluster/roleassignments/role_assignments_controller.go#L473-L486) · [Pending and confirmed assignments](../../backend/pkg/controllers/cluster/roleassignments/role_assignments_controller.go#L305-L401)

The DEV deployment selects the dev role set for the frontend, backend and Cluster
Service. The Cluster Service chart independently supplies the same data-plane
role IDs in its mounted operator-identity ConfigMap.
[DEV settings](../../config/config.yaml#L1421-L1461) · [Cluster Service role sets](../../cluster-service/values.yaml#L223-L301) · [Data-plane projection](../../cluster-service/deploy/templates/azure-operators-managed-identities-config.configmap.yaml#L82-L116) · [Cluster Service argument](../../cluster-service/deploy/templates/deployment.yaml#L228)

The manual DEV operator-role deployment creates a definition for each configured
role name using `guid(role.roleName)`. Its assignable scopes include the deployment
subscription and the subscriptions listed in `.ci.dev.e2eSubscriptions`. The disk
role reads VMs and scale-set VMs, the file role can list storage account keys, and
the registry role can request a delegation key and read, write, add, move and
delete blobs. The mock-identity deployment also defines subscription-local roles
with these permissions, using the subscription ID in each definition's GUID and
display name. Neither template grants these three roles to principals.
[DEV role inputs](../../dev-infrastructure/configurations/dev-operator-roles.tmpl.bicepparam#L203-L242) · [Definition scopes](../../dev-infrastructure/templates/dev-operator-roles.bicep#L11-L35) · [Manual deployment](../ci/dev-mock-identities.md#adding-a-dev-custom-role-for-an-operator-identity) · [Mock-identity module calls](../../dev-infrastructure/templates/mock-identity-rbac.bicep#L67-L92) · [Subscription-local definitions](../../dev-infrastructure/templates/e2e-subscription-rbac-assignment-subscription.bicep#L125-L193)

The [core response type and fields](../../arohcp-cosmos-client/api/coreapi/types_operatoridentityroleset.go)
are projected through the [API registry](../../arohcp-cosmos-client/api/coreapi/registry.go)
for [2024-06-10-preview](../../internal/azureapi/v20240610preview/hcpoperatoridentityrolesets_methods.go),
[2025-12-23-preview](../../internal/azureapi/v20251223preview/hcpoperatoridentityrolesets_methods.go),
[2026-06-30-preview](../../internal/azureapi/v20260630preview/hcpoperatoridentityrolesets_methods.go),
[2026-09-01-preview](../../internal/azureapi/v20260901preview/hcpoperatoridentityrolesets_methods.go),
[2026-10-01](../../internal/azureapi/v20261001/hcpoperatoridentityrolesets_methods.go)
and [2027-02-01](../../internal/azureapi/v20270201/hcpoperatoridentityrolesets_methods.go).
They are response-only here: no Cosmos domain or Controller-status writes,
operation record, Azure/Kubernetes mutation or downstream reconciliation trigger.
HTTP 200 completes discovery, not identity provisioning. Shared metrics/tracing
and configured audit forwarding still apply. Accordingly these routes add no
causal edge to the nine resource lifecycle diagrams.

### Registered stable API conversion boundary

[Frontend startup](../../frontend/pkg/frontend/frontend.go) explicitly registers
`2024-06-10-preview`, `2025-12-23-preview`, `2026-06-30-preview`,
`2026-09-01-preview`, `2026-10-01` and `2027-02-01`. The two stable adapters
expose the same cluster, node-pool, external-auth, credential, version-discovery
and role-set conversions. Each registers its own API version.
[October adapter](../../internal/azureapi/v20261001/register.go) · [February adapter](../../internal/azureapi/v20270201/register.go)
Requests still pass through the same handlers, mutation, static validation and
admission. The February version meets the existing date thresholds for the
create-time subnet requirement and KMS key rotation. Visibility, SWIFT configuration
and observed control-plane version still determine the applicable checks.
[Subnet validation](../../internal/validation/validate_cluster.go#L141-L154) · [KMS admission](../../internal/admission/admit_cluster.go#L1139-L1154) · [Cross-version PUT and PATCH cases](../../test-integration/frontend/cross_version_roundtrip_test.go#L95-L135)
Both stable adapters return the customer’s API visibility and authorized CIDRs alongside
the provider’s observed API URL. The wire format maps these fields by name. Create and eligible
CREATE deployment preflight clear the request’s read-only URL. Replacement PUT
and merge PATCH copy the stored provider properties, including the URL, onto the
converted cluster. ClusterPropertiesSync derives the URL
from the mirrored HostedCluster DNS name and a nonzero endpoint port. The create
monitor waits for a nonempty URL on the cached Cluster as one of its ten checks.
[Wire fields](../../internal/azureapi/v20261001/generated/models_serde.go#L17-L44) · [Request field clearing](../../internal/azureapi/v20270201/hcpopenshiftclusters_methods.go#L50-L63) · [Create handler](../../frontend/pkg/frontend/cluster.go#L217-L222) · [Preflight clearing](../../frontend/pkg/frontend/frontend.go#L875-L883) · [Replacement PUT](../../frontend/pkg/frontend/cluster.go#L514-L518) · [Merge PATCH](../../frontend/pkg/frontend/cluster.go#L587-L591) · [Update preservation](../../internal/conversion/readonly_cluster.go#L27-L45) · [Response mapping](../../internal/azureapi/v20261001/hcpopenshiftclusters_methods.go#L208-L216) · [Backend writer](../../backend/pkg/controllers/cluster/properties/cluster_properties_sync.go#L104-L116) · [Create check](../../backend/pkg/controllers/cluster/operations/operation_cluster_create_checks.go#L181-L196)
For older persisted resources, [Cosmos conversion](../../arohcp-cosmos-client/storage/cosmosstorageutils/convert_generic.go#L91)
restores canonical defaults when it reads the document. The [compatibility tests](../../internal/azureapi/convert_defaults_consistency_test.go#L363)
exercise pre-existing cluster, node-pool and external-auth documents. The
[TypeSpec defaults test](../../internal/azureapi/typespec_defaults_test.go#L33)
compares the stable specification with the canonical defaults.

### Cluster API authorized CIDRs

For cluster PUT and PATCH, `properties.api.authorizedCidrs` controls the customer
allow-list for the OpenShift API server. All six registered API versions publish
a maximum of 491 entries. This reserves nine of the 500 HostedCluster entries for
node-pool load-balancer outbound IPs. Across these versions, public and private
clusters use the same validator on the converted desired list. A supplied list
must contain 1–491 distinct, non-overlapping IPv4 networks. Each entry is a
nonempty string without whitespace, in dotted IPv4 network/prefix notation with
host bits clear. Prefix lengths range from `/1` to `/32`. Use `/32` for one address.
[TypeSpec API profile](../../api/redhatopenshift/resource-manager/Microsoft.RedHatOpenShift/hcpopenshiftclusters/hcpCluster-models.tsp#L307-L312) · [Reserved capacity](../../internal/validation/validate_cluster.go#L41-L43) · [List checks](../../internal/validation/validate_cluster.go#L731-L765) · [IPv4 and overlap checks](../../internal/validation/validators.go#L417-L501)

Create and replacement PUT decode the request against version defaults. An omitted
list is nil. A merge PATCH that omits the member
retains the stored list, while an explicit null clears it. The frontend validates
the resulting desired cluster after mutation, including retained entries on an
update. It combines static validation and admission errors and returns HTTP 400
before opening the Resources transaction. A rejected request therefore creates
no operation and neither creates nor replaces the cluster. Deployment preflight
runs the same static checks on eligible CREATE cluster entries. It reports field
errors in an HTTP 200 response with status `Failed` and writes neither document. [PATCH decoding](../../frontend/pkg/frontend/cluster.go#L550-L578) · [Merge Patch](../../arohcp-cosmos-client/apihelpers/coreapihelpers/apply_request_body.go#L39-L55) · [Create](../../frontend/pkg/frontend/cluster.go#L382-L414) · [Update](../../frontend/pkg/frontend/cluster.go#L660-L693) · [Field errors](../../arohcp-cosmos-client/api/coreapi/error.go#L89-L132) · [Preflight](../../frontend/pkg/frontend/frontend.go#L910-L925) · [Preflight response](../../arohcp-cosmos-client/apihelpers/coreapihelpers/preflight.go#L42-L56)

On success, the cluster stores the desired list in `CustomerProperties.API.AuthorizedCIDRs`.
The Cluster Service request builder maps nil to `allow_all` and a populated list to
`allow_list`. The update operation observes the Cluster Service and HostedCluster
configuration separately. The pod, service and machine network fields also use
the dotted IPv4 network/prefix check and have their own immutability and pairwise
overlap checks. The 491-entry limit and the API allow-list checks apply only to
`authorizedCidrs`. [Cluster Service mapping](../../internal/ocm/convert.go#L389-L402) · [Update observations](#operationclusterupdate) · [Network checks](../../internal/validation/validate_cluster.go#L650-L697) · [Create cases](../../internal/validation/validate_cluster_comprehensive_test.go#L203-L403) · [Update cases](../../internal/validation/validate_cluster_comprehensive_test.go#L2283-L2453)

### Deployment preflight and operation reads

[Deployment preflight](../../frontend/pkg/frontend/frontend.go) is best-effort
validation, not a reservation or a transaction. It checks each resource's API
version independently and skips foreign types, unsupported versions, conversion
failures and resources containing a template expression. The
[expression detector](../../arohcp-cosmos-client/api/coreapi/preflight.go) checks every JSON
string value and map key for literal leading `[` and trailing `]`; it does not
evaluate expressions or trim whitespace. Skipped resources do not cause a failed
preflight response.

For clusters, preflight runs CREATE mutation, static validation and admission
against the cached subscription inventory, with the identity-data-plane URL
requirement disabled. This can produce an in-memory UID and deadlines, but no
cluster or operation is persisted. Node pools and external auths receive only
their static CREATE validation: their synthetic parent is named `preflight`,
and their real parent/provider/sibling admission dependencies are not checked.
Resources in the same preflight envelope are not added to the cached inventory
for later entries. Accumulated resource validation failures return HTTP 200 with
`status: Failed`; an empty error list returns `Succeeded`, including an envelope
whose entries were all skipped. Context/resource-ID errors can still abort the
handler, and subscription middleware can reject the POST before this logic.

The operation-status and result routes check subscription state before the handlers
read the operation. A Deleted subscription receives HTTP 400 with
`InvalidSubscriptionState`. For an admitted GET, visibility requires a matching
subscription ID and matching tenant and client IDs when stored on the operation.
[Routes](../../frontend/pkg/frontend/routes.go#L467-L479) · [Deleted-state check](../../frontend/pkg/frontend/middleware_validatesubscription.go#L122-L128)

Both handlers live-read the operation in Resources. Status reports the stored state, error and
start time. For terminal operations it exposes `lastTransitionTime` as `endTime`. A successful linked cluster DELETE reports the [hosting billing cutoff](#operationclusterdelete). Result returns
HTTP 202 with a Location header while work is pending. A result request for a Failed or Canceled operation returns a generic HTTP 500.
Successful create and update return the current resource in the requested API
version (201 and 200 respectively). Successful delete and revocation return 204.
A successful [credential result](#post-requestadmincredential) returns HTTP 200. These reads leave the persisted operation and resource
intact. Audit forwarding runs after handling the response. [Operation visibility](../../frontend/pkg/frontend/operations.go) · [Status handler](../../frontend/pkg/frontend/frontend.go#L1063-L1086) · [Status fields](../../arohcp-cosmos-client/storage/cosmosstorageutils/types_operation.go#L95-L108) · [Result handling](../../frontend/pkg/frontend/frontend.go#L1182-L1233) · [Error response](../../internal/errorutils/error.go#L116) · [Audit middleware](../../frontend/pkg/frontend/middleware_audit.go)

#### API routing and authentication boundaries

[Frontend routing](../../frontend/pkg/frontend/routes.go) applies API-version and
[subscription-state checks](../../frontend/pkg/frontend/middleware_validatesubscription.go)
to resource routes; subscription PUT has a separate middleware chain. Registered
subscriptions permit operations; Warned/Suspended permit only GET and DELETE,
while Unregistered/Deleted are rejected.

Admin routing applies audit and caller-identity middleware to API requests. The
frontend and admin deployment policies delegate external authorization to Istio
CUSTOM when MISE is deployed. [Admin routing](../../admin/server/server/admin.go) · [Principal middleware](../../admin/server/middleware/ga_calling_identity.go) · [Frontend policy](../../frontend/deploy/templates/ext-authz.authorizationpolicy.yaml) · [Admin policy](../../admin/deploy/templates/ext-authz.authorizationpolicy.yaml)

The [frontend VirtualService](../../frontend/deploy/templates/frontend.virtualservice.yaml), [admin VirtualService](../../admin/deploy/templates/admin.virtualservice.yaml), [admin HTTPRoute](../../admin/deploy/templates/admin.httproute.yaml) and [sessiongate HTTPRoute](../../sessiongate/deploy/templates/sessiongate.httproute.yaml) set the configured MISE policy-label request header on the matching route.

Separately, [MISE application infrastructure](../../dev-infrastructure/templates/mise-identity.bicep)
manages the Entra application only when both `mise.deploy` and `mise.manageEntraApp`
are true, passed through the [parameter template](../../dev-infrastructure/configurations/mise-identity.tmpl.bicepparam).
The latter defaults to true in [configuration](../../config/config.yaml); it gates
application management, not the runtime CUSTOM authorization policies.

The service-cluster deployment resolves the client IDs for the MISE configuration
in two output-only steps. With MISE disabled, its step returns an empty app ID.
When enabled, it reads the application by unique name from Microsoft Graph if
the pipeline manages it or `mise.applicationId` is empty. Otherwise it passes
through the configured ID. The Geneva Actions step reads Graph for a managed
application. For an unmanaged one, the configuration schema requires a GUID in
`geneva.actions.application.applicationId`, which the step uses directly.
Both steps leave service-principal lookup disabled. When Istio deploys MISE,
it sets `AzureAd.ClientId` to the MISE app ID and `AzureAd.Audiences` to
`["api://<MISE app ID>"]`. The labelled Geneva Actions inbound policy uses
its own configured audience and allows the Geneva Actions app ID in
`ValidApplicationIds`.
[Output-only steps](../../dev-infrastructure/svc-pipeline.yaml#L57-L68) ·
[MISE inputs](../../dev-infrastructure/configurations/mise-identity-lookup.tmpl.bicepparam) ·
[Geneva Actions inputs](../../dev-infrastructure/configurations/geneva-identities-lookup.tmpl.bicepparam) ·
[Unmanaged application schema](../../config/config.schema.json#L65-L84) ·
[Lookup and outputs](../../dev-infrastructure/templates/entra-app-lookup.bicep#L11-L34) ·
[Pipeline outputs passed to Istio](../../dev-infrastructure/svc-pipeline.yaml#L900-L912) ·
[Istio values](../../istio/values.yaml#L24-L38) ·
[MISE settings](../../istio/deploy/charts/mise/templates/configmap.yaml#L12-L16) and [Geneva Actions policy](../../istio/deploy/charts/mise/templates/configmap.yaml#L50-L55)

#### Configured audit forwarding

Both [frontend startup](../../frontend/cmd/cmd.go) and
[admin startup](../../admin/server/cmd/server/options.go) inject the shared
[audit client](../../internal/audit/otelaudit/client.go), with a configurable
queue size defaulting to 2048. The socket flag defaults to whether
`AUDIT_CONNECT_SOCKET` equals `true`. Both command validators require a parseable
Service Tree UUID even when forwarding is disabled; enabled forwarding also
rejects the zero UUID. Disabled forwarding creates no external client: `Send`
increments the attempted-record counter and returns nil without normalization
or socket delivery.

Enabled forwarding supplies a Unix-domain-socket factory and deferred connection
to `go-otel-audit`. The wrapper closes the previous sender before replacing it;
factory failure/success sets the connection-degraded gauge to 1/0. `Send` applies
record defaults, delegates to the library and counts returned errors. Delivery
and recovery are delegated to that external library; a nil `Send` error is not
evidence of downstream persistence or resource-operation completion. This path
does not write Cosmos or participate in its transaction rollback.

[Frontend](../../frontend/pkg/frontend/routes.go) and
[admin](../../admin/server/server/admin.go) install audit middleware before route
matching; admin also installs it before client-principal validation, so rejected
requests can be audited. The [admin middleware](../../admin/server/middleware/audit.go)
reads the principal-name header directly; frontend builds identities from request
correlation data. Both send after the downstream handler returns, mark captured
HTTP status codes of 400 or greater as audit failures and log send errors without
changing the response. The [shared message helper](../../internal/audit/otel-audit.go)
classifies GET/POST/PUT/DELETE as Read/Create/Update/Delete and other methods,
including PATCH, as Unknown. These are HTTP audit classifications, not proof of
a successful domain mutation; an HTTP 200 preflight response containing a failed
validation result remains an audit Success.

### PUT Subscription

**Path:** `PUT /subscriptions/{subscriptionId}`
**Handler:** [`ArmSubscriptionPut`](../../frontend/pkg/frontend/frontend.go#L728-L797)
**Write method:** Standalone `Create()` or `Replace()` (not transactional)

| Object | Fields Written |
|--------|---------------|
| `Subscription` | <ul><li>Writable fields from request body (`State`, `RegistrationDate`, `Properties.*`), subject to the replacement decision below</li><li>Supplied `CosmosMetadata` is zeroed after unmarshal, before deriving `ResourceID` and `PartitionKey` from the request path</li><li>On create: server-owned storage metadata</li><li>On replace: preserves `CosmosMetadata` from existing doc, including its ETag</li></ul> |

After validation, the handler live-reads the subscription and creates it if absent.
The [subscription type](../../arohcp-cosmos-client/api/coreapi/subscription.go) excludes
`Properties.AccountOwner.Email` from JSON decoding and serialization (`json:"-"`);
it is not persisted with the other subscription properties. `Puid` remains serializable.
On create or replace, the handler carries `properties.additionalProperties` through
as an arbitrary JSON value. An explicit `null` is serialized as `null`, while an
omitted field stays absent. The Resources client wraps the typed subscription in a
Cosmos document. Its `json.RawMessage` field carries numeric literals through
serialization without converting them to `float64`.
[Typed client](../../arohcp-cosmos-client/storage/corecosmosstorage/database.go#L122-L125) · [Envelope content](../../arohcp-cosmos-client/storage/cosmosstorageutils/convert_generic.go#L70-L80) · [Storage writer](../../arohcp-cosmos-client/storage/cosmosstorageutils/crud_helpers.go#L272-L281)

For an existing document, [`getSubscriptionDifferences`](../../frontend/pkg/frontend/frontend.go#L1092-L1137) decides whether to replace
using state, tenant ID (nil compares as empty), and registered features.
The [comparison map](../../frontend/pkg/frontend/frontend.go#L1369-L1379) uses case-sensitive
names, ignores entries missing a name or state, and keeps the last value for duplicate
names. When testing a stored feature, [node-pool admission](../../internal/admission/admit_nodepool.go#L243-L252)
and [operation lifecycle metrics](../../backend/pkg/controllers/metrics/operation_lifecycle_metrics_controller.go#L259-L270)
use [HasRegisteredFeature](../../arohcp-cosmos-client/api/coreapi/subscription.go#L109-L123).
Any case-insensitive name match with the exact state `Registered` enables the feature.

Changes only to `RegistrationDate`, `additionalProperties`, or other fields outside
the comparison leave the stored document in place. The comparison initializes nil
`properties` on both objects. If the stored value was null, a no-write PUT can
therefore return `"properties": {}`. If a compared field changes, the handler replaces
the whole document using the just-read ETag. An omitted or null `properties` in that
request becomes `{}` on replacement. A new subscription bypasses the comparison
and serializes nil `properties` as `null`.

The [validator](../../internal/validation/validate_subscription.go) requires a recognized
state, subscription resource ID/UUID and non-nil registration date without outer
whitespace, but does not parse the date. A supplied tenant ID must be nonempty and
not the all-zero sentinel; this validator does not require it to be a UUID.

If the resulting state is `Deleted`, `DeleteAllResourcesInSubscription` runs even
when no subscription replacement was necessary. It lists clusters and queues
deletion intent for those not already `Deleting`, including uninitialized children,
in one Resources transaction. For each included cluster the [cascade](../../frontend/pkg/frontend/helpers.go#L136-L158)
calls the [cluster DELETE helper](../../frontend/pkg/frontend/cluster.go#L799-L821) with no individual DELETE request.
It copies the cluster’s explicit billing link to the new operation. The operation’s
`TenantID`, `ClientID` and `NotificationURI` stay empty. The empty tenant ID also excludes these implicit operations from [lifecycle metrics](#operationlifecyclemetrics). The PUT returns no
per-cluster polling URLs, and the status and result routes reject GETs while the
subscription remains Deleted. [Operation read gates](#deployment-preflight-and-operation-reads)
This batch is separate from the subscription write:
a cascade failure does not roll back that write. HTTP 200 means the writes were
accepted, not that external cleanup finished. The subscription PUT route does not
use the resource routes' API-version/subscription-state middleware.

---

### PUT Cluster (Create)

Admission sets `Cluster.ServiceProviderProperties.ExperimentalFeatures.BackupScheduleOverride` to `Enabled` when the experimental AFEC is registered and `aro-hcp.experimental.cluster.backup-schedule-override=Enabled` is present; otherwise it is unset (other non-empty values are rejected when gated on).

**Path:** `PUT .../hcpOpenShiftClusters/{name}` (resource does not exist)
**Handler:** `createHCPCluster` ([cluster.go](../../frontend/pkg/frontend/cluster.go))
**Write method:** Transactional batch (`AddCreateToTransaction` x2)

The dispatcher live-reads the target: missing PUT creates, missing PATCH returns
404. CREATE uses the subscription fetched by middleware and cached inventories of
all subscription clusters and their node pools; it does not require provider
documents. Managed-resource-group, subnet and NSG collision checks use these
snapshots, without filtering deleting resources or taking a uniqueness lock.
After mutation, static validation and admission succeed, the handler creates the
Cluster and its Accepted operation in one Resources/subscription transaction.
It returns 201 with the transaction's resource body, not external readiness.
Provider-singleton creation and pending Cluster Service ID assignment are later,
independent backend reconciliations, not frontend writes.

The [authorized CIDR checks](#cluster-api-authorized-cidrs) run before the create batch.

[Admission](../../internal/admission/admit_cluster.go) generates
`ServiceProviderProperties.ClusterUID` as a UUID when absent on CREATE; static
validation requires it on CREATE and makes it immutable. It is persisted in the
same cluster create transaction. UPDATE preserves the value and does not repair
legacy missing UIDs. CreateBillingDoc uses the UID as the billing document ID.
ClusterDNSAllocation writes the same UID into the Fleet DNS claim’s `ClusterUUID`
and compares it when checking ownership. [Billing record](../../backend/pkg/controllers/billing/create_billing_doc.go#L151) · [DNS claim](../../backend/pkg/controllers/cluster/dns/allocation.go#L51)

For CREATE and UPDATE, `CustomerProperties.Version.ID` is a bare `MAJOR.MINOR`
release line; a patch-bearing value is rejected by
[static validation](../../internal/validation/validate_cluster.go). With the
experimental AFEC enabled, the `aro-hcp.experimental.cluster.control-plane-exact-version`
tag is the only customer source of `ExperimentalFeatures.ControlPlaneExactVersion`;
an empty/invalid tag is rejected, a valid value must match the requested release
line, and removing it clears the experimental override. The `nightly` channel
requires this exact-version pin; removing it while retaining `nightly` is rejected.
Without the AFEC,
experimental features are zeroed. SRE `Spec.PinnedVersion` remains a separate
admin-owned override and takes precedence during assignment and completion.

The experimental `aro-hcp.experimental.cluster.single-replica=SingleReplica`
tag cannot enable a new single-replica control plane, even with the AFEC registered.
[Admission](../../internal/admission/admit_cluster.go) retains it only for UPDATE
when the old persisted `ServiceProviderProperties.ExperimentalFeatures.ControlPlaneAvailability`
is already `SingleReplica`; an old tag alone is insufficient. Tags come from the
pre-mutation request snapshot, while eligibility comes from the old persisted
properties, not that snapshot. An absent or empty effective tag opts out, and
missing/unregistered AFEC clears experimental features before tag validation.
[Static validation](../../internal/validation/validate_cluster.go) independently
rejects `SingleReplica` on CREATE regardless of AFEC; rejecting a new UPDATE
opt-in belongs to admission. Both real cluster writes and deployment preflight
run mutation before validation, so rejection precedes persistence or downstream
Cluster Service work. Retaining an accepted setting is not proof of live
HostedCluster availability policies.

Static validation distinguishes the required worker `Platform.SubnetID` from
the separate, immutable `Platform.VnetIntegrationSubnetID` used for SWIFT.
The integration subnet is required for Private API or Private KMS visibility,
regardless of opt-out. On CREATE with API `2025-12-23-preview` or newer it is
otherwise required unless the experimental AFEC enables
`aro-hcp.experimental.cluster.disable-swift=true`. The tag key is case-insensitive,
but its value must be exactly `true` or `false`; `true` rejects a supplied
integration subnet. UPDATE can retain a legacy absent integration subnet without
the tag or AFEC, but cannot add, remove or replace that subnet. When supplied, it
must share the worker subnet's virtual network and subscription and be outside
the managed resource group. These are resource-ID checks, not Azure existence or
permission checks. Private API visibility and ManagedHSM each require a requested
release line of at least 4.22.

The [accepted enum sets](../../arohcp-cosmos-client/api/metadataapi/enums.go), not all declared
constants or historical defaults, determine static acceptance: ingress permits
Public/Private, not Disabled; etcd key management permits CustomerManaged with
KMS, not PlatformManaged. Network CIDRs must be canonical, pairwise non-overlapping
IPv4 networks and the pod host prefix is 23–26. Network, API visibility, ingress,
operator authentication, image-registry state and cryptographic restrictions are
immutable. The optional container-registry pull identity is not immutable here;
it must be a user-assigned identity in the same subscription and outside the
managed resource group, with the additional admission gate described below.
Control-plane operator and service identities each consume one top-level assigned
identity reference; data-plane identities must not appear in that top-level map.
These association checks do not resolve Azure identities or grant roles.

KMS key name and vault name are required and immutable; the active key version
must be 32 hexadecimal characters. Static validation makes that version immutable
for an explicitly supplied API older than `2026-06-30-preview`. Newer APIs still
need the separate observed-version admission gate for a changed version; frontend
acceptance is not proof that external key rotation has completed.

Mutation writes `CreateOperationCompletionDeadline` only on CREATE and
`UpdateOperationCompletionDeadline` only on UPDATE, using the admission clock
plus 60 minutes for creation or 90 minutes for update by default. On both operations it recomputes
`DeleteOperationCompletionTimeout`: an enabled nonempty `max-deletion-duration`
tag sets the duration; absence, empty value or missing experimental AFEC clears it
to nil (DELETE then defaults to 50 minutes). Enabled nonempty duration overrides
must parse as Go durations of at least one minute; invalid values reject the
request rather than falling back. Tags are read from a deep copy of the decoded
request before mutation, not the old persisted object. Experimental features are
rebuilt from those tags, not merged with their old values; absent AFEC zeroes them.
Stable major version 5 is not gated by the experimental-release AFEC. Release-line
format, supported upgrade/skew paths and observed image-mirror admission remain
independent gates; candidate/nightly channel groups still require that AFEC. See
[static version validation](../../internal/validation/validate_cluster.go) and
[version-path validation](../../internal/validation/validators.go).

| Object | Fields Written |
|--------|---------------|
| `Cluster` | <ul><li>`CustomerProperties.*` from request body (unmarshaled, read-only fields cleared before conversion to internal, `EnsureDefaults()` applied)</li><li>`TrackedResource.ID` (from URL resource ID)</li><li>`TrackedResource.Name` (from URL resource ID)</li><li>`TrackedResource.Type` (from URL resource ID)</li><li>`TrackedResource.Location` = `azureLocation`</li><li>`Tags`</li><li>`SystemData.CreatedAt`, `SystemData.CreatedBy`, `SystemData.CreatedByType`</li><li>`SystemData.LastModifiedAt`, `SystemData.LastModifiedBy`, `SystemData.LastModifiedByType`</li><li>`CosmosMetadata.ResourceID`, `CosmosMetadata.PartitionKey`</li><li>`ServiceProviderProperties.ManagedIdentitiesDataPlaneIdentityURL` (from `X-Ms-Identity-Url` header)</li><li>`Identity.UserAssignedIdentities` (cleared then rebuilt via `completeClusterIdentity` from `CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.ControlPlaneOperators` and `.ServiceManagedIdentity`, without supplied client/principal IDs)</li><li>`ServiceProviderProperties.ExperimentalFeatures.ZStreamUpdatePolicy` = `Immediate` when the experimental AFEC is registered and `aro-hcp.experimental.cluster.z-stream-update-policy=Immediate` is present; otherwise unset (other supplied values are rejected when gated on)</li><li>`ServiceProviderProperties.ActiveOperationID` = new operation's `ResourceID.Name`</li><li>`ServiceProviderProperties.ProvisioningState` = `Accepted`</li></ul> |
| `Operation` | <ul><li>`Request` = `Create`</li><li>`ExternalID` = cluster ARM resource ID</li><li>`InternalID` = empty</li><li>`Status` = `Accepted`</li><li>`TenantID` (from `X-Ms-Home-Tenant-Id` header)</li><li>`ClientID` (from `X-Ms-Client-Object-Id` header)</li><li>`NotificationURI` (from the [`Azure-AsyncNotificationUri` header](../../arohcp-cosmos-client/api/coreapi/headers.go#L18-L21))</li><li>`StartTime` = now</li><li>`LastTransitionTime` = now</li><li>`OperationID` = location-scoped ARM operation-status ID</li><li>`ResourceID` = Cosmos operation ID with the same UUID name and no location segment ([constructor](../../arohcp-cosmos-client/storage/cosmosstorageutils/types_operation.go#L62-L77))</li><li>`ClientRequestID`, `CorrelationRequestID` (from correlation data)</li></ul> |

---

### PUT Cluster (Update)

PUT and PATCH apply the [authorized CIDR checks](#cluster-api-authorized-cidrs) to the decoded update before replacing the cluster.

PUT and PATCH preserve the etcd key-management mode. A cluster stored with
`PlatformManaged` and no customer-managed profile cannot switch to
`CustomerManaged`. Static validation treats the absent prior profile as having
no encryption type or KMS member and returns field errors before the frontend
creates an update operation.
[Encryption validation](../../internal/validation/validate_cluster.go#L1062-L1122) · [Update handler](../../frontend/pkg/frontend/cluster.go#L664-L684) · [Legacy cluster cases](../../internal/validation/validate_cluster_comprehensive_test.go#L2984-L3033)

Admission re-derives `Cluster.ServiceProviderProperties.ExperimentalFeatures.BackupScheduleOverride` from the AFEC-gated `aro-hcp.experimental.cluster.backup-schedule-override` tag. Only `Enabled` or empty is accepted; removing the tag or AFEC clears the override.

**Path:** `PUT .../hcpOpenShiftClusters/{name}` (resource exists)
**Handler:** `updateHCPClusterInCosmos` ([cluster.go](../../frontend/pkg/frontend/cluster.go))
**Write method:** Transactional batch (`AddCreateToTransaction` + `AddReplaceToTransaction`)

PUT and PATCH updates require a terminal target provisioning state, and admission
also rejects a non-nil cluster deletion timestamp. Update live-reads the
subscription again, then requires the cached provider cluster and a provider
record for every cached node pool, including deleting pools. Missing provider
state becomes an internal admission-dependency error, not a target 404; there is
no live fallback. Every accepted update creates a new operation and replaces the
cluster with its ETag, even if customer properties did not change. No previous
operation is canceled here. PUT returns 200 and PATCH 202 from the committed
batch's resource body; response-conversion errors do not roll back the batch.

PUT decodes over version defaults and explicitly carries old DNS prefix and
managed-resource-group values when empty. It also carries the old KMS key-vault
type when both old and new customer-managed KMS blocks exist and the new type is
empty. Before persistence, the supplied assigned-identity map is cleared after
validation and rebuilt only from control-plane operator identities and the
service-managed identity, preserving old resolved details for matching keys.
Data-plane and container-registry identity selections are not added by this
helper, and unrelated supplied identity-map entries are removed.

The six [registered API adapters](../../frontend/pkg/frontend/frontend.go)
preserve specific customer fields that their version cannot express; they do not
preserve all omitted known fields on PUT. `2024-06-10-preview` carries old image
mirrors, integration subnet, ingress, cryptographic restrictions, KMS visibility
and key-vault type, and container-registry configuration. `2025-12-23-preview`
carries ingress, cryptographic restrictions, KMS key-vault type and
container-registry configuration; June/September 2026 carry only the latter two.
The [October 2026](../../internal/azureapi/v20261001/hcpopenshiftclusters_methods.go) and
[February 2027](../../internal/azureapi/v20270201/hcpopenshiftclusters_methods.go) adapters have no unknown-field carry-forward. Provider properties and status are restored
separately by the handler's read-only copy, not by these version-specific lists.

December 2025 and later reject nil `HostPrefix`, `MaxPodGracePeriodSeconds`,
`MaxNodeProvisionTimeSeconds` and `PodPriorityThreshold` pointers when their
enclosing object is present, and preserve zero-valued drain timeout and those
fields in responses. This is not a blanket JSON-null rejection: the generated
[JSON decoder](../../internal/azureapi/v20261001/generated/models_serde.go)
ignores null values, so CREATE/PUT decoding into a defaulted object retains the
default. PATCH removes the field and decodes into a reset object, exposing the
nil pointer to conversion validation. The 2024 adapter instead omits
those response zeros; later static validation still applies to converted input.
The 2024/December 2025 adapters default absent etcd key-management mode to the
historical PlatformManaged value, which the current validator rejects; newer
adapters leave it unset. No adapter invents a requested release version. Both stable
APIs expose the pull identity, KMS key-vault type and
active-version status. Their pull-identity normalizer trims surrounding whitespace, rejects an empty
string and accepts null to clear; admission and resource-ID validation remain
separate gates. Older API updates preserve the stored pull-identity selection.

Cluster [admission](../../internal/admission/admit_cluster.go) distinguishes these
configuration and cached-observation gates; passing one does not imply the others
have passed. [Static validation](../../internal/validation/validate_cluster.go#L572-L583) compares the requested release line with the previous request.
For a changed, nonempty version ID, [admission](../../internal/admission/admit_cluster.go#L873-L908)
also compares the target with the lowest observed active control-plane version
when that line differs from the previous request. The [skew helper](../../internal/validation/validators.go#L188-L235)
skips empty IDs. For a one-major increase, a source with no mapped destination
(missing entry, such as 4.21, or an empty value) reports that the upgrade from
that line is unsupported. A populated entry with a different target reports
the required destination. The
[allowed pairs](../../arohcp-cosmos-client/api/metadataapi/utils.go#L34-L37)
remain 4.22 → 5.0 and 4.23 → 5.1. Either error rejects the update before
the frontend creates the Resources transaction. Node-pool admission uses a
[separate version-change validator](../../internal/admission/admit_nodepool.go#L505). [Cluster skew cases](../../internal/validation/validators_test.go#L31-L88) · [Node-pool version-change cases](../../internal/validation/validators_test.go#L207)
· [Frontend transaction boundary](../../frontend/pkg/frontend/cluster.go#L660-L708)

| Check | Actual admission contract |
|---|---|
| Operator identities (CREATE and UPDATE) | Names are case-sensitive. The [configured identity requirements](../../internal/azure/cluster_scoped_identities_config.go) select version-supported, always-required control-plane/data-plane operators; KMS is additionally required when customer-managed etcd encryption is enabled and that operator is supported. Each required identity must have a non-nil map entry. Unknown and version-unsupported names are rejected; this does not verify Azure existence or permissions. |
| Changed version ID (UPDATE only) | Empty/unchanged IDs skip these version-change checks. If active control-plane extrema exist, the target must satisfy skew from the lowest when that release line differs from the old request, and must be at least the highest (nightly compares major/minor only). Every cached pool's requested version and available active-version extrema constrain the target: same-major pools may trail by at most two minors, while cross-major combinations use the explicit allowlist. Missing active extrema are not themselves a rejection here. |
| Available upgrade channel | For a changed version ID, a nonempty observed `DesiredVersionChannels` must contain the exact `<channelGroup>-<major>.<minor>` string. An empty channel group or empty observed list skips this check; candidate and nightly channels bypass it. This is not a live Cincinnati query or a general readiness gate. |
| 4.y to 5.y image source | Only that major-version crossing requires observed `Status.ImageContentSources` to contain source `quay.io/openshift-release-dev/ocp-v5.0-art-dev`. Nil observation rejects as unavailable; an observed empty/nonmatching list rejects as missing. The helper matches the source string exactly, not the mirror destinations, and does not read desired HostedCluster state. |
| Container-registry pull identity | A nil pull identity skips this gate. Otherwise the lowest mirrored active control-plane major/minor must be at least 4.22. When no active version is available, the fallback is the decoded incoming request's version, not a separate read of the old persisted target. This applies on both CREATE and UPDATE. |
| Changed etcd KMS active-key version | UPDATE requires API version at least `2026-06-30-preview`, a provider cluster and a lowest mirrored active control-plane version of 4.22 or later (major/minor). The gate applies when the active-key version changes. |

| Object | Fields Written |
|--------|---------------|
| `Cluster` | <ul><li>`CustomerProperties.*` (from request body; `DNS.BaseDomainPrefix` and `Platform.ManagedResourceGroup` carried from old if empty)</li><li>`Tags` (nil in request = keep old; non-nil = replace)</li><li>`SystemData.LastModifiedAt`, `LastModifiedBy`, `LastModifiedByType`</li><li>Read-only fields copied from old via `CopyReadOnlyClusterValues`: `TrackedResource`, `CosmosMetadata`, `Identity` (PrincipalID, TenantID and assigned-identity values with a nonempty client or principal ID), `ServiceProviderProperties` (entire deep copy), `Status` (entire deep copy)</li><li>`Identity.UserAssignedIdentities` (cleared then rebuilt via `completeClusterIdentity` with old identity data)</li><li>`ServiceProviderProperties.ExperimentalFeatures.ZStreamUpdatePolicy` = `Immediate` when the experimental AFEC is registered and `aro-hcp.experimental.cluster.z-stream-update-policy=Immediate` is present; otherwise unset (other supplied values are rejected when gated on)</li><li>`ServiceProviderProperties.UpdateOperationCompletionDeadline` = admission clock + 90m (experimental `max-update-duration` override when enabled); reset for each update</li><li>`ServiceProviderProperties.ActiveOperationID` = new operation's `ResourceID.Name`</li><li>`ServiceProviderProperties.ProvisioningState` = `Accepted`</li></ul> |
| `Operation` | <ul><li>`Request` = `Update`</li><li>`ExternalID` = cluster ARM resource ID</li><li>`InternalID` = empty</li><li>`Status` = `Accepted`</li><li>`TenantID`, `ClientID`, `NotificationURI` (from headers)</li><li>`StartTime`, `LastTransitionTime`, `OperationID`, `ResourceID`, `ClientRequestID`, `CorrelationRequestID`</li></ul> |

---

### PATCH Cluster (Update)

Admission re-derives `Cluster.ServiceProviderProperties.ExperimentalFeatures.BackupScheduleOverride` from the AFEC-gated `aro-hcp.experimental.cluster.backup-schedule-override` tag. Only `Enabled` or empty is accepted; removing the tag or AFEC clears the override.

**Path:** `PATCH .../hcpOpenShiftClusters/{name}`
**Handler:** `updateHCPClusterInCosmos` ([cluster.go](../../frontend/pkg/frontend/cluster.go))
**Write method:** Transactional batch (`AddCreateToTransaction` + `AddReplaceToTransaction`)

PATCH applies JSON Merge Patch to the old versioned resource, then converts it
back and restores read-only fields. It has no explicit PUT-style carry-forward
steps for DNS prefix, managed-resource-group or KMS key-vault type. A non-nil
`tags` map read from the raw body replaces all tags, including an empty map;
null-valued entries are dropped. Omitted or null `tags` leave the overlay result
in place, rather than invoking PUT's nil-map preservation rule.

| Object | Fields Written |
|--------|---------------|
| `Cluster` | <ul><li>`CustomerProperties.*` (old resource used as base, PATCH body overlaid, then converted to internal; `Platform.ContainerRegistry` dispatched to CS via `clusterUpdateDispatchConfig` for day-2 set/change/clear)</li><li>`Tags` (raw non-nil map = replace; otherwise retain overlay result)</li><li>`SystemData.LastModifiedAt`, `LastModifiedBy`, `LastModifiedByType`</li><li>Read-only fields copied from old via `CopyReadOnlyClusterValues`: `TrackedResource`, `CosmosMetadata`, `Identity`, `ServiceProviderProperties`, `Status`</li><li>`Identity.UserAssignedIdentities` (cleared then rebuilt via `completeClusterIdentity` with old identity data)</li><li>`ServiceProviderProperties.ExperimentalFeatures.ZStreamUpdatePolicy` = `Immediate` when the experimental AFEC is registered and `aro-hcp.experimental.cluster.z-stream-update-policy=Immediate` is present; otherwise unset (other supplied values are rejected when gated on)</li><li>`ServiceProviderProperties.UpdateOperationCompletionDeadline` = admission clock + 90m (experimental `max-update-duration` override when enabled); reset for each update</li><li>`ServiceProviderProperties.ActiveOperationID` = new operation's `ResourceID.Name`</li><li>`ServiceProviderProperties.ProvisioningState` = `Accepted`</li></ul> |
| `Operation` | <ul><li>`Request` = `Update`</li><li>`ExternalID` = cluster ARM resource ID</li><li>`InternalID` = empty</li><li>`Status` = `Accepted`</li><li>`TenantID`, `ClientID`, `NotificationURI`</li></ul> |

---

### DELETE Cluster

**Path:** `DELETE .../hcpOpenShiftClusters/{name}`
**Handler:** [DeleteCluster](../../frontend/pkg/frontend/cluster.go#L738-L774) reads the cluster from Resources. If it is absent, the handler returns HTTP 204 immediately, without creating an operation. For an existing cluster, it checks for a provisioning-state conflict before starting the transaction and returns HTTP 202 after the transaction succeeds.
**Write method:** On acceptance, a single transactional batch contains the cluster and its operation. Children without initialized backend deletion are also initialized in that batch.

The shared [DELETE transaction](../../frontend/pkg/frontend/cluster.go#L799-L833) copies `Cluster.ServiceProviderProperties.BillingDocumentCosmosID` to `Operation.BillingDocumentID` (stored as `billingDocumentId`). This preserves the explicit link even after the cluster disappears. An empty link stays empty. [Subscription deletion](../../frontend/pkg/frontend/helpers.go#L149) calls the same helper.

Each accepted DELETE uses the current time plus `DeleteOperationCompletionTimeout` (50 minutes by default) for `ServiceProviderProperties.DeleteOperationCompletionDeadline`. Existing `DeletionTimestamp` and `ClusterServiceDeletionTimestamp` values are preserved.

Each child with a `DeletionTimestamp` already set is left untouched, including its operation. Children without a `DeletionTimestamp` are initialized, including children created while the parent operation was failed. Child-list errors abort the transaction. An accepted retry renews parent operation monitoring without redispatching an already dispatched Cluster Service deletion. The frontend returns HTTP 409 without modifying the deadline when `ProvisioningState == Deleting`; a retained `DeletionTimestamp` alone does not reject a retry after the provisioning state becomes `Failed`.

The parent cascade calls the child transaction helpers directly: it does not run the explicit child-route conflict checks or the node-pool last-pool admission check. All queued resource replacements, canceled-operation replacements and new operations share one Resources transaction in the subscription partition; the preceding reads/lists are not part of that atomic batch. [Cancellation](../../arohcp-cosmos-client/storage/corecosmosstorage/operation_status.go) is Cosmos bookkeeping, not an external cancellation call: it replaces active operations with `Status = Canceled`, `LastTransitionTime = now`, and `Error = Canceled / "This operation was superseded by another"`. Cluster cancellation excludes nested resources because each newly initialized child handles its own nested operations.

| Object | Fields Written |
|--------|---------------|
| `Cluster` | <ul><li>`ServiceProviderProperties.DeletionTimestamp` = now (if nil)</li><li>`ServiceProviderProperties.DeleteOperationCompletionDeadline` = now + configured timeout</li><li>`ServiceProviderProperties.ActiveOperationID` = new operation's `ResourceID.Name`</li><li>`ServiceProviderProperties.ProvisioningState` = `Deleting`</li></ul> |
| `Operation` | <ul><li>`Request` = `Delete`</li><li>`ExternalID` = cluster ARM resource ID</li><li>`BillingDocumentID` = explicit cluster billing link, if present</li><li>`InternalID` = empty</li><li>`Status` = `Deleting`</li><li>`TenantID`, `ClientID`, `NotificationURI` (if from user request)</li></ul> |
| Child `NodePool`s (each newly initialized deletion) | <ul><li>`ServiceProviderProperties.DeletionTimestamp` = now</li><li>`ServiceProviderProperties.DeleteOperationCompletionDeadline` = now + persisted `DeleteOperationCompletionTimeout`, or 50m by default</li><li>`ServiceProviderProperties.ActiveOperationID` = new per-NP delete operation's `ResourceID.Name`</li><li>`Properties.ProvisioningState` = `Deleting`</li></ul> |
| Child `NodePool` `Operation`s (each) | <ul><li>`Request` = `Delete`</li><li>`ExternalID` = child node pool ARM resource ID</li><li>`InternalID` = empty</li><li>`Status` = `Deleting`</li></ul> |
| Child `ExternalAuth`s (each newly initialized deletion) | <ul><li>`ServiceProviderProperties.DeletionTimestamp` = now</li><li>`ServiceProviderProperties.DeleteOperationCompletionDeadline` = now + 30m</li><li>`ServiceProviderProperties.ActiveOperationID` = new per-EA delete operation's `ResourceID.Name`</li><li>`Properties.ProvisioningState` = `Deleting`</li></ul> |
| Child `ExternalAuth` `Operation`s (each) | <ul><li>`Request` = `Delete`</li><li>`ExternalID` = child external auth ARM resource ID</li><li>`InternalID` = empty</li><li>`Status` = `Deleting`</li></ul> |
| Canceled `Operation`s | <ul><li>Active operations on the cluster get `Status` = `Canceled`, `LastTransitionTime` = now and `Error` = Canceled / "This operation was superseded by another"</li></ul> |

---

### PUT NodePool (Create)

**Path:** `PUT .../nodePools/{name}` (resource does not exist)
**Handler:** `createNodePool` ([node_pool.go](../../frontend/pkg/frontend/node_pool.go))
**Write method:** Transactional batch (`AddCreateToTransaction` x2)

Unlike external-auth create, node-pool create requires the live parent cluster's
`ServiceProviderProperties.ClusterServiceID` to be non-nil before admission and
before the resource/operation transaction. A missing ID returns an internal error;
the cached parent SPC supplies additional admission inputs, not a substitute ID.

Creation live-reads the subscription and parent, then requires the cached parent
`ServiceProviderCluster`; a cache miss/error is wrapped as an internal admission
dependency error, not a target 404, with no live fallback. No cached provider
node-pool document is required on CREATE. Admission defaults a missing subnet
from the parent and writes `CreateOperationCompletionDeadline = clock.Now() + 60m`
(the experimental duration override below can change it). Success returns 201
with the transaction's resource body; it does not create the provider singleton
or call Cluster Service directly. [Create defaulting](../../frontend/pkg/frontend/node_pool.go#L197-L208)
fills an omitted OS-disk storage account type with `Premium_LRS`. For that effective type, the
[backend validator](#nodepoolvalidationazurenodepoolpremiumosdiskvalidation) checks
the selected VM SKU asynchronously after the provider singleton exists.

With `ExperimentalReleaseFeatures` registered on the subscription, create
[admission](../../internal/admission/admit_nodepool.go#L241-L274) reads the
case-insensitive tag `aro-hcp.experimental.nodepool.marketplace-image` from the
submitted pool. A nonempty value must contain exactly four nonempty colon-separated
components. Admission stores them as publisher, offer, SKU and version in
[`NodePool.ServiceProviderProperties.MarketplaceImage`](../../arohcp-cosmos-client/api/coreapi/types_nodepool.go#L155-L173)
in the create transaction. An absent or empty tag, or an unregistered feature,
leaves the override unset. This check validates the URN structure without querying Azure.

On CREATE and UPDATE, [admission](../../internal/admission/admit_nodepool.go)
checks a new or changed subnet against the parent's VNet and rejects an OS-disk
encryption set in the parent's managed resource group (case-insensitive resource-ID
comparisons, not Azure reads). The [request validator](../../internal/validation/validate_nodepools.go#L111-L124) also checks the set ID against the pool subscription before persistence. The backend rechecks the subscription on stored pools before its Azure GET. Version admission skips an empty/unchanged ID, a
target equal to the provider node pool's desired version, or a target already in
its active versions. Otherwise the [shared version helper](../../internal/validation/validators.go)
requires known lowest/highest active control-plane versions. The target's
major/minor cannot exceed the lowest control plane (a higher patch is allowed),
and same-major targets must remain within two minors of the highest control
plane. Cross-major changes and same-major changes while the control plane is on
another major require the applicable explicit upgrade/coexistence allowlist,
not the experimental-release AFEC, returning that result before the remaining
minor-skip check. On the remaining path, upgrades cannot skip more than two minors
from the lowest active node-pool version. These are cached-observation
checks, not readiness or live version discovery; the earlier skip cases bypass
these control-plane/skew checks.

| Object | Fields Written |
|--------|---------------|
| `NodePool` | <ul><li>Writable `Properties.*` from request body (unmarshaled, read-only fields cleared before conversion to internal, `EnsureDefaults()` applied)</li><li>`ServiceProviderProperties.MarketplaceImage` when selected at admission</li><li>`TrackedResource.ID`, `TrackedResource.Name`, `TrackedResource.Type`, `TrackedResource.Location`</li><li>`Tags`, `SystemData`</li><li>`CosmosMetadata.ResourceID`, `CosmosMetadata.PartitionKey`</li><li>`ServiceProviderProperties.ActiveOperationID` = new operation's `ResourceID.Name`</li><li>`Properties.ProvisioningState` = `Accepted`</li></ul> |
| `Operation` | <ul><li>`Request` = `Create`</li><li>`ExternalID` = node pool ARM resource ID</li><li>`InternalID` = empty</li><li>`Status` = `Accepted`</li><li>`TenantID`, `ClientID`, `NotificationURI`</li></ul> |

---

### PUT/PATCH NodePool (Update)

[Replica admission](../../internal/admission/admit_nodepool.go#L425-L469) checks siblings
when a pool that could run workers would lose that capacity, including a switch
from autoscaling to zero fixed replicas. At least one other cached, nondeleting
pool must have positive fixed replicas or an autoscaling maximum above zero.
A stored sibling with a zero autoscaling minimum can therefore count. The
[validator](../../internal/validation/validate_nodepools.go#L405-L429) independently
requires the submitted pool's autoscaling minimum to be at least one, even when
unchanged. Metadata/version-only changes and pre-existing zero capacity do not
trigger the sibling check. Simultaneous
updates can each observe the other's old capacity. Deadlines bound waiting but
do not restore worker capacity.

**Path:** `PUT/PATCH .../nodePools/{name}` (resource exists)
**Handler:** `updateNodePoolInCosmos` ([node_pool.go](../../frontend/pkg/frontend/node_pool.go))
**Write method:** Transactional batch (`AddCreateToTransaction` + `AddReplaceToTransaction`)

Updates require a terminal target provisioning state and reject parent
`Provisioning`/`Deleting`. They live-read the parent and subscription, then require
both cached provider cluster and provider node pool for admission, without live
fallback. Unlike CREATE, the update handler does not explicitly require a parent
Cluster Service ID. Every accepted update creates an operation and refreshes its
deadline even when writable properties are unchanged; PUT returns 200 and PATCH
202, with the batch's resource body.

PUT and PATCH [copy the stored provider properties](../../internal/conversion/readonly_nodepool.go#L37-L39).
Changing or removing the Marketplace image tag on update preserves the original
image selection, including an unset selection on older pools.

PUT's decoder carries the old version ID when the converted value is empty and
the old subnet when the converted value is nil. PATCH uses JSON Merge Patch over
the old versioned resource and does not have those explicit carry-forward steps.
For PATCH, a non-nil raw `tags` map replaces all tags (including an empty map);
null-valued tag entries are dropped. Omitted or null `tags` leave the merge
patch's result in place, rather than applying PUT's nil-map preservation rule.

[Admission](../../internal/admission/admit_nodepool.go) takes deadline tags from a
copy of the decoded request before mutation. The experimental-release AFEC
enables case-insensitive creation/update/deletion duration tags and rejects unknown
experimental node-pool tags. For pools with a configured encryption set, enrolled subscriptions can opt into [permission validation](#nodepoolvalidationazurenodepooldiskencryptionsetpermissionsvalidation). The backend independently [validates the encryption set](#nodepoolvalidationazurenodepooldiskencryptionsetvalidation) itself.
A nonempty duration override must parse as a Go duration of
at least one minute or the request is rejected. With no enabled nonempty override,
creation uses 60 minutes and update uses 90 minutes. The create
deadline is set only on CREATE, and the update deadline only on UPDATE.
PUT/PATCH also projects the AFEC-gated `max-deletion-duration` tag into
`ServiceProviderProperties.DeleteOperationCompletionTimeout`; absent tag/AFEC
clears the override. DELETE uses this duration or 50 minutes by default.
Admission rejects updates once the node pool has a deletion timestamp, even
when its provisioning state is terminal after a failed deletion attempt.

[Static validation](../../internal/validation/validate_nodepools.go) runs after
mutation, before any transaction. On UPDATE it rejects changes to the whole
platform profile, `autoRepair` and `version.channelGroup`. Replicas must be
nonnegative and cannot be positive with autoscaling enabled; autoscaling requires
`min >= 1` and `max >= min`. On both create and update, the
[minimum check](../../internal/validation/validate_nodepools.go#L405-L430) rejects
a zero minimum, including an unchanged zero on update, before the frontend
writes the pool or its operation. The validator documents the Cluster Service
floor of one because disruption budgets on core workloads prevent draining the
last nodes. [Deployment preflight](#deployment-preflight-and-operation-reads)
uses the same static check for node pools. The 200-node maximum on replicas and autoscaling
bounds applies only when `availabilityZone` is empty. VM sizes are checked against
a [static allowlist](../../internal/validation/enabled_nodepool_vm_sizes.go), not
live Azure availability. OS disks have a 64-GiB minimum and absolute maxima of
4095 GiB (Managed) or 2040 GiB (Ephemeral); Ephemeral requires auto-repair, but
this validator does not check the selected VM's local disk capacity. Version-ID
syntax/minimum checks run only on create or an ID change: ordinary channels
require at least `4.20.8`, nightly compares only major/minor against `4.20`.
The experimental-release AFEC admits candidate/nightly channels in addition to
stable/fast; it does not permit changing an existing channel group.

The [version adapters](../../internal/azureapi/v20261001/nodepools_methods.go)
default new write objects to stable channel, auto-repair enabled and a 64-GiB
Premium_LRS disk. The [2024 preview adapter](../../internal/azureapi/v20240610preview/nodepools_methods.go)
cannot express disk type and preserves the old type on update; internal defaults
supply Managed on create. Later adapters expose disk type and reject a nil
`autoRepair` when properties are present after PATCH; CREATE/PUT JSON null leaves
the preinitialized true default in place. Responses from the 2024 preview omit
false auto-repair and zero replicas/autoscaling bounds, whereas later versions
preserve those values. Status is absent in the 2024/2025 previews, conditions-only
in the June/September 2026 previews, and includes active versions in both stable APIs.
These response differences do not transfer backend status ownership to callers.

| Object | Fields Written |
|--------|---------------|
| `NodePool` | <ul><li>`Properties.*` (from request; PUT explicitly carries old `Version.ID` if empty and old `Platform.SubnetID` if nil; PATCH uses merge-patch semantics)</li><li>`Tags` (PUT nil = keep old; PATCH raw non-nil map = replace, otherwise retain overlay result)</li><li>`SystemData.LastModifiedAt`, `LastModifiedBy`, `LastModifiedByType`</li><li>Read-only fields copied from old via `CopyReadOnlyNodePoolValues`: `TrackedResource`, `CosmosMetadata`, `Identity`, `Properties.ProvisioningState`, `ServiceProviderProperties`, `Status`</li><li>`ServiceProviderProperties.UpdateOperationCompletionDeadline` = admission clock + 90m (experimental `max-update-duration` override when enabled); reset for each update</li><li>`ServiceProviderProperties.ActiveOperationID` = new operation's `ResourceID.Name`</li><li>`Properties.ProvisioningState` = `Accepted`</li></ul> |
| `Operation` | <ul><li>`Request` = `Update`</li><li>`ExternalID` = node pool ARM resource ID</li><li>`InternalID` = empty</li><li>`Status` = `Accepted`</li></ul> |

---

### DELETE NodePool

The [last-pool admission guard](../../internal/admission/admit_nodepool.go) ignores
the target and siblings already marked for deletion; at least one other
nondeleting pool is required. A target with an existing deletion timestamp bypasses
this admission check, but only after the route's provisioning-state checks:
target `Deleting` still returns 409 before admission. For example, a retry after
the target reaches `Failed` can pass without a surviving sibling. Cached concurrent
requests can still race; this is not a transactional cluster-wide worker-availability
guarantee, and unlike the zero-worker update guard it does not inspect sibling capacity.

**Path:** `DELETE .../nodePools/{name}`
**Handler:** `addDeleteNodePoolToTransaction` ([node_pool.go](../../frontend/pkg/frontend/node_pool.go))
**Write method:** Transactional batch

The route live-reads the node pool (NotFound returns 204), rejects provisioning-state conflicts, then checks the cached sibling list. [Delete admission](../../internal/admission/admit_nodepool.go) excludes the target by case-insensitive resource ID and siblings with deletion timestamps when looking for a survivor; it is a best-effort check, not an atomic invariant. The transaction cancels active operations on this resource and nested resources, records deletion intent and creates the Delete operation; success returns 202. An already-Deleting resource conflicts rather than returning the existing operation.

The [conflict helper](../../frontend/pkg/frontend/helpers.go) rejects the target only for `Deleting` and live-reads its parent, rejecting parent `Provisioning` or `Deleting`. It does not reject parent `Accepted`, `Updating` or `Failed`, or inspect the parent's deletion timestamp. The last-pool check applies only to the explicit node-pool route, not the parent-cluster cascade.

| Object | Fields Written |
|--------|---------------|
| `NodePool` | <ul><li>`ServiceProviderProperties.DeletionTimestamp` = now (if nil)</li><li>`ServiceProviderProperties.DeleteOperationCompletionDeadline` = now + persisted `DeleteOperationCompletionTimeout`, or 50m by default</li><li>`ServiceProviderProperties.ActiveOperationID` = new operation's `ResourceID.Name`</li><li>`Properties.ProvisioningState` = `Deleting`</li></ul> |
| `Operation` | <ul><li>`Request` = `Delete`</li><li>`ExternalID` = node pool ARM resource ID</li><li>`InternalID` = empty</li><li>`Status` = `Deleting`</li></ul> |
| Canceled `Operation`s | <ul><li>Active operations on the node pool and nested resources get `Status` = `Canceled`, `LastTransitionTime` = now and `Error` = Canceled / "This operation was superseded by another"</li></ul> |

Each accepted attempt, including cascades, writes
`ServiceProviderProperties.DeleteOperationCompletionDeadline = now + duration`
in the same resource/operation transaction. The duration is the persisted
`DeleteOperationCompletionTimeout` or 50m; existing deletion timestamps survive.
The parent cluster cascade invokes this helper only for children without a deletion
timestamp; retrying the parent does not renew an already-deleting child's deadline.
See [deadline ownership](#operation-deadlines-and-ownership).

---

### PUT ExternalAuth (Create)

**Path:** `PUT .../externalAuths/{name}` (resource does not exist)
**Handler:** `createExternalAuth` ([external_auth.go](../../frontend/pkg/frontend/external_auth.go))
**Write method:** Transactional batch (`AddCreateToTransaction` x2)

The frontend live-reads the parent cluster and checks provisioning-state conflicts,
but does not require the parent's `ServiceProviderProperties.ClusterServiceID`.
It can persist the external-auth resource and create operation before Cluster
Service has created the parent. Backend creation still requires that parent ID
and retries until it is available.

Creation also live-lists external-auth siblings and rejects any existing entry through single-external-auth admission. Parent conflict checks reject `Provisioning` and `Deleting`, not `Accepted`; these frontend checks are not a Cluster Service readiness gate. PATCH of an absent external auth returns NotFound rather than creating it.

The sibling admission list includes deleting resources and is not part of the
write transaction, so the single-external-auth limit is best-effort, not an atomic
uniqueness constraint. Static validation and admission run before the parent
read/conflict checks. Success creates only the external-auth document and its
operation in Resources (not a `ServiceProviderExternalAuth`), and returns 201 with
the resource body from the transaction response; backend controllers create the
provider document and dispatch external changes.

The [static validator](../../internal/validation/validate_externalauth.go) checks
issuer `https://` prefix, one to ten nonempty audiences, and optional PEM CA
acceptance; it does not fetch the issuer or prove its availability. It permits up
to twenty clients with unique component pairs and requires each client ID to match
an issuer audience. `console` in `openshift-console` must be `Confidential`, and
that is the only component allowed to use that type. Claim mappings and validation
rules have required-value and discriminated-union checks. An empty username
prefix policy defaults to `None`; these checks do not themselves configure an
external identity provider.

The username mapping requires a nonempty
`prefix` exactly when `prefixPolicy` is `Prefix`. A `RequiredClaim` rule
requires both `claim` and `requiredValue`.
[Username mapping](../../internal/validation/validate_externalauth.go#L354-L380) · [Rule fields](../../internal/validation/validate_externalauth.go#L414-L455)

| Object | Fields Written |
|--------|---------------|
| `ExternalAuth` | <ul><li>Writable `Properties.*` from request body (unmarshaled, read-only fields cleared before conversion to internal, `EnsureDefaults()` applied)</li><li>`ProxyResource.ID`, `ProxyResource.Name`, `ProxyResource.Type`</li><li>`SystemData`</li><li>`CosmosMetadata.ResourceID`, `CosmosMetadata.PartitionKey`</li><li>`ServiceProviderProperties.ActiveOperationID` = new operation's `ResourceID.Name`</li><li>`Properties.ProvisioningState` = `Accepted`</li></ul> |
| `Operation` | <ul><li>`Request` = `Create`</li><li>`ExternalID` = external auth ARM resource ID</li><li>`InternalID` = empty</li><li>`Status` = `Accepted`</li></ul> |

Admission sets `ServiceProviderProperties.CreateOperationCompletionDeadline` to
request time + 30m before the same transactional create. See the
[deadline contracts](#operation-deadlines-and-ownership); no CS ID is needed to
start bounded monitoring.

---

### PUT/PATCH ExternalAuth (Update)

**Path:** `PUT/PATCH .../externalAuths/{name}` (resource exists)
**Handler:** `updateExternalAuthInCosmos` ([external_auth.go](../../frontend/pkg/frontend/external_auth.go))
**Write method:** Transactional batch (`AddCreateToTransaction` + `AddReplaceToTransaction`)

The operation always has an empty `InternalID`, including updates of legacy
resources with a stored Cluster Service ID. The resource's
`ServiceProviderProperties.ClusterServiceID` is preserved for backend dispatch
and completion. The operation poller locates the resource by `Operation.ExternalID`.

The existing target must be in a terminal provisioning state; the parent must
not be `Provisioning` or `Deleting`. Admission rejects a nonnil target deletion timestamp; no Cluster Service ID is
required to accept an update. PUT decodes onto the
version's default resource; PATCH applies JSON Merge Patch to the versioned old
resource. Both restore read-only fields, preserve creation system data, update
modification system data and apply internal defaults before static update
validation. The frontend checks every claim-validation rule in the resulting
resource, including rules retained when PATCH omits the list. The slice validator
passes each entry to the rule validator without a corresponding old entry. Valid
rules can be added or retained. Field errors stop the Resources transaction.
Update does not repeat the sibling-list admission check.
[PATCH decoding](../../frontend/pkg/frontend/external_auth.go#L437-L455) · [Merge Patch](../../arohcp-cosmos-client/apihelpers/coreapihelpers/apply_request_body.go#L39-L55) · [Rule iteration](../../internal/validation/validate_externalauth.go#L319-L324) · [Slice validation](../../vendor/k8s.io/apimachinery/pkg/api/validate/each.go#L50-L71) · [Update cases](../../internal/validation/validate_externalauth_comprehensive_test.go#L775-L850) · [Frontend replacement fixture](../../test-integration/frontend/artifacts/FrontendCRUD/ExternalAuth/update-with-validation-rule/06-httpReplace-externalauth/externalauth.json)

There is no semantic no-op shortcut: an accepted request creates a fresh Update
operation and ETag-replaces the resource in one subscription-partition batch,
even for unchanged writable properties. PUT returns 200 and PATCH returns 202,
both with the transaction's resource body. No provider document or external resource
is mutated by this handler. Admission resets
`ServiceProviderProperties.UpdateOperationCompletionDeadline` to request time + 30m
before the transactional replace; it also rejects updates of a deleting resource.

| Object | Fields Written |
|--------|---------------|
| `ExternalAuth` | <ul><li>`Properties.*` (from request)</li><li>`SystemData.LastModifiedAt`, `LastModifiedBy`, `LastModifiedByType`</li><li>Read-only fields copied from old via `CopyReadOnlyExternalAuthValues`: `ProxyResource`, `CosmosMetadata`, `Properties.ProvisioningState`, `ServiceProviderProperties`, `Status`</li><li>`ServiceProviderProperties.ActiveOperationID` = new operation's `ResourceID.Name`</li><li>`Properties.ProvisioningState` = `Accepted`</li></ul> |
| `Operation` | <ul><li>`Request` = `Update`</li><li>`ExternalID` = external auth ARM resource ID</li><li>`InternalID` = empty</li><li>`Status` = `Accepted`</li></ul> |

---

### DELETE ExternalAuth

**Path:** `DELETE .../externalAuths/{name}`
**Handler:** `addDeleteExternalAuthToTransaction` ([external_auth.go](../../frontend/pkg/frontend/external_auth.go))
**Write method:** Transactional batch

The route returns 204 for a missing resource; otherwise it checks resource/parent provisioning-state conflicts and returns 202 after the atomic transaction. Cancellation includes nested-resource operations. Existing deletion timestamps are preserved, and the helper is also usable in a parent-delete transaction without response-header callbacks.

As with explicit node-pool deletion, target `Deleting` or parent `Provisioning`/`Deleting` conflicts; the parent deletion timestamp is not a gate. Unlike node-pool deletion, there is no sibling-count admission check. The transaction records intent only; backend controllers perform external cleanup.

| Object | Fields Written |
|--------|---------------|
| `ExternalAuth` | <ul><li>`ServiceProviderProperties.DeletionTimestamp` = now (if nil)</li><li>`ServiceProviderProperties.DeleteOperationCompletionDeadline` = now + 30m</li><li>`ServiceProviderProperties.ActiveOperationID` = new operation's `ResourceID.Name`</li><li>`Properties.ProvisioningState` = `Deleting`</li></ul> |
| `Operation` | <ul><li>`Request` = `Delete`</li><li>`ExternalID` = external auth ARM resource ID</li><li>`InternalID` = empty</li><li>`Status` = `Deleting`</li></ul> |
| Canceled `Operation`s | <ul><li>Active operations on the external auth and nested resources get `Status` = `Canceled`, `LastTransitionTime` = now and `Error` = Canceled / "This operation was superseded by another"</li></ul> |

Each accepted attempt, including cascades, writes
`ServiceProviderProperties.DeleteOperationCompletionDeadline = now + 30m` in the
same resource/operation transaction, preserving existing deletion timestamps.
The parent cluster cascade skips children whose deletion timestamp is already set,
preserving their existing operation and deadline rather than renewing them.
See [deadline ownership](#operation-deadlines-and-ownership).

---

### POST RequestAdminCredential

**Path:** `POST .../requestadmincredential`
**Handler:** `ArmResourceActionRequestAdminCredential` ([frontend.go](../../frontend/pkg/frontend/frontend.go))
**Write method:** Transactional batch (single item)

| Object | Fields Written |
|--------|---------------|
| `Operation` | <ul><li>`Request` = `RequestCredential`</li><li>`ExternalID` = parent cluster ARM resource ID</li><li>`InternalID` = empty</li><li>`Status` = `Accepted`</li><li>`SystemAdminCredentialRequest.CertificateSigningRequest` = validated request CSR</li><li>`TenantID`, `ClientID`, `NotificationURI` (from headers)</li></ul> |

The frontend validates the certificate signing request supplied by the September
2026 preview or either stable adapter. Earlier registered adapters cannot
supply the required request. Both credential actions read the cluster and require a
terminal provisioning state, a Cluster Service ID and a clear revocation marker.
An active revocation returns a conflict. On acceptance the request handler commits
the operation and returns 202. Backend controllers own dispatch, issuance observation
and operation completion. [Stable adapter](../../internal/azureapi/v20261001/admincredential_methods.go)

The backend waits for the control-plane namespace to create the credential desires. The operation monitor observes the credential request and records success on `Issued=True`. [Desire creation](../../backend/pkg/controllers/cluster/credentialrequest/creation/desires_creator.go#L162-L182) · [Issuance observation](../../backend/pkg/controllers/cluster/credentialrequest/operations/operation_request_credential.go#L105-L153)

On a successful operation-result GET, the frontend live-reads the referenced issued request, the cluster API URL and the default ServiceProviderCluster. It returns the signed client certificate and includes CA data when the provider bundle is nonempty. With an empty bundle the client uses its system trust roots. The caller retains the private key. [Result handler](../../frontend/pkg/frontend/frontend.go#L1207-L1233) · [Result assembly](../../frontend/pkg/frontend/frontend.go#L1290-L1337) · [Kubeconfig builder](../../internal/systemadmincredential/kubeconfig.go#L39-L65)

The credential lifecycle test submits a valid CSR through the September 2026 preview API and expects HTTP 409 while the cluster is deploying. After observing cluster `Succeeded`, it requests credentials again and checks that the returned client configuration has nonempty CA data and TLS verification enabled. [Deploying and terminal states](../../test/e2e/admin_credential_lifecycle.go#L126-L165) · [Post-provisioning checks](../../test/e2e/admin_credential_lifecycle.go#L179-L207)

---

### POST RevokeCredentials

**Path:** `POST .../revokecredentials`
**Handler:** `ArmResourceActionRevokeCredentials` ([frontend.go](../../frontend/pkg/frontend/frontend.go))
**Write method:** Transactional batch (canceled ops + operation + cluster replace)

| Object | Fields Written |
|--------|---------------|
| `Cluster` | <ul><li>`ServiceProviderProperties.RevokeCredentialsOperationID` = new operation's `OperationID.Name`</li></ul> |
| `Operation` | <ul><li>`Request` = `RevokeCredentials`</li><li>`ExternalID` = parent cluster ARM resource ID</li><li>`InternalID` = `*cluster.ServiceProviderProperties.ClusterServiceID`</li><li>`Status` = `Accepted`</li><li>`TenantID`, `ClientID`, `NotificationURI` (from headers)</li></ul> |
| Canceled `Operation`s | <ul><li>Active `RequestCredential` operations on this cluster only get `Status` = `Canceled`, `LastTransitionTime` = now and `Error` = Canceled / "This operation was superseded by another"</li></ul> |

The [active-operation query and batch writer](../../arohcp-cosmos-client/storage/corecosmosstorage/operation_status.go#L34)
uses the handler’s exact cluster and request-type filters. It calls
[`CancelOperation`](../../arohcp-cosmos-client/apihelpers/coreapihelpers/operation.go#L24)
on a copy of each selected operation and queues its replacement. The
[credential dispatcher](../../backend/pkg/controllers/cluster/credentialrequest/operations/dispatch_request_credential.go#L118)
uses the same field updates when it sees a revoke marker on a later pass,
and persists that cancellation in a standalone operation replacement. The operation
create, cluster ETag replacement and canceled-operation replacements share one
subscription-partition transaction. No `ActiveOperationID` or provisioning-state
change is made to the cluster. The frontend returns 202 without revoking external
credentials itself; the revocation marker blocks subsequent credential actions
until backend processing clears it.

### Admin API: GET BackupSchedule

**Path:** `GET /admin/v1/hcp/subscriptions/{subscriptionId}/resourcegroups/{resourceGroupName}/providers/microsoft.redhatopenshift/hcpopenshiftclusters/{resourceName}/backupschedules`
**Handler:** `HCPGetBackupScheduleHandler` ([backups.go](../../admin/server/handlers/hcp/backups.go))

| | Object | Fields |
|---|--------|--------|
| Read | `Cluster` | `ResourceID` (live-read existence check and target cluster context) |
| Read | `ServiceProviderCluster` | <ul><li>`Spec.BackupScheduleState` (returned as schedule state; defaults to `Enabled` if empty)</li><li>`Status.ManagementClusterResourceID` (precondition: must not be nil)</li></ul> |
| Read | `ReadDesire` (kube-applier DB) | <ul><li>`Tags[backupschedule]` (filter), `Spec.TargetItem.Name` (schedule name)</li><li>`Status.KubeContent` (Velero `Schedule.Status.LastBackup`, `Status.Phase` and **`Spec.Paused`**)</li></ul> |

No writes to Cosmos Resources container.

### Admin API: PATCH BackupSchedule

**Path:** `PATCH /admin/v1/hcp/subscriptions/{subscriptionId}/resourcegroups/{resourceGroupName}/providers/microsoft.redhatopenshift/hcpopenshiftclusters/{resourceName}/backupschedules`
**Handler:** `HCPPatchBackupScheduleHandler` ([backups.go](../../admin/server/handlers/hcp/backups.go))

| Object | Fields Written |
|--------|---------------|
| `ServiceProviderCluster` | <ul><li>**`Spec.BackupScheduleState`** = `Enabled` or `Disabled` (from request body; other values rejected)</li></ul> |

Live-reads the cluster and provider document, then replaces the provider with its read ETag; there is no cross-document transaction or retry loop in this handler. GET backup endpoints require placement and an available kube-applier client, list tagged ReadDesires, decode mirrored Velero objects, and check iterator errors. Missing placement or a nil client returns PreconditionFailed/InvalidResource; client-resolution errors are returned separately rather than converted to that absence response. PATCH does not require placement or a non-deleting cluster.

### Admin API: GET OnDemandBackups

**Path:** `GET /admin/v1/hcp/subscriptions/{subscriptionId}/resourcegroups/{resourceGroupName}/providers/microsoft.redhatopenshift/hcpopenshiftclusters/{resourceName}/backups`
**Handler:** `HCPGetOnDemandBackupsHandler` ([backups.go](../../admin/server/handlers/hcp/backups.go))

| | Object | Fields |
|---|--------|--------|
| Read | `Cluster` | <ul><li>`ResourceID` (resolves the target cluster context)</li></ul> |
| Read | `ServiceProviderCluster` | <ul><li>`Status.ManagementClusterResourceID` (precondition: must not be nil)</li></ul> |
| Read | `ReadDesire` (kube-applier DB) | <ul><li>`Tags` (filtered to `ondemandbackup`)</li><li>`ResourceID.Name` (on-demand backup name, prefix trimmed)</li><li>`Status.KubeContent` (Velero `Backup` status: `Phase`, `StartTimestamp`, `CompletionTimestamp`; plus the `hcp-cluster-kms-key-fingerprint` annotation)</li></ul> |

No writes to Cosmos Resources container.

### Admin API: POST ControlPlaneVersionPin

**Path:** `POST /admin/v1/hcp/subscriptions/{subscriptionId}/resourcegroups/{resourceGroupName}/providers/microsoft.redhatopenshift/hcpopenshiftclusters/{resourceName}/controlplaneversionpin`
**Handler:** `HCPVersionPinHandler` ([controlplaneversionpin.go](../../admin/server/handlers/hcp/controlplaneversionpin.go))

| | Object | Fields |
|---|--------|--------|
| Read | `Cluster` | <ul><li>`ServiceProviderProperties.DeletionTimestamp` (rejects requests for deleting clusters)</li><li>`CustomerProperties.Version.ID` (cluster release line, used to reject cross-minor pins)</li><li>`CustomerProperties.Version.ChannelGroup` (used to reject an auto-release threshold for nightly clusters)</li></ul> |
| Read | `ServiceProviderCluster` | <ul><li>`Status.ControlPlaneVersionHistory` (plain `x.y.z` targets only: newest-first control-plane history; pins at or above the latest entry are allowed, while lower targets require the immediately previous distinct `Completed` version; prerelease targets bypass this history check)</li><li>Full document for preservation of other fields; never created by this endpoint</li></ul> |

| Object | Fields Written |
|--------|---------------|
| `ServiceProviderCluster` | <ul><li>**`Spec.PinnedVersion.ExactVersion`** = parsed semver from request, or nil to clear</li><li>**`Spec.PinnedVersion.UntilExactVersion`** = parsed semver from request, or nil</li></ul> |

The request body must contain exactly one JSON object. Top-level `null`, other
non-object values, unknown fields and trailing data return HTTP 400 before any
database access. Whitespace around the object and explicit null version fields
inside a clear request are accepted.

Both setting and clearing a pin return HTTP 409 if the cluster is being deleted
or its provider document is missing; neither operation creates that document.
Setting a pin on a nightly cluster is allowed without `untilExactVersion`;
the shared validator rejects a threshold on a nightly channel with HTTP 400,
so the per-cluster pin must be cleared explicitly. Setting a
prerelease target skips control-plane rollback-history validation because its
SemVer ordering does not establish payload age. SemVer syntax, no build metadata,
release-line and `untilExactVersion` checks still apply. For a plain `x.y.z` target,
a pin equal to or above the latest control-plane history version holds or
advances the cluster. A lower stable target requires the immediately previous distinct
`Completed` version and otherwise returns HTTP 400 before any write. Partial
attempts and repeated latest-version entries are skipped when selecting that
rollback target. Without mirrored control-plane history, the pin is accepted
because there is no observed version against which to classify a rollback.
The latest observed history entry and each `Completed` entry examined for a
rollback must not contain build metadata; these entries return HTTP 400 because
semantic-version comparisons ignore `+build`.
Neither guest version history nor `Status.ControlPlaneVersion.ActiveVersions`
substitutes for control-plane history. Clearing a pin does not require
observed history. The [rollout implementation plan](../controllers/fleet-control-plane-version-rollout-implementation-plan.md#9-implementation-status-and-follow-ups)
records support in 4.22 and backports to 4.20 and 4.21. The
[admin reference](../../admin/README.md#version-pins) links the backports and Azure CPO
image overrides for earlier patch releases. The [handler](../../admin/server/handlers/hcp/controlplaneversionpin.go#L257)
uses the history actually mirrored for this cluster. The field may be
absent before observation or when the deployed management-cluster HyperShift
operator predates support. The hosted cluster's minor version alone does not
establish which rollback targets are safe once control-plane history is available.

All other `Spec` and `Status` fields are preserved via `DeepCopy`
before modification; replacement uses the read document's ETag. If another writer
changes the document before replacement, the handler returns HTTP 409 `Conflict`
with a retry message, preserving the concurrent update. Both set and clear
requests leave retrying to the caller. The endpoint stores pin intent. After desired-version assignment, only an exact match in the [backend release allowlist](#hostedclusterreleaseimagesmanagement) selects out-of-band delivery.

Unlike the bulk per-cluster endpoint, the single-cluster handler does not short-circuit an
already identical pin: it repeats target validation and ETag replacement. An
identical request can therefore encounter newly observed rollback constraints
or a concurrent-write conflict rather than being an unconditional no-op.

### Admin API: POST FleetControlPlaneVersionPin

**Path:** `POST /admin/v1/versionrollouts/{channel}/controlplaneversionpin`
**Handler:** `FleetControlPlaneVersionPinHandler` ([fleetcontrolplaneversionpin.go](../../admin/server/handlers/hcp/fleetcontrolplaneversionpin.go))

| | Object | Fields |
|---|--------|--------|
| Read | `Cluster` (all regional partitions) | `ID`, `ServiceProviderProperties.DeletionTimestamp`, `CustomerProperties.Version.ChannelGroup` determine live channel membership; `CustomerProperties.Version.ID` validates each changed pin's requested release line. |
| Read | `ServiceProviderCluster` (all regional partitions) | `ResourceID.Parent` joins the backing cluster; `Spec.ControlPlaneVersion.DesiredVersion`, or the oldest completed `Status.ControlPlaneVersion.ActiveVersions` entry, determines the effective minor. `Spec.PinnedVersion` identifies unchanged pins. `Status.ControlPlaneVersionHistory` validates changed plain `x.y.z` targets, not prerelease targets. The full document and ETag are retained for replacement. |

| Object | Fields Written |
|--------|---------------|
| `ServiceProviderCluster` | **`Spec.PinnedVersion.ExactVersion`** and **`Spec.PinnedVersion.UntilExactVersion`** = parsed request versions, or nil to clear. Identical pins are not rewritten. No provider or fleet rollout document is created. |

The handler consumes all list pages and validates every changed pin before any
write. Invalid JSON/channel/version inputs fail with HTTP 400. Per-cluster
validation failures return HTTP 400 with cluster resource IDs in error details
and leave all documents unchanged. Listing failures, a provider document with
no cluster resource ID, or a completed active-version entry without a version
also make no writes; the malformed active-version entry returns HTTP 500.
Deleting clusters, orphaned documents, and unknown channel groups/minors are
excluded using the same membership rules as rollout controllers. Active versions
are used only for membership; they do not authorize rollback targets.

Changed pins use the [single-cluster version-pin rules](#admin-api-post-controlplaneversionpin),
including the prerelease-target exemption from rollback-history validation.
An already identical pin is a no-op even after rollback has completed or history
has become unavailable. Clear operations require no observed history.

Each write preserves other fields with `DeepCopy` and uses the selected ETag.
Writes are independent, not a transaction: a failure preserves that cluster's
concurrent update, subsequent writes continue, and the response counts successful,
unchanged, and failed documents and lists failed cluster IDs. HTTP 409 represents
ETag conflicts; any other write failure takes precedence with HTTP 500. No
automatic retries or compensating writes occur. Counts describe pin persistence,
not rollback completion. Selection covers existing regional resources only and
is recomputed on each request; this creates no policy for future clusters.

---

### Admin API: POST RolloutVersionPin

`POST /admin/v1/versionrollouts/{channel}/pinnedversion` sets or clears a channel policy that assignment can use for initial installs, requested minor changes and existing members.
The [router](../../admin/server/server/admin.go) gives the
[handler](../../admin/server/handlers/hcp/rolloutversionpin.go) the **Fleet** client.
It gets the named `ControlPlaneVersionRollout`, copies it and ETag-replaces only
`Spec.PinnedVersion.{ExactVersion,UntilExactVersion}`. Even an identical request
attempts replacement. A missing rollout returns 404, an ETag conflict returns
409 for caller retry, and other storage failures return 500. A 200 response
reports the stored pin or `{}` after a clear. The request makes one document
write. It creates no per-cluster pin, ARM operation or external upgrade policy.

The [channel parser](../../admin/server/handlers/hcp/fleetcontrolplaneversionpin.go)
requires an allowed group (stable, fast, candidate or nightly) and canonical
major.minor. The [shared decoder and validator](../../admin/server/handlers/hcp/controlplaneversionpin.go)
require a single JSON object, reject unknown fields and build metadata, and
require the exact version to match the channel's release line. A prerelease
exact version is valid. An optional threshold must be on the same line and at
least the exact version. Nightly channels reject thresholds. Omitting or
nulling both fields clears the pin. Invalid requests return 400 before storage
access. This endpoint validates against the channel and reads no cluster history.
The [Fleet client](../../arohcp-cosmos-client/storage/fleetcosmosstorage/fleet_client.go#L129-L140) validates the replacement against the [rollout name and profile](../../arohcp-cosmos-client/validation/validate_control_plane_version_rollout.go#L35-L59). The [generated copy](../../arohcp-cosmos-client/api/fleetapi/zz_generated.deepcopy.go#L94-L105) copies pin state before mutation. See the [handler cases](../../admin/server/handlers/hcp/rolloutversionpin_test.go).

The [assignment controllers](#backend-fleet-control-plane-version-rollout) read
this single policy on reconciliation. The
[bulk endpoint](#admin-api-post-fleetcontrolplaneversionpin) writes individual
provider pins for a snapshot of existing members.

### Other admin writes and external actions

The [admin router](../../admin/server/server/admin.go) wires these actions in
addition to backup and version-pin handlers above. Cluster-scoped suffixes use
the [HCP resource route prefix](../../admin/server/middleware/hcpresourceid.go).
None creates an ARM operation record or a cross-container transaction.

| Method/path | Handler, writes and downstream intent |
|---|---|
| POST HCP `/desiredcontrolplanesize` | [Handler](../../admin/server/handlers/hcp/desiredcontrolplanesize.go) validates the optional tier (an explicit empty string is rejected), gets or creates the Resources `ServiceProviderCluster`, then separately replaces `Spec.DesiredHostedClusterControlPlaneSize`. Omitting size clears the SRE override; update dispatch applies effective configuration to Cluster Service and `DesiredControlPlaneSize` records confirmation. |
| POST `/admin/v1/stamps/{stampIdentifier}/approval` | [Handler](../../admin/server/handlers/stamp/stamp_approval.go) replaces Fleet `Stamp.Status.Conditions[Approved]` with the requested boolean, reason and message; unchanged requests are no-ops. ETag conflicts return 409. Fleet registration controllers consume approval; the action does not create Azure infrastructure. |
| PUT `/admin/v1/stamps/{stampIdentifier}/managementclusters/{managementClusterName}/schedulingpolicy` | [Handler](../../admin/server/handlers/stamp/managementclusterschedulingpolicy.go) validates the enum and ETag-replaces Fleet `ManagementCluster.Spec.SchedulingPolicy`. Placement and provision-shard registration consume the new policy; no immediate AKS mutation. |
| GET `/admin/v1/stamps/{stampIdentifier}/managementclusters/{managementClusterName}/scheduling` | The [handler](../../admin/server/handlers/stamp/managementclusterscheduling.go#L39-L69) verifies the management cluster exists, then returns the Fleet scheduling singleton’s stored `Status`. Either missing document returns 404. |
| GET `/admin/v1/hcpresourcerequirements/{name}` | The [handler](../../admin/server/handlers/hcpresourcerequirements/handler.go#L38-L52) returns the named Fleet requirements document’s stored `Status`, or 404 if it is absent. |
| POST HCP `/breakglass` | [Session creation](../../admin/server/handlers/hcp/breakglass/create.go) validates the access group and TTL, then creates a Kubernetes Session with its owner, HCP and management-cluster references. Sessiongate reconciles it asynchronously. |
| GET HCP `/breakglass/{sessionName}/kubeconfig` | [Handler](../../admin/server/handlers/hcp/breakglass/kubeconfig.go) reports a pending session or returns connection configuration for a ready session with a recorded expiry. |
| GET HCP `/cosmosdump` | The [handler](../../admin/server/handlers/cosmosdump/dump_cosmos.go#L35-L50) logs the [Resources root, descendants and related operations](../../internal/serverutils/dump_data.go#L58-L132), including nested and terminal operations. It supplies [nil for both per-management-cluster inputs](../../admin/server/handlers/cosmosdump/dump_cosmos.go#L39-L48) and returns HTTP 200 with `{}` on success. |
| GET HCP `/billingdump` | The [handler](../../admin/server/handlers/cosmosdump/dump_cosmos.go#L61-L76) reads the cluster UID from Resources and [logs its Billing document](../../internal/serverutils/dump_data.go#L216-L243). A missing cluster, empty UID or missing Billing document skips logging. Success returns HTTP 200 with `{}`. |
| GET HCP `/serialconsole` | [Handler](../../admin/server/handlers/hcp/serialconsole.go) reads VM boot diagnostics for the cluster’s managed resource group. The request leaves VM configuration and Cosmos state intact. |
| PUT/DELETE `/admin/v1/alertprocessingrules/{name}` | [Handlers](../../admin/server/handlers/alertmanagement/alertprocessingrules.go), registered only with an alert-processing client, directly create/update or delete Azure alert-processing rules in the configured resource group. This is an admin external effect, not a controller or Cosmos write. |
| GET `/admin/v1/alertprocessingrules` and `/{name}` | [Handlers](../../admin/server/handlers/alertmanagement/alertprocessingrules.go) list all pages or read one rule in the configured resource group, without a purpose-tag filter. Responses summarize Azure state; no Cosmos write. |

The size handler differs from the single-cluster pin handler: it does **not** read the parent
Cluster or reject deletion before its singleton get-or-create. A missing
provider may be created independently of the later size replacement, with no
rollback if that second write fails. Its single JSON decode accepts omitted or
null `size` (including a top-level null body) as a clear; unlike pin decoding, it
does not reject unknown fields or check for trailing JSON values. Nonempty tiers
are case-sensitive. Backup PATCH also uses a single decode, requires an existing
Cluster and provider, and has no deletion gate. These handlers persist desired
configuration, not confirmed external size or backup execution.

Stamp approval requires nonempty reason and message; omitted `approved` means
false. It skips replacement only when status, reason and message all match.
Scheduling-policy PUT accepts `Schedulable` or `Unschedulable` and still replaces
an identical policy. Both pass the preserved documents through Fleet's update
validation and ETag checks. No handler retries an ETag conflict internally.

[Admin client construction](../../admin/server/cmd/server/options.go) supplies
the same explicit unlimited `admin` RU bucket to Resources, Billing, Fleet and
per-management-cluster kube-applier clients. Fleet-wide pinning nevertheless
writes **Resources** provider documents, not Fleet rollout documents. Backup
GETs read Resources plus the placement-selected kube-applier container; they do
not query Velero directly or establish observation freshness.

Session creation reads observed placement and the control-plane namespace from the
Resources provider singleton, then resolves the AKS resource ID from the Fleet
ManagementCluster. Both records must supply their inputs before the admin handler
can create the Session. Its 202 response acknowledges that Kubernetes write.
Sessiongate owns readiness and expiry. [Session lifecycle](#sessioncontrolplanecontroller)

Alert-rule PUT builds an Azure suppression definition from the requested scopes,
alert and time window. It requires a description or incident identifier and at
least one configured AMW among the scopes. Azure executes the rule. DELETE
acknowledges success after the SDK call succeeds. [Alert rule handlers](../../admin/server/handlers/alertmanagement/alertprocessingrules.go)

### Fleet registration writes and admin projection

The [Fleet registration CLI](../../fleet/cmd/register/cmd.go) creates or replaces
the parent Stamp before registering its ManagementCluster singleton; these are
separate Fleet-container writes, not an atomic transaction. An existing management
cluster retains its scheduling policy while registration refreshes supplied status
configuration, including `KubeApplierCosmosContainerName` and
`KubeApplierCosmosContainerMaxScale`. The [required CLI flag and validation](../../fleet/cmd/register/options.go)
require positive `--kube-applier-cosmos-container-max-scale` (RU/s). The
[registration values](../../fleet/registration/values.yaml) pass the same configured
autoscale maximum used to provision the kube-applier Cosmos container. The
[pipeline](../../fleet/registration/pipeline.yaml) waits for AdminAPI deployment
before registration backfills the field, preventing an older writer from dropping it.
This records configuration; it does not query Azure throughput or resize Cosmos.

[Management-cluster storage validation](../../arohcp-cosmos-client/validation/validate_management_cluster.go)
requires the maximum to be at least one on every create and update, including an
unrelated update that carries an unchanged legacy zero. Re-registration must
backfill a positive value before such ManagementCluster replacements can succeed.
A controller replacing the parent’s status passes through the same validation.
Its child [Controller status document](../../arohcp-cosmos-client/storage/fleetcosmosstorage/fleet_client.go#L175)
has a separate CRUD client. Registration can update the maximum. The
[admin management-cluster projection](../../admin/server/handlers/stamp/managementcluster.go)
exposes it as `status.kubeApplierCosmosContainerMaxScale` (omitted for zero), without
writing Fleet. The backend uses registration's maximum when constructing a new
limited MC-container budget; an already-cached budget is not refreshed. Projection fails if the
document lacks its resource ID, AKS ID, public DNS zone ID or Cluster Service
provision-shard ID; a newly registered document is not necessarily readable
through this admin response before those fields are populated. Registration is a CLI writer,
not an additional controller in the census.

The [Cluster Service conversion](../../internal/ocm/convert.go) lowercases a
customer-managed etcd KMS active-key vault name when constructing the CS payload;
it does not rewrite the ARM request or create a Key Vault. Static managed-identity
type validation reports errors at `identity.type`, not `identity.state`, through
[cluster validation](../../internal/validation/validate_cluster.go).

## 2. Complete Controller Catalog

The catalog contains **170 concrete controller entries**: 137 backend instances, 10 fleet controllers,
three kube-applier controller types, 15 management-agent controllers/watchers,
two sessiongate controllers, one shared union-informer controller and two SWIFT recorder observers. Dynamic
validation and metrics instances are listed individually; dynamically created
Kubernetes read controllers are described once. Optional, legacy and example
controllers remain in the inventory. External operators are boundaries, not counted
as in-repo controllers. Generic watching/operation wrappers, HTTP servers, informer
factories, leader election and Prometheus collectors are infrastructure rather than
additional business controllers.
Runtime instance counts depend on enablement and placement. The shared union type runs in two services,
the kube-applier reader is instantiated per requested read, and the enabled SWIFT recorder DaemonSet runs its observers on selected Linux SWIFTv2 nodes.
The four [frontend admission informers](#admission-caches-and-startup) are likewise
infrastructure, not additional controller catalog entries.

The source census is reconciled against the backend's
[zone registrations and actual Run dispatch](../../backend/pkg/app/controller_registry.go),
the [Fleet registry](../../fleet/pkg/manager/controller_registry.go), and the
startup paths below, rather than counting Markdown headings (some field-level
entries are expanded again in the lifecycle catalog).

| Source inventory | Concrete count and exclusions |
|---|---|
| Backend zones | Billing 3; cluster 79 (including the alert-episode reader); clusterresources 1; cosmosmigration 2; datadump 1; external auth 14; metrics 8; mismatch 3; node pool 24; Azure deployment-stack desires 1: **136**. Validation and metrics runtime instances are counted separately. |
| Backend supporting controller | Azure SKU cached reader: **1**. Union informer management is counted once in the shared row, not again here. |
| Fleet | **10** service-specific entries; the eleventh launch entry is the shared union controller. Node-pool planning is feature-gated. |
| Kube-applier | **3** controller types: ApplyDesire, read-informer manager and dynamically instantiated Kubernetes reader. Desire-metric collectors are instrumentation, not additional reconcilers. |
| Management-agent | **15** controller/watcher types, including optional KSM, AMA network policy and monitor translation. |
| Sessiongate | **2** controllers; servers, proxy handlers and leader election are excluded. |
| SWIFT recorder | **2** diagnostic observers in the management-cluster DaemonSet. Their summaries provide operational and test evidence. |
| Shared | **1** union kube-applier informer controller type, instantiated by backend and Fleet. |

Removed dump/credential/UID-backfill implementations are not counted as live or
optional controllers. Management-agent registers the `acm-uninstall` controller
under leader election; external ACM/MCE operators are not repository controllers. Generic watching, operation, cache-sync and single-worker
adapters remain wrappers; external operators remain boundary nodes.

### Source-to-startup census

Each row is one concrete catalog entry, not one goroutine. Constructors identify
the implementation and, for dynamic validations/metrics, the injected behavior.
Registration includes worker counts and optional gates; startup order is not a
causal dependency. During construction,
[WithCacheSyncs](../../backend/pkg/controllers/controllerconfig/cache_sync.go#L30-L48)
records which informer caches the controller accesses. Its workers wait for those caches to sync before reconciling. Rows marked “union cache sync” pass `true` and also wait for the union informers. The backend [Run dispatcher](../../backend/pkg/app/controller_registry.go#L102)
and Fleet [Run dispatcher](../../fleet/pkg/manager/controller_registry.go#L92)
launch registered instances after their configured gates. The shared union type
is registered by both services but counted once. Kube-applier's reader type is
created by its informer manager per ReadDesire key; HTTP servers, metrics
collectors, cache factories and generic wrappers are not extra entries.

The other launch paths are [kube-applier](../../kube-applier/pkg/app/kube_applier.go#L215),
its [dynamic reader manager](../../kube-applier/pkg/controllers/read_desire_manager/controller.go#L329),
[management-agent leader election](../../mgmt-agent/cmd/options.go#L579), and
sessiongate's [data-plane launch](../../sessiongate/cmd/options.go#L337) and
[control-plane leader election](../../sessiongate/cmd/options.go#L350).

| Runtime name | Construction, gate and reconciliation evidence | Registration / launch input |
|---|---|---|
| `DataPlaneWorkloadIdentityOIDCFederationIntentController` | [NewDataPlaneWorkloadIdentityOIDCFederationIntentController](../../backend/pkg/controllers/cluster/dataplaneworkloads/identity_oidc_federation_intent_controller.go#L91)<br>[SyncOnce](../../backend/pkg/controllers/cluster/dataplaneworkloads/identity_oidc_federation_intent_controller.go#L116) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1487); 20 workers, union cache sync |
| `DataPlaneWorkloadIdentityOIDCFederationController` | [NewDataPlaneWorkloadIdentityOIDCFederationController](../../backend/pkg/controllers/cluster/dataplaneworkloads/identity_oidc_federation_controller.go#L119)<br>[needsWork](../../backend/pkg/controllers/cluster/dataplaneworkloads/identity_oidc_federation_controller.go#L155) · [SyncOnce](../../backend/pkg/controllers/cluster/dataplaneworkloads/identity_oidc_federation_controller.go#L260) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1488); 20 workers, union cache sync |
| `HCPAlertEpisodesCachedReader` | [NewCachedReader](../../backend/pkg/controllers/cluster/alertepisodes/cached_reader.go#L176) · [Run](../../backend/pkg/controllers/cluster/alertepisodes/cached_reader.go#L192) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1493); requires configured reader, one refresh loop |
| `FPAVirtualMachineResourceSKUsCachedReader` | [NewFPAVirtualMachineResourceSKUsCachedReaderController](../../backend/pkg/azure/cachedreader/virtual_machine_resource_skus_cached_reader.go#L143)<br>[SyncOnce](../../backend/pkg/azure/cachedreader/virtual_machine_resource_skus_cached_reader.go#L253) | [Binding](../../backend/pkg/azure/cachedreader/registration.go#L24); 20 workers |
| `CreateBillingDoc` | [NewCreateBillingDocController](../../backend/pkg/controllers/billing/create_billing_doc.go#L51)<br>[NeedsWork](../../backend/pkg/controllers/billing/create_billing_doc.go#L63) · [SyncOnce](../../backend/pkg/controllers/billing/create_billing_doc.go#L83) | [Binding](../../backend/pkg/controllers/billing/registration.go#L86); 20 workers, union cache sync |
| `OrphanedBillingCleanup` | [NewOrphanedBillingCleanupController](../../backend/pkg/controllers/billing/orphaned_billing_cleanup.go#L56)<br>[SyncOnce](../../backend/pkg/controllers/billing/orphaned_billing_cleanup.go#L171) | [Binding](../../backend/pkg/controllers/billing/registration.go#L85); 20 workers |
| `ReconcileBillingManagedResourceGroup` | [newReconcileBillingManagedResourceGroupSyncer](../../backend/pkg/controllers/billing/reconcile_billing_managed_resource_group.go#L48)<br>[needsWork](../../backend/pkg/controllers/billing/reconcile_billing_managed_resource_group.go#L83) · [SyncOnce](../../backend/pkg/controllers/billing/reconcile_billing_managed_resource_group.go#L90) | [Binding](../../backend/pkg/controllers/billing/registration.go#L87); 20 workers |
| `AcceptControlPlaneMinorVersion` | [NewAcceptControlPlaneMinorVersionController](../../backend/pkg/controllers/cluster/version/accept_control_plane_minor_version_controller.go#L49) · [SyncOnce](../../backend/pkg/controllers/cluster/version/accept_control_plane_minor_version_controller.go#L74) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1447-L1450); 20 workers, union cache sync |
| `HostedClusterReleaseImagesManagement` | [NewHostedClusterReleaseImagesManagementController](../../backend/pkg/controllers/cluster/hostedcluster/hosted_cluster_release_images_management_controller.go#L75)<br>[needsWork](../../backend/pkg/controllers/cluster/hostedcluster/hosted_cluster_release_images_management_controller.go#L117) · [SyncOnce](../../backend/pkg/controllers/cluster/hostedcluster/hosted_cluster_release_images_management_controller.go#L121) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1411); 20 workers, union cache sync |
| `ActualHostedCluster` | [NewActualHostedClusterController](../../backend/pkg/controllers/cluster/hostedcluster/actual_hosted_cluster_controller.go#L68)<br>[SyncOnce](../../backend/pkg/controllers/cluster/hostedcluster/actual_hosted_cluster_controller.go#L101) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1453); 20 workers, union cache sync |
| `BackupSchedule` | [NewBackupScheduleController](../../backend/pkg/controllers/cluster/backups/schedule_controller.go#L58)<br>[SyncOnce](../../backend/pkg/controllers/cluster/backups/schedule_controller.go#L113) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1479); 20 workers, union cache sync |
| `ClusterBaseDomainPrefixSync` | [NewClusterBaseDomainPrefixSyncController](../../backend/pkg/controllers/cluster/properties/cluster_base_domain_prefix_sync.go#L49)<br>[needsWork](../../backend/pkg/controllers/cluster/properties/cluster_base_domain_prefix_sync.go#L76) · [SyncOnce](../../backend/pkg/controllers/cluster/properties/cluster_base_domain_prefix_sync.go#L88) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1451); 20 workers, union cache sync |
| `ClusterChildResourcesCleanupController` | [NewClusterChildResourcesCleanupController](../../backend/pkg/controllers/cluster/deletion/cluster_child_resources_cleanup_controller.go#L60)<br>[NeedsWork](../../backend/pkg/controllers/cluster/deletion/cluster_child_resources_cleanup_controller.go#L105) · [SyncOnce](../../backend/pkg/controllers/cluster/deletion/cluster_child_resources_cleanup_controller.go#L111) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1473); 20 workers, union cache sync |
| `ClusterClusterServiceCreate` | [NewClusterClusterServiceCreateController](../../backend/pkg/controllers/cluster/creation/cluster_cluster_service_create_controller.go#L78)<br>[needsWork](../../backend/pkg/controllers/cluster/creation/cluster_cluster_service_create_controller.go#L133) · [SyncOnce](../../backend/pkg/controllers/cluster/creation/cluster_cluster_service_create_controller.go#L162) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1439); 20 workers |
| `ClusterClusterServiceDeleteDispatch` | [NewClusterClusterServiceDeleteDispatchController](../../backend/pkg/controllers/cluster/deletion/cluster_cluster_service_delete_dispatch_controller.go#L75)<br>[NeedsWork](../../backend/pkg/controllers/cluster/deletion/cluster_cluster_service_delete_dispatch_controller.go#L107) · [SyncOnce](../../backend/pkg/controllers/cluster/deletion/cluster_cluster_service_delete_dispatch_controller.go#L120) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1470); 20 workers, union cache sync |
| `ClusterClusterServiceUpdateDispatch` | [NewClusterClusterServiceUpdateDispatchController](../../backend/pkg/controllers/cluster/update/cluster_cluster_service_update_dispatch_controller.go#L70) · [NewClusterClusterServiceUpdateDispatchSyncer](../../backend/pkg/controllers/cluster/update/cluster_cluster_service_update_dispatch_controller.go#L99)<br>[needsWork](../../backend/pkg/controllers/cluster/update/cluster_cluster_service_update_dispatch_controller.go#L116) · [SyncOnce](../../backend/pkg/controllers/cluster/update/cluster_cluster_service_update_dispatch_controller.go#L129) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1475); 20 workers |
| `ClusterCredentialDeletionMarkerController` | [NewClusterCredentialDeletionMarkerController](../../backend/pkg/controllers/cluster/deletion/cluster_credential_deletion_marker_controller.go#L51)<br>[NeedsWork](../../backend/pkg/controllers/cluster/deletion/cluster_credential_deletion_marker_controller.go#L87) · [SyncOnce](../../backend/pkg/controllers/cluster/deletion/cluster_credential_deletion_marker_controller.go#L91) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1472); 20 workers |
| `ClusterDNSAllocation` | [NewDNSAllocationController](../../backend/pkg/controllers/cluster/dns/allocation_controller.go#L50)<br>[SyncOnce](../../backend/pkg/controllers/cluster/dns/allocation_controller.go#L91) · [needsWork](../../backend/pkg/controllers/cluster/dns/allocation_controller.go#L140) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1412); 20 workers |
| `ClusterDNSBackfill` | [NewBackfillController](../../backend/pkg/controllers/cluster/dns/backfill.go#L83)<br>[SyncOnce](../../backend/pkg/controllers/cluster/dns/backfill.go#L119) · [needsWork](../../backend/pkg/controllers/cluster/dns/backfill.go#L191) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1413); 20 workers, union cache sync |
| `ClusterDegradedAggregator` | [NewClusterDegradedAggregatorController](../../backend/pkg/controllers/cluster/status/cluster_degraded_aggregator.go#L95) · [NewFirstObservedBadCache](../../backend/pkg/utils/statusutils/firstobservedbad.go#L53)<br>[SyncOnce](../../backend/pkg/controllers/cluster/status/cluster_degraded_aggregator.go#L150) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1455); 20 workers, union cache sync |
| `ClusterDeletionClusterServiceIDClearer` | [NewClusterClusterServiceIDClearerController](../../backend/pkg/controllers/cluster/deletion/cluster_cluster_service_id_clearer.go#L52)<br>[NeedsWork](../../backend/pkg/controllers/cluster/deletion/cluster_cluster_service_id_clearer.go#L81) · [SyncOnce](../../backend/pkg/controllers/cluster/deletion/cluster_cluster_service_id_clearer.go#L89) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1471); 20 workers |
| `ClusterDeletionController` | [NewClusterDeletionController](../../backend/pkg/controllers/cluster/deletion/cluster_deletion_controller.go#L61)<br>[NeedsWork](../../backend/pkg/controllers/cluster/deletion/cluster_deletion_controller.go#L115) · [SyncOnce](../../backend/pkg/controllers/cluster/deletion/cluster_deletion_controller.go#L130) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1474); 20 workers, union cache sync |
| `ClusterDenyAssignment` | [NewClusterDenyAssignmentController](../../backend/pkg/controllers/cluster/denyassignments/deny_assignment_controller.go#L60)<br>[SyncOnce](../../backend/pkg/controllers/cluster/denyassignments/deny_assignment_controller.go#L91) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1437); 20 workers, only when [`HasRealFPA`](../../backend/pkg/controllers/cluster/registration.go#L300) is true |
| `ClusterIdentitySync` | [NewClusterIdentitySyncController](../../backend/pkg/controllers/cluster/identity/cluster_identity_sync.go#L60)<br>[NeedsWork](../../backend/pkg/controllers/cluster/identity/cluster_identity_sync.go#L88) · [SyncOnce](../../backend/pkg/controllers/cluster/identity/cluster_identity_sync.go#L106) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1454); 20 workers, union cache sync |
| `ClusterPendingClusterServiceIDAssign` | [NewClusterPendingClusterServiceIDAssignController](../../backend/pkg/controllers/cluster/creation/cluster_pending_cluster_service_id_assign_controller.go#L42)<br>[needsWork](../../backend/pkg/controllers/cluster/creation/cluster_pending_cluster_service_id_assign_controller.go#L62) · [SyncOnce](../../backend/pkg/controllers/cluster/creation/cluster_pending_cluster_service_id_assign_controller.go#L69) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1438); 20 workers |
| `ClusterPropertiesSync` | [NewClusterPropertiesSyncController](../../backend/pkg/controllers/cluster/properties/cluster_properties_sync.go#L56)<br>[SyncOnce](../../backend/pkg/controllers/cluster/properties/cluster_properties_sync.go#L84) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1452); 20 workers, union cache sync |
| `ClusterRequirementsValidAggregator` | [NewClusterRequirementsValidAggregatorController](../../backend/pkg/controllers/cluster/status/cluster_requirements_valid_aggregator.go#L59)<br>[SyncOnce](../../backend/pkg/controllers/cluster/status/cluster_requirements_valid_aggregator.go#L84) · [needsWork](../../backend/pkg/controllers/cluster/status/cluster_requirements_valid_aggregator.go#L126) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1456); 20 workers |
| `ClusterValidationAlwaysSuccessValidation` | [NewNamedClusterValidationController](../../backend/pkg/controllers/cluster/validation/cluster_validation_controller.go#L95) · [NewAlwaysSuccessValidation](../../backend/pkg/utils/validationutils/always_success_validation.go#L36)<br>[SyncOnce](../../backend/pkg/controllers/cluster/validation/cluster_validation_controller.go#L134) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1443); 20 workers |
| `ClusterValidationAzureClusterManagedIdentitiesExistenceValidation` | [NewNamedClusterValidationController](../../backend/pkg/controllers/cluster/validation/cluster_validation_controller.go#L95) · [NewAzureClusterManagedIdentitiesExistenceValidation](../../backend/pkg/utils/validationutils/azure_cluster_mis_existence_validation.go#L34)<br>[SyncOnce](../../backend/pkg/controllers/cluster/validation/cluster_validation_controller.go#L134) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1461); 20 workers |
| `ClusterValidationAzureClusterResourceGroupExistenceValidation` | [NewNamedClusterValidationController](../../backend/pkg/controllers/cluster/validation/cluster_validation_controller.go#L95) · [NewAzureClusterResourceGroupExistenceValidation](../../backend/pkg/utils/validationutils/azure_cluster_resource_group_existence_validation.go#L31)<br>[SyncOnce](../../backend/pkg/controllers/cluster/validation/cluster_validation_controller.go#L134) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1460); 20 workers |
| `ClusterValidationAzureClusterVnetIntegrationSubnetSizeValidation` | [NewClusterValidationController](../../backend/pkg/controllers/cluster/validation/cluster_validation_controller.go#L86) · [NewNamedClusterValidationController](../../backend/pkg/controllers/cluster/validation/cluster_validation_controller.go#L95) · [NewAzureClusterVnetIntegrationSubnetSizeValidation](../../backend/pkg/utils/validationutils/azure_cluster_vnet_integration_subnet_size_validation.go#L52)<br>[SyncOnce](../../backend/pkg/controllers/cluster/validation/cluster_validation_controller.go#L134) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1465); 20 workers |
| `ClusterValidationAzureResourceProvidersRegistrationValidation` | [NewNamedClusterValidationController](../../backend/pkg/controllers/cluster/validation/cluster_validation_controller.go#L95) · [NewAzureResourceProvidersRegistrationValidation](../../backend/pkg/utils/validationutils/azure_rp_registration_validation.go#L32)<br>[SyncOnce](../../backend/pkg/controllers/cluster/validation/cluster_validation_controller.go#L134) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1459); 20 workers |
| `ClusterValidationContainerRegistryPullCredentialsPermissionValidation` | [NewNamedClusterValidationController](../../backend/pkg/controllers/cluster/validation/cluster_validation_controller.go#L95) · [NewContainerRegistryPullCredentialsPermissionValidation](../../backend/pkg/utils/validationutils/container_registry_pull_credentials_permission_validation.go#L39)<br>[SyncOnce](../../backend/pkg/controllers/cluster/validation/cluster_validation_controller.go#L134) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1464); 20 workers |
| `ClusterValidationControlPlaneIdentitiesPermissionsClusterValidation` | [NewNamedClusterValidationController](../../backend/pkg/controllers/cluster/validation/cluster_validation_controller.go#L95) · [NewControlPlaneIdentitiesPermissionsClusterValidation](../../backend/pkg/utils/validationutils/control_plane_identities_permissions_cluster_validation.go#L49)<br>[SyncOnce](../../backend/pkg/controllers/cluster/validation/cluster_validation_controller.go#L134) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1462); 20 workers |
| `ClusterValidationDataPlaneIdentitiesPermissionsValidation` | [NewNamedClusterValidationController](../../backend/pkg/controllers/cluster/validation/cluster_validation_controller.go#L95) · [NewDataPlaneIdentitiesPermissionsValidation](../../backend/pkg/utils/validationutils/data_plane_identities_permissions_validation.go#L57)<br>[SyncOnce](../../backend/pkg/controllers/cluster/validation/cluster_validation_controller.go#L134) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1463); 20 workers |
| `ControlPlaneActiveVersions` | [NewControlPlaneActiveVersionController](../../backend/pkg/controllers/cluster/version/control_plane_active_version_controller.go#L64)<br>[SyncOnce](../../backend/pkg/controllers/cluster/version/control_plane_active_version_controller.go#L99) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1444); 20 workers, union cache sync |
| `ControlPlaneVersionBestVersionSelection` | [NewBestVersionSelectionController](../../backend/pkg/controllers/cluster/version/rollout/best_version_controller.go#L49) · [NewCincinnatiBestVersionSelector](../../backend/pkg/controllers/cluster/version/rollout/cincinnati_selector.go#L44) · [NewDefaultRolloutConfig](../../backend/pkg/controllers/cluster/version/rollout/config.go#L93)<br>[SyncOnce](../../backend/pkg/controllers/cluster/version/rollout/best_version_controller.go#L72) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1415); 20 workers |
| `ControlPlaneVersionCincinnatiSeeding` | [NewControlPlaneVersionCincinnatiSeedingController](../../backend/pkg/controllers/cluster/version/rollout/cincinnati_seeding_controller.go#L61)<br>[SyncOnce](../../backend/pkg/controllers/cluster/version/rollout/cincinnati_seeding_controller.go#L106) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1422); 1 worker |
| `ControlPlaneVersionRolloutRetirement` | [NewControlPlaneVersionRolloutRetirementController](../../backend/pkg/controllers/cluster/version/rollout/rollout_retirement_controller.go#L47)<br>[SyncOnce](../../backend/pkg/controllers/cluster/version/rollout/rollout_retirement_controller.go#L54) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1423); 1 worker |
| `ControlPlaneVersionRolloutSeeding` | [NewControlPlaneVersionRolloutSeedingController](../../backend/pkg/controllers/cluster/version/rollout/rollout_seeding_controller.go#L60)<br>[SyncOnce](../../backend/pkg/controllers/cluster/version/rollout/rollout_seeding_controller.go#L93) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1421); 20 workers |
| `ControlPlaneVersionStatusCollector` | [NewStatusCollectorController](../../backend/pkg/controllers/cluster/version/rollout/status_collector_controller.go#L54) · [NewDefaultRolloutConfig](../../backend/pkg/controllers/cluster/version/rollout/config.go#L93)<br>[SyncOnce](../../backend/pkg/controllers/cluster/version/rollout/status_collector_controller.go#L152) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1416); 20 workers |
| `CreateClusterScopedReadDesires` | [NewCreateClusterScopedReadDesiresController](../../backend/pkg/controllers/cluster/readdesires/create_cluster_scoped_read_desires_controller.go#L77)<br>[SyncOnce](../../backend/pkg/controllers/cluster/readdesires/create_cluster_scoped_read_desires_controller.go#L115) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1466); 20 workers, union cache sync |
| `CreateServiceProviderCluster` | [NewCreateServiceProviderClusterController](../../backend/pkg/controllers/cluster/creation/create_service_provider_cluster_controller.go#L49)<br>[SyncOnce](../../backend/pkg/controllers/cluster/creation/create_service_provider_cluster_controller.go#L83) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1467); 20 workers |
| `DNSClaimCleanup` | [NewCleanupController](../../backend/pkg/controllers/cluster/dns/cleanup.go#L59)<br>[needsWork](../../backend/pkg/controllers/cluster/dns/cleanup.go#L90) · [SyncOnce](../../backend/pkg/controllers/cluster/dns/cleanup.go#L94) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1414); 1 worker |
| `DesiredControlPlaneSize` | [NewDesiredControlPlaneSizeController](../../backend/pkg/controllers/cluster/properties/desired_control_plane_size_sync.go#L64)<br>[NeedsWork](../../backend/pkg/controllers/cluster/properties/desired_control_plane_size_sync.go#L100) · [SyncOnce](../../backend/pkg/controllers/cluster/properties/desired_control_plane_size_sync.go#L120) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1457); 20 workers, union cache sync |
| `EnsureManagedResourceGroup` | [NewManagedResourceGroupController](../../backend/pkg/controllers/cluster/azureresources/managed_resource_group_controller.go#L94)<br>[needsWork](../../backend/pkg/controllers/cluster/azureresources/managed_resource_group_controller.go#L146) · [SyncOnce](../../backend/pkg/controllers/cluster/azureresources/managed_resource_group_controller.go#L168) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1469); 20 workers, union cache sync |
| `FetchDataPlaneOperatorsManagedIdentitiesInfo` | [NewFetchDataPlaneOperatorsManagedIdentitiesInfoController](../../backend/pkg/controllers/cluster/identity/fetch_data_plane_operators_managed_identities_info.go#L122)<br>[needsWork](../../backend/pkg/controllers/cluster/identity/fetch_data_plane_operators_managed_identities_info.go#L166) · [SyncOnce](../../backend/pkg/controllers/cluster/identity/fetch_data_plane_operators_managed_identities_info.go#L180) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1485); 20 workers |
| `FetchMSIIdentitiesInfo` | [NewFetchMSIIdentitiesInfoController](../../backend/pkg/controllers/cluster/identity/fetch_msi_identities_info.go#L144)<br>[needsWork](../../backend/pkg/controllers/cluster/identity/fetch_msi_identities_info.go#L187) · [SyncOnce](../../backend/pkg/controllers/cluster/identity/fetch_msi_identities_info.go#L240) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1484); 20 workers |
| `FetchManagedIdentitiesInfo` | [NewFetchManagedIdentitiesInfoController](../../backend/pkg/controllers/cluster/identity/fetch_managed_identities_info.go#L180)<br>[needsWork](../../backend/pkg/controllers/cluster/identity/fetch_managed_identities_info.go#L230) · [SyncOnce](../../backend/pkg/controllers/cluster/identity/fetch_managed_identities_info.go#L259) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1486); 20 workers |
| `ForcedClusterDesiredVersion` | [NewForcedClusterDesiredVersionController](../../backend/pkg/controllers/cluster/version/rollout/forced_desired_version_controller.go#L66)<br>[SyncOnce](../../backend/pkg/controllers/cluster/version/rollout/forced_desired_version_controller.go#L98) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1420); 20 workers, union cache sync |
| `IdentityRoleAssignments` | [NewRoleAssignmentsController](../../backend/pkg/controllers/cluster/roleassignments/role_assignments_controller.go#L97)<br>[NeedsWork](../../backend/pkg/controllers/cluster/roleassignments/role_assignments_controller.go#L146) · [SyncOnce](../../backend/pkg/controllers/cluster/roleassignments/role_assignments_controller.go#L217) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1489); 20 workers, union cache sync |
| `IngressServingCertificateK8sResources` | [NewIngressCertificateController](../../backend/pkg/controllers/cluster/k8sresources/ingress_certificate_controller.go#L65)<br>[SyncOnce](../../backend/pkg/controllers/cluster/k8sresources/ingress_certificate_controller.go#L101) · [needsWork](../../backend/pkg/controllers/cluster/k8sresources/ingress_certificate_controller.go#L212) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1480); 20 workers, union cache sync |
| `IngressTLSCertificate` | [NewIngressTLSCertificateController](../../backend/pkg/controllers/cluster/azureresources/ingress_tls_certificate_controller.go#L46) · [newTLSCertificateController](../../backend/pkg/controllers/cluster/azureresources/tls_certificate_sync.go#L77)<br>[needsWork](../../backend/pkg/controllers/cluster/azureresources/tls_certificate_sync.go#L90) · [SyncOnce](../../backend/pkg/controllers/cluster/azureresources/tls_certificate_sync.go#L99) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1483); 20 workers |
| `InitialNormalClusterDesiredVersion` | [NewInitialNormalClusterDesiredVersionController](../../backend/pkg/controllers/cluster/version/rollout/initial_normal_desired_version_controller.go#L52)<br>[NeedsWork](../../backend/pkg/controllers/cluster/version/rollout/initial_normal_desired_version_controller.go#L73) · [SyncOnce](../../backend/pkg/controllers/cluster/version/rollout/initial_normal_desired_version_controller.go#L78) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1417); 20 workers |
| `KeyRotationBackup` | [NewKeyRotationBackupController](../../backend/pkg/controllers/cluster/backups/key_rotation_controller.go#L86)<br>[SyncOnce](../../backend/pkg/controllers/cluster/backups/key_rotation_controller.go#L129) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1492); 20 workers, union cache sync |
| `KubeAPIServerServingCertificateK8sResources` | [NewKubeAPIServerServingCertificateController](../../backend/pkg/controllers/cluster/k8sresources/kube_apiserver_serving_certificate_controller.go#L67)<br>[SyncOnce](../../backend/pkg/controllers/cluster/k8sresources/kube_apiserver_serving_certificate_controller.go#L102) · [needsWork](../../backend/pkg/controllers/cluster/k8sresources/kube_apiserver_serving_certificate_controller.go#L228) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1481); 20 workers, union cache sync |
| `KubeAPIServerTLSCertificate` | [NewKubeAPIServerTLSCertificateController](../../backend/pkg/controllers/cluster/azureresources/kube_apiserver_tls_certificate_controller.go#L44) · [newTLSCertificateController](../../backend/pkg/controllers/cluster/azureresources/tls_certificate_sync.go#L77)<br>[needsWork](../../backend/pkg/controllers/cluster/azureresources/tls_certificate_sync.go#L90) · [SyncOnce](../../backend/pkg/controllers/cluster/azureresources/tls_certificate_sync.go#L99) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1482); 20 workers |
| `ManagedResourceGroupWatching` | [NewOrphanedManagedResourceGroupController](../../backend/pkg/controllers/cluster/deletion/orphaned_managed_resource_group_controller.go#L114)<br>[needsWork](../../backend/pkg/controllers/cluster/deletion/orphaned_managed_resource_group_controller.go#L196) · [SyncOnce](../../backend/pkg/controllers/cluster/deletion/orphaned_managed_resource_group_controller.go#L264) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1468); 50 workers, only when [`OrphanedMRGCleanupConfig.Enabled()`](../../backend/pkg/controllers/cluster/registration.go#L776-L778) is true |
| `ManagementClusterPlacementSync` | [NewManagementClusterPlacementSyncController](../../backend/pkg/controllers/cluster/placement/management_cluster_placement_sync.go#L52)<br>[needsWork](../../backend/pkg/controllers/cluster/placement/management_cluster_placement_sync.go#L86) · [SyncOnce](../../backend/pkg/controllers/cluster/placement/management_cluster_placement_sync.go#L93) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1476); 20 workers, union cache sync |
| `MinorUpgradeNormalClusterDesiredVersion` | [NewMinorUpgradeNormalClusterDesiredVersionController](../../backend/pkg/controllers/cluster/version/rollout/minor_upgrade_normal_desired_version_controller.go#L55)<br>[NeedsWork](../../backend/pkg/controllers/cluster/version/rollout/minor_upgrade_normal_desired_version_controller.go#L86) · [SyncOnce](../../backend/pkg/controllers/cluster/version/rollout/minor_upgrade_normal_desired_version_controller.go#L101) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1418); 20 workers |
| `OperationClusterCreate` | [NewOperationClusterCreateController](../../backend/pkg/controllers/cluster/operations/operation_cluster_create.go#L76)<br>[ShouldProcess](../../backend/pkg/controllers/cluster/operations/operation_cluster_create.go#L134) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1440); 20 workers, union cache sync |
| `OperationClusterDelete` | [NewOperationClusterDeleteController](../../backend/pkg/controllers/cluster/operations/operation_cluster_delete.go#L82)<br>[ShouldProcess](../../backend/pkg/controllers/cluster/operations/operation_cluster_delete.go#L120) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1442); 20 workers, union cache sync |
| `OperationClusterUpdate` | [NewOperationClusterUpdateController](../../backend/pkg/controllers/cluster/operations/operation_cluster_update.go#L72)<br>[ShouldProcess](../../backend/pkg/controllers/cluster/operations/operation_cluster_update.go#L128) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1441); 20 workers, union cache sync |
| `PendingCleanup` | [NewPendingCleanupController](../../backend/pkg/controllers/cluster/placement/pending_cleanup_controller.go#L68)<br>[needsWork](../../backend/pkg/controllers/cluster/placement/pending_cleanup_controller.go#L106) · [SyncOnce](../../backend/pkg/controllers/cluster/placement/pending_cleanup_controller.go#L112) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1478); 5 workers |
| `Placement` | [NewPlacementController](../../backend/pkg/controllers/cluster/placement/placement_controller.go#L146)<br>[needsWork](../../backend/pkg/controllers/cluster/placement/placement_controller.go#L193) · [SyncOnce](../../backend/pkg/controllers/cluster/placement/placement_controller.go#L203) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1477); 20 workers, union cache sync |
| `ServiceProviderClusterPropertiesSync` | [NewServiceProviderClusterPropertiesSyncController](../../backend/pkg/controllers/cluster/properties/serviceprovidercluster_properties_sync.go#L55)<br>[SyncOnce](../../backend/pkg/controllers/cluster/properties/serviceprovidercluster_properties_sync.go#L85) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1458); 20 workers, union cache sync |
| `SystemAdminCredentialClusterDeletionCleanup` | [NewClusterDeletionCleanupController](../../backend/pkg/controllers/cluster/credentialrequest/deletion/cluster_deletion_cleanup.go#L60)<br>[needsWork](../../backend/pkg/controllers/cluster/credentialrequest/deletion/cluster_deletion_cleanup.go#L95) · [SyncOnce](../../backend/pkg/controllers/cluster/credentialrequest/deletion/cluster_deletion_cleanup.go#L99) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1432); 20 workers, union cache sync |
| `SystemAdminCredentialDesiresCreator` | [NewDesiresCreatorController](../../backend/pkg/controllers/cluster/credentialrequest/creation/desires_creator.go#L68)<br>[needsWork](../../backend/pkg/controllers/cluster/credentialrequest/creation/desires_creator.go#L111) · [SyncOnce](../../backend/pkg/controllers/cluster/credentialrequest/creation/desires_creator.go#L121) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1429); 20 workers, union cache sync |
| `SystemAdminCredentialDispatchRequestCredential` | [NewDispatchRequestCredentialController](../../backend/pkg/controllers/cluster/credentialrequest/operations/dispatch_request_credential.go#L58)<br>[ShouldProcess](../../backend/pkg/controllers/cluster/credentialrequest/operations/dispatch_request_credential.go#L81) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1424); 20 workers |
| `SystemAdminCredentialDispatchRevokeCredentials` | [NewDispatchRevokeCredentialsController](../../backend/pkg/controllers/cluster/credentialrevocation/operations/dispatch_revoke_credentials.go#L58)<br>[ShouldProcess](../../backend/pkg/controllers/cluster/credentialrevocation/operations/dispatch_revoke_credentials.go#L81) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1425); 20 workers |
| `SystemAdminCredentialIssuanceObserver` | [NewIssuanceObserverController](../../backend/pkg/controllers/cluster/credentialrequest/creation/issuance_observer.go#L56)<br>[SyncOnce](../../backend/pkg/controllers/cluster/credentialrequest/creation/issuance_observer.go#L86) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1428); 20 workers, union cache sync |
| `SystemAdminCredentialOperationRequestCredentialPoll` | [NewOperationRequestCredentialPollController](../../backend/pkg/controllers/cluster/credentialrequest/operations/operation_request_credential.go#L54)<br>[ShouldProcess](../../backend/pkg/controllers/cluster/credentialrequest/operations/operation_request_credential.go#L77) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1426); 20 workers |
| `SystemAdminCredentialOperationRevokeCredentialsPoll` | [NewOperationRevokeCredentialsPollController](../../backend/pkg/controllers/cluster/credentialrevocation/operations/operation_revoke_credentials.go#L51)<br>[ShouldProcess](../../backend/pkg/controllers/cluster/credentialrevocation/operations/operation_revoke_credentials.go#L76) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1427); 20 workers |
| `SystemAdminCredentialPostIssuanceCleanup` | [NewPostIssuanceCleanupController](../../backend/pkg/controllers/cluster/credentialrequest/deletion/post_issuance_cleanup.go#L52)<br>[needsWork](../../backend/pkg/controllers/cluster/credentialrequest/deletion/post_issuance_cleanup.go#L87) · [SyncOnce](../../backend/pkg/controllers/cluster/credentialrequest/deletion/post_issuance_cleanup.go#L92) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1430); 20 workers, union cache sync |
| `SystemAdminCredentialRevocationCompletion` | [NewRevocationCompletionController](../../backend/pkg/controllers/cluster/credentialrevocation/deletion/revocation_completion.go#L60)<br>[SyncOnce](../../backend/pkg/controllers/cluster/credentialrevocation/deletion/revocation_completion.go#L90) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1435); 20 workers, union cache sync |
| `SystemAdminCredentialRevocationDeletion` | [NewRevocationDeletionController](../../backend/pkg/controllers/cluster/credentialrevocation/deletion/revocation_deletion.go#L53)<br>[SyncOnce](../../backend/pkg/controllers/cluster/credentialrevocation/deletion/revocation_deletion.go#L86) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1436); 20 workers, union cache sync |
| `SystemAdminCredentialRevocationDesires` | [NewRevocationDesiresController](../../backend/pkg/controllers/cluster/credentialrevocation/creation/revocation_desires.go#L65)<br>[SyncOnce](../../backend/pkg/controllers/cluster/credentialrevocation/creation/revocation_desires.go#L103) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1434); 20 workers, union cache sync |
| `SystemAdminCredentialRevocationMarkRequests` | [NewRevocationMarkRequestsController](../../backend/pkg/controllers/cluster/credentialrevocation/creation/revocation_mark_requests.go#L49)<br>[SyncOnce](../../backend/pkg/controllers/cluster/credentialrevocation/creation/revocation_mark_requests.go#L73) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1433); 20 workers |
| `SystemAdminCredentialRevokedGC` | [NewRevokedGCController](../../backend/pkg/controllers/cluster/credentialrequest/deletion/revoked_gc.go#L52)<br>[SyncOnce](../../backend/pkg/controllers/cluster/credentialrequest/deletion/revoked_gc.go#L78) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1431); 20 workers |
| `TriggerControlPlaneUpgrade` | [NewTriggerControlPlaneUpgradeController](../../backend/pkg/controllers/cluster/version/trigger_control_plane_upgrade_controller.go#L32)<br>[SyncOnce](../../backend/pkg/controllers/cluster/version/trigger_control_plane_upgrade_controller.go#L51) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1446); 20 workers, union cache sync |
| `ZStreamProgressiveDesiredVersionRollout` | [NewZStreamProgressiveDesiredVersionRolloutController](../../backend/pkg/controllers/cluster/version/rollout/zstream_progressive_desired_version_rollout_controller.go#L83) · [NewDefaultRolloutConfig](../../backend/pkg/controllers/cluster/version/rollout/config.go#L93)<br>[SyncOnce](../../backend/pkg/controllers/cluster/version/rollout/zstream_progressive_desired_version_rollout_controller.go#L249) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1419); 20 workers |
| `ClusterResources` | [NewClusterResourcesController](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L111)<br>[NeedsWork](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L167) · [SyncOnce](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L186) | [Binding](../../backend/pkg/controllers/clusterresources/registration.go#L41); 20 workers, union cache sync |
| `CosmosMigration` | [NewCosmosMigrationController](../../backend/pkg/controllers/cosmosmigration/cosmos_migration.go#L63)<br>[SyncOnce](../../backend/pkg/controllers/cosmosmigration/cosmos_migration.go#L137) | [Binding](../../backend/pkg/controllers/cosmosmigration/registration.go#L57); 5 workers |
| `CosmosRolloutVersionMigration` | [NewCosmosRolloutVersionMigrationController](../../backend/pkg/controllers/cosmosmigration/rollout_version_migration.go#L43)<br>[SyncOnce](../../backend/pkg/controllers/cosmosmigration/rollout_version_migration.go#L63) | [Binding](../../backend/pkg/controllers/cosmosmigration/registration.go#L58); 5 workers |
| `CSStateDump` | [NewCSStateDumpController](../../backend/pkg/controllers/datadump/cs_state_dump.go#L53)<br>[SyncOnce](../../backend/pkg/controllers/datadump/cs_state_dump.go#L86) | [Binding](../../backend/pkg/controllers/datadump/registration.go#L38); 20 workers |
| `CreateServiceProviderExternalAuth` | [NewCreateServiceProviderExternalAuthController](../../backend/pkg/controllers/externalauth/creation/create_service_provider_externalauth_controller.go#L49)<br>[SyncOnce](../../backend/pkg/controllers/externalauth/creation/create_service_provider_externalauth_controller.go#L78) | [Binding](../../backend/pkg/controllers/externalauth/registration.go#L276); 20 workers |
| `ExternalAuthChildResourcesCleanupController` | [NewExternalAuthChildResourcesCleanupController](../../backend/pkg/controllers/externalauth/deletion/external_auth_child_resources_cleanup_controller.go#L50)<br>[NeedsWork](../../backend/pkg/controllers/externalauth/deletion/external_auth_child_resources_cleanup_controller.go#L72) · [SyncOnce](../../backend/pkg/controllers/externalauth/deletion/external_auth_child_resources_cleanup_controller.go#L78) | [Binding](../../backend/pkg/controllers/externalauth/registration.go#L286); 20 workers |
| `ExternalAuthClusterServiceCreate` | [NewExternalAuthClusterServiceCreateController](../../backend/pkg/controllers/externalauth/creation/external_auth_cluster_service_create_controller.go#L48)<br>[needsWork](../../backend/pkg/controllers/externalauth/creation/external_auth_cluster_service_create_controller.go#L75) · [SyncOnce](../../backend/pkg/controllers/externalauth/creation/external_auth_cluster_service_create_controller.go#L80) | [Binding](../../backend/pkg/controllers/externalauth/registration.go#L275); 20 workers |
| `ExternalAuthClusterServiceDeleteDispatch` | [NewExternalAuthClusterServiceDeleteDispatchController](../../backend/pkg/controllers/externalauth/deletion/external_auth_cluster_service_delete_dispatch_controller.go#L72)<br>[NeedsWork](../../backend/pkg/controllers/externalauth/deletion/external_auth_cluster_service_delete_dispatch_controller.go#L102) · [SyncOnce](../../backend/pkg/controllers/externalauth/deletion/external_auth_cluster_service_delete_dispatch_controller.go#L118) | [Binding](../../backend/pkg/controllers/externalauth/registration.go#L284); 20 workers |
| `ExternalAuthClusterServiceUpdateDispatch` | [NewExternalAuthClusterServiceUpdateDispatchController](../../backend/pkg/controllers/externalauth/update/external_auth_cluster_service_update_dispatch_controller.go#L67) · [NewExternalAuthClusterServiceUpdateDispatchSyncer](../../backend/pkg/controllers/externalauth/update/external_auth_cluster_service_update_dispatch_controller.go#L92)<br>[needsWork](../../backend/pkg/controllers/externalauth/update/external_auth_cluster_service_update_dispatch_controller.go#L107) · [SyncOnce](../../backend/pkg/controllers/externalauth/update/external_auth_cluster_service_update_dispatch_controller.go#L120) | [Binding](../../backend/pkg/controllers/externalauth/registration.go#L288); 20 workers |
| `ExternalAuthDegradedAggregator` | [NewExternalAuthDegradedAggregatorController](../../backend/pkg/controllers/externalauth/status/externalauth_degraded_aggregator.go#L68) · [NewFirstObservedBadCache](../../backend/pkg/utils/statusutils/firstobservedbad.go#L53)<br>[SyncOnce](../../backend/pkg/controllers/externalauth/status/externalauth_degraded_aggregator.go#L104) | [Binding](../../backend/pkg/controllers/externalauth/registration.go#L280); 20 workers |
| `ExternalAuthDeletionClusterServiceIDClearer` | [NewExternalAuthClusterServiceIDClearerController](../../backend/pkg/controllers/externalauth/deletion/external_auth_cluster_service_id_clearer.go#L52)<br>[NeedsWork](../../backend/pkg/controllers/externalauth/deletion/external_auth_cluster_service_id_clearer.go#L80) · [SyncOnce](../../backend/pkg/controllers/externalauth/deletion/external_auth_cluster_service_id_clearer.go#L90) | [Binding](../../backend/pkg/controllers/externalauth/registration.go#L285); 20 workers |
| `ExternalAuthDeletionController` | [NewExternalAuthDeletionController](../../backend/pkg/controllers/externalauth/deletion/external_auth_deletion_controller.go#L52)<br>[NeedsWork](../../backend/pkg/controllers/externalauth/deletion/external_auth_deletion_controller.go#L97) · [SyncOnce](../../backend/pkg/controllers/externalauth/deletion/external_auth_deletion_controller.go#L107) | [Binding](../../backend/pkg/controllers/externalauth/registration.go#L287); 20 workers, union cache sync |
| `ExternalAuthOIDCCACertValidityController` | [NewExternalAuthOIDCCACertValidityController](../../backend/pkg/controllers/externalauth/status/externalauth_oidc_ca_cert_validity_controller.go#L76)<br>[needsWork](../../backend/pkg/controllers/externalauth/status/externalauth_oidc_ca_cert_validity_controller.go#L96) · [SyncOnce](../../backend/pkg/controllers/externalauth/status/externalauth_oidc_ca_cert_validity_controller.go#L100) | [Binding](../../backend/pkg/controllers/externalauth/registration.go#L282); 20 workers |
| `ExternalAuthOIDCClientsDegradedController` | [NewExternalAuthOIDCClientsDegradedController](../../backend/pkg/controllers/externalauth/status/externalauth_oidc_clients_degraded_controller.go#L106)<br>[needsWork](../../backend/pkg/controllers/externalauth/status/externalauth_oidc_clients_degraded_controller.go#L128) · [SyncOnce](../../backend/pkg/controllers/externalauth/status/externalauth_oidc_clients_degraded_controller.go#L132) | [Binding](../../backend/pkg/controllers/externalauth/registration.go#L281); 20 workers, union cache sync |
| `ExternalAuthUserFacingConditionsDegradedAggregator` | [NewExternalAuthUserFacingConditionsDegradedAggregatorController](../../backend/pkg/controllers/externalauth/status/externalauth_userfacing_conditions_degraded_aggregator.go#L88)<br>[needsWork](../../backend/pkg/controllers/externalauth/status/externalauth_userfacing_conditions_degraded_aggregator.go#L108) · [SyncOnce](../../backend/pkg/controllers/externalauth/status/externalauth_userfacing_conditions_degraded_aggregator.go#L112) | [Binding](../../backend/pkg/controllers/externalauth/registration.go#L283); 20 workers |
| `OperationExternalAuthCreate` | [NewOperationExternalAuthCreateController](../../backend/pkg/controllers/externalauth/operations/operation_external_auth_create.go#L67)<br>[ShouldProcess](../../backend/pkg/controllers/externalauth/operations/operation_external_auth_create.go#L111) | [Binding](../../backend/pkg/controllers/externalauth/registration.go#L277); 20 workers |
| `OperationExternalAuthDelete` | [NewOperationExternalAuthDeleteController](../../backend/pkg/controllers/externalauth/operations/operation_external_auth_delete.go#L68)<br>[ShouldProcess](../../backend/pkg/controllers/externalauth/operations/operation_external_auth_delete.go#L93) | [Binding](../../backend/pkg/controllers/externalauth/registration.go#L279); 20 workers |
| `OperationExternalAuthUpdate` | [NewOperationExternalAuthUpdateController](../../backend/pkg/controllers/externalauth/operations/operation_external_auth_update.go#L69)<br>[ShouldProcess](../../backend/pkg/controllers/externalauth/operations/operation_external_auth_update.go#L115) | [Binding](../../backend/pkg/controllers/externalauth/registration.go#L278); 20 workers, union cache sync |
| `ClusterInfoMetrics` | [NewController](../../backend/pkg/controllers/metrics/metrics_controller.go#L76) · [NewClusterInfoMetricsHandler](../../backend/pkg/controllers/metrics/cluster_info_metrics_handler.go#L56) | [Binding](../../backend/pkg/controllers/metrics/registration.go#L145); 1 worker |
| `ClusterMetrics` | [NewController](../../backend/pkg/controllers/metrics/metrics_controller.go#L76) · [NewClusterMetricsHandler](../../backend/pkg/controllers/metrics/resource_metrics_controller.go#L133) · [newResourceStateMetricsHandler](../../backend/pkg/controllers/metrics/resource_metrics_controller.go#L44) | [Binding](../../backend/pkg/controllers/metrics/registration.go#L141); 1 worker |
| `ClusterVersionMetrics` | [NewController](../../backend/pkg/controllers/metrics/metrics_controller.go#L76) · [NewClusterVersionMetricsHandler](../../backend/pkg/controllers/metrics/cluster_version_metrics_handler.go#L37) | [Binding](../../backend/pkg/controllers/metrics/registration.go#L142); 1 worker, union cache sync |
| `ExternalAuthMetrics` | [NewController](../../backend/pkg/controllers/metrics/metrics_controller.go#L76) · [NewExternalAuthMetricsHandler](../../backend/pkg/controllers/metrics/resource_metrics_controller.go#L226) · [newResourceStateMetricsHandler](../../backend/pkg/controllers/metrics/resource_metrics_controller.go#L44) | [Binding](../../backend/pkg/controllers/metrics/registration.go#L144); 1 worker |
| `NodePoolMetrics` | [NewController](../../backend/pkg/controllers/metrics/metrics_controller.go#L76) · [NewNodePoolMetricsHandler](../../backend/pkg/controllers/metrics/resource_metrics_controller.go#L179) · [newResourceStateMetricsHandler](../../backend/pkg/controllers/metrics/resource_metrics_controller.go#L44) | [Binding](../../backend/pkg/controllers/metrics/registration.go#L143); 1 worker |
| `OperationLifecycleMetrics` | [NewController](../../backend/pkg/controllers/metrics/metrics_controller.go#L76) · [NewOperationLifecycleMetricsHandler](../../backend/pkg/controllers/metrics/operation_lifecycle_metrics_controller.go#L122) · [Sync](../../backend/pkg/controllers/metrics/operation_lifecycle_metrics_controller.go#L167) | [Binding](../../backend/pkg/controllers/metrics/registration.go#L140); 1 worker, operations and subscription caches |
| `ClusterUpgradeNewAlertMetrics` | [NewControllerWithResync](../../backend/pkg/controllers/metrics/metrics_controller.go#L87) · [Sync](../../backend/pkg/controllers/metrics/cluster_upgrade_new_alert_metrics_handler.go#L61) | [Binding](../../backend/pkg/controllers/metrics/registration.go#L146); 1 worker, requires configured reader and first complete snapshot |
| `OperationPhaseMetrics` | [NewController](../../backend/pkg/controllers/metrics/metrics_controller.go#L76) · [NewOperationPhaseMetricsHandler](../../backend/pkg/controllers/metrics/operation_phase_metrics_controller.go#L79) | [Binding](../../backend/pkg/controllers/metrics/registration.go#L139); 1 worker |
| `ClusterServiceMatchingClusters` | [NewClusterServiceClusterMatchingController](../../backend/pkg/controllers/mismatch/cluster_service_cluster_matching.go#L60)<br>[SyncOnce](../../backend/pkg/controllers/mismatch/cluster_service_cluster_matching.go#L233) | [Binding](../../backend/pkg/controllers/mismatch/registration.go#L60); 20 workers |
| `DeleteOrphanedCosmosResources` | [NewDeleteOrphanedCosmosResourcesController](../../backend/pkg/controllers/mismatch/delete_orphaned_cosmos.go#L88)<br>[SyncOnce](../../backend/pkg/controllers/mismatch/delete_orphaned_cosmos.go#L452) | [Binding](../../backend/pkg/controllers/mismatch/registration.go#L61); 10 workers |
| `MissingResourceID` | [NewMissingResourceIDController](../../backend/pkg/controllers/mismatch/missing_resource_id.go#L47)<br>[SyncOnce](../../backend/pkg/controllers/mismatch/missing_resource_id.go#L135) | [Binding](../../backend/pkg/controllers/mismatch/registration.go#L62); 20 workers |
| `CreateNodePoolScopedReadDesires` | [NewCreateNodePoolScopedReadDesiresController](../../backend/pkg/controllers/nodepool/readdesires/create_nodepool_scoped_read_desires_controller.go#L67)<br>[SyncOnce](../../backend/pkg/controllers/nodepool/readdesires/create_nodepool_scoped_read_desires_controller.go#L106) | [Binding](../../backend/pkg/controllers/nodepool/registration.go#L491); 20 workers, union cache sync |
| `CreateServiceProviderNodePool` | [NewCreateServiceProviderNodePoolController](../../backend/pkg/controllers/nodepool/creation/create_service_provider_nodepool_controller.go#L49)<br>[SyncOnce](../../backend/pkg/controllers/nodepool/creation/create_service_provider_nodepool_controller.go#L84) | [Binding](../../backend/pkg/controllers/nodepool/registration.go#L492); 20 workers |
| `NodePoolActiveVersions` | [NewNodePoolActiveVersionController](../../backend/pkg/controllers/nodepool/version/nodepool_active_version_controller.go#L60)<br>[NeedsWork](../../backend/pkg/controllers/nodepool/version/nodepool_active_version_controller.go#L95) · [SyncOnce](../../backend/pkg/controllers/nodepool/version/nodepool_active_version_controller.go#L105) | [Binding](../../backend/pkg/controllers/nodepool/registration.go#L490); 20 workers, union cache sync |
| `NodePoolChildResourcesCleanupController` | [NewNodePoolChildResourcesCleanupController](../../backend/pkg/controllers/nodepool/deletion/node_pool_child_resources_cleanup_controller.go#L57)<br>[NeedsWork](../../backend/pkg/controllers/nodepool/deletion/node_pool_child_resources_cleanup_controller.go#L89) · [SyncOnce](../../backend/pkg/controllers/nodepool/deletion/node_pool_child_resources_cleanup_controller.go#L95) | [Binding](../../backend/pkg/controllers/nodepool/registration.go#L496); 20 workers, union cache sync |
| `NodePoolClusterServiceCreate` | [NewNodePoolClusterServiceCreateController](../../backend/pkg/controllers/nodepool/creation/node_pool_cluster_service_create_controller.go#L49)<br>[needsWork](../../backend/pkg/controllers/nodepool/creation/node_pool_cluster_service_create_controller.go#L78) · [SyncOnce](../../backend/pkg/controllers/nodepool/creation/node_pool_cluster_service_create_controller.go#L83) | [Binding](../../backend/pkg/controllers/nodepool/registration.go#L475); 20 workers, union cache sync |
| `NodePoolClusterServiceDeleteDispatch` | [NewNodePoolClusterServiceDeleteDispatchController](../../backend/pkg/controllers/nodepool/deletion/node_pool_cluster_service_delete_dispatch_controller.go#L78)<br>[NeedsWork](../../backend/pkg/controllers/nodepool/deletion/node_pool_cluster_service_delete_dispatch_controller.go#L110) · [SyncOnce](../../backend/pkg/controllers/nodepool/deletion/node_pool_cluster_service_delete_dispatch_controller.go#L123) | [Binding](../../backend/pkg/controllers/nodepool/registration.go#L494); 20 workers, union cache sync |
| `NodePoolClusterServiceUpdateDispatch` | [NewNodePoolClusterServiceUpdateDispatchController](../../backend/pkg/controllers/nodepool/update/node_pool_cluster_service_update_dispatch_controller.go#L67) · [NewNodePoolClusterServiceUpdateDispatchSyncer](../../backend/pkg/controllers/nodepool/update/node_pool_cluster_service_update_dispatch_controller.go#L92)<br>[needsWork](../../backend/pkg/controllers/nodepool/update/node_pool_cluster_service_update_dispatch_controller.go#L107) · [SyncOnce](../../backend/pkg/controllers/nodepool/update/node_pool_cluster_service_update_dispatch_controller.go#L120) | [Binding](../../backend/pkg/controllers/nodepool/registration.go#L498); 20 workers |
| `NodePoolDegradedAggregator` | [NewNodePoolDegradedAggregatorController](../../backend/pkg/controllers/nodepool/status/nodepool_degraded_aggregator.go#L76) · [NewFirstObservedBadCache](../../backend/pkg/utils/statusutils/firstobservedbad.go#L53)<br>[SyncOnce](../../backend/pkg/controllers/nodepool/status/nodepool_degraded_aggregator.go#L123) | [Binding](../../backend/pkg/controllers/nodepool/registration.go#L479); 20 workers, union cache sync |
| `NodePoolDeletionClusterServiceIDClearer` | [NewNodePoolClusterServiceIDClearerController](../../backend/pkg/controllers/nodepool/deletion/node_pool_cluster_service_id_clearer.go#L53)<br>[NeedsWork](../../backend/pkg/controllers/nodepool/deletion/node_pool_cluster_service_id_clearer.go#L83) · [SyncOnce](../../backend/pkg/controllers/nodepool/deletion/node_pool_cluster_service_id_clearer.go#L93) | [Binding](../../backend/pkg/controllers/nodepool/registration.go#L495); 20 workers, union cache sync |
| `NodePoolDeletionController` | [NewNodePoolDeletionController](../../backend/pkg/controllers/nodepool/deletion/node_pool_deletion_controller.go#L52)<br>[NeedsWork](../../backend/pkg/controllers/nodepool/deletion/node_pool_deletion_controller.go#L92) · [SyncOnce](../../backend/pkg/controllers/nodepool/deletion/node_pool_deletion_controller.go#L102) | [Binding](../../backend/pkg/controllers/nodepool/registration.go#L497); 20 workers, union cache sync |
| `NodePoolRequirementsValidAggregator` | [NewNodePoolRequirementsValidAggregatorController](../../backend/pkg/controllers/nodepool/status/nodepool_requirements_valid_aggregator.go#L59)<br>[SyncOnce](../../backend/pkg/controllers/nodepool/status/nodepool_requirements_valid_aggregator.go#L84) · [needsWork](../../backend/pkg/controllers/nodepool/status/nodepool_requirements_valid_aggregator.go#L124) | [Binding](../../backend/pkg/controllers/nodepool/registration.go#L480); 20 workers |
| `NodePoolValidationAzureNodePoolEncryptionAtHostValidation` | [NewNamedNodePoolValidationController](../../backend/pkg/controllers/nodepool/validation/nodepool_validation_controller.go#L97) · [NewAzureNodePoolEncryptionAtHostValidation](../../backend/pkg/utils/validationutils/azure_nodepool_encryption_at_host_validation.go#L47)<br>[SyncOnce](../../backend/pkg/controllers/nodepool/validation/nodepool_validation_controller.go#L138) | [Binding](../../backend/pkg/controllers/nodepool/registration.go#L483); 20 workers, union cache sync |
| `NodePoolValidationAzureNodePoolDiskEncryptionSetValidation` | [NewNamedNodePoolValidationController](../../backend/pkg/controllers/nodepool/validation/nodepool_validation_controller.go#L97) · [NewAzureNodePoolDiskEncryptionSetValidation](../../backend/pkg/utils/validationutils/azure_nodepool_disk_encryption_set_validation.go#L41)<br>[SyncOnce](../../backend/pkg/controllers/nodepool/validation/nodepool_validation_controller.go#L138) | [Binding](../../backend/pkg/controllers/nodepool/registration.go#L486); 20 workers, union cache sync |
| `NodePoolValidationAzureNodePoolDiskEncryptionSetPermissionsValidation` | [NewNamedNodePoolValidationController](../../backend/pkg/controllers/nodepool/validation/nodepool_validation_controller.go#L97) · [NewAzureNodePoolDiskEncryptionSetPermissionsValidation](../../backend/pkg/utils/validationutils/nodepool_disk_encryption_set_permissions_validation.go#L47)<br>[SyncOnce](../../backend/pkg/controllers/nodepool/validation/nodepool_validation_controller.go#L138) | [Binding](../../backend/pkg/controllers/nodepool/registration.go#L487); 20 workers, union cache sync |
| `NodePoolValidationAzureNodePoolNSGBasedRequiredConnectivityValidation` | [NewNamedNodePoolValidationController](../../backend/pkg/controllers/nodepool/validation/nodepool_validation_controller.go#L97) · [NewAzureNodePoolNSGBasedRequiredConnectivityValidation](../../backend/pkg/utils/validationutils/azure_nodepool_nsg_based_required_connectivity_validation.go#L72)<br>[SyncOnce](../../backend/pkg/controllers/nodepool/validation/nodepool_validation_controller.go#L138) | [Binding](../../backend/pkg/controllers/nodepool/registration.go#L485); 20 workers, union cache sync |
| `NodePoolValidationAzureNodePoolPremiumOSDiskValidation` | [NewNamedNodePoolValidationController](../../backend/pkg/controllers/nodepool/validation/nodepool_validation_controller.go#L97) · [NewAzureNodePoolPremiumOSDiskValidation](../../backend/pkg/utils/validationutils/azure_nodepool_premium_os_disk_validation.go#L33)<br>[SyncOnce](../../backend/pkg/controllers/nodepool/validation/nodepool_validation_controller.go#L138) · [Validate](../../backend/pkg/utils/validationutils/azure_nodepool_premium_os_disk_validation.go#L43) | [Binding](../../backend/pkg/controllers/nodepool/registration.go#L488); 20 workers, union cache sync |
| `NodePoolValidationAzureNodePoolVMQuotaValidation` | [NewNamedNodePoolValidationController](../../backend/pkg/controllers/nodepool/validation/nodepool_validation_controller.go#L97) · [NewAzureNodePoolVMQuotaValidation](../../backend/pkg/utils/validationutils/azure_nodepool_vm_quota_validation.go#L41)<br>[SyncOnce](../../backend/pkg/controllers/nodepool/validation/nodepool_validation_controller.go#L138) | [Binding](../../backend/pkg/controllers/nodepool/registration.go#L482); 20 workers, union cache sync |
| `NodePoolValidationAzureVMSizeSupportsEphemeralOSDiskValidation` | [NewNamedNodePoolValidationController](../../backend/pkg/controllers/nodepool/validation/nodepool_validation_controller.go#L97) · [NewAzureVMSizeSupportsEphemeralOSDiskValidation](../../backend/pkg/utils/validationutils/azure_nodepool_ephemeral_os_disk_validation.go#L33)<br>[SyncOnce](../../backend/pkg/controllers/nodepool/validation/nodepool_validation_controller.go#L138) | [Binding](../../backend/pkg/controllers/nodepool/registration.go#L481); 20 workers, union cache sync |
| `NodePoolVersion` | [NewNodePoolVersionController](../../backend/pkg/controllers/nodepool/version/nodepool_version_controller.go#L68)<br>[NeedsWork](../../backend/pkg/controllers/nodepool/version/nodepool_version_controller.go#L120) · [SyncOnce](../../backend/pkg/controllers/nodepool/version/nodepool_version_controller.go#L159) | [Binding](../../backend/pkg/controllers/nodepool/registration.go#L489); 20 workers, union cache sync |
| `OperationNodePoolCreate` | [NewOperationNodePoolCreateController](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_create.go#L69)<br>[ShouldProcess](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_create.go#L121) | [Binding](../../backend/pkg/controllers/nodepool/registration.go#L476); 20 workers, union cache sync |
| `OperationNodePoolDelete` | [NewOperationNodePoolDeleteController](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_delete.go#L71)<br>[ShouldProcess](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_delete.go#L96) | [Binding](../../backend/pkg/controllers/nodepool/registration.go#L478); 20 workers |
| `OperationNodePoolUpdate` | [NewOperationNodePoolUpdateController](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_update.go#L72)<br>[ShouldProcess](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_update.go#L126) | [Binding](../../backend/pkg/controllers/nodepool/registration.go#L477); 20 workers, union cache sync |
| `TriggerNodePoolUpgrade` | [NewTriggerNodePoolUpgradeController](../../backend/pkg/controllers/nodepool/version/trigger_node_pool_upgrade_controller.go#L52)<br>[SyncOnce](../../backend/pkg/controllers/nodepool/version/trigger_node_pool_upgrade_controller.go#L87) | [Binding](../../backend/pkg/controllers/nodepool/registration.go#L493); 20 workers, union cache sync |
| `AMWIngestionScaling` | [NewController](../../fleet/pkg/controllers/amwscaling/controller.go#L88) · [NewMetricsContainersClient](../../fleet/pkg/controllers/amwscaling/metrics_containers_client.go#L63) | [Binding](../../fleet/pkg/controllers/amwscaling/registration.go#L13); 1 worker |
| `CapacityReportingController` | [NewCapacityReportingController](../../fleet/pkg/controllers/capacityreporting/capacity_reporting_controller.go#L73)<br>[SyncOnce](../../fleet/pkg/controllers/base/stamp_watching_controller.go#L122) · [SyncOnce](../../fleet/pkg/controllers/capacityreporting/capacity_reporting_controller.go#L105) | [Binding](../../fleet/pkg/controllers/capacityreporting/registration.go#L26); 1 worker |
| `EnsureCapacityReadDesireController` | [NewEnsureCapacityReadDesireController](../../fleet/pkg/controllers/capacityreporting/create_capacity_report_read_desire_controller.go#L47)<br>[SyncOnce](../../fleet/pkg/controllers/base/stamp_watching_controller.go#L122) · [SyncOnce](../../fleet/pkg/controllers/capacityreporting/create_capacity_report_read_desire_controller.go#L73) | [Binding](../../fleet/pkg/controllers/capacityreporting/registration.go#L15); 1 worker |
| `ManagementClusterScaleCeilingReportingController` | [NewManagementClusterScaleCeilingReportingController](../../fleet/pkg/controllers/capacityreporting/scale_ceiling_controller.go#L82) · [NewSKUCache](../../fleet/pkg/azure/skucache/skucache.go#L116)<br>[SyncOnce](../../fleet/pkg/controllers/base/stamp_watching_controller.go#L122) · [SyncOnce](../../fleet/pkg/controllers/capacityreporting/scale_ceiling_controller.go#L124) | [Binding](../../fleet/pkg/controllers/capacityreporting/registration.go#L38); 1 worker |
| `ClustersServiceRegistrationController` | [NewClustersServiceRegistrationController](../../fleet/pkg/controllers/clustersserviceregistration/controller.go#L59)<br>[SyncOnce](../../fleet/pkg/controllers/base/stamp_watching_controller.go#L122) · [SyncOnce](../../fleet/pkg/controllers/clustersserviceregistration/controller.go#L91) | [Binding](../../fleet/pkg/controllers/clustersserviceregistration/registration.go#L14); 4 workers |
| `HCPResourceRequirementsController` | [NewController](../../fleet/pkg/controllers/hcpresourcerequirements/controller.go#L62) | [Binding](../../fleet/pkg/controllers/hcpresourcerequirements/registration.go#L14); 1 worker |
| `ManagementClusterLifecycleController` | [NewManagementClusterLifecycleController](../../fleet/pkg/controllers/lifecycle/controller.go#L40)<br>[SyncOnce](../../fleet/pkg/controllers/base/stamp_watching_controller.go#L122) · [SyncOnce](../../fleet/pkg/controllers/lifecycle/controller.go#L66) | [Binding](../../fleet/pkg/controllers/lifecycle/registration.go#L14); 1 worker |
| `NodePoolController` | [NewNodePoolController](../../fleet/pkg/controllers/nodepool/controller.go#L66) · [NewClientFactory](../../fleet/pkg/azure/agentpools/agentpools.go#L41) · [NewSKUCache](../../fleet/pkg/azure/skucache/skucache.go#L116)<br>[SyncOnce](../../fleet/pkg/controllers/base/management_cluster_watching_controller.go#L117) · [SyncOnce](../../fleet/pkg/controllers/nodepool/controller.go#L115) | [Binding](../../fleet/pkg/controllers/nodepool/registration.go#L13); 4 workers, requires a [non-nil `NodePoolProfile`](../../fleet/pkg/controllers/nodepool/registration.go#L15) |
| `EnsureSharedIngressReadDesireController` | [NewEnsureSharedIngressReadDesireController](../../fleet/pkg/controllers/sharedingress/create_shared_ingress_read_desire_controller.go#L49)<br>[SyncOnce](../../fleet/pkg/controllers/base/stamp_watching_controller.go#L122) · [SyncOnce](../../fleet/pkg/controllers/sharedingress/create_shared_ingress_read_desire_controller.go#L77) | [Binding](../../fleet/pkg/controllers/sharedingress/registration.go#L15); 1 worker |
| `SharedIngressReportingController` | [NewSharedIngressReportingController](../../fleet/pkg/controllers/sharedingress/shared_ingress_reporting_controller.go#L49)<br>[SyncOnce](../../fleet/pkg/controllers/base/stamp_watching_controller.go#L122) · [SyncOnce](../../fleet/pkg/controllers/sharedingress/shared_ingress_reporting_controller.go#L80) | [Binding](../../fleet/pkg/controllers/sharedingress/registration.go#L27); 1 worker |
| `MockFPARoleAssignmentsIntent` | [NewMockFPARoleAssignmentsIntentController](../../backend/pkg/controllers/cluster/mockfparoleassignments/mock_fpa_role_assignments_intent_controller.go#L94) · [SyncOnce](../../backend/pkg/controllers/cluster/mockfparoleassignments/mock_fpa_role_assignments_intent_controller.go#L150) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1490); 20 workers; no real FPA only |
| `MockFPARoleAssignments` | [NewMockFPARoleAssignmentsController](../../backend/pkg/controllers/cluster/mockfparoleassignments/mock_fpa_role_assignments_controller.go#L86) · [SyncOnce](../../backend/pkg/controllers/cluster/mockfparoleassignments/mock_fpa_role_assignments_controller.go#L133) | [Binding](../../backend/pkg/controllers/cluster/registration.go#L1491); 20 workers; no real FPA only, union cache sync |
| `AzureDeploymentStackDesires` | [NewController](../../backend/pkg/controllers/azuredeploymentstackdesires/controller.go#L101) · [SyncOnce](../../backend/pkg/controllers/azuredeploymentstackdesires/controller.go#L218) | [Binding](../../backend/pkg/controllers/azuredeploymentstackdesires/registration.go#L24); 20 workers |
| `NodePoolValidationAzureNodePoolAvailabilityZoneValidation` | [NewAzureNodePoolAvailabilityZoneValidation](../../backend/pkg/utils/validationutils/azure_nodepool_availability_zone_validation.go#L35) · [Validate](../../backend/pkg/utils/validationutils/azure_nodepool_availability_zone_validation.go#L45) | [Binding](../../backend/pkg/controllers/nodepool/registration.go#L484); 20 workers, union cache sync |
| `cleanup-orphaned-klusterlet-namespace` | [Constructor](../../mgmt-agent/pkg/controller/acmuninstall/orphaned_klusterlet_namespace_controller.go#L93) · [Run](../../mgmt-agent/pkg/controller/acmuninstall/orphaned_klusterlet_namespace_controller.go#L139) | [Construction](../../mgmt-agent/cmd/options.go#L355) · [Launch](../../mgmt-agent/cmd/options.go#L724); two workers, leader elected |
| `acm-ownership-cleanup` | [NewOwnershipCleanupController](../../mgmt-agent/pkg/controller/acmuninstall/ownership_cleanup_controller.go#L110) · [Run](../../mgmt-agent/pkg/controller/acmuninstall/ownership_cleanup_controller.go#L130) | [Construction](../../mgmt-agent/cmd/options.go#L351) · [Launch](../../mgmt-agent/cmd/options.go#L717); 4 workers, leader elected |
| `union-kube-applier-informers-controller` | [NewUnionKubeApplierInformersController](../../internal/database/unioninformers/kubeapplier/controller.go#L125)<br>[SyncOnce](../../internal/database/unioninformers/kubeapplier/controller.go#L284) | [Binding](../../internal/database/unioninformers/kubeapplier/registration.go#L24); 1 worker in backend, [2 in Fleet](../../fleet/pkg/manager/controller_registry.go#L46) |
| `ApplyDesireController` | [NewApplyDesireController](../../kube-applier/pkg/controllers/apply_desire/controller.go#L167) · [Run](../../kube-applier/pkg/controllers/apply_desire/controller.go#L207)<br>[SyncOnce](../../kube-applier/pkg/controllers/apply_desire/controller.go#L287) | [Construction](../../kube-applier/pkg/app/kube_applier.go#L188) · [Launch](../../kube-applier/pkg/app/kube_applier.go#L215) |
| `ReadDesireKubernetesController` | [NewReadDesireKubernetesController](../../kube-applier/pkg/controllers/read_desire_kubernetes/controller.go#L104) · [Run](../../kube-applier/pkg/controllers/read_desire_kubernetes/controller.go#L163)<br>[SyncOnce](../../kube-applier/pkg/controllers/read_desire_kubernetes/controller.go#L257) | [Construction](../../kube-applier/pkg/controllers/read_desire_manager/controller.go#L188) · [Launch](../../kube-applier/pkg/controllers/read_desire_manager/controller.go#L329) |
| `ReadDesireInformerManagingController` | [NewReadDesireInformerManagingController](../../kube-applier/pkg/controllers/read_desire_manager/controller.go#L131) · [Run](../../kube-applier/pkg/controllers/read_desire_manager/controller.go#L194)<br>[SyncOnce](../../kube-applier/pkg/controllers/read_desire_manager/controller.go#L288) | [Construction](../../kube-applier/pkg/app/kube_applier.go#L192) · [Launch](../../kube-applier/pkg/app/kube_applier.go#L216) |
| `ama-network-policy` | [NewAMANetworkPolicyController](../../mgmt-agent/pkg/controller/amanetpolicy/controller.go#L66) · [Run](../../mgmt-agent/pkg/controller/amanetpolicy/controller.go#L146)<br>[syncHandler](../../mgmt-agent/pkg/controller/amanetpolicy/controller.go#L197) · [reconcile](../../mgmt-agent/pkg/controller/amanetpolicy/controller.go#L223) | [Construction](../../mgmt-agent/cmd/options.go#L427) · [Launch](../../mgmt-agent/cmd/options.go#L666), requires [`--monitoring-api-group=azmonitoring.coreos.com`](../../mgmt-agent/cmd/options.go#L420) |
| `BackupCleanup` | [NewController](../../mgmt-agent/pkg/controller/backupcleanup/controller.go#L86) · [Run](../../mgmt-agent/pkg/controller/backupcleanup/controller.go#L191)<br>[reconcile](../../mgmt-agent/pkg/controller/backupcleanup/controller.go#L267) | [Construction](../../mgmt-agent/cmd/options.go#L310) · [Launch](../../mgmt-agent/cmd/options.go#L689) |
| `capacity-reporting` | [NewCapacityReportController](../../mgmt-agent/pkg/controller/capacityreporting/controller.go#L78) · [Run](../../mgmt-agent/pkg/controller/capacityreporting/controller.go#L111) | [Construction](../../mgmt-agent/cmd/options.go#L370) · [Launch](../../mgmt-agent/cmd/options.go#L682) |
| `ConfigMapWatcher` | [NewConfigMapWatcher](../../mgmt-agent/pkg/controller/cmwatcher.go#L40) · [Run](../../mgmt-agent/pkg/controller/cmwatcher.go#L79) | [Construction](../../mgmt-agent/cmd/options.go#L235) · [Launch](../../mgmt-agent/cmd/options.go#L642) |
| `SwiftNIC` | [NewSwiftNICController](../../mgmt-agent/pkg/controller/controller.go#L69) · [Run](../../mgmt-agent/pkg/controller/controller.go#L107)<br>[syncHandler](../../mgmt-agent/pkg/controller/controller.go#L154) · [process](../../mgmt-agent/pkg/controller/controller.go#L186) | [Construction](../../mgmt-agent/cmd/options.go#L202) · [Launch](../../mgmt-agent/cmd/options.go#L621) |
| `KSMHCP` | [NewKSMHCPController](../../mgmt-agent/pkg/controller/ksmhcp/controller.go#L117) · [Run](../../mgmt-agent/pkg/controller/ksmhcp/controller.go#L292)<br>[syncHandler](../../mgmt-agent/pkg/controller/ksmhcp/controller.go#L339) · [reconcile](../../mgmt-agent/pkg/controller/ksmhcp/controller.go#L370) | [Construction](../../mgmt-agent/cmd/options.go#L396) · [Launch](../../mgmt-agent/cmd/options.go#L650), requires a [nonempty `--ksm-image`](../../mgmt-agent/cmd/options.go#L384) |
| `monitor-translator` | [NewMonitorTranslatorController](../../mgmt-agent/pkg/controller/monitortranslator/controller.go#L100) · [Run](../../mgmt-agent/pkg/controller/monitortranslator/controller.go#L156)<br>[syncHandler](../../mgmt-agent/pkg/controller/monitortranslator/controller.go#L223) | [Construction](../../mgmt-agent/cmd/options.go#L444) · [Launch](../../mgmt-agent/cmd/options.go#L658), requires [`--monitoring-api-group=azmonitoring.coreos.com`](../../mgmt-agent/cmd/options.go#L420) |
| `node-health` | [NewController](../../mgmt-agent/pkg/controller/nodehealth/controller.go#L75) · [Run](../../mgmt-agent/pkg/controller/nodehealth/controller.go#L226)<br>[syncHandler](../../mgmt-agent/pkg/controller/nodehealth/controller.go#L355) | [Construction](../../mgmt-agent/cmd/options.go#L265) · [Launch](../../mgmt-agent/cmd/options.go#L628) |
| `PodWatcher` | [NewPodWatcher](../../mgmt-agent/pkg/controller/podwatcher.go#L35) · [Run](../../mgmt-agent/pkg/controller/podwatcher.go#L80) | [Construction](../../mgmt-agent/cmd/options.go#L225) · [Launch](../../mgmt-agent/cmd/options.go#L674) |
| `RepositoryCleanup` | [NewController](../../mgmt-agent/pkg/controller/repositorycleanup/controller.go#L72) · [Run](../../mgmt-agent/pkg/controller/repositorycleanup/controller.go#L296)<br>[reconcile](../../mgmt-agent/pkg/controller/repositorycleanup/controller.go#L583) | [Construction](../../mgmt-agent/cmd/options.go#L327) · [Launch](../../mgmt-agent/cmd/options.go#L696) |
| `ResourceWatcher` | [NewResourceWatcher](../../mgmt-agent/pkg/controller/resourcewatcher.go#L90) · [Run](../../mgmt-agent/pkg/controller/resourcewatcher.go#L103) | [Construction](../../mgmt-agent/cmd/options.go#L222) · [Launch](../../mgmt-agent/cmd/options.go#L635) |
| `snapshot-pvc-finalizer-cleanup` | [NewSnapshotPVCFinalizerCleanupController](../../mgmt-agent/pkg/controller/snapshotpvcfinalizercleanup/controller.go#L78) · [Run](../../mgmt-agent/pkg/controller/snapshotpvcfinalizercleanup/controller.go#L161)<br>[syncHandler](../../mgmt-agent/pkg/controller/snapshotpvcfinalizercleanup/controller.go#L227) | [Construction](../../mgmt-agent/cmd/options.go#L337) · [Launch](../../mgmt-agent/cmd/options.go#L703) |
| `acm-uninstall` | [NewController](../../mgmt-agent/pkg/controller/acmuninstall/controller.go#L142) · [Run](../../mgmt-agent/pkg/controller/acmuninstall/controller.go#L171) · [ownership gates](../../mgmt-agent/pkg/controller/acmuninstall/ownership_gates.go) | [Construction](../../mgmt-agent/cmd/options.go#L347) · [Launch](../../mgmt-agent/cmd/options.go#L710); one singleton worker |
| `DataplaneController` | [NewDataplaneController](../../sessiongate/pkg/controller/dataplanecontroller.go#L49) · [Run](../../sessiongate/pkg/controller/dataplanecontroller.go#L93) | [Construction](../../sessiongate/cmd/options.go#L230) · [Launch](../../sessiongate/cmd/options.go#L337) |
| `SessionControlPlaneController` | [NewSessionController](../../sessiongate/pkg/controller/sessioncontroller.go#L87) · [Run](../../sessiongate/pkg/controller/sessioncontroller.go#L172) | [Construction](../../sessiongate/cmd/options.go#L215) · [Launch](../../sessiongate/cmd/options.go#L363) |
| `swift-startup-recorder` | [New](../../swift-recorder/pkg/recorder/recorder.go#L109) · [Run](../../swift-recorder/pkg/recorder/recorder.go#L358) · [sync](../../swift-recorder/pkg/recorder/recorder.go#L420) | [Construction](../../swift-recorder/cmd/cmd.go#L191-L197) · [Launch](../../swift-recorder/cmd/cmd.go#L260) |
| `swift-router-check` | [New](../../swift-recorder/pkg/routercheck/controller.go#L81) · [Run](../../swift-recorder/pkg/routercheck/controller.go#L122) · [sync](../../swift-recorder/pkg/routercheck/controller.go#L226) | [Construction](../../swift-recorder/cmd/cmd.go#L212-L216) · [Launch](../../swift-recorder/cmd/cmd.go#L261-L263) |

All 148 registry identities are distinct (137 backend including the SKU reader,
10 Fleet and one shared union type). The 22 other concrete Run implementations
are three kube-applier types, 15 management-agent types, two sessiongate types and two SWIFT observers.
`snapshot-pvc-finalizer-cleanup` is the runtime constant for the
`SnapshotPVCFinalizerCleanupController` implementation; watcher types without a
queue-name literal are identified by their Go type. Backend's 136 zone
registrations plus SKU and shared union yield 138 launch entries; Fleet's ten
plus shared union yield eleven. Enabled predicates can reduce either launch set.
Source-only wrappers, informer runners, HTTP/metrics servers and collector loops
are excluded rather than counted as additional business controllers.

The detailed entries below distinguish periodic resync, delayed polling, error
retry and completion observations. The source census totals 137 backend,
10 Fleet, three kube-applier, 15 management-agent, two sessiongate, one
shared controller type and two SWIFT observers.

### Registration and trigger conventions

Key-scoped backend and Fleet watching wrappers request periodic resync only for
their primary key resource. Secondary informer handlers use zero resync while
retaining real add/update/delete notifications; they do not multiply the primary
periodic tick. Error retry, explicit delayed requeue, and result cooldown remain
separate mechanisms. See the [generic wrapper](../../internal/controllerutils/generic_watching_controller.go)
and [cluster adapter](../../backend/pkg/utils/controllerutils/cluster_watching_controller.go).
Controller-specific handlers outside these adapters retain their own schedules.

| Service | Startup evidence |
|---|---|
| Backend | [backend.go](../../backend/pkg/app/backend.go) launches the unordered [controller registry](../../backend/pkg/app/controller_registry.go), including conditional deny-assignment registration and all validation/metrics instances; [ControllerContext](../../backend/pkg/controllers/controllerconfig/context.go) owns shared dependencies |
| Fleet | [controller_registry.go](../../fleet/pkg/manager/controller_registry.go), per-package `registration.go` files under [controllers](../../fleet/pkg/controllers/), and [manager.go](../../fleet/pkg/manager/manager.go) for leader election |
| Kube-applier | [kube_applier.go](../../kube-applier/pkg/app/kube_applier.go); read manager creates target read controllers dynamically |
| Management-agent | [options.go](../../mgmt-agent/cmd/options.go) |
| Sessiongate | [options.go](../../sessiongate/cmd/options.go) |

The backend registry contains **138 potential launches**: 136 instances in the billing,
cluster, clusterresources, cosmosmigration, datadump, externalauth, metrics,
mismatch, nodepool, and azuredeploymentstackdesires zones, the Azure SKU cached-reader controller, and the
shared union kube-applier informer controller. This matches the catalog's 137
backend instances plus the separately counted shared union controller.
`ClusterDenyAssignment` is instantiated and launched only when `HasRealFPA` is
true; the flag is also passed to cluster creation. Independently,
`ManagedResourceGroupWatching` launches only when
[`OrphanedMRGCleanupConfig.Enabled()`](../../backend/pkg/controllers/controllerconfig/orphaned_mrg_cleanup_config.go)
finds a nonempty target ownership AFEC string or excluded ownership AFEC list.
The two mock-FPA role controllers launch only when `HasRealFPA` is false;
`AzureDeploymentStackDesires` always registers. With the orphan-MRG watcher disabled and no Kusto client, 133 entries launch with real FPA and 134 with mock FPA. Enabling the watcher adds one in either mode. Providing a Kusto client adds two in either mode: the alert-episode reader and its metrics consumer. The largest enabled set is 137; the deny and mock-FPA paths are mutually exclusive.

Each top-level controller package owns a `registration.go` file and a `Register`
function: [billing](../../backend/pkg/controllers/billing/registration.go),
[cluster](../../backend/pkg/controllers/cluster/registration.go),
[clusterresources](../../backend/pkg/controllers/clusterresources/registration.go),
[cosmosmigration](../../backend/pkg/controllers/cosmosmigration/registration.go),
[datadump](../../backend/pkg/controllers/datadump/registration.go),
[externalauth](../../backend/pkg/controllers/externalauth/registration.go),
[metrics](../../backend/pkg/controllers/metrics/registration.go),
[mismatch](../../backend/pkg/controllers/mismatch/registration.go), and
[nodepool](../../backend/pkg/controllers/nodepool/registration.go), and
[Azure deployment-stack desires](../../backend/pkg/controllers/azuredeploymentstackdesires/registration.go).
The [SKU](../../backend/pkg/azure/cachedreader/registration.go) and
[union](../../internal/database/unioninformers/kubeapplier/registration.go) packages
register their existing shared supporting-controller instances. The app only
aggregates these registrations. Keys lowercase the name constants in the actual
controller implementation packages; there are no app-owned controller constants
or construction/launch order lists.

Controller construction precedes leader election. Within the backend process,
once leading, its backend, Fleet and AzureResources informer factories, the union and SKU
controllers, the enabled alert-episode reader, and their consumers launch from one unordered map. Each consumer's existing `Run` waits for cache sync after
installing its queue-shutdown defer and before starting workers or periodic
reconciliation. Registration-time factory adapters track every informer/lister
accessor used by constructors, including lister-only dependencies; union consumers
also wait on the union surface's authoritative `HasSynced` signal. These adapters
return the original informers and listers; they create no caches or queues.

Backend and fleet factories also expose aggregate `HasSynced` methods. Backend
startup uses the per-consumer dependency gates instead of waiting on these
aggregate signals before launching controllers: unrelated caches do not delay a
consumer, and all cache producers can start regardless of map iteration order.

The union controller waits for the management-cluster cache and delivery of its
initial handler events, then independently runs its workers and per-MC informers.
Union readiness requires registration for every discovered MC identity and initial
sync of both desire caches for those MCs. Empty fleet discovery must complete before
an empty union becomes ready. Unavailable factories retry through the workqueue;
failed initial lists remain unready while the informers retry. Waits honor leader
context cancellation and do not hold topology locks. Producers never wait on their
own readiness. This is a startup barrier, not dynamic-membership read-error gating:
later MC additions/removals retain existing eventual-consistency behavior. Per-MC
relist durations are unchanged. The [node-pool registrations](../../backend/pkg/controllers/nodepool/registration.go)
pass the same SKU cached reader to the ephemeral-disk, premium OS disk, VM-quota,
encryption-at-host and availability-zone validators. Each caller can cancel its wait on a cache miss.

`ControllerContext` carries the shared informer factories rather than individual
informers or listers. Each named instantiation adapter obtains only the
informer/lister pairs its constructor needs through those factories' accessors;
it does not create new factories or caches. The context's
`AsyncOperationNotificationClient` remains `http.DefaultClient`, used by
operation controllers to POST status notifications to `Operation.NotificationURI`.

Registry entries use 20 workers by default, one for each of the eight metrics
controllers, the union informer controller, Cincinnati seeding, rollout retirement
and DNS claim cleanup. The alert-episode reader registers one worker and runs one timed query loop. The registry assigns
five workers to
`PendingCleanup`, `CosmosMigration` and `CosmosRolloutVersionMigration`, and ten for
`DeleteOrphanedCosmosResources`. `ManagedResourceGroupWatching` has 50 processor
workers, separate from its single subscription-discovery worker.
`CreateBillingDoc` retains its 60-second resync.
The former `BackfillClusterUID` controller and its registration are removed; it is
not a legacy runnable in this checkout. Registry keys are lowercased existing
controller names; log, metric, and persisted controller identities are unchanged.
These startup gates do not change the catalog's reconciliation effects or the
field/condition edges in the lifecycle DOT sources and PNGs below.

“Cluster”, “node pool”, “external auth”, “credential request” and “credential
revocation” in Trigger identify the resource key passed to the shared watching
wrapper. These wrappers also map related document events onto the owning key;
where supplied, union kube-applier informers add mirrored-resource events.
Watching-controller constructors expose `AddInterestingResource` through their
returned controller API; calls are handled by the underlying generic controller.
The shared filter is opt-in; controller constructors and
[billing registration adapters](../../backend/pkg/controllers/billing/registration.go)
register the resource types and names read by their reconciliation
(case-insensitive, with `*` matching any name of a registered type). The
[generic event filter](../../internal/controllerutils/generic_watching_controller.go#L289-L303) checks the event’s resource type and name before mapping it to a key. The [KAS delivery constructor](../../backend/pkg/controllers/cluster/k8sresources/kube_apiserver_serving_certificate_controller.go)
registers its cluster/provider inputs and two named desire pairs; DNS allocation,
backfill and claim cleanup also register their specific interests. Fleet and
other callers without registrations continue accepting their configured events.
Interests filter existing informer events; they do not add subscriptions or
parent-to-child fan-out. The filter applies once to the incoming
event before resolving its owning key, so an accepted child event can traverse
unregistered ancestors while respecting the maximum depth. Explicit enqueues and
error retries bypass resource-event filtering; accepted resync events still obey
cooldowns. These registrations do not change domain writes, gates, informer wiring or lifecycle diagram edges.
The default active-operation cooldown gates equal-ETag notifications at 10s
with an active operation and five minutes without one; operation-list errors
use the active timer. These are not absolute execution-rate limits: adds,
deletes, changed ETags, explicit enqueues and returned-error retries bypass this
queue-side gate. See [cooldown.go](../../backend/pkg/utils/controllerutils/cooldown.go).
The [shared cooldowns](../../internal/controllerutils/cooldown.go) keep
process-local LRU timestamps, not durable scheduling state; eviction or restart
forgets them. Eligibility requires strictly later than the recorded time. The
fixed checker stamps on acceptance; the settable checker stamps only when set.
See [backend controller wrappers](../../backend/pkg/utils/controllerutils/) and the
[shared queue implementation](../../internal/controllerutils/generic_watching_controller.go).
The current [generic watch implementation](../../internal/controllerutils/generic_watching_controller.go)
also enqueues deletes, including informer tombstones. Interests filter the
original resource before bounded owner-key mapping; malformed tombstones are
ignored. Successful registrations contribute both source and event-handler cache
sync barriers where available. Backend resource wrappers apply periodic resync
only to their primary resource informer; provider, management-cluster-content and
union desire watches use zero resync while still delivering add/update/delete
events. Credential request/revocation wrappers watch both ApplyDesire and ReadDesire.

| Explicit child/descendant event consumer | Sources and owner mapping |
|---|---|
| ClusterDegradedAggregator, NodePoolDegradedAggregator, ExternalAuthDegradedAggregator | Child `Controller` records enqueue their parent resource, including record deletion. |
| ExternalAuthDeletionController | Union ApplyDesire and ReadDesire events for an external-auth-scoped child enqueue its owning external auth, including on removal. |
| ClusterCredentialDeletionMarkerController | Child credential requests and revocations retrigger deletion marking. |
| ClusterChildResourcesCleanupController, ClusterDeletionController | Child node pools, external auths, credential requests and revocations retrigger cleanup, including removal. Both accept directly cluster-scoped ApplyDesire events; only child cleanup also accepts ReadDesire events. The final controller's resource-interest filter excludes ReadDesires despite the wrapper attaching their informer. |
| ClusterResources | Child node-pool events retrigger desired manifests and ordered teardown. Its constructor passes no union informer: desire completion is observed on the 30s primary resync or another subscribed input, not a direct union notification. Declared interests alone do not subscribe to a source. |
| MinorUpgradeNormalClusterDesiredVersion | Node pools and their nested ServiceProviderNodePools map up at most two levels; changes/deletions retrigger version-skew checks. |
| CreateClusterScopedReadDesires, CreateNodePoolScopedReadDesires | Union desire events enqueue the owning resource; missing reads can be repaired without waiting for primary resync. |

These events enable reconciliation; they do not satisfy cleanup, ownership or
version-skew gates themselves. Constructor links in the corresponding entries
provide the subscriptions; periodic resync and error retry still apply.

Intervals below are periodic resyncs unless explicitly called cooldowns, polls or
expiry timers. Returned errors normally cause rate-limited retries; a no-work
return waits for another event/resync. An earliest-recheck gate can suppress work
on a queued key. Fleet stamp wrappers default to a five-minute informer resync.
The generic `Run` waits for registered cache barriers before starting workers;
each dequeued attempt increments the optional reconcile counter, including
no-ops and retries. Success forgets queue retry history; failure requeues with
rate limiting, without a retry-count ceiling. This counter does not prove any
domain effect occurred. Backend [cache tracking](../../backend/pkg/controllers/controllerconfig/cache_sync.go)
collects informer/lister dependencies during construction (plus an explicitly
requested union barrier); it does not discover later accesses or guarantee
fresh cross-resource observations after startup.

The wrappers can create/update child `Controller` records for reconciliation
conditions and bookkeeping, even when a syncer has **no domain writes**. In the
backend [status helpers](../../backend/pkg/utils/controllerutils/util.go),
`ReportSyncError` records `Degraded` (`NoErrors` or `Failed`), not `IntentFailed`
or domain validation. `WriteController` skips semantically unchanged records,
otherwise performs one replacement with no conflict retry. Status persistence
is separate from domain effects; a status-write error can retry already-successful
domain work. Get-or-create handles a create conflict by rereading and allows one
context-cancellable soft-delete-TTL wait/retry after a repeated not-found result.
Panic-status recording is best effort, not guaranteed recovery. These writes are
wrapper-specific: the per-rollout wrapper directly delegates without a child
`Controller` record. The
[subscription wrapper](../../backend/pkg/utils/controllerutils/subscription_watching_controller.go)
also delegates without inherited status writes. Cluster,
[node-pool](../../backend/pkg/utils/controllerutils/nodepool_watching_controller.go)
and [external-auth](../../backend/pkg/utils/controllerutils/external_auth_watching_controller.go)
wrappers skip reconciliation on a cached resource 404, but delegate other lookup
errors to the syncer; all three return a nil queue-side cooldown checker.
[Credential-request](../../backend/pkg/utils/controllerutils/system_admin_credential_request_watching_controller.go)
and [revocation](../../backend/pkg/utils/controllerutils/system_admin_credential_revocation_watching_controller.go)
wrappers also use no queue-side cooldown. Both first check their credential
resource in the cache: NotFound skips the syncer and inherited status writes,
and other lookup errors return immediately. After a successful precheck, the
syncer runs and status persistence is attempted even if the resource disappears
during reconciliation. The backend
[management-cluster wrapper](../../backend/pkg/utils/controllerutils/management_cluster_watching_controller.go)
likewise checks cached management-cluster existence, skipping NotFound and
returning other lookup errors before domain work or status writes; it delegates
cooldown selection to its syncer. The Fleet [stamp wrapper](../../fleet/pkg/controllers/base/stamp_watching_controller.go#L122-L128)
delegates directly to its syncer. The Fleet
[management-cluster wrapper](../../fleet/pkg/controllers/base/management_cluster_watching_controller.go#L117-L146)
checks for the cached parent, runs the syncer, then attempts a child Controller status write
even when the syncer returns an error. Operation controllers watch active operations
and require matching request/resource type and nonterminal status; create/update
pollers also check the resource's active-operation reference. Their
[status helper](../../backend/pkg/utils/operationutils/utils.go)
updates operation/resource state transactionally and handles async notification.
`UpdateOperationStatus` batches the operation replacement with an eligible live
cluster/node-pool/external-auth replacement in the same subscription partition.
A missing resource, mismatched `ActiveOperationID`, absent `ExternalID`, or an
already-matching nonterminal resource state skips only the resource update;
unknown resource types and other read errors abort. Terminal resource updates
clear the matching active-operation reference. Both replacements enforce ETags;
the helper does not retry conflicts internally. `PatchOperationAt` replaces
only the operation, also with ETag protection. Both stamp `LastTransitionTime` whenever they write and preserve the
existing `Error` when the supplied error is nil, even for a successful status.
`NeedToPatchOperation` compares error pointers rather than deep content and also
permits a rewrite of unchanged terminal status while `NotificationURI` remains.

Notification is **after** persistence, not part of the transaction. The helper
POSTs ARM status JSON only for terminal operations with a URI and a supplied
callback; HTTP status below 400 is accepted. On success it re-reads the operation
and separately replaces it with an empty URI using the refreshed ETag. It does
not compare that refreshed URI with the URI just posted. POST, re-read and URI
clear failures are logged, not returned to the reconciliation queue. A crash
between delivery and clearing can duplicate delivery if invoked again, but this
is not a durable delivery guarantee: the
[active-operation informer](../../internal/database/informers/coreinformers/informers.go)
filters terminal operations regardless of a remaining URI. ARM completion and
notification delivery must therefore not be treated as the same success gate.

The shared delete-completion helper soft-deletes the
resource, lists only direct children, skips cluster/node-pool/external-auth
Controller records, and soft-deletes the other listed children before a standalone
Succeeded operation replacement and optional notification attempt. It checks iterator errors and
refuses a child without a typed `ResourceID`; it does not recursively sweep
grandchildren or atomically couple cleanup to operation completion. It also does
not clear an existing operation error when passing nil to `PatchOperationAt`.
Node-pool, external-auth and unlinked cluster deletes supply the current clock time. A linked cluster delete supplies the persisted cutoff through [SetDeleteOperationAsCompletedAt](../../backend/pkg/utils/operationutils/utils.go#L708-L721).
The [generic operation wrapper](../../backend/pkg/utils/controllerutils/generic_operation.go)
queues active-operation adds/updates (including resync), not deletes; it ignores
missing `ExternalID` and calls the domain `ShouldProcess` before enqueueing.
It does not compare ETags or apply a cooldown. A queued retry calls
`SynchronizeOperation` without rerunning `ShouldProcess`, so fresh execution
guards belong to the domain implementation. Startup waits for dependency cache
barriers supplied by registration; unlike generic resource watchers, this
constructor does not retain the event-handler registration's sync barrier.
Its inherited status is a child of the target cluster/node pool/external auth,
keyed by controller name rather than operation ID: concurrent operations for
the same target/controller share that record, not independent histories.
Create/update pollers select the worst provisioning state, then choose an error
code only from sources reporting that state: `Invalid*` codes take precedence,
other codes rank next, and `InternalServerError` is the default for non-successful
states. Successful states have no error code. Equal-priority codes keep the first
source in the stable provisioning-state/message sort.
On failure, [cluster create](../../backend/pkg/controllers/cluster/operations/operation_cluster_create.go#L186)
persists the structured error when the evaluator supplies one, including nested
details. [Cluster update](../../backend/pkg/controllers/cluster/operations/operation_cluster_update.go#L188)
and node-pool [create](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_create.go#L175)
and [update](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_update.go#L182)
build the error from the selected code and message. If monitoring expires with
partial observations, the [deadline helper](#operation-deadlines-and-ownership)
builds a new failure from the available code and diagnostics.

Validation instances use the [cluster wrapper](../../backend/pkg/controllers/cluster/validation/cluster_validation_controller.go)
or [node-pool wrapper](../../backend/pkg/controllers/nodepool/validation/nodepool_validation_controller.go).
They reconcile one named condition in `Status.Validations` (removing it for Skipped),
respect result-specified `EarliestRetryAfter` with outcome-dependent delayed enqueue/cooldown,
and suppress repeated Unknown results when a previous condition exists. See the
[validation wrapper details](#clustervalidation--nodepoolvalidation); the validators'
Azure calls are checks, not provisioning.

### Cluster Service request budgets

The shared [request budgets](../../backend/pkg/utils/controllerutils/cluster_service_timeouts.go)
are `CSReadTimeout = 15s` and `CSWriteTimeout = 15s`. These bound individual
reconciliation phases, not the ARM operation's create/update/delete deadline,
informer resync, cooldown or polling cadence. Cancellation/errors follow the
caller's existing error path; a timed-out request is not proof that an external
write did not happen or that an ARM operation completed.

| Callers | Bounded Cluster Service phase |
|---|---|
| Cluster, node-pool and external-auth create controllers | One 15s write context covers lookup/recovery and any POST, rather than a fresh budget for each call. Persisted intent/IDs and later observations retain their existing recovery roles. |
| Cluster, node-pool and external-auth update dispatch | One 15s write context covers the prerequisite GET and any update. |
| Cluster, node-pool and external-auth delete dispatch | DELETE uses a 15s write context; successful dispatch, absence observation and Cosmos cleanup remain separate. |
| Cluster, node-pool and external-auth operation create/update/delete pollers and their Cluster Service ID clearers | Reads use 15s contexts. Cluster status conversion and its delegated failed-inflight-check reads share the caller's context where invoked. A 404 still has caller-specific meaning, not generic success. |
| ManagementClusterPlacementSync, ClusterBaseDomainPrefixSync, DesiredControlPlaneSize | Their Cluster Service GET uses a 15s read context. |
| TriggerNodePoolUpgrade | One 15s write context covers node-pool policy iteration and any POST. |
| [ClusterResources](#clusterresources) | A cache miss or expired entry gives `GetClusterResources` its own 20s fetch budget; successful responses are reused for less than 10s. Subsequent desire reconciliation is not placed under that fetch context. |
| [ClusterServiceMatchingClusters](#clusterservicematchingclusters) | One 5m context covers all pages of the [cluster list](../../internal/ocm/iterators.go#L157-L203). The iterator yields each item as returned. Each orphan DELETE has its own 15s write budget from the parent context. |
| [CSStateDump](#csstatedump) | Cluster GET uses 15s; the node-pool listing has a separate 2m budget. Logging remains best-effort rather than operation completion. |

The cluster, node-pool and external-auth create/update/delete dispatchers, their
Cluster Service ID clearers and delete-operation error paths wrap the original
Cluster Service error rather than copying selected fields into a replacement
error. Caller-specific 404 handling and external-completion predicates remain
separate from persisted error-message normalization.

[ReportSyncError](../../backend/pkg/utils/controllerutils/util.go#L357)
logs the original sync error before normalizing its persisted Degraded message with
[RedactDynamicSyncErrorMessageFields](../../backend/pkg/utils/controllerutils/util.go#L342).
That helper removes matching AADSTS timestamps, trace/correlation IDs and tenant-expiration
identifiers, ARM retry-duration values (preserving their units), and Cluster Service
timestamps/operation identifiers. It is not a general secret sanitizer. Nil errors
still set Degraded=False/NoErrors; failures set Degraded=True/Failed. `WriteController`
passes context to mutations and skips Replace when the resulting document is unchanged;
this normalization does not suppress errors or alter retry/completion predicates.

### Conditional Cosmos soft deletion

[ResourceCRUD and ValidatingResourceCRUD](../../arohcp-cosmos-client/storage/cosmosstorageutils/crud_nested_resource.go)
expose `DeleteWithETag`; validating and storage-layer wrappers preserve that expected
ETag and normal request attribution. The [shared helper](../../arohcp-cosmos-client/storage/cosmosstorageutils/crud_helpers.go)
live-reads the document: missing or already soft-deleted succeeds regardless of
the supplied ETag. A live nondeleted document with a different ETag returns HTTP
412 without modification. Otherwise it sets the envelope deletion timestamp/TTL,
increments content instanceVersion when content exists, and replaces using the
same If-Match ETag. A race after the read can still produce 412. Ordinary Delete
uses the ETag from its own live read; it does not enforce a caller's earlier
evaluation. Neither form performs an immediate physical delete or external Azure/
Kubernetes deletion. Rollout retirement uses the conditional form to protect the
status decision it evaluated.

### Backend: cluster provisioning and Azure resources

#### CreateServiceProviderCluster

[Source](../../backend/pkg/controllers/cluster/creation/create_service_provider_cluster_controller.go) · **Trigger:** Cluster and default ServiceProviderCluster; 1m Cluster resync.

Creates the missing `ServiceProviderCluster` document; subsequent controllers own its version, placement and Azure-resource fields. Cached cluster absence or deletion skips work; an existing cached provider also skips work. On cached provider absence, the live get-or-create helper reads, creates the empty singleton, and re-reads on create conflict. A soft-delete conflict permits one context-cancellable TTL+1 wait/retry. Initialization itself does not recheck live parent deletion or establish readiness.

#### ClusterPendingClusterServiceIDAssign

[Source](../../backend/pkg/controllers/cluster/creation/cluster_pending_cluster_service_id_assign_controller.go) · **Trigger:** Cluster; 1m.

For a cached nondeleting cluster with a nil pending ID and nil/empty confirmed ID, live-reads the cluster and persists a newly generated `ServiceProviderProperties.PendingClusterServiceID` before dependent Azure/Cluster Service work. It uses the live document and ETag without repeating the predicate. It can therefore assign a pending ID to a now-deleting or already-confirmed cluster, or replace a pending ID assigned in the meantime. The write preserves the live deletion timestamp and confirmed ID. A 412 on the [conditional replacement](../../arohcp-cosmos-client/storage/cosmosstorageutils/crud_helpers.go#L396) defers assignment to a later pass. The ID uses the ARO-HCP cluster path and a lower-case base32 KSUID.

#### Placement

[Source](../../backend/pkg/controllers/cluster/placement/placement_controller.go) · **Trigger:** Cluster and ServiceProviderCluster; 5m resync, explicit 29s retry when no fit exists. Fleet management-cluster/scheduling interests are declared but not subscribed by this cluster wrapper; fleet-only changes are revisited through retries/resync. Attached management-content and desire handlers are filtered out by this controller's interests.

Requires both cached cluster documents, unresolved `Spec.ManagementClusterResourceID`, no deletion timestamp and a nonterminal provisioning state. Reads fleet scheduling policy, `Ready`, `CapacityDataCurrent` and `ScalingDataCurrent`. For SWIFT HCPs, selects the eligible management cluster with the most available SWIFT NICs (resource-ID order breaks ties); needs zero NICs for non-SWIFT HCPs (`CustomerProperties.Platform.VnetIntegrationSubnetID` is nil), one for SWIFT SingleReplica and three for other SWIFT HCPs. Available capacity subtracts the greater of observed usage/requests, plus reservations for not-ready and pending HCPs, from the scale ceiling. Existing `NotReadyResourceIDs` and `PendingAssignedClusters` reservations use the same per-HCP networking-mode and control-plane-availability rules, conservatively reserving three NICs when the HCP cannot be read from the cache. Zero-NIC requests still require eligible management clusters with nonnegative NIC headroom and retain pending assignment records.

For zero-NIC demand only, prefers lower dominant CPU/memory contention: the maximum across CPU and memory of `max(ObservedResources.Requests, ObservedResources.Usage) / ObservedResources.Capacity`. The denominator is current capacity, not the scale ceiling; scores above 100% remain rankable. A score requires both resource keys in all three maps, finite values, positive capacities, nonnegative requests/usage, and a nonzero `ObservedResources.LastReportedAt` no more than five minutes old and not in the future. Known scores (including zero) beat unknown scores. Equal known scores prefer fewer distinct non-nil pending assignment IDs (case-insensitive), then resource-ID order. If all fitting candidates have unknown scores, legacy NIC ordering is retained. This is an approximate HCP-only numerator, not total worker workload utilization. Pending counts only break equal known scores and do not guarantee balancing with lagging caches or concurrent decisions; no CPU/memory reservation or aggregate HCP demand estimate is introduced.

Reserves `ManagementClusterScheduling.Status.PendingAssignedClusters` before replacing `ServiceProviderCluster` with both `Spec.ManagementClusterResourceID` and `Status.Placement.Conditions[CapacityAvailable]=True`. If no fit exists, records False for known blockers/exhaustion or Unknown for incomplete evaluation and enqueues a retry after 29s. The create-operation poller owns the overall deadline and customer-visible failure.

Scores and pending counts are transient evaluation data, not persisted fields; recorded placements are not rebalanced.

#### FetchMSIIdentitiesInfo

[Source](../../backend/pkg/controllers/cluster/identity/fetch_msi_identities_info.go) · **Trigger:** Cluster and ServiceProviderCluster interests; 1m resync, jittered 12h recheck.

Skips deleting clusters, missing provider documents, and empty Managed Identities Data Plane identity URLs. Reads service-managed and control-plane operator credentials from that data plane; deduplicates control-plane IDs case-insensitively and matches returned credentials by ResourceID rather than order. A changed desired ID set bypasses the cooldown; matching IDs honor the future recheck even when stored client/principal IDs are nil. Collection, request, count, or response-ID failures return without writing: errors are **not** stored under `Status.MSIManagedIdentities`. Successful responses replace both identity groups, including nil/empty client/principal IDs, and set the jittered recheck. Cached-ETag precondition failures are ignored without persisting the replacement. Observes identities; does not create them.

| | Object | Fields |
|---|--------|--------|
| Read | `HCPOpenShiftCluster` | <ul><li>`ServiceProviderProperties.DeletionTimestamp` (NeedsWork)</li><li>`ServiceProviderProperties.ManagedIdentitiesDataPlaneIdentityURL`</li><li>`CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.ControlPlaneOperators`</li><li>`CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.ServiceManagedIdentity`</li></ul> |
| Read | `ServiceProviderCluster` | <ul><li>`Spec.EarliestRecheckTimesByController["FetchMSIIdentitiesInfo"]` (NeedsWork)</li><li>`Status.MSIManagedIdentities.ControlPlaneOperatorsIdentities` (deep-equal before write)</li><li>`Status.MSIManagedIdentities.ServiceManagedIdentity` (deep-equal before write)</li></ul> |
| Read | Managed Identities Data Plane | <ul><li>`GetUserAssignedIdentitiesCredentials`</li></ul> |
| **Write** | **`ServiceProviderCluster`** | <ul><li>**`Status.MSIManagedIdentities.ControlPlaneOperatorsIdentities`** = map keyed by lowercased resource ID (`ResourceID`, `ClientID`, `PrincipalID`)</li><li>**`Status.MSIManagedIdentities.ServiceManagedIdentity`** = `ResourceID`, `ClientID`, `PrincipalID`</li><li>**`Spec.EarliestRecheckTimesByController["FetchMSIIdentitiesInfo"]`** = now + jittered 12h interval</li></ul> |

---

### Other Controllers

#### PlacementController

**File:** [placement_controller.go](../../backend/pkg/controllers/cluster/placement/placement_controller.go)
**Trigger:** Cluster and default ServiceProviderCluster events, keyed by cluster. Only Cluster resyncs every 5 minutes. Twenty workers handle reconciliation, with a 29-second retry for unresolved capacity decisions.
**Gate (needsWork on ServiceProviderCluster and Cluster):**
- `ServiceProviderCluster.Spec.ManagementClusterResourceID` == nil
- Both `ServiceProviderCluster` and `HCPOpenShiftCluster` are present in the informer caches
- `HCPOpenShiftCluster.ServiceProviderProperties.DeletionTimestamp` == nil
- `HCPOpenShiftCluster.ServiceProviderProperties.ProvisioningState.IsTerminal()` == false

Resolves the scheduler's *desired* placement (`Spec.ManagementClusterResourceID`) from cached management-cluster and scheduling observations. Eligible management clusters are `Schedulable`, have `Ready=True`, and have a scheduling document with both `CapacityDataCurrent=True` and `ScalingDataCurrent=True`. Available SWIFT-NIC capacity is `ScaleCeiling.Capacity - max(ObservedResources.Usage, ObservedResources.Requests)`, reduced by each non-nil `NotReadyResourceIDs` and `PendingAssignedClusters` entry's NIC reservation. Non-SWIFT HCPs need zero NICs; SWIFT SingleReplica needs one and other SWIFT HCPs need three. Cache-missing reservations conservatively need three. SWIFT selection prefers most available NICs, then lowest resource ID. Zero-NIC selection instead prefers a known CPU/memory contention score over unknown, lowest score, then fewest distinct pending assignments and lowest resource ID; only when all scores are unknown does it use NIC ordering. Scores require valid CPU/memory capacity, request and usage values and a nonfuture report at most five minutes old; the score is the maximum of max(request, usage)/current capacity for CPU and memory. It excludes non-HCP work and pending CPU/memory demand. Zero-NIC placements still require nonnegative NIC headroom.

Each completed selection records `Status.Placement.Conditions[CapacityAvailable]`:
- `True` / `Available`: a suitable management cluster was found, even if other candidates have incomplete observations.
- `False` / `InsufficientCapacity`: eligible candidates were evaluated, but none had enough capacity.
- `False` / `NoEligibleManagementCluster`: all candidates were evaluated and none were eligible, or there were no candidates.
- `Unknown` / `EvaluationIncomplete`: no fit was found and at least one candidate could not be assessed because required observations or configuration were unavailable.

When no fit is found, the controller persists the condition with internal per-candidate diagnostics and schedules a 29-second retry without returning a reconciliation error. Operational failures, including read/write errors and write conflicts, still return errors for workqueue backoff. When a fit is found, it first reserves capacity using the exact evaluated cached scheduling snapshot and its ETag, not a fresh live read. An already-listed reservation skips that write. It then records `Spec.ManagementClusterResourceID` and `CapacityAvailable=True` in one separate SPC `Replace` using the cached provider's ETag. A crash/conflict can leave an unused reservation; these cross-container writes are not atomic. Unchanged SPC state does not trigger a write. There are no rollout backfills from observed Status or Cluster Service.

| | Object | Fields |
|---|--------|--------|
| Read | `ServiceProviderCluster` | <ul><li>`Spec.ManagementClusterResourceID` (NeedsWork: must be nil)</li><li>`Status.Placement.Conditions` (merge the capacity condition; skip unchanged state)</li></ul> |
| Read | `HCPOpenShiftCluster` | <ul><li>`ServiceProviderProperties.DeletionTimestamp` (skip deleting clusters)</li><li>`ServiceProviderProperties.ProvisioningState` (skip terminal clusters)</li><li>`CustomerProperties.Platform.VnetIntegrationSubnetID` (nil means zero SWIFT NICs)</li><li>`ServiceProviderProperties.ExperimentalFeatures.ControlPlaneAvailability` (one NIC for a SWIFT SingleReplica HCP, three for other SWIFT HCPs; the same rules size existing reservations)</li></ul> |
| Read | `ManagementCluster` (all, cached) | <ul><li>`Spec.SchedulingPolicy`, `Status.Conditions[Ready]`, `ResourceID` (including parent stamp identifier)</li></ul> |
| Read | `ManagementClusterScheduling` (cached snapshot for both evaluation and the ETag-guarded reservation) | <ul><li>`Status.Conditions[CapacityDataCurrent]`, `Status.Conditions[ScalingDataCurrent]`</li><li>`Status.ScaleCeiling.Capacity`, `Status.ObservedResources.Usage`, `Status.ObservedResources.Requests`, `Status.NotReadyResourceIDs`, `Status.PendingAssignedClusters`</li><li>`Status.ObservedResources.Capacity` and `LastReportedAt` (denominator and freshness of the non-SWIFT contention score)</li></ul> |
| **Write** | **`ManagementClusterScheduling`** | <ul><li>**`Status.PendingAssignedClusters`** += chosen HCP cluster resource ID (idempotent capacity reservation; conflicts retry the reconcile)</li></ul> |
| **Write** | **`ServiceProviderCluster`** | <ul><li>**`Status.Placement.Conditions[CapacityAvailable]`** = selection result</li><li>**`Spec.ManagementClusterResourceID`** = chosen management cluster resource ID, when a fit is found (same `Replace` as the condition; conflicts retry the reconcile)</li></ul> |

#### PendingCleanupController

**File:** [pending_cleanup_controller.go](../../backend/pkg/controllers/cluster/placement/pending_cleanup_controller.go)
**Trigger:** ManagementCluster informer, 10-minute resync (5 workers)

For each management cluster, the controller removes stale entries from `ManagementClusterScheduling.Status.PendingAssignedClusters`. Effective placement uses the provider's observed `Status.ManagementClusterResourceID`, falling back to desired `Spec.ManagementClusterResourceID`. A matching effective placement retains the reservation even for a deleting/terminal HCP; a different placement or missing provider removes it. With unresolved placement, a cached deleting or terminal HCP releases the reservation; a nondeleting nonterminal HCP or missing cluster retains it. Nil reservation entries are removed. Other cache-read errors abort the sweep. The controller replaces the cached scheduling snapshot only if changed; conflicts retry, with no fresh live read. It subscribes to the MC informer, not every declared interest, so scheduling/cluster/provider changes can wait for MC events or the ten-minute resync. CapacityReportingController separately clears reservations once observed.

| | Object | Fields |
|---|--------|--------|
| Read | `ManagementClusterScheduling` | <ul><li>`Status.PendingAssignedClusters`</li></ul> |
| Read | `ServiceProviderCluster` (per pending entry) | <ul><li>`Status.ManagementClusterResourceID` (effective placement; preferred when set)</li><li>`Spec.ManagementClusterResourceID` (fallback when Status unset)</li></ul> |
| Read | `HCPOpenShiftCluster` (per unresolved pending entry) | <ul><li>[`ServiceProviderProperties.DeletionTimestamp`, `ServiceProviderProperties.ProvisioningState`](../../backend/pkg/controllers/cluster/placement/pending_cleanup_controller.go#L180-L196) (release if deleting or terminal. A cluster cache miss retains the reservation.)</li></ul> |
| **Write** | **`ManagementClusterScheduling`** | <ul><li>**`Status.PendingAssignedClusters`** = stale entries removed (conflict-retried)</li></ul> |

#### ManagementClusterPlacementSync

**File:** [management_cluster_placement_sync.go](../../backend/pkg/controllers/cluster/placement/management_cluster_placement_sync.go)
**Trigger:** Cluster and default ServiceProviderCluster events, keyed by cluster. Only Cluster resyncs every 5 minutes.
Records the observed placement (`Status.ManagementClusterResourceID`) from the Cluster Service provision shard. Cluster Service is queried **only while the observed placement is unknown** (`Status` unset); once a shard has been observed and recorded, the CS lookup is skipped on subsequent syncs.

| | Object | Fields |
|---|--------|--------|
| Read | `ServiceProviderCluster` | <ul><li>`Status.ManagementClusterResourceID` (when already set, the CS lookup is skipped)</li></ul> |
| Read | `HCPOpenShiftCluster` | <ul><li>`ServiceProviderProperties.ClusterServiceID` (skip when unset)</li></ul> |
| Read | Cluster Service | <ul><li>`GetClusterProvisionShard` (only when `Status` is unset)</li></ul> |
| Read | `ManagementCluster` | <ul><li>`ResourceID` (via `GetByCSProvisionShardID`)</li></ul> |
| **Write** | **`ServiceProviderCluster`** | <ul><li>**`Status.ManagementClusterResourceID`** = observed management cluster resource ID (written only when previously unset)</li></ul> |

#### CreateBillingDoc

**File:** [create_billing_doc.go](../../backend/pkg/controllers/billing/create_billing_doc.go)
**Trigger:** Cluster informer, 60-second resync. Declared Subscription interest does not attach an informer or fan parent events down to clusters. The Cluster wrapper returns no cooldown checker.
**Gate (NeedsWork on Cluster):**
- `len(Cluster.ServiceProviderProperties.ClusterUID)` > 0
- `len(Cluster.ServiceProviderProperties.BillingDocumentCosmosID)` == 0
- `Cluster.ServiceProviderProperties.ProvisioningState` == `Succeeded`

| | Object | Fields |
|---|--------|--------|
| Read | `HCPOpenShiftCluster` | <ul><li>`ServiceProviderProperties.ClusterUID` (NeedsWork: must be non-empty)</li><li>`ServiceProviderProperties.BillingDocumentCosmosID` (NeedsWork: must be empty)</li><li>`ServiceProviderProperties.ProvisioningState` (NeedsWork: must be `Succeeded`)</li><li>`SystemData.CreatedAt`</li><li>`CustomerProperties.Platform.ManagedResourceGroup`</li><li>`ID`</li></ul> |
| Read | `BillingDocument` | <ul><li>Lookup by cluster UID in cache, then in live billing storage only on a miss</li></ul> |
| Read | `Subscription` | <ul><li>A new record requires a successful live subscription GET. A missing tenant ID leaves the billing field empty.</li></ul> |
| **Write** | **`BillingDocument`** | <ul><li>`ID` = cluster `ClusterUID`, `SubscriptionID`, `CreationTime`, `Location`, `TenantID`, `ManagedResourceGroup`, `ResourceID`</li></ul> |
| **Write** | **`HCPOpenShiftCluster`** | <ul><li>**`ServiceProviderProperties.BillingDocumentCosmosID`** = billing doc ID</li></ul> |

#### OrphanedBillingCleanup

**File:** [orphaned_billing_cleanup.go](../../backend/pkg/controllers/billing/orphaned_billing_cleanup.go)
**Trigger:** After cache sync, a timer queues the global key immediately. Each subsequent delay is 60 minutes plus up to 10% jitter, measured after the enqueue callback returns. [Worker and timer](../../backend/pkg/controllers/billing/orphaned_billing_cleanup.go#L182-L206) · [Sliding timer](../../vendor/k8s.io/apimachinery/pkg/util/wait/backoff.go#L240-L268)
**Gate:**
- `BillingDocument.DeletionTime` == nil (skip already-deleted docs)
- A missing cached cluster or a consistent ClusterUID/billing link to another document establishes an orphan candidate; invalid or unresolved identity is not sufficient evidence.
- Persist the first observation in `OrphanedSince`; require 24 hours of continued candidacy before recording the cutoff. See the [complete cleanup contract](#orphanedbillingcleanup-1).

| | Object | Fields |
|---|--------|--------|
| Read | `BillingDocument` | <ul><li>All billing docs via lister (list scan)</li><li>`DeletionTime` (skip if non-nil)</li></ul> |
| Read | `HCPOpenShiftCluster` | <ul><li>Cached existence, `ClusterUID` and `BillingDocumentCosmosID`; distinguish a recreated cluster from an unresolved link</li></ul> |
| **Write** | **`BillingDocument`** | <ul><li>**`OrphanedSince`** = first observation or nil when recovered; **`DeletionTime`** = confirmation time after grace, via active-record-conditional `PatchByID`</li></ul> |

#### DeleteOrphanedCosmosResources

**File:** [delete_orphaned_cosmos.go](../../backend/pkg/controllers/mismatch/delete_orphaned_cosmos.go)
**Trigger:** After cache sync, a timer lists subscriptions immediately and staggers their queue entries across 48 minutes. Later sweeps use a 60-minute interval plus up to 10% jitter, measured from the start of each callback. [Subscription scheduling](../../backend/pkg/controllers/mismatch/delete_orphaned_cosmos.go#L463-L489) · [Worker and timer](../../backend/pkg/controllers/mismatch/delete_orphaned_cosmos.go#L492-L521) · [Non-sliding timer](../../vendor/k8s.io/apimachinery/pkg/util/wait/backoff.go#L240-L268)
**Gate:**
- Resources-container rows must not be Cluster roots, must be inside the subscription's resource-group prefix and must use this provider's namespace; subscription-scoped records are excluded.
- Parent is absent from the subscription snapshot, not a fresh point read; creation time (or fallback Cosmos `_ts`) is at least two hours before the sweep start.
- Invalid kube-applier rows with no ResourceID take a separate raw-ID deletion path without the age guard; invalid Resources rows are logged and skipped. See the [detailed sweep contract](#deleteorphanedcosmosresources-1).

| | Object | Fields |
|---|--------|--------|
| Read | Resources container | <ul><li>`ListRecursive` per subscription (untyped parent snapshot)</li><li>`ResourceID` (parent existence check)</li></ul> |
| Read | `ManagementCluster` | <ul><li>All management clusters (for kube-applier desire cleanup)</li></ul> |
| Read | AzureResources container | <ul><li>Untyped subscription-scoped recursive scan. Checks each row’s parent against the Resources snapshot.</li></ul> |
| Read | Kube-applier desires | <ul><li>Untyped recursive scan per management-cluster container, including ApplyDesires of type Delete and ReadDesires</li></ul> |
| **Write** | Orphaned resources | <ul><li>Soft-deletes eligible snapshot orphans via `DeleteByCosmosID`; no live parent recheck</li></ul> |
| **Write** | Orphaned desires | <ul><li>Soft-deletes eligible desire rows (or invalid rows without ResourceID); no direct Kubernetes target deletion</li></ul> |

---

#### ClusterValidation / NodePoolValidation

**File:** [cluster_validation_controller.go](../../backend/pkg/controllers/cluster/validation/cluster_validation_controller.go), [nodepool_validation_controller.go](../../backend/pkg/controllers/nodepool/validation/nodepool_validation_controller.go)
**Trigger:** Cluster/NodePool informer, 1-minute resync
**Gate:** Live Cluster must exist and not be deleting; node-pool validation also live-reads a nondeleting NodePool. Requires the cached provider singleton and a live Subscription. A previously True validation is **not** a permanent completion gate: validations rerun after their result-based cooldown.

[ValidationResult](../../backend/pkg/utils/validationutils/validation_result.go) must have exactly one matching outcome payload, a nonempty reason and a nonnegative optional retry delay. Passed/Failed/Unknown map to True/False/Unknown with the user message; Skipped removes the named condition. With an existing condition, the first ten observed Unknown results preserve it and the eleventh may replace it; an absent condition is written immediately. Passed/Failed reset the process-local counter; Skipped bypasses it without resetting it. The 50,000-entry LRU and process restarts can reset suppression history. Only changed provider documents are replaced. Both cluster and node-pool validation return without error on a 412 before installing the result's next cooldown; informer updates trigger recomputation. Neither persists a separate validation-probe timestamp.

All nonnil result retry delays install a process-local gate. Failed/Unknown also schedule a delayed retry at delay + 1s; Passed/Skipped depend on later events/resync. An event during cooldown requeues for its remaining duration + 1s. Default result constructors use 12h plus up to 50% jitter for Passed, 60s plus up to 50% for all other outcomes. Unknown's reporting policy independently selects reconcile error versus log-only after scheduling; Failed is a validation result, not itself a reconcile error. No provider initialization or Azure mutation is performed by this wrapper.

| | Object | Fields |
|---|--------|--------|
| Read | `ServiceProviderCluster` | <ul><li>`Status.Validations[<name>]` (previous condition for comparison and Unknown suppression)</li></ul> |
| Read | `ServiceProviderNodePool` | <ul><li>`Status.Validations[<name>]` (previous condition for comparison and Unknown suppression)</li></ul> |
| Read | `HCPOpenShiftCluster` | <ul><li>`ServiceProviderProperties.DeletionTimestamp` (SyncOnce: must be nil)</li></ul> |
| Read | `NodePool` | <ul><li>`ServiceProviderProperties.DeletionTimestamp` (SyncOnce: must be nil)</li></ul> |
| **Write** | **`ServiceProviderCluster`** | <ul><li>**`Status.Validations[<name>]`** = condition (True/False/Unknown), or removed for Skipped</li></ul> |
| **Write** | **`ServiceProviderNodePool`** | <ul><li>**`Status.Validations[<name>]`** = condition (True/False/Unknown), or removed for Skipped</li></ul> |

[Cluster operation validation](../../backend/pkg/controllers/cluster/operations/operation_cluster_validation.go)
requires both the operation's nonzero `StartTime` and a non-True condition's
nonzero `LastTransitionTime` to be at least ten minutes old before contributing
`Failed/InvalidResource`. Unknown conditions participate in that same age gate.
There is no additional probe-age, evaluation-generation or validation-completeness
check: all recorded conditions True, or an empty list, contributes Succeeded.
The wrapper's transient-Unknown suppression can retain an older Failed condition;
operation evaluation consumes that recorded condition, not the suppressed result.
This is separate from the immediate RequirementsValid aggregator and from the
overall create/update operation deadline. [Node-pool create](#operationnodepoolcreate)
has a separate **30-minute** age gate for only the applicable disk-encryption-set
permission condition; node-pool update and other validation conditions do not
use either operation-validation age gate.

#### DegradedAggregators (Cluster / NodePool / ExternalAuth)

**File:** [cluster_degraded_aggregator.go](../../backend/pkg/controllers/cluster/status/cluster_degraded_aggregator.go), [nodepool_degraded_aggregator.go](../../backend/pkg/controllers/nodepool/status/nodepool_degraded_aggregator.go), [externalauth_degraded_aggregator.go](../../backend/pkg/controllers/externalauth/status/externalauth_degraded_aggregator.go)
**Trigger:** Resource informer, 1-minute resync

| | Object | Fields |
|---|--------|--------|
| Read | Controller docs | <ul><li>All `Status.Conditions[Degraded]` under the resource</li></ul> |
| Read | Cluster- or node-pool-scoped ApplyDesire / ReadDesire docs | <ul><li>`Status.Conditions[Degraded]` also contributes to the matching Cluster or NodePool aggregate; both aggregates include Delete-type ApplyDesires in their scope. Cluster aggregation excludes node-pool-nested desires</li></ul> |
| **Write** | **`HCPOpenShiftCluster`** | <ul><li>**`Status.Conditions[Degraded]`** = aggregated union</li></ul> |
| **Write** | **`NodePool`** | <ul><li>**`Status.Conditions[Degraded]`** = aggregated union</li></ul> |
| **Write** | **`HCPOpenShiftClusterExternalAuth`** | <ul><li>**`Status.Conditions[Degraded]`** = aggregated union</li></ul> |

Only ClusterDegradedAggregator reads DeploymentStackDesires. Stack observations
enter its aggregate only when an explicit Degraded condition
is non-False and `Status.ObservedSpecHash` equals the canonical current spec hash.
Missing conditions and stale outcomes do not synthesize failure. Stack sources
use `deploymentstackdesire` plus the lowercased resource ID and the same inertia.
An explicitly attached stack child informer requests 1m resync. The executor
keeps invalid intent separate from retryable execution degradation.

#### ClusterRequirementsValidAggregator

**File:** [cluster_requirements_valid_aggregator.go](../../backend/pkg/controllers/cluster/status/cluster_requirements_valid_aggregator.go)
**Trigger:** Cluster / ServiceProviderCluster informer, 1-minute resync
**Gate (SyncOnce preconditions):**
- `Cluster.ServiceProviderProperties.DeletionTimestamp` == nil
- `ServiceProviderCluster` exists

| | Object | Fields |
|---|--------|--------|
| Read | `HCPOpenShiftCluster` | <ul><li>`ServiceProviderProperties.DeletionTimestamp` (SyncOnce: must be nil)</li><li>`Status.UserFacingConditions` (skip write when unchanged)</li></ul> |
| Read | `ServiceProviderCluster` | <ul><li>`Status.Validations` (non-True = Status False or Unknown)</li></ul> |
| **Write** | **`HCPOpenShiftCluster`** | <ul><li>**`Status.UserFacingConditions[RequirementsValid]`** = True/Valid when no failures; False/Degraded with unioned failed validation messages otherwise</li></ul> |

#### NodePoolRequirementsValidAggregator

**File:** [nodepool_requirements_valid_aggregator.go](../../backend/pkg/controllers/nodepool/status/nodepool_requirements_valid_aggregator.go)
**Trigger:** NodePool / ServiceProviderNodePool informer, 1-minute resync
**Gate (SyncOnce preconditions):**
- `NodePool.ServiceProviderProperties.DeletionTimestamp` == nil
- `ServiceProviderNodePool` exists

| | Object | Fields |
|---|--------|--------|
| Read | `NodePool` | <ul><li>`ServiceProviderProperties.DeletionTimestamp` (SyncOnce: must be nil)</li><li>`Status.UserFacingConditions` (skip write when unchanged)</li></ul> |
| Read | `ServiceProviderNodePool` | <ul><li>`Status.Validations` (non-True = Status False or Unknown)</li></ul> |
| **Write** | **`NodePool`** | <ul><li>**`Status.UserFacingConditions[RequirementsValid]`** = True/Valid when no failures; False/Degraded with unioned failed validation messages otherwise</li></ul> |

#### ExternalAuthOIDCClientsDegradedController

**File:** [externalauth_oidc_clients_degraded_controller.go](../../backend/pkg/controllers/externalauth/status/externalauth_oidc_clients_degraded_controller.go)
**Trigger:** ExternalAuth / ServiceProviderExternalAuth informer, 1-minute resync
**Gate (SyncOnce preconditions):**

- `ExternalAuth.ServiceProviderProperties.DeletionTimestamp` == nil
- `ExternalAuth.ServiceProviderProperties.ClusterServiceID` != nil
- `ServiceProviderExternalAuth` exists (created by CreateServiceProviderExternalAuth)
- Parent HostedCluster ReadDesire is successful and has content; otherwise retains the last condition

|           | Object                             | Fields |
| --------- | ---------------------------------- | ------ |
| Read      | `HCPOpenShiftClusterExternalAuth`  | <ul><li>`ServiceProviderProperties.DeletionTimestamp` (needsWork: must be nil)</li><li>`ServiceProviderProperties.ClusterServiceID` (needsWork: must not be nil)</li><li>`Properties.Clients[].Component` (name and auth-client namespace; client type does not change this evaluation)</li></ul> |
| Read      | `ServiceProviderExternalAuth`      | <ul><li>`Status.Conditions` (compared to skip no-op writes)</li></ul> |
| Read      | ReadDesire (HostedCluster)         | <ul><li>`Status.Conditions[Successful]` and decoded HostedCluster `Status.Configuration.Authentication.OIDCClients` (ComponentName, ComponentNamespace, Conditions — Available, Degraded)</li></ul> |
| **Write** | **`ServiceProviderExternalAuth`**  | <ul><li>**`Status.Conditions[OIDCClientsDegraded]`** — False/AsExpected for no declared clients; otherwise True/OIDCClientDegradation when any client is degraded and False/AsExpected when all healthy.</li></ul> |

These inputs are cached. The constructor subscribes to ExternalAuth/provider
events, not parent Cluster, provider-cluster or ReadDesire events; those inputs
are revisited on the primary resync. Union cache readiness is a startup barrier,
not a subscription. No external mutation occurs; inherited Controller status
writes remain separate from the provider health condition.

Client lookup uses case-insensitive component name/namespace. Public and confidential clients are both evaluated: healthy requires `Degraded=False` **and** `Available=True`; missing status/conditions or Unknown is degraded. Known secret/issuer reasons map to customer-safe messages, other reasons to a generic message; only degraded clients appear in the composite message. Writes skip unchanged conditions and defer ETag conflicts; these health observations do not gate create/update operation completion.




#### CreateServiceProviderExternalAuth

**File:** [create_service_provider_externalauth_controller.go](../../backend/pkg/controllers/externalauth/creation/create_service_provider_externalauth_controller.go)
**Trigger:** ExternalAuth / ServiceProviderExternalAuth informer, 1-minute resync
**Gate (SyncOnce preconditions):**

- `ExternalAuth` exists and not deleting
- `ServiceProviderExternalAuth` not yet in lister

|           | Object                             | Fields |
| --------- | ---------------------------------- | ------ |
| Read      | `HCPOpenShiftClusterExternalAuth`  | <ul><li>`ServiceProviderProperties.DeletionTimestamp` (must be nil — skip when deleting)</li></ul> |
| Read      | `ServiceProviderExternalAuth`      | <ul><li>existence check only (skip when already exists)</li></ul> |
| **Write** | **`ServiceProviderExternalAuth`**  | <ul><li>Creates the document via `GetOrCreateServiceProviderExternalAuth` (all default fields)</li></ul> |

The [get-or-create helper](../../arohcp-cosmos-client/storage/corecosmosstorage/service_provider_externalauth.go)
validates the parent resource type and live-reads the singleton before creating
its child resource ID and lowercased subscription partition key. A create conflict
causes another GET; NotFound/Conflict/NotFound permits one context-cancellable
soft-delete TTL+1 wait and retry. Initialization does not live-recheck parent
deletion, create Cluster Service external auth, or establish authentication
readiness. Completion here means the provider document exists; wrapper-owned
Controller status writes remain separate.




#### ExternalAuthOIDCCACertValidityController

[Source](../../backend/pkg/controllers/externalauth/status/externalauth_oidc_ca_cert_validity_controller.go) · [Registration](../../backend/pkg/controllers/externalauth/registration.go) · **Trigger:** ExternalAuth and provider events, primary ExternalAuth key, 1m resync; twenty workers with tracked cache synchronization and no union dependency.

Requires a cached nondeleting ExternalAuth and its provider singleton. Examines
`Properties.Issuer.CA` without reading HostedCluster, Azure, or the issuer endpoint.
Writes provider `Status.Conditions[OIDCIssuerCACertificateInvalid]`: True for expired
or not-yet-valid certificates, False for an empty bundle or certificates inside
their validity windows. An undecodable remainder ends the PEM loop; unexpected PEM
block types and certificate parse failures return errors without replacing the
condition. Replaces only changed conditions; ETag conflicts defer. The user-facing
degraded aggregator consumes this condition alongside OIDCClientsDegraded; it is
not an ARM operation completion gate. Inherited Controller status writes remain
separate from the domain condition.

#### ExternalAuthUserFacingDegradedAggregator

Runtime name: `ExternalAuthUserFacingConditionsDegradedAggregator`.

**File:** [externalauth_userfacing_conditions_degraded_aggregator.go](../../backend/pkg/controllers/externalauth/status/externalauth_userfacing_conditions_degraded_aggregator.go)
**Trigger:** ExternalAuth / ServiceProviderExternalAuth informer, 1-minute resync
**Gate (SyncOnce preconditions):**

- `ExternalAuth` exists and is not deleting
- `ServiceProviderExternalAuth` exists
- Aggregated Degraded condition differs from `ExternalAuth.Status.UserFacingConditions`

|           | Object                             | Fields |
| --------- | ---------------------------------- | ------ |
| Read      | `HCPOpenShiftClusterExternalAuth`  | <ul><li>`Status.UserFacingConditions` (compared to skip no-op writes)</li></ul> |
| Read      | `ServiceProviderExternalAuth`      | <ul><li>`Status.Conditions` (only allowlisted condition types contribute; currently `OIDCClientsDegraded` and `OIDCIssuerCACertificateInvalid`)</li></ul> |
| **Write** | **`HCPOpenShiftClusterExternalAuth`** | <ul><li>**`Status.UserFacingConditions[Degraded]`** — True/ExternalAuthDegraded when any allowlisted condition is True; Unknown/ExternalAuthDegradedStateUnknown when non-False conditions exist but none is True; False/AsExpected only when both allowlisted conditions are present and False. Non-False messages are sorted and prefixed by condition type.</li></ul> |

Before [aggregation](../../backend/pkg/utils/statusutils/aggregate_externalauth_userfacing_degraded.go),
the controller synthesizes an Unknown/EvaluationIncomplete input for **each**
missing allowlisted type, with a waiting-for-evaluation message. These synthetic
inputs are not persisted to the provider. Partial observations cannot report
healthy: one False plus one missing contributor, or both missing, yields the
user-facing Unknown/ExternalAuthDegradedStateUnknown condition. A present True
still takes precedence over a missing contributor.




#### BackupScheduleSyncer

**File:** [schedule_controller.go](../../backend/pkg/controllers/cluster/backups/schedule_controller.go)
**Trigger:** Cluster, ServiceProviderCluster and cluster-scoped ApplyDesire/ReadDesire events through the shared cluster wrapper; 5-minute primary Cluster resync, zero resync on secondary inputs. No additional ApplyDesire subscription.
**Gate (needsWork on Cluster):**
- `Cluster.ServiceProviderProperties.DeletionTimestamp` == nil
- `Cluster.ServiceProviderProperties.BillingDocumentCosmosID` != ""

For normal schedule reconciliation, Cluster `ResourceID`, provider placement, and both hosted-cluster/control-plane namespaces must be populated. There is no ClusterServiceID or DNS-prefix gate. Deletion instead requires the cluster deletion timestamp and placement, bypassing the normal billing/namespace gates. Missing per-management-cluster kube-applier client defers work. Read desires are ensured before apply desires; stale schedules are switched to Delete and their desires retired only after `SuccessfullyDeleted=True`. Read desires are removed once their paired apply desire is absent. Deletion handles one tagged desire per pass, schedules before reads.

| | Object | Fields |
|---|--------|--------|
| Read | `HCPOpenShiftCluster` | <ul><li>`ServiceProviderProperties.DeletionTimestamp` (normal reconciliation: must be nil)</li><li>`ServiceProviderProperties.BillingDocumentCosmosID` (normal reconciliation: must be non-empty)</li><li>`ServiceProviderProperties.ExperimentalFeatures.BackupScheduleOverride` (lifts only the deployment-wide pause when `Enabled`)</li><li>`ResourceID` (required; backup annotation)</li><li>`CustomerProperties.Etcd.DataEncryption.CustomerManaged.Kms.ActiveKey.Version` (enables observing the HostedCluster key fingerprint)</li></ul> |
| Read | `ServiceProviderCluster` | <ul><li>`Spec.BackupScheduleState` (determines whether per-cluster schedules are paused)</li><li>`Status.ManagementClusterResourceID` (SyncOnce: must not be nil)</li></ul> |
| **Write** | `ApplyDesire` (kube-applier DB) | <ul><li>Creates/replaces one Velero `Schedule` ApplyDesire per configured backup schedule; sets `Spec.Paused` when cluster backup is disabled, or when backup is globally disabled and the override is not enabled</li></ul> |
| **Write** | `ReadDesire` (kube-applier DB) | <ul><li>Creates/replaces one ReadDesire per schedule to observe `Schedule` status on the management cluster</li></ul> |

No domain-object writes to the Cosmos Resources container; the inherited cluster wrapper still writes its `Controller` reconcile status there.

#### KeyRotationBackupSyncer

**File:** [key_rotation_controller.go](../../backend/pkg/controllers/cluster/backups/key_rotation_controller.go)
**Trigger:** Cluster, ServiceProviderCluster and cluster-scoped ApplyDesire/ReadDesire events through the shared cluster wrapper; 5-minute primary Cluster resync, zero resync on secondary inputs. No additional ApplyDesire subscription.
**Gate (needsWork on Cluster, plus KMS + rotation checks):**
- `Cluster.ServiceProviderProperties.DeletionTimestamp` == nil
- `Cluster.ServiceProviderProperties.BillingDocumentCosmosID` != ""
- `ServiceProviderCluster.Status.ManagementClusterResourceID` != nil
- customer-managed KMS configured with a non-empty active key version; Cluster ResourceID and both provider namespace fields must be populated
- observed HostedCluster has nonempty `Status.SecretEncryption.History`, newest entry `Completed`, and empty target Azure key version

The fingerprint hashes the observed active key's vault/name/version, not the requested customer key. New backups reuse the first configured schedule's TTL. A paused rotation without an existing ApplyDesire records the same fingerprint as skipped; an in-flight desire continues. Completion records the fingerprint with a cached-ETag provider Replace and defers purge until the informer sees that record; conflicts do not persist it. Superseded apply desires are retired without waiting for completion. Read cleanup requires nil observed content plus `Successful=True`, and for the current rotation also the recorded fingerprint. Cluster deletion bypasses rotation/normal gates and retires all tagged desires without requesting deletion of Backup CRs.

Both backup controllers consume retained HostedCluster content from [the cached read helper](../../backend/pkg/kubeapplierhelpers/clusters.go) without requiring its `Successful` result. KeyRotationBackup also reads the Backup phase from retained `KubeContent` without a read-success/generation check: `Completed` records the outcome, whereas `Successful=True` is specifically required for the later nil-content garbage-collection check. Neither path proves observation freshness. A paused, not-yet-started rotation uses a live ApplyDesire GET before recording a skip; it does not rely on informer absence for that decision.

| | Object | Fields |
|---|--------|--------|
| Read | `HCPOpenShiftCluster` | <ul><li>`ServiceProviderProperties.DeletionTimestamp` (needsWork: must be nil)</li><li>`ServiceProviderProperties.BillingDocumentCosmosID` (needsWork: must be non-empty)</li><li>`CustomerProperties.Etcd.DataEncryption.CustomerManaged.Kms.ActiveKey` (KMS configuration gate; fingerprint instead comes from the observed HostedCluster active Azure key)</li><li>`ResourceID` (annotated onto the Velero `Backup`)</li></ul> |
| Read | `ServiceProviderCluster` | <ul><li>`Status.ManagementClusterResourceID` (SyncOnce: must not be nil)</li><li>`Status.HostedClusterNamespace`, `Status.ControlPlaneNamespace` (backup target namespaces)</li><li>`Status.KeyRotationBackupFingerprint` (skip re-creating the on-demand backup once it already matches the active key's fingerprint)</li></ul> |
| Read | `ReadDesire` (kube-applier DB) | <ul><li>`Status.KubeContent` of the HostedCluster ReadDesire (`Status.SecretEncryption`: `History`, `ActiveKey`, `TargetKey` — determines rotation completion and the active-key fingerprint)</li></ul> |
| **Write** | `ServiceProviderCluster` | <ul><li>**`Status.KeyRotationBackupFingerprint`** = the observed active key's fingerprint, recorded when the companion ReadDesire reports Velero Backup phase `Completed` (not merely ApplyDesire success), or as skipped when backups are paused and a live GET finds no current ApplyDesire. The outcome is persisted before later cleanup and prevents this rotation from being retried, including after resume; it is not always proof that a backup completed.</li></ul> |
| **Write** | `ApplyDesire` (kube-applier DB) | <ul><li>Creates the on-demand Velero `Backup` ApplyDesire for the post-rotation key fingerprint; once the observed Backup phase is `Completed` and the fingerprint has been persisted, the ApplyDesire document is **purged** (soft-deleted through the generic Cosmos CRUD, tolerating NotFound). ApplyDesire success alone does not satisfy this gate. Deleting the desire document stops kube-applier reconciliation **without** deleting the Velero `Backup`, leaving retention to Velero. [BackupCleanup](#backupcleanup) can request deletion before TTL expiry. ApplyDesires from superseded rotations are purged without waiting for completion.</li></ul> |
| **Write** | `ReadDesire` (kube-applier DB) | <ul><li>Creates the companion ReadDesire to observe the Backup status. The ReadDesire is **retained** after the ApplyDesire is purged so the admin API can keep listing the backup, and [normal cleanup](../../backend/pkg/controllers/cluster/backups/key_rotation_controller.go#L466-L509) removes it after kube-applier reports `Status.KubeContent` nil and `Successful=True`. The current rotation also needs its recorded fingerprint. This observation records absence without identifying its cause. Cluster deletion purges tagged desires separately.</li></ul> |

#### CreateClusterScopedReadDesires / CreateNodePoolScopedReadDesires

**File:** [create_cluster_scoped_read_desires_controller.go](../../backend/pkg/controllers/cluster/readdesires/create_cluster_scoped_read_desires_controller.go), [create_nodepool_scoped_read_desires_controller.go](../../backend/pkg/controllers/nodepool/readdesires/create_nodepool_scoped_read_desires_controller.go)
**Trigger:** The primary Cluster or NodePool informer resyncs every minute. The [cluster controller](#createclusterscopedreaddesires) also watches the default ServiceProviderCluster and named ReadDesires. The [node-pool controller](#createnodepoolscopedreaddesires) also watches its named NodePool ReadDesire.
**Gate (cluster-scoped SyncOnce preconditions + ReadDesire drift):**
- `Cluster.ServiceProviderProperties.DeletionTimestamp` == nil
- `Cluster.ServiceProviderProperties.ClusterServiceID` != nil
- `ServiceProviderCluster.Status.ManagementClusterResourceID` != nil
- `len(Cluster.CustomerProperties.DNS.BaseDomainPrefix)` > 0
- Existing `ReadDesire` == nil, or `ReadDesire.Spec.ManagementCluster`, `ReadDesire.Spec.TargetItem` or ownership tags differ (both controllers reconcile via the shared `kubeapplierhelpers.EnsureReadDesire` helper, consulting the ReadDesire informer lister)

Both syncers use informer listers for the ARM resource inputs. The table below describes the cluster-scoped path. The [node-pool-scoped path](#createnodepoolscopedreaddesires) instead checks the NodePool's deletion timestamp and nonempty Cluster Service ID, derives the CS cluster ID from that node-pool ID, and reads the parent Cluster only for its base-domain prefix; it does not require a nondeleting parent or inspect the parent's Cluster Service ID. Both paths create observation intent, not Kubernetes objects. Replacing a changed ReadDesire clears its entire prior status, including when only ownership tags differ.

| | Object | Fields |
|---|--------|--------|
| Read | `HCPOpenShiftCluster` | <ul><li>`ServiceProviderProperties.DeletionTimestamp` (SyncOnce: must be nil)</li><li>`ServiceProviderProperties.ClusterServiceID` (SyncOnce: must not be nil)</li><li>`CustomerProperties.DNS.BaseDomainPrefix` (SyncOnce: must be non-empty)</li></ul> |
| Read | `ServiceProviderCluster` | <ul><li>`Status.ManagementClusterResourceID` (SyncOnce: must not be nil)</li></ul> |
| Read | Existing `ReadDesire` | <ul><li>`Spec.ManagementCluster` (spec drift: compared to desired)</li><li>`Spec.TargetItem` (spec drift: compared to desired)</li></ul> |
| **Write** | `ReadDesire` (kube-applier DB) | <ul><li>Creates or replaces `ReadDesire` documents (not Resources container)</li></ul> |

#### FetchDataPlaneOperatorsManagedIdentitiesInfo

[Source](../../backend/pkg/controllers/cluster/identity/fetch_data_plane_operators_managed_identities_info.go) · **Trigger:** Cluster and ServiceProviderCluster interests; 1m resync, jittered 12h recheck.

Skips deleting clusters and missing provider documents. Deduplicates desired data-plane operator ResourceIDs case-insensitively; nil IDs fail before writing. The desired ID set, not resolved client/principal values, determines whether a future recheck is honored. Requires an SMI and builds an SMI-authenticated ARM client even for an empty desired set. Rebuilds `Status.DataPlaneOperatorsManagedIdentities.Identities`, pruning obsolete entries; each ARM GET records returned IDs (including nil/empty values). `ResourceNotFound` clears IDs and records `RetrievalError` without failing the sync; that error is logged unaltered locally and normalized before truncation/persistence. Other GET failures clear IDs, persist errors normalized by `RedactDynamicSyncErrorMessageFields` then truncated to 1024 runes, clear the recheck, and return joined errors after the partial update. Malformed IDs or nil response properties abort without writing. Only a pass without accumulated errors sets the jittered 12h recheck. Cached-ETag conflicts do not persist the replacement; accumulated source errors are still returned. No Azure mutation.

#### FetchManagedIdentitiesInfo

[Source](../../backend/pkg/controllers/cluster/identity/fetch_managed_identities_info.go#L180) · [Registration](../../backend/pkg/controllers/cluster/registration.go#L1093)

The wrapper attaches three informers. The interest filter admits Cluster and the default ServiceProviderCluster and skips ManagementClusterContent events. The controller runs a one-minute resync with 20 workers and uses no kube-applier union informer. It skips missing objects and deleting clusters. It collects the configured service, control-plane operator and data-plane operator identities by lowercased resource ID. A nil ID or empty operator name makes the pass return its collection errors before any write. On reconciliation, a change in the set of IDs bypasses the stored recheck time. If the keys match the stored `Status.ManagedIdentityDetails` keys, the controller waits until its `Spec.EarliestRecheckTimesByController` entry is due. Moving an ID between roles can therefore defer a newly applicable read. [Reconcile and collection](../../backend/pkg/controllers/cluster/identity/fetch_managed_identities_info.go#L259-L499)

Each pass rebuilds the provider map from the desired IDs, removing obsolete entries. For control-plane operators and the service managed identity, it obtains identity metadata from the Managed Identities Data Plane or the configured hardcoded identity. For control-plane and data-plane operators, it also resolves ARM metadata. With at least one operator ID, the resolver requires the service managed identity and builds its ARM User Assigned Identities client before consulting the cache. An ID used only as the service managed identity skips ARM. [Source selection](../../backend/pkg/controllers/cluster/identity/fetch_managed_identities_info.go#L500-L678)

The syncer keeps a process-local cache keyed by the full cluster and identity ARM resource IDs, both lowercased. On a miss it issues a GET using the operator identity’s resource group and name on the [client scoped to the cluster subscription](../../backend/pkg/azure/client/smi_client_builder.go#L131-L137). A nonnil result with no call error and no `RetrievalError` is reusable for one minute from insertion, even when an individual ID field is missing. The cache copies metadata on insertion and on hits. Hits do not extend expiry. A peer identity failure or a failed Cosmos replacement leaves a successful entry available to a retry. Restarting the process starts with an empty cache. This window applies only to the ARM GET. [Cache implementation](../../backend/pkg/controllers/cluster/identity/user_assigned_identity_cache.go#L88) · [Cluster and resource-group isolation](../../backend/pkg/controllers/cluster/identity/user_assigned_identity_cache_test.go#L198-L244) · [Fixed TTL test](../../backend/pkg/controllers/cluster/identity/user_assigned_identity_cache_test.go#L250-L291) · [Mixed-result retries](../../backend/pkg/controllers/cluster/identity/fetch_managed_identities_info_test.go#L1554)

An ARM response with [error code `ResourceNotFound`](../../backend/pkg/azure/client/errors.go#L34-L37) records `RetrievalError` without adding a sync error. Other GET failures and nil response properties record a retrieval error and contribute to the joined error. None of those observations is cached. The next eligible pass retries the failed GET. If `ResourceNotFound` is the only retrieval failure, the controller logs it and takes the normal jittered recheck. Expiry of a cache entry does not enqueue the cluster or change the persisted observation. Accumulated sync errors reach the wrapper’s error reporting. ARM errors are normalized before the 1,024-rune persistence limit. A source that returns no entry leaves an empty value in its applicable slot, even if a previous pass resolved that identity. [ARM result handling](../../backend/pkg/controllers/cluster/identity/fetch_managed_identities_info.go#L690-L759) · [Error normalization](../../backend/pkg/controllers/cluster/identity/fetch_data_plane_operators_managed_identities_info.go#L376)

The controller attempts to persist the rebuilt map, including partial results. A pass without accumulated errors sets the next source recheck to one hour plus up to 50% jitter. With accumulated source errors the replacement omits the recheck entry. The [wrapper](../../backend/pkg/utils/controllerutils/cluster_watching_controller.go#L141-L151) returns the joined errors to the [rate-limiting queue](../../internal/controllerutils/generic_watching_controller.go#L184-L194). The next eligible pass can retry a failed GET while reusing a peer’s unexpired success. An ETag conflict leaves the stored document intact and returns any accumulated source errors. Other replacement failures join those errors. [Provider replacement](../../backend/pkg/controllers/cluster/identity/fetch_managed_identities_info.go#L357-L392)

#### ActualHostedCluster

**File:** [actual_hosted_cluster_controller.go](../../backend/pkg/controllers/cluster/hostedcluster/actual_hosted_cluster_controller.go)
**Trigger:** Cluster, ServiceProviderCluster and the named HostedCluster ReadDesire;
5-minute resync. The shared wrapper also attaches ManagementClusterContent and
ApplyDesire handlers, but this controller's original-resource interest filter
rejects those event types before owner-key mapping.

Mirrors the observed HostedCluster's image content sources and control-plane version history so API handlers have management-cluster
state it is allowed to read (see [Why management-cluster state is mirrored onto
ServiceProviderCluster](#why-management-cluster-state-is-mirrored-onto-serviceprovidercluster)).
Copies `spec.imageContentSources` verbatim into `Status.ImageContentSources`,
a pointer to a slice. A nil pointer means unavailable observed state; a non-nil pointer,
including an empty list, means the HostedCluster was observed. Empty lists are stored as
non-nil slices so JSON serialization preserves the observation signal. Admission uses
only this field, with no fallback. A missing ServiceProviderCluster or nil pointer
fails closed as unavailable; an observed list without the v5 source fails the upgrade
gate as missing the required mirror. The full HostedCluster is not stored on the
ServiceProviderCluster.

Also copies `status.controlPlaneVersion.history` verbatim, newest first, into
`Status.ControlPlaneVersionHistory` using the same pointer-to-slice observation semantics.
This is not guest `status.version.history`. The single-cluster and regional fleet
admin version pin endpoints use it to validate rollback targets. As before, missing
or empty history permits a pin because no observed version can classify a rollback.

Leaves both fields `nil` until the HostedCluster is observed, and only writes when the
image content sources or control-plane version history change. Changes to unrelated HostedCluster spec, status or metadata
do not cause writes. A missing or unsuccessful ReadDesire observation leaves the published
mirror in place — those states also cover a cold union informer, so clearing on them would wipe
and rewrite every mirror on each backend restart. A successful empty observation clears the
mirror because it proves the HostedCluster is absent. Deletion does not gate mirroring:
successful observations continue updating both fields while the cluster is deleting, and a
successful empty observation retracts both to `nil` for active and deleting clusters.

| | Object | Fields |
|---|--------|--------|
| Read | `HCPOpenShiftCluster` | Existence only; no deletion gate |
| Read | ReadDesire (HostedCluster) | <ul><li>`Status.Conditions[Successful]` — gates all mirror updates, including clearing empty content</li><li>`Status.KubeContent` — the observed HostedCluster, whole object (`Spec` + `Status`)</li></ul> |
| **Write** | **`ServiceProviderCluster`** | **`Status.ImageContentSources`** = a pointer to the observed `Spec.ImageContentSources`, preserving source and mirror entries; **`Status.ControlPlaneVersionHistory`** = a pointer to `Status.ControlPlaneVersion.History`; both nil when retracted |

#### MockFPARoleAssignmentsIntent

[Implementation](../../backend/pkg/controllers/cluster/mockfparoleassignments/mock_fpa_role_assignments_intent_controller.go) · [Registration](../../backend/pkg/controllers/cluster/registration.go) · [Run dispatch](../../backend/pkg/app/controller_registry.go).

**Trigger:** Cluster/default ServiceProviderCluster events, 5m primary Cluster resync,
and explicitly attached events from the named mock-FPA DeploymentStackDesire with
zero secondary resync. Twenty workers; only instantiated without real FPA.
**Gate/inputs:** Cached Cluster and provider must exist. A deleting cluster remains
eligible while `Status.AzureResources.ManagedResourceGroup.AzureResource` is nonnil;
a pending-only reference is insufficient. Reads cached stack observations and the
configured mock principal/Owner role. Missing cluster/provider defers; other read
errors retry. Required configuration is checked at startup.

**Effects:** Reconciles `Status.MockFirstPartyApplicationRoleAssignmentsOverManagedResourceGroup`
on the Resources provider document, keyed by lowercased principal/role, preserving
the configured casing for Azure name reservation. The desired key is added or
retained with `DeconfigureTimestamp` cleared. An obsolete key stays active until
the replacement has a reserved ID reported as `managed` by a successful Apply
whose observed hash matches the current published stack spec. Only then is the
obsolete key stamped and excluded by the publisher. No Azure call occurs here.

**Completion:** A stamped key is removed after current successful stack
reconciliation no longer lists its reserved ID in **any** resource state; a
current successfully deleted stack also proves removal. An unreserved key needs
no external removal. Missing/stale/failed observations retain reserved keys; no
24-hour grace is used. Keeps the desired Owner grant during teardown until the
confirmed MRG reference disappears. Unchanged state skips Replace and an ETag
conflict defers. The generic cluster wrapper separately writes Controller status.

#### MockFPARoleAssignments

[Implementation](../../backend/pkg/controllers/cluster/mockfparoleassignments/mock_fpa_role_assignments_controller.go) · [Registration](../../backend/pkg/controllers/cluster/registration.go) · [Run dispatch](../../backend/pkg/app/controller_registry.go).

**Trigger:** Cluster/provider/subscription interests, 5m Cluster resync and explicit
named stack-desire child events; twenty workers, only without real FPA. Registration
also waits for the union kube-applier cache, although this syncer does not use a
kube-applier client. **Gate/inputs:** Cached Cluster/provider and the confirmed MRG
`AzureResource` pointer are required to publish; pending-only ownership never
permits an Owner grant. Deletion does not stop publication while confirmed MRG
ownership remains.

**Effects:** First reserves deterministic `ReservedAzureResourceID` values on the
provider using original principal/role casing and persists them before publishing.
An ETag conflict returns before publication; existing reservations are not
recomputed. It builds a stable sorted role-assignment template from non-draining
entries, lowercasing principal/role properties, then creates or replaces the
`mock-fpa-role-assignments-over-mrg` DeploymentStackDesire in **AzureResources**.
The publisher targets the confirmed managed resource group using the configured mock-mode identity. Its Apply action deletes unmanaged resources and detaches unmanaged groups.
An empty desired set publishes an empty Apply template, not a Delete action.
Spec-hash equality avoids writes; create conflicts and replace preconditions defer.
There is no cross-container transaction and no direct Azure mutation.

**Completion:** Publishing intent is not Azure success; the stack executor reports
the result, which feeds intent retirement and Cluster Service creation. During
cluster deletion, the publisher retires its Cosmos desire whenever the cached
provider lacks a confirmed MRG reference, including when only a pending reference
exists. Child cleanup independently retains this record while either reference
exists. Azure group deletion is expected to remove the stack and grants. Provider-map and wrapper Controller
status writes remain distinct from the desire's observed status.

#### AzureDeploymentStackDesires

[Implementation and Run](../../backend/pkg/controllers/azuredeploymentstackdesires/controller.go) · [Key routing](../../backend/pkg/controllers/azuredeploymentstackdesires/controller_key.go) · [Registration](../../backend/pkg/controllers/azuredeploymentstackdesires/registration.go) · [Run dispatch](../../backend/pkg/app/controller_registry.go).

**Trigger:** DeploymentStackDesire add/update and 1m handler resync, keyed by parent
resource ID plus desire name; no delete handler. Twenty workers wait for informer
and handler cache sync. Errors use the rate-limited queue; an unchanged in-flight
operation explicitly requeues after 30s. **Inputs/gates:** Reads cached desired
spec and prior observation from AzureResources, then lazily GETs Azure at most once
per decision. A missing document is a no-op, not a request to delete its Azure
stack. The current storage scope accepts Cluster parents only; Azure targets may
be resource-group, subscription or management-group deployment stacks.

The desire selects the [FPA builder](../../backend/pkg/azure/client/fpa_client_builder.go#L165)
by tenant, the [SMI builder](../../backend/pkg/azure/client/smi_client_builder.go#L182)
by identity and cluster identity URL, or the [ARM permissions manager builder](../../backend/pkg/azure/client/insecure_arm_permissions_manager_client_builder.go#L74)
by target subscription. All three construct the Azure SDK client for the target
subscription and return the backend-owned [DeploymentStacksClient interface](../../backend/pkg/azure/client/deployment_stacks_client.go).
Its nine methods cover GET, BeginCreateOrUpdate and BeginDelete at each of the
three scopes. The target's parent resource type selects the method. The SMI
getter reuses a successful client for observation and submission within one
reconcile. The FPA and ARM permissions manager getters call their builders on
each use. [Routing and transport tests](../../backend/pkg/controllers/azuredeploymentstackdesires/controller_test.go#L1545)
exercise client selection and request behavior. Unsupported authentication returns an
error before the decision; malformed FPA routing can fail before the local
precheck, so local validation is not a universal safety barrier for corrupt
stored specs. The decision checks target type/scope, action and authentication
fields and hashes canonical JSON for the **whole spec**, preserving array order
and numeric representations. Local precheck failure records non-success with
`Degraded=False/PreCheckFailed` when reached; it makes no Azure request.

**External effects:** `Apply` uses `BeginCreateOrUpdate` and captures the initial
response's stack/correlation ID. `Delete` uses `BeginDelete`, passing the producer's
unmanage actions and bypass option. SDK pollers are not polled or persisted;
subsequent reconciliations GET the stack. An accepted delete records
[`SuccessfullyDeleted=False/WaitingForDeletion`](../../backend/pkg/controllers/azuredeploymentstackdesires/controller.go#L806-L814).
A GET returning 404 confirms [`SuccessfullyDeleted=True/StackAbsent`](../../backend/pkg/controllers/azuredeploymentstackdesires/controller.go#L508-L518),
including when the first GET already finds the stack absent. A terminal unassociated stack causes a fresh desired submission;
a busy stack is observed before replacing it. Only a nonempty matching correlation
ID and a recorded nonempty observed hash associate a GET with a prior Apply.

**Observation/completion:** Writes only the desire's `Status` (hash, observation
time, typed stack/error and SuccessfullyApplied/SuccessfullyDeleted/Degraded
conditions), using the original cached document ETag. It never merges an old
observation into a newer producer spec after a conflict. This standalone controller
writes no generic Controller status record. Successful associated Apply and
confirmed Delete absence describe the recorded spec, not every future intent.
Consumers must compare `ObservedSpecHash` with the current hash.

Successful/`InvalidIntent` outcomes for an unchanged hash cool down for
`Spec.ReconcileInterval`, default 6h; changed intent and retryable failures bypass
that gate. InvalidTemplate/InvalidRequestContent, or one specifically supported
wrapper containing only such leaf errors, are invalid intent (`Degraded=False`).
Other execution failures/cancellation and Azure observation failures report
retryable degradation. Observation failure preserves the prior hash/stack; a
consumer rejects it if stale. Rejected submissions retain typed error detail;
non-response errors leave the submission outcome unknown and retry. Metadata-only
updates do not renew a settled attempt's cooldown; unchanged observations skip
writes. A ClusterDegradedAggregator consumes current degraded observations.

#### EnsureManagedResourceGroup

[Source](../../backend/pkg/controllers/cluster/azureresources/managed_resource_group_controller.go) · **Trigger:** Cluster and default ServiceProviderCluster events, a one-minute Cluster resync, and delayed polls. The controller reads the cached subscription for its tenant ID. Subscription updates alone do not enqueue a cluster.

During creation the controller records a pending reference before the Azure GET. An ETag conflict on that write returns the cached provider and can still allow the GET or create to proceed. An Azure `ResourceGroupNotFound` response leads to creation with the cluster location and `ManagedBy`, without tags. Adoption checks a nonempty, parseable owner ID against the cluster ID case-insensitively. It does not independently compare location. Only an owned group in `Succeeded` confirms the reference. Accepted, Creating, Updating and Deleting schedule another poll. Missing state, other states and ownership mismatches return errors and leave the pending intent in place. A confirmed reference ends provisioning checks. [Reconcile](../../backend/pkg/controllers/cluster/azureresources/managed_resource_group_controller.go#L218-L279) · [Ownership](../../backend/pkg/controllers/cluster/azureresources/managed_resource_group_controller.go#L544-L554) · [ID comparison](../../internal/controllerutils/needs_update.go#L126)

During deletion the controller prefers the confirmed reference and skips Azure when neither reference exists. A pending-only reference is checked immediately, even if a provisioning deadline is still in the future. For an owned group the controller promotes that reference, clears the deadline and returns. A later provider event can then drive deletion with the confirmed reference, which also lets the mock-FPA controllers retain the grant. For a confirmed, owned group the controller requires a reported provisioning state. It calls `BeginDelete` only when both deletion timestamps are set, the Cluster Service ID is nil or empty, and the group is outside the Deleting state. While waiting for Cluster Service or Azure it keeps the confirmed reference and schedules another GET. A `ResourceGroupNotFound` response from GET or BeginDelete clears both references and the deadline. A GET showing foreign, empty or unparseable ownership also clears tracking and leaves that group alone. Other Azure errors retry. The deletion decision uses cached cluster and provider state. [Deletion](../../backend/pkg/controllers/cluster/azureresources/managed_resource_group_controller.go#L383-L465) · [Error classifier](../../backend/pkg/azure/client/errors.go)

The [poll scheduler](../../backend/pkg/controllers/cluster/azureresources/managed_resource_group_controller.go#L484-L507) persists `Spec.EarliestRecheckTimesByController["EnsureManagedResourceGroup"]` on the provider. The base interval is 10 seconds during provisioning and 30 seconds during deletion. It adds up to 50% jitter and advances the deadline to the next whole second. Early events and resyncs return before an Azure GET while the deadline applies. A successful deadline write queues the key for the remaining delay. A conflicted write queues no timer and leaves the newer provider event to drive reconciliation. Confirming or clearing the reference removes only this controller’s deadline. [Gate](../../backend/pkg/controllers/cluster/azureresources/managed_resource_group_controller.go#L146-L161) · [Deadline and conflict tests](../../backend/pkg/controllers/cluster/azureresources/managed_resource_group_controller_test.go#L1056-L1143)

#### ClusterDenyAssignment

[Source](../../backend/pkg/controllers/cluster/denyassignments/deny_assignment_controller.go) · **Trigger:** Cluster and default ServiceProviderCluster; 1m resync, randomized 6–18h recheck. Subscription interest adds no event handler; its lister adds a cache barrier. Twenty workers, no union informer dependency; registration requires `HasRealFPA`.

Requires a pending/confirmed Cluster Service ID, confirmed managed resource group and resolved identities. Gets, creates/updates and removes stale Azure deny assignments; tracks pending/confirmed IDs and recheck time in the service-provider cluster. Enabled with the real FPA client; skips deleting clusters.

The controller live-reads or creates the provider document. Both the requested and observed control-plane and data-plane operator maps must be nonempty. Each observed entry needs a principal ID, each data-plane entry must be free of retrieval errors, and the service-managed identity needs its own principal ID. Every configured identity must resolve before the controller considers pending work or the recheck time. [Identity and recheck gates](../../backend/pkg/controllers/cluster/denyassignments/deny_assignment_controller.go#L111-L195)

Service definitions determine the required assignments and operator exclusions for the managed group. Customer-managed KMS contributes its operator when configured. The controller removes stale assignment types, persists pending references, then reads or submits the assignments in Azure. A GET with error code `DenyAssignmentNotFound` permits creation. A successful polled PUT can confirm an assignment in the same pass. Once pending work drains, the controller records a future recheck. ETag conflicts defer reconciliation. [Definitions](../../backend/pkg/controllers/cluster/denyassignments/deny_assignment_definitions.go) · [Read and submission](../../backend/pkg/controllers/cluster/denyassignments/deny_assignment_controller.go#L403-L483)

#### DataPlaneWorkloadIdentityOIDCFederationIntentController

[Source and constructor](../../backend/pkg/controllers/cluster/dataplaneworkloads/identity_oidc_federation_intent_controller.go) · [Registration](../../backend/pkg/controllers/cluster/registration.go#L1119) · [Run dispatcher](../../backend/pkg/app/controller_registry.go#L102).

- **Trigger:** Cluster events and 1m Cluster resync, plus ServiceProviderCluster and directly cluster-scoped ManagementClusterContent events. The [wrapper](../../backend/pkg/utils/controllerutils/cluster_watching_controller.go#L80-L119) maps each to a cluster key. This constructor leaves the interest filter empty. Its registration waits for union cache sync before starting 20 workers. Errors use the wrapper retry/status path, not a dedicated federation delay queue.
- **Gate and inputs:** reads cached Cluster and ServiceProviderCluster; missing either is a no-op. Desired assignments come from `CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.DataPlaneOperators`, joined to `Status.ManagedIdentityDetails` using lowercase identity resource IDs. Only resolved `MetadataFromARMUserAssignedIdentitiesAPI` ClientID/PrincipalID/TenantID supplies target identity; hardcoded metadata alone does not. New assignments with unresolved metadata wait; still-desired existing assignments remain and have their deconfigure stamp cleared.
- **Effects:** replaces `Status.ManagedIdentitiesWithDataPlaneWorkloadsOIDCFederation`, keyed by lowercase identity ARM ID plus operator name. Writes `TargetIdentity` and `DeconfigureTimestamp`; an identity-instance change clears `EnsuredIdentity`, confirmed/pending credential lists and the old stamp together. For a removed or repointed operator, intent first compares any resolved ARM tuple still present for the old identity. A changed tuple clears tracking and drops that assignment. Otherwise, tracked credentials remain for retirement. A removed assignment with neither a stamp nor tracked IDs is dropped; already-draining assignments retain their stamp even if their lists are empty. No Azure mutation occurs here, and intent does not require a CS ID. Desired-again assignments cancel deconfiguration without discarding still-valid tracking.
- **Deletion and completion:** desired operators become empty only when **all three** hold: cluster `DeletionTimestamp` set, `ClusterServiceDeletionTimestamp` set, and `ClusterServiceID == nil`. Mere delete intent does not initiate new teardown assignments. Unchanged state is not replaced; ETag conflicts end this pass for informer/resync retry. The executor reacts to the persisted map. Common Controller status writes are separate from these domain writes.

#### DataPlaneWorkloadIdentityOIDCFederationController

[Source and constructor](../../backend/pkg/controllers/cluster/dataplaneworkloads/identity_oidc_federation_controller.go) · [Registration](../../backend/pkg/controllers/cluster/registration.go#L1134) · [Run dispatcher](../../backend/pkg/app/controller_registry.go#L102).

- **Trigger:** Same unfiltered Cluster, ServiceProviderCluster and cluster-scoped ManagementClusterContent watches as federation intent. Only Cluster requests a 1m resync. Registration waits for union cache sync before starting 20 workers. Cached Subscription supplies the cluster tenant; live Azure clients use the cluster's service-managed identity. The shared wrapper can record reconcile status even when no domain work remains.
- **Gate:** missing Cluster/SPC is a no-op. `needsWork` permits ready deconfiguration, an unensured desired identity, a changed desired credential set or obsolete pending IDs, or elapsed `Spec.EarliestRecheckTimesByController[DataPlaneWorkloadIdentityOIDCFederationController]`. Ensure requires a nondeleting cluster, still-current operator/identity assignment and pending-or-confirmed CS ID. Cluster deletion suppresses ensure. Execution requires a configured service-managed identity resource ID and a nonempty subscription tenant ID.
- **Effects:** computes credential IDs/subjects from configured operator service accounts, combines the desired and previously pending IDs, then removes confirmed IDs. Any remaining pending ID clears the ensured stamp, including an obsolete ID awaiting deletion. Changed state is persisted in an ETag-protected SPC Replace **before** Azure writes. Live GET compares issuer, subject and audience; missing/different credentials get CreateOrUpdate. Successful calls record confirmed IDs; stale tracked IDs are deleted. Progress and failures are retained per assignment. Unexpected errors return through normal retry; no live-health conclusion is inferred from a cached stamp.
- **Ensure completion:** `EnsuredIdentity` becomes `TargetIdentity` once all desired credentials have been ensured; the gate helper requires a nonnil matching stamp and nil `DeconfigureTimestamp`. A failed delete of an obsolete credential can leave that ID tracked alongside a matching stamp. The executor persists progress and returns the cleanup error for retry. The gate helper reads neither credential list. Failed rechecks of already-confirmed credentials can retain the stamp; a missing operator in the service-account configuration yields an empty desired set rather than an error. Neither behavior proves current external health. After an error-free Azure-idle pass, the controller stores a 1h recheck with 0.5 jitter (approximately 1–1.5h); 1m resync still evaluates work, and changed/unensured work bypasses this cooldown.
- **Deconfigure:** After the retirement grace on a live cluster, or during cluster deletion, the [executor](../../backend/pkg/controllers/cluster/dataplaneworkloads/identity_oidc_federation_controller.go#L684-L745) checks the configured service-managed identity through the [Managed Identities data plane](../../backend/pkg/controllers/cluster/dataplaneworkloads/identity_oidc_federation_controller.go#L870-L944) on the first eligible assignment and reuses that result for the rest of the reconcile. A lookup error, unexpected identity count or mismatched SMI resource ID leaves the assignment and both credential ID lists in place. After a successful lookup, the executor parses the assignment’s operator identity ARM ID. A parse error also preserves both lists. If the ID parses and the one matching SMI lacks a required credential field, the executor retires the assignment locally without issuing credential DELETEs. With a usable SMI, failure to obtain the credential client preserves the assignment and both lists. Once it has the client, the executor attempts DELETE for each distinct confirmed or pending credential ID. A deconfigure DELETE that returns SDK code `NotFound`, `ParentResourceNotFound` or [`AuthorizationFailed`](../../internal/azure/errors.go#L25-L28) retires tracking for that ID. Other per-ID DELETE errors leave only the unsuccessful IDs in `AzureResources`, clear `PendingAzureResources` and return a joined error. The [caller](../../backend/pkg/controllers/cluster/dataplaneworkloads/identity_oidc_federation_controller.go#L381-L399) removes a completed assignment and preserves outstanding work for retry. Local tracking completion alone does not confirm deletion. Confirm removal independently in Azure.

The [API fields](../../arohcp-cosmos-client/api/coreapi/types_serviceprovider_cluster.go#L416), [gate helper](../../arohcp-cosmos-client/apihelpers/coreapihelpers/dataplane_oidc_federation.go), [intent tests](../../backend/pkg/controllers/cluster/dataplaneworkloads/identity_oidc_federation_intent_controller_test.go) and [executor tests](../../backend/pkg/controllers/cluster/dataplaneworkloads/identity_oidc_federation_controller_test.go) cover assignment identity, unresolved metadata, replacement, desired-again cancellation, pending-first crash recovery and cleanup tolerances. See the [focused lifecycle](#data-plane-oidc-federation) for cross-controller gates and issuer configuration.

#### IdentityRoleAssignments

[Source](../../backend/pkg/controllers/cluster/roleassignments/role_assignments_controller.go) · **Trigger:** Cluster and default ServiceProviderCluster; 5m resync, jittered 6–9h recheck. Twenty workers; Subscription is a lister/cache dependency, not an attached event handler. The union cache barrier and cluster-scoped ReadDesire/ApplyDesire handlers are attached, but those events and ManagementClusterContent events are filtered out. Unlike deny assignments, registration has no `HasRealFPA` predicate.

Requires the confirmed managed resource group and resolved principals. Gets expected Azure role assignments, persists pending/confirmed IDs, then creates missing assignments. A successful PUT stays pending until a later GET confirms it. Previously confirmed assignments no longer expected are retained; skips deletion and relies on resource-group cleanup.

Uses legacy MSI/data-plane identity status, not `ManagedIdentityDetails`, and requires configured roles for every operator and the SMI. Assignment UUIDs derive from managed-group scope, principal ID and role definition; duplicate IDs are removed and output sorted. Pending/missing expected references bypass cooldown. GET success confirms by ID without comparing returned properties; any unexpected GET error aborts before persistence or creation. Missing assignments are durably marked pending before creates, and a provider ETag conflict stops creation. Only an all-confirmed pass schedules the next recheck; creates collect errors without removing pending state. An empty expected set returns without clearing old tracking. No stale Azure role assignments are explicitly deleted.

The confirmed-MRG gate only requires a nonnil reference; assignment scope comes from the requested MRG name. SMI metadata must match the desired SMI ResourceID case-insensitively and every expected principal must be nonempty. Config errors are surfaced as work, while unresolved principals wait without writing partial expected state. Exact `RoleAssignmentNotFound` is the only GET error that schedules creation; other errors, including an unrecognized HTTP404, abort the entire classification before any write. A successful unchanged classification can reuse already-persisted pending intent without another Replace. Create uses `PrincipalType=ServicePrincipal`; every create error, including an equivalent assignment under another name, is returned rather than adopted. No controller-local Azure deadline or explicit success requeue is installed: pending confirmation relies on subsequent events/resyncs. Retained extra confirmed assignments do not defeat the recheck short-circuit.

#### ClusterClusterServiceCreate

[Source](../../backend/pkg/controllers/cluster/creation/cluster_cluster_service_create_controller.go) · **Trigger:** Cluster and default ServiceProviderCluster, plus the named stack desire in mock-FPA mode. The primary resync is 1m, with twenty workers and no union informer dependency.

Checks the cached cluster and repeats the gate on the live cluster. Both checks require a nondeleting cluster, a nonnil pending ID and a nil or empty confirmed ID. Requires desired version, selected management cluster, and the deny-assignment precondition with real FPA. Confirmed MRG ownership gates deny/grant production indirectly; this consumer does not independently check the confirmed MRG pointer. Without real FPA it requires a nonempty mock-FPA assignment map, every entry non-draining and managed, a successful stack Apply and an observed hash matching the current spec. Missing/stale desire observations wait; an explicit child watch retriggers this gate. These gates precede both adoption and new POST. For each entry in the Cluster’s `UserAssignedIdentities.DataPlaneOperators` map, the operator must have a nonnil provider assignment with nil deconfigure timestamp and an ensured identity equal to its target; iterating only existing assignments would miss unresolved operators. An empty customer map passes this check. Both CS creation and ARM create completion use the customer map as their operator inventory. [CS gate](../../backend/pkg/controllers/cluster/creation/cluster_cluster_service_create_controller.go#L477) · [ARM check](../../backend/pkg/controllers/cluster/operations/operation_cluster_create_checks.go#L511) Adopts by Azure identity metadata before checking DNS readiness. For a new POST, the [DNS check](../../backend/pkg/controllers/cluster/creation/cluster_cluster_service_create_controller.go#L278) reads the persisted prefix and base domain from Cluster. Both must be nonempty. The POST sends them as `domain_prefix` and `dns.base_domain`. Fleet claim ownership is checked by the allocator. After adoption or a successful POST, the controller stores the returned HREF in `ClusterServiceID` and clears `PendingClusterServiceID` in one Cluster replacement.

Both cached and live cluster checks consult cached provider placement; desired-version and deny gates then use another cached provider lookup. Deny readiness requires no pending entries, at least one observed assignment and a nonnil recheck time, not a fresh Azure validation. The cached subscription must have a nonnil tenant ID for the adoption lookup. Adoption searches and re-filters subscription/RG/resource name in lower case, with exact tenant/MRG casing; multiple matches or iterator errors fail. Adoption does not revalidate the matched cluster's shard or pending ID. Only the POST path resolves the selected cached MC's provision-shard ID and verifies the returned ID matches the pending UID. Final cluster replacement is separate from the CS effect; conflicts defer and a later pass can adopt the created cluster. Declared subscription/MC interests do not add watches, so changes to those cached inputs can wait for cluster/provider events or the primary resync.

One **shared 15s context** covers the [paged adoption lookup](../../internal/ocm/cluster_lookup.go#L25-L44) and optional [cluster POST](../../internal/ocm/client.go#L368-L382). Adoption uses the Azure metadata and HREF on the list item. POST returns the cluster from the response body. On the POST path, the [management-cluster cache lookup](../../backend/pkg/controllers/cluster/creation/cluster_cluster_service_create_controller.go#L432-L446) and any [channel rollout cache lookup](../../internal/cpoutofband/helpers/helpers.go#L41-L76) receive that same context. The live Resources cluster GET and the final Replace use the outer reconcile context. [Create dispatch and persistence](../../backend/pkg/controllers/cluster/creation/cluster_cluster_service_create_controller.go#L166-L267)

The mock-FPA grant check gates adoption and POST in mock mode. Separately, the [create operation calculators](../../backend/pkg/controllers/cluster/operations/operation_cluster_create_checks.go) check cluster validations and the provider’s ordinary role assignments (nonempty confirmed list and empty pending list) for ARM completion. For a new POST with an allowlisted desired version, the create controller resolves the [recognized substitute](#hostedclusterreleaseimagesmanagement) after the adoption lookup and shard resolution. A lookup error prevents the POST. The [CS builder](../../internal/ocm/convert.go#L485-L560) uses the substitute for that create, or the resolved provider desired version for an ordinary create, plus the customer's channel, initial network/identity/encryption/API/ingress settings, and the shared dispatch projection; the POST path pins the shard resolved from the **cached provider's** selected management-cluster ID via its parent stamp. This need not be the same provider snapshot that passed the earlier cached placement gate.

#### ClusterDNSAllocation

[Source](../../backend/pkg/controllers/cluster/dns/allocation_controller.go) · **Trigger:** Cluster/provider and claim-owner events; cluster key, 1m resync.

Uses the admission-assigned ARO ClusterUID and waits for the pending CS ID and selected management cluster. Checks the shared CS adoption lookup before generating names. Persists the five-character slug joined to the lowercased parent zone in `ServiceProviderCluster.Spec.DesiredDNSBaseDomain`, creates a Fleet claim owned by the ARO UID, then publishes the base domain on Cluster after observing ownership. Provider intent remains set. CREATE admission defaults omitted prefixes to `cluster`; allocation also covers previously accepted unallocated clusters when publishing the name. The [allocation helper](../../backend/pkg/controllers/cluster/dns/allocation.go#L29) makes at most one domain write per pass. A create conflict or replacement precondition failure defers to a later observation. See [DNS allocation](../controllers/dns-allocation.md).

The cached cluster must be nondeleting with a nil confirmed CS ID, a nonnil
pending ID and an empty persisted base domain. The cached provider's selected
management-cluster ID and the subscription tenant ID enable the 15s adoption
lookup. A match returns immediately for CS adoption and later backfill. Only
after a miss does the allocator read the selected management cluster and require
its public DNS zone. An existing claim with another UID or a deletion
timestamp makes a candidate unavailable; a new candidate is persisted before
another claim attempt. These are intent/ownership writes, not Azure DNS mutations.

#### ClusterDNSBackfill

[Source](../../backend/pkg/controllers/cluster/dns/backfill.go) · **Trigger:** Cluster, mirrored HyperShift resources, and claim-owner events; cluster key, 1m resync.

For established nondeleting clusters, fills missing legacy base domains and establishes claims with a fresh creation timestamp. Verifies API/ingress names and reservation ownership; retiring claims are unavailable. Mismatches use the standard wrapper's Degraded condition and retries. ClusterBaseDomainPrefixSync first recovers legacy prefixes. Reconciliation calls listers and CRUD directly and performs one mutation. A retirement TODO includes a fleet-wide verification query.

Requires a nonnil confirmed CS ID and nonempty customer prefix, then consumes
retained HostedCluster `KubeContent` without checking the read helper's success
boolean. Unlike ActualHostedCluster mirroring, this path does not require
`Successful=True` or prove observation freshness. Missing content defers work.
API and ingress names must agree with the prefix and any persisted base domain;
a missing base domain is written on one pass, and the claim is checked or created
on a later pass. Claim creation records the current time, not cluster creation.

#### DNSClaimCleanup

[Source](../../backend/pkg/controllers/cluster/dns/cleanup.go) · **Trigger:** Fleet DNSClaim informer; claim key, 1h resync.

A matching owner UID retains the claim, including while deleting. If the owner cache is absent or shows a different UID, confirms the old incarnation is gone with a live cluster GET before recording claim-local `DeletionTimestamp`. Retains the name for seven days from that persisted timestamp, then reconfirms owner absence live before `DeleteWithETag`. The content timestamp does not hide the claim or start Cosmos TTL; final soft deletion does. Observation errors retry; stale cleanup write conflicts are benign and reconsidered on events/resync. Each reconcile performs at most one claim mutation. No release acknowledgement or cluster-deletion gate. No Azure or CS effects.

#### ManagementClusterPlacementSync

[Source](../../backend/pkg/controllers/cluster/placement/management_cluster_placement_sync.go) · **Trigger:** Cluster and ServiceProviderCluster; 5m. The declared Fleet interest is not a subscription; attached management-content/desire events are filtered out. Fleet shard changes alone do not immediately enqueue this controller.

After Cluster Service placement is visible, maps its provision shard to the fleet management cluster and records actual `Status.ManagementClusterResourceID`. This is observed placement, not the scheduler's pre-create `Spec` decision.

Runs only while cached and then live ServiceProviderCluster placement is nil, using a cached cluster's nonempty ClusterServiceID. An empty shard HREF waits; malformed HREF or a missing/ambiguous cached fleet shard match errors. This is a one-time fill, not continuous migration detection: an existing observed placement is never refreshed. There is no deletion guard; the live provider replacement propagates conflicts as reconcile errors.

#### ClusterResources

[Source](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go) · **Trigger:** Cluster, default ServiceProviderCluster and child NodePool events; 30s resync. This constructor passes no union informer to its wrapper: declaring interesting desire names does not subscribe it to desire events. Desire completion is revisited by resync rather than immediate desire-event delivery.

Reads the cached cluster and ServiceProviderCluster. Missing either ends the reconcile. Both paths require observed `Status.ManagementClusterResourceID`. A deleting cluster proceeds to desire cleanup. For a nondeleting cluster with a non-nil `ClusterServiceID`, the controller fetches Cluster Service manifests and reconciles tagged `ApplyDesire` documents for namespaces, HostedCluster, node pools, SWIFT networking and supporting objects. Unconditionally stamps the HostedCluster ingress `defaultCertificate.name` as `controllerutils.ServiceProviderDefaultIngressWildcardServingCertName`, matching the Kubernetes secret name [IngressCertificate](#ingresscertificate) delivers, preserving unrelated fields. Separately, a case-insensitive name predicate unconditionally suppresses new ManagedCluster, DefaultIngressConfigMap, default-ingress SecretSync and default-ingress SecretProviderClass desires, independently of AFEC, desired version or previous certificate selection. The controller no longer reads the prior ConfigMap desire to make this decision or rewrites its certificate-selection key. Previously stored legacy ApplyDesires tagged for ClusterResources enter the live stale sweep described below. See the [legacy suppression and policy behavior](#ingress-certificate-selection-and-legacy-wiring).

Classifies external-auth client Secrets and CA ConfigMaps labeled `api.openshift.com/type=ext-auth` into separate ApplyDesires from the pull Secret and default-ingress ConfigMap. It forwards the returned Secret manifest into the ApplyDesire without stripping or populating its data; this controller does not establish that the Secret is an empty placeholder or provision the hosted-cluster client credential itself.

Once the mapper recognizes the GVK, a SecretSync whose name contains the case-sensitive substring `signing-key` is classified as the cluster-scoped `BoundServiceAccountSigningKeySecretSync` desire. A signing-key SecretProviderClass has its own class and bypasses this rewrite. The caller filters dedicated KAS and legacy ingress desire names after classification. [Mapper and filters](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L295-L319) · [Classification](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L733-L750)

ClusterResources changes only string `spec.secretObject.data[].targetKey` values exactly equal to `old-public-key`, replacing them with `old-key.pub`. It preserves each `sourcePath` and every other target. A missing list or a list without a match leaves the manifest unchanged. The helper edits a copy and sets the list after checking every entry. If the list is malformed or contains a non-object, the caller logs the error and builds intent from the original manifest, including any earlier entries. The fallback schedules no special retry. Eligible Cluster, provider and node-pool events and the 30s primary resync can revisit the mapping. [Caller](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L371-L382) · [Mapping helper](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L595-L622) · [NestedSlice](../../vendor/k8s.io/apimachinery/pkg/apis/meta/v1/unstructured/helpers.go#L174-L185) · [Mapping tests](../../backend/pkg/controllers/clusterresources/cluster_resources_controller_test.go#L1409-L1496)

Once the desire is built, its ID enters the wanted set before persistence. That ID protects the existing intent from this pass’s stale sweep even if the write fails. The ensure helper skips equal spec and tags, clears status when replacing changed intent, and tolerates create conflicts and replace precondition failures. [Build and ensure](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L421-L439) · [Persistence](../../backend/pkg/kubeapplierhelpers/desire_helpers.go#L145-L190)

The [Cluster Service adapter](../../internal/ocm/client.go#L354-L366) returns the SDK response body. A successful GET with a [zero-byte HTTP body](../../vendor/github.com/openshift-online/ocm-sdk-go/arohcp/v1alpha1/resources_client.go#L239-L257) yields a nil result, so the controller skips manifest processing and stale cleanup. For a nonnil response object, the controller resolves the [storage client for the observed management cluster](../../arohcp-cosmos-client/storage/kubeappliercosmosstorage/kube_applier_client.go#L403-L450) and opens cluster-scoped ApplyDesire storage before processing any manifests. On a client-cache miss, an unobserved management cluster defers the pass. Lister errors, a missing container name, RU budget errors and client construction failures return for retry.

The vendored decoder allocates a response object for both `{}` and the four-byte JSON literal `null`. In each case the [resources accessor](../../vendor/github.com/openshift-online/ocm-api-model/clientapi/arohcp/v1alpha1/cluster_resources_type.go#L163-L172) returns a nil map. An explicit `{"resources":null}` or `{"resources":{}}` yields an empty map. All four forms yield zero manifest iterations and an empty wanted set after storage resolves. A decoder error ends the fetch before manifest processing. [Response decoder](../../vendor/github.com/openshift-online/ocm-sdk-go/arohcp/v1alpha1/resources_resource_request_json.go#L27-L30) · [Object and map decoding](../../vendor/github.com/openshift-online/ocm-api-model/clientapi/arohcp/v1alpha1/cluster_resources_type_json.go#L132-L181) · [JSON null handling](../../vendor/github.com/json-iterator/go/iter_object.go#L11-L17) · [Controller processing gate](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L223-L238)

The [stale sweep](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L920-L952) still considers owned ApplyDesires, except the dedicated KAS certificate names. Manifest errors are aggregated without preventing the stale sweep: an item that fails parsing, mapping or classification before its desire ID is recorded does not protect its previous intent from deletion. Missing/deleting cached node pools are skipped and their intents become stale.

The registration uses 20 workers and waits for the union cache despite not subscribing to desire changes. Successful CS resource responses are cached by `ClusterServiceID.String()` in a process-local, 10,000-entry LRU for **less than 10s** from fetch completion. A cache hit reuses the response under the same processing gates. At 10s, after eviction or after process restart, the next access fetches again. Errors are not cached; concurrent misses are not coalesced. Both a successful nil result and a response object with no manifests are cached. Cluster deletion bypasses the cache and GET entirely. The CS resource GET alone has a **20s deadline**; manifest processing and Cosmos cleanup use the outer reconcile context. Ingress filtering requires no Subscription read. The controller neither watches nor live-reads Kubernetes objects: refreshing CS-derived intents on resync is distinct from kube-applier reapplying existing intents. It writes ApplyDesire/ReadDesire records in the selected KubeApplier storage and separate child Controller status in Resources, not placement or the provider's desired HostedCluster.

The [hardcoded mapper](../../internal/restmapper/restmapper.go) resolves GVK without API discovery; classification then switches on kind, labels and selected name fragments. Stable desire names distinguish classifications/scopes, not arbitrary object names: multiple manifests with the same classification and scope are not independently represented. HostedCluster normalization also removes null OIDC username prefixes. Apply payloads request SSA with field manager `work-agent`; [EnsureApplyDesire](../../backend/pkg/kubeapplierhelpers/desire_helpers.go) compares target, type, management-cluster ID, JSON content and tags, resetting status on replacement. Its spec equality does not compare SSA field manager, so a manager-only difference is not repaired.

During manifest processing, sets the `hypershift.openshift.io/machine-health-check-node-startup-timeout` annotation. This controls how long the machine health check waits until it starts to auto-repair an unhealthy node during node startup. This is set to `10m` on all HostedCluster resources.

The same normalization overwrites HostedCluster `spec.autoscaling.kubeClientQPS`
with **200** and `spec.autoscaling.kubeClientBurst` with **300**, preserving other
autoscaling fields. These fleet-wide values override the CS manifest values and
avoid dependence on HyperShift defaults. They are ApplyDesire manifest intent,
not customer API writes or observed autoscaler readiness. A malformed nested
autoscaling object fails that manifest before its desired ID is recorded, so the
existing stale sweep can remove its previous intent; other manifests still process.

On cluster deletion, stops fetching manifests and processes the remaining owned ApplyDesires through the [removal chain](../../backend/pkg/controllers/clusterresources/apply_desire_removal_chain.go). First drops NodePool and supporting configuration ApplyDesires to stop reconciliation while leaving their Kubernetes objects for HostedCluster or namespace cleanup. For each stage with matching intents, requests deletion and waits for the remaining ApplyDesires to drain: ManagedCluster → ingress manifests in the shared policy namespace → HostedCluster → PodNetworkInstance → PodNetwork → cluster namespaces. A pending deletion or error blocks subsequent stages. HyperShift owns NodePool cleanup during HostedCluster deletion; if the HostedCluster is absent, remaining NodePools depend on namespace deletion and their finalizers. Dropping a NodePool document alone is not evidence that machines were removed.

For a returned HostedCluster, the [version overlay](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L500-L545) requires the provider's desired HostedCluster, a nonempty base release image and a nonnil resolved desired version. While any is missing, it marks the existing HostedCluster desire ID as wanted for the stale sweep, skips that object's create/update and continues processing other manifests. When ready, it overwrites the base image. It copies a nonempty provider channel into `spec.channel`. An empty channel on a nightly or older provider leaves the CS manifest’s channel in place. It sets the optional control-plane image or removes the entire override, and computes `hypershift.openshift.io/force-upgrade-to` from the override or base. Readiness tests field presence; it does not compare the stored image to the current desired version. Later provider events can refresh the intent. [Overlay cases](../../backend/pkg/controllers/clusterresources/cluster_resources_controller_test.go)

Creates owned ReadDesires for PodNetworkInstance, PodNetwork and both cluster namespaces during live reconciliation. The [legacy-name filter](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L314) skips ManagedCluster before [read creation](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L444). Dedicated cluster/node-pool controllers provide HostedCluster and NodePool observations. [Explicit removal](../../backend/pkg/kubeapplierhelpers/desire_deletion.go) live-reads the selected ApplyDesire. It converts a non-Delete intent to Delete and clears its SSA payload and conditions. An existing Delete retains its status. The helper can purge it immediately if `SuccessfullyDeleted=True`, or wait for a later pass. `Successful` alone is insufficient. A live ApplyDesire GET returning NotFound also completes the helper without observing the Kubernetes target. Once the helper reports removal, the [stale sweep](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L962-L981) attempts a separate deletion of the same-name ReadDesire in the same scope without checking its tag. During live stale cleanup, a pending item does not block other stale removals. A failed paired ReadDesire deletion after ApplyDesire purge has no independent live-path orphan sweep.

The deletion chain's final sweep retries owned orphan ReadDesire cleanup after every known step drains. Both its ApplyDesire and ReadDesire lists are cached, and orphan detection compares lowercased trailing desire names rather than full scoped IDs: stale cache entries or a same-name ApplyDesire in another child scope can retain a read. Unknown owned ApplyDesire names are logged but retained, not deleted by a fallback stage; draining the known chain is therefore not proof that all intents or Kubernetes objects are gone. Both namespace desires share one stage without an ordering between them. Cluster Service delete dispatch runs independently of this chain.

**Dedicated KAS ownership:** ClusterResources excludes both KAS certificate
desire names from publication and cleanup; the case-insensitive
[ownership helper](../../backend/pkg/controllers/clusterresources/desire_names.go)
protects even legacy owner-tagged documents until the dedicated controller adopts
them. The [removal chain](../../backend/pkg/controllers/clusterresources/apply_desire_removal_chain.go)
and cascade-covered set exclude these names. See
[KubeAPIServerServingCertificateK8sResources](#kubeapiserverservingcertificatek8sresources).

#### IngressCertificate

Runtime name: **IngressServingCertificateK8sResources**.
[Startup](../../backend/pkg/controllers/cluster/registration.go).

[Source](../../backend/pkg/controllers/cluster/k8sresources/ingress_certificate_controller.go) · **Trigger:** Cluster and ServiceProviderCluster events, plus only the `IngressCertificateSecretProviderClass` and `IngressCertificateSecretSync` cluster-scoped ApplyDesire/ReadDesire names; 30s resync. `AddInterestingResource` filters unrelated desire events, not reconciliation gates or the periodic resync.

Both delivery and teardown require observed `Status.ManagementClusterResourceID` and cluster-scoped ApplyDesire and ReadDesire handles. The storage registry reuses a client cached for that management-cluster ID. On a miss, Fleet must have a matching ManagementCluster with a container name and a resolvable RU budget. An unmatched cluster defers the pass. Lookup, client construction and scoped-handle errors return for retry. [Client resolution and branch](../../backend/pkg/controllers/cluster/k8sresources/ingress_certificate_controller.go#L116-L138) · [Storage registry](../../arohcp-cosmos-client/storage/kubeappliercosmosstorage/kube_applier_client.go#L403-L450)

For delivery, `needsWork` also requires the HostedCluster namespace and a confirmed `Status.AzureResources.IngressCertificate.AzureReference`. The create helper defers when the Cluster Service ID is nil or the cached management cluster is missing. It uses the placement ID’s parent stamp name to look up the management cluster. Missing parent, fleet secrets-vault URL or managed-identity client ID returns an error. The separate TLS observer normally supplies `ingress-tls-cert-<CS-ID>`. The builder takes the Key Vault object name from the observed `AzureReference.CertificateName` and the vault name from `AzureReference.KeyVaultURL`, including when the observed identity differs from the usual convention. An empty service tenant, empty certificate name or URL parse error fails delivery. The builder does not validate the parsed scheme, hostname or extracted vault-name format. Ingress delivery proceeds independently of the KAS certificate. [Create helper](../../backend/pkg/controllers/cluster/k8sresources/ingress_certificate_controller.go#L140-L185) · [Ingress builder](../../backend/pkg/controllers/cluster/k8sresources/ingress_certificate_desires.go) · [Shared builder](../../backend/pkg/controllers/cluster/k8sresources/certificate_desires.go#L39-L63) · [Prerequisite and observed-reference tests](../../backend/pkg/controllers/cluster/k8sresources/ingress_certificate_controller_test.go)

The controller ensures two owner-tagged read/apply pairs, one for a SecretProviderClass and one for a SecretSync, ensuring the reads first. Both Kubernetes objects and the resulting TLS Secret use `controllerutils.ServiceProviderDefaultIngressWildcardServingCertName` in the HostedCluster namespace. The legacy CS ingress objects use `open-cluster-management-policies`, so the dedicated desires retain the default kube-applier SSA field manager. The reads mirror the two supporting objects. The desire documents contain no TLS key or certificate data. After the ensures return without error, the controller initializes missing provider fields and sets `Spec.DesiredHostedCluster.Spec.OperatorConfiguration.IngressOperator.DefaultCertificate.Name`. It replaces changed provider state and leaves an ETag conflict for a later reconciliation. ClusterResources independently sets the same name on the HostedCluster manifest so the ingress consumer can locate the delivered Secret. [Provider write](../../backend/pkg/controllers/cluster/k8sresources/ingress_certificate_controller.go#L174-L210) · [Independent ClusterResources write to the published HostedCluster](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L394-L398)

On deletion, the controller uses the resolved storage handles to delete both document types by their two known names, `IngressCertificateSecretProviderClass` and `IngressCertificateSecretSync`. It skips the delivery-specific fleet vault and identity lookup, certificate reference, namespace, tenant and CS ID checks. Generic child cleanup leaves owner-tagged applies to this controller. Dropping its desires stops reconciliation. Namespace teardown owns removal of the Kubernetes objects. [Named deletion](../../backend/pkg/controllers/cluster/k8sresources/ingress_certificate_controller.go#L213-L238) · [Teardown test](../../backend/pkg/controllers/cluster/k8sresources/ingress_certificate_controller_test.go#L203-L247)

ClusterResources independently suppresses new ManagedCluster, DefaultIngressConfigMap
and default-ingress SecretSync/SecretProviderClass desires using the case-insensitive
[name predicate](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go).
This is unconditional: it does not read a Subscription or require an experimental
AFEC, version, or persisted certificate selection. Previously stored ClusterResources-owned legacy desires
enter [live stale cleanup](#ingress-certificate-selection-and-legacy-wiring) when the nondeleting cluster has placement, a CS ID, a nonnil response object and usable storage. For each selected cached ApplyDesire, the helper converts non-Delete intent or resumes an existing Delete. Confirmation permits purge. A live GET returning NotFound permits immediate same-name ReadDesire cleanup. This
filter does not control the dedicated ingress certificate delivery described here.

#### KubeAPIServerServingCertificateK8sResources

[Source](../../backend/pkg/controllers/cluster/k8sresources/kube_apiserver_serving_certificate_controller.go) · [Startup](../../backend/pkg/controllers/cluster/registration.go) · **Trigger:** Cluster/provider events and the two named cluster-scoped certificate ApplyDesire/ReadDesire pairs; 30s resync and standard wrapper error retry.

Both live and deleting paths require observed `Status.ManagementClusterResourceID`
and a per-management-cluster client with cluster-scoped apply and read handles. As with [ingress delivery](#ingresscertificate), a nil client defers the pass and resolution errors return for retry. [KAS storage lookup](../../backend/pkg/controllers/cluster/k8sresources/kube_apiserver_serving_certificate_controller.go#L118-L139) · [Client resolution test](../../backend/pkg/controllers/cluster/k8sresources/kube_apiserver_serving_certificate_controller_test.go#L158-L173)

Live delivery additionally
requires a nonnil `Status.AzureResources.KubeAPIServerCertificate.AzureReference`,
HostedCluster namespace and Cluster Service ID. The cached management cluster
is looked up by the placement ID’s parent stamp name and must have a hosted-cluster secrets vault URL and managed identity client ID. The [shared builder](../../backend/pkg/controllers/cluster/k8sresources/certificate_desires.go)
uses the observed certificate name/vault, backend service tenant and configured
cloud, not a newly derived certificate name; malformed URL, empty tenant/name
or missing certificate fails before creating desires. A parseable URL is not a
full validation of the vault scheme or hostname. The configured `cloudName` is
forwarded to the SecretProviderClass; the builder does not reject an empty value.

Creates/repairs the `KubeAPIServerServingCertSecretProviderClass` and
`KubeAPIServerServingCertSecretSync` ApplyDesire/ReadDesire pairs, adopting the same
names previously emitted by ClusterResources. Read desires are ensured before
apply desires. Targets are a SecretProviderClass and SecretSync, both named
`kube-apiserver-tls-cert` in the HostedCluster namespace. The
[KAS builder](../../backend/pkg/controllers/cluster/k8sresources/kube_apiserver_serving_certificate_desires.go)
retains the ACM work-agent SSA field manager for compatibility with CS-origin manifests
that target the same objects; ingress delivery uses the default kube-applier manager instead.
Kube-applier applies the manifests and external secret-sync delivers the TLS Secret;
the backend neither reads certificate/private-key contents nor stores them in Cosmos.

Secret delivery does not wait for DNS. Writing the desired API-server mapping
does: `CustomerProperties.DNS.BaseDomainPrefix` and persisted
`ServiceProviderProperties.DNS.BaseDomain` must both be nonempty. DNS allocation
publishes newly claimed names; DNS backfill verifies and recovers legacy names.
The KAS delivery controller uses the persisted name without checking live DNS. It initializes
`Spec.DesiredHostedCluster.Spec.Configuration.APIServer` as needed, removes named
certificate entries matching either its secret name or `api.<prefix>.<base-domain>`,
and appends that hostname-to-secret mapping, preserving unrelated entries/config.
Only changed provider state is replaced; ETag conflicts defer. Persistence of
intent is not confirmation of Kubernetes delivery or serving-certificate readiness.

The dedicated certificate controllers share `Spec.DesiredHostedCluster` with
[release-image management](#hostedclusterreleaseimagesmanagement). ClusterResources overlays the
release fields and any nonempty provider channel onto the CS manifest and stamps the ingress name separately.
It does not copy the entire stored object or the KAS named-certificate mapping. Consequently the
API-hostname mapping is recorded intent, not a demonstrated propagation path to
the live HostedCluster; the diagram deliberately stops that edge at the stored
provider field.

On deletion it uses the resolved storage handles to delete the four known desire documents by name, tolerating NotFound. It skips the delivery-specific fleet lookup and certificate, namespace, DNS and Cluster Service ID gates. It does
not request Kubernetes object deletion; namespace teardown removes those objects.
ClusterResources skips these two names case-insensitively in generation, stale
cleanup, ordered cleanup and orphan-read sweeping, even before owner tags are
adopted. The [delivery panel](#serving-certificate-delivery) separates those actors.

#### KubeAPIServerTLSCertificate and IngressTLSCertificate

[Source](../../backend/pkg/controllers/cluster/azureresources/tls_certificate_sync.go) ([KubeAPIServerTLSCertificate wiring](../../backend/pkg/controllers/cluster/azureresources/kube_apiserver_tls_certificate_controller.go), [IngressTLSCertificate wiring](../../backend/pkg/controllers/cluster/azureresources/ingress_tls_certificate_controller.go)) · **Trigger:** Cluster, ServiceProviderCluster and cluster-scoped ManagementClusterContent; 30s. Does not watch kube-applier ApplyDesire/ReadDesire events because certificate observation does not read desires.

Two separate read-only observer controllers, one per certificate, sharing a single `tlsCertificateSyncer` implementation parameterized by a `tlsCertificateField` (`label: "kube-apiserver"` or `label: "ingress"`) that selects which `AzureResources` pointer (`KubeAPIServerCertificate` or `IngressCertificate`) the instance reads/writes and derives the Key Vault certificate name (`<label>-tls-cert-<CS-ID>`). The local `tlsCertificateField.getCertificateName` derives `kube-apiserver-tls-cert-<CS-ID>` and `ingress-tls-cert-<CS-ID>`; Cluster Service is the expected external certificate producer, whose implementation and successful creation are not established by these observers. Their Kubernetes secret names are `kube-apiserver-tls-cert` and `controllerutils.ServiceProviderDefaultIngressWildcardServingCertName` respectively. Each observer builds one client per Key Vault observation using the backend identity’s `CertificatesClient(vaultURL)` factory. During creation it uses that client for both the certificate and operation GETs at the fleet vault URL. During deletion it reads the certificate at the stored reference’s vault URL.

`Status.AzureResources.KubeAPIServerCertificate` and `Status.AzureResources.IngressCertificate` follow the deny-assignment placement under `Status.AzureResources` and each optionally point to a `TLSCertificate` with `PendingReference` and `AzureReference` value objects (`KeyVaultURL`/JSON `keyVaultURL`, `CertificateName`/JSON `certificateName`). `CertificateName` uses a required JSON tag; the pending/confirmed fields use `omitempty`. `KeyVaultURL` uses `string` and `json:"keyVaultURL,omitempty"`, matching the plain-string URL and omission format of `fleetapi.ManagementClusterStatus.HostedClustersSecretsKeyVaultURL`. Ingress delivery parses this observed URL and wraps parse errors without re-validating its scheme, host, or vault-name format. `SyncOnce` splits into `syncCreationObservationWork` and `syncDeletionObservationWork`; each instance's `needsWork` only considers its own field, so KAS and ingress observation progress independently. A controller TODO records that a management-cluster placement change must remove old references and create new ones. Before Azure reads, persists the unconfirmed identity as `PendingReference`. Creation observation uses the current fleet vault URL with the stored pending certificate name, then promotes that stored reference; a vault/placement change while pending is not reconciled into the reference. Local readiness requires: GET certificate to confirm existence, then GET certificate operation; `completed` moves the pending reference to `AzureReference` and clears pending, `inProgress` waits, while nil/failed/cancelled/unknown statuses are errors. Key Vault can return 200 OK from GetCertificate while a concurrent or later GetCertificateOperation 404s, since pending operations are transient resources managed separately from the certificate object; a present certificate is still treated as ready in that case, while a certificate that is also absent remains pending. A missing certificate remains pending; errors do not discard independent progress. Missing fleet vault URL is an error. Writes use `ServiceProviderClusters(...).Replace(...)` with ETag protection via the shared `persistIfChanged` helper; conflicts defer to the next reconciliation. No certificate material enters Cosmos. Outside deletion, `needsWork` skips missing CS ID and a fully confirmed own certificate. During deletion (`syncDeletionObservationWork`), each instance independently resolves its own certificate's stored reference (preferring `AzureReference`, falling back to `PendingReference`) and issues a GET against that reference's own Key Vault URL/name — not the management cluster's current vault — so deletion needs neither a CS ID nor a resolvable management cluster; the pointer is cleared when Key Vault returns 404, or immediately if the TLSCertificate contains neither a confirmed nor a pending reference. A Key Vault error leaves that certificate's reference in place without blocking the other controller's progress. Both provider-document cleanup and final cluster deletion wait for both certificate pointers to be nil, so a stuck Key Vault deletion for either certificate blocks cluster teardown. This is initial-provisioning observation, not renewal monitoring. Cluster Service retains certificate creation/deletion ownership; these controllers only observe Key Vault state, never deleting a certificate themselves.

The shared [certificate observer](../../backend/pkg/controllers/cluster/azureresources/tls_certificate_client.go)
adds serialized operation details to failed/cancelled/unknown-status errors,
including the service error message/inner error. CSR bytes are omitted from that
diagnostic serialization. This changes diagnostics, not readiness, ownership or
the read-only Azure contract.

#### KubeAPIServerTLSCertificate

[Concrete wiring](../../backend/pkg/controllers/cluster/azureresources/kube_apiserver_tls_certificate_controller.go) · [Startup](../../backend/pkg/controllers/cluster/registration.go). This independent 20-worker instance uses the [shared TLS observation contract](#kubeapiservertlscertificate-and-ingresstlscertificate): Cluster/provider/cluster-scoped ManagementClusterContent events and 30s resync, no desire-event subscription. Its field is `Status.AzureResources.KubeAPIServerCertificate`, its name prefix is `kube-apiserver-tls-cert-`, and only its own confirmed reference stops creation observation. It persists pending/confirmed references and clears its own pointer on observed deletion; ingress progress is not a gate. Azure is read-only, but provider and inherited Controller status writes are not.

#### IngressTLSCertificate

[Concrete wiring](../../backend/pkg/controllers/cluster/azureresources/ingress_tls_certificate_controller.go) · [Startup](../../backend/pkg/controllers/cluster/registration.go). This independent 20-worker instance uses the [shared TLS observation contract](#kubeapiservertlscertificate-and-ingresstlscertificate), with the same triggers, cached/live inputs and error behavior. Its field is `Status.AzureResources.IngressCertificate`, its name prefix is `ingress-tls-cert-`, and its own `AzureReference` enables ingress delivery. It neither waits for KAS observation nor issues certificate creation/deletion calls. The shared deletion path clears only this instance's pointer after absence is observed; inherited Controller status remains a separate Resources write.

#### CreateClusterScopedReadDesires

[Source](../../backend/pkg/controllers/cluster/readdesires/create_cluster_scoped_read_desires_controller.go) · **Trigger:** Cluster, default ServiceProviderCluster and named HostedCluster/autoscaler/serving-CA ReadDesires; 1m.

Reads a cached nondeleting cluster with a nonnil Cluster Service ID and nonempty base-domain prefix, then requires cached observed placement and an available per-MC client. Creates or repairs owner-tagged ReadDesires for the HostedCluster and the `cluster-autoscaler` ControlPlaneComponent (not a HostedControlPlane object); adds the `kube-apiserver-tls-cert` Secret read only when observed ControlPlaneNamespace is nonempty. Desired reads are reconciled independently with joined errors, so earlier writes can survive a later failure. It does not prune obsolete targets here. The kube-applier supplies observed content.

#### ServiceProviderClusterPropertiesSync

[Source](../../backend/pkg/controllers/cluster/properties/serviceprovidercluster_properties_sync.go) · **Trigger:** Cluster, default ServiceProviderCluster, and named HostedCluster/serving-CA ReadDesires; 5m.

Reads cached ServiceProviderCluster and mirrored HostedCluster content; requires nonempty HostedCluster namespace/name. Writes `Status.HostedClusterNamespace` and derives `ControlPlaneNamespace` as namespace plus HostedCluster name with dots replaced by hyphens. Copies nonempty serving-CA Secret `tls.crt` into `Status.ServingCABundle`; missing/empty CA content retains the previous bundle, while a decode/read error prevents the whole replacement. These are its domain writes, not arbitrary observed properties. It ignores the HostedCluster helper's Successful boolean, and the [CA helper](../../backend/pkg/kubeapplierhelpers/serving_ca.go) checks content but not read conditions: retained content can be consumed without a fresh successful observation. No deletion guard; equal state skips writes and ETag conflicts defer to informer updates.

#### ClusterPropertiesSync

[Source](../../backend/pkg/controllers/cluster/properties/cluster_properties_sync.go) · **Trigger:** Cluster and named HostedCluster ReadDesire; 5m.

Reads mirrored HostedCluster state and synchronizes cluster service-provider API/console URLs and issuer URL. DNS backfill and verification belong to ClusterDNSBackfill. These values are not taken from create request bodies. Does not submit a Cluster Service configuration change.

Requires a cached nondeleting cluster with nonempty customer `DNS.BaseDomainPrefix` and nonnil decoded HostedCluster content, but ignores the helper's Successful boolean. Console URL uses HostedCluster `Spec.DNS.BaseDomain`. API URL uses the spec KubeAPIServerDNSName and observed endpoint port, not the endpoint host; port zero retains the old URL. Issuer URL is copied from spec. Equal documents skip replacement; cached-ETag conflicts defer.

#### ClusterBaseDomainPrefixSync

[Source](../../backend/pkg/controllers/cluster/properties/cluster_base_domain_prefix_sync.go) · **Trigger:** Cluster; 5m.

Fills customer `DNS.BaseDomainPrefix` only for nondeleting clusters when empty and ClusterServiceID is nonempty, checking both cached and live Cluster before a live Cluster Service GET. Copies `DomainPrefix()` without additional nonempty validation; an empty result leaves the field eligible for later retries. Does not refresh an already-set prefix. New clusters receive explicit or admission-defaulted prefixes before CS POST. Equal state skips replacement; ETag conflicts defer.

#### ClusterIdentitySync

[Source](../../backend/pkg/controllers/cluster/identity/cluster_identity_sync.go) · **Trigger:** Cluster and default ServiceProviderCluster events. Cluster resyncs every 60m.

Copies resolved client/principal IDs from cached ServiceProviderCluster MSI identities into the cached Cluster's existing `Identity.UserAssignedIdentities` entries. Skips deleting clusters and nil/empty identity maps; missing provider waits. Preserves original map keys/casing, matching lowercased resource IDs first against control-plane operator identities, then the service managed identity. Missing matches clear stale values to an empty identity entry rather than removing the key; this controller neither adds identity keys nor creates Azure identities. Equal identity state skips replacement; cached-ETag conflicts defer. Cluster and ServiceProviderCluster events plus 60m resync revisit the mirror.

#### ControlPlaneActiveVersions

[Source](../../backend/pkg/controllers/cluster/version/control_plane_active_version_controller.go) · **Trigger:** Cluster, default service-provider cluster and named HostedCluster ReadDesire; 5m.

Reads cached cluster/provider documents and mirrored HostedCluster history. Writes exact versions with Completed/Partial state and `LastTransitionTime` into `ServiceProviderCluster.Status.ControlPlaneVersion.ActiveVersions` (retaining existing times while version/state match and backfilling zero times at observation), and copies desired update channels into `Status.DesiredVersionChannels`. Separately replaces `Cluster.Status.ActiveVersions` with distinct major.minor strings for customer responses. Reads only `status.controlPlaneVersion.history`, with no `status.version.history` fallback; collects history through the first parseable completed entry. These are observations, not desired-version changes. ETag conflicts wait for a later reconcile; the two document writes are not transactional.

Skips deleting clusters and absent documents/content, but ignores the HostedCluster helper's Successful boolean when content remains. History order is preserved, not sorted; strict SemVer parse failures are skipped, including invalid Completed entries, so only a parseable Completed entry ends collection. Legacy `status.version.history` is ignored even when control-plane history is empty or every entry is invalid. Decoded HostedCluster with empty/invalid history clears active versions, unlike an absent HostedCluster, which leaves previous values. Channels always come from `status.version.desired.channels` independently of active-version history; missing version status clears them. A provider replacement conflict returns before the customer write; an already-equal provider still permits customer-state repair.

Empty control-plane history propagates as empty provider/customer active-version
lists even when legacy history is populated. [Rollout membership](../../backend/pkg/controllers/cluster/version/rollout/membership.go)
uses desired minor first, while [rollout status](../../backend/pkg/controllers/cluster/version/rollout/status_collector_controller.go)
cannot count an absent completed active entry as achieved/successful. Existing
[update completion](../../backend/pkg/controllers/cluster/operations/operation_cluster_update_state_calculation.go)
also remains pending when no lowest active version is available for its autoscaler
gate; the operation deadline still bounds that wait. Existing
[cluster](../../internal/admission/admit_cluster.go) and [node-pool admission](../../internal/admission/admit_nodepool.go)
consume the active-version observations. Admission for KMS active-key changes uses the lowest active
version. Desired-channel admission separately reads the mirrored `status.version.desired.channels`.

#### AcceptControlPlaneMinorVersion

The backend watches the Cluster, default ServiceProviderCluster and cluster-scoped readonly HostedCluster ReadDesire. It resyncs Cluster keys every minute. Fleet pin changes are read from the rollout lister on a subsequent reconcile. The registration starts 20 workers after cache sync, including the union informers. [Constructor and interests](../../backend/pkg/controllers/cluster/version/accept_control_plane_minor_version_controller.go#L49-L72) · [Registration](../../backend/pkg/controllers/cluster/registration.go#L1447-L1450)

The controller reads the cached Cluster and provider. It skips missing records and deleting clusters. A missing or invalid requested version ID returns an error. The controller parses the customer's version ID and stores its major.minor in `Spec.ControlPlaneVersion.AcceptedMinorVersion` when the field is unset, including on older provider records. Initialization needs no pin, exact-version assignment or HostedCluster observation. An unchanged line needs no write. On a change the controller compares major.minor, ignoring patch and prerelease. An invalid stored line, downgrade or jump of more than one major returns an error. Acceptance uses the requested line even if exact desired-version assignment is still pending. [Reconciliation](../../backend/pkg/controllers/cluster/version/accept_control_plane_minor_version_controller.go#L74-L146)

A provider exact pin on the requested line authorizes the transition even when it has a release threshold. Forced assignment owns clearing that pin. Otherwise, if the customer has no experimental exact-version request, the controller reads the Fleet rollout for the requested channel group and minor. A lookup error retries. The channel pin must specify an exact version. It authorizes the transition if the threshold is absent, the Fleet best is absent, or the best is at or below the threshold. A customer exact-version request alone proceeds through the observation checks. [Pin selection](../../backend/pkg/controllers/cluster/version/accept_control_plane_minor_version_controller.go#L148-L166) · [Channel pin predicate](../../internal/utils/apihelpers/version.go#L25-L28)

Without an authorizing pin, a successful ReadDesire observation must contain a HostedCluster. The controller first requires `ReconciliationActive=True`, then examines `ClusterVersionUpgradeable` on the same observed HostedCluster. A missing required condition returns an error. With reconciliation active, a present `ClusterVersionUpgradeable=Unknown` permits the change. A present upgradeable condition blocks only for `False` with a reason other than `AdminAckRequired`, `UpdateInProgress` or `ClusterVersionUpdating`. An unsuccessful read, missing object or blocking condition leaves the accepted line in place for a later reconcile. [Mirror contract](../../backend/pkg/kubeapplierhelpers/clusters.go#L50-L70) · [Condition checks](../../backend/pkg/controllers/cluster/version/control_plane_minor_version_acceptance_helpers.go#L59-L83)

Acceptance replaces the cached provider with its ETag. A conflict defers the decision to a later pass. The cluster watching wrapper separately maintains child Controller status. The release-image writer consumes the accepted minor. Exact-version assignment, ARM operation evaluation and installed-version observation retain their own predicates. [Provider write](../../backend/pkg/controllers/cluster/version/accept_control_plane_minor_version_controller.go#L168-L180) · [Release gate](../../backend/pkg/controllers/cluster/hostedcluster/hosted_cluster_release_images_management_controller.go#L142-L150)

#### HostedClusterReleaseImagesManagement

[Source](../../backend/pkg/controllers/cluster/hostedcluster/hosted_cluster_release_images_management_controller.go) · [Registration](../../backend/pkg/controllers/cluster/registration.go#L1369-L1375) · **Trigger:** Cluster key, 30s primary resync, default ServiceProviderCluster and cluster-scoped readonly HostedCluster ReadDesire events. The 20 workers wait for the accessed caches, including the union. The Fleet rollout lister supplies data without a rollout event subscription.

A missing or deleting Cluster, absent provider or unset `Spec.ControlPlaneVersion.DesiredVersion` ends the pass. The desired exact version's major.minor must match the [accepted minor](#acceptcontrolplaneminorversion). Until it matches, the controller returns before graph lookup and preserves the previous release, channel and annotations. A missing channel group is an error after that check. For an ordinary target the controller queries Cincinnati for the desired version. For a version on the [static digest allowlist](../../internal/cpoutofband/cpoutofband.go), the [substitute resolver](../../internal/cpoutofband/helpers/helpers.go) uses the cluster's exact nightly build on nightly (error if absent or itself allowlisted). Otherwise it reads the rollout for the channel group and desired major/minor. It prefers an active in-band channel pin, including at threshold equality, and otherwise requires the stored best exact version. Missing rollout or required best returns an error.

The [allowlist](../../internal/cpoutofband/cpoutofband.go#L71-L80) contains two builds each of `4.20.48`, `4.21.44`, `4.22.24` and `5.0.3`. Appending `-assembly.art2026112601` or `-assembly.art2026120101` to one of those versions gives an exact key. Each of the eight keys maps to its own digest-pinned payload. Startup validates canonical SemVer keys and untagged sha256 image references. A prerelease string alone does not enable this path. The [backend options](../../backend/cmd/root.go#L640) supply the nightly mirror hostname from the [runtime configuration](../../backend/deploy/templates/backend.azure-runtime-config.configmap.yaml); the controller constructor requires a nonempty hostname.

The lookup uses the [channel group's graph](../../internal/cincinnati/utils.go), the resolved version's major/minor channel, and multi-arch. The [cached HostedCluster UUID](../../backend/pkg/kubeapplierhelpers/clusters.go#L85) identifies the client. The controller reads the mirrored UUID before checking the payload cache, including on a cache hit. Missing content or cluster ID yields the nil UUID. A lister error, malformed content or invalid UUID stops the pass. Successful graph responses are cached by lowercased channel and exact version in a 100,000-entry LRU without a time-based expiry. It reads the current release returned for that version. A miss gets a 30s request timeout. A failed lookup prevents replacement. The controller caches a successful response before validating its image, so an empty payload can continue to fail on cache hits until eviction or restart. For nightly, the controller rewrites the CI registry image to the configured OCP images ACR nightly repository, retaining its sha256 digest. An unexpected registry or missing digest returns an error.

The controller initializes `ServiceProviderCluster.Spec.DesiredHostedCluster` if needed and sets `spec.release.image` from that recognized payload. It stores the resolved Cincinnati channel (group and base major.minor) in `spec.channel`, or an empty string for nightly. Out of band, it sets `spec.controlPlaneRelease.image` and the force-upgrade annotation to the allowlisted digest reference. In band, including after a pin releases to an ordinary target, it clears the control-plane override and points the annotation to the base image. Unrelated fields and annotations survive the copy. It replaces changed provider intent, skips equality and defers on an ETag conflict. Other errors retry through the cluster watching wrapper, which maintains child Controller reconciliation status. [Controller cases](../../backend/pkg/controllers/cluster/hostedcluster/hosted_cluster_release_images_management_controller_test.go) · [Resolver cases](../../internal/cpoutofband/helpers/helpers_test.go)

[ClusterResources](#clusterresources) consumes the release fields for the HostedCluster ApplyDesire. Kube-applier performs the Kubernetes write; observed version history feeds [ControlPlaneActiveVersions](#controlplaneactiveversions).

The [registry overrides](../../hypershiftoperator/values.yaml) map `ocp-release-priv`, `ocp-v4.0-art-dev-priv` and `ocp-v5.0-art-dev-priv` to the control-plane embargo ACR.
The [installer resources Job](../../hypershiftoperator/deploy/templates/installer.job.yaml#L68) configures the operator’s pull secret for control-plane release images. The backend selects the HostedCluster payload independently.

During a registry rename, the deployment grants the management-cluster kubelet
pull access to each configured previous service, OCP or control-plane embargo
registry. The service-cluster kubelet retains pull access to the previous service
registry. Cluster Service and the backend retain token-management access to the
previous OCP registry. Each previous name refers to a registry in the same
resource group as its replacement. Both clusters’ image policies allow the
configured previous service and OCP hosts. The management policy also allows
the previous control-plane embargo host. [Management-cluster grants](../../dev-infrastructure/templates/mgmt-cluster.bicep#L204-L209) · [Service-cluster grants](../../dev-infrastructure/templates/svc-cluster.bicep#L437) · [Token-management grant](../../dev-infrastructure/templates/svc-cluster.bicep#L633-L643) · [Service policy](../../image-registry-policy/values-svc.yaml) · [Management policy](../../image-registry-policy/values-mgmt.yaml)

#### TriggerControlPlaneUpgrade

[Source](../../backend/pkg/controllers/cluster/version/trigger_control_plane_upgrade_controller.go) · [Registration](../../backend/pkg/controllers/cluster/registration.go#L463-L477) · **Trigger:** Cluster events and 1m primary resync. The registry starts 20 workers after cache sync, including the union informers.

This legacy controller maintains its cluster-scoped child Controller document. Its only event interest is the Cluster itself. The [cluster wrapper](../../backend/pkg/utils/controllerutils/cluster_watching_controller.go) skips a missing cached cluster. For an existing cluster, including one marked for deletion, the domain sync returns success unconditionally. The [status writer](../../backend/pkg/utils/controllerutils/util.go#L357-L367) sets Degraded=False (NoErrors), clearing any previous failure. The [wrapper’s persistence helper](../../backend/pkg/utils/controllerutils/util.go#L507-L529) creates the child if needed and replaces it on change. Status-write errors return to the queue. The [cluster degraded aggregator](#clusterdegradedaggregator) observes the child alongside its other sources. This path makes no Cluster Service call and does not change a version, a release image or an ARM operation.

#### ClusterClusterServiceUpdateDispatch

[Source](../../backend/pkg/controllers/cluster/update/cluster_cluster_service_update_dispatch_controller.go) · **Trigger:** Cluster and default ServiceProviderCluster; 1m resync, twenty workers, no union informers. Subscription interest does not attach subscription events; ManagementClusterContent events are filtered out.

Uses an explicit per-key 1m cooldown, then cached and live checks for a nondeleting cluster with nonempty Cluster Service ID. Requires a cached subscription with tenant ID and a live service-provider cluster; missing subscription/provider waits, malformed subscription state errors. Compares canonical desired configuration against a live Cluster Service GET and PATCHes differences. It does **not** read or persist recorded dispatch configuration/hash in Cosmos; the wrapper still maintains Controller status. A recognized 400 response for a non-updatable cluster defers to another sync; other errors retry. Configuration PATCH passes a nil version substitute to the common builder. Its update branch omits the immutable version ID. HostedCluster image management reconciles version intent separately.

The [cluster GET](../../internal/ocm/client.go#L205-L219) returns the SDK cluster
with its [embedded autoscaler configuration](../../vendor/github.com/openshift-online/ocm-api-model/clientapi/arohcp/v1alpha1/cluster_type_json.go#L772-L775).
The [dispatch projection](../../internal/ocm/cluster_update_dispatch_config.go#L425-L449)
reads the node limit, pod grace period, node provision time and pod priority
threshold from that response. Omitted settings project to zero. This includes
all four settings when the autoscaler is absent or contains only a link. The
adapter makes no follow-up autoscaler request. An invalid nonempty provision
duration fails comparison before PATCH. On drift, the [cluster PATCH builder](../../internal/ocm/cluster_update_dispatch_config.go#L627-L632)
nests the desired autoscaler settings in the cluster payload. The [dispatcher](../../backend/pkg/controllers/cluster/update/cluster_cluster_service_update_dispatch_controller.go#L189-L240)
uses the error returned by the PATCH and discards its returned cluster.

The projection also covers drain minutes, authorized CIDRs, ordered image mirrors, experimental availability/size/CPO image, provider size override, KMS active-key version and pull identity. Canonical JSON sorts object keys, not arrays. CS drain values not in minutes project to zero; absent/non-allow-list CIDRs project to nil. Payload construction preserves unrelated CS properties but adds/removes dispatch-owned feature keys. Removing a previously configured pull identity sends an empty string. Create-only immutable fields (including version, placement shard, network and operator identities) are not sent by this update projection. Projection equality is not full CS resource equality or operation completion.

The internal cooldown is stamped before reads and applies even to changed events or retries; it does not install a delayed requeue when closed. One 15s context covers the CS GET and any [PATCH](../../internal/ocm/client.go#L384-L402). Payload serialization for logging can also fail before PATCH. The recognized non-updatable response requires typed OCM HTTP400 plus all three case-sensitive reason substrings (`Cluster`, `is in state`, `can't update`); it returns nil and waits for another event/resync rather than recording successful propagation. A missing response body returns an error even if CS applied the PATCH.

#### DesiredControlPlaneSize

[Source](../../backend/pkg/controllers/cluster/properties/desired_control_plane_size_sync.go) · **Trigger:** Cluster and ServiceProviderCluster; 5m.

An observation-only domain controller: it never PATCHes Cluster Service. Runs when cached provider `Spec.DesiredHostedClusterControlPlaneSize` differs from `Status.DesiredHostedClusterControlPlaneSize`, including set-to-unset, and a cached cluster has nonempty ClusterServiceID. Live-GETs Cluster Service and waits until its size-override property's presence and value match [the effective conversion](../../internal/ocm/convert.go): lowercased nonnil provider override takes precedence, otherwise experimental Minimal yields `e2e_minimal`, otherwise the property must be absent. Update dispatch performs the mutation. Once confirmed, mirrors the original provider Spec pointer value into Status, not the merged/lowercased CS value. No deletion guard; ETag conflicts defer. When Spec and Status already agree, it does not check CS drift or changes solely to the experimental setting.

#### BackupSchedule

[Source](../../backend/pkg/controllers/cluster/backups/schedule_controller.go) · **Trigger:** Cluster, default service-provider cluster and cluster-scoped ApplyDesire/ReadDesire events through the shared wrapper; 5m primary Cluster resync, zero secondary resync, no additional ApplyDesire subscription.

Uses `ServiceProviderCluster.Spec.BackupScheduleState`, placement and namespaces to publish schedule ApplyDesires and companion ReadDesires. It handles pause and deletion. Kube-applier updates the Kubernetes Schedule and [writes the observation](../../kube-applier/pkg/controllers/read_desire_kubernetes/controller.go#L329-L346) to the ReadDesire. Each Schedule's `spec.paused` comes from three levers, resolved by [`BackupConfig.SchedulePaused`](../../backend/pkg/controllers/cluster/backups/config.go) as `clusterState == Disabled || (globalState == Disabled && override != Enabled)`: the per-cluster admin API pause `ServiceProviderCluster.Spec.BackupScheduleState` always wins, the deployment-wide `--backup-schedule-state` pauses everything below it, and the experimental `Cluster.ServiceProviderProperties.ExperimentalFeatures.BackupScheduleOverride` lifts only the deployment-wide pause for a single cluster. Default retention is two days for six-hourly backups, 30 days for daily backups and 90 days for weekly backups; [configuration](../../backend/pkg/controllers/cluster/backups/config.go) also supports a short-retention mode. ApplyDesire and companion ReadDesire names are deterministic rather than random; repeated reconciliation reuses the same identities. Companion ReadDesires carry the observed Kubernetes status; desired pause state does not establish backup completion.

Live reconciliation also requires a nondeleting Cluster with a nonempty
`ServiceProviderProperties.BillingDocumentCosmosID` and resource ID, observed
management-cluster placement, and both HostedCluster and control-plane namespaces
([shared gates](../../backend/pkg/controllers/cluster/backups/backup_controller_utils.go)).
It ensures each companion ReadDesire before its ApplyDesire, without waiting for
the Schedule to become ready or writing backup completion onto ServiceProviderCluster.
For versioned customer-managed KMS, the template fingerprint comes from the cached
HostedCluster's active key; this lookup does not require a successful ReadDesire
condition. Missing active key version leaves that annotation empty.

Stale schedules and cluster deletion use
[`EnsureApplyDesireRemoved`](../../backend/pkg/kubeapplierhelpers/desire_deletion.go):
convert the ApplyDesire to `Delete`, clear its SSA payload/conditions, wait for
`SuccessfullyDeleted=True`, then remove the document. This requests deletion of
the Kubernetes Schedule, unlike purging an on-demand Backup's desire. Live stale
ReadDesires are removed only after their corresponding ApplyDesire disappears.
The cluster-deletion path needs placement but bypasses the live billing/namespace
gates; it processes one tagged ApplyDesire per pass, then one tagged ReadDesire
per pass once no schedule ApplyDesires remain. Events/resync drive these passes;
the helpers' stop-pass booleans do not schedule a dedicated delayed retry.

#### KeyRotationBackup

[Source](../../backend/pkg/controllers/cluster/backups/key_rotation_controller.go) · **Trigger:** Cluster, default service-provider cluster and cluster-scoped ApplyDesire/ReadDesire events through the shared wrapper; 5m primary Cluster resync, zero secondary resync, no additional ApplyDesire subscription.

Observes encryption-key rotation and creates an on-demand Velero Backup ApplyDesire/ReadDesire for the post-rotation key fingerprint, then records the outcome and retires its desires. Purging an ApplyDesire leaves the Kubernetes Backup in place. Starting a *new* backup for a not-yet-recorded rotation uses the same `BackupConfig.SchedulePaused` decision as BackupSchedule: the per-cluster admin pause always wins, while `ExperimentalFeatures.BackupScheduleOverride=Enabled` lifts only the fleet-wide pause. Without a backup config, only the per-cluster pause applies. A rotation observed while paused with no ApplyDesire yet is recorded as skipped (never retried after resume, only a later rotation is eligible), while an ApplyDesire already in flight is never abandoned once pause takes effect. During cluster deletion, directly purges its desires without deleting Backup CRs; [BackupCleanup](#backupcleanup) may request earlier deletion after the HostedCluster disappears.

The same [live prerequisites](../../backend/pkg/controllers/cluster/backups/backup_controller_utils.go)
as BackupSchedule apply, followed by versioned customer-managed KMS and a cached
HostedCluster. Rotation is complete only when encryption history is nonempty,
`Status.SecretEncryption.History[0].State=Completed`, and
`Status.SecretEncryption.TargetKey.Azure.KeyVersion` is empty. This read does not
require the HostedCluster ReadDesire's successful condition. A cluster created
directly with KMS and no migration history does not trigger this path.
The active vault/key/version supplies a SHA-256 fingerprint, not key material;
the deterministic Backup name is `<hosted-namespace>-keyrotation-<fingerprint>`.
New backups reuse the first configured schedule's TTL (two days in production,
one hour in testing); an absent configuration errors when creation is needed.

`Status.KeyRotationBackupFingerprint` records either a skipped paused rotation
or an observed Backup `Status.Phase=Completed`. The completion check decodes the
ReadDesire content without requiring its `Successful` condition; successful
observation alone is not backup completion. The provider replacement is
ETag-protected, with conflicts deferred. A later pass purges the recorded current
ApplyDesire without deleting the Backup CR; superseded rotation ApplyDesires are
also purged without requiring completion. Companion ReadDesires remain until
`Successful=True` with nil content proves the Backup is absent; the current one
additionally requires the fingerprint to be recorded. Live cleanup stops after
one mutation, while cluster deletion purges all tagged on-demand desires and
bypasses KMS/rotation gates. Velero handles TTL expiry and deletes the Backup and
its data. [BackupCleanup](#backupcleanup) can request earlier deletion through a
`DeleteBackupRequest`.

### Backend: fleet control-plane version rollout

These nine controllers are registered in the [cluster registry](../../backend/pkg/controllers/cluster/registration.go)
and run under [backend leader election](../../backend/pkg/app/backend.go),
replacing the removed per-cluster `ControlPlaneDesiredVersion` controller. Fleet
`ControlPlaneVersionRollout` documents are keyed by y-stream channel (for example,
`stable-4.21`) in the provider-namespace partition. Cluster requested versions,
service-provider desired versions, and externally observed active versions remain
separate. [Membership](../../backend/pkg/controllers/cluster/version/rollout/membership.go)
uses the cluster's channel group plus the desired minor, falling back to the oldest
completed active minor; it does not fall back to customer-requested versions.
All assignment writes use optimistic concurrency. Conflicts are logged before
waiting for an informer update, including conflicts reserving a rollout batch.
Seeding skips existing rollout documents without logging that steady-state case.
Per-cluster wrappers can persist
child Controller bookkeeping; the [per-rollout wrapper](../../backend/pkg/utils/controllerutils/control_plane_version_rollout_watching_controller.go)
writes no child Controller document. These controllers select versions in Cosmos. The image controller resolves the selected payloads, ClusterResources publishes the HostedCluster overlay, and kube-applier applies it. HyperShift reconciles the resulting HostedCluster. [Release-image selection and delivery](#hostedcluster-release-images)

Rollouts store `Spec.Version` as a `coreapi.VersionProfile`: canonical major.minor
`ID` and `ChannelGroup` (for example, `4.21` and `stable` for `stable-4.21`). Create
and [update validation](../../arohcp-cosmos-client/validation/validate_control_plane_version_rollout.go#L35) require the profile to match the channel name. Existing
assignment consumers continue parsing channel names. The status collector keys
reference counts by `Spec.Version`, and retirement reads that profile to compare
with the backend support floor. Prospective discovery and retirement are separate
controllers, not side effects of storage conversion.
Shared [Cosmos conversion](../../arohcp-cosmos-client/storage/cosmosstorageutils/convert_generic.go)
fills an absent/zero profile from a valid name before Get/List results reach
callers or informer caches. Reads alone do not persist it; ordinary rollout
replacements and [CosmosRolloutVersionMigration](#cosmosrolloutversionmigration) do.
Partial or mismatched profiles are not repaired by conversion.

The [effective target](../../backend/pkg/controllers/cluster/version/rollout/effective_exact_version.go)
is the Fleet rollout's pinned exact version while it is set and either its
threshold is absent, `Spec.BestExactVersion` is absent, or that stored best is **at or
below** the threshold. Otherwise assignment uses `Spec.BestExactVersion`. Best selection updates
that field independently. A stored best above the threshold leaves the
channel pin intact, so a later best-version regression can reactivate it.
A provider pin has a different release rule: the effective channel target
**at or above** the provider threshold permits release. Forced assignment
clears that provider pin on replacement. See the [target-selection cases](../../backend/pkg/controllers/cluster/version/rollout/effective_exact_version_test.go).

#### ControlPlaneVersionRolloutSeeding

[Source](../../backend/pkg/controllers/cluster/version/rollout/rollout_seeding_controller.go) · [Startup](../../backend/pkg/app/backend.go) · **Trigger:** Cluster and service-provider cluster informers; cluster key, 5m resync; no kube-applier watch.

Reads cached `CustomerProperties.Version.ID`/`ChannelGroup` and `ServiceProviderProperties.DeletionTimestamp`. Skips missing/deleting clusters, nightly channels, empty channel groups and unparseable requested versions. A nonempty unsupported channel group instead reaches canonical-name validation and errors when creating a missing rollout. Creates a missing Fleet rollout with `Spec.Version` populated and no best version or status for the requested minor, and also for `Spec.PinnedVersion.ExactVersion`'s minor when pinned. Requested-channel seeding happens before reading the provider, so it can succeed even if the later provider lookup or pin-channel create fails; the two creates are not transactional. Existing rollout documents are left unchanged; create conflicts count as another seeder winning. The rollout informer then enables best-version selection and status/assignment reconciliation. This requested/pinned-channel seeder has no backend-support-floor gate; prospective discovery is a separate controller.

#### ControlPlaneVersionCincinnatiSeeding

[Source](../../backend/pkg/controllers/cluster/version/rollout/cincinnati_seeding_controller.go) · [Startup](../../backend/pkg/controllers/cluster/registration.go) · **Trigger:** Rollout informer and an immediate discovery pass after rollout-cache sync, followed by a sliding 5m interval with 10% jitter; one worker and 5m rollout resync.

The [backend wiring](../../backend/cmd/root.go) supplies a shared
[GraphDataClient](../../internal/cincinnati/graph_data.go). Each discovery GET of
the public Cincinnati graph-data archive has a 1m HTTP/context deadline and
closes its idle connections. It parses gzip/tar entirely in memory, requiring
schema 1.0.0 or 1.1.0 and channel YAML, with 16 MiB compressed, 64 MiB expanded,
4 MiB per-entry and 10,000-entry bounds. Invalid paths, duplicates, unsupported
entry types, incomplete archives and malformed supported channels reject the
whole discovery result; unknown channel groups are ignored by the parser.
This is read-only discovery of minor/channel profiles, not selection of an
exact release or an API mutation in Cincinnati.

Validated profiles are normalized to major.minor, deduplicated and sorted before
queueing. Discovery and queued reconciliation both enforce the
[backend floor](../../arohcp-cosmos-client/api/coreapi/types_openshiftversion.go), currently
`4.20`, comparing major/minor rather than z-stream. A missing Fleet rollout is
created with `Spec.Version` and empty best/status; an existing rollout is never
replaced or reset, and Create conflict is accepted. Discovery errors log and
retry at the next interval; queued create/read errors use normal queue retries.
The rollout informer enables independent best selection, status and assignment.
The discovery goroutine belongs to this controller, not an extra census entry.

#### ControlPlaneVersionRolloutRetirement

[Source](../../backend/pkg/controllers/cluster/version/rollout/rollout_retirement_controller.go) · [Startup](../../backend/pkg/controllers/cluster/registration.go) · **Trigger:** Rollout informer; channel key, one worker and 5m resync.

Requires a nonzero `Spec.Version`, a false [backend-floor comparison](../../backend/pkg/controllers/cluster/version/rollout/config.go#L26-L35) and a published `Status.ReferencingClusterCount` of exactly zero. For valid versions the minor must be below the floor. An unparseable profile ID or floor also returns false, so a stored nonzero malformed profile can reach conditional deletion. Nil is unobserved, not zero. The controller does not scan clusters,
infer liveness from the five upgrade-count maps, or recompute references itself.
It calls Fleet `DeleteWithETag` with the cached rollout ETag: NotFound and already
soft-deleted resources are successful no-ops; precondition failure defers until
the watch supplies a newer rollout; other errors retry. This removes the active
catalog document by Cosmos soft deletion, not by deleting any cluster or upgrade
resource. Discovery cannot recreate below-floor channels, but the independent
requested/pinned-channel seeder can still create a needed one. A pin on the Fleet rollout itself contributes no cluster reference and does not prevent retirement. Seeding a replacement initializes the profile without restoring the retired pin. The ETag protects
the evaluated rollout, not an atomic snapshot of every Cluster/provider document.
See the [catalog lifecycle](#rollout-catalog-discovery-and-retirement) and the
[conditional-delete contract](#conditional-cosmos-soft-deletion).

#### ControlPlaneVersionBestVersionSelection

[Source](../../backend/pkg/controllers/cluster/version/rollout/best_version_controller.go) · [Startup](../../backend/pkg/app/backend.go) · **Trigger:** Rollout informer; channel key, 5m resync; no additional cooldown.

Requires an existing rollout. Reads its `Spec.BestExactVersion`, queries the update graph through the [Cincinnati selector](../../backend/pkg/controllers/cluster/version/rollout/cincinnati_selector.go), and combines the selectable version with the configured per-channel minimum. The graph request has a 30-second overall deadline, including retries and response-body reads; a timeout returns an error without changing the stored best version. Stable holds one z-stream back; other graph-backed channels take the latest. Selection uses recency; evaluating Cincinnati conditional-update risks is a follow-up. Nightly skips graph selection. A stored channel pin can still supply a target when its rollout exists. Writes only `Spec.BestExactVersion` when a non-nil different version is selected; no selectable version or an unchanged result produces no write. Assignment controllers resolve the graph best together with the channel pin; this write does not mean any cluster upgraded.

Production [configuration](../../backend/pkg/controllers/cluster/version/rollout/config.go) currently supplies an empty minimum-version map. Selection takes the greater of graph result and configured floor, not the greater of those and the previously stored best: a lower newly selected version can replace a higher old best. A selector error returns before the controller considers the floor. If the selector returns no graph version, a configured floor supplies the candidate. With neither input, the stored best stays unchanged. Writes use cached rollout ETags and defer conflicts. This controller sets a target, never a cluster's desired version directly.

The shared [graph helper](../../backend/pkg/controllers/controlplaneversion/cincinnati.go) requests `arch=multi` and the channel, sorts all graph nodes by descending SemVer, then [filters to the requested major.minor before applying the offset](../../backend/pkg/controllers/controlplaneversion/recency_based_control_plane_version_selection.go). Insufficient matching releases errors rather than falling back to an older minor. Edges and conditional risks are not evaluated. Fetch retries temporary transport failures, HTTP 5xx and body-read errors with five backoff steps; other non-200 statuses fail immediately.

#### ControlPlaneVersionStatusCollector

[Source](../../backend/pkg/controllers/cluster/version/rollout/status_collector_controller.go) · [Watch mapping](../../backend/pkg/controllers/cluster/version/rollout/status_collector_watches.go) · [Startup](../../backend/pkg/app/backend.go) · **Trigger:** Rollout informer, 5m resync; cluster/service-provider handlers also request 5m resync and enqueue dependencies on adds, deletes and both sides of every update, including unchanged notifications.

Requires an existing rollout and successful cached lists of all Clusters and
ServiceProviderClusters. The [reference collector](../../backend/pkg/controllers/cluster/version/rollout/rollout_references.go)
counts unique case-normalized parent cluster IDs per minor/channel using requested
versions, experimental exact overrides, Cluster status active versions, provider
desired versions, provider active versions and SRE pin `ExactVersion`. Deleting
clusters still count. Each provider requires a resolvable parent channel group;
missing identity/parent/group or malformed referenced versions fails the scan
without changing any prior rollout status. `UntilExactVersion` is not a separate
reference: pin release consults the selection in the pin's ExactVersion channel.
Successful collection writes `Status.ReferencingClusterCount`, including explicit
zero; nil means no published inventory. Retirement consumes this field only.

Separately, [upgrade membership](../../backend/pkg/controllers/cluster/version/rollout/membership.go)
excludes missing/deleting parent clusters and selects the desired minor, falling
back to the oldest completed active minor, with the parent's channel group.
The five maps remain `ClusterCountByDesiredExactVersion`,
`MismatchedClusterCountByDesiredExactVersion`,
`FailedClusterCountByDesiredExactVersion`, `ClusterCountByAchievedExactVersion`
and `SuccessfulClusterCountByAchievedExactVersion`. Only Completed history counts
as achieved; success requires its nonzero transition time older than 1h, while
a mismatch fails after its desired transition time exceeds the minor's maximum
duration (2h by default). Equality with those thresholds does not qualify. These
are accounting states, not ARM provisioning-state writes or live health checks.

[Reference watches](../../backend/pkg/controllers/cluster/version/rollout/rollout_reference_watches.go)
enqueue known dependencies from both sides of Cluster/provider updates, adds,
deletes/tombstones and unchanged resync notifications, using the cached counterpart
to resolve the parent/channel. They preserve known dependencies even when another
reference cannot be resolved; errors log and informer resync retries. They do not
filter unrelated updates or enumerate all channels as the previous membership
watch did. Queueing is ordinary Enqueue, not a retry increment.

One cached-ETag Fleet replacement publishes the reference count and all five maps,
normalizing empty maps to nil and suppressing unchanged writes. Conflicts defer;
list/reference errors preserve the entire prior status for queue retry. Input
caches are not a cross-document transaction. The last Completed entry with a version can still count at the old base
during a forward upgrade. When the desired version equals that Completed base
and **any** Partial entry remains in active history, the shared counter records
the desired version as mismatched, suppresses achieved and successful, and
applies the usual mismatch timeout. Once the Partial is gone, achieved can
count immediately and successful still requires the readiness age. The
[rollback cases](../../backend/pkg/controllers/cluster/version/rollout/status_collector_controller_test.go)
also cover a Partial at a different version from the desired rollback.
Events and resync revisit the age gates.

#### InitialNormalClusterDesiredVersion

[Source](../../backend/pkg/controllers/cluster/version/rollout/initial_normal_desired_version_controller.go) · [Startup](../../backend/pkg/app/backend.go) · **Trigger:** Cluster and service-provider cluster informers; cluster key, 1m resync; missing rollout/effective target retries after 10s.

Requires a provider document with nil `Spec.ControlPlaneVersion.DesiredVersion` or a missing/zero `DesiredVersionLastTransitionTime`. An existing desired version only receives a timestamp backfill, including for pinned clusters. New assignment excludes per-cluster provider pins and experimental exact versions, derives a requested channel from cached cluster `Version.ID`/`ChannelGroup`, and uses the rollout's effective target, including an active channel pin before a best version has been stored. Writes desired version and transition time without canary/rolling gates or rollout-condition writes. Initial desired state enables cluster creation; external convergence is checked separately. Empty channel groups or unparseable requested versions return errors during new assignment.

There is no domain deletion guard. Timestamp backfill precedes the syncer's own Cluster lookup, although the shared cluster wrapper skips invocation on a cached Cluster NotFound. New assignment reads the cached Cluster again but does not check its deletion timestamp. It trusts the rollout's effective target without independently validating its minor or node-pool skew. The channel helper only requires a nonempty group and a tolerantly parseable version; unsupported groups can therefore wait on a nonexistent rollout rather than immediately erroring. Replacements use the cached provider ETag and defer conflicts. This controller has no direct rollout-informer subscription; its declared rollout interest does not replace the 1m resync and explicit 10s missing-target retries.

#### MinorUpgradeNormalClusterDesiredVersion

[Source](../../backend/pkg/controllers/cluster/version/rollout/minor_upgrade_normal_desired_version_controller.go) · [Startup](../../backend/pkg/app/backend.go) · **Trigger:** Cluster and service-provider cluster informers; cluster key, 1m resync; missing rollout/effective target retries after 10s.

Requires cached cluster/provider documents, no per-cluster provider pin or experimental exact version, and a non-nil desired version whose major/minor differs from parsed customer `Version.ID`. Resolves the requested `Version.ChannelGroup`/minor rollout and writes its non-nil effective target plus `DesiredVersionLastTransitionTime`. Patch-only changes do not trigger assignment. Empty channel groups or unparseable requested versions return errors before the NeedsWork check; unsupported nonempty groups can instead wait for a missing rollout. This selection bypasses progressive gates and leaves rollout conditions alone; release-image management and operation completion observe the new provider target.

Before assigning a minor-upgrade target, checks every cached node pool’s requested and observed active versions using the shared admission skew rules. Deleting pools remain inputs until they leave the inventory. Missing provider state or incompatible versions return an error without changing the desired version.

No domain deletion guard or independent forward-only version check is applied. A channel-only change with the same requested major/minor does not trigger this controller. NodePool and ServiceProviderNodePool descendant events explicitly enqueue the parent cluster. The [skew helper](../../internal/admission/utils.go) aggregates errors for requested versions and lowest/highest observed versions: within one major it limits how far the control plane is ahead, but does not reject a node pool ahead of the target; cross-major combinations use the explicit allowlist. The backend requires every pool's provider record before invoking that helper. Empty observed lists add no constraint; malformed nil version pointers are not universally guarded by the extrema helper. Assignment uses a cached provider replacement with conflict deferral, not an atomic snapshot of all skew inputs.

#### ZStreamProgressiveDesiredVersionRollout

The rollout informer resyncs channel keys every five minutes. Two additional handlers have zero periodic resync. The key combines a nonempty channel group with the major and minor of the requested version. A Cluster add queues its valid key. An update queues the new key when it becomes valid or changes, so a patch-version change alone leaves the queue untouched. A ServiceProviderCluster add or update with nil desired version resolves the parent from the Cluster cache and queues its valid channel. If the parent lookup fails, a later Cluster event or rollout resync can wake the controller. Both handlers use ordinary queue insertion for eligible events. [Channel key](../../backend/pkg/controllers/cluster/version/rollout/rollout_seeding_controller.go#L147-L158) · [Queue insertion](../../internal/controllerutils/generic_watching_controller.go#L108-L114) · [Constructor and watch installation](../../backend/pkg/controllers/cluster/version/rollout/zstream_progressive_desired_version_rollout_controller.go#L83-L111) · [Event predicates and queue key](../../backend/pkg/controllers/cluster/version/rollout/zstream_progressive_desired_version_rollout_watches.go#L32-L92) · [Registration](../../backend/pkg/controllers/cluster/registration.go#L1419)

Requires an existing rollout; an absent effective target yields the NoBestVersion condition outcome rather than assignments. Requeues for the remainder of the persisted 60s `Status.LastAssignmentTime` cooldown, before recalculating membership or conditions. Reads cached membership and recomputes progress counts and eligibility from the same provider snapshot, rather than trusting delayed status-collector aggregates. Missing or deleting backing clusters are excluded from both counts and candidates. Candidates require a non-nil desired version below the effective target, or above it when an active channel pin authorizes [z-stream rollback](../../backend/pkg/controllers/cluster/version/rollout/zstream_progressive_desired_version_rollout_controller_test.go#L378); initial assignment exclusively owns nil desired versions, including clusters with active history in another minor. Candidates must have no held provider pin; a provider with a release threshold is eligible once the effective target reaches the provider's `Spec.PinnedVersion.UntilExactVersion`. Experimental exact-version and `ZStreamUpdatePolicy=Immediate` clusters belong to forced assignment and are excluded from assignment, but remain in membership/counts. No eligible clusters means no assignments, not proof of external convergence.

[Policy](../../backend/pkg/controllers/cluster/version/rollout/config.go) stops normal assignment when failures exceed `max(2, 5% of clusters desiring the effective target)`. Canary selection fills `ceil(6% of channel members) + 2` slots, then waits for `ceil(6%)` successful clusters. Rolling selection fills a `ceil(12%)` window, freeing slots as clusters become successful. Before assigning a random bounded batch, reserves `Status.LastAssignmentTime` with an ETag-guarded Fleet write; conflicts stop the batch. Selected provider documents receive the effective target and the current desired-version transition time. Writes rollout `Status.Conditions[Progressing]`/`[Degraded]`; partial assignment errors are collected and reported as degraded. It never persists the temporary decision-count maps. Actual upgrade progress returns through active-version observation.

The failure-budget check precedes the no-candidate Stable outcome. Canary occupancy is `mismatched[target] + achieved[target]`; rolling occupancy is `max(0, occupancy - successful[target])`, with the selection count capped by eligible candidates. Reservation, individual provider assignments and condition persistence are separate writes: a reserved batch consumes its cooldown even if every provider conflicts or errors. Provider ETag conflicts are treated as deferred no-ops, not AssignmentFailed errors; other assignment errors are joined while remaining candidates continue. Assignment updates desired version/time but does not clear a released pin (the forced controller owns clearing it), reread cluster deletion/override state, or independently validate the effective target's minor. Cached provider ETags protect provider changes, not concurrent Cluster changes.

Progressing is True for Canary/Rolling/Progressing decisions; a failure-budget outcome sets Degraded=True, while Stable/NoBestVersion set both False. Non-conflict assignment errors override Degraded's reason to AssignmentFailed; condition-write conflicts defer and do not undo prior assignments. These conditions describe the decision, not verified external convergence or how many writes succeeded. The extra candidate watches have no deletion handlers and do not react to initialized-provider progress or cluster override/deletion-only updates; status-collector rollout writes and periodic resync provide additional triggers. The per-rollout wrapper writes no child Controller status document.

#### ForcedClusterDesiredVersion

[Source](../../backend/pkg/controllers/cluster/version/rollout/forced_desired_version_controller.go) · [Startup](../../backend/pkg/app/backend.go) · **Trigger:** Cluster and service-provider cluster events; cluster key, 1m resync.

Requires cached cluster/provider documents and an SRE `Spec.PinnedVersion.ExactVersion` or experimental `ServiceProviderProperties.ExperimentalFeatures.ControlPlaneExactVersion` or `ZStreamUpdatePolicy=Immediate`. Precedence is SRE pin, then exact override, then Immediate. A provider pin holds its exact version until its channel's effective target reaches `UntilExactVersion`, then adopts that target and clears `Spec.PinnedVersion`. An absent provider threshold or effective target keeps the provider pin. Unpinned experimental exact versions hold indefinitely and need no rollout lookup. Writes `Spec.ControlPlaneVersion.DesiredVersion` and its transition time on changes, independently of normal rollout gates; no change means no provider write. Immediate uses the effective target on the desired minor. Both versions must exist and differ on the same release line. A lower target is eligible only while a channel pin is active. It bypasses canary, rolling-window, failure-budget and batch-cooldown gates so production e2e automatic z-stream upgrade tests do not depend on fleet progress. Initial assignment and changes of minor retain their existing owners. Release-image management observes the desired target; this controller does not claim upgrade completion.

Provider pins and experimental exact overrides are assigned without a local rollback/skew check, even on deleting clusters; admission is a separate boundary. Pin lookup uses the pinned minor and current cluster channel group; missing rollout still permits holding the pin, while other lookup errors prevent assignment. Releasing a provider pin adopts the effective target and clears the entire provider pin in one replacement even if desired already equals that target; a remaining experimental exact override can take effect on a subsequent reconciliation. Equal desired state without pin release does not backfill a missing timestamp here (initial assignment owns that repair). Cached ETag conflicts defer.

The shared wrapper attaches management-cluster-content and union desire handlers, but this controller's [interesting-resource filter](../../internal/controllerutils/generic_watching_controller.go) rejects those original event types before parent-key mapping. Union cache readiness is still a startup prerequisite. Declaring rollout interest does not subscribe to the Fleet rollout informer: a changed effective target is picked up on the next accepted cluster/provider event or periodic resync, not by a direct rollout notification.

### Backend: cluster deletion and operations

#### ClusterClusterServiceDeleteDispatch

[Source](../../backend/pkg/controllers/cluster/deletion/cluster_cluster_service_delete_dispatch_controller.go) · **Trigger:** Cluster; 1m.

Requires deletion intent and no dispatch timestamp, checked in cache and live. When no confirmed CS ID exists but a nonempty pending ID is persisted, first promotes the pending ID to the deletion target, clears the pending field and returns. This recovers CS creates whose response or subsequent Cosmos ID write was lost. The following reconciliation calls Cluster Service DELETE and stamps `ClusterServiceDeletionTimestamp` independently of ClusterResources teardown; the normal ID clearer then requires CS absence. A nil/empty ID without a pending target, or external 404, waits until 120s from this process's first observation of deletion to cover creation races, not from the stored timestamp. Other DELETE errors prevent stamping. The timer is removed after successful stamping; stamping conflicts defer, while pending-ID recovery write errors are returned.

#### ClusterDeletionClusterServiceIDClearer

[Source](../../backend/pkg/controllers/cluster/deletion/cluster_cluster_service_id_clearer.go) · **Trigger:** Cluster; 1m.

Requires both deletion timestamps and a nonempty Cluster Service ID, checked in cache and live. Polls `GetClusterStatus`; only a 404 clears `ServiceProviderProperties.ClusterServiceID`. Existing status waits, other errors retry, and ETag conflicts defer. An empty-but-nonnil ID without a recoverable pending target is not normalized here: dispatch may stamp it after the grace period, but downstream nil-only cleanup gates remain unsatisfied.

#### ClusterChildResourcesCleanupController

Provider deletion also waits until **both** `AzureResources` and `PendingAzureResources` are empty for every data-plane federation assignment. The [gate](../../backend/pkg/controllers/cluster/deletion/cluster_child_resources_cleanup_controller.go#L317) skips nil entries and does not require the map itself to be empty. Tolerated executor cleanup outcomes can clear tracking without proving physical Azure credential absence; existing cleanup conjunctions remain required.

[Source](../../backend/pkg/controllers/cluster/deletion/cluster_child_resources_cleanup_controller.go) · **Trigger:** Cluster and default ServiceProviderCluster, cluster-scoped ManagementClusterContent and all cluster-scoped ApplyDesire/ReadDesire events. Explicit child-informer handlers also enqueue the parent for node pools, external auth, credential requests and revocations, including removals. Only the primary Cluster informer has a 1m resync; secondary and child handlers use zero resync.

Requires both deletion timestamps and a **nil** Cluster Service ID, checked in cache and live. Live lists must show node pools, external auth, credential requests and revocations gone before any cluster-scoped cleanup. Leaves controller-tagged ApplyDesires to their owners, ClusterResources-owned ReadDesires to paired cleanup, and backup-schedule-prefixed desires to BackupSchedule; removes other eligible directly cluster-scoped intents. Recursive Resources cleanup excludes cluster Controller documents and the entire node-pool, external-auth and credential subtrees, whose own pipelines own deletion. Missing resource IDs and iterator errors stop cleanup.

The provider-document gate requires both confirmed/pending managed-resource-group references cleared, the entire KAS and ingress certificate fields nil, and no confirmed or pending data-plane OIDC federated-credential IDs. Tracked deny assignments deliberately do not block: they disappear with the managed resource group and their controller does not clear the references on deletion. Cluster-scoped kube-applier documents also block **when actual placement and a client are available**; missing provider/actual placement or an unregistered management cluster skips desire cleanup, and missing placement or a nil client without an error permits the provider's desire gate. Client-resolution errors stop cleanup and block this gate; they are not evidence of an absent container. The nil-client fallback does not certify external deletion. The final cluster controller waits while the client is nil if its cached provider still supplies placement and returns client-resolution errors.

The cleanup pass also lists directly cluster-scoped DeploymentStackDesires in
AzureResources and deletes their Cosmos records. It retains the named mock-FPA
role-assignment desire while a live provider has either confirmed or pending MRG
references. Missing provider means that gate passes; lookup errors stop cleanup.
This is bookkeeping retirement using generic Cosmos deletion, not an Azure stack
DELETE. The cluster wrapper does not attach an AzureResources informer here;
its declared stack interest alone adds no event source, so periodic reconciliation
and existing resource events provide progress.

#### ClusterDeletionController

[Source](../../backend/pkg/controllers/cluster/deletion/cluster_deletion_controller.go) · **Trigger:** Cluster and default ServiceProviderCluster, cluster-scoped ManagementClusterContent and all cluster-scoped ApplyDesire events; ReadDesire events are filtered out. Explicit child-informer handlers also enqueue the parent for node pools, external auth, credential requests and revocations, including removals. Only the primary Cluster informer has a 1m resync; secondary and child handlers use zero resync.

Requires both deletion timestamps and nil Cluster Service ID in cache and live. Explicitly checks the live provider for nil KAS/ingress certificate fields; absent provider passes that check. Requires no live node-pool, external-auth, credential-request or revocation documents, and no other recursive Resources children except cluster Controller documents and those four excluded child subtrees. Checks all cluster-scoped ApplyDesires using cached provider placement: missing cached provider/placement bypasses, known placement with no client waits. ReadDesires are not independently checked here.

The initial provider-cache lookup error is not propagated: its returned provider pointer controls the ApplyDesire gate, so a nil result bypasses that gate even when the lookup errored. The later live provider read still returns errors rather than treating them as absence.

Before deleting the cluster document, [MarkBillingDocumentDeleted](../../backend/pkg/utils/controllerutils/cosmos.go) sets billing `DeletionTime` from the deletion controller’s clock for this pass. [PatchByClusterID](../../arohcp-cosmos-client/storage/billingcosmosstorage/crud_billing.go) queries the subscription partition case-insensitively for matching resource IDs with absent or null deletion time and patches **all** active matches, sequentially without ETag preconditions or a cross-container transaction. Each patch has a server-side absent/null `deletionTime` condition, so an already-recorded cutoff is never overwritten. A per-record 404 is skipped; a 412 or another patch error is returned and stops this pass. Retry queries active records again, excluding already-closed records. No matches produces NotFound, which MarkBillingDocumentDeleted treats as success; partial work can be retried. The controller logs and proceeds on `ErrAmbiguousResult` (although this current helper patches duplicates rather than producing that error); other billing errors prevent cluster deletion.

The linked [operation monitor](#operationclusterdelete) subsequently reads the saved cutoff. The deletion controller owns the normal billing write.

Final cluster deletion additionally performs an untyped recursive live scan of
AzureResources under the cluster. Any remaining document blocks, regardless of
its resource type, except node-pool, external-auth and credential-request/revocation
subtrees owned by their own deletion pipelines. This gate observes Cosmos absence,
not Azure absence, and runs before billing cutoff and cluster-document deletion.

#### OperationClusterCreate

The [federation completion check](../../backend/pkg/controllers/cluster/operations/operation_cluster_create_checks.go) requires every desired operator's current assignment to satisfy the [last-ensured identity predicate](../../arohcp-cosmos-client/apihelpers/coreapihelpers/dataplane_oidc_federation.go). Missing/unensured/draining assignments remain Provisioning. This is one conjunct of create completion, not a new gate on OperationClusterUpdate or a live Azure health probe.

The TLS certificate check contributes Provisioning until both KAS and ingress certificates have non-nil `AzureReference` pointers, and Succeeded once both are set. It does not validate the reference URL, certificate name, or pending-reference state. Like role assignments, this check participates in the overall operation-state aggregation; other checks can still prevent CREATE completion.

The `clusterCreateDefaultIngressCertificateCheck` calculator (source-labelled `defaultIngressServingCertificate`) observes a separate initial-delivery milestone for the same certificate. It reads the ingress wildcard certificate's `SecretSync` through its cluster-scoped `ReadDesire` ([`GetCachedIngressSecretSyncForCluster`](../../backend/pkg/kubeapplierhelpers/ingress_secret_sync.go), name `IngressSecretSyncDesireName`, written by [IngressCertificate](#ingresscertificate)). It contributes Provisioning until the ReadDesire has `Successful=True`, decodes to a nonnil SecretSync, and that object has nonzero `Status.LastSuccessfulSyncTime`; then it contributes Succeeded. Missing content, an unsuccessful observation, or an absent/zero timestamp remains pending; lookup/decode errors retry reconciliation. A prior successful-sync timestamp still satisfies this milestone when `SecretUpdated` is missing, Unknown or False after a later failure. Neither `SecretCreated=True` nor `SecretUpdated=True` substitutes for the timestamp. Conditions are diagnostic only and are not copied into the operation-facing message. This is not proof of current Secret health or continued renewal; the separate HostedCluster synchronization gate and other create checks remain required. The [source tests](../../backend/pkg/controllers/cluster/operations/operation_cluster_create_test.go) cover first-sync failure, later failure after success, missing/Unknown conditions and unsuccessful ReadDesire observation.

[Source](../../backend/pkg/controllers/cluster/operations/operation_cluster_create.go) · **Trigger:** Active operation; 10s.

Requires a cached nonterminal Create operation and cached nondeleting cluster whose active-operation ID matches `OperationID.Name`; missing resources or a mismatched operation defer without evaluating deadlines. A missing Cluster Service ID does not stop evaluation: that subcheck contributes Provisioning. The [shared deadline helper](#operation-deadlines-and-ownership) retains partial observations and converts pending work or observation errors strictly past the overall create deadline to failure. Fully observed terminal outcomes win, including the placement-specific terminal failure at exact deadline equality.

Combines cluster validations, selected placement, Cluster Service state, mirrored HostedCluster readiness/version, API endpoint, serving CA, confirmed role assignments (nonempty confirmed list, none pending), and the two TLS-certificate-related checks above. Independently of the version-dependent availability/history checks, the HostedCluster must report `Status.Conditions[IngressDefaultCertificateSynced]=True`. A missing, False or Unknown condition remains Provisioning; its reason/message feeds the pending explanation. This observes HyperShift synchronization into the control-plane namespace, not merely SecretSync delivery into the HostedCluster namespace. Placement is checked even before a Cluster Service ID exists. With placement unresolved, the calculator returns Provisioning if the Cluster is absent from cache or its create deadline is missing or still in the future. At or after the cached deadline, it contributes Failed with `AROHCPCapacityHeavyUse` for an explicit `CapacityAvailable=False`. Every other unresolved case contributes `InternalServerError`. [Placement check](../../backend/pkg/controllers/cluster/operations/operation_cluster_create_checks.go#L261-L298) The monitor aggregates all ten observations before applying the [shared deadline rules](#operation-deadlines-and-ownership). Assigned `Spec.ManagementClusterResourceID` satisfies this check despite a stale condition; other completion checks still apply.

The [validation check](../../backend/pkg/controllers/cluster/operations/operation_cluster_validation.go) reads `ServiceProviderCluster.Status.Validations`. All recorded conditions True (or no recorded conditions) contributes Succeeded; any non-True condition contributes Provisioning with a sorted message containing its name, reason and message. Every non-True condition, including Unknown, sets `InvalidResource`; the check contributes Failed when at least one such condition has a nonzero `LastTransitionTime` at least ten minutes old and the operation's nonzero `StartTime` is also at least ten minutes old. A zero or future timestamp does not satisfy its age check; missing timestamps do not start a synthetic timer, while future timestamps must first age past the same ten-minute threshold. There is no separate validation-probe freshness gate; a suppressed Unknown result does not refresh or replace the previously stored Failed condition. Recovery resets the timer through the condition transition time. These results participate in the normal worst-state selection alongside other Provisioning sources, including their messages and error codes.

The HostedCluster check requires a successful ReadDesire with decodable, nonempty content and an endpoint with nonempty host and nonzero port. [`clusterCreateHostedClusterCheck`](../../backend/pkg/controllers/cluster/operations/operation_cluster_create_checks.go#L77) applies `Available=True` and at least one `CompletedUpdate` history entry only when some parseable history version meets `minVersionsWithValidSuccessCondition`: 4.20.15, 4.21.1 or 4.22.0 in those respective release lines; a parseable version in any unlisted release line also enables the checks. That qualifying entry need not itself be completed. With no qualifying version (including empty/unparseable history or only older versions in the listed lines), those two readiness checks are skipped, not the endpoint checks. Ingress delivery separately requires a successful ReadDesire, a present SecretSync and nonzero `Status.LastSuccessfulSyncTime`; later condition failures do not undo that initial milestone. Its internal condition diagnostics are logged, not exposed on the operation.

For the matching nonterminal operation, writes status/error/transition time and ARM provisioning state, clears the active-operation reference on terminal state, and attempts terminal notification when a callback and URI are present. Structured errors supplied as `OperationState.Error` are preserved (multiple such failures retain their original errors in `Details`, with the worst code at the top level); the Cluster Service adapter passes only the converted code/message, not its structured `Details`. Internal placement diagnostics are not copied into the capacity error. Pending HostedCluster version diagnostics describe incomplete history entries and their elapsed time.

#### OperationClusterUpdate

[Source](../../backend/pkg/controllers/cluster/operations/operation_cluster_update.go) · **Trigger:** Active operation; 10s.

Checks the resolved provider desired version against the customer request, rejects incompatible SRE/exact overrides, and waits up to 129s from first observed mismatch for assignment (tracked in memory per operation). When a forced version is set (SRE `Spec.PinnedVersion.ExactVersion`, else `ServiceProviderProperties.ExperimentalFeatures.ControlPlaneExactVersion`), the resolved version must equal it exactly, not merely share its release line, because `Version.ID` only ever carries `MAJOR.MINOR`; otherwise `Version.ID`'s major/minor is compared. It no longer reads or creates status for the removed per-cluster `ControlPlaneDesiredVersion` controller. Combines Cluster Service state/spec, mirrored HostedCluster configuration, autoscaler component readiness, and the same cluster validation check and ten-minute failure grace period as [OperationClusterCreate](#operationclustercreate). Requires a matching active operation and a nondeleting cluster. Missing/empty Cluster Service ID contributes Updating, not an early return; provider/CS observation errors are collected for deadline handling. Writes operation status/error/transition time and ARM provisioning state, clears the active-operation reference on terminal state, and attempts terminal notification when a callback and URI are present.

The [state-calculation helpers](../../backend/pkg/controllers/cluster/operations/operation_cluster_update_state_calculation.go) check HostedCluster authorized CIDRs, availability policies, size/operator-image annotations, autoscaling, image mirrors, KMS active-key version and registry pull identity. They do **not** check HostedCluster status/readiness or installed-version completion; the version-resolution check confirms assignment, not rollout. For a populated list, the HostedCluster observation must include every customer prefix and may include platform prefixes. The Cluster Service check requires the desired allow mode and the customer CIDRs in their requested order. Cluster Service also supplies node-drain timeout and registry identity comparisons. Image-mirror checks permit extra platform-managed sources; encryption checks support customer-managed KMS only. HostedCluster and autoscaler helpers can consume retained mirror content without requiring the ReadDesire's latest `Successful=True`.

The HostedCluster CIDR subset allowance applies only to a nonnil requested list.
A nil `AuthorizedCIDRs` means allow all and instead requires no observed
HostedCluster CIDRs; the separate CS check requires `allow_all` with no CIDRs.

[`clusterUpdateAutoscalerCheck`](../../backend/pkg/controllers/cluster/operations/operation_cluster_update_checks.go#L301) waits for reported active control-plane versions. If their lowest major/minor is below 4.20, it skips the component check; otherwise the mirrored cluster-autoscaler `ControlPlaneComponent` must have both `Available=True` and `RolloutComplete=True`. This includes 4.20 prereleases. The operation does not directly read `TriggerControlPlaneUpgrade` controller failure status.

Assignment timeout is strictly **more than 129s** and reports `InternalServerError`; an incompatible forced release line instead fails immediately with `InvalidRequestContent`. Both are terminal results before the overall deadline conversion. The encryption comparison checks the active key's **version**, not equality of the whole key identity/configuration. Registry identity comparisons are case-insensitive. Cluster Service's absent or non-minute drain period is interpreted as zero, unlike the node-pool fallback which remains unset. These are operation-completion checks, not a claim of full dispatch-projection equality.

The [shared deadline helper](#operation-deadlines-and-ownership) applies `ServiceProviderProperties.UpdateOperationCompletionDeadline` after collecting observations. Fully observed terminal outcomes win; pending work or observation errors strictly after expiry become Failed with safe, source-labelled reasons. Before expiry (including equality), observation errors retry. A nil deadline leaves older operations unbounded.

#### OperationClusterDelete

[Source](../../backend/pkg/controllers/cluster/operations/operation_cluster_delete.go) · **Trigger:** Active operation; 10s.

Live-reads the nonterminal Delete operation and cluster. Resource absence selects the completion path below before ownership or deadline checks. If the document still exists, first requires its active-operation ID to match. Strictly past `DeleteOperationCompletionDeadline`, fails with **DeadlineExceeded** before normal CS-dispatch/ID guards or status evaluation. A missing deadline disables this check. Otherwise requires both deletion timestamps and nonnil CS ID before polling Cluster Service: 404 or Ready waits for independent document cleanup; other states use [ConvertClusterStatus](../../backend/pkg/utils/operationutils/utils.go), including CS Error failure with its provision code/message (or translated failed inflight checks). Shared resource-status persistence enforces the active-operation ID and clears it on terminal state; background deletion controllers continue independently.

After a cluster 404, an empty `Operation.BillingDocumentID` selects clock-based completion. This includes newly accepted deletions of clusters without a billing link and older operations without the field. With a link, the controller reads that exact billing record through the [ID-indexed lister](../../internal/database/listers/corelisters/billing_lister.go#L49-L53). Its [all-documents informer source](../../arohcp-cosmos-client/storage/billingcosmosstorage/global_lister.go#L31-L47) includes closed records. A read error or a matching record with nil/zero `deletionTime` leaves the operation pending for retry. A different ARM resource ID (including the subscription, compared case-insensitively) fails the operation with `InternalServerError`. A matching ID and nonzero cutoff allow shared cleanup and a successful operation write with `LastTransitionTime = deletionTime`. Storage retries reuse the cutoff, which can predate a retried DELETE's `StartTime`. Active-operation events and the ten-second resync drive the monitor. It reads Billing through the cache and writes the operation in Resources. [Registration](../../backend/pkg/controllers/cluster/registration.go#L392-L416) · [Completion branches](../../backend/pkg/controllers/cluster/operations/operation_cluster_delete.go#L200-L223) · [Identity comparison](../../internal/controllerutils/needs_update.go#L126-L131) · [Retry tests](../../backend/pkg/controllers/cluster/operations/deletion_billing_test.go)

Timeout diagnostics combine five sources: deletion dispatch/ID, live CS status, filtered recursive Resources and kube-applier descendants, retained mirrored HostedCluster content, and cached ClusterResources-owned ApplyDesire teardown groups. These are diagnostic observations, not additional completion gates. Counts exclude Controller, ManagementClusterContent and ReadDesire types, plus Delete-type ApplyDesires. `clusterDeleteDescendantResourcesCheck` returns an error for a provider read failure other than NotFound, client-resolution failure, known placement with a nil client, or kube-applier CRUD/list failure. It does not emit a partial or falsely successful descendant state in those cases. `buildDeletionTimeoutMessage` logs diagnostic errors and retains a safe Deleting placeholder for each failed source alongside the other observations (or uses its generic fallback when no message exists), so the controller can still publish the deadline failure.

#### ClusterDegradedAggregator

[Source](../../backend/pkg/controllers/cluster/status/cluster_degraded_aggregator.go) · **Trigger:** Cluster, child Controller, cluster-scoped ApplyDesire/ReadDesire and DeploymentStackDesire events. Cluster and the explicit stack child handler each resync every minute.

Aggregates cached child Controller, **directly cluster-scoped ApplyDesire/ReadDesire**, and current DeploymentStackDesire conditions into `Status.Conditions[Degraded]`. The cluster list includes ApplyDesires of every type, including Delete. Node-pool-nested desires feed the node-pool aggregate. No deletion guard or external mutation. Child Controller events (including removal) and union desire events enqueue the cluster. [CollectDegradedConditions](../../backend/pkg/utils/statusutils/helpers.go) omits healthy False sources, preserves explicit Unknown and synthesizes missing conditions as True with a process-local first-observed timestamp. Controller names identify Controller sources; desire sources use kind prefixes plus full lowercased resource IDs. Nil resource IDs are skipped.

DeploymentStackDesire sources are stricter: only an explicit non-False Degraded condition whose observed hash matches the current spec contributes. Missing or stale stack conditions do not synthesize failure.

[UnionCondition](../../backend/pkg/utils/statusutils/union_condition.go) defaults to False/AsExpected when no sources exist. Once any bad source is strictly older than 30s, all bad sources contribute (including younger ones), with True taking precedence over Unknown; before that, status stays False/AsExpected although messages may describe bad sources. Messages/reasons are sorted and message lines deduplicated per source. The 50,000-entry missing-condition cache forgets an entry when any explicit condition appears; eviction/restart resets that observation timer. Unchanged status skips Replace; 404/412 write errors defer.

#### ClusterRequirementsValidAggregator

[Source](../../backend/pkg/controllers/cluster/status/cluster_requirements_valid_aggregator.go) · **Trigger:** Cluster and default ServiceProviderCluster events. Cluster resyncs every minute.

Requires a cached nondeleting Cluster and ServiceProviderCluster singleton. [AggregateRequirementsValidCondition](../../backend/pkg/utils/statusutils/requirements_valid.go) writes `Status.UserFacingConditions[RequirementsValid]`: empty/all-True validations yield True/Valid; any non-True validation yields False/Degraded with messages sorted by validation type and unique lines per source. This is an immediate union without inertia, freshness or expected-validator-count checks, not proof every validator ran. Unchanged conditions skip Replace; 412 defers, other write errors propagate. Does not execute Azure validation or provisioning itself.

### Backend: node pools

#### CreateServiceProviderNodePool

[Source](../../backend/pkg/controllers/nodepool/creation/create_service_provider_nodepool_controller.go) · **Trigger:** NodePool and default ServiceProviderNodePool; 1m NodePool resync.

For a cached, nondeleting node pool, creates the missing singleton `ServiceProviderNodePool` for version and validation state; an existing cached singleton is a no-op. The [GetOrCreateServiceProviderNodePool](../../arohcp-cosmos-client/storage/corecosmosstorage/service_provider_nodepool.go) helper validates the parent resource type, live-reads before creating and initializes the child resource ID and lowercased subscription partition key, not a resolved version or successful validations. Create conflict triggers another GET. A NotFound/Conflict/NotFound sequence waits for soft-delete TTL plus one second (context-cancellable), then retries once; a second such sequence errors.

#### NodePoolVersion

[Source](../../backend/pkg/controllers/nodepool/version/nodepool_version_controller.go) · **Trigger:** NodePool and default ServiceProviderNodePool events. NodePool resyncs every minute.

Accepts NodePool and provider-node-pool events, with 1m NodePool resync. Its extra
provider-cluster subscription does **not** fan out to node pools: the shared
queue mapper only walks resource-ID parents, so it cannot map a provider-cluster
event down to a node-pool key. Cluster-scoped HostedCluster read events cannot
map to node-pool keys either. Those inputs are revisited on periodic node-pool
resync or another accepted event, not direct parent notifications. Cross-major validation runs independently of Subscription and the
experimental-release AFEC. The controller requires cached
NodePool, both provider singletons, a nonempty requested version and nonempty
control-plane active versions. Missing prerequisites wait for later events.
`NeedsWork` compares tolerantly parsed customer intent with stored desired version;
equality skips revalidation, while the actual write path uses strict semver parsing.
This is exact-version validation, not automatic latest-patch selection. There is
no domain-level deletion or operation-kind gate in this syncer.

[Version validation](../../internal/validation/validators.go) accepts an already
active exact node-pool version before skew checks. Otherwise desired major/minor
must not exceed the lowest active control-plane major/minor (higher patches are
allowed), must satisfy the highest control-plane's two-minor skew on the same
major, and ordinarily cannot jump more than two minors from the lowest active
node-pool version. Cross-major changes/coexistence follow explicit [path/skew maps](../../arohcp-cosmos-client/api/metadataapi/utils.go),
not arithmetic across major boundaries. Min/max helpers assume valid nonnil
version pointers; malformed stored arrays are not defensively sanitized here.

Then queries Cincinnati for the exact version's existence in
`<channelGroup>-<major>.<minor>` with architecture `multi`, not an upgrade edge.
The `nightly` group uses the CI graph endpoint; others use the production graph.
HostedCluster UUID is best-effort cached identity; missing/malformed identity
logs and proceeds with the empty UUID. VersionNotFound or non-Cincinnati errors
persist `IntentFailed=True / VersionUpgradeNotAccepted`; other typed Cincinnati
errors retry without marking rejected intent. Strict parse errors return before
this condition-writing path. Successful validation replaces
`ServiceProviderNodePool.Spec.NodePoolVersion.DesiredVersion`, then separately
writes `IntentFailed=False`. ETag conflicts on the provider replacement defer;
these two writes are not transactional, and equality can skip a later condition
repair if only the condition write failed. No Cluster Service/Kubernetes mutation.

#### NodePoolActiveVersions

[Source](../../backend/pkg/controllers/nodepool/version/nodepool_active_version_controller.go#L75-L85) · **Trigger:** NodePool, default ServiceProviderNodePool and `readonlyhypershiftnodepool` ReadDesire events. The NodePool informer resyncs every five minutes.

Requires a service-provider node pool and populated mirrored NodePool content. The [version reducer](../../backend/pkg/controllers/nodepool/version/nodepool_active_version_controller.go#L195-L222) deduplicates usable `status.nodesInfo.nodeVersions[].ocpVersion` strings by their original spelling and sorts parsed versions newest first into `ServiceProviderNodePool.Status.NodePoolVersion.ActiveVersions`. Separately writes full version strings into `NodePool.Status.ActiveVersions` for customer responses, using the cached node-pool document. ETag conflicts defer reconciliation; the two writes are not transactional.

The [mirror helper](../../backend/pkg/kubeapplierhelpers/nodepools.go) does not
require a Successful condition or freshness/generation match before decoding
cached content. Empty/missing content, no node-version rows, or entirely invalid
versions leave old active-version fields intact, not cleared. Differently spelled strings
that normalize to one semver can therefore produce duplicate normalized versions.
No readiness/count/deletion gate filters individual rows. Provider replacement
conflict returns before the customer-visible write; otherwise that second write
can run even when the provider list was already equal. These are observations,
not rollout completion or current mirror-health guarantees.

#### TriggerNodePoolUpgrade

[Source](../../backend/pkg/controllers/nodepool/version/trigger_node_pool_upgrade_controller.go) · **Trigger:** NodePool and default ServiceProviderNodePool events. NodePool resyncs every 5m.

Reads cached NodePool and provider state. Skips deleted/deleting NodePools,
nil/empty Cluster Service IDs, missing provider state, nil desired version and
empty active-version lists. Compares desired only with the **first/newest** active
version; equality skips even while older versions remain in the list. Otherwise
lists Cluster Service upgrade policies ordered by creation timestamp descending
and compares only the newest policy's version string, not its state or success.
A match suppresses POST; a mismatch/absent version/empty list causes a POST with
the exact desired version. This is request deduplication, not proof of rollout,
and list-plus-POST is not atomic. No domain Cosmos write (the wrapper still owns
Controller reconcile status).

#### CreateNodePoolScopedReadDesires

[Source](../../backend/pkg/controllers/nodepool/readdesires/create_nodepool_scoped_read_desires_controller.go) · **Trigger:** NodePool events and 1m resync, plus events for its named NodePool ReadDesire.

Reads a cached nondeleting NodePool with a nonempty Cluster Service ID, then the cached parent Cluster for its nonempty DNS base-domain prefix. The cached parent provider must supply `Status.ManagementClusterResourceID` (actual placement). A missing cached pool, parent, provider, placement or per-management-cluster client defers the write. A client lookup error returns a reconcile error. The injected active-operation lister is unused: no active-operation gate applies. The wrapper does not subscribe to parent Cluster or ServiceProviderCluster events despite the declared interests; periodic node-pool resync or another subscribed event retries these dependencies.

`nodePoolTarget` observes `hypershift.openshift.io/v1beta1` NodePool `<baseDomainPrefix>-<lowercase ARM node-pool name>` in `ocm-<environment>-<CS cluster ID>`. `buildNodePoolReadDesire` creates a node-pool-scoped ID, lowercases the management-cluster resource ID for the partition key, and tags controller ownership. [EnsureReadDesire](../../backend/pkg/kubeapplierhelpers/desire_helpers.go) creates an absent cached desire (409 defers), or replaces changed spec/tags and clears all prior observed status (412 defers); equal spec/tags is a no-op. Kube-applier subsequently fills observed status.

#### NodePoolClusterServiceCreate

[Source](../../backend/pkg/controllers/nodepool/creation/node_pool_cluster_service_create_controller.go) · **Trigger:** NodePool; 1m.

Twenty workers, with a union cache barrier. The wrapper attaches NodePool, provider, node-pool management-content and desire handlers, but this controller's interests admit only NodePool events. The declared Cluster interest and cached parent lister do not attach a parent event handler or fan out parent changes; other inputs may wait for the NodePool resync.

Cached and live checks require a nondeleting resource without `ClusterServiceID`; the cached parent must have a nonempty Cluster Service ID (absence is an error). Looks up the deterministic lowercased-name Cluster Service node pool and adopts it without comparing payload, or POSTs on typed OCM 404. Persists the constructed ID, not the POST response ID; POST and Cosmos Replace are not atomic. A Replace 412 defers, allowing later adoption; POST errors, including logged 400 responses, remain reconcile errors.

The cached parent's deletion state is not checked here. One 15s context covers the CS adoption GET and optional POST, including linked-version resolution; the final Cosmos Replace uses the outer context. Adoption only requires a returned object at the constructed href, not a comparison with the desired node-pool configuration or returned ID.

[BuildCSNodePool](../../internal/ocm/convert.go) create mode supplies lowercased ID/resource name, customer version/channel, subnet, VM size, encryption-at-host, OS disk, optional stored Marketplace image, availability zone and auto-repair, plus the shared labels/taints/scaling/drain-timeout projection. When the stored pool has no labels, the POST carries an explicit empty labels object. Create proceeds without waiting for provider desired version, validation success or placement. [Serialized payload test](../../internal/ocm/convert_test.go#L632-L648)

Disk conversion rejects unsupported/empty enum values and dereferences the defaulted OS-disk size. [NewOpenShiftVersionXYZ](../../internal/ocm/client.go) preserves an explicit patch and prerelease and appends a nonstable channel; its minor-only fallback map is not latest-patch discovery. Get/Post also resolve linked version objects: errors during that extra request prevent ID persistence even after a successful POST. `findCSNodePool` treats any typed OCM 404 from GetNodePool, including linked-version resolution, as absence and may attempt POST again; this is a source-level limitation, not evidence of an observed live failure.

#### NodePoolClusterServiceUpdateDispatch

[Source](../../backend/pkg/controllers/nodepool/update/node_pool_cluster_service_update_dispatch_controller.go) · **Trigger:** NodePool; 1m.

Twenty workers, no union dependency. Attached provider/management-content events are filtered out. The internal cooldown is stamped before reads, including failed/no-work attempts; changed events do not bypass it, and a closed cooldown does not explicitly schedule another attempt. No parent-cluster or provider-document read gates this dispatch. The CS GET/PATCH and linked-version reads share one 15s context.

After a per-key 1m cooldown, cached and live checks require a nondeleting resource with a nonempty Cluster Service ID. Live-reads Cluster Service, compares dispatchable customer configuration and sends the update payload when the projections differ; it does **not** persist a dispatched configuration or hash in Cosmos (the wrapper still maintains Controller status). Unchanged configuration is a no-op. Recognized 400 responses for a parent cluster or node pool not being updatable defer until another sync; other errors retry.

[BuildCSNodePool](../../internal/ocm/convert.go) in update mode supplies labels, taints, scaling/replicas and optional drain timeout, not the version (upgrades are separate). [NodePoolUpdateDispatchConfigDiffJSON](../../internal/ocm/node_pool_update_dispatch_config.go) sorts object keys but preserves array order. When the customer drain-timeout override is nil, it removes the actual CS timeout from the comparison and omits that field from the payload; this controller does not request a reset to the parent default. The operation observer likewise uses the existing node-pool timeout rather than the latest parent default. The [desired projection](../../internal/ocm/node_pool_update_dispatch_config.go#L193-L202) normalizes nil labels to an empty map for the CS builder. Empty and absent labels compare alike in the canonical JSON. On drift, the PATCH carries the complete desired labels map. Removing some labels sends the remaining entries. Removing the last label sends an explicit empty object. [Comparison cases](../../internal/ocm/node_pool_update_dispatch_config_test.go#L32-L53) · [Builder](../../internal/ocm/node_pool_update_dispatch_config.go#L325-L329)

Empty desired taints normalize to nil and skip the builder's Taints setter; the local code alone does not establish how CS treats an omitted list. Autoscaling takes precedence over replicas in both projections; only the selected mode is written. Exact compound reason-substring checks distinguish the two deferred HTTP400 cases from other errors, and dispatch never marks the ARM operation complete.

#### NodePoolClusterServiceDeleteDispatch

[Source](../../backend/pkg/controllers/nodepool/deletion/node_pool_cluster_service_delete_dispatch_controller.go) · **Trigger:** NodePool; 1m.

Cached and live checks require deletion intent and no dispatch timestamp. Calls Cluster Service DELETE and stamps `ClusterServiceDeletionTimestamp`. A nil/empty ID or external 404 waits until 120s from this process's first observation of deletion to cover creation races; this is not a dispatch interval or the age of the stored deletion timestamp. A recognized 400 response saying the parent cluster is already uninstalling also permits stamping immediately. Other errors prevent stamping. The first-observed cache entry is removed after a successful replace; ETag conflicts defer.

#### NodePoolDeletionClusterServiceIDClearer

[Source](../../backend/pkg/controllers/nodepool/deletion/node_pool_cluster_service_id_clearer.go) · **Trigger:** NodePool; 1m.

Requires both deletion timestamps and a nonempty Cluster Service ID, checked in cache and live. Polls `GetNodePool`; only a typed OCM 404 clears `ServiceProviderProperties.ClusterServiceID`. The [adapter](../../internal/ocm/client.go) also resolves a linked version, and propagates that GET's errors: the clearer does not distinguish a node-pool 404 from a linked-version 404. A successful resolved GET waits; other errors retry, and ETag conflicts defer. An empty-but-nonnil ID is not normalized here, although dispatch accepts it after the grace period; the later nil-only cleanup gates would remain unsatisfied for such a stored value.

#### NodePoolChildResourcesCleanupController

[Source](../../backend/pkg/controllers/nodepool/deletion/node_pool_child_resources_cleanup_controller.go) · **Trigger:** NodePool, default ServiceProviderNodePool, node-pool-scoped ManagementClusterContent and ApplyDesire/ReadDesire events; 1m primary NodePool resync, zero secondary resync. Declared parent ServiceProviderCluster interest does not attach a parent informer or fan out its events.

Requires both deletion timestamps and a **nil** Cluster Service ID, checked in cache and live. First attempts node-pool-scoped kube-applier cleanup: preserves every controller-tagged ApplyDesire for its owner's teardown, and preserves ClusterResources-owned ReadDesires for paired cleanup; deletes other ReadDesires and untagged ApplyDesires. Then recursively deletes Resources descendants except node-pool Controller documents. Missing resource IDs and iterator errors stop cleanup rather than being ignored.

The service-provider singleton has an extra gate: no directly node-pool-scoped kube-applier documents when the live parent provider has an actual management-cluster ID and a client is available. Missing parent provider, missing actual placement or a nil client without an error skips desire cleanup and permits this provider-document gate; that fallback is **not** proof that external objects are gone. Client-resolution errors stop cleanup and block the provider-document gate. The final resource controller waits while the client is nil when placement is known and returns resolution errors.

#### NodePoolDeletionController

[Source](../../backend/pkg/controllers/nodepool/deletion/node_pool_deletion_controller.go) · **Trigger:** NodePool, default ServiceProviderNodePool, node-pool-scoped ManagementClusterContent and ApplyDesire events; 1m primary NodePool resync, zero secondary resync. The wrapper attaches ReadDesire events but this controller filters them out; declared parent ServiceProviderCluster interest does not subscribe to parent changes.

Cached and live checks require both deletion timestamps and a nil Cluster Service ID. Before deleting the ARM document, requires all node-pool ApplyDesires gone and no recursive Resources children except node-pool Controller documents. The ApplyDesire check uses cached parent-provider placement: missing provider or missing actual management-cluster ID bypasses it, but a known placement with no kube-applier client **waits**. ReadDesires are not independently checked here; provider cleanup normally waits for them. The operation poller observes the missing document to finish the request.

#### OperationNodePoolCreate

[Source](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_create.go) · **Trigger:** Active operation; 10s.

Requires a matching nonterminal Create operation and a nondeleting cached node pool. Missing/empty Cluster Service ID contributes Provisioning while waiting for CS creation; it does not bypass deadline evaluation. Combines live Cluster Service status, mirrored NodePool spec/status and the applicable disk-encryption-set permission validation; no desired-version-resolution gate. [Create calculations](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_create_state_calculation.go) compare the mirrored value for each desired label. A missing label matches an empty desired value. Each desired taint must match an observed taint by key, value and effect. Extra observed labels and taints are accepted. Scaling requires exact fixed replicas with autoscaling absent or exact autoscale bounds, and observed replicas equal to the fixed count or within the inclusive autoscale range. `AllNodesHealthy=True` and `AllMachinesReady=True` are required except when the desired fixed replica count is zero and autoscaling is unset; autoscale minimum zero does not skip health. All failing status checks are reported together. Create does not check node-drain timeout or installed-version completion.

The [permission calculator](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_create_checks.go)
first reads the cached NodePool and Subscription to test AFEC + opt-in tag +
configured disk-encryption-set applicability. Missing Subscription is treated as
no opt-in; other read errors retry through the shared evaluator. When not applicable,
this source contributes Succeeded even if a stale failed condition remains. When
applicable, a missing cached ServiceProviderNodePool or absent named condition
contributes Provisioning. Only `AzureNodePoolDiskEncryptionSetPermissionsValidation`
is consumed; the disk-encryption-set resource check, premium and ephemeral OS disk, encryption-at-host, quota, availability-zone and NSG validations remain
diagnostic through RequirementsValid and do not gate this operation or CS POST.

The [node-pool validation state helper](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_validation.go)
contributes Succeeded for True, otherwise Provisioning/InvalidResource until both
the operation's nonzero `StartTime` and the condition's nonzero `LastTransitionTime`
are at least **30 minutes** old. False and Unknown then contribute Failed/InvalidResource;
zero or future timestamps cannot satisfy the age check until valid ages exist.
Absent conditions do not start this timer. Stored conditions, including failures
retained by transient-Unknown suppression, are consumed without a separate probe
freshness check. The overall create deadline still applies to pending or errored
observations; the 30-minute grace does not extend it.

The [create mirror check](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_create_checks.go#L93-L121) reads the mirror independently of the CS GET. The shared [GetCachedNodePoolForNodePool helper](../../backend/pkg/kubeapplierhelpers/nodepools.go) uses retained ReadDesire content without requiring `Successful=True`; missing content waits and malformed content errors. Desired label checks use map value lookup, so an absent key with desired empty value is indistinguishable from a present empty-valued label. These observation limits also apply to the update mirror checks.

The [shared deadline helper](#operation-deadlines-and-ownership) evaluates `CreateOperationCompletionDeadline` after collecting all available observations. Fully observed terminal results win; pending work and observation errors strictly after expiry fail, with safe partial diagnostics. Before expiry errors retry; nil deadlines remain unbounded. Shared persistence writes operation status/error/transition time and ARM provisioning state, clears the active-operation reference on terminal state, and attempts terminal notification when a callback and URI are present; ETag conflicts defer.

#### OperationNodePoolUpdate

[Source](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_update.go) · **Trigger:** Active operation; 10s.

Requires a matching nonterminal Update operation and a nondeleting node pool. Desired-version resolution runs independently. CS status, CS spec and the [mirrored NodePool check](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_update_checks.go#L218-L262) all require a nonempty CS ID and share one lazy `GetNodePool` call. With a missing ID or typed 404, all three report Updating, even with an explicit drain timeout. Other GET errors enter deadline handling. A missing provider singleton or nil resolved desired version is a reconcile error. Exact requested/resolved semver equality satisfies version resolution; this does **not** prove the installed version has rolled out. On mismatch, live-reads the `NodePoolVersion` Controller document, not `TriggerNodePoolUpgrade`: missing document errors; absent `IntentFailed` remains Accepted without starting a timer; `IntentFailed=True / VersionUpgradeNotAccepted` fails immediately with `InvalidRequestContent`. Any other present condition starts a process-local per-operation timer, remaining Accepted through 129s and failing after that interval. Equality and failure clear the timer.

[Update calculations](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_update_state_calculation.go) use the same mirror checks as create for desired label values (a missing key reads as an empty string), taint membership, replicas and health, including the fixed-zero-only health exception. Live Cluster Service labels must additionally match as a complete map and taints as an ordered list, detecting removals. The HyperShift spec check compares the mirrored drain timeout with the customer override or the stored Cluster Service node-pool timeout (minutes only): missing/non-minute fallback or an explicit observed zero duration remains pending; effective desired zero requires an absent observed timeout, otherwise durations must match exactly. No mirrored installed-version equality check exists. Shared persistence writes status/error/transition time and ARM provisioning state, clears the active-operation reference on terminal state, and attempts terminal notification when a callback and URI are present.

The conditional version-resolution timeout also reports `InvalidRequestContent`, unlike the cluster update assignment timeout's `InternalServerError`. Taint comparison preserves source order; neither projection sorts the list. A nil/empty Cluster Service ID remains pending. Malformed requested semver returns an observation error rather than panicking. Missing desired-version/provider data is retained as an observation error and cannot bypass an expired overall deadline; available version-resolution diagnostics are retained.

The [shared deadline helper](#operation-deadlines-and-ownership) applies `ServiceProviderProperties.UpdateOperationCompletionDeadline` after collecting observations. Fully observed terminal outcomes win; pending work or observation errors strictly after expiry become Failed with safe, source-labelled reasons. Before expiry (including equality), observation errors retry. A nil deadline leaves older operations unbounded.

#### OperationNodePoolDelete

[Source](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_delete.go) · **Trigger:** Active operation; 10s.

Live-reads the nonterminal Delete operation and node pool. Absence invokes shared delete completion, including any configured notification attempt; there is no active-ID check before that absence path. While the resource exists, requires both deletion timestamps and nonnil Cluster Service ID before querying live Cluster Service status. A 404 or Ready state waits for independent cleanup rather than succeeding early. Other states use [ConvertNodePoolStatus](../../backend/pkg/utils/operationutils/utils.go): Uninstalling becomes Deleting, while both Error and RecoverableError become Failed/InternalServerError with any Cluster Service message. Unknown states or incompatible pending states return reconcile errors. Shared resource-status persistence enforces the active-operation ID. For a remaining resource, this controller checks active-operation ownership, then its persisted delete deadline before the CS prerequisites/read. Strictly past expiry it reports Failed/DeadlineExceeded with dispatch, ID or document-removal diagnostics. The default budget is 50m; nil deadlines preserve legacy behavior. Timeout does not cancel asynchronous deletion.

#### NodePoolDegradedAggregator

[Source](../../backend/pkg/controllers/nodepool/status/nodepool_degraded_aggregator.go) · **Trigger:** NodePool, child Controller and node-pool-scoped ApplyDesire/ReadDesire events. NodePool resyncs every minute.

Aggregates cached child Controller and node-pool-scoped ApplyDesire/ReadDesire conditions into the ARM resource `Status.Conditions[Degraded]`. The node-pool list includes Delete-type ApplyDesires and their [kube-applier conditions](../../kube-applier/pkg/controllers/apply_desire/controller.go#L323). Child Controller and union desire events enqueue the node pool. Uses the same [condition collection and inertia](#clusterdegradedaggregator) as the cluster aggregator, but lists only this node pool's controllers and desires. No deletion guard or external mutation. Unchanged conditions skip replacement; NotFound and ETag conflicts defer.

#### NodePoolRequirementsValidAggregator

[Source](../../backend/pkg/controllers/nodepool/status/nodepool_requirements_valid_aggregator.go) · **Trigger:** NodePool and default ServiceProviderNodePool events. NodePool resyncs every minute.

Requires a cached nondeleting NodePool and ServiceProviderNodePool singleton.
[AggregateRequirementsValidCondition](../../backend/pkg/utils/statusutils/requirements_valid.go)
writes `Status.UserFacingConditions[RequirementsValid]`: empty/all-True validations
yield True/Valid; any non-True validation yields False/Degraded with sorted,
source-prefixed messages. Like the cluster aggregator, this has no inertia,
freshness or expected-validator-count check: True does not prove every validator
ran. Unchanged conditions skip Replace; 412 defers and other write errors retry.
It does not execute Azure validation or provisioning itself.

### Backend: external auth

#### ExternalAuthClusterServiceCreate

[Source](../../backend/pkg/controllers/externalauth/creation/external_auth_cluster_service_create_controller.go) · **Trigger:** ExternalAuth; 1m.

Both the cached and live ExternalAuth must be nondeleting with a nil or empty `ClusterServiceID`. A missing or empty ID on the cached parent returns a retryable error. The controller constructs the child HREF from the parent CS ID and lowercased ARM child name. It adopts on a successful GET and POSTs on a typed CS 404. After adoption or a successful POST, it stores the locally constructed HREF on the external-auth document. [CreateServiceProviderExternalAuth](#createserviceproviderexternalauth) independently creates the provider singleton for health conditions; updates use the parent cluster's HostedCluster ReadDesire, not an external-auth-scoped read pipeline.

#### ExternalAuthClusterServiceUpdateDispatch

[Source](../../backend/pkg/controllers/externalauth/update/external_auth_cluster_service_update_dispatch_controller.go) · **Trigger:** ExternalAuth; 1m.

For a nondeleting resource with a nonempty Cluster Service ID, checks cached then live resource state and compares canonical desired configuration against a live Cluster Service GET. PATCHes only when they differ. It does **not** persist a dispatched configuration/hash; only inherited Controller reconcile status is written to Cosmos. An explicit per-key one-minute cooldown limits live CS calls in addition to informer resync. Recognized CS 400 responses for a non-updatable parent or console clients lacking a ready node pool wait until the next sync; other errors retry. [Canonical projections](../../internal/ocm/external_auth_update_dispatch_config.go) include issuer URL/audiences/CA, client type/component/scopes, claims and rules; JSON object keys are sorted, array order is preserved.

#### ExternalAuthClusterServiceDeleteDispatch

[Source](../../backend/pkg/controllers/externalauth/deletion/external_auth_cluster_service_delete_dispatch_controller.go) · **Trigger:** ExternalAuth; 1m.

Requires deletion intent and no dispatch timestamp, rechecked on a live resource read. Calls Cluster Service DELETE and stamps `ClusterServiceDeletionTimestamp`. A missing/empty ID or external 404 waits until at least 120s from first observed deletion to cover creation races; the timer is process-local, not based on the stored deletion timestamp or a dispatch interval. A specific CS 400 indicating the parent is already uninstalling also permits stamping because parent deletion owns the external cleanup. Successful DELETE need not wait 120s. Other errors retry; a Cosmos precondition conflict defers to the next event.

#### ExternalAuthDeletionClusterServiceIDClearer

[Source](../../backend/pkg/controllers/externalauth/deletion/external_auth_cluster_service_id_clearer.go) · **Trigger:** ExternalAuth; 1m.

With both deletion timestamps set and a nonempty Cluster Service ID, rechecks live and polls Cluster Service; only a not-found result clears `ServiceProviderProperties.ClusterServiceID`. Other errors retry.

#### ExternalAuthChildResourcesCleanupController

[Source](../../backend/pkg/controllers/externalauth/deletion/external_auth_child_resources_cleanup_controller.go) · **Trigger:** ExternalAuth; 1m.

Requires deletion timestamp, dispatched deletion and a nil Cluster Service ID, rechecked live. Recursively deletes nested Cosmos resources, including `ServiceProviderExternalAuth`, but explicitly skips ExternalAuth Controller status documents. A child without a resource ID fails cleanup rather than being blindly deleted; iterator errors propagate.

#### ExternalAuthDeletionController

[Source](../../backend/pkg/controllers/externalauth/deletion/external_auth_deletion_controller.go#L52-L89) · **Trigger:** ExternalAuth with a 1m primary resync and zero-resync union watches on external-auth-scoped ApplyDesires and ReadDesires. [Registration](../../backend/pkg/controllers/externalauth/registration.go#L185-L198) starts 20 workers after cache synchronization, including the union cache.

The cached and live ExternalAuth must both have `DeletionTimestamp` and `ClusterServiceDeletionTimestamp` set and a nil `ClusterServiceID`. The controller resolves placement from the cached parent `ServiceProviderCluster.Status.ManagementClusterResourceID`. An absent provider or nil placement passes the desire check. With placement, a nil storage client defers deletion. The controller live-lists **both** ApplyDesires and ReadDesires scoped to this external auth in that management cluster’s kube-applier container. Either kind remaining defers deletion, regardless of its status or controller tag. Lookup, list and iteration errors return for retry. [Desire gate](../../backend/pkg/controllers/externalauth/deletion/external_auth_deletion_controller.go#L195-L259) · [Single-kind and empty-list cases](../../backend/pkg/controllers/externalauth/deletion/external_auth_deletion_controller_test.go#L150-L183)

After that gate passes, the controller recursively lists the Resources subtree. Any descendant other than an ExternalAuth Controller status document blocks the final Cosmos delete. This controller observes desire removal. It issues neither a desire delete nor a Kubernetes delete. The operation poller observes the missing external-auth document to finish the request. [Resources gate and delete](../../backend/pkg/controllers/externalauth/deletion/external_auth_deletion_controller.go#L141-L189) · [Delete operation](../../backend/pkg/controllers/externalauth/operations/operation_external_auth_delete.go#L124-L140)

#### OperationExternalAuthCreate

[Source](../../backend/pkg/controllers/externalauth/operations/operation_external_auth_create.go) · **Trigger:** Active operation; 10s.

Uses `Operation.ExternalID` to find the cached external-auth resource, not `Operation.InternalID`. Missing/empty `ServiceProviderProperties.ClusterServiceID` contributes a waiting state rather than skipping deadline evaluation. The create calculator reports Provisioning for a missing/empty CS ID or a CS 404. A successful Cluster Service GET of external auth is the completion check; this does not wait for downstream authentication rollout readiness. For the matching nonterminal operation, writes operation status/error/transition time and ARM provisioning state, clears the active-operation reference on terminal state, and attempts terminal notification when a callback and URI are present.

#### OperationExternalAuthUpdate

[Source](../../backend/pkg/controllers/externalauth/operations/operation_external_auth_update.go) · **Trigger:** Active operation; 10s.

Uses `Operation.ExternalID` to find the cached external-auth resource, not `Operation.InternalID`. Missing/empty `ServiceProviderProperties.ClusterServiceID` contributes a waiting state rather than skipping deadline evaluation. Combines desired-versus-observed Cluster Service configuration with the parent HostedCluster spec from its ReadDesire (issuer, clients, claims and validation rules). HostedCluster authentication status is not checked. Updates operation and ARM provisioning state, clears the terminal active-operation reference and attempts terminal notification when a callback and URI are present.

Both create/update pollers require a nondeleting resource and matching active operation. Their respective persisted 30-minute deadlines use the [shared deadline helper](#operation-deadlines-and-ownership), including partial observations and dependency errors. Update compares canonical Cluster Service configuration plus HostedCluster issuer URL/ordered audiences, ordered client IDs/components/scopes, username/groups mappings and ordered RequiredClaim rules. CA and client type are covered by the CS projection, not the HostedCluster comparison. Provider-name matching is case-insensitive. The HostedCluster helper can return retained content despite an unsuccessful latest ReadDesire; this poller ignores the observed-success boolean. Comparison mismatches remain Updating before expiry. Malformed content, unsupported conversion values and API failures retry before expiry but cannot prevent timeout once the persisted deadline is exceeded.

#### OperationExternalAuthDelete

[Source](../../backend/pkg/controllers/externalauth/operations/operation_external_auth_delete.go) · **Trigger:** Active operation; 10s.

Live-reads the operation and external-auth resource. A missing resource invokes `SetDeleteOperationAsCompleted`: idempotent document deletion, non-controller child cleanup, then a standalone Succeeded operation replacement and optional notification attempt, not one atomic transaction. While the resource remains, both deletion timestamps and a nonnil CS ID gate the live CS status read. CS 404 and Ready wait for the deletion controllers; Uninstalling maps to Deleting and Error to Failed/InternalServerError with the CS message. Other CS states/read failures are reconcile errors. Resource status changes use the shared active-operation-ID check; this poller itself does not require an active-ID match before observing absence. A remaining resource must match the active operation. Its persisted 30-minute delete deadline uses the [shared helper](#operation-deadlines-and-ownership): missing prerequisites, CS 404/Ready with a remaining document, and observation errors cannot postpone expiry. Fully observed terminal CS results win; nil deadlines remain unbounded.

#### ExternalAuthDegradedAggregator

[Source](../../backend/pkg/controllers/externalauth/status/externalauth_degraded_aggregator.go) · **Trigger:** ExternalAuth and child Controller events. ExternalAuth resyncs every minute.

Aggregates cached child Controller conditions into the ARM resource `Status.Conditions[Degraded]`, separately from customer-facing provider health. Also watches child Controller events. Healthy False conditions are omitted; missing conditions synthesize True with a process-local first-observed timestamp, while explicit Unknown retains its reported timestamp. [UnionCondition](../../backend/pkg/utils/statusutils/union_condition.go) waits until at least one bad source is strictly older than the default 30s inertia, then includes all bad-source messages (True takes precedence over Unknown); no sources defaults to False/AsExpected. No deletion guard or external mutation; unchanged values skip writes, and not-found/precondition write errors defer.

### Backend: credential and orphan cleanup

#### ClusterCredentialDeletionMarkerController

[Source](../../backend/pkg/controllers/cluster/deletion/cluster_credential_deletion_marker_controller.go) · **Trigger:** Cluster and child credential request/revocation events. Cluster resyncs every minute.

On cached cluster deletion intent, lists cached credential requests/revocations, then live-reads each unmarked child and stamps `Status.DeletionTimestamp` so its own controller can clean up before cluster child-resource deletion. Already-marked or missing children are skipped; per-child ETag conflicts are deferred, other errors stop the pass. One timestamp is shared across the pass; the parent itself is not live-rechecked. Child informer events also enqueue the cluster.

#### OrphanedManagedResourceGroupCleanup

Registered runtime name: `ManagedResourceGroupWatching`; `ManagedResourceGroupDiscovery` names its subscription-discovery helper worker, not an additional registered controller.

[Source](../../backend/pkg/controllers/cluster/deletion/orphaned_managed_resource_group_controller.go) · **Trigger:** ManagedResourceGroupWatchingController (subscription informer; 24h resync).

The [watcher](../../backend/pkg/utils/controllerutils/managed_resource_group_watching_controller.go) queues subscription IDs from add/update/resync notifications; informer callbacks do not call Azure. After required caches synchronize, a single `ManagedResourceGroupDiscovery` worker reads each subscription from the current lister and pages Azure resource groups, filtering by region and HCP cluster `managedBy` type before enqueueing MRGs for the existing processor workers. Each discovery has a 5-minute timeout derived from the controller context. Lister, client-creation, paging, and timeout errors requeue the subscription with rate limiting; missing subscriptions or tenant data are skipped. Shutdown cancels in-flight discovery, shuts down both queues, and waits for workers to exit. This wrapper does not persist Controller status or other Cosmos documents.

Startup passes the ownership AFECs and dry-run/delete mode together in `OrphanedMRGCleanupConfig`; registration is disabled when the config is nil or both ownership-AFEC selections are empty. When enabled, it launches 50 processor workers plus the single subscription-discovery worker. The shared backend values template sets one rollout mode for all environments; AFEC ownership remains environment-specific. The controller checks subscription ownership via AFEC flags (mode `TargetAFECs` or `ExcludedAFECs`), then verifies cluster existence (lister first, Cosmos fallback). Fail-closed: no configured ownership AFECs, nil `Properties`, or nil `RegisteredFeatures` treats the subscription as not-owned. It then reads the Azure resource group: 404 completes the work, `Deleting` schedules another check after 15 minutes in either mode; dry-run also schedules a 15-minute recheck instead of deleting. Other states permit a delete attempt only after the live ownership/location checks below. In delete mode, a successful ARM `BeginDelete` also schedules a check after 15 minutes without occupying a worker. Failed immediate calls use the workqueue's rate-limited retry. Detection is counted only while the resource group still exists and is not already `Deleting`. The controller does **not** write to Cosmos; it deletes orphaned Azure managed resource groups via ARM or logs detection in dry-run mode. Reads: `Subscription` (cached via lister: existence, `Properties.RegisteredFeatures`, `Properties.TenantId`), `HCPOpenShiftCluster` (cached via lister, then `HCPClusters().Get()` Cosmos fallback for existence check).

Discovery requires the queued owner to identify an HCP cluster in the same subscription and region. Any cluster-cache error falls back to a live Cosmos GET; only Cosmos NotFound establishes an orphan. Before deletion, a fresh Azure GET must still have the queued `ManagedBy` and configured location, compared case-insensitively; changed or missing ownership/location defers for 15 minutes. This is a recheck, not an atomic ownership fence. HTTP404 from GET or BeginDelete clears the orphan-present gauge; an eligible live group sets it to one, and shutdown resets per-replica observations. A `Failed` provisioning state triggers a best-effort Activity Log lookup for the newest failed group-delete event in the preceding 24 hours, bounded by 20 seconds; missing events or diagnostic errors never block a new deletion attempt. Neither diagnostics nor discovery writes Cosmos.

### Backend: system-admin credentials

Request/revocation wrappers subscribe to their own credential resource and, when supplied, union ApplyDesire/ReadDesire events. Declared Cluster/provider interests do not subscribe to those parents or fan their changes down to credentials. The deletion marker separately subscribes to credential children and maps them up to the Cluster. All credential registrations use 20 workers; desire/observation/teardown controllers also wait for union informer readiness. [Wrappers](../../backend/pkg/utils/controllerutils/system_admin_credential_request_watching_controller.go) · [Revocation wrapper](../../backend/pkg/utils/controllerutils/system_admin_credential_revocation_watching_controller.go) · [Registration](../../backend/pkg/controllers/cluster/registration.go)

#### SystemAdminCredentialDispatchRequestCredential

[Source](../../backend/pkg/controllers/cluster/credentialrequest/operations/dispatch_request_credential.go) · **Trigger:** Active operation; 10s.

For a nonterminal RequestCredential operation with a payload and no request reference, the dispatcher rechecks the operation and reads the cluster marker. An active revocation cancels dispatch. Otherwise it adopts a request for the same operation or creates one with the CSR, creation time and 24-hour expiry. A separate operation replacement stores the reference. Retries can adopt an existing request after an ETag conflict.

#### SystemAdminCredentialOperationRequestCredentialPoll

[Source](../../backend/pkg/controllers/cluster/credentialrequest/operations/operation_request_credential.go) · **Trigger:** Active operation; 10s.

The poller reads the referenced request and updates the operation from its conditions. Pending maps to Provisioning, Issued to Succeeded, Failed to Failed with the condition message, and revocation to Canceled. A missing referenced request returns an error. The shared status helper owns persistence and optional notification.

#### SystemAdminCredentialDesiresCreator

[Source](../../backend/pkg/controllers/cluster/credentialrequest/creation/desires_creator.go) · **Trigger:** Credential request, named CSR/approval ApplyDesires and CSR ReadDesire; 1m.

Builds the Kubernetes CSR from `Spec.CertificateSigningRequestPEM` on the cached credential request. The [pending check](../../backend/pkg/controllers/cluster/credentialrequest/helpers.go#L23-L28) requires that none of Issued, Failed, AwaitingRevocation or Revoked is True. The issuance observer uses the same predicate. Neither syncer checks the request’s deletion timestamp in this predicate. Creates CSR/CSRApproval ApplyDesires and a CSR ReadDesire nested under the request.

Requires a cached nondeleting cluster with a Cluster Service ID, observed placement, a control-plane namespace and an available kube-applier client. The controller writes the CSR apply intent, namespaced approval apply intent and CSR read intent separately. Kube-applier performs the Kubernetes writes and mirrors the signing outcome.

#### SystemAdminCredentialIssuanceObserver

[Source](../../backend/pkg/controllers/cluster/credentialrequest/creation/issuance_observer.go) · **Trigger:** Credential request and mirrored reads; 1m.

For a cached pending request, the observer decodes the CSR from the [request-scoped ReadDesire](../../backend/pkg/kubeapplierhelpers/system_admin_credentials.go#L62-L82). Retained `Status.KubeContent` can supply this observation after an unsuccessful read. A missing CSR defers reconciliation. A True Denied or Failed CSR condition sets Failed on the request. Otherwise the observer waits for a nonempty certificate, stores it in `Status.SignedCertificate` and sets Issued. Decode and lister errors retry. The replacement uses the cached request’s ETag. A conflict defers the update until another reconcile. [Outcome checks](../../backend/pkg/controllers/cluster/credentialrequest/creation/issuance_observer.go#L118-L158)

#### SystemAdminCredentialPostIssuanceCleanup

[Source](../../backend/pkg/controllers/cluster/credentialrequest/deletion/post_issuance_cleanup.go) · **Trigger:** Credential request and all its ApplyDesire/ReadDesire children; 1m.

When the cached request has Issued=True or Failed=True, changes apply desires to Delete, waits for application and removes desire documents; retains the credential request for its consumers.

Cleanup requires cached provider placement and an available kube-applier client. Shared teardown live-lists every ApplyDesire under the request. A live GET returning NotFound resolves that item. For a present item, teardown converts a non-Delete intent to Delete, clears its SSA payload and conditions, and purges the document once `SuccessfullyDeleted=True`. Once every listed apply is resolved and the pass is error-free, teardown soft-deletes the reads. Cluster-deletion and revocation cleanup use the same parent-scoped helper. [Teardown ordering and error handling](../../backend/pkg/kubeapplierhelpers/desire_deletion.go#L60-L102) · [Per-apply completion](../../backend/pkg/kubeapplierhelpers/desire_deletion.go#L117-L158)

#### SystemAdminCredentialClusterDeletionCleanup

[Source](../../backend/pkg/controllers/cluster/credentialrequest/deletion/cluster_deletion_cleanup.go) · **Trigger:** Credential request and all its ApplyDesire/ReadDesire children; 1m.

When the cached request has `Status.DeletionTimestamp` set, requests Kubernetes deletion through ApplyDesires, waits, removes reads and deletes the request document.

Requires cached provider placement and an available per-management-cluster client; missing placement defers. It does not require a terminal request condition or separately check that the parent Cluster is deleting.

#### SystemAdminCredentialRevokedGC

[Source](../../backend/pkg/controllers/cluster/credentialrequest/deletion/revoked_gc.go) · **Trigger:** Credential request; 1h.

Deletes request documents at least 48h after the cached `Spec.CreationTimestamp`, irrespective of current status. Missing creation timestamps are skipped.

This is generic Cosmos soft-delete, not certificate revocation or desire teardown; it does not wait for the cleanup actors or use `ExpirationTimestamp`.

#### SystemAdminCredentialDispatchRevokeCredentials

[Source](../../backend/pkg/controllers/cluster/credentialrevocation/operations/dispatch_revoke_credentials.go) · **Trigger:** Active operation; 10s.

For the accepted revoke operation matching the cluster sentinel, creates a revocation document, references it from the operation and advances the operation to Deleting.

#### SystemAdminCredentialRevocationMarkRequests

[Source](../../backend/pkg/controllers/cluster/credentialrevocation/creation/revocation_mark_requests.go) · **Trigger:** Credential revocation; 1m.

For a live revocation not yet marked, live-lists credential requests and stamps deletion timestamps. Sets CredentialsMarkedForDeletion only after the marking succeeds.

Skips already-stamped requests; individual request Replace conflicts abort/retry the pass, while the final revocation-condition conflict is ignored. This records marking, not confirmed removal, and does not set request AwaitingRevocation/Revoked conditions.

A deletion-marked revocation is skipped. There is no request creation-time cutoff: the pass marks every unmarked request returned by the live list. Once `CredentialsMarkedForDeletion=True`, later passes do not rescan; the declared request interest does not add a request-event subscription to this revocation-only wrapper.

#### SystemAdminCredentialRevocationDesires

[Source](../../backend/pkg/controllers/cluster/credentialrevocation/creation/revocation_desires.go) · **Trigger:** Credential revocation and named revocation ApplyDesire/ReadDesire; 1m.

Waits for parent placement/namespace and creates CertificateRevocationRequest ApplyDesire and ReadDesire using the cached revocation’s revoke-operation suffix.

Skips a cached revocation with DeletionTimestamp, but does not separately reject a deleting cluster. Requires cached cluster with nonnil CS ID, observed placement, control-plane namespace and available kube-applier client; apply is ensured before read. The dispatcher derives a deterministic suffix from the operation ID (hyphens removed, truncated to 16 characters), tolerates create conflict, then separately stores the reference/Deleting status and transition time on the operation.

Desire creation does not wait for `CredentialsMarkedForDeletion`; marking and CRR creation can proceed independently. Both credential desire creators use [shared ensure helpers](../../backend/pkg/kubeapplierhelpers/desire_helpers.go): spec **or tags** drift replaces the desired fields and clears the entire observed status; create conflicts and replace precondition conflicts defer. CRR/CSR builders annotate the lowercased cluster owner; they do not directly call Kubernetes.

#### SystemAdminCredentialRevocationCompletion

[Source](../../backend/pkg/controllers/cluster/credentialrevocation/deletion/revocation_completion.go) · **Trigger:** Credential revocation and mirrored reads; 1m.

Observes the Kubernetes revocation result, records CertificatesRevoked and combines it with CredentialsMarkedForDeletion to set Complete and the deletion timestamp.

For a cached nondeleting revocation, the controller consults the mirror only while `CertificatesRevoked` is absent or non-True. It decodes retained `Status.KubeContent` from the [revocation-scoped ReadDesire](../../backend/pkg/kubeapplierhelpers/system_admin_credentials.go#L97-L117). It persists `CertificatesRevoked=True` after observing `PreviousCertificatesRevoked=True` on the mirrored revocation request. Once both that persisted condition and `CredentialsMarkedForDeletion=True` hold, a separate replacement sets Complete and starts teardown. The first replacement uses the cached ETag. The second uses the local revocation copy, so an ETag conflict can defer completion until the informer catches up. Marked request documents have their own cleanup lifecycle.

#### SystemAdminCredentialRevocationDeletion

[Source](../../backend/pkg/controllers/cluster/credentialrevocation/deletion/revocation_deletion.go) · **Trigger:** Credential revocation and all its ApplyDesire/ReadDesire children; 1m.

For revocations marked for deletion in the informer cache, tears down Kubernetes objects through Delete desires, removes the intents and deletes the revocation document. A missing cached provider document defers; an existing provider without `Status.ManagementClusterResourceID` returns an error. Client-resolution errors retry, while a nil resolved client defers.

#### SystemAdminCredentialOperationRevokeCredentialsPoll

[Source](../../backend/pkg/controllers/cluster/credentialrevocation/operations/operation_revoke_credentials.go) · **Trigger:** Active operation; 10s.

For a Deleting operation with a revocation reference, a live GET of the revocation document distinguishes pending work from completed teardown. After NotFound, the poller clears the cluster marker when its cached value matches the operation, then persists Succeeded separately. An ETag conflict defers the write. Teardown also serves cluster deletion, which marks credential children independently. [Cluster deletion marker](../../backend/pkg/controllers/cluster/deletion/cluster_credential_deletion_marker_controller.go#L91)

### Backend: validation instances

#### ClusterValidationAlwaysSuccessValidation

[Source](../../backend/pkg/utils/validationutils/always_success_validation.go) · **Trigger:** Cluster and default ServiceProviderCluster events, 1m Cluster resync.

Registered cluster validation instance, not an excluded example: always returns Passed/AsExpected without Azure access. The shared wrapper writes the named provider validation and applies the normal Passed cooldown; it is not evidence that other validations passed.

#### ClusterValidationAzureResourceProvidersRegistrationValidation

[Source](../../backend/pkg/utils/validationutils/azure_rp_registration_validation.go) · **Trigger:** Cluster and default ServiceProviderCluster events, 1m Cluster resync. Failed/Unknown results with a retry delay also schedule a requeue.

Uses FPA clients for the cluster subscription to GET `Microsoft.Authorization`, `Microsoft.Compute`, `Microsoft.Network` and `Microsoft.Storage` in that order. Only exact `Registered` passes; nil/other states are collected into `ResourceProvidersNotRegistered`. A client/GET error immediately returns Unknown/ReportError, even if an earlier provider was unregistered. Assumes stored subscription Properties/TenantId are nonnil. The wrapper writes the named provider validation; this controller does not register providers or perform Azure mutation.

#### ClusterValidationAzureClusterResourceGroupExistenceValidation

[Source](../../backend/pkg/utils/validationutils/azure_cluster_resource_group_existence_validation.go) · **Trigger:** Cluster and default ServiceProviderCluster events, 1m Cluster resync. Failed/Unknown results with a retry delay also schedule a requeue.

FPA GET of the cluster resource's own customer resource group, not the managed resource group. [IsResourceGroupNotFoundErr](../../backend/pkg/azure/client/errors.go) recognizes the exact Azure `ResourceGroupNotFound` error code, not every HTTP 404: that code yields Failed/ResourceGroupNotFound; other client/GET errors yield Unknown/ReportError. Successful GET passes without additional property checks. Assumes stored subscription Properties/TenantId are nonnil. The wrapper writes the named provider validation; no resource-group creation or Azure mutation.

#### ClusterValidationAzureClusterManagedIdentitiesExistenceValidation

[Source](../../backend/pkg/utils/validationutils/azure_cluster_mis_existence_validation.go) · **Trigger:** Cluster and default ServiceProviderCluster events, 1m Cluster resync. Failed/Unknown results with a retry delay also schedule a requeue.

Builds a UAI client as the cluster's Service Managed Identity (SMI), obtaining its credentials through the cluster MI dataplane URL. The specific SMI-identity-not-found sentinel yields Failed/ManagedIdentitiesNotFound and prevents checking other identities; other client errors yield Unknown/ReportError. GETs the stored control-plane and data-plane operator identities using the cluster-subscription client. Azure `ResourceNotFound` or typed HTTP 404 entries are collected; another error immediately returns Unknown, even after missing identities were found. Any collected missing identities fail; otherwise passes. This walks identities present in the maps, not an expected-operator inventory, and does not include the optional registry-pull identity (checked separately). Missing-identity message ordering follows map iteration. The wrapper writes the provider validation; no identity creation or Azure mutation.

#### ClusterValidationAzureClusterVnetIntegrationSubnetSizeValidation

[Source](../../backend/pkg/utils/validationutils/azure_cluster_vnet_integration_subnet_size_validation.go) · **Trigger:** Cluster and default ServiceProviderCluster events, 1m Cluster resync. Failed/Unknown results with a retry delay also schedule a requeue.

Skips when no integration subnet is configured. Otherwise uses the cluster's Service Managed Identity to GET it: typed Azure HTTP 404 yields Failed/SubnetNotFound; other client/read/prefix errors yield Unknown/ReportError. [Subnet helpers](../../backend/pkg/utils/validationutils/subnet_helpers.go) prefer nonnil plural prefixes, falling back to the singular prefix, and reject missing/invalid CIDRs. `totalUsableIPs` sums `max(0, 2^hostBits - 5)` **per prefix**, saturating at uint64 maximum; total below 6 fails `VnetIntegrationSubnetTooSmall`. This checks configured address-space size, not free IP availability, and does not subtract allocated IPs or deduplicate overlapping prefixes. The wrapper reconciles the provider validation; no Azure mutation.

#### ClusterValidationControlPlaneIdentitiesPermissionsClusterValidation

[Source](../../backend/pkg/utils/validationutils/control_plane_identities_permissions_cluster_validation.go) · **Trigger:** Cluster and ServiceProviderCluster; 1m resync, result-based internal cooldown/retry. The wrapper declares Subscription interest but does not attach its informer; it reads the live subscription during validation.

Reads the configured control-plane operator identities and checks their required actions on the NSG, parent virtual network, subnet and any attached route table. The [role helpers](../../backend/pkg/azure/azurehelpers/role_definitions.go) intersect configured role actions with the validator’s action list for each resource. The [role-definition cache](../../backend/pkg/azure/cachedreader/role_definitions.go) caches successes for six hours and errors for five minutes. The [decision helper](../../backend/pkg/utils/validationutils/identity_authorization_result.go) collects missing permissions. Missing permissions yield Failed, service or response errors yield Unknown, and a completed check with no missing permissions yields Passed. The wrapper records the validation result in Cosmos. Azure role assignment belongs to a separate controller.


#### ClusterValidationDataPlaneIdentitiesPermissionsValidation

[Source](../../backend/pkg/utils/validationutils/data_plane_identities_permissions_validation.go) · **Trigger:** Cluster and ServiceProviderCluster; 1m resync, result-based internal cooldown/retry. Subscription interest alone does not attach subscription events.

Checks the stored data-plane identities by principal ID against the NSG, parent virtual network, subnet and applicable NAT gateway or route table. It uses the same role-action selection as the [control-plane validator](#clustervalidationcontrolplaneidentitiespermissionsclustervalidation). Missing permissions fail validation, and lookup or check errors produce Unknown. The wrapper persists the result.


#### Shared node-pool validation gates

All eight node-pool validation instances in this section use 20 workers with a union cache barrier and no registration-time enable predicate. Their shared wrapper attaches NodePool/default ServiceProviderNodePool events; declared Cluster and Subscription interests do not attach parent/subscription event fanout, and attached content/desire handlers are filtered out. After the internal cooldown, each live-reads a nondeleting parent and node pool, requires a cached provider singleton, then live-reads Subscription **before** the validator can return Skipped. Neither a Cluster Service ID nor operation presence is required. These validation methods add no Azure-call deadline; the cached SKU reader has its separately described shared-fetch lifetime. Named provider conditions and child Controller status use Resources storage; no validator reserves quota, edits NSGs or gates the separate CS-create dispatcher directly.

#### NodePoolValidationAzureVMSizeSupportsEphemeralOSDiskValidation

[Source](../../backend/pkg/utils/validationutils/azure_nodepool_ephemeral_os_disk_validation.go) · **Trigger:** NodePool and default ServiceProviderNodePool; 1m resync, result-based internal cooldown/retry.

Skips non-ephemeral disks. Requires subscription tenant ID and a SKU from [FPAVirtualMachineResourceSKUsCachedReader](#fpavirtualmachineresourceskuscachedreader). Missing tenant, lookup failure or absent capability yields Unknown/ReportError. [Capability lookup](../../backend/pkg/utils/validationutils/resource_sku_capabilities.go) ignores nil entries and compares names case-insensitively; only a case-insensitive `True` value passes, any other present value fails `EphemeralOSDiskNotSupported`. It does not validate disk capacity/placement or reserve capacity. The validation wrapper persists/removes the provider condition; no Azure mutation.

#### NodePoolValidationAzureNodePoolPremiumOSDiskValidation

[Registration](../../backend/pkg/controllers/nodepool/registration.go#L285-L302) starts 20 workers with union cache sync. The [named wrapper](../../backend/pkg/controllers/nodepool/validation/nodepool_validation_controller.go#L97-L192) uses NodePool and default ServiceProviderNodePool events and a one-minute primary resync. After cooldown it requires live nondeleting Cluster and NodePool records, the cached provider singleton and a live Subscription.

The [validator](../../backend/pkg/utils/validationutils/azure_nodepool_premium_os_disk_validation.go#L43) checks the effective `Properties.Platform.OSDisk.DiskStorageAccountType`. When the live read [decodes an older Cosmos record](../../arohcp-cosmos-client/storage/cosmosstorageutils/convert_generic.go#L122-L125), [NodePool.EnsureDefaults](../../arohcp-cosmos-client/api/coreapi/types_nodepool.go#L262-L268) fills an empty field with `Premium_LRS` in memory. Any other effective value skips validation and removes its prior condition. For a premium disk it requires a nonempty subscription tenant and looks up the pool's subscription, location and VM size through the [shared FPA SKU reader](#fpavirtualmachineresourceskuscachedreader). The [capability helper](../../backend/pkg/utils/validationutils/resource_sku_capabilities.go#L119) matches `PremiumIO` and its value case-insensitively. A present `True` passes with `AsExpected`. Any other present value fails with `PremiumOSDiskNotSupported`. Missing tenant, a lookup error, or no usable capability yields `Unknown/InternalError` with controller error reporting.

The wrapper writes `ServiceProviderNodePool.Status.Validations[AzureNodePoolPremiumOSDiskValidation]` under the shared [retry and transient-Unknown rules](#clustervalidation--nodepoolvalidation). [NodePoolRequirementsValidAggregator](../../backend/pkg/controllers/nodepool/status/nodepool_requirements_valid_aggregator.go#L105-L112) consumes the recorded condition. The [SKU reader](../../backend/pkg/azure/cachedreader/virtual_machine_resource_skus_cached_reader.go#L167-L205) checks the pool location against the backend region and selects the exact VM-size name from the cached list. Cluster Service dispatch and ARM lifecycle monitors do not consume the premium condition. [Status flow](#node-pool-premium-os-disk-validation)

#### NodePoolValidationAzureNodePoolVMQuotaValidation

[Source](../../backend/pkg/utils/validationutils/azure_nodepool_vm_quota_validation.go) · **Trigger:** NodePool and default ServiceProviderNodePool; 1m resync, result-based internal cooldown/retry.

Uses autoscaling **Max**, otherwise fixed replicas; nonpositive count skips. Requires subscription tenant, SKU family and positive parsed `vCPUs` capability. FPA Compute Usage pages are searched for case-insensitive family and regional `cores` entries, skipping malformed entries and stopping once both are found. Missing/error data yields Unknown/ReportError. Checks the **full requested count × vCPUs**, not incremental growth, against each `Limit - CurrentValue`; either shortfall fails `InsufficientVMQuota` with both shortfalls combined. Already-running node-pool usage is not subtracted from the request, so this is not a scale-delta or capacity-reservation check. The wrapper writes the provider validation; no Azure mutation.

#### NodePoolValidationAzureNodePoolAvailabilityZoneValidation

[Validation](../../backend/pkg/utils/validationutils/azure_nodepool_availability_zone_validation.go) · [Named wrapper](../../backend/pkg/controllers/nodepool/validation/nodepool_validation_controller.go) · [Registration](../../backend/pkg/controllers/nodepool/registration.go) · [Run dispatch](../../backend/pkg/app/controller_registry.go).

Uses the shared node-pool validation trigger, cache barriers, nondeleting-resource
gates, persisted validation result and inherited Controller status contract; twenty
workers and 1m primary NodePool resync. Reads the requested availability zone, VM
size and location, subscription tenant metadata and the FPA SKU cache. No requested
zone produces Skipped/NotApplicable. Missing tenant, failed SKU lookup or missing
location info produces Unknown/InternalError with error reporting. No advertised
zones, an unlisted requested zone, or a matching zone restriction produces
Failed/AvailabilityZoneNotSupported; otherwise Passed/AsExpected. Only the requested
zone's restrictions matter. The cached SKU's first location entry is used (the SKU
reader filters by location). This performs no VM deployment. Its validation result
joins requirements aggregation; this adds neither a frontend transaction nor a
new direct node-pool operation-completion gate.

#### NodePoolValidationAzureNodePoolEncryptionAtHostValidation

[Source](../../backend/pkg/utils/validationutils/azure_nodepool_encryption_at_host_validation.go) · [Registration](../../backend/pkg/controllers/nodepool/registration.go) · **Trigger:** NodePool and default ServiceProviderNodePool; 1m resync, result-based cooldown/retry through the [shared validation wrapper](#clustervalidation--nodepoolvalidation). Registered with 20 workers and a cache-sync barrier. Parent-cluster/subscription interest does not attach parent/subscription informer events.

Requires live nondeleting cluster and node pool, cached provider singleton and live subscription. Skips and removes its condition when `Properties.Platform.EnableEncryptionAtHost` is false. Otherwise requires nonempty subscription tenant, the region/VM-size SKU from the [FPA SKU cache](../../backend/pkg/azure/cachedreader/virtual_machine_resource_skus_cached_reader.go), and an `EncryptionAtHostSupported` capability. [Capability lookup](../../backend/pkg/utils/validationutils/resource_sku_capabilities.go) compares names and the `True` value case-insensitively. A nil SKU or no matching capability with nonnil name/value yields Unknown/ReportError. Any present value other than `True`, including an empty or malformed string, means unsupported rather than Unknown; the feature read below still runs before the final outcome is selected.

The [FPA features client](../../backend/pkg/azure/client/fpa_client_builder.go) reads `Microsoft.Compute/EncryptionAtHost` registration for the customer's subscription. Missing properties/state, client construction or GET errors yield Unknown/ReportError. A present unsupported capability still reaches the feature GET; read errors can therefore mask the capability failure as Unknown. With valid observations, unsupported SKU or a state other than case-insensitive `Registered` yields Failed/EncryptionAtHostNotSupported, combining both failures when present; otherwise Passed. Writes only its named `ServiceProviderNodePool.Status.Validations` condition and inherited Controller status. RequirementsValid aggregates it, but neither CS creation nor ARM create/update completion consumes it as a gate. It does not register the feature or mutate VM/disk resources.

#### NodePoolValidationAzureNodePoolDiskEncryptionSetValidation

[Source](../../backend/pkg/utils/validationutils/azure_nodepool_disk_encryption_set_validation.go) · [Registration](../../backend/pkg/controllers/nodepool/registration.go#L243-L260) · **Trigger:** NodePool and default ServiceProviderNodePool events, 1m primary resync and [shared result-based cooldown/retry](#shared-node-pool-validation-gates).

After the shared live parent, pool and subscription reads and cached provider check, an unset `Properties.Platform.OSDisk.EncryptionSetID` skips validation and removes its condition. A configured set is checked regardless of the permission-validation tag or subscription feature. A different subscription (case-insensitive comparison) fails before any Azure call. Otherwise the [service-managed identity client](../../backend/pkg/azure/client/smi_client_builder.go#L166-L172) gets the set by resource group and name in the pool subscription. A typed Azure 404 fails with `DiskEncryptionSetNotFound`. Client construction errors, other GET errors, missing properties or missing location yield Unknown with reconcile-error reporting.

A set passes with provisioning state exactly `Succeeded` and location equal to the node pool’s region ignoring case. A missing or different provisioning state and a region mismatch are checked together; either fails with `DiskEncryptionSetNotValid`. The wrapper reconciles `ServiceProviderNodePool.Status.Validations[AzureNodePoolDiskEncryptionSetValidation]` and its own child Controller status. [RequirementsValid](#nodepoolrequirementsvalidaggregator) consumes the recorded condition. The [create-operation check](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_create_checks.go#L137-L175) selects the separate opt-in permissions condition by name. Neither CS dispatch nor ARM completion waits for this Azure resource check. [Validation cases](../../backend/pkg/utils/validationutils/azure_nodepool_disk_encryption_set_validation_test.go)

#### NodePoolValidationAzureNodePoolDiskEncryptionSetPermissionsValidation

[Source](../../backend/pkg/utils/validationutils/nodepool_disk_encryption_set_permissions_validation.go) · [Registration](../../backend/pkg/controllers/nodepool/registration.go) · **Trigger:** NodePool and default ServiceProviderNodePool; 1m resync, result-based cooldown/retry through the [shared validation wrapper](#clustervalidation--nodepoolvalidation). Registered with 20 workers and a cache-sync barrier. Parent-cluster/subscription changes alone do not enqueue it.

The wrapper reads the nondeleting parent and pool live, gets the cached provider and reads the subscription live. The permission check requires registration of the subscription feature `ExperimentalReleaseFeatures`, the pool tag `aro-hcp.experimental.nodepool.validate-disk-encryption-set-permissions=true` (name and value compared case-insensitively), and a nonnil `Properties.Platform.OSDisk.EncryptionSetID`. When any of the three predicates is false, the validation returns Skipped and the wrapper removes its condition. [Applicability predicate](../../backend/pkg/utils/validationutils/nodepool_disk_encryption_set_permissions_validation.go#L153-L165)

Checks the service-managed identity and the CAPZ control-plane identity for effective `Microsoft.Compute/diskEncryptionSets/read` permission on the configured disk encryption set. An allowed decision for both identities passes. A missing permission fails the check. Incomplete identity data or a service error produces Unknown, including when an earlier check found a missing permission. Azure resources and role assignments are unchanged.

The [shared wrapper](../../backend/pkg/controllers/nodepool/validation/nodepool_validation_controller.go#L195-L225) updates the named provider condition on Passed or Failed and removes it on Skipped. It can write an initial Unknown immediately. For an existing condition, it suppresses Unknown while the count is ten or less. Passed and Failed reset the count. Skipped leaves the count intact. [Suppression rule](../../backend/pkg/controllers/nodepool/validation/nodepool_validation_controller.go#L260-L282)

RequirementsValid aggregates the stored condition with the other validations. [OperationNodePoolCreate](#operationnodepoolcreate) checks applicability independently and consumes only the named permission condition, with a 30-minute failure grace. This is an operation-completion gate, not a prerequisite to CS POST. Node-pool update does not consume it. Recovery can unblock an in-progress creation; an already terminal failed operation needs a new request rather than automatic reopening.

#### NodePoolValidationAzureNodePoolNSGBasedRequiredConnectivityValidation

[Source](../../backend/pkg/utils/validationutils/azure_nodepool_nsg_based_required_connectivity_validation.go) · **Trigger:** NodePool and default ServiceProviderNodePool; 1m resync, result-based internal cooldown/retry.

Uses the parent cluster's Service Managed Identity, MI dataplane identity URL and subscription for subnet/NSG clients. Worker subnet is the NodePool subnet if set, otherwise the cluster subnet. Reads worker prefixes even without an attached NSG; when present, checks outbound TCP 443/6443 from worker to the parent cluster subnet. If an integration subnet is configured and has an NSG, checks inbound TCP 8443/443 from worker to integration. Missing integration subnet configuration skips only that inbound check; no attached NSG skips that side's rules. The NSG client is acquired lazily and reused within the validation, but separate subnet/NSG client construction can each perform an SMI credential exchange. Client/read/prefix/evaluation errors yield Unknown/ReportError, even after earlier outbound violations; otherwise any violations yield Failed/AzureNodePoolNSGBlocksRequiredConnectivity, none Passed. The shared wrapper reconciles the provider condition; no rules or other Azure resources are mutated.

`listNSGSecurityRules` combines custom and default rules. `convertSecurityRules` ignores nil/wrong-direction entries, defaults missing access to Deny and protocol to wildcard, and prefers plural fields. The [evaluator](../../backend/pkg/utils/validationutils/nsg_evaluator.go) checks all source/destination port syntax, builds every worker-prefix × destination-prefix × required-port path and walks rules in stable ascending priority. A matching Allow covering the destination succeeds; partial destination Allows can union-cover it before a matching Deny. Otherwise the Deny fails the path; exhausting rules without covering Allow also fails. IPv4/IPv6 range helpers merge overlapping/adjacent destination ranges. Diagnostics identify direction, path, ports and blocking rule/priority, or missing Allow.

This is a **limited static rule model, not an end-to-end connectivity probe**: TCP/wildcard only; source prefixes need only overlap the worker subnet, not cover it, and source ports are syntax-checked/reported but not used to match traffic. Any/VirtualNetwork are recognized; Internet and other unparsed service tags do not match these subnet paths. Application security groups are not represented, invalid rule address strings are ignored, and cross-family prefix pairs are not filtered from the path product. An Allow limited to a source-address subset or source port can therefore satisfy this model without establishing access from every worker/source port. Routes, NIC-level NSGs and runtime traffic are not observed. These source-level limits do not establish that a particular live network is reachable or blocked.

#### ClusterValidationContainerRegistryPullCredentialsPermissionValidation

[Source](../../backend/pkg/utils/validationutils/container_registry_pull_credentials_permission_validation.go) · **Trigger:** Cluster and ServiceProviderCluster; 1m resync, result-based internal cooldown/retry. Subscription interest alone does not attach subscription events.

Validates that the CAPZ control-plane operator identity has `Microsoft.ManagedIdentity/userAssignedIdentities/assign/action` permission on the customer's container registry pull managed identity. Skipped if no pull MI is configured; fails if pull MI is in a different subscription than the cluster (cross-subscription not yet supported). Uses Azure CheckAccess V2 API to verify permission. Writes the corresponding service-provider `Status.Validations` condition through its controller-specific Resources storage client and RU budget; no Azure mutation.

Requires a configured CAPZ identity. A lookup error on the pull identity yields Failed/ManagedIdentityNotFound. Client creation, CAPZ lookup, missing identity or tenant data, and CheckAccess errors produce Unknown. The validator checks the CAPZ principal’s effective assign/action on the pull identity. An allowed decision passes. Otherwise it reports PermissionDenied. The validator only observes Azure permissions.

### Backend: billing, repair, diagnostics and caches

#### CreateBillingDoc

[Source](../../backend/pkg/controllers/billing/create_billing_doc.go) · **Trigger:** Cluster; 1m.

Requires Succeeded provisioning, a ClusterUID and no billing reference. Creates a Billing-container document and sets cluster `BillingDocumentCosmosID`.

Rechecks those gates after a live cluster GET; there is no separate deletion guard. Looks up the live cluster’s UID in the billing cache. A cached record supplies the link directly. A nil result triggers a live billing GET by UID. Either lookup can supply an existing record regardless of its cutoff or stored ARM ID. New documents store the cluster UID as `ID` (not a separate `ClusterUID` field), plus the subscription ID, the cluster’s creation time (a nil CreatedAt on the stored SystemData uses the clock, and a zero result fails creation), configured location, optional tenant from the live subscription and managed-group resource ID constructed from `CustomerProperties.Platform.ManagedResourceGroup`. An empty configured managed-group name is an error before creation, not a fallback to the customer resource group. Billing creation and cluster ETag Replace are separate writes, not an atomic transaction; retries can adopt the already-created billing document. Existing documents are not rewritten. The registration declares Subscription interest but attaches no Subscription informer or parent-to-cluster fan-out; subscription changes alone do not enqueue this actor. Attached provider/content/desire events are filtered out, leaving Cluster events and resync. The registration's 60 seconds is an informer resync, not a cooldown: the [Cluster wrapper](../../backend/pkg/utils/controllerutils/cluster_watching_controller.go) returns a nil cooldown checker and does not delegate to the billing syncer's otherwise-unused checker. Its inherited Controller status writes remain separate from billing creation.

The Billing document also exposes optional `lastBillingTimeOfVMEvent` (compute
batch-processing watermark) and `lastBillingTimeOfMngtEvent` (end of the last processed hosting interval)
timestamps. The [stored API contract](../../arohcp-cosmos-client/storage/billingcosmosstorage/types_billingdocument.go)
assigns these fields to the external HCP Billing service after successful usage
processing; that service's write implementation is outside this checkout.
ARO-HCP preserves them in typed reads, informer deep copies and diagnostic
snapshots. An absent watermark remains nil.

#### ReconcileBillingManagedResourceGroup

[Source](../../backend/pkg/controllers/billing/reconcile_billing_managed_resource_group.go)
· [Registration and billing event adapter](../../backend/pkg/controllers/billing/registration.go)
· **Trigger:** Cluster events plus Billing add/update events mapped from the billing
document's `ResourceID` to the owning cluster key. Both have a one-hour resync;
20 workers, no union-informer dependency. Billing deletion has no adapter handler.

Billing [object metadata](../../arohcp-cosmos-client/storage/billingcosmosstorage/types_billingdocument.go)
uses the Cosmos ETag as Kubernetes `ResourceVersion`, so changed billing records
reach update handlers without waiting for the resync period. This is event
delivery metadata, not a second resource identity or an extra controller.

**Gates and reads:** cached cluster must exist with an ID, no deletion timestamp,
provisioning state other than Deleting and a nonempty billing link. The link must
equal its nonempty ClusterUID. The cached linked billing document must exist,
have nil `DeletionTime` and a resource ID equal to the cluster ARM ID ignoring
case. Invalid/ambiguous identity is logged and skipped, not repaired by guessing.
Missing linked billing data waits for its informer event; neither object is
live-read to recheck these gates.

**Effect:** derive the canonical managed-resource-group ARM ID from the cluster's
subscription and configured managed-group name, compare the stored string exactly,
then PATCH only `/managedResourceGroup` in the Billing container. The
[patch helper](../../arohcp-cosmos-client/storage/billingcosmosstorage/types_billingdocument.go)
requires absent/null `deletionTime` server-side, preserving closed records and
external billing watermarks. An unset configuration clears stale metadata to an
empty string and returns a configuration error; it never substitutes the customer RG.

**Completion/retry:** an equal value needs no write. A missing target is tolerated;
configuration errors and patch conflicts/errors use wrapper retries against
refreshed listers. Successful equality with valid configuration completes the
pass. No Azure resource group is created/moved/deleted, and the Resources cluster
is not modified by this domain syncer. Inherited Controller status is separate.

#### OrphanedBillingCleanup

[Source](../../backend/pkg/controllers/billing/orphaned_billing_cleanup.go) · **Trigger:** Global billing sweep; 60m.

Uses billing and cluster informer caches, not a live cluster recheck. Skips closed
documents and invalid billing identity (empty document ID, nil resource ID or
subscription mismatch). A cached missing cluster is an orphan candidate. When a
cluster exists, its link to this document keeps it active; a nonempty ClusterUID
with `BillingDocumentCosmosID == ClusterUID` pointing to a different document
establishes an orphan candidate. Missing/conflicting linkage is not sufficient
evidence: billing creation precedes the cluster-link write, and ARM IDs can be reused.

The first orphan observation persists `OrphanedSince`; a missing/zero value starts
the clock. A continuing candidate waits at least 24 hours without resetting it.
After that grace period, `DeletionTime` is the current confirmation time, not the
old observation time. A present/ambiguously linked cluster clears an existing
candidate timestamp; invalid billing identity leaves it untouched. These patches
require absent/null `deletionTime` on the server. No ETag or cross-container
transaction is used and no history is physically deleted. A 404 is a no-op;
other failures retry. The global queue runs immediately and hourly with jitter
after cache sync; errors use rate-limited retries, not a separate event watch.

#### PendingCleanup

[Source](../../backend/pkg/controllers/cluster/placement/pending_cleanup_controller.go) · **Trigger:** Management cluster; 10m.

For management clusters with pending reservations, removes entries whose service-provider cluster disappeared or whose effective placement points elsewhere (observed placement takes precedence over Spec). For unresolved placement, releases reservations when the cached cluster is deleting or terminal; keeps them while creation is active or the cluster is missing from cache. `CapacityReportingController`, separately, removes reservations once observed.

The scheduling document, provider clusters and clusters are cached inputs. Nil
reservation IDs are dropped. Only management-cluster events and their 10m resync
are attached; declared scheduling/Cluster/provider interests do not add watches.
The management-cluster wrapper first checks cached parent existence and maintains
a separate Controller status record. Changed reservation lists replace
`ManagementClusterScheduling.Status.PendingAssignedClusters`; an empty list is
normalized to nil, unchanged lists skip writes, and read/write errors retry.
This actor neither changes cluster placement nor deletes external resources.

#### CosmosMigration

[Source](../../backend/pkg/controllers/cosmosmigration/cosmos_migration.go) · **Trigger:** Subscription; once per process/key.

Lists operations and reads each one through the TTL guard. Live-reads and reserializes subscription documents, clusters and their Controller/ManagementClusterContent/provider documents, node pools and the same child types, external auth and its Controller documents, plus cluster-scoped DeploymentStackDesires in AzureResources and cluster/node-pool kube-applier desires when their client resolves. This is an explicit traversal, not every possible descendant: credential subtrees, provider external-auth documents and other desire scopes are not traversed here. Positive-TTL documents are skipped to avoid resetting expiry; GET NotFound is skipped and conflicts/precondition failures re-read/retry up to three attempts. List/item errors are joined while other branches continue. Missing provider, placement or management-cluster registration still skips desire migration without an error. A provider GET error other than NotFound or a client-resolution error is instead accumulated, skips the remaining nested migration for that cluster, and prevents recording successful subscription completion. Successful completion is remembered in-process, so desires skipped without an error are not retried for that subscription until restart. Five workers, 5m resync/cooldown; one-shot `MigrateAllSubscriptionsOrDie` is not the production launch path.

Only the Subscription informer is attached: the declared descendant interests do not independently enqueue migrations. A cached missing subscription suppresses the pass. Desired-state traversal covers DeploymentStackDesire, ReadDesire and ApplyDesire (including `Spec.Type=Delete`); malformed desires with nil/empty ResourceID names are skipped. The shared TTL selector currently excludes every nonnil Operation from replacement, independent of operation status. Reserialization also uses normal replacement metadata/ETag handling; it is not an atomic whole-subscription transaction or a new external provisioning step.

#### CosmosRolloutVersionMigration

[Source](../../backend/pkg/controllers/cosmosmigration/rollout_version_migration.go) | [Startup](../../backend/pkg/controllers/cosmosmigration/registration.go) | **Trigger:** Rollout informer via `NewControlPlaneVersionRolloutWatchingController`; channel key, five workers, 5m resync/cooldown.

Independently live-reads and replaces each Fleet rollout to persist the normalized
`Spec.Version`, even if already present. It has no subscription dependency and
leaves the subscription-scoped `CosmosMigration` unchanged. ETag-guarded replacement
preserves selection and status; conflicts/precondition failures re-read and retry
up to three attempts per reconcile. Not-found is a no-op, not a recreation.
Only successful replacement records in-memory completion for that key, once per
process; other errors retry. No child Controller documents or external writes.

An older writer can drop the unknown field after migration. Read compatibility
still fills it, but this controller does not rewrite an already-completed key
again in the same process; a later ordinary replacement or process restart can
persist it again.

#### DeleteOrphanedCosmosResources

[Source](../../backend/pkg/controllers/mismatch/delete_orphaned_cosmos.go) · **Trigger:** Subscription; 60m.

Scans Resources, AzureResources and kube-applier documents and deletes orphaned children using a stateless, crash-safe snapshot-and-grace guard. The injected passive clock captures `sweepStart` once immediately before the subscription's `ListRecursive` snapshot. Documents whose parent is in that snapshot are kept. The [age check](../../backend/pkg/controllers/mismatch/delete_orphaned_cosmos.go#L246-L274) uses `systemData.createdAt` when the properties decode and contain that field. Otherwise it uses the document’s Cosmos `_ts` as Unix seconds. A recent modification can therefore keep an older document inside the grace period. [Timestamp and cutoff cases](../../backend/pkg/controllers/mismatch/delete_orphaned_cosmos_test.go#L288-L336) Documents newer than `sweepStart - 2 hours` are kept, since their parent may post-date the snapshot. Older documents (including those exactly at the cutoff) whose parent is absent from the snapshot are deleted without another parent read. Time arithmetic does not convert the clock reading to UTC; UTC is used only for logging.

No process-local orphan observations are needed: every sweep obtains a fresh Resources snapshot, so eligible orphans can be deleted in a single sweep even across controller restarts or crash-loops. An unavailable per-management-cluster client remains an expected transient condition: its scan is skipped without a reconciliation error or immediate subscription requeue. Unexpected client, list, iterator or delete errors are still returned. Invalid documents without a resource ID retain their separate cleanup path.

Resources scanning excludes Cluster roots, resources outside the subscription's resource-group prefix and foreign provider namespaces; it orders IDs by descending string length (then lexical order), which puts descendants before their own ancestors but is not a global depth sort, without changing the parent snapshot. Invalid Resources documents are logged/skipped here, whereas invalid kube-applier documents with no ResourceID are directly deleted by Cosmos ID without the age guard. Desire retirement uses generic soft-delete and does not delete Kubernetes targets. Hourly subscription enqueueing spreads work over 48 minutes; incomplete scans return collected errors for rate-limited retries.

Ten workers process subscription keys after Subscription/ManagementCluster cache synchronization. The enqueue callback runs immediately, then on a 60m interval with 10% jitter: the final `false` passed to [the pinned `JitterUntilWithContext` implementation](../../vendor/k8s.io/apimachinery/pkg/util/wait/backoff.go#L222) means **non-sliding**, not delayed first execution, despite the local comment. Each callback schedules subscription index `i` after `i * (48m / subscription count)`; no stable sort or guarantee that all work drains before the next callback is enforced. The resource snapshot must finish successfully before any sweep deletes; per-management-cluster desire scans can already have deleted earlier rows when a later iterator error is returned. Generic deletion point-reads and ETag-replaces the child into a TTL tombstone, but does not recheck the parent or the snapshot age decision.

The separate AzureResources sweep compares parent existence with the completed
Resources subscription snapshot, using the same two-hour guard and captured
`sweepStart`. Nil client/CRUD skips this container; invalid or parentless IDs are
logged and retained. Eligible rows are retired by stored partition key/Cosmos ID,
with item and iterator errors accumulated. No Azure deletion is requested.

#### MissingResourceID

[Source](../../backend/pkg/controllers/mismatch/missing_resource_id.go) · **Trigger:** Global sweep; 60m.

Logs documents missing resource IDs; deletes only those whose nonempty resource type contains controller or operation. Reports sweep errors and waits for the next sweep instead of immediate requeue.

The global Resources query matches missing or JSON-null `resourceID`, not an empty string; `ListAll` follows continuation tokens in 100-item pages and must complete before logging/deleting rows. The type predicate is a case-insensitive substring test, not an exact resource-type allowlist, and has no age guard. Deletes use the stored partition key/Cosmos ID and generic soft-delete; other types are logged and retained. Twenty registered workers share one queue key, enqueued immediately and then hourly with 10% sliding jitter. No informer callbacks or Controller status documents are attached/written by this standalone controller; even sweep errors return nil to the queue.

#### ClusterServiceMatchingClusters

[Source](../../backend/pkg/controllers/mismatch/cluster_service_cluster_matching.go) · **Trigger:** Global sweep; 60m.

The [orphan sweep](../../backend/pkg/controllers/mismatch/cluster_service_cluster_matching.go#L119-L165) gives the paginated Cluster Service list a 5m budget. For each unmatched cluster, it requires a creation timestamp at least one hour old and the presence of the Azure block. It uses the block’s subscription, resource group and resource name to locate the Resources cluster. Only a live Cosmos not-found result allows the Cluster Service DELETE, which has its own 15s budget. The sweep makes no Cosmos domain write. [Per-item checks and delete](../../backend/pkg/controllers/mismatch/cluster_service_cluster_matching.go#L168-L220)

Twenty registered workers share one global key, queued immediately and then hourly with 10% sliding jitter after the Subscription cache barrier. Lists Cosmos clusters live for cached subscriptions and indexes confirmed CS IDs preferentially, otherwise pending IDs; duplicate IDs in either inventory abort the scan. Matching is by exact stored CS href string. The live recheck keeps any Cosmos cluster found at the CS Azure metadata path, without comparing its CS ID. Per-item metadata/read/delete failures log and continue. Cosmos inventory errors return to the rate-limited queue. Cluster Service inventory errors also retry unless the error contains `no healthy upstream`, which the controller logs and suppresses. DELETE success means the request succeeded, not observed completion of external teardown. This standalone controller writes no Controller status document.

#### CSStateDump

[Source](../../backend/pkg/controllers/datadump/cs_state_dump.go) · **Trigger:** Cluster; 1m.

Reads cluster and node-pool records from informer-backed listers to obtain their Cluster Service IDs, then logs Cluster Service state with a 15s cluster GET and a separately bounded 2m node pool List. No domain mutation.

Only Cluster events enqueue it. NodePool interest is declared but its informer is not attached; the NodePool lister adds a cache barrier, not an event handler. The wrapper's attached ServiceProviderCluster and ManagementClusterContent events are filtered out, and kube-applier informers are intentionally absent. The active-operation-prioritizing cooldown gates each pass (10s with active cluster operations or lookup errors, otherwise 5m; separate process-local timers), including changed events. Missing cluster/CS ID skips; fetch, serialization and list errors are logged best-effort and SyncOnce returns nil rather than triggering error retries. CS node pools are indexed by lowercased HREF; only cached node pools with CS IDs are logged. No external-auth fetch is made by this controller despite the shared serializer supporting that type. The shared cluster wrapper can still write its child Controller reconcile status; the diagnostic syncer does not write domain state.

#### FPAVirtualMachineResourceSKUsCachedReader

[Source](../../backend/pkg/azure/cachedreader/virtual_machine_resource_skus_cached_reader.go) · **Trigger:** On-demand cache miss; 20 registered workers.

Uses lowercased tenant/subscription keys in a 30-entry expiring LRU. Successful lists remain for 1h, errors for 5m; hits neither refresh nor extend TTL. Misses enqueue and poll every 100ms under the caller's context; the shared Azure fetch uses the worker's Run context, so cancelling a caller does not cancel that fetch. The controller must be running to fill a cold cache. SyncOnce skips a now-warm entry and caches both success and errors, returning nil even on list failure.

Requires caller location to match the deployed region case-insensitively, sends a region-filtered FPA Resource SKUs list, and retains only exact `virtualMachines` resource types. VM-size lookup is case-sensitive and returns shared cached objects. No proactive periodic refresh, Cosmos domain write, Controller status record or Azure mutation; worker reconciliation increments its reconcile metric. This cache's freshness is distinct from a validator's longer Passed cooldown.

#### HCPAlertEpisodesCachedReader

The backend [validates](../../backend/pkg/apis/config/v1/types_azure_runtime_config.go#L74-L85) a regional HCP Azure Monitor workspace ID of type `Microsoft.Monitor/accounts` even when the optional Kusto endpoint is empty. With a configured endpoint, the [backend identity wiring](../../backend/pkg/app/backend_identity_wiring.go#L61-L67) constructs a query client. A configuration or client-construction error stops backend startup. A later query failure affects the alert snapshot. The [controller context](../../backend/pkg/app/controller_context.go#L56-L63) creates one shared reader. Both [reader registration](../../backend/pkg/controllers/cluster/registration.go#L1398-L1408) and [metrics registration](../../backend/pkg/controllers/metrics/registration.go#L117-L136) require that reader. Without it neither launches.

On leader startup the reader [queries and refreshes](../../backend/pkg/controllers/cluster/alertepisodes/cached_reader.go#L192-L225) immediately, then on a one-minute sliding interval with 10% jitter and a 30-second query timeout. It reads Prometheus Fired/Resolved events in `MonitoringEvents.alertEvents` for the configured workspace, groups by alert ID and keeps unresolved episodes and valid resolutions newer than 48 hours. The [response check](../../backend/pkg/controllers/cluster/alertepisodes/complete_query.go) caps the body at 64 MiB and requires a complete, uncancelled dataset without frame errors before replacing the snapshot. The [index](../../backend/pkg/controllers/cluster/alertepisodes/cached_reader.go#L248) skips unusable rows and customer-cluster alerts labelled `hostedcontrolplane`.

A successful refresh atomically publishes the regional snapshot and advances `backend_hcp_alerts_last_refresh_time_seconds`. A successful empty snapshot satisfies the first-sync barrier. Failure retains the previous snapshot and gauge, and the loop tries again. This reader uses no Cosmos client, persists no controller status and never modifies the alert source. [Snapshot tests](../../backend/pkg/controllers/cluster/alertepisodes/cached_reader_test.go) · [Response tests](../../backend/pkg/controllers/cluster/alertepisodes/complete_query_test.go)

### Backend: metrics instances

The [registration bindings](../../backend/pkg/controllers/metrics/registration.go)
and [shared controller](../../backend/pkg/controllers/metrics/metrics_controller.go)
define the following instances and event processing.

All eight registrations use one worker per controller and the shared metrics wrapper: add/update/delete events enqueue lowercased resource-ID keys, including bounded tombstone unwrapping (32 levels). Cache sync precedes processing; a missing or wrong-typed indexed object invokes handler deletion. Indexer errors retry with rate limiting; handler Sync methods return no error. None writes Cosmos domain state or mutates Azure/Cluster Service/Kubernetes. Seven instances inherit the primary informer’s default resync. ClusterUpgradeNewAlertMetrics requests one minute because its second input changes independently of provider events. ClusterVersionMetrics additionally waits for kube-applier cache sync but watches only provider-cluster events, not ReadDesire events directly.

Cluster/NodePool/ExternalAuth handlers replace the provisioning-phase gauge and expose CreatedAt as Unix seconds, removing the creation-time series when absent/zero. Cluster info uses observed placement for its management-cluster label but desired placement for Initializing/Scheduled phase; prior labels are cleared before replacement.

#### OperationLifecycleMetrics

The [registration](../../backend/pkg/controllers/metrics/registration.go#L36-L49) watches all operations, including terminal records, with the [one-hour informer resync](../../internal/database/informers/coreinformers/informers.go#L506-L512). It reads subscriptions through a lister. A subscription change does not itself enqueue the operation. The [worker](../../backend/pkg/controllers/metrics/metrics_controller.go#L138-L151) records the start of its leader run before waiting for cache sync. The [handler](../../backend/pkg/controllers/metrics/operation_lifecycle_metrics_controller.go#L167-L251) skips missing target IDs, missing operation IDs and empty tenant IDs, including implicit cascade operations. Its counters aggregate by resource type, request type and subscription type, with terminal phase on completion.

Per retained Cosmos document key, `backend_resource_operation_started_total` counts a start at or after the run boundary once. `backend_resource_operation_total` counts a Succeeded, Failed or Canceled record once if it started this term **or** transitioned at or after that boundary. This includes a DELETE started this term whose billing cutoff predates the boundary. A previous leader’s in-flight request can contribute only a terminal count here. `backend_resource_operation_duration_seconds` observes transition minus start only for nonzero, ordered timestamps. Deletion from the cache releases the deduplication keys. Clock skew at handoff, delayed informer delivery and the first scrape of a new leader affect interpretation.

The handler classifies a subscription with the [registered `ExperimentalReleaseFeatures` AFEC](../../arohcp-cosmos-client/api/coreapi/subscription.go#L109) as internal. A subscription lister error or missing entry defers a nonterminal record until another sync. A terminal record can fall back to customer. Once a start is counted, the handler retains its subscription type for completion, even if registration changes. These metrics observe operation writers through Cosmos; they never acknowledge an ARM request or change its status. [Lifecycle and handoff tests](../../backend/pkg/controllers/metrics/operation_lifecycle_metrics_controller_test.go)

#### ClusterUpgradeNewAlertMetrics

The [registration](../../backend/pkg/controllers/metrics/registration.go#L117-L136) watches ServiceProviderCluster keys, waits for the provider informer and the reader’s first complete snapshot, and requests a one-minute informer resync. Refreshing Kusto does not enqueue a cluster. The [handler](../../backend/pkg/controllers/metrics/cluster_upgrade_new_alert_metrics_handler.go#L61) joins the observed version history to [episodes for the HCP](../../backend/pkg/controllers/cluster/alertepisodes/cached_reader.go#L132-L143). The [snapshot](../../backend/pkg/controllers/cluster/alertepisodes/cached_reader.go#L261-L283) indexes episodes without a namespace by HCP resource ID. A namespaced episode must match the observed control-plane or HostedCluster namespace. If it also carries an HCP resource ID, that ID must match as well.

The [window calculation](../../backend/pkg/controllers/cluster/alertepisodes/upgrade.go#L78) uses the snapshot’s query-start time. Only attempts started after the first valid installation completion qualify. An attempt settles at the earlier of valid completion plus 11 minutes and start plus 60 minutes. Reporting opens six minutes later and ends 24 hours after start. A candidate must have a known pending time in that attempt, have fired by snapshot time, and be unresolved or have resolved after settling. An earlier episode of the same rule and workload [suppresses the candidate](../../backend/pkg/controllers/cluster/alertepisodes/upgrade.go#L180-L225) if it arose before the attempt, remained unresolved or resolved after the start of the 24-hour lookback, and the version at onset differed from the target. An [unknown version](../../backend/pkg/controllers/cluster/alertepisodes/upgrade.go#L149-L160) also differs from the target. For this earlier episode, the reader uses fire time when pending time is unknown. A finding records temporal overlap; it can persist after resolution and does not establish that the upgrade caused the alert.

For a valid parent resource ID the handler clears the HCP’s prior series and sets `backend_cluster_upgrade_new_alert_info` to 1 per distinct target version and source alert name, labelled with the HCP and observed management cluster. A delete clears the HCP’s series. The [RP rules](../../observability/alerts/backend-post-upgrade-prometheusRule.yaml) aggregate the last ten minutes of findings, exclude clusters seen deleting in the last 15 minutes, and separately alert when refresh age exceeds 15 minutes for another 15 minutes. Before a first refresh the gauge is zero. The deployed [RP rule group](../../dev-infrastructure/modules/metrics/rules/generatedRPPrometheusAlertingRules.bicep#L582-L644) routes these observations to monitoring. Version assignment, rollout status and ARM completion use their own observations. After verifying the new control-plane version, the [upgrade test](../../test/e2e/control_plane_upgrade_alerts.go#L127-L153) queries the preceding 20 minutes for firing `HCPPostUpgradeNewAlert` series for that HCP. It requires at least one series and checks that every returned `version` starts with the target major.minor followed by a dot. [Window tests](../../backend/pkg/controllers/cluster/alertepisodes/upgrade_test.go) · [Gauge tests](../../backend/pkg/controllers/metrics/cluster_upgrade_new_alert_metrics_handler_test.go) · [Rule fixtures](../../observability/alerts/backend-post-upgrade-prometheusRule_test.yaml)

#### OperationPhaseMetrics

[Source](../../backend/pkg/controllers/metrics/metrics_controller.go) · **Trigger:** All operations informer.

Each backend target exports one operation per lowercased target ARM ID
(`ExternalID`) and request type. A missing target ID or nil `OperationID`
skips emission. The handler keeps a snapshot per Cosmos document key and
prefers an in-flight operation over any terminal one. Among in-flight attempts
the oldest known `StartTime` wins, so a newer retry cannot reset the exported
age. Once all retained attempts are terminal (Succeeded, Failed or Canceled),
the newest known start wins. Within either group a known start beats zero,
and the lexicographically greater document key breaks ties. Replaying the same
retained set in a different order selects the same operation.
[Selection](../../backend/pkg/controllers/metrics/operation_phase_metrics_controller.go#L199) · [Terminal states](../../arohcp-cosmos-client/api/coreapi/resource.go#L129) · [Sync-order tests](../../backend/pkg/controllers/metrics/operation_phase_metrics_controller_test.go#L693)

The handler replaces the pair's phase series with the selected phase and
exports its nonzero start and last-transition timestamps as Unix seconds. For a selected successful linked cluster DELETE, the transition gauge is the billing cutoff. The [cluster deletion latency rule](../../observability/recording-rules/cluster-deletion-slo-recordingRule.yaml#L60-L84) compares transition minus start against 1,800 seconds. The difference can be negative for a retried DELETE. The rule measures the stored interval, independently of when ARM published the response.
Deleting a tracked document immediately selects a surviving sibling or clears
all three gauges for the pair. When an eligible document changes target ID or request type, the handler
recomputes both pairs. An ineligible sync returns before changing stored metrics.
The handler logs a missing target ID. Reconciliation writes no Cosmos domain or
Controller status document.
[Sync and deletion](../../backend/pkg/controllers/metrics/operation_phase_metrics_controller.go#L101-L185)

[Node-pool SLO alerts](../../observability/alerts/nodepool-slo-prometheusRule.yaml)
consume backend operation-framework phase/start/transition records for create,
update and delete, not frontend request telemetry or resource provisioning gauges.
The [shared error records](../../observability/recording-rules/backend-operation-slo-recordingRule.yaml)
exclude subscriptions matched by `internal_subscription:info` before counting
failed and terminal resources, including the zero-count fallback. The
[cluster-update burn-rate alerts](../../observability/alerts/cluster-update-slo-prometheusRule.yaml)
select the cluster resource type and generic `update` request. Mirror changes,
authorized CIDR changes and version updates share that label.

Azure Monitor routes cluster deletion error alerts from the service workspace to
Event Hub for Kusto when forwarding is configured. Cluster deletion latency,
stuck-operation and deletion-queue alerts use the RP action groups. The
`userJourneyClusterDeletionQueueDepth` rule selects `OperationClusterDelete` in
`aro-hcp`. Its generated group evaluates every minute and fires when the maximum
depth for that queue, cluster and region stays above 10 for five minutes.
[Deletion queue rule](../../observability/alerts/cluster-deletion-slo-prometheusRule.yaml#L194-L210) · [Generated RP rule](../../dev-infrastructure/modules/metrics/rules/generatedRPPrometheusAlertingRules.bicep#L1314-L1345) · [Deletion error rules](../../observability/alerts/cluster-deletion-errors-slo-prometheusRule.yaml) · [Kusto-only routing](../../observability/alerts-kusto-services.yaml) · [RP routing](../../observability/alerts-rp-services.yaml) · [Action groups](../../dev-infrastructure/templates/monitoring.bicep#L67-L96) · [RP module](../../dev-infrastructure/templates/monitoring.bicep#L135-L142)

The separate `BackendControllerQueueDepthHigh` rules use the Dev Services action
groups and can also match the deletion queue. The source takes the maximum
`workqueue_depth` in `aro-hcp` by name and cluster, excluding `CosmosMigration`
and `cosmos_migration` case-insensitively. The generated rules also group by
region and evaluate every minute. Depth must stay above 10 continuously for
15 minutes, or 90 minutes for the three lowercase cluster permission-validation
labels when the cluster's maximum mock-identity mode gauge equals 1. A depth of
10 resets the hold. A zero or absent mode gauge leaves the 15-minute rule in effect.
[Queue-depth rules](../../backend/alerts/backend-prometheusRule.yaml#L17-L64) · [Generated Dev Services rules](../../dev-infrastructure/modules/metrics/rules/generatedDevServicesPrometheusAlertingRules.bicep#L561-L621) · [Dev Services routing](../../dev-infrastructure/templates/monitoring.bicep#L161-L169) · [Mode gauge on each replica](../../backend/pkg/app/backend.go#L179-L190) · [Queue-depth runbook](../alerts/backend-queue-depth-thresholds.md#troubleshooting-a-high-backend-queue)

The exception names the control-plane identity, data-plane identity and
container-registry pull-credential validations. Their constructors pass mixed-case
names to the workqueue, and the metrics provider preserves that spelling.
With those original labels, case-sensitive PromQL uses the 15-minute rule even in
mock mode. The rule tests supply lowercase labels for the 90-minute case.
[Validation names](../../backend/pkg/controllers/cluster/validation/cluster_validation_controller.go#L40-L44) · [Queue construction](../../internal/controllerutils/generic_watching_controller.go#L81-L94) · [Depth label](../../vendor/k8s.io/component-base/metrics/prometheus/workqueue/metrics.go#L128-L131) · [Rule fixtures](../../backend/alerts/backend-prometheusRule_test.yaml#L172-L201)

Each mock-mode replica shares a CheckAccessV2 limiter across callers for the
same tenant, at 4.5 requests per second. The node-pool disk-encryption-set
permission validator uses that builder too. Its queue remains on the 15-minute
rule because its name falls outside the exception.
[Cluster validation bindings](../../backend/pkg/controllers/cluster/registration.go#L678-L734) · [Node-pool binding](../../backend/pkg/controllers/nodepool/registration.go#L269-L282) · [Limiter wiring](../../backend/cmd/root.go#L531-L536) · [Per-tenant limit](../../backend/pkg/azure/client/rate_limited_check_access_v2_client.go)

For node pools, the stuck-operation rules look back six hours in five-minute
steps. At a matching step the phase must be accepted, provisioning, updating or
deleting, and the operation age must exceed **75 minutes for create, 105 for
update or 65 for delete**. The exporter sets the start-time gauge only for a
nonzero start time. Each threshold is 15 minutes beyond the corresponding default
ARM deadline and also applies to operations with an override or a missing deadline.
A matching sample keeps the expression true across a start-time reset or a phase
change. With the 15-minute alert hold, the operation can already be terminal when
the alert fires. The delete rule test drops the deleting phase after minute 100,
expects the alert at minute 300 and expects it cleared at minute 470. The
deployed rules exclude internal subscriptions. The stuck-operation summaries identify
the operation and phase. The [rule generator](../../tooling/prometheus-rules/internal/generator.go#L537-L551)
uses the summary in the displayed IcM title. The deployed action prefixes the title with the alert name and cluster label. Its correlation ID groups incidents by rule, cluster and resource ID.
[Deployed rules](../../dev-infrastructure/modules/metrics/rules/generatedRPPrometheusAlertingRules.bicep#L651-L746) · [Threshold and start-time reset tests](../../observability/alerts/nodepool-slo-prometheusRule_test.yaml#L9-L282) · [Operation deadlines](#operation-deadlines-and-ownership)

The [cluster-update state rule](../../observability/recording-rules/cluster-update-slo-recordingRule.yaml)
feeds the [dashboard](../../observability/grafana-dashboards/sre/user-journey/cluster-update-slo.json).
It deduplicates Prometheus replicas, selects the greatest exported start time
per resource across targets, then takes one phase with the greatest transition
time among the ties. Missing timestamps default to zero when the phase exists.
This cross-target comparison uses the single operation each target exported
under the selection rule above.
The dashboard reports resource snapshots and the state rule includes internal
subscriptions. The stuck alert selects accepted/updating resources whose newest exported start
time for that phase is over 90 minutes old, sustained for 15 minutes. The
[deployed alert expression](../../dev-infrastructure/modules/metrics/rules/generatedRPPrometheusAlertingRules.bicep#L572)
excludes internal subscriptions. Its fixed threshold also applies to clusters
with an extended experimental deadline. Neither rule writes the
operation or determines ARM completion.

#### ClusterMetrics

[Source](../../backend/pkg/controllers/metrics/metrics_controller.go) · **Trigger:** Cluster informer.

The [resource-state handler](../../backend/pkg/controllers/metrics/resource_metrics_controller.go) maintains Prometheus series for cluster provisioning and removes stale series on deletion. No Cosmos domain write, inherited Controller status write or external mutation.

#### ClusterVersionMetrics

[Source](../../backend/pkg/controllers/metrics/metrics_controller.go) · **Trigger:** Service-provider cluster informer.

The [version handler](../../backend/pkg/controllers/metrics/cluster_version_metrics_handler.go#L52-L133) replaces the resource’s `backend_cluster_version_info` series on each sync. It deduplicates the first three active entries by version and adds the desired version if missing. The cluster UUID label comes from the cached HostedCluster and is empty on a miss or read error. Deleting the provider clears the resource’s series.

The upgrade alerts apply once the metrics show at least two versions and a completed
version. One watches a target that stays desired for more than 20 minutes without
reaching partial or completed. The other watches an incomplete target for more
than 30 minutes from its first desired or partial observation. Each condition must
hold for five minutes. Both rules exclude deleting clusters and use the Kusto-only
route. ARM update completion has its own checks. [Duration records](../../observability/recording-rules/userJourneyClusterUpgrade-recordingRule.yaml) · [Alert expressions](../../observability/alerts/userJourneyClusterUpgradeMonitor-prometheusRule.yaml) · [Routing](../../observability/alerts-kusto-services.yaml)

#### ClusterInfoMetrics

[Source](../../backend/pkg/controllers/metrics/metrics_controller.go) · **Trigger:** Service-provider cluster informer.

The [identity/placement handler](../../backend/pkg/controllers/metrics/cluster_info_metrics_handler.go) maintains Prometheus series for cluster identity/placement information and removes stale series on deletion. No Cosmos domain write, inherited Controller status write or external mutation.

#### NodePoolMetrics

[Source](../../backend/pkg/controllers/metrics/metrics_controller.go) · **Trigger:** Node pool informer.

The [resource-state handler](../../backend/pkg/controllers/metrics/resource_metrics_controller.go) maintains Prometheus series for node-pool provisioning and removes stale series on deletion. No Cosmos domain write, inherited Controller status write or external mutation.

#### ExternalAuthMetrics

[Source](../../backend/pkg/controllers/metrics/metrics_controller.go) · **Trigger:** External auth informer.

The [resource-state handler](../../backend/pkg/controllers/metrics/resource_metrics_controller.go) maintains external-auth provisioning and creation-time series and also mirrors persisted `Status.UserFacingConditions[Degraded]` into `backend_externalauth_condition_degraded`. Labels are normalized resource/subscription IDs and lowercase condition status: True emits 1; False and Unknown emit 0. Each sync clears the previous degraded series before inspecting the condition; an absent/invalid status leaves none, and deletion removes the resource's series. This observes the user-facing aggregator, not internal provider degradation, and does not add a controller or gate external-auth operations. No Cosmos domain write, inherited Controller status write or external mutation.

### Fleet controllers

Fleet uses the same generic [registration type](../../internal/controllerregistry/registry.go)
as the backend, with a Fleet-specific [controller context](../../fleet/pkg/controllers/controllerconfig/context.go).
The [registry](../../fleet/pkg/manager/controller_registry.go) contains eleven entries,
including the shared union kube-applier informer controller, counted only once in
the cross-service census rather than again among the 10 Fleet-specific entries. The node-pool entry
is enabled only when a profile is configured. Registration constructs controllers
before leader election; the leader callback starts Fleet informers, waits for the
Stamp and ManagementCluster caches, then launches registered controllers.
Clusters Service registration and node-pool controllers
use four workers; union informer management uses two; the other entries use one.
HCP resource requirements and AMW scaling retain their own polling loops through
the `SingleWorker` adapter. The union informer controller is constructed once in
the context so its consumers and its registration share the same informer surfaces.

ManagementCluster replacements use the [validating Fleet CRUD](../../arohcp-cosmos-client/storage/fleetcosmosstorage/fleet_client.go).
Its [maximum-throughput validation](../../arohcp-cosmos-client/validation/validate_management_cluster.go)
also applies to registration, lifecycle and shared-ingress status updates: a legacy
zero `KubeApplierCosmosContainerMaxScale` blocks replacement until registration
backfills a positive value. Scheduling and HCPResourceRequirements documents have
their own storage surfaces; reading a ManagementCluster does not itself run this
update validation.

For Fleet's stamp-watching controllers, the [generic event adapter](../../internal/controllerutils/generic_watching_controller.go) applies cooldown only to unchanged-ETag notifications. Adds, deletes and changed-ETag updates enqueue immediately; rate-limited error retries also bypass this notification gate. A stated cooldown is therefore **not** a minimum interval between all reconciliations. The wrapper waits for registered informer/handler caches and counts reconciles, but does not write backend-style child Controller documents.

The shared [management-cluster wrapper](../../fleet/pkg/controllers/base/management_cluster_watching_controller.go)
first checks the cached parent ManagementCluster. NotFound returns before invoking
the domain syncer or creating/updating child Controller status; other lister errors
retry. This prevents late events from creating status under an absent parent and
does not establish a new external-resource readiness gate.

#### ClustersServiceRegistrationController

[Source](../../fleet/pkg/controllers/clustersserviceregistration/controller.go) · **Trigger:** Management-cluster and Stamp informers; stamp key, 5m resync, four workers. Unchanged-event cooldown is 10s until cached Ready=True (also on lookup failure), then 5m.

Live-reads the management cluster and cached parent Stamp; missing either waits. External registration requires `Approved=True`. Requires AKS resource ID even when adopting a shard. A recorded shard is GET-verified against case-insensitive AKS ID; 404 or identity mismatch errors rather than recreating it. Without a recorded ID, scans all shards by case-insensitive AKS ID: duplicate matches error, a unique match is adopted, otherwise POSTs. Maestro consumer identity is neither required nor compared. [Creation helpers](../../fleet/pkg/controllers/clustersserviceregistration/provision_shard.go) additionally require public DNS zone, both hosted-cluster vault URLs, secrets-vault managed-identity client ID, region and valid scheduling policy; no Maestro consumer or REST/gRPC endpoint is sent. Existing shards receive **only status** updates: Schedulable→active, Unschedulable→maintenance; unknown policy errors. The POST builder omits status; the controller checks the returned shard and may issue a separate status PATCH before recording the created ID.

Writes `Status.ClusterServiceProvisionShardID` after successful reconciliation and `ClustersServiceRegistered` using [SetRegistrationCondition](../../fleet/pkg/controllers/base/registration_condition.go). Registration is sticky: success sets True/Registered; later errors (including an unapproved Stamp) retain True with reason CheckFailed, while initial failures set False/RegistrationFailed. Same status/reason suppresses message-only changes. Changed management-cluster state is replaced before returning any reconciliation error; unapproved Stamp itself returns no error. Thus True is not proof that current external checks pass.

#### ManagementClusterLifecycleController

[Source](../../fleet/pkg/controllers/lifecycle/controller.go) · [Registration](../../fleet/pkg/controllers/lifecycle/registration.go) · **Trigger:** Stamp and management-cluster informers mapped to a stamp key; 5m Stamp resync, zero management-cluster resync, one worker. The registration-aware cooldown is 10s until cached Ready=True (also on cache lookup failure), then 5m.

Reads the management cluster live; missing documents are a no-op. Removes the retired `MaestroRegistered` condition, then aggregates only `ClustersServiceRegistered` and `SharedIngressAvailable` into `ManagementCluster.Status.Conditions[Ready]`. Preserves existing Ready until both active conditions exist; thereafter True requires both True, otherwise Ready becomes False. Legacy-condition removal is persisted even while an active condition is missing and Ready is preserved. It checks status, not registration reason: a sticky True/CheckFailed registration can still satisfy this gate. Replaces changed management-cluster state with ETag protection. Placement consumes Ready. No Azure or Maestro mutation.

#### EnsureCapacityReadDesireController

[Source](../../fleet/pkg/controllers/capacityreporting/create_capacity_report_read_desire_controller.go) · **Trigger:** Stamp and management-cluster informers, stamp key; 10m Stamp resync, zero management-cluster resync, 5m unchanged-event cooldown, one worker.

With a per-management-cluster kube-applier client available, live-GETs the `capacity` ReadDesire targeting cluster-scoped `mgmtagent.aro-hcp.azure.com/v1alpha1` CapacityReport `cluster`. Creates if absent (create conflict defers), or repairs only Spec when management-cluster identity/target differs, preserving status. Unlike the shared-ingress ensure controller, replacement precondition failures are returned for retry rather than swallowed. Missing client waits. No Stamp approval or Ready condition gate, Kubernetes mutation, or desire cleanup path is implemented here.

#### CapacityReportingController

[Source](../../fleet/pkg/controllers/capacityreporting/capacity_reporting_controller.go) · **Trigger:** Stamp, management-cluster and mirrored-read events, stamp key; 10m Stamp resync, zero secondary resync, 5m unchanged-event cooldown, one worker.

Requires a ReadDesire with non-nil mirrored CapacityReport content; missing intent or content leaves scheduling unchanged. `GetCapacityReport` does not require the ReadDesire's Successful condition. Once content is available, a live ManagementCluster GET must succeed, including for condition-only updates; errors retry. `ReportCurrent` not True sets `CapacityDataCurrent=False/ReportNotCurrent`; True with nil `HostedControlPlanes.Resources` sets Unknown/MissingResourceTotals. Only True with non-nil overall totals sets True/DataCollected and replaces observed resources, ready/not-ready ID lists and pending reservations. False/Unknown retain all those previous observations and reservations while updating the condition. Neither True nor a retained payload proves freshness: there is no report-age check. Placement requires CapacityDataCurrent=True.

On an eligible report, drops pending reservations found in either observed ID set. Parsed ID lists are lowercased, deduplicated and sorted; empty or invalid IDs are skipped. Replaces the scheduling document only when `NeedsUpdate` detects a change. Stamp, ManagementCluster singleton and `capacity` management-cluster-scoped ReadDesire events are explicitly selected; unrelated read desires do not enqueue this work.

[ComputeObservedResources](../../fleet/pkg/controllers/capacityreporting/capacity.go) sums allocatable CPU, memory and SWIFT NICs across **all nodes in the report**, without an additional node-ready filter. Usage/requests come from `HostedControlPlanes.Resources`, filtered to those three names, with no legacy top-level fallback; `LastReportedAt` comes from the report rather than reconciliation time. Non-nil content with empty or malformed raw JSON is an error (unlike shared-ingress's empty-raw handling). [GetOrCreateManagementClusterScheduling](../../arohcp-cosmos-client/storage/fleetcosmosstorage/management_cluster_scheduling.go) creates the `default` singleton in the lowercased stamp partition and rereads after a create conflict. Observed-state replacement errors, including ETag conflicts, are returned for retry. These controllers do not reserve or place new HCPs; capacity reporting only removes reservations already found in an eligible report.

#### EnsureSharedIngressReadDesireController

[Source](../../fleet/pkg/controllers/sharedingress/create_shared_ingress_read_desire_controller.go) · **Trigger:** Stamp and management-cluster informers, stamp key; 10m Stamp resync, zero management-cluster resync, 5m cooldown.

With a per-management-cluster kube-applier client available, creates or repairs the management-cluster-scoped `sharedingress` ReadDesire targeting Service `hypershift-sharedingress/router`. Compares cached intent and writes Spec only when needed; conflict/precondition races defer to later reconciliation. It observes the router, not provisions it.

#### SharedIngressReportingController

[Source](../../fleet/pkg/controllers/sharedingress/shared_ingress_reporting_controller.go) · **Trigger:** Stamp, ReadDesire and management-cluster events, stamp key; 10m Stamp resync, zero secondary resync, 5m cooldown.

Reads mirrored router Service content and the cached management cluster. A missing ReadDesire leaves status unchanged. Existing intent without mirrored content clears `Status.SharedIngressIPAddresses` and sets `SharedIngressAvailable=False` with reason `SharedIngressIPsNotMirrored`; an observed Service without nonempty IPs uses `SharedIngressIPsUnavailable`. Otherwise copies nonempty load-balancer IPs in order and sets True with `SharedIngressIPsAvailable`. Replaces changed management-cluster status with ETag protection; lifecycle readiness reacts. ReadDesire Successful is diagnostic, not an extra gate on populated content.

#### ManagementClusterScaleCeilingReportingController

[Source](../../fleet/pkg/controllers/capacityreporting/scale_ceiling_controller.go) · [Registration](../../fleet/pkg/controllers/capacityreporting/registration.go) · **Trigger:** Stamp and management-cluster informers, stamp key; 5m Stamp resync and zero management-cluster resync. On an unchanged-ETag notification, the [cooldown checker](../../fleet/pkg/controllers/capacityreporting/scale_ceiling_controller.go#L57-L73) selects a 10m per-stamp cooldown when cached scheduling has `ScalingDataCurrent=True`. A missing scheduling document, lister error, or absent, False or Unknown condition selects a separate 10s cooldown. The scheduling lister supplies this decision only. A cooldown filters arriving notifications without scheduling a wakeup. Changed documents enqueue immediately and reconcile errors use the rate-limited queue.

Reads Azure AKS worker-pool limits and mirrored CapacityReport samples. For each VM size it uses average allocatable resources from ready nodes in the mirrored report when the sample contains a scheduling resource. Otherwise it uses cached SKU metadata for CPU and memory. In this fallback, an absent `aks-nic-secondary-count` tag omits the NIC quantity for that pool. An explicit `0` sets it to zero. Uses autoscaling MaxCount when enabled, otherwise Count, to write scheduling `Status.ScaleCeiling.Capacity`, `LastReportedAt` and conditions. Before advancing `LastReportedAt`, compares capacity and condition state with the existing document. An unchanged result with an existing timestamp produces no Cosmos replacement or timestamp advance; an absent timestamp is initialized. `LastReportedAt` is the time of the last published result, not a polling heartbeat. Condition transition time uses the supplied publication time and is retained when status is unchanged. New pool-spec/compute helpers do not add a provisioning controller; this controller does not scale AKS.

The live ManagementCluster GET must succeed; missing `Status.AKSResourceID` or a missing capacity ReadDesire defers without changing existing scheduling data. An existing ReadDesire without mirrored content can still use SKU fallback. Neither `ReportCurrent` nor management-cluster `Ready`/deletion state gates this calculation. [Capacity helpers](../../fleet/pkg/controllers/capacityreporting/scale_ceiling_capacity.go) use only worker-labelled pools with non-nil properties, VM size and Count; autoscaling without MaxCount falls back to Count. A nonempty CPU/memory/SWIFT sample divided by its Ready count takes precedence as a whole, without filling missing dimensions from SKU data. Binary quantities round down to Ki; decimal quantities retain milli precision. Otherwise, malformed/negative NIC tags are ignored, and pools without any resource data are skipped. [SKU metadata](../../fleet/pkg/azure/skucache/skucache.go) is region-filtered, cached per subscription for one hour, and is not allocation/quota approval. Successful computation publishes `ScalingDataCurrent=True/DataCollected`, even for an empty capacity result. The stamp-scoped scheduling singleton is created if absent; replacement uses its ETag and conflicts propagate.

If listing AKS agent pools or fetching VM SKUs returns a wrapped Azure SDK response with error code `AuthorizationFailed`, the syncer logs the denied read and returns success before opening scheduling storage. An absent singleton stays absent. An existing one retains its entire payload, conditions, timestamps and ETag. The stamp wrapper delegates directly to the syncer and writes no child health document. A later event or resync can observe recovery. The predicate tests the SDK code regardless of HTTP status. A different code on HTTP 403, other ARM errors, and a failed live Cosmos parent GET (even with the same code) propagate for retry. [ARM reads](../../fleet/pkg/controllers/capacityreporting/scale_ceiling_controller.go#L147-L167) · [Shared predicate](../../internal/azure/errors.go#L25-L28) · [Preservation and recovery](../../fleet/pkg/controllers/capacityreporting/scaling_observation_test.go) · [Parent-read boundary](../../fleet/pkg/controllers/capacityreporting/observation_test.go#L81)

#### HCPResourceRequirementsController

[Source](../../fleet/pkg/controllers/hcpresourcerequirements/controller.go) · [Registration](../../fleet/pkg/controllers/hcpresourcerequirements/registration.go) · **Trigger:** One global queue key, immediate enqueue then 5m polling with 10% jitter; errors use rate-limited retries.

Lists cached stamps and reads mirrored CapacityReports, skipping missing content, per-stamp read/decode errors, reports without `ReportCurrent=True`, and reports without ready HCP IDs. There is no additional management-cluster readiness/deletion or report-age gate; ReadDesire conditions do not gate populated content. [Calculation](../../fleet/pkg/controllers/hcpresourcerequirements/compute.go) uses ready-population CPU/memory/SWIFT usage and requests, never legacy or overall totals. For `default`, each report contributes only with non-nil `HostedControlPlanes.ReadyResources` and positive ready-ID count; sums are divided by the total count, without deduplicating IDs across reports. A named configuration instead takes the first matching size bucket's `ReadyResources` and positive `ReadyCount`. Division rounds down at each summed quantity's decimal scale. Positive samples publish `SamplesAvailable=True/Computed`, even with empty resource maps; zero samples clear averages and publish zero sample size with False/NoSamples. SamplesAvailable is not a guarantee of freshness or complete fleet coverage.

Each cycle processes the sorted union of `default`, size buckets in eligible reports and existing requirement-document names. The live existing-document list must succeed before persistence. [Get-or-create](../../arohcp-cosmos-client/storage/fleetcosmosstorage/hcp_resource_requirements.go) initializes each document in its lowercase-name partition, rereading after a create conflict. Previously observed configurations with no remaining samples are retained with cleared averages and False/NoSamples, not deleted. Persistence removes the obsolete `DataCurrent` condition and writes averages, sample count and SamplesAvailable only when `NeedsUpdate` detects a change; `Status.LastUpdatedAt` advances on such changes, not every poll. Replacements use the fetched ETag. Errors for one configuration are accumulated while the others continue, then joined for rate-limited retry. The [admin requirements GET](#other-admin-writes-and-external-actions) returns the stored status. Placement does not consume these aggregate demand documents. No Azure/Kubernetes mutation or per-controller Cosmos status document is performed by this standalone queue loop.

#### AMWIngestionScaling

[Source](../../fleet/pkg/controllers/amwscaling/controller.go) · **Trigger:** Periodic; configured interval.

Runs once immediately, then on the configured ticker; no configured workspaces makes `Run` return without Azure clients or requests. Each configured workspace is processed sequentially, and an error is logged without preventing the others or scheduling a separate queue retry. Reads the maximum of each utilization metric across all returned datapoints over twice the polling interval (missing values leave zero), then GETs current metrics-container limits. [Proposal helpers](../../fleet/pkg/controllers/amwscaling/propose.go) unconditionally raise each dimension below 2,000,000 to that baseline, even at zero utilization. At or above that baseline, only utilization strictly above 85% can propose an increase: 175% of current absolute usage, rounded down to 10,000 and capped at 20,000,000; limits never decrease.

Only a changed proposal triggers the workspace-location GET and [REST PUT](../../fleet/pkg/controllers/amwscaling/metrics_containers_client.go) to `/metricsContainers/default?api-version=2025-10-03-preview`, with location and both limits. The cloud-configured ARM endpoint/audience are used. GET requires HTTP 200; PUT accepts 200/201, with no asynchronous poller or immediate read-back. HTTP 400 `InvalidRequest` is treated as a deferred retry on the next cycle; other errors are logged likewise by the outer loop. A successful PUT is request acceptance, not proof of observed effective limits. No Cosmos domain or inherited Controller-status writes, Kubernetes effects, read-only mode or cleanup loop exist here.

Deployment-owned [low-ingestion alert configuration](../../dev-infrastructure/templates/monitoring.bicep#L181)
is separate from this controller's scaling decision. Both service and HCP workspaces
use a threshold of **1%** of their EventsPerMinute limit. The
[alert module](../../dev-infrastructure/modules/metrics/amw-ingestion-alerts.bicep#L176)
evaluates average `EventsPerMinuteIngestedPercentUtilization` over 30 minutes,
every five minutes, with a strict `LessThan` comparison and the deployment's
`alertsEnabled` gate. At a 2,000,000-events/minute limit, 1% corresponds to
20,000 events/minute; it is not a fixed event-count threshold when limits change.
Azure Monitor evaluates and delivers the alert through the configured action groups;
the fleet controller neither writes these alert rules nor consumes their firing state.
An alert does not gate ARM completion or prove that metric delivery has stopped.

#### NodePoolController

The [AKS payload builder](../../fleet/pkg/azure/agentpoolspec/agentpoolspec.go)
uses the v9 containerservice SDK, sets initial `Count` to `MinCount`, and preserves
an explicitly supplied `UpgradeSettings` object; only nil settings default to
`MaxSurge: "10%"`. Nil taints remain nil while an explicitly empty taint slice
remains empty in the SDK properties. These are request-construction semantics,
not confirmation of AKS convergence or an extra controller.


[Source](../../fleet/pkg/controllers/nodepool/controller.go) · [Registration](../../fleet/pkg/controllers/nodepool/registration.go) · **Trigger:** Management-cluster informer, stamp key; four workers, 30m resync, no cooldown; errors retry through the rate-limited queue. Enabled only when `fleet.nodePoolPlanning.profile` is set. The projected one-minute wait hint is not a delayed enqueue.

Shadow observer. Resolves the configured tier profile into a desired AKS node pool set using cached SKU metadata and per-family subscription vCPU quota. Tiers select a reusable `PoolClass` (`SystemPools`, `InfraPools`, `WorkerPools`, or custom) owning the role, labels, taints, AKS `System`/`User` mode, and Swift/secondary-NIC policy; the role label is derived from the class.

[Startup validation](../../fleet/cmd/controller/options.go) resolves a known profile, validates tier names/classes/bounds/modes, and requires at least three region zones; planning considers all region zones, preserving existing zones per role. [Budget strategies](../../fleet/pkg/compute/budget.go) differ: integration/production read regional subscription usage; CI/development use a synthetic 1,000,000-vCPU limit per family without querying quota. [Resolution](../../fleet/pkg/compute/resolve.go) allocates desired pools from total family limits, reserving one largest-SKU surge node per family across processed tiers. Transition growth instead uses remaining quota minus existing unused autoscaler reservations; simulated running-node changes adjust that remaining quota. [Allocation](../../fleet/pkg/compute/desired.go) requires exact core counts, unrestricted-region/non-constrained SKUs and positive ephemeral disk capacity representable as int32 that meets the tier's `MinOSDiskSizeGB`; NIC-attaching classes also require positive secondary-NIC capacity. Regional tiers prefer narrower zone coverage; zonal tiers keep required zones and choose additional zones maximizing equal per-zone node counts, then fill using family priority. Each desired pool uses the selected SKU's full ephemeral capacity as `OSDiskSizeGB`, not the tier minimum. Pool identity hashes the resolved disk size with the other immutable policy fields; changing only the minimum without changing the selected SKU/disk does not rename a pool. Labels/taints are mutable drift, not replacement identity.

The allocator first selects the lexicographically smallest eligible VM size for each family/exact core count; later disk-minimum, NIC and zone checks do **not** retry another size in that family. A regional tier can split across families into multiple zoneless pools despite `PoolCount=1`; zero-zone SKUs rank last rather than being excluded. Zonal allocation retains every required existing role zone, even beyond the configured pool count, and tests remaining zone-subset quota feasibility before committing each family allocation. A tier produces an allocation failure only when it yields **zero pools**: a partially filled required tier is not a required-tier failure, but marks the plan not fully allocated and therefore preserves the full current capacity floor.

[SKU caching and extraction](../../fleet/pkg/azure/skucache/skucache.go) cache successful subscription results for one hour in the configured region and coalesce concurrent fetches; failed fetches are not cached. Extraction uses the first `LocationInfo` and unions zone restrictions; it does not independently establish actual regional zone availability. Ephemeral disk size prefers positive NVMe capacity, then cached-disk capacity, then supported resource-disk capacity, with integer GiB truncation rather than choosing the largest disk. Metadata may survive with only one capacity dimension populated; the later capacity checks still require positive CPU and memory. [Static profiles and validation](../../fleet/pkg/compute/tiers.go) validate names, class/mode relationships, minimum-versus-maximum bounds and pool-count modes, but do not establish general nonnegative bounds or require nonempty tiers/families. [Planning zones](../../fleet/pkg/compute/zones.go) are the configured numeric region zones, not an Azure-discovered availability guarantee.

Projects the live agent pools, then simulates the planner's convergence sequence (create, scale, freeze, drain, delete) against a capacity floor tracked per `(role, zone)`, folding zero- and multi-zone pools into a shared non-zonal bucket. Fully allocated plans protect the per-resource minimum of current and desired capacity; partial plans preserve current capacity, and no existing bucket may disappear. AKS system-pool safeguards use the actual agent-pool mode, independent of the role label. Logs the resulting trace, including rejected projections.

Rejects invalid desired capacity before invoking the planner. Observed in-progress operations still take precedence over floor-policy rejection. Deletion preserves even an empty protected role-zone bucket until another pool occupies it, so a quota-blocked replacement produces a blocked projection rather than skipping the shadow report.

The cached management cluster must have an AKS resource ID. A live AKS GET must show no `aro-hcp-provisioning=true` marker and `ProvisioningState=Succeeded`; there is no additional Fleet Ready or deletion gate. [Current-state projection](../../fleet/pkg/controllers/nodepool/current.go) considers only role-labelled pools and rejects incomplete managed-pool configuration/capacity, unresolved SKUs, explicitly non-ephemeral disks, or invalid configured NIC tags. Eligible passes list live pools and fetch quota when the budget strategy calls for it; SKU metadata uses the one-hour cache. A failed required tier reports rejected (or waiting if an observed pool is transitioning); optional-tier failure can still produce a partial projection.

The [planner](../../fleet/pkg/controllers/nodepool/plan.go) prioritizes observed transitions, failed desired-pool reconciliation, bound/unfreeze corrections, mutable config drift, growth, then protected shrink/delete. Its [simulator](../../fleet/pkg/controllers/nodepool/simulation.go) stops at waits/failure-reconciliation without inventing their outcome, and caps projections at 1,000 actions. No safe action means **blocked**, unless the independent configuration comparison proves convergence; projected convergence does not prove live workload readiness. The role-zone floor is fixed only within one simulation and recomputed from fresh observations on the next sync: no capacity baseline is persisted. Only hypothetical successful ordinary actions change simulator-owned state.

The configuration comparison requires a nonempty desired set, equal pool counts, matching names, `Succeeded` and autoscaling enabled on every matched pool, plus matching capacity ceilings and policy fields. It deliberately does **not** require the live `MinCount` to equal the desired initial floor: creates seed that floor, while later bound changes preserve or clamp the observed minimum (unfreezing a System pool forces at least one). Labels compare exactly; zones and taints compare sorted lists, so ordering is ignored but duplicate counts are not. A pool in Creating, Updating, Scaling, Deleting, Upgrading or Migrating blocks action selection; a failed desired pool produces only an advisory reconciliation action, never an invented recovery result.

The subscription-quota strategy's usage reader matches family names **case-sensitively**, scans all pages, ignores entries missing name/limit, treats a missing current value as zero and leaves missing families absent from its returned map. It does not perform the customer node-pool validator's separate regional `cores` check. No observer-local timeout bounds these Azure reads; they receive the reconcile context. Simulation growth subtracts unused autoscaler reservations from available family quota and adjusts budgets only for hypothetical running-node changes, not predicted workload activity or future external quota changes.

No ARM mutation or scheduling-capacity/domain write occurs; actions remain advisory descriptors. The [management-cluster wrapper](../../fleet/pkg/controllers/base/management_cluster_watching_controller.go#L117-L145) checks the cached parent first. NotFound skips both the observer and its health write. Other parent lookup errors return for retry before either runs. With a cached parent, the wrapper reports observer health on a Fleet `Controller` child in the lowercase stamp partition. [Status helpers](../../fleet/pkg/controllers/base/utils.go) report `Degraded=False/NoErrors` for nil errors, including waiting, blocked, rejected or step-limit outcomes. A denied AKS managed-cluster GET, agent-pool list, SKU lookup or quota read matching the [shared `AuthorizationFailed` predicate](../../internal/azure/errors.go#L25-L28) also returns nil. The observer logs the denial, skips the simulation and emits no shadow report. Its wrapper can therefore clear earlier degradation on a skipped observation. A later event or the 30m resync can try again. Other read errors (including a different error code on HTTP 403), ordinary budget-strategy failures and simulation errors propagate. The wrapper attempts to record `Degraded=True/Failed` for these observer errors and the queue retries. It reads or creates the status document and ETag-replaces changed status. Persistence failures join the reconcile error. Panic handling attempts a degraded-status write. A healthy observer can have skipped the projection entirely. [Observer branches](../../fleet/pkg/controllers/nodepool/controller.go#L147-L182) · [Shadow observation tests](../../fleet/pkg/controllers/nodepool/controller_test.go)

### Kube-applier and shared informer management

[Startup](../../kube-applier/pkg/app/kube_applier.go) constructs the apply controller
and read-desire manager, starts both Cosmos informers only after acquiring the
leader lease, and waits for both caches before launching the controllers and the
desire metrics collector. The manager constructs per-read Kubernetes controllers
dynamically; these are not additional startup registrations.

The [per-management-cluster client registry](../../arohcp-cosmos-client/storage/kubeappliercosmosstorage/kube_applier_client.go)
uses the observed management cluster's `Status.KubeApplierCosmosContainerName` and
caches clients by lowercased management-cluster resource ID. A missing ID or
unmatched management-cluster registration returns a nil client without error;
lister, container-configuration, RU-budget and client-construction failures
return errors rather than that absence result. The [partition strategy](../../arohcp-cosmos-client/storage/cosmosstorageutils/crud_nested_resource.go)
uses the lowercased management-cluster resource ID, not the Maestro consumer name;
write objects must already carry their partition metadata. [Validated desire scopes](../../arohcp-cosmos-client/storage/kubeappliercosmosstorage/desire_scope.go)
include clusters, node pools, external auth resources, admin credential requests/revocations and management
clusters. Kube-applier derives the CRUD parent from each desire’s resource ID. [Apply and read keys](../../kube-applier/pkg/controllers/keys/keys.go#L45-L82)
External auth is a cluster-ancestry parent for both ApplyDesire and ReadDesire.
The [scoped clients and global listers](../../arohcp-cosmos-client/storage/kubeappliercosmosstorage/kube_applier_client.go)
and [change-feed filters](../../internal/database/informers/kubeapplierinformers/informers.go) recognize both types.
The backend provides an [external-auth parent builder](../../backend/pkg/kubeapplierhelpers/desire_helpers.go#L68-L74).
No current external-auth lifecycle controller publishes a child desire through it. The
[update check](../../backend/pkg/controllers/externalauth/operations/operation_external_auth_update_checks.go#L85-L103)
still reads the parent cluster’s HostedCluster observation. The [cluster index](../../internal/database/informers/kubeapplierinformers/index_funcs.go#L61-L75)
walks the full ancestry, so external-auth children appear in that cluster’s desire inventory.
The [cluster health aggregator](../../backend/pkg/controllers/cluster/status/cluster_degraded_aggregator.go#L178-L185)
selects only directly cluster-scoped types from it. External-auth [child cleanup](../../backend/pkg/controllers/externalauth/deletion/external_auth_child_resources_cleanup_controller.go#L100-L138)
deletes eligible descendants in Resources. [Final deletion](#externalauthdeletioncontroller) separately checks the placed management cluster’s scoped ApplyDesires and ReadDesires before it checks the Resources subtree. Removal events on either union informer can wake the final controller.

If an external-auth-scoped desire exists, the same applier or per-desire reader processes it.
During live reconciliation, ClusterResources can retire a stale apply under its actual parent
when the controller tag matches, the ID is outside the desired set and the name is outside
the dedicated KAS certificate set. During cluster deletion, the timeout diagnostic can count
descendant applies, excluding Delete intents and all reads. The final cluster gate lists only
directly cluster-scoped applies when cached placement is known. [Stale cleanup](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L928-L975) · [Diagnostic inventory and exclusions](../../backend/pkg/controllers/cluster/operations/operation_cluster_delete_checks.go#L125-L205) · [Final deletion gate](../../backend/pkg/controllers/cluster/deletion/cluster_deletion_controller.go#L399-L437)

The subscription orphan sweep can retire a desire whose immediate parent is absent from
the Resources snapshot and whose creation time (or fallback Cosmos timestamp) is at least
two hours before the sweep started. It deletes the document by partition key and Cosmos ID.
Deleting that row ends reconciliation without requesting deletion of the Kubernetes target.
[Snapshot and age predicate](../../backend/pkg/controllers/mismatch/delete_orphaned_cosmos.go#L246-L274) · [Per-management-cluster sweep](../../backend/pkg/controllers/mismatch/delete_orphaned_cosmos.go#L357-L437)

#### ApplyDesireController

[Source](../../kube-applier/pkg/controllers/apply_desire/controller.go) · **Trigger:** ApplyDesire add/update events and 10m resync; no intent-document delete handler.

Executes requested apply/delete operations against the target Kubernetes API and records ApplyDesire success/error and observed execution state in the per-management-cluster container. Missing intent is a no-op. Server-side apply uses the target GVR/name/namespace, forced ownership and the default field manager unless overridden by the desire; it records the returned Kubernetes generation and SuccessfullyApplied/Degraded conditions. Transient apply errors use rate-limited retries; permanent input failures are status-only unless the status write fails.

For a Delete intent, an initial GET returning NotFound confirms SuccessfullyDeleted. For a present object without a deletion timestamp, the controller issues DELETE. A racing DELETE NotFound also confirms success. After DELETE succeeds, it GETs the target again to distinguish absence from pending finalization. A still-present object records WaitingForDeletion and its UID/deletion timestamp, with an explicit delayed retry between 5s and 30s (one quarter of elapsed termination time, clamped to those bounds). This polling is separate from the 10m resync because a Kubernetes finalizer completing does not emit a Cosmos desire event. Removing an intent document is not equivalent to executing a Delete intent.

If the post-delete GET returns an object without a deletion timestamp, the
controller substitutes the local current time for the waiting-condition message
and polling calculation. That timestamp is a retry fallback, not an observed
Kubernetes deletion timestamp; the object must still disappear before success.

Delete API errors are recorded in conditions, but are not themselves returned to the workqueue: only a failed status write triggers rate-limited retry on this path. A successfully persisted error therefore waits for a desire event/resync, unlike the explicit delayed retry for an observed terminating object. DELETE uses the target name without a UID precondition. Apply retries include NotFound, Conflict and TooManyRequests even though HTTP 4xx errors do not set Degraded; Degraded=False alone is not success.

#### ReadDesireInformerManagingController

[Source](../../kube-applier/pkg/controllers/read_desire_manager/controller.go) · **Trigger:** ReadDesire; 10m.

Queues ReadDesire add/update/delete events and 10m resyncs; errors use rate-limited retries. Fetches the live desire from Cosmos. A missing desire stops and joins its per-read controller; an unchanged target leaves the running instance alone, while a target change stops the old instance before building a replacement. Construction failure writes the ReadDesire's Successful condition through the shared status writer; a successful launch does not write a WatchStarted condition. Steady-state content/status belongs to the per-read controller. Shutdown stops all child watches. It manages watches and Cosmos observation status, not target Kubernetes mutations.

Two ReadDesires naming the same Kubernetes object have independent readers and status. For a given ReadDesire key, the instance registry compares only `Spec.TargetItem`, not other desire fields or the child goroutine's completion channel. A child that exits while still registered is not restarted for an unchanged target. Construction errors become status-only when that write succeeds; successful launch is not proof that the Kubernetes watch synchronized.

#### ReadDesireKubernetesController

[Source](../../kube-applier/pkg/controllers/read_desire_kubernetes/controller.go) · **Trigger:** Target Kubernetes events; 60s.

Uses the requested GVR, namespace and name to build a single-object LIST/WATCH, without discovery through a RESTMapper. Requires version/resource/name and waits for the Kubernetes informer to sync before publishing any observation. Add/update/delete events, an initial queue seed and a 60s tick reconcile the read; the tick also detects absence when there is no object event. Fetches the desire live from Cosmos, but reads the target from its Kubernetes informer cache. Successful=True with nil KubeContent means observed absence, not failure; read/marshal errors update the condition without replacing the last content. No target Kubernetes writes occur.

For a core/v1 Secret, the reader deep-copies the informer object before it publishes the observation. The shared redactor retains only a string-valued `tls.crt` entry in `data`. It strips `stringData`, `binaryData` and the last-applied-configuration annotation. It drops malformed data or annotation maps. [Reader](../../kube-applier/pkg/controllers/read_desire_kubernetes/controller.go#L304-L323) · [Secret redactor](../../arohcp-cosmos-client/apihelpers/kubeapplierapihelpers/redact.go#L51-L102) · [Redaction tests](../../arohcp-cosmos-client/apihelpers/kubeapplierapihelpers/redact_test.go)

The [status writer](../../kube-applier/pkg/controllers/desirestatuswriter/desirestatuswriter.go) re-fetches the desire, deep-copies it, skips semantically unchanged writes and propagates ETag conflicts for workqueue retry. Missing desires are a no-op. Instances are created dynamically for requested reads and supply feedback to backend and Fleet.

The shared status writer does not compare the latest spec with the spec used for the Kubernetes action or observation. Apply results and per-read cached content can therefore be written against a newer desire fetched for the status update; the ETag protects that latest document replacement, not the earlier action's target/spec. Successful reads also do not establish a generation or freshness match. LIST/WATCH transport retries belong to the informer; a later disconnected watch can leave cached content available to the 60s tick.

#### union-kube-applier-informers-controller

[Source](../../internal/database/unioninformers/kubeapplier/controller.go) · **Trigger:** Management-cluster informer; backend and fleet.

Queues management-cluster add/update/delete events, waits for the inventory cache and handler to sync, and reconciles each key against the cached management-cluster list. A present cluster starts its per-container ApplyDesire/ReadDesire informer set once; an unavailable client/factory returns an error for rate-limited retry. An absent cluster removes its union entry and cancels/joins its informers, without deleting desires or Kubernetes objects. The initial-sync barrier waits until both desire informers exist and have synced for every currently listed management cluster; it is distinct from the inventory-cache barrier. Provides union listers to backend/Fleet; no domain mutation.

### Management-agent controllers and watchers

[Startup](../../mgmt-agent/cmd/options.go) constructs up to 15 concrete controller/watcher
types and launches them under leader election. `KSMImage` enables KSM;
`MonitoringAPIGroup == "azmonitoring.coreos.com"` enables the monitor translator
and AMA network-policy controller independently of KSM. PodWatcher is always
constructed; its launch also has a defensive nil check. These management-agent actors do not write
Cosmos reconcile-status documents; their Kubernetes and Azure effects are listed below. The node-health controller is instantiated
even when its dynamic configuration disables detection.

There are twelve unconditional types, including `acm-uninstall`,
`acm-ownership-cleanup` and `cleanup-orphaned-klusterlet-namespace`, and three optional
types, with launches subject to the feature gates above. The leader callback starts informer factories before launching each
controller; individual controllers own their cache barriers. A failed `Run` is logged,
not restarted by a supervisor. The metrics/health HTTP servers and leader-election
loop are supporting infrastructure, not extra controllers; health endpoints returning
200 do not certify reconciliation readiness.

#### BackupCleanup

[Source](../../mgmt-agent/pkg/controller/backupcleanup/controller.go) - [Startup](../../mgmt-agent/cmd/options.go). Registered unconditionally, runs under leader election after all three informer caches sync; no Cosmos reads or writes, including controller-status records.

**Trigger:** `velero/<backup>` keys from all Backup add/update/delete events. HostedCluster events route by HC namespace; BackupRepository events route by `spec.volumeNamespace`, using an included-namespace index over all backups, independent of eligibility. Updates route both old and current objects, including HC 10m resyncs. Startup also enqueues all backups. Velero informers have no label filters or periodic resync. Pending work polls after 1m; errors use rate-limited retries. DeleteBackupRequests, DataUploads, Restores and DataDownloads have no informer here.

**Recognition and gates:** Live-reads the Backup; requires a nonempty label-valid UID, `spec.storageLocation`, a valid HCP cluster ARM resource ID in `azure.microsoft.com/hcp-cluster-azure-resource-id`, and exactly the two ARO namespaces (either order): HC namespace matching `^ocm-[a-z][a-z0-9]{0,9}-[a-z0-9]{32}$` and a DNS-label-valid control-plane namespace formed as `<hcNamespace>-<suffix>` with a DNS-label-valid suffix. See the [backup builder](../../internal/backup/backup.go). Nonconforming backups are left for operator intervention; no HC name is guessed from the suffix. Any HC in the HC namespace, even terminating, preserves the backup. Only a successful, complete live HC list with no items authorizes cleanup, never an informer cache miss or API error.

Presence of `mgmt-agent.aro-hcp.azure.com/preserve-backup`, regardless of value, opts out a Backup or a BackupRepository whose `spec.volumeNamespace` matches either namespace and whose `spec.backupStorageLocation` matches the backup. Repository protection is checked before scanning requests or operations; protected backups wait for informer events without polling. Before each mutation, rechecks the Backup UID/resourceVersion/scope/phase, repository opt-outs and HC absence using live reads; incomplete lists do not authorize mutation.

Backup phases `Completed`, `PartiallyFailed`, `Failed`, `FailedValidation` and `Deleting` permit cleanup. DataUploads are selected by `velero.io/backup-name` using Velero's normalized backup name, not by UID. Restores match `spec.backupName`, or, while that field is empty, `spec.scheduleName` matching the Backup's `velero.io/schedule-name` label; pending schedule-selected restores therefore protect candidate backups. Restores must be `Completed`, `PartiallyFailed`, `Failed` or `FailedValidation`, but even terminal Restores can leave active DataDownloads. Downloads match an associated Restore's name/UID labels or the same source namespace (HC or control-plane) and backup storage location, including when the Restore is gone. Uploads/downloads must be `Completed`, `Failed` or `Canceled`; missing/unknown phases are active and defer cleanup.

**Effects and completion:** A pure planner requests live observations and produces actions; the handler gathers/plans twice before mutations. Non-forced SSA creates a deterministic UID-derived `DeleteBackupRequest` in `velero` with `spec.backupName` and Velero backup-name/UID labels, without a Backup owner reference; status belongs to Velero. The request hands deletion of the Backup and its data to the external Velero server. Existing requests are polled; conflicting requests cause error retries. If its matching request is `Processed` but the Backup remains, deletes that request with UID/resourceVersion preconditions, then rechecks eligibility before recreating it on a later pass. A live Backup GET returning NotFound ends work for that key; request success or elapsed time does not prove repository GC completed. The management-cluster install job selects the Velero server and the Azure and HyperShift plugins by digest. [Chart values](../../velero/deploy/values.yaml#L14-L22) · [Install arguments](../../velero/deploy/templates/install-job.yaml#L40-L52)

This controller never directly deletes Backups, repositories or blobs; [RepositoryCleanup](#repositorycleanup) handles retirement separately. Both are independent of ARM deletion completion and backup TTL. Opt-outs cannot cancel requests already handed to Velero; labels are not a server-side UID fence (Velero resolves `spec.backupName`), and live rechecks cannot eliminate concurrent name reuse or new HCs/opt-outs/operations. A DBR stuck `InProgress` is not repaired here: its Backup remains and blocks repository retirement.

#### RepositoryCleanup

[Plans](../../mgmt-agent/pkg/controller/repositorycleanup/plan.go) - [API handler](../../mgmt-agent/pkg/controller/repositorycleanup/controller.go) - [Types](../../mgmt-agent/pkg/controller/repositorycleanup/types.go) - [Startup](../../mgmt-agent/cmd/options.go). Registered unconditionally under leader election; no Cosmos reads/writes or inherited controller-status records.

**Trigger and inputs:** Startup enqueues all repositories/cleanup CRs after cache sync. Unfiltered `velero` informers watch repositories, cleanup CRs, BSLs, Backups, Schedules, Restores, DataUploads/DataDownloads, PodVolumeBackups/PodVolumeRestores, Jobs and Pods; the shared all-namespace HC informer resyncs at 10m. Events route related keys through namespace/repository/maintenance indexes; BSL and ambiguous-consumer events fan out broadly. Workers read inventories from these caches; maintenance indexes select own and same-volume Jobs plus label/owner-associated Pods without status filtering. Repository/cleanup targets and handoff records use direct GETs. Before lifecycle mutations and after a sweep, targeted live checks confirm HC absence, the retiring repository's BSL and label-selected maintenance Jobs/Pods. Pure `PlanRepository`/`PlanCleanup` consume these observations and produce actions. Pending/blocked work rechecks at 1m, completed tombstones at 10m; errors use rate-limited retries, not a GC deadline.

**Gates:** Recognized ARO Kopia volume namespace and a resolvable current public-Azure BSL target. No HC in the base namespace (even terminating), matching/unscoped Backups or Schedules (even paused), potentially associated active transfers/restores/pod-volume operations, or overlapping/ambiguously aliased repositories. Unknown phases/scopes and incomplete observations block. `preserve-backup` on a repository or cleanup CR blocks retirement; any matching or unscoped retained Backup also blocks. Identity conflicts block handoff; SSA field-manager ownership is not an eligibility gate. See [operator semantics](../backups.md#repository-retirement).

`Canceled` is terminal for DataUploads, DataDownloads, PodVolumeBackups and PodVolumeRestores; `Canceling`, missing and unknown phases remain blocking. Finalizer release uses SSA omission; if another manager retains the entry, the controller observes the remaining object rather than assuming the apply deleted it.

Velero receives the deployment’s `cloudEnvironmentName` as `AZURE_CLOUD_NAME`. The US Government chart fixture renders `AzureUSGovernmentCloud`. RepositoryCleanup resolves its own target from the referenced BackupStorageLocation before adding its finalizer. It requires a public Azure blob endpoint and rejects unsupported endpoint or cloud overrides. A Velero cloud setting alone cannot authorize retirement in another cloud. [Chart value](../../velero/deploy/values.yaml#L2) · [Credential template](../../velero/deploy/templates/credentials-secret.yaml#L13) · [Rendered fixture](../../velero/testdata/zz_fixture_TestHelmTemplate_velero_us_government_cloud.yaml#L35) · [Retirement gate](../../mgmt-agent/pkg/controller/repositorycleanup/plan.go#L192-L220) · [Target resolution](../../mgmt-agent/pkg/controller/repositorycleanup/storage/target.go#L95-L121)

**Handoff:** Adds `mgmtagent.aro-hcp.azure.com/repository-cleanup` by default to supported, non-preserved repositories before deletion; already-terminating unprotected repositories are not retroactively finalized. Once gates pass, requests repository deletion, then SSA-applies `velero/repo-<repository-UID>` as a `BackupRepositoryCleanup`. Its [CRD](../../mgmt-agent/deploy/templates/backuprepositorycleanup-crd.yaml) enforces whole-spec immutability for repository name/UID/volume namespace and resolved account URL/container/prefix. The intent has the same finalizer by default and no owner reference. A subsequent live GET must verify the protected matching intent before releasing the repository finalizer: **handoff only, not a hold during storage cleanup**.

**External effects:** After repository-name absence (any UID blocks) and fresh consumer checks, waits for active/ambiguous maintenance to finish. Active foreign same-volume maintenance blocks regardless of the current BSL, since workers may have loaded an older target. Terminal foreign Jobs are ignored and never deleted; their active same-volume Pods still block independently. Only recognized terminal Jobs and associated terminal Pods are deleted and awaited, one object per pass with Jobs first. Non-forced SSA uses separate repository/intent/status field managers; existing-object updates and deletes carry UID/resourceVersion safeguards. The agent then directly invokes the [Azure prefix deleter](../../mgmt-agent/pkg/controller/repositorycleanup/storage/delete.go), authenticated with its own identity, for exactly `<BSL-prefix>/kopia/<volumeNamespace>/`. [Resolution](../../mgmt-agent/pkg/controller/repositorycleanup/storage/target.go) supports only the current public Azure endpoint/configuration and nonempty base prefix; no broader fallback. Container-scoped Storage Blob Data Contributor must be deployed before the agent; see [prerequisites](../backups.md#authentication).

**Status and completion:** Only cleanup keys write `status.conditions[Complete]`, with reasons `Blocked`, `WaitingForRepository`, `DrainingMaintenance`, `DeletingBlobs`, `SweepFailed`, or `CleanupComplete`. Repository-key blockers are logged. Bounded Azure sweeps retry, delete live blobs/versions/snapshots through normal APIs, and verify a fresh empty listing; they do not permanently purge retained soft-deleted history. `Complete=True` requires a successful sweep plus refreshed cached inventories and targeted live checks, not fully live reads of every dependency, a stored condition or elapsed time. Completed CRs retain their finalizer and no owner references, monitoring events and re-sweeping at 10m for late writers. Explicit CR deletion requires a fresh sweep/check before finalizer release and ends that protection. No atomic Kubernetes/Azure writer fence exists; opt-outs cannot cancel an underway sweep. Keep tombstones by default and prohibit namespace/CRD removal until obligations, including late-writer risk, are settled.

**Delegated safety limits:** Backups/Schedules block by included namespace,
independent of phase or paused state; malformed, absent or wildcard scopes also
block. Active Restores/PodVolumeRestores block every target because the planner
cannot establish a disjoint source for them. Repository alias checks positively exclude AWS/GCP
BSLs or disjoint recognized Azure scopes; unresolved Azure shapes fail closed.
Maintenance association uses repository labels, Job names/UIDs and volume args;
recognition requires a single `velero-repo-maintenance-container` running
`/velero repo-maintenance` with matching Kopia/volume args. It is not an inventory
of arbitrary writers hidden outside these associations.

The driver applies status separately, then re-observes and compares the complete
lifecycle action before mutation; a changed action defers for 1s. Backups,
Schedules, transfers, aliases and foreign maintenance remain informer-derived;
live confirmation does not replace every inventory with a namespace-wide LIST.
A successful blob sweep is an in-memory receipt only. Post-sweep verification
checks cleanup UID/spec again; explicit intent deletion persists completion
before a later fresh sweep can release its finalizer. Stored `Complete=True`
never substitutes for that receipt and may remain True during a new re-sweep.
Azure work has a 2m timeout, at most 256 delete calls total and 16 pages in each
of its two listing scans; exhaustion is retryable partial work. The second scan
starts from the prefix beginning to detect remaining live versions/snapshots. Only a matching
BlobNotFound/ContainerNotFound code **and** HTTP 404 counts as absence; generic
endpoint 404 or authorization failures do not. No account/container deletion or
permanent soft-delete purge is attempted.

#### SnapshotPVCFinalizerCleanupController

Runtime name: `snapshot-pvc-finalizer-cleanup`.

[Source](../../mgmt-agent/pkg/controller/snapshotpvcfinalizercleanup/controller.go) · [Startup](../../mgmt-agent/cmd/options.go). Unconditionally constructed and run under leader election after PVC and VolumeSnapshot informer caches sync; no Cosmos reads or writes.

**Trigger:** Namespaced PVC keys on PVC add/update when deleting with `snapshot.storage.kubernetes.io/pvc-as-source-protection`; VolumeSnapshot delete (including tombstones) queues the named source PVC regardless of namespace state. PVC and snapshot informers have 10m resync; no separate periodic sweep. A candidate still within the one-minute PVC deletion grace period is requeued with `AddAfter` for the remaining time. Errors, including API/list/update conflicts, use rate-limited retries. A snapshot that still references the PVC leaves it unchanged, waiting for snapshot deletion or another informer event rather than polling.

**Gate and inputs:** Reconciliation checks the cached PVC's deletion timestamp, snapshot finalizer and grace period without reading or watching Namespace objects. Both cached and live VolumeSnapshot lists must have no snapshot whose `spec.source.persistentVolumeClaimName` matches the PVC. A cached match blocks even if the API no longer has it; a live match blocks if the cache missed it. An incomplete live list or read error cannot authorize removal. There is no live PVC GET; a stale cached PVC update uses its cached UID and resource version, so API conflicts or NotFound are retried.

**Effect and completion:** Updates a copy of the cached PVC's `metadata.finalizers` with its cached resource version, removing only `snapshot.storage.kubernetes.io/pvc-as-source-protection`; it neither deletes the PVC nor changes snapshots or other finalizers. Kubernetes and other controllers can then complete PVC deletion, including PVCs that block namespace teardown; [ClusterResources](#clusterresources) waits for kube-applier to observe namespace absence during cluster deletion. Cleanup applies to deleting PVCs in any namespace, not only terminating control-plane namespaces. It is not a prerequisite for every cluster delete or an ARM-operation completion gate.

#### SwiftNICController

Runtime workqueue name: `SwiftNIC`.

[Source](../../mgmt-agent/pkg/controller/controller.go) · [Startup](../../mgmt-agent/cmd/options.go).

**Trigger/gate:** Node add/update and 10m informer resync; waits for the Node cache.
Any existing `status.capacity["aro.openshift.io/swift-nic"]`, including zero, skips
work. Empty or malformed `spec.providerID` also skips without an active retry;
all Node lister errors are treated as no-ops. Azure lookup and status-apply errors
use rate-limited retries. There is no Node Ready or deletion gate.

**Inputs/effects/completion:** Parses an `azure:///` VMSS-instance provider ID and
GETs that Azure VM (clients are cached, VM responses are not). Counts NIC
configurations whose `Primary` is nil or false, skipping nil configurations;
missing network configuration yields zero. This is a configuration count, not
a NIC health probe. Non-forced status SSA with field manager `mgmt-agent-swift-nic`
sets only Node capacity, not allocatable. Successful apply ends the pass and the
existing-field gate prevents automatic correction of stale or zero counts.
No Azure mutation or Cosmos write.

#### node-health

[Source](../../mgmt-agent/pkg/controller/nodehealth/controller.go) · [Startup](../../mgmt-agent/cmd/options.go). **Trigger:** Node add/update, Pod add/update/delete and Pod-involved Event add/update; Node-name queue with rate-limited errors. A 30s sweep queues the union of SWIFTv2 nodes and already-wedged nodes, so lost applicability can retire a stale label. Node, Pod and Event caches must synchronize; there is no extra warm-up interval.

Runs the compiled detector registry on cached Node/Pod/Event evidence for nodes labeled `kubernetes.azure.com/podnetwork-swiftv2-enabled=true`. Ready nodes use the `swift-vf-teardown` and [cni-plugin-not-initialized](../../mgmt-agent/pkg/controller/nodehealth/detectors/cni_plugin_not_initialized.go) pod detectors; non-Ready nodes use `never-ready`. The CNI detector requires at least three distinct nonterminating, nonterminal pods, each with `PodReadyToStartContainers=False` for at least 20 minutes, correlated by UID with matching `NetworkNotReady` events in the last 20 minutes. A qualifying recent sandbox success prevents it firing; event repetition alone does not increase the pod count.

**Delegated gates:** [SWIFT teardown](../../mgmt-agent/pkg/controller/nodehealth/detectors/swift_vf.go)
requires two pods each stuck for 10m, matching `FailedCreatePodSandBox` network
interface/unreachable/mtpnc/DHCP-timeout signatures within 10m. Only successes
from Pods requesting or limiting the SWIFT NIC resource (regular or init
containers) suppress this detector; the CNI detector considers all Pods.
The [shared evaluator](../../mgmt-agent/pkg/controller/nodehealth/detectors/signature_detector.go)
excludes host-network Pods from success evidence. It accepts a recent
`PodReadyToStartContainers=True` transition, or a terminal Pod's latest qualifying
first-run container start (terminated regular/init container, restart count zero).
Terminating Pods may still supply success evidence. Success timestamps must be
within the window in absolute distance from now, including small future skew.
Events are indexed by emitting `Source.Host`, then matched by Pod UID; missing
UIDs are ignored. Failures use latest Event timestamp with fallback, not Event
counts. Unlike the success-time check, failure Events have only a lower time
cutoff, so future-dated Events are not explicitly rejected. A False Pod condition's
zero transition time is not rejected either; dwell uses that value as supplied.
Evidence is limited to objects still in the informer caches.

[Never-ready](../../mgmt-agent/pkg/controller/nodehealth/detectors/never_ready.go)
uses a Node-only heuristic: a non-True Ready condition, nonzero creation and
transition times, transition between creation and creation+2m, and age at least
30m. It does not read a full readiness history or Azure VM provisioning state.
The controller retires a stale `wedged` label when no detector applies, regardless
of readiness. On a node within scope, the first firing detector wins. If none
fires on a Ready node labeled `wedged`, the detector annotation
determines what counts as recovery. When it names an applicable pod detector,
only fresh sandbox success in that detector’s scope clears the label. For
`swift-vf-teardown`, that requires a pod requesting or limiting a delegated NIC.
If the annotation is absent, unknown, or names a detector that no longer applies
or is node-only, success from any applicable pod detector qualifies. Within
scope, a Ready node without qualifying evidence and a non-Ready node on which
no detector fires both yield Unknown. The three detector instances run inside this controller.
[Decision](../../mgmt-agent/pkg/controller/nodehealth/detectors/decide.go#L252-L313) · [Recovery owner](../../mgmt-agent/pkg/controller/nodehealth/detectors/decide.go#L147-L158) · [Recovery cases](../../mgmt-agent/pkg/controller/nodehealth/detectors/decide_test.go#L880-L956)

Labels/annotates wedged nodes and emits events/metrics; removes labels on healthy/not-applicable verdicts and leaves them unchanged when evidence is Unknown. It does not cordon, evict or delete nodes. The watched [configuration](../../mgmt-agent/pkg/controller/nodehealth/config.go) controls only `enabled` (default false); detector definitions and thresholds are compiled, not runtime-configurable. No Cosmos domain write.

**Persistence/disable behavior:** Missing config keys or invalid strict YAML retain
the last configuration; ConfigMap deletion restores disabled defaults. Disabled
mode retains informer observation but skips enqueue/reconcile and resets gauges;
it does **not** remove existing Node labels. Hot enable uses current cached
evidence on the next event/sweep. The ConfigMap is not a fourth cache barrier.
The [labeler](../../mgmt-agent/pkg/controller/nodehealth/labeler.go) writes
`node-health.aro-hcp.azure.com/status=wedged` plus detector/reason/signature/observed-at
annotations with JSON merge patch, not status SSA. A complete same-detector
record is a cache-only no-op; otherwise a live Node GET rechecks record presence
before patch. Annotation completeness checks presence, not continuously updated
evidence values; the same detector preserves a nonempty observed-at timestamp.
Unlabel removes only an exact `wedged` value and its owned annotations, leaving
foreign label values untouched. GET/patch NotFound is a no-op; other failures
retry. The patch carries no UID/resourceVersion precondition, and the live GET
does not recompute the cached detector verdict. Successful patch emits an Event
and action metrics; label-record repairs can increment detection counts too.
Gauges are rebuilt from cached labels each sweep, not a proof of mitigation.

#### capacity-reporting

[Source](../../mgmt-agent/pkg/controller/capacityreporting/controller.go) · [Startup](../../mgmt-agent/cmd/options.go). **Trigger:** Immediate pass after startup, then 30s between passes; no event workqueue. The 25s timeout covers collection, not the report GET or status apply.

After Node, Pod, Namespace, HCP and HostedCluster informer sync, creates the singleton CapacityReport `cluster` (AlreadyExists is accepted). Other create errors exit `Run`; subsequent passes GET the existing report rather than recreating it if deleted. Each pass uses cached worker nodes, HCPs, namespace mappings and Pod requests, plus a live cluster-wide PodMetrics list, then force-applies status: per-SKU allocatable capacity, legacy requested/used resources, ready/not-ready HCP resource IDs, overall/ready HCP resource totals, observed-size buckets, `LastReportedAt` and `ReportCurrent`. Collection failure retains the last payload/timestamp and attempts to write `ReportCurrent=False`; successful collection writes True. GET or apply failure cannot guarantee a failure-condition update. Errors are logged/counted and retried on the next periodic pass. Kube-applier mirrors the report for fleet consumers; this actor has no Cosmos or Azure mutation.

**Aggregation gates:** Only nodes labeled `aro-hcp.azure.com/role=worker` with
a nonempty instance-type label enter the SKU counts; only `Ready=True` nodes
contribute allocatable resources. Unschedulable or deleting nodes are not excluded
by separate gates. Requests sum regular containers of Running/Pending Pods in
any cached HCP namespace, not Unknown Pods, init containers or Pod overhead.
Usage sums returned PodMetrics containers in those namespaces without joining
Pod phase or checking metric freshness; SWIFT NIC usage is replaced by requested
NIC count. HCP grouping uses `Available=True` and the namespace's ARM annotation;
missing namespace/annotation silently omits the ID rather than failing collection.
IDs are sorted/deduplicated within each readiness list, not across both lists.
Deleting HCPs are not separately excluded. Thus `ReportCurrent=True` records
successful collection, not complete ID mapping or a freshness guarantee for
every metric. The condition retains transition time when its status is unchanged
and uses observedGeneration zero.

Request and usage aggregation always includes CPU, memory and `aro.openshift.io/swift-nic` quantities, with zero values when no matching workload exists. This stable nonempty map avoids null status writes during server-side apply. The [CRD](../../mgmt-agent/deploy/templates/capacityreport-crd.yaml) makes `status.hostedControlPlanes` optional and atomic: the sole writer replaces the complete ready/not-ready grouping on each apply, including transitions to empty lists.

**Readiness and size accounting:** `status.hostedControlPlanes.resources` measures
all HCP namespaces; `readyResources` measures namespaces with an HCP whose
`Available` condition is True. Each population sums a namespace only once,
independently of ARM-ID availability. Successful collections always publish both
objects. For an empty population, the usage and requested maps each contain
zero quantities for CPU, memory and SWIFT NICs. The collector also writes the
overall totals to legacy `status.usage`/`status.requested`.

For `byClusterSizingConfiguration`, the HCP's
`hypershift.openshift.io/cluster` annotation must identify exactly
`namespace/name` of a cached HostedCluster. Its observed
`hypershift.openshift.io/hosted-cluster-size` label must be nonempty, lowercase,
a valid Kubernetes label value, and not `default`. Missing/malformed associations,
cache misses and invalid labels omit size attribution without failing collection;
their resources still contribute to overall/ready totals. This is observed size,
not requested size or proof that a particular sizing configuration exists.

Buckets are sorted by size and contain `readyResources` and `readyCount`.
An attributed bucket with no ready HCP still has zero totals/count. `readyCount`
counts distinct ready ARM-ID annotation strings with exact, case-sensitive
equality; resource totals count measured namespaces, not IDs. Missing identity can
therefore contribute resources without increasing readyCount. No deduplication
across different size buckets is implied. Buckets are not exhaustive, and an
empty bucket list is not proof of a legacy report. Nil overall/ready totals mean
unreported, not zero. Collection failures retain existing optional fields,
buckets and timestamp while setting `ReportCurrent=False`.

[Collection tests](../../mgmt-agent/pkg/controller/capacityreporting/controller_test.go)
cover size attribution, readiness, empty populations, duplicate identities and
failure retention. [Fleet averages](../../fleet/pkg/controllers/hcpresourcerequirements/compute.go)
consume ready-only totals and optional size buckets; scheduling consumes overall
HCP totals only when ReportCurrent is True and those totals are present. Neither
consumer falls back to legacy top-level totals. See the [accounting flow](#capacity-reporting-observed-populations).

#### KSMHCPController

The management agent registers the `KSMHCP` queue when `--ksm-image` is nonempty.
Under leader election it starts the informer factories and runs the configured workers.
The chart builds `--ksm-image` from the registry, repository and digest in
`mgmt.prometheus.kubeStateMetrics.image` and passes `mgmt.monitoringApiGroup`
separately. The controller captures the image at startup. When an agent rollout
changes the configured digest, the controller uses it on the next eligible
reconcile of each existing HCP.
[Management-cluster defaults](../../config/config.yaml#L888-L892) · [Controller construction](../../mgmt-agent/pkg/controller/ksmhcp/controller.go#L126-L148) · [Chart values](../../mgmt-agent/values.yaml) · [Deployment flags](../../mgmt-agent/deploy/templates/deployment.yaml#L24-L31) · [Registration](../../mgmt-agent/cmd/options.go#L381-L410) · [Launch](../../mgmt-agent/cmd/options.go#L645-L654)

Workers wait for six caches. The HostedControlPlane (HCP) and the four KSM-labeled
child informers resync every ten minutes. Deployment, Service, ConfigMap and
selected-group ServiceMonitor events enqueue the HCP named by a matching owner
kind and API version. The sixth cache is the cluster-wide Namespace informer
shared with capacity reporting, with zero periodic resync. Adding a namespace
with a nonempty Azure resource ID annotation, or changing or removing its value,
enqueues each cached HCP in that namespace. HCP events also enqueue the HCP.
A missing or deleting HCP ends the pass. An HCP without `KubeAPIServerAvailable=True`
waits for another event or resync. Reconciliation errors use rate-limited retries.
[Informer setup](../../mgmt-agent/cmd/options.go#L224) · [Handlers and cache barrier](../../mgmt-agent/pkg/controller/ksmhcp/controller.go#L117-L307) · [Worker and readiness gate](../../mgmt-agent/pkg/controller/ksmhcp/controller.go#L322-L368)

The controller force-applies an HCP-owned ConfigMap, single-replica Deployment
and Service in order. It writes the startup image to the `kube-state-metrics`
container in the Deployment’s Pod template. Once the Deployment apply succeeds,
it proceeds to the Service without waiting for Pods to pull the image or become
Ready. The Pod template references the `service-network-admin-kubeconfig` Secret
and configures KSM to read guest Nodes and IngressControllers.
The controller applies the workload without reading or
watching that Secret. Before applying the ServiceMonitor, the controller
reads the HCP's `spec.clusterID` and looks up its namespace in the cache for
`azure.microsoft.com/hcp-cluster-azure-resource-id`. Missing values, including
a namespace cache miss, omit the corresponding labels. Another lookup error
stops the pass after the workload and Service have been applied.
[Reconcile order](../../mgmt-agent/pkg/controller/ksmhcp/controller.go#L370-L420) · [Deployment and Service apply calls](../../mgmt-agent/pkg/controller/ksmhcp/controller.go#L447-L466) · [Identity lookup](../../mgmt-agent/pkg/controller/ksmhcp/controller.go#L277-L289) · [Workload builder](../../mgmt-agent/pkg/controller/ksmhcp/resources.go#L191-L285) · [Deployment fixture test](../../mgmt-agent/pkg/controller/ksmhcp/controller_test.go#L231)

The ConfigMap and Deployment allowlist expose five guest IngressController
condition families. They are `ingresscontroller_available`, `ingresscontroller_load_balancer_ready`,
`ingresscontroller_dns_ready`, `ingresscontroller_deployment_available` and
`ingresscontroller_degraded`. Each StateSet asks kube-state-metrics to select a condition by type and
export its status across `True`, `False` and `Unknown`. The expected result for a
present condition is 1 for its reported status and 0 for the others. An absent
condition has no series. The local fixtures verify the configuration and
allowlist. The external KSM binary interprets the StateSets. For these five
families, metric relabeling adds `_id` from the HCP and `resource_id` from its
namespace whenever the corresponding value is known.
Node metrics and `ingresscontroller_info` retain their existing labels. Target
relabeling supplies `microsoft_metrics_include_label=hcp` even on synthetic
`up` and `scrape_*` series. The monitor also labels samples with the HCP
namespace and restores the guest namespace from nonempty `exported_namespace`.
[StateSets and allowlist](../../mgmt-agent/pkg/controller/ksmhcp/resources.go#L46-L131) · [Identity filter](../../mgmt-agent/pkg/controller/ksmhcp/resources.go#L152-L175) · [Monitor builder](../../mgmt-agent/pkg/controller/ksmhcp/resources.go#L318-L366)

After applying its monitor directly in the selected API group, the controller
deletes the same-name monitor in the other group without testing its UID or
owner. NotFound and NoMatch complete that cleanup. HCP owner references allow
Kubernetes to garbage-collect the children after HCP deletion. Disabling KSM
stops reconciliation and leaves existing resources in place. These writes stay
in Kubernetes. [Cleanup](../../mgmt-agent/pkg/controller/ksmhcp/controller.go#L424-L446) · [Apply options](../../mgmt-agent/pkg/controller/ksmhcp/controller.go#L448-L479)

#### monitor-translator

[Source](../../mgmt-agent/pkg/controller/monitortranslator/controller.go) · [Startup](../../mgmt-agent/cmd/options.go).

**Trigger/gate:** Source `monitoring.coreos.com/v1` ServiceMonitor/PodMonitor add,
update and delete events; resource/namespace/name keys, 10m informer resync and
rate-limited error retry after both caches synchronize. Registered only for the
`azmonitoring.coreos.com` monitoring API group. Requires a HostedControlPlane
owner reference. The informer excludes KSM-labeled monitors and reconciliation
checks that exclusion again; KSM owns its target-group monitor directly.

The frontend and management-agent charts also create service-level monitors in
their configured API groups and set the target label
`microsoft_metrics_include_label=service`. When the translator sees a source-group
monitor from either chart, it skips translation because the monitor has no
HostedControlPlane owner reference.
[Frontend monitor](../../frontend/deploy/templates/servicemonitor.yaml) · [Management-agent monitor](../../mgmt-agent/deploy/templates/servicemonitor.yaml) · [Translation guards](../../mgmt-agent/pkg/controller/monitortranslator/controller.go#L256-L275)

The HCP owner-reference check matches kind/API version only: no live HCP read,
availability gate or source deletion-timestamp gate. A source that loses the
owner reference or gains the KSM label is skipped, not explicitly pruned.

**Effects/completion:** Copies the source spec, name, namespace and labels into
the corresponding `azmonitoring.coreos.com/v1` monitor, adding the
`microsoft_metrics_include_label=hcp` **target** relabeling (`relabelings`) only where absent. Uses
forced server-side apply with its own field manager and a source-monitor owner
reference. A successful patch completes the reconcile, not confirmation of
metric ingestion. A source cache lookup error leaves the target untouched;
Kubernetes garbage collection handles source deletion via the owner reference.
No Cosmos or Azure mutation and no target-monitor watch.

Translation copies neither annotations nor source status. Include-label detection
checks only the target label name, so an existing rule with another value/action
is retained rather than corrected. An unreadable source spec is logged but does
not itself fail translation; the resulting metadata-only apply is still attempted.

Switching back to `monitoring.coreos.com` stops the translator; it does not
actively remove previously translated AMA monitors. Those remain until their
source monitor is deleted (including transitive HCP garbage collection). This
differs from KSM's explicit stale-monitor deletion across monitoring API groups.

HyperShift's [installer](../../hypershiftoperator/deploy/templates/installer.job.yaml)
selects the SRE metrics set. Its [etcd allowlist](../../hypershiftoperator/deploy/templates/sre-metrics-set.configmap.yaml)
retains `etcd_network_active_peers`, `etcd_network_disconnected_peers_total`
and `etcd_network_peer_sent_failures_total` in both the default and performance
profiles. The [chart test](../../tooling/helmtest/testrunner/hypershift_metrics_test.go)
checks both profiles. This selection controls which samples a scrape retains;
monitor translation copies the monitor spec and supplies the target routing label.

#### ama-network-policy

[Source](../../mgmt-agent/pkg/controller/amanetpolicy/controller.go) · [Startup](../../mgmt-agent/cmd/options.go).

**Trigger/gate:** HostedControlPlane and controller-labeled NetworkPolicy events
enqueue the HCP namespace/name; 10m informer resync and rate-limited error retry
after both caches synchronize. Registered only for the `azmonitoring.coreos.com`
monitoring API group. Missing or deleting HCPs skip apply and leave owner-reference
garbage collection to Kubernetes; HCP availability is not an additional gate.

**Effects/completion:** Force-applies `ama-metrics-allow` in the HCP namespace,
owned by that HCP. The ingress policy selects all namespace pods and permits
traffic from `kube-system` pods labeled `rsName=ama-metrics`, without a port
restriction. It therefore isolates selected pods for ingress; other network
policies must still allow required control-plane traffic. Successful SSA completes
this reconcile, not a connectivity probe. No Cosmos or Azure mutation.

Switching away from AMA disables this controller, not its existing policies;
there is no explicit rollback deletion. HCP owner-reference garbage collection
remains the cleanup path.

#### ConfigMapWatcher

Implementation type name; no separate named controller workqueue.

[Source](../../mgmt-agent/pkg/controller/cmwatcher.go) · [Startup](../../mgmt-agent/cmd/options.go).

Watches ConfigMaps named `router` across all namespaces, with zero periodic resync.
`Run` waits for cache synchronization; add/update/delete callbacks log full snapshots;
delete handles tombstones. Updates are not filtered for data changes. There is
no workqueue or controller-level retry, no Cosmos write and no API mutation
(the logging helper sets GVK on the informer object in memory).

#### PodWatcher

Implementation type name; no separate named controller workqueue.

[Source](../../mgmt-agent/pkg/controller/podwatcher.go) · [Startup](../../mgmt-agent/cmd/options.go).

Always watches Pods cluster-wide, independently of KSM, with zero periodic
resync and a cache-sync barrier. Add/delete log snapshots, including tombstone
deletes. Updates log only changes to the name-to-state-type maps for regular,
init or ephemeral containers: Running, Waiting, Terminated or unknown. Changes
to reasons, readiness or restart counts alone do not qualify. Logging sets GVK
on a shallow copy; no workqueue, Cosmos write or API mutation.

#### ResourceWatcher

The per-resource informer names concatenate `resource-watcher/` and `GVR.String()`;
these dynamic informer instances belong to this one watcher type.

[Source](../../mgmt-agent/pkg/controller/resourcewatcher.go) · **Trigger:** Configured Kubernetes resources and CRDs.

Logs initial lists and watch snapshots through reflectors whose stores retain no object cache and perform no periodic resync replay. Watches discovered matching CRD groups plus explicit namespaces, nodes, config maps, endpoints, PVCs, services, workload controllers, jobs/cronjobs, PodMonitors/ServiceMonitors, SecretProviderClasses/SecretSyncs, network policies and disruption budgets. Newly matching CRDs cause process restart so watches can be rebuilt; no Cosmos domain write.

Discovery accepts partial results when resource lists are available; complete
failure returns an error. Discovered resources must support both list and watch,
must not be subresources, and must match the configured group suffixes. These
include the exact `acn.azure.com` group and its dot-separated subdomains, including
`multitenancy.acn.azure.com`. The same suffix matching governs discovery and the
new-served-GVR restart check; it is not restricted to multitenancy resources.
Watches are cluster-wide; initial `Replace` signals synchronization, while reconnect
relists can log snapshots again. CRD add/update discovering an unknown served
version in a matching group flushes logs and exits the process with status 1;
it does not wait for CRD Established. CRD deletion does not trigger that restart.
No Kubernetes mutation; process termination is the direct non-logging effect.

#### acm-uninstall

[Source and ordered reconcile](../../mgmt-agent/pkg/controller/acmuninstall/controller.go) ·
[Ownership gates](../../mgmt-agent/pkg/controller/acmuninstall/ownership_gates.go) ·
[Construction and Run](../../mgmt-agent/cmd/options.go) ·
[RBAC](../../mgmt-agent/deploy/templates/clusterrole.yaml).

Unconditionally constructed and run under management-agent leader election. One
startup singleton key drives a single worker; there are no informer event triggers.
Errors use the default rate-limited queue, pending prerequisites/deletion use 30s
delayed retries, and a completed uninstall is rechecked every 15m. All observations
are live Kubernetes reads. No Cosmos domain or inherited Controller-status writes.

Before destructive steps, checks PodNetworks, PodNetworkInstances, then every
HostedCluster and the selected resources in its namespace: NodePools, ConfigMaps,
Secrets, SecretSyncs and SecretProviderClasses, plus its namespace and derived
`<hc-namespace>-<hc-name>` control-plane namespace. Any owner reference of kind
`AppliedManifestWork` or with an API group ending in `open-cluster-management.io`
blocks cleanup. This is a specific ownership scan, not an inventory of all objects
inside the control-plane namespace. Missing APIs/objects treated as NotFound or
NoMatch are empty for the dynamic reads; other read failures retry.

Only after those ownership checks does it GET `hypershift/operator` Deployment and
merge-patch `hypershift.open-cluster-management.io/not-by-mce=true` if needed. A patch
is not completion: it waits for a later GET to confirm the annotation. Deployment
NotFound is an error, not permission to bypass protection. Once all prerequisites
pass, an in-memory latch skips them until this controller is reconstructed; the
15m idle recheck repeats deletion stages, not ownership checks. It does not transfer
owner references itself.

Deletion first lists all ManagedClusters and deletes each except `local-cluster`,
which is left for MCE removal. Non-local registrations already terminating are
not deleted again, and their finalizers are preserved for ACM controllers to
finish cleanup. A successful DELETE is not completion: any non-local registration
still in the list blocks subsequent stages, including MCE removal. An absent
ManagedCluster API (NotFound/NoMatch) counts as empty. The
[managed-cluster cleanup test](../../mgmt-agent/pkg/controller/acmuninstall/controller_test.go)
checks the MCE barrier, preserved finalizers, no repeated deletes and retention of
`local-cluster`; the [ClusterRole](../../mgmt-agent/deploy/templates/clusterrole.yaml)
grants list/delete on `cluster.open-cluster-management.io/managedclusters`.

Deletion then proceeds in order: `MultiClusterEngine/multiclusterengine`, namespace
`multicluster-engine`, all AppliedManifestWorks, then CRDs whose names end in
`.open-cluster-management.io`. Each stage waits for live absence/an empty matching
list before advancing. AppliedManifestWorks have all finalizers cleared by Update
before Delete; the other stages do not force-clear finalizers. Already-terminating
objects are observed, not repeatedly deleted. For OCM CRDs already terminating,
the controller [logs the remaining names and available status conditions](../../mgmt-agent/pkg/controller/acmuninstall/controller.go#L461-L489) while waiting for an empty list. This management-cluster migration is
not a prerequisite in an individual ARM cluster/node-pool/external-auth lifecycle.
See the [focused cleanup diagram](#acm-uninstall-lifecycle).

#### acm-ownership-cleanup

[Implementation and Run](../../mgmt-agent/pkg/controller/acmuninstall/ownership_cleanup_controller.go) · [Construction and leader-elected launch](../../mgmt-agent/cmd/options.go).

**Trigger/inputs:** Four workers consume per-object GVR/namespace/name keys. A
producer live-lists candidates once successfully, retrying list failures after 30s;
it does not continuously discover new candidates after that pass. Candidates are
HostedClusters, their namespaces and derived control-plane namespaces, NodePools,
ConfigMaps, Secrets, SecretSyncs and SecretProviderClasses in HostedCluster
namespaces, plus all PodNetworks and PodNetworkInstances. Only candidates with a
nonempty AppliedManifestWork owner-reference name are enqueued; keys are deduplicated.

**Gates/effects:** Each worker live-GETs the candidate and executes ordered steps.
First it follows the referenced AppliedManifestWork's `spec.manifestWorkName` to
`local-cluster`, and force-applies `spec.deleteOption.propagationPolicy=Orphan` to
nondeleting ManifestWorks. Next it clears all finalizers on referenced
AppliedManifestWorks that are already deleting. Finally it removes only named
AppliedManifestWork owner references from the candidate, preserving other owners.
Each modifying step returns for a subsequent verification pass; pending work waits
30s and errors use rate-limited retry. Missing objects/APIs count as gone. Kubernetes
Update calls retain resource-version concurrency; ManifestWork SSA uses the
`acm-ownership-cleanup` field manager.

**Completion/boundary:** Once all steps observe completion the key drains. This
may release the independent `acm-uninstall` controller's ownership gates; it does
not bypass them or promise all OCM-group owners were removed. The producer's
one-time inventory and the uninstall controller's separately latched prerequisites
are distinct. No Cosmos or ARM operation writes, and no individual cluster lifecycle
gate is added. This is temporary background migration, not a generic ownership
transfer mechanism.

#### cleanup-orphaned-klusterlet-namespace

The management agent starts two workers under leader election. The cluster-wide namespace informer has zero periodic resync. Its add, update and delete handler queues only names matching `klusterlet-` plus a 32-character lower-case Cluster Service ID (`[0-9a-v]`). Workers wait for this handler to receive its initial events. The queue key is the namespace name. [Informer](../../mgmt-agent/cmd/options.go#L224) · [Registration and workers](../../mgmt-agent/pkg/controller/acmuninstall/orphaned_klusterlet_namespace_controller.go#L93-L160) · [Name filter](../../mgmt-agent/pkg/controller/acmuninstall/orphaned_klusterlet_namespace_controller.go#L316-L336) · [Cluster Service ID encoder](../../internal/ocm/csuid.go#L23-L33)

Each pass GETs the namespace live. NotFound finishes the key. Otherwise, live namespaced lists must find **both** HostedClusters and HostedControlPlanes absent before any mutation, including finalizer updates. An absent API counts as an empty list. A protected object or another read error triggers rate-limited retry. The controller uses these two lists as its guard and does not query ManagedCluster registration. [Guard and retry](../../mgmt-agent/pkg/controller/acmuninstall/orphaned_klusterlet_namespace_controller.go#L167-L249) · [List helper](../../mgmt-agent/pkg/controller/acmuninstall/ownership_cleanup_controller.go#L613-L622)

For a nonterminating namespace it issues DELETE and requeues for 30 seconds on acceptance. A deletion timestamp or a racing DELETE NotFound allows the ConfigurationPolicy step to run. It lists policies live and updates those carrying finalizers, clearing **all** their finalizers. Any remaining policies cause a 30-second recheck, including policies already free of finalizers. An empty list or missing policy API finishes the pass even if the namespace still exists. Kubernetes owns the remaining namespace teardown. The worker has its own queue and writes no ARM operation status. [Ordered mutations and completion](../../mgmt-agent/pkg/controller/acmuninstall/orphaned_klusterlet_namespace_controller.go#L251-L312)

The chart grants namespace deletion and ConfigurationPolicy update. For the agent service account its fail-closed namespace DELETE admission policy permits `multicluster-engine` and names matching the same klusterlet ID format. [Role](../../mgmt-agent/deploy/templates/clusterrole.yaml) · [Policy](../../mgmt-agent/deploy/templates/namespace-delete-policy.yaml) · [Deny binding](../../mgmt-agent/deploy/templates/namespace-delete-policy-binding.yaml)

### Sessiongate controllers

[Startup](../../sessiongate/cmd/options.go) constructs exactly two controllers. Both wait for namespace-scoped Session and managed-by-labelled Secret caches (5m resync); the control plane runs only under the leader lease, while the dataplane runs on every replica. Each has configurable workers (default five); the control plane also runs one management-cluster inventory worker. The HTTP server, proxy registry, provider informer factories, metrics and leader-election loop support these controllers and are not additional catalog entries. Neither controller writes Cosmos, including inherited Controller-status documents.

#### SessionControlPlaneController

Runtime workqueue name: `SessionControlPlaneController`. Its
`ManagementClusterInventory` queue is supporting work inside the same controller,
not a third sessiongate controller.

[Source](../../sessiongate/pkg/controller/sessioncontroller.go) · **Trigger:** Session and owned Secret events; provider CSR/annotated CSRApproval events; HCP add/delete or Available-status changes; Session resync and expiry timer. Errors use rate-limited queues.

[Event mapping](../../sessiongate/pkg/controller/helpers.go) handles deletion tombstones for Session reconciliation and owned/annotated objects, but the management-cluster inventory key accepts only a typed Session and the HCP handler accepts only an unstructured HCP. Tombstone-only deletes do not enqueue those latter paths. HCP updates compare only the `Available` condition's presence/status, not its reason, message or observed generation; Session resync remains a separate trigger.

Each pass advances through expiry, HCP availability, credentials, network endpoint and finalization, performing at most one resource action alongside any emitted Event. The Session index drives management-cluster provider registration. Its informer caches must sync before the controller reconciles a Session. A single available HCP in the requested namespace enables credential work. After the Session’s creation time plus TTL, the controller requests Session deletion. [Provider lifecycle](../../sessiongate/pkg/controller/hcpprovider.go)

The controller owns a Session-local Secret and reconciles CSR and approval resources in the management cluster. While the Secret lacks a certificate, the controller [deletes an existing invalid CSR](../../sessiongate/pkg/controller/sessioncontroller.go#L582-L590) for regeneration if its private key is missing or CSR validation fails. The external signer issues the certificate. The controller observes the outcome and updates the Session-owned Secret and readiness. Retries and informer events advance the separate writes. [Credential ownership](../../sessiongate/pkg/controller/credssecret.go) · [Signing requests](../../sessiongate/pkg/controller/csr.go)

The network step only records `https://<hcp.spec.kubeAPIServerDNSName>` and `NetworkPathAvailable=True` when the backend URL is empty: it does not establish private connectivity or probe reachability. Finalization writes the public proxy endpoint and `Ready=True`; it does not await dataplane registration. [Status comparison](../../sessiongate/pkg/controller/status.go) avoids unchanged writes and preserves timestamps when condition status/reason/message/generation are unchanged. Session status uses SSA without force; Secret/CSR/CSRApproval applies use the `sessiongate-controller` manager with force. Events accompany selected actions.

Expiry deletes the Session. Kubernetes owner-reference garbage collection covers its local Secret. Cross-cluster signing resources have a separate lifetime. The controller stops a management cluster’s provider and informer factories when the Session index has no remaining entries for it.

#### DataplaneController

[Source](../../sessiongate/pkg/controller/dataplanecontroller.go) · **Trigger:** Session and credential-secret events.

When a cached Session is ready, each replica reads its credential Secret and registers a local proxy. The first registration for a name creates the transport. Later registrations return the existing endpoint and reuse that transport. Secret or transport-construction errors requeue the Session. Session absence, deletion intent or loss of readiness unregisters the name, cancels its context and closes tracked backend connections. [Reconciliation](../../sessiongate/pkg/controller/dataplanecontroller.go#L123-L165) · [Registration](../../sessiongate/pkg/server/server.go#L156-L177) · [Connection cleanup](../../sessiongate/pkg/server/proxy.go#L148-L159)

A request for a Session missing from the replica’s registry returns HTTP 404. For a registered Session, the proxy checks the identity claim projected by the deployment’s authentication policy. An Azure user’s UPN or a service principal’s object ID must be nonempty and match the registered owner name exactly before forwarding. An unsupported owner type or a missing, empty or mismatched claim returns HTTP 401. [Registry lookup](../../sessiongate/pkg/server/server.go#L200-L214) · [Claim projection](../../sessiongate/deploy/templates/requestauthentication.yaml#L10-L19) · [Owner check](../../sessiongate/pkg/server/middleware/authorization.go#L26-L56)

### SWIFT recorder diagnostics

When enabled, the DaemonSet schedules on Linux nodes labeled for SWIFTv2. Its two controllers share a Pod informer filtered to the local node and produce diagnostic logs. Process readiness requires the discovery log tail and both controllers to be ready. Router health is reported in individual check summaries. A separate host telemetry loop, `swift-node-netwatch`, reports tracked link changes and emits a two-minute heartbeat. These observations have no Cosmos writes or ARM provisioning transitions. [Node selector](../../swift-recorder/deploy/templates/daemonset.yaml#L24-L32) · [Controller construction](../../swift-recorder/cmd/cmd.go#L191-L216) · [Readiness and loop startup](../../swift-recorder/cmd/cmd.go#L243-L271) · [Host link observations](../../swift-recorder/pkg/netwatch/netwatch.go#L69-L103)

#### swift-startup-recorder

Pod events and observed network setup attempts identify a startup episode by namespace, name and UID. Eligible nonterminal, nondeleting Pods on the node request or limit the SWIFT NIC resource and use their own network namespace. The recorder admits candidates within its startup window and configured capacity. In slow mode, recovery at or before the dwell threshold ends the episode without publishing the buffered capture. All mode publishes admitted episodes without waiting for that threshold. Deletion, replacement or loss of eligibility closes the episode. A fixed interval after first recovery and the absolute deadline bound later captures. [Eligibility](../../swift-recorder/pkg/recorder/recorder.go#L165-L225) · [Deployed capture limits](../../swift-recorder/deploy/templates/daemonset.yaml#L44-L54) · [Attempt input](../../swift-recorder/pkg/recorder/recorder.go#L301-L353) · [Sampling and completion](../../swift-recorder/pkg/recorder/recorder.go#L420-L532) · [Dwell tests](../../swift-recorder/pkg/recorder/recorder_test.go#L200-L258)

#### swift-router-check

The reader reconciles cached private-router Pods on its node. It requires a Pod UID, a PNI label and a SWIFT resource request or limit. Host-network, deleting and terminal Pods are ineligible. It observes the router and its discovered connectivity targets and emits a pass summary. Completed checks, including observed network failures, schedule a new pass after 30–36 seconds during the Pod's first ten minutes and after 5–6 minutes thereafter or when creation time is unknown. Execution errors use workqueue backoff. [Router selection](../../swift-recorder/pkg/routercheck/discovery.go#L122-L135) · [Events and retry](../../swift-recorder/pkg/routercheck/controller.go#L95-L191) · [Summary and cadence](../../swift-recorder/pkg/routercheck/controller.go#L226-L270) · [Completed observations](../../swift-recorder/pkg/routercheck/controller.go#L425-L445)

The development-only SWIFT test enables SWIFT networking, creates a cluster and a two-worker node pool, then gives its log verifier 20 minutes. The first query resolves the cluster and namespace from HostedCluster ReadDesire and Fleet snapshots. Once it resolves those coordinates, subsequent polls use them directly. [Test scope](../../test/e2e/swift_recorder.go#L35-L68) · [Test sequence and budget](../../test/e2e/swift_recorder.go#L84-L113) · [Query selection](../../test/util/verifiers/swift.go#L59-L101) · [Snapshot mapping and inventory](../../test/util/verifiers/swift.go#L113-L167)

The verifier requires a positive desired router replica count and at least that many current running routers. Every current router must have a distinct Pod UID and a matching healthy, complete summary for its UID and node, including the expected peer and worker coverage. Emission must fall between test start and evaluation, no later than ingestion. Ingestion must be within the preceding eight minutes at evaluation, with up to one minute of positive clock skew. A sample emitted earlier in the test can pass when it was ingested recently. [Coverage and freshness predicates](../../test/util/verifiers/swift.go#L272-L325) · [Timestamp fixtures](../../test/util/verifiers/swift_test.go#L65-L103)

### External effects and ownership

The [ingress suppression contract](#ingress-certificate-selection-and-legacy-wiring)
separates backend desire filtering from external HCCO guest mutations.
The [deployment topology](../../topology.yaml) omits ACM/MCE, the Maestro agent and the Maestro server.
[Fleet registration](../../fleet/registration/pipeline.yaml) runs independently of ACM policy deployment.
Management-agent's [acm-uninstall](#acm-uninstall) checks ownership prerequisites,
then deletes legacy resources in order. Its resource watcher still observes OCM
API groups during migration. Fleet runtime Ready aggregation remains independent:
both Cluster Service registration and shared ingress conditions must be present
before their True values are combined; otherwise existing Ready is preserved.
Neither legacy cleanup nor desire suppression proves guest certificate delivery,
retention, renewal or validity. Fleet throughput registration is configuration
metadata, not an Azure throughput mutation.

| Resource / system | Actual mutator | Intent, observation and cleanup |
|---|---|---|
| Regional HCP alert episodes | The [service-cluster deployment](../../dev-infrastructure/templates/kusto-grant-ingest.bicep#L73) grants the backend identity database Viewer access when the service Kusto grant is enabled. | The [reader](#hcpalertepisodescachedreader) scopes its query to one regional workspace. The [metrics observer](#clusterupgradenewalertmetrics) reads its snapshot; the [RP alert configuration](../../observability/alerts-rp-services.yaml) consumes the gauges. Neither controller writes to Kusto, Azure Monitor or Cosmos. |
| HostedCluster release payloads | [Image management](#hostedclusterreleaseimagesmanagement) reads Cincinnati after the accepted minor matches the assigned line and writes provider intent. [ClusterResources](#clusterresources) merges the release fields and any nonempty channel into the CS manifest and writes the ApplyDesire. Kube-applier applies the object in the management cluster. | HyperShift consumes the base and optional control-plane payload. The [history reader](#controlplaneactiveversions) records observations independently of ARM completion. |
| Control-plane version rollout | The registered [TriggerControlPlaneUpgrade](#triggercontrolplaneupgrade) completes its reconcile without submitting a CS upgrade policy. The [release-image publisher](#hostedcluster-release-images) supplies the desired payload. | [RolloutVersionPin](#admin-api-post-rolloutversionpin) writes a Fleet policy. [Assignment](#backend-fleet-control-plane-version-rollout) resolves it into provider desired state. [Active-version observation](#controlplaneactiveversions) returns mirrored history for progress accounting, including in-flight rollbacks. |
| Operator identity role-set discovery | No external resource mutator; [frontend GET/list](#operator-identity-role-set-discovery) read the CS versions catalog and local identity configuration | Subscription middleware reads Resources; the response advertises requirements, not confirmed identities or role assignments. No operation, Controller status, cleanup or lifecycle trigger; shared audit forwarding is separate. |
| Node-pool VM image | [NodePoolClusterServiceCreate](#nodepoolclusterservicecreate) sends the optional stored image to Cluster Service on POST. VM provisioning happens downstream. | ARM create completion uses CS status, mirrored NodePool state and the applicable permission check. The [VM image assertions](../../test/e2e/rhcos_marketplace_image.go#L225-L262) observe the provisioned VMs separately. |
| Azure managed resource group | [EnsureManagedResourceGroup](#ensuremanagedresourcegroup) creates and may initiate deletion; [OrphanedManagedResourceGroupCleanup](#orphanedmanagedresourcegroupcleanup) deletes confirmed orphans only in delete mode | EnsureManagedResourceGroup attempts to persist a pending reference before creation, but a pending-write 412 can still allow Azure work; during creation, `Succeeded` plus positive `ManagedBy` ownership confirms the reference. During teardown it promotes an owned pending reference and returns. Later reconciles poll a confirmed group on a persisted, jittered 30-second base interval. Non-owned groups (including unset/empty/malformed ownership) are not adopted and are never deleted by this controller; teardown clears both references without waiting for their absence. During deletion it observes absence and clears references, or initiates deletion of a positively owned group when both deletion timestamps exist, the Cluster Service ID is nil or empty, and the reported group provisioning state differs from Deleting. This path is independent of the orphan cleaner's mode. The replacement orphan cleaner uses subscription AFEC ownership, cached/live cluster existence checks, and nonblocking 15-minute deletion rechecks, not the removed customer-resource-group guard or polled subscription loop. Neither path is an atomic ownership fence. |
| Azure deny assignments | [ClusterDenyAssignment](#clusterdenyassignment) gets/creates/updates/deletes stale assignments | Tracks pending/confirmed IDs. When enabled, cluster creation requires no pending entries, a nonempty confirmed list and a nonnil `EarliestRecheckTime`, not elapsed recheck time. Cluster deletion skips direct assignment cleanup; this controller does not observe resource-group cascade completion. |
| DEV custom role definitions | The [manual DEV deployment](../../dev-infrastructure/templates/dev-operator-roles.bicep) defines roles across its configured subscriptions. The [mock-identity module](../../dev-infrastructure/templates/e2e-subscription-rbac-assignment-subscription.bicep#L125-L193) defines separate, subscription-local roles. | Each definition sets permissions and assignable scopes. [Role-set discovery](#operator-identity-role-set-discovery) reads the service catalog. [IdentityRoleAssignments](#identityroleassignments) grants configured roles to resolved principals. |
| Azure role assignments | [IdentityRoleAssignments](#identityroleassignments) gets and creates missing assignments | Persists classified intent before PUT; later GET confirms existence. Old confirmed assignments are retained, obsolete pending entries are dropped, and no assignment DELETE is issued. The [ARM create monitor](../../backend/pkg/controllers/cluster/operations/operation_cluster_create_checks.go#L347) requires a nonempty confirmed list and no pending assignments. |
| Azure data-plane federated identity credentials | [Federation executor](#dataplaneworkloadidentityoidcfederationcontroller) directly GETs/CreateOrUpdates/deletes child credentials on operator identities; [intent controller](#dataplaneworkloadidentityoidcfederationintentcontroller) writes only provider state | Pending IDs are durable before Azure writes. Last-ensured identity stamps gate CS/ARM creation, not live health. Operator removal/repointing drains tracked assignments after 24h on a live cluster; identity reincarnation at the same ARM path instead clears tracking. A deleting cluster bypasses the grace for already-stamped assignments immediately; intent's CS-gone conjunction gates new whole-cluster retirement stamps, not that bypass. A missing SMI resource ID blocks deconfiguration. If the assignment’s operator identity ARM ID parses, a matching but incomplete SMI response permits local retirement without deleting its Azure credentials. CS retains external teardown responsibilities; no order is inferred from startup. |
| Subscription encryption-at-host feature and disk encryption set permissions | [Encryption-at-host](#nodepoolvalidationazurenodepoolencryptionathostvalidation) and [disk-encryption-set](#nodepoolvalidationazurenodepooldiskencryptionsetpermissionsvalidation) validators **observe** | FPA reads the SKU/feature; MI-dataplane tokens and CheckAccessV2 check SMI/CAPZ effective disk read permission. Only provider validation conditions and inherited Controller status are written; no feature registration, role assignment or disk mutation. The opt-in permission condition gates create-operation completion, not CS POST. |
| Azure disk encryption set | [Disk encryption set validation](#nodepoolvalidationazurenodepooldiskencryptionsetvalidation) uses the service-managed identity for a read-only Compute GET in the pool subscription. | Region and provisioning state feed the named provider validation and customer RequirementsValid. The distinct permission check supplies the opt-in ARM create gate. |
| Azure identities, VM SKUs, quota, NSGs, container registry pull MI access and access checks | Identity/validation controllers and SKU cache **observe** | The [aggregate identity reader](#fetchmanagedidentitiesinfo) can reuse a successful ARM observation for one minute before writing provider metadata. The [premium OS disk validator](#nodepoolvalidationazurenodepoolpremiumosdiskvalidation) reads the cached VM SKU capability and writes a provider condition. Other observers publish validation conditions or populate the SKU cache. These reads do not mutate the observed Azure resources. [ClusterValidationContainerRegistryPullCredentialsPermissionValidation](#clustervalidationcontainerregistrypullcredentialspermissionvalidation) checks CAPZ assign/action permission on pull MI using CheckAccess V2. |
| Azure VMSS NICs / AKS pool ceilings | [SwiftNICController](#swiftniccontroller) and [ManagementClusterScaleCeilingReportingController](#managementclusterscaleceilingreportingcontroller) **observe** | The former changes Kubernetes Node capacity; the latter writes Cosmos scheduling capacity. Neither changes Azure VM/pool size. |
| Azure Monitor metrics-container ingestion limits | [AMWIngestionScaling](#amwingestionscaling) reads utilization and updates Azure limits | Periodic fleet controller, outside any single cluster's lifecycle. |
| Workload identity credential monitoring | The [service recording rules](../../observability/recording-rules/workload-identity-slo-recordingRule.yaml) aggregate the external MSI credential refresher’s expiry observations by services cluster. The hourly SLI measures the fraction of unexpired observations with more than 30 days left and has no value when there are no live observations. | The [alert rules](../../observability/alerts/workload-identity-slo-prometheusRule.yaml) watch for live observations with at most seven days left (15m) and a cluster reporting the refresher deployment without a healthy scrape target, or zero reconcile-count increase over the trailing hour (1h alert hold). These signals neither renew credentials nor gate the backend’s data-plane federation reconciliation. |
| Azure Monitor low-ingestion metric alerts | [Monitoring deployment](../../dev-infrastructure/templates/monitoring.bicep#L181) supplies workspace thresholds to the [alert module](../../dev-infrastructure/modules/metrics/amw-ingestion-alerts.bicep#L176); Azure Monitor evaluates the rules | Deployment-owned, not fleet-controller writes. Both workspace thresholds are 1% of EventsPerMinute limits; alert state is not a resource-lifecycle gate. |
| AKS management-cluster agent pools / subscription quota | Fleet [NodePoolController](#nodepoolcontroller) **observes** and simulates proposed transitions | No ARM action execution or persisted capacity baseline. Only its inherited Fleet Controller health document is written; simulated success is not live capacity or workload readiness. |
| OpenShift update graph | [Best-version selection](#controlplaneversionbestversionselection) reads a candidate for Fleet `BestExactVersion`. [Release-image management](#hostedclusterreleaseimagesmanagement) reads the payload of an already selected exact version. | Best selection compares the candidate with the configured channel minimum. Image management queries the recognized substitute for an out-of-band target and writes provider image intent independently of best selection. |
| Cluster Service cluster/node pool/external auth | Create, update-dispatch and delete-dispatch controllers call the external API. [TriggerNodePoolUpgrade](#triggernodepoolupgrade) can POST a node-pool upgrade policy. | ID clearers observe 404; operation pollers observe completion. [ClusterServiceMatchingClusters](#clusterservicematchingclusters) also deletes aged, live-rechecked orphan clusters. |
| Cluster Service provision shards | Fleet ClustersServiceRegistrationController creates/adopts shards by AKS resource ID and reconciles scheduling status | Fleet recomputes Ready when ClustersServiceRegistered and SharedIngressAvailable are both present. If either is absent, the existing Ready value persists. Fleet lifecycle removes the legacy `MaestroRegistered` condition from the document. |
| Cluster Service manifests / management-cluster Kubernetes objects | [ClusterResources](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go) writes per-management-cluster ApplyDesires; [ApplyDesireController](../../kube-applier/pkg/controllers/apply_desire/controller.go) performs Kubernetes SSA/deletion | A successful [kube-applier read](../../kube-applier/pkg/controllers/read_desire_kubernetes/controller.go#L295-L346) reports observed content or absence in ReadDesire status. The reader redacts sensitive Secret fields. Backend controllers consume those observations independently. [Manifest delivery](#manifest-delivery-boundaries) |
| ACM ManifestWork and AppliedManifestWork ownership | [acm-ownership-cleanup](#acm-ownership-cleanup) verifies a live candidate scan and individual objects | Force-applies the ManifestWork Orphan policy, clears finalizers only on deleting AppliedManifestWorks, then removes named AppliedManifestWork owners. The independent uninstall controller still checks all OCM ownership gates. |
| Orphaned klusterlet namespace and ConfigurationPolicies | [Klusterlet namespace cleanup](#cleanup-orphaned-klusterlet-namespace) issues namespace DELETE after both live guards pass and clears policy finalizers by Update | Kubernetes completes deletion. A missing policy API or empty policy list ends this pass without proving namespace absence. |
| ACM/MCE management-cluster cleanup | Management-agent [acm-uninstall](#acm-uninstall) directly patches the HyperShift operator Deployment and deletes legacy Kubernetes objects | After ownership checks pass once, delete non-local ManagedClusters and wait for their removal without clearing finalizers; leave `local-cluster` to MCE. Only then delete MCE, its namespace, AppliedManifestWorks (clearing their finalizers), then OCM-suffixed CRDs. Live absence/list checks gate each step. No Cosmos writes or ARM operation gate. |
| Shared Azure infrastructure for Maestro | Seven deployment steps use resource-group deployment stacks for [geographic Kusto](../../dev-infrastructure/geography-pipeline.yaml#L145-L150), [regional infrastructure, audit Event Hub, MQTT data connection and diagnostics](../../dev-infrastructure/region-pipeline.yaml#L171-L274), and the [management](../../dev-infrastructure/mgmt-pipeline.yaml#L505-L510) and [service](../../dev-infrastructure/svc-pipeline.yaml#L589-L594) cluster templates. | Each step sets `actionOnUnmanage: delete` for its whole template. On a stack update, Azure can prune previously managed resources that the template no longer declares, even when they serve workloads other than Maestro. The [pipeline runner](../../tooling/templatize/pkg/pipeline/arm_stack.go#L129-L135) requests this policy and [polls the stack update](../../tooling/templatize/pkg/pipeline/arm_stack.go#L185-L194). Customer-cluster deletion and the certificate cleanup job below have separate owners and completion checks. |
| Retired Maestro Key Vault certificates | [Management](../../dev-infrastructure/mgmt-pipeline.yaml) and [service](../../dev-infrastructure/svc-pipeline.yaml) deployment Shell steps invoke [maestro-cert-cleanup](../../dev-infrastructure/scripts/maestro-cert-cleanup/main.go), not a runtime controller | Both steps set `CLEANUP_MODE=apply` but `CLEANUP_DRY_RUN=true`: list/report matching names without deleting. Non-dry-run apply soft-deletes matched certificates; more than the per-vault limit (default 10) skips the entire vault. All reported failures still exit zero, so pipeline success is not deletion evidence. The [management infrastructure template](../../dev-infrastructure/templates/mgmt-infra.bicep) grants the global pipeline identity Key Vault Certificates Officer alongside a configured nonempty certificate officer through the [role-assignment module](../../dev-infrastructure/modules/keyvault/keyvault-secret-access.bicep); it does not add that identity to Secrets Officer. Empty officer IDs skip the officer-only grants and are filtered from the combined certificate grant; dev configuration leaves those officer IDs empty. Permission to clean up is not evidence of deletion while dry-run remains enabled. No purge, Cosmos write or ARM-operation completion gate. |
| Kubernetes desired manifests | [ApplyDesireController](#applydesirecontroller) applies/deletes objects | Backend `ClusterResources`, backup and credential controllers write intent documents. An ApplyDesire **Delete request** executes a Kubernetes deletion; removal of the Cosmos intent alone does not. |
| Guest ingress certificate Secret and default reference | External HyperShift/HCCO consumes dedicated certificate delivery; no ACM ingress-policy deployment remains in this repository | Backend certificate desires and mirrored observations are not live guest verification. Object retention and native-consumer convergence depend on external ownership and namespace lifecycle; neither is proved by legacy-desire removal or ACM cleanup. |
| Per-HCP kube-state-metrics | [KSMHCP](#ksmhcpcontroller) applies the HCP-owned ConfigMap, Deployment, Service and selected-group ServiceMonitor. It deletes the same-name monitor in the other group. | The Pod template configures KSM to read guest state. The ServiceMonitor configures the scraper to attach available management-side cluster identity labels to the five ingress condition families. Ingestion is observed separately from ARM provisioning. |
| AMA monitor CRs and ingress NetworkPolicy | [monitor-translator](#monitor-translator) translates HCP-owned monitors; [ama-network-policy](#ama-network-policy) applies HCP-owned ingress policy | Enabled only for `azmonitoring.coreos.com`. KSM owns its own monitor directly; Kubernetes owner-reference GC performs cleanup. Apply success does not prove ingestion or connectivity. |
| Velero Backups and DeleteBackupRequests | [BackupCleanup](#backupcleanup) SSA-applies deletion requests and deletes its processed requests for retry; external Velero performs backup/data deletion | A recognized Backup is eligible in `Completed`, `PartiallyFailed`, `Failed`, `FailedValidation` or `Deleting`. The last phase allows retry of a failed deletion. Requests also require an empty live HC list in the derived namespace, no active uploads/restores/downloads and no matching opt-outs. No direct Backup deletion. Backup absence ends this controller's work, not repository GC. |
| BackupRepositories, BackupRepositoryCleanups, maintenance Jobs/Pods and Azure Kopia prefixes | [RepositoryCleanup](#repositorycleanup) handles repository-finalizer handoff, immutable intent/status SSA, terminal maintenance removal and direct scoped Azure deletion | Protection can precede HC deletion. Retirement requires an empty HC list in the derived base namespace, absent consumers and unambiguous storage. Sweeping also requires repository absence and drained maintenance. Completed intents remain monitored tombstones. Normal Azure APIs delete live versions/snapshots but retain soft-deleted history. Neither cleanup controller writes Cosmos or gates ARM success. |
| PVC snapshot source-protection finalizer | [SnapshotPVCFinalizerCleanupController](#snapshotpvcfinalizercleanupcontroller) updates PVC finalizers; Kubernetes/external snapshot controllers handle normal PVC/snapshot lifecycle | Deleting PVCs in any namespace after a 1m grace period and no cached or live referencing VolumeSnapshot. Removes the snapshot finalizer, not the PVC, other finalizers or snapshots; during cluster teardown kube-applier observes namespace deletion for ClusterResources. Independent of ARM completion. |
| Shared-ingress router Service | No Service/load-balancer mutator in these observation controllers; the provisioning owner is outside their source contract | [EnsureSharedIngressReadDesireController](#ensuresharedingressreaddesirecontroller) creates observation intent; [SharedIngressReportingController](#sharedingressreportingcontroller) mirrors IPs and availability into Fleet. Admin management-cluster responses expose those IPs; these controllers do not create ingress resources. |
| SWIFT Pod startup and router connectivity | The [startup recorder](#swift-startup-recorder) and [router checker](#swift-router-check) own the diagnostic records. | The E2E verifier reads the ingested router summaries after provisioning. Neither controller changes the observed Pod, the node pool or the ARM operation. |
| Kubernetes observation | [ReadDesireKubernetesController](#readdesirekubernetescontroller) lists and watches one Kubernetes target and writes its observed state to the ReadDesire in Cosmos. | The [read manager](#readdesireinformermanagingcontroller) starts and stops the per-desire worker. In backend and Fleet, the [union informer controller](#union-kube-applier-informers-controller) manages informers for each management cluster’s Cosmos desires. |
| Kubernetes CapacityReport, Node labels/capacity, monitoring objects | Management-agent controllers | Direct Kubernetes writes; fleet consumes mirrored capacity. [node-health](#node-health) labels/annotates detected SWIFTv2 failures and emits events; mitigation is outside this controller. [capacity-reporting](#capacity-reporting) preserves zero resource quantities and atomically replaces the HCP readiness grouping. |
| Kubernetes Session/CSR/approval/credential secrets | [Admin breakglass creation](../../admin/server/handlers/hcp/breakglass/create.go) creates the Session; [SessionControlPlaneController](#sessioncontrolplanecontroller) reconciles status and credentials | The controller applies credential resources and [deletes invalid CSRs](../../sessiongate/pkg/controller/sessioncontroller.go#L276-L294) for regeneration. The external signer issues certificates. Expiry deletes the Session and owner-reference GC covers its local Secret, not cross-cluster CSRs/approvals. The dataplane removes proxy state on observed Session absence/deletion/NotReady, not an independent TTL timer. |
| Azure alert-processing rules | [Admin PUT/DELETE](../../admin/server/handlers/alertmanagement/alertprocessingrules.go) directly creates/replaces or deletes rules; GET/list only observe | Configured subscription/resource group and at least one configured AMW constrain PUT. No Cosmos intent, local ETag coordination or handler-owned expiry cleanup; Azure owns alert suppression execution. |
| Azure VM boot diagnostics and serial-console blob | [Admin serial-console GET](../../admin/server/handlers/hcp/serialconsole.go) requests a short-lived SAS URI and reads the blob | Resources supplies the cluster, managed resource group and subscription tenant. The action does not mutate VM diagnostics settings or persist logs/URI in Cosmos. |
| Audit forwarding socket / external sink | Frontend and admin middleware call the [configured audit client](#configured-audit-forwarding); the external library owns delivery/recovery | Disabled forwarding only counts attempts. Enabled forwarding delegates through a deferred Unix-socket connection; send errors are logged, not transaction failures. Neither HTTP success nor a nil send error proves sink persistence. |
| ARM asynchronous notification endpoint | [Operation status helpers](../../backend/pkg/utils/operationutils/utils.go) POST the persisted terminal status, including the linked billing cutoff as `endTime` for successful linked cluster DELETE, to its notification URI | Requires an injected callback and nonempty URI. HTTP status below 400 is accepted; only then does a separate live-read/Replace clear the URI. Send/read/clear failures are logged without rolling back status. Delivery and URI clearing are not atomic or exactly once. |
| Session backend HTTP/proxy connections | [DataplaneController](#dataplanecontroller) registers local transports; the [session proxy](../../sessiongate/pkg/server/proxy.go) forwards authorized traffic | No Cosmos or Kubernetes reconciliation mutation. Existing-name registration does not refresh transport credentials; unregister cancels the session context and closes tracked connections. Published Ready status is not proof of per-replica registration or backend reachability. |
| Azure Key Vault serving-certificate metadata / operation status | [KubeAPIServerTLSCertificate and IngressTLSCertificate](#kubeapiservertlscertificate-and-ingresstlscertificate) observe their separate certificates | Persist pending/confirmed references and clear their own pointer on observed deletion; never create/delete certificates or obtain private keys. Kubernetes secret-sync delivery is separate. A confirmed reference stops normal creation observation, not proof of continuing certificate or API-server health. |

### Deployment-stack effects and ownership

| Actor | Intent / observation | External mutation and completion |
|---|---|---|
| [MockFPARoleAssignmentsIntent](#mockfparoleassignmentsintent) | Resources provider map: desired principal/Owner role and retirement stamps | None; waits for current successful stack observations before withdrawing old grants. |
| [MockFPARoleAssignments](#mockfparoleassignments) | Reserves IDs on provider, then publishes Apply spec in AzureResources | None; confirmed MRG ownership gates publication, including during teardown. |
| [AzureDeploymentStackDesires](#azuredeploymentstackdesires) | Writes desire observation with original ETag, recorded hash, Azure stack/error and conditions | Calls Azure stack GET/BeginCreateOrUpdate/BeginDelete using the selected identity. BeginDelete accepts the request. GET 404 confirms deletion. Mock-FPA grant readiness requires a current successful Apply and managed assignments. The cluster health aggregator reads a current True or Unknown Degraded condition. [Grant predicate](../../arohcp-cosmos-client/apihelpers/coreapihelpers/serviceprovider_cluster.go#L120-L165) · [Health observation](../../backend/pkg/controllers/cluster/status/cluster_degraded_aggregator.go#L200-L218) |
| [Cluster child cleanup](#clusterchildresourcescleanupcontroller) / [final deletion](#clusterdeletioncontroller) | Retires AzureResources documents / verifies eligible descendants absent | No Azure stack delete; keeps the mock desire while MRG references remain. Deleting an owned Azure group is expected to remove its grants. The cleanup controller does not verify each grant. |

## 3. Resource Lifecycle Digraphs

These are **causal directed graphs, not execution schedules or DAGs**. Controllers
run independently, and observations/retries form cycles. Blue nodes are in-repo
controllers, purple nodes are API actions, startup context or explanatory notes, orange nodes are external systems or
collapsed external convergence paths, and green nodes are recorded states/results.
A node containing several names is an explicitly collapsed subflow. Solid arrows show writes, effects and enabling observations. Dashed arrows show feedback, retries or optional paths. Failure nodes can be red. A controller can reconcile on any of its subscribed inputs. Labels identify the prerequisites it checks together before acting. Background validators, diagnostics, backups and metrics are cataloged
above rather than repeated in every typical lifecycle.

The operation monitors retry pending work and record Succeeded or Failed from their completion checks.
An accepted DELETE can also supersede an earlier active operation. The frontend records `Canceled` on that operation in the same transaction that creates the new Delete operation. See the cancellation scopes for [clusters](#delete-cluster), [node pools](#delete-nodepool) and [external auth](#delete-externalauth), and the [transaction helper](../../arohcp-cosmos-client/storage/corecosmosstorage/operation_status.go#L34-L51).
The 120-second missing-ID/404 creation-race wait in the
[cluster](#clusterclusterservicedeletedispatch),
[node-pool](#nodepoolclusterservicedeletedispatch) and
[external-auth](#externalauthclusterservicedeletedispatch) delete dispatchers is distinct
from waiting for external teardown; cluster dispatch runs independently of the
ClusterResources removal chain. Graphs show the usual successful path and
important feedback, not every failure branch.

Render all PNGs with Graphviz installed:

```sh
bash docs/generated/diagrams/controller-flows/render.sh
```

### Named operation-status calculators

The [shared evaluator](../../backend/pkg/utils/operationutils/operation_status_calculator.go)
evaluates every registered source in lexical source-name order. These helpers are
not independently scheduled controllers and add no entries to the census. The
constructors reject nil, empty-name or duplicate registrations; production builds
fixed registries at controller construction. Runtime invalid entries contribute an
error. Calculator errors, nil results or empty provisioning states contribute safe
request-specific pending placeholders (Provisioning, Updating or Deleting), while
errors are joined and successful observations retained. Returned states are copied
before source annotation. [State aggregation](../../backend/pkg/utils/operationutils/operation_state.go)
still prioritizes provisioning state, then message; source-name ordering makes exact
ties and combined error-detail ordering deterministic. Safe placeholders expose the
source name, not the raw dependency error.

| Monitor | Named status sources and call boundary |
|---|---|
| [Cluster create](../../backend/pkg/controllers/cluster/operations/operation_cluster_create_checks.go) | Ten: validation, HostedCluster, Cosmos API URL, CS status, placement, serving CA, default-ingress first sync, role assignments, TLS references and dataplane OIDC federation. Each check resolves its own cached resource inputs. |
| [Cluster update](../../backend/pkg/controllers/cluster/operations/operation_cluster_update_checks.go) | Six: validation, desired-version resolution, CS status, CS spec, HostedCluster spec and autoscaler. The CS checks share one lazy `GetCluster` adapter call per reconciliation, including its error. Local checks still run if it fails. |
| [Cluster delete diagnostics](../../backend/pkg/controllers/cluster/operations/operation_cluster_delete_checks.go) | Five: CS deletion dispatch, live CS status, descendants, HostedCluster and teardown groups. The live Cluster document is shared. These populate timeout diagnostics, not normal success gates. |
| [Node-pool create](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_create_checks.go) | Three: CS status, mirrored NodePool spec/status, and `diskEncryptionSetPermissionsValidation`. A missing CS ID leaves the CS status source Provisioning. The other sources still run. The permission source succeeds when inapplicable; when applicable it waits for its named condition and uses a separate 30-minute validation-failure grace. |
| [Node-pool update](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_update_checks.go) | Desired-version resolution, CS status, CS spec and mirrored NodePool. The last three checks require a nonempty CS ID and share one lazy `GetNodePool` adapter call per reconciliation. A missing ID or typed 404 leaves all three Updating. Version resolution runs independently. |
| [External-auth create](../../backend/pkg/controllers/externalauth/operations/operation_external_auth_create_checks.go) / [update](../../backend/pkg/controllers/externalauth/operations/operation_external_auth_update_checks.go) | Create has the CS-existence source; update has CS spec and HostedCluster spec. The CS getter caches its result/error only for this reconciliation; a wrapped CS 404 is a pending state, not success or an unbounded early return. |

The cluster and node-pool update monitors share one resource read per reconciliation
among their CS-dependent checks, with `CSReadTimeout` on the call. The
[cluster getter](../../internal/ocm/client.go#L205-L219) returns the response body.
The [node-pool getter](../../internal/ocm/client.go#L421-L435) makes an additional GET
if the response contains a [linked version](../../internal/ocm/client.go#L183-L202).
A typed 404 from either GET leaves the three CS-dependent node-pool update checks Updating.

For their CS status observation, the create and delete monitors read the
[cluster status endpoint](../../internal/ocm/client.go#L221-L235) or the
[node-pool status endpoint](../../internal/ocm/client.go#L438-L452) directly.
For `OCM4001`, the [cluster status converter](../../backend/pkg/utils/operationutils/utils.go#L462-L463)
separately requests inflight-check details.

Node-pool and external-auth delete monitors retain their own implementations. The shared
129s desired-version-resolution constant does not replace persisted ARM-operation
deadlines. Existing matching-operation, resource/deletion, terminal-result and
notification rules remain with each enclosing monitor.

### Operation deadlines and ownership

Deadlines bound ARM monitoring, not external cleanup or ongoing reconciliation.
The [shared helper](../../backend/pkg/utils/operationutils/operation_state.go)
first accepts a terminal observation only when **no observation error** occurred.
Otherwise a nil deadline or `now <= deadline` preserves the state/error for retry;
strictly `now > deadline` produces Failed. Partial observations retain useful
source-labelled pending reasons. Empty/`InternalServerError` codes become
`DeadlineExceeded`; a more specific observed code is retained. Raw dependency
errors are not exposed: the customer sees “Some operation states could not be
determined” plus safe state diagnostics. See [helper tests](../../backend/pkg/utils/operationutils/operation_deadline_test.go).

| Resource and operation | Persisted writer and default budget | Consumer and important exception |
|---|---|---|
| Cluster/node-pool create | [Cluster admission](../../internal/admission/admit_cluster.go), [node-pool admission](../../internal/admission/admit_nodepool.go): `CreateOperationCompletionDeadline`, now + 60m | Matching active create monitor; nondeleting resource required; nil CS ID remains pending. Cluster placement also has its own at-or-after deadline classification. |
| Cluster/node-pool update | Same admission paths: `UpdateOperationCompletionDeadline`, now + 90m per accepted update | Matching active update monitor; missing CS/provider observations do not bypass expiry. Desired-version assignment and installed rollout are different observations. |
| Cluster/node-pool delete | PUT/PATCH admission projects optional `DeleteOperationCompletionTimeout`; [cluster DELETE](../../frontend/pkg/frontend/cluster.go) / [node-pool DELETE](../../frontend/pkg/frontend/node_pool.go) writes `DeleteOperationCompletionDeadline`, now + 50m or override | Document absence selects completion before expiry. Cluster DELETE resolves any saved billing link first. Node-pool DELETE uses the clock. A remaining resource must match the active operation. Both monitors check expiry before normal CS polling. On timeout the cluster monitor [collects diagnostics](../../backend/pkg/controllers/cluster/operations/operation_cluster_delete.go#L289), including a [CS status GET when the ID is nonnil](../../backend/pkg/controllers/cluster/operations/operation_cluster_delete_checks.go#L92). The node-pool monitor uses fields on the pool. Both report `DeadlineExceeded`. |
| External-auth create/update | [External-auth admission](../../internal/admission/admit_external_auth.go), invoked by [frontend](../../frontend/pkg/frontend/external_auth.go): respective deadline, now + 30m | Matching active, nondeleting resource; missing CS ID and observation errors flow through the shared helper. Success still means the existing operation-specific checks, not authentication readiness. |
| External-auth delete | [Frontend DELETE helper](../../frontend/pkg/frontend/external_auth.go): `DeleteOperationCompletionDeadline`, now + 30m | Document absence completes first; otherwise matching owner, partial CS observation and shared deadline helper. Both deletion timestamps plus nonnil ID gate CS reads, not expiry. |

Cluster/node-pool duration tags require the experimental-release AFEC and valid
Go durations of at least one minute. No external-auth tag override is implemented.
Removing a deletion tag or its AFEC clears the persisted duration override.
An accepted explicit child-delete attempt resets its deadline from that attempt's
clock while retaining existing deletion timestamps. Cluster/subscription cascades
use the same transaction helpers only for children without a deletion timestamp;
already-initialized child deletions retain their operations and deadlines, even
when parent monitoring is retried. See the [cascade guards](../../frontend/pkg/frontend/cluster.go#L839)
and [subscription dispatcher](../../frontend/pkg/frontend/helpers.go#L136).
An in-progress rejected duplicate does not renew its deadline either.
Cluster, node-pool and external-auth admission reject updates with a deletion
timestamp even after a failed delete leaves terminal provisioning state.

Create/update monitors return early for missing target resources, terminal
operations, deletion intent or ownership mismatch before applying deadlines.
A target 404 selects delete completion before ownership and expiry checks. For cluster DELETE, [explicit billing-link resolution](#operationclusterdelete) determines whether the operation can complete and which time to publish. Node-pool and external-auth DELETE can enter cleanup directly. Shared cleanup repeats the idempotent target delete, lists and deletes eligible children and checks the iterator before recording Succeeded and attempting notification. Cleanup errors retry. Target or operation read errors return before deadline evaluation.
Shared [status persistence](../../backend/pkg/utils/operationutils) rechecks live
ownership before changing resource state; timeout is not permission to overwrite
a newer operation. It clears the active reference on terminal state. After persistence, the
[notification helper](../../backend/pkg/utils/operationutils/utils.go#L379-L404)
attempts delivery only for a terminal operation with a callback and URI. ETag races defer and
other storage errors from the status write retry. A failed ARM
delete does not clear deletion intent or stop external teardown.

Source regression evidence: [cluster deadlines](../../backend/pkg/controllers/cluster/operations/operation_deadline_test.go),
[node-pool deadlines](../../backend/pkg/controllers/nodepool/operations/operation_deadline_test.go),
[external-auth deadlines](../../backend/pkg/controllers/externalauth/operations/operation_external_auth_timeout_test.go),
[child DELETE/cascade attempts](../../frontend/pkg/frontend/child_delete_deadline_test.go),
[updates after delete intent](../../frontend/pkg/frontend/child_update_deleting_test.go),
[update admission budgets](../../internal/admission/update_deadline_test.go), and
[node-pool delete overrides](../../internal/admission/nodepool_delete_timeout_test.go).

### Cluster create

[Full PNG](diagrams/controller-flows/cluster-create.png) · [Graphviz source](diagrams/controller-flows/cluster-create.dot)

![Cluster create controller digraph](diagrams/controller-flows/cluster-create.png)

The frontend validates the requested API allow-list before the create transaction. An invalid list returns HTTP 400 before either the cluster or its Create operation is written. [Accepted prefixes](#cluster-api-authorized-cidrs) · [Create transaction](../../frontend/pkg/frontend/cluster.go#L382-L414)

[Frontend create admission](../../frontend/pkg/frontend/cluster.go) uses cached subscription clusters and their node pools for best-effort collision checks; [deployment preflight](../../frontend/pkg/frontend/frontend.go) uses the same context without the create write. All four frontend caches must initially sync before API serving, even though cluster create uses only the two inventories; [ongoing freshness is not bounded](#admission-caches-and-startup).

Initial desired-version assignment uses the requested channel's effective target (active channel pin or stored Fleet best); per-cluster SRE pins and experimental exact versions use forced assignment. Cluster Service adoption and creation can proceed as soon as exact-version assignment and the other provisioning prerequisites pass. Minor acceptance runs independently and gates selection of a new HostedCluster payload. A new CS POST resolves a recognized substitute for an out-of-band target. Adoption uses the matched external HREF. [Provisioning gate](../../backend/pkg/controllers/cluster/creation/cluster_cluster_service_create_controller.go#L286-L299) · [Payload gate](../../backend/pkg/controllers/cluster/hostedcluster/hosted_cluster_release_images_management_controller.go#L142-L150)

The graph's alternative assignment paths do not share a nil-desired gate: [initial assignment](../../backend/pkg/controllers/cluster/version/rollout/initial_normal_desired_version_controller.go) resolves an unset desired version (or repairs its missing transition time), whereas [forced assignment](../../backend/pkg/controllers/cluster/version/rollout/forced_desired_version_controller.go) can replace an existing desired version under its pin/override policy. The prerequisites panel separates selected `Spec.ManagementClusterResourceID` from observed placement. The [create controller](../../backend/pkg/controllers/cluster/creation/cluster_cluster_service_create_controller.go) checks cached and live nondeleting cluster state for a non-nil pending ID and a nil or empty confirmed ID. It requires the desired version, selected management cluster and, with real FPA, the deny-assignment state (no pending entries, a nonempty confirmed list and `EarliestRecheckTime` set). Mock mode requires the current successful stack grant instead. Both modes require a current ensured federation assignment for every entry in the cluster’s `UserAssignedIdentities.DataPlaneOperators` map before adoption or POST. Confirmed MRG ownership gates the grant producers; the create consumer has no independent confirmed-MRG check. The [DNS allocation gate](../../backend/pkg/controllers/cluster/dns/allocation_controller.go#L140) requires a nondeleting cluster, a pending ID, a nil confirmed ID and an empty stored base domain. The [shared adoption lookup](../../internal/ocm/cluster_lookup.go#L25) matches the Azure subscription, resource group, cluster name, tenant and managed resource group. Adoption does not require the selected management cluster’s public DNS zone. A subscription lookup failure or nil tenant ID returns an error before the adoption lookup. On a lookup miss, missing DNS fields defer the POST. Failure to resolve the selected management cluster or its recorded provision-shard ID returns an error for rate-limited retry. [Subscription and DNS gates](../../backend/pkg/controllers/cluster/creation/cluster_cluster_service_create_controller.go#L228-L255) · [Shard lookup](../../backend/pkg/controllers/cluster/creation/cluster_cluster_service_create_controller.go#L432-L457) Before confirming a new cluster in Cosmos, the controller checks that Cluster Service returned the pending cluster ID. After adoption or POST, a separate [Cluster Replace](../../backend/pkg/controllers/cluster/creation/cluster_cluster_service_create_controller.go#L267) records the returned ID and clears the pending ID. An ETag conflict leaves the external cluster available for adoption on a later pass. [Placement](../../backend/pkg/controllers/cluster/placement/placement_controller.go) supplies the pre-create target; actual placement is learned after Cluster Service creation. The [operation monitor](../../backend/pkg/controllers/cluster/operations/operation_cluster_create.go) starts from the accepted operation and can fail while an external prerequisite is pending. The [convergence panel](#cluster-create-convergence-and-completion) details its ten checks.

### Cluster create: fleet readiness and placement

[Full PNG](diagrams/controller-flows/fleet-placement.png) · [Graphviz source](diagrams/controller-flows/fleet-placement.dot)

![Cluster create: fleet readiness and placement](diagrams/controller-flows/fleet-placement.png)

[Shared-ingress observation](../../fleet/pkg/controllers/sharedingress/shared_ingress_reporting_controller.go) supplies one of the two active conditions required by [lifecycle readiness](../../fleet/pkg/controllers/lifecycle/controller.go), alongside ClustersServiceRegistered. Missing registration/ingress conditions preserve the previous Ready value until both exist. A missing ReadDesire also leaves ingress status unchanged; populated content, not its Successful condition, supplies IP evidence.

[Placement](../../backend/pkg/controllers/cluster/placement/placement_controller.go) considers a candidate eligible only when its policy is schedulable, it has `Ready=True` and its stored capacity and scaling conditions are both True. A denied ARM pool or SKU read preserves the last scaling condition and ceiling. Placement can still use an earlier published ceiling until Fleet successfully observes another. With no scheduling document or no True scaling condition, the scaling prerequisite remains unsatisfied. It reserves capacity before writing Spec placement and CapacityAvailable together. Placement samples Fleet data when a Cluster or provider event arrives, on the five-minute Cluster resync, or on a 29-second no-fit retry. With no fit, any unknown candidate eligibility yields Unknown. Otherwise it records False, including for an empty candidate list. [Informer wiring](../../backend/pkg/utils/controllerutils/cluster_watching_controller.go#L80-L118) · [Placement trigger](../../backend/pkg/controllers/cluster/placement/placement_controller.go#L165-L177) · [No-fit classification](../../backend/pkg/controllers/cluster/placement/placement_controller.go#L442-L478) [OperationClusterCreate](../../backend/pkg/controllers/cluster/operations/operation_cluster_create.go) uses the overall create deadline to classify unresolved placement; this is not a separate placement timeout. The failure codes shown are the [placement calculator’s contribution](../../backend/pkg/controllers/cluster/operations/operation_cluster_create_checks.go#L261) when Spec placement is absent and the cached Cluster supplies the expired deadline. The monitor waits for a missing Cluster. With a cached owner, it checks placement even if the provider has never appeared or recorded a capacity condition. A fully observed terminal aggregate keeps its outcome even after expiry. If an observation errors, the monitor retries at equality. Strictly after expiry, the [deadline helper](../../backend/pkg/utils/operationutils/operation_state.go#L176-L195) preserves a specific aggregate code or uses DeadlineExceeded for an empty or internal code when monitoring times out.

The one-NIC SWIFT `SingleReplica` branch remains valid for persisted legacy
clusters and their reservations; it is not permission for a new opt-in. Current
[frontend admission](../../internal/admission/admit_cluster.go) rejects new
single-replica creates and UPDATE opt-ins, while the unchanged placement helper
still accounts for existing stored availability.

### Capacity reporting: observed populations

[Full PNG](diagrams/controller-flows/capacity-reporting.png) · [Graphviz source](diagrams/controller-flows/capacity-reporting.dot)

![Capacity reporting and observed-size accounting](diagrams/controller-flows/capacity-reporting.png)

| Edge evidence | Meaning |
|---|---|
| [Startup](../../mgmt-agent/cmd/options.go) and [collector](../../mgmt-agent/pkg/controller/capacityreporting/controller.go) | All five informer caches sync before collection; a 30s loop combines cached objects with live PodMetrics. This is periodic observation, not an HCP create/update completion gate. |
| [Resource collection and population totals](../../mgmt-agent/pkg/controller/capacityreporting/controller.go#L397-L469) | Overall and ready populations each count a namespace once. SWIFT NIC usage equals requested allocation. An empty population still has CPU, memory and SWIFT NIC entries in both usage and requests, each with quantity zero. |
| `observedSize`, `collectHostedControlPlanes`, `countReadyResourceIDs` | Observed HostedCluster labels select optional buckets. ReadyCount uses distinct case-sensitive ARM IDs; resources do not require those IDs. No desired-size transition is inferred. |
| [Schema](../../mgmt-agent/pkg/apis/capacityreport/v1alpha1/types.go) and `retainStatusWithCondition` | Success dual-writes overall legacy totals and new atomic HCP accounting; on a collection error, a successful failure-status write preserves old data and marks it non-current. A report GET error prevents that write, and a failed status apply leaves the new condition unconfirmed. Nil totals remain distinct from observed zero. |
| [Observation intent](../../fleet/pkg/controllers/capacityreporting/create_capacity_report_read_desire_controller.go#L87-L115) | Fleet creates or repairs the `capacity` ReadDesire for CapacityReport `cluster`. Kube-applier mirrors that target into the management cluster’s Cosmos container. |
| [Fleet capacity mirror](../../fleet/pkg/controllers/capacityreporting/capacity_reporting_controller.go#L105-L124) | An absent desire or empty observation leaves scheduling untouched. With a decoded report, live ManagementCluster existence plus ReportCurrent=True and non-nil overall totals permit replacing observations and dropping observed reservations. Non-current/missing-total reports update only CapacityDataCurrent and preserve previous payload/reservations; there is no age check. |
| [Scale ceiling](../../fleet/pkg/controllers/capacityreporting/scale_ceiling_controller.go#L124-L168) and [per-node calculation](../../fleet/pkg/controllers/capacityreporting/scale_ceiling_capacity.go#L35-L65) | On its own Stamp or management-cluster reconcile, this controller reads the same desire. A missing desire defers work. With an existing desire it can compute from AKS worker pools, SKU data and pool tags even when mirrored content is absent. Ready-node allocatable samples take precedence when usable. This path can publish `ScalingDataCurrent=True` independently of `CapacityDataCurrent`. An ARM agent-pool or SKU denial with code `AuthorizationFailed` skips publication and leaves the previous ceiling and condition visible to placement. A later eligible read can publish again. |
| [Averages](../../fleet/pkg/controllers/hcpresourcerequirements/compute.go) and [persistence](../../fleet/pkg/controllers/hcpresourcerequirements/controller.go) | Current reports with ready IDs feed default ready-only averages and per-size buckets. Default uses ready-ID length; named configurations use readyCount. Existing configuration documents with no samples are cleared, not deleted. SamplesAvailable and change-only LastUpdatedAt do not establish freshness. |
| [Admin status reads](#other-admin-writes-and-external-actions) | The scheduling GET returns stored management-cluster observations and the requirements GET returns stored averages for the named configuration. Neither request starts a collection pass. |

### Cluster create: Azure prerequisites

[Full PNG](diagrams/controller-flows/cluster-azure-prerequisites.png) · [Graphviz source](diagrams/controller-flows/cluster-azure-prerequisites.dot)

![Azure prerequisite controller digraph](diagrams/controller-flows/cluster-azure-prerequisites.png)

[EnsureManagedResourceGroup](../../backend/pkg/controllers/cluster/azureresources/managed_resource_group_controller.go)
attempts to persist pending intent before Azure creation; a pending-write ETag conflict can still allow Azure GET/create. On create and delete, its [resource-group client factory](../../backend/pkg/controllers/cluster/azureresources/managed_resource_group_controller.go#L589-L603) requires a cached subscription with a nonnil `Properties.TenantId` before the first Azure call. It confirms only `Succeeded` provisioning with a nonempty, parseable `ManagedBy` equal to this cluster ID (case-insensitive). For an owned group still provisioning, the controller persists its jittered recheck deadline before scheduling another GET. Non-owned groups are not adopted. Identity
readers use separate APIs. [FetchMSIIdentitiesInfo](../../backend/pkg/controllers/cluster/identity/fetch_msi_identities_info.go#L292) requests SMI and control-plane credentials from the Managed Identities data plane. The [data-plane operator reader](../../backend/pkg/controllers/cluster/identity/fetch_data_plane_operators_managed_identities_info.go#L256) GETs user-assigned identities through ARM. Both supply principals to [ClusterDenyAssignment](../../backend/pkg/controllers/cluster/denyassignments/deny_assignment_controller.go).
The [deny-assignment reconciler](../../backend/pkg/controllers/cluster/denyassignments/deny_assignment_controller.go#L208-L216) reads the cached subscription after its identity and resource-group gates pass. A missing subscription or nil `Properties.TenantId` returns an error before it constructs the tenant-scoped Azure clients.
When deny assignments are enabled, cluster creation waits for no pending entries,
a nonempty confirmed list and `EarliestRecheckTime` set. Azure observation and
periodic verification form feedback loops; a successful request is not always a
confirmed resource.

The incoming deny-assignment prerequisites are conjunctive, not alternative paths.
Its [upsert gate](../../backend/pkg/controllers/cluster/denyassignments/deny_assignment_controller.go#L111)
requires a nonempty Cluster Service ID derived from the pending ID when present or the confirmed ID otherwise, a confirmed managed-resource-group
reference and configured group name, nonempty configured control-plane/data-plane
identity maps with nonnil entries, a configured service-managed identity, and
nonempty legacy principal maps from both identity readers. Every observed CP/DP
entry and the separate SMI metadata must have a nonempty principal; DP entries
must have no retrieval error. Every configured identity must also resolve through
the legacy CP → SMI → DP lookup. A populated but incomplete map does not satisfy
this gate, and the aggregate `ManagedIdentityDetails` map is not a substitute.
Pending deny entries or an empty confirmed list bypass the recheck deadline. Once the lists settle, a future deadline defers verification. Deleting clusters are skipped. The [registration gate](../../backend/pkg/controllers/cluster/registration.go#L297)
requires a real FPA; when disabled, the separate
[CS-create precondition](../../backend/pkg/controllers/cluster/creation/cluster_cluster_service_create_controller.go#L303)
does not wait for deny-assignment observations. These are not OIDC federation gates.

### Data-plane OIDC federation

[Full PNG](diagrams/controller-flows/dataplane-oidc-federation.png) · [Graphviz source](diagrams/controller-flows/dataplane-oidc-federation.dot)

![Data-plane OIDC federation intent, ensure and retirement](diagrams/controller-flows/dataplane-oidc-federation.png)

The [intent reconciler](../../backend/pkg/controllers/cluster/dataplaneworkloads/identity_oidc_federation_intent_controller.go#L116) joins customer operator mappings with ARM-resolved identity metadata. [Execution](../../backend/pkg/controllers/cluster/dataplaneworkloads/identity_oidc_federation_controller.go#L260) persists pending references before direct Azure effects. Solid edges show verified state/effects; dashed edges show rechecks or observation. The main create and delete diagrams retain separate prerequisites rather than implying this panel alone completes an operation.

| Boundary / edge | Source-verified condition |
|---|---|
| Frontend desired operators → intent | Cluster API desired state is input, not a frontend Azure credential mutation. Intent reads the persisted ARM observation from [FetchManagedIdentitiesInfo](#fetchmanagedidentitiesinfo), which can reuse a successful GET for one minute. The [resolution predicate](../../arohcp-cosmos-client/apihelpers/coreapihelpers/identity_metadata_value.go#L28) requires nonempty client, principal and tenant IDs and a nil retrieval error. Intent has no CS ID prerequisite. The separate pending-or-confirmed CS ID enables the executor's credential naming without requiring CS cluster creation first. |
| Ensure → CS creation | [CS precondition](../../backend/pkg/controllers/cluster/creation/cluster_cluster_service_create_controller.go#L475-L486) checks each entry in the customer’s `DataPlaneOperators` map by operator name and lowercased identity ID. A missing or draining assignment keeps this check pending. An empty map passes it. A matching stamp can pass while cleanup of obsolete credentials retries. |
| Ensure → ARM create | [OperationClusterCreate](../../backend/pkg/controllers/cluster/operations/operation_cluster_create_checks.go#L509-L519) checks the same customer map alongside its existing placement, CS, certificate, ingress, role and validation observations; all required checks must pass. A federation stamp is not live health. |
| Delete → intent retirement | `DeletionTimestamp != nil && ClusterServiceDeletionTimestamp != nil && ClusterServiceID == nil` is required before intent treats all desired operators as removed. An already-stamped removed operator can deconfigure earlier when cluster deletion bypasses its 24h grace. |
| Retirement → provider cleanup | [Child cleanup](../../backend/pkg/controllers/cluster/deletion/cluster_child_resources_cleanup_controller.go#L317) waits for zero confirmed **and** pending credential IDs across assignments, not necessarily an empty map. On a [deconfigure DELETE](../../backend/pkg/controllers/cluster/dataplaneworkloads/identity_oidc_federation_controller.go#L717-L745), `AuthorizationFailed` can retire tracking without confirming Azure absence. Existing MRG, TLS, child and desire gates remain independent prerequisites; each has its own completion observation. |
| Issuer configuration → Azure payload | [Backend lookup](../../dev-infrastructure/templates/backend-lookup.bicep#L75) selects the storage web endpoint when `allowBlobPublicAccess` is true, otherwise `afdOidcBaseEndpoint`. [Pipeline wiring](../../backend/pipeline.yaml) passes `oidcIssuerBaseUrl` to backend configuration. [Issuer construction](../../backend/pkg/controllers/cluster/dataplaneworkloads/identity_oidc_federation_controller.go#L996) appends cluster subscription tenant and CS ID, not the target identity's tenant. Audience is `openshift`; subject comes from each configured Kubernetes service account. |

When ARM reports a new identity tuple at the same resource ID and the reader persists it, federation intent clears the old tracking and ensure stamp. Until then, intent sees the last published tuple. Expiry of the reader’s one-minute cache does not itself schedule a fetch. When an operator leaves, intent also [compares the old assignment with any resolved tuple](../../backend/pkg/controllers/cluster/dataplaneworkloads/identity_oidc_federation_intent_controller.go#L361-L376). A changed tuple drops the old tracking. An unchanged or unresolved tuple leaves tracked IDs available for delayed deletion. [Identity replacement test](../../backend/pkg/controllers/cluster/dataplaneworkloads/identity_oidc_federation_intent_controller_test.go#L418) Both ensure and deconfigure require a configured SMI resource ID and a [cached subscription with a nonempty tenant ID](../../backend/pkg/controllers/cluster/dataplaneworkloads/identity_oidc_federation_controller.go#L801-L819). Missing either makes [execution return an error](../../backend/pkg/controllers/cluster/dataplaneworkloads/identity_oidc_federation_controller.go#L282). Provider cleanup reads the remaining tracked IDs. After the operator identity ARM ID parses, a matching SMI response with missing credential fields permits local retirement. A client-construction failure preserves both lists. Once DELETEs start, the executor retains only IDs with untolerated errors. [Deconfiguration cases](../../backend/pkg/controllers/cluster/dataplaneworkloads/identity_oidc_federation_controller_test.go#L797-L899)

The [cluster deletion test](../../test/e2e/cluster_delete_data_plane_fics.go#L140-L227)
checks Azure state separately from ARM completion. Before deletion it waits for at
least one credential whose issuer matches the cluster on any of its dedicated
data-plane identities. After the cluster GET returns 404, it polls for up to
30 minutes for **every** dedicated identity’s credential list to become empty,
then reads each identity and the customer resource group to confirm they still
exist. That polling window belongs to the test. The provider cleanup gate counts
tracked credential IDs.

### Cluster create: convergence and completion

[Full PNG](diagrams/controller-flows/cluster-convergence.png) · [Graphviz source](diagrams/controller-flows/cluster-convergence.dot)

![Cluster create: convergence and completion controller digraph](diagrams/controller-flows/cluster-convergence.png)

The create monitor checks that the cached nondeleting cluster owns the active Create operation. A missing cluster, a different active operation ID or a deletion timestamp ends the pass before either status calculation or deadline handling. [Operation and owner checks](../../backend/pkg/controllers/cluster/operations/operation_cluster_create.go#L134-L181) · [Deletion check](../../backend/pkg/controllers/cluster/operations/operation_cluster_create.go#L214-L216)

The [manifest fetch and normalization path](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go)
reuses successful CS responses for less than 10s. On a cache hit or miss,
a nonnil response object and a usable kube-applier storage client allow manifest processing and stale cleanup. The 30s resync and subscribed
cluster/provider/node-pool events remain scheduling inputs; the cache does not
subscribe to desire completion. HostedCluster ApplyDesires explicitly carry
autoscaler client QPS 200 and burst 300. The image writer waits for the accepted minor to match the desired line. Publication by ClusterResources requires a nonnil desired version and a populated base release image, so the previous release and its channel can still be projected while the next line awaits acceptance. A pending overlay preserves the existing desire. Kube-applier applies the published intent;
HyperShift's subsequent autoscaler configuration is an external effect, not a new
ARM operation-completion prerequisite.

The [operation poller](../../backend/pkg/controllers/cluster/operations/operation_cluster_create.go) combines cluster validations, Cluster Service state, HostedCluster observations, the [cached cluster’s nonempty API URL](../../backend/pkg/controllers/cluster/operations/operation_cluster_create_checks.go#L180-L195), serving CA and confirmed role assignments. [ClusterPropertiesSync](../../backend/pkg/controllers/cluster/properties/cluster_properties_sync.go#L94-L120) derives that URL from the spec DNS name and a nonzero status port. A zero port preserves the stored URL. A recorded validation remaining non-True (False or Unknown) for at least ten minutes contributes a failed state with `InvalidResource` once the operation is also at least ten minutes old. Both timestamps must be nonzero. A Cluster Service error state can contribute failure immediately. Unresolved placement can contribute failure as soon as the placement deadline is reached. The [deadline helper](../../backend/pkg/utils/operationutils/operation_state.go#L176-L196) accepts a terminal aggregate when all observations return without error. An observation error retries through deadline equality and becomes a failure after expiry. No separate probe-freshness or expected-validator-count check is applied. Frontend admission generates the immutable cluster UID on CREATE. [Status persistence](../../backend/pkg/utils/operationutils/utils.go#L184-L213) updates cluster provisioning state only while the live active operation matches. A terminal result also clears that operation ID. [Billing](../../backend/pkg/controllers/billing/create_billing_doc.go#L65-L110) checks the cluster in cache and live for Succeeded provisioning, a UID and an empty billing link. Old clusters without a UID are skipped by billing; there is no remaining backfill controller. The manifest path is expanded in the [delivery-boundary panel](#manifest-delivery-boundaries): ClusterResources consumes the Cluster Service resource endpoint and kube-applier delivers its selected manifests to the management cluster.

The [read-desire controller](../../backend/pkg/controllers/cluster/readdesires/create_cluster_scoped_read_desires_controller.go#L128-L194) requires a cached nondeleting cluster with a nonnil CS ID and nonempty DNS prefix, observed placement and an available per-management-cluster client. The mirrored HostedCluster identity lets properties sync derive the control-plane namespace. Once it is nonempty, the controller adds the `systemadmincredential-serving-ca` ReadDesire for the `kube-apiserver-tls-cert` Secret there. The kube-applier reader sanitizes a copy before writing observed content. Properties sync consumes the cached `tls.crt` without requiring a fresh Successful condition and retains the stored bundle if that field is absent or empty. [Named read](../../arohcp-cosmos-client/api/kubeapplierapi/resource_names.go#L24) · [Read gate](../../backend/pkg/controllers/cluster/readdesires/create_cluster_scoped_read_desires_controller.go#L186-L205) · [Secret target](../../backend/pkg/controllers/cluster/readdesires/create_cluster_scoped_read_desires_controller.go#L279-L289) · [Kube-applier status write](../../kube-applier/pkg/controllers/read_desire_kubernetes/controller.go#L304-L346) · [Cached read](../../backend/pkg/kubeapplierhelpers/serving_ca.go#L39-L58) · [Provider write](../../backend/pkg/controllers/cluster/properties/serviceprovidercluster_properties_sync.go#L102-L132) · [Certificate field](../../backend/pkg/controllers/cluster/properties/serviceprovidercluster_properties_sync.go#L141-L155)

Cluster create requires a nonempty cached provider bundle on every OpenShift version. A later credential result request reads that same field when assembling the caller’s kubeconfig. [Create predicate](../../backend/pkg/controllers/cluster/operations/operation_cluster_create_checks.go#L311-L328) · [Create status tests](../../backend/pkg/controllers/cluster/operations/operation_cluster_create_test.go#L1371-L1405) · [Credential result and lifecycle test](#post-requestadmincredential)

The [HostedCluster check](../../backend/pkg/controllers/cluster/operations/operation_cluster_create_checks.go#L83-L167) requires a ReadDesire with `Successful=True` and nonempty, decodable content before evaluating the endpoint, `IngressDefaultCertificateSynced=True`, and version-dependent availability/history checks; see the [create catalog entry](#operationclustercreate) for the compatibility thresholds. Ingress SecretSync observation and both confirmed TLS-certificate references are separate completion inputs: a delivered HostedCluster-namespace secret does not itself prove HyperShift synchronized the default certificate into the control-plane namespace. The dedicated controller's `Spec.DesiredHostedCluster` write ends at stored intent, not at ServiceProviderClusterPropertiesSync or a whole-object apply consumer; ClusterResources separately stamps the live-manifest ingress name. The [focused certificate panel](#serving-certificate-delivery) also covers KAS delivery and its DNS-gated intent.

The Cluster Service-to-certificate edge is a discovery prerequisite, not a
certificate-creation call by the backend. Both concrete
[TLS observers](../../backend/pkg/controllers/cluster/azureresources/tls_certificate_sync.go)
require a non-nil cluster ID for creation observation and derive the certificate
name from that ID (`kube-apiserver-tls-cert-` or `ingress-tls-cert-` prefix).
They persist pending references and perform read-only Key Vault observations;
the local contract identifies Cluster Service as the external certificate creator,
but these observers do not implement or prove successful external creation.

After ARM provisioning, a public guest `LoadBalancer` Service has its own lifecycle. The external Cloud Controller Manager reconciles the Azure load balancer and public IP and publishes the assigned address in Service status. The cluster-create monitor does not use these guest observations. [Operator identity and scope](../../internal/azure/cluster_scoped_identities_config.go#L568-L587) · [Service controller responsibilities](../operator-identities/cloud-controller-manager.md#L20-L30)

### Manifest delivery boundaries

[Full PNG](diagrams/controller-flows/manifest-delivery.png) · [Graphviz source](diagrams/controller-flows/manifest-delivery.dot)

![Manifest delivery and observation boundaries](diagrams/controller-flows/manifest-delivery.png)

| Edge or boundary | Source-backed condition and effect |
|---|---|
| Cluster Service resource set → ClusterResources | [ClusterResources](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L167-L218) reads the cached Cluster and ServiceProviderCluster. Observed placement is required for both paths. Deletion selects cleanup. Otherwise, a non-nil Cluster Service ID enables retrieval. On a cache miss or expired entry, the [adapter](../../internal/ocm/client.go#L354-L366) validates the cluster path before sending the resources GET. A successful response is [reused while younger than 10 seconds](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L222-L261). A decoded body and [available desire storage](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L265-L279) allow reconciliation. A decoded object with zero manifests still reaches stale cleanup, including for the JSON literal `null`. A zero-byte HTTP body skips processing. Its primary cluster informer has a 30-second resync. [Response handling](#clusterresources) |
| ClusterResources → ApplyDesire → Kubernetes | ClusterResources [filters classified desire names](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L295-L319), skipping the dedicated KAS certificate and legacy ingress names. The controller tag selects existing ApplyDesires for the [stale sweep](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L942-L952). For the HostedCluster, the [overlay](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L500-L541) requires a base release image and a resolved desired version. While either is missing, the [manifest loop](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L399-L423) preserves any existing HostedCluster desire and continues processing the other manifests. For a ready HostedCluster it overlays the stored channel only when nonempty, preserving the manifest channel on older or nightly records. It publishes eligible objects as cluster- or node-pool-scoped ApplyDesires. [ApplyDesireController](../../kube-applier/pkg/controllers/apply_desire/controller.go) performs server-side apply with the configured field manager; neither the manifest response nor persisted intent proves external convergence. Explicit Delete intent and observed deletion are distinct from dropping a desire document. |
| Signing-key SecretSync → expected Secret | Kube-applier applies the SecretSync and records `SuccessfullyApplied` and `Degraded`. A successful apply with a returned object also supplies `Status.AppliedKubeGeneration`. The external sync controller is expected to populate the Secret from the requested source paths and target keys. ClusterResources creates no signing-key ReadDesire. Apply status therefore supplies no observation of Secret contents, key rotation or token acceptance. [Apply and status](../../kube-applier/pkg/controllers/apply_desire/controller.go#L300-L322) · [Read filter](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L906-L918) · [Field contract](../../secret-sync-controller/deploy/crds/secret-sync.x-k8s.io_secretsyncs.yaml#L51-L69) |
| ReadDesire and Kubernetes target → backend observations | For selected network and namespace objects, ClusterResources [ensures a ReadDesire after the ApplyDesire ensure returns without error](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L434-L489). It does not wait for Kubernetes apply status. The [cluster](../../backend/pkg/controllers/cluster/readdesires/create_cluster_scoped_read_desires_controller.go) and [node-pool](../../backend/pkg/controllers/nodepool/readdesires/create_nodepool_scoped_read_desires_controller.go) readers publish observation intent for HostedCluster and NodePool. The [informer manager](../../kube-applier/pkg/controllers/read_desire_manager/controller.go#L288-L329) starts a target-specific reader for each desire, replaces it when the target changes and stops it when the desire disappears. [ReadDesireKubernetesController](../../kube-applier/pkg/controllers/read_desire_kubernetes/controller.go) mirrors content or observed absence. [ActualHostedCluster](../../backend/pkg/controllers/cluster/hostedcluster/actual_hosted_cluster_controller.go), version and operation controllers consume observations; their individual completion gates remain in the catalog and convergence panel. |
| Maestro workload deployment | The service-cluster deployment list includes backend, frontend and Cluster Service. The topology includes kube-applier on management clusters and has no deployment for either the Maestro server or agent. Cluster Service runs the external image selected by its chart values. [Cluster Service image](../../cluster-service/values.yaml#L20-L24) · [Deployment](../../cluster-service/deploy/templates/deployment.yaml#L135-L138) · [Service deployment targets](../../Makefile#L412-L413) · [Deployment topology](../../topology.yaml#L21-L70) |
| Fleet readiness and resource cleanup | The [Fleet registry](../../fleet/pkg/manager/controller_registry.go) launches [management-cluster lifecycle](../../fleet/pkg/controllers/lifecycle/controller.go), which removes the legacy `MaestroRegistered` condition. It preserves Ready until both `ClustersServiceRegistered` and `SharedIngressAvailable` exist, then requires both True. [Cluster](../../backend/pkg/controllers/cluster/deletion/cluster_child_resources_cleanup_controller.go) and [node-pool](../../backend/pkg/controllers/nodepool/deletion/node_pool_child_resources_cleanup_controller.go) child cleanup use resource and desire observations independently of Fleet readiness. |
| SSA compatibility is not process liveness | [ClusterResources](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go) and [KAS delivery](../../backend/pkg/controllers/cluster/k8sresources/kube_apiserver_serving_certificate_controller.go) retain field-manager compatibility. A `work-agent` field-manager string does not identify the process making the current Kubernetes request. |

### Serving-certificate delivery

[Full PNG](diagrams/controller-flows/serving-certificate-delivery.png) · [Graphviz source](diagrams/controller-flows/serving-certificate-delivery.dot)

![Serving-certificate observation, delivery and desired configuration](diagrams/controller-flows/serving-certificate-delivery.png)

| Edge evidence | Meaning |
|---|---|
| [Azure observers](../../backend/pkg/controllers/cluster/azureresources/tls_certificate_sync.go) | Independently confirm certificate references with read-only Key Vault calls; confirmation is not SecretSync delivery. |
| [Ingress](../../backend/pkg/controllers/cluster/k8sresources/ingress_certificate_controller.go) and [KAS delivery](../../backend/pkg/controllers/cluster/k8sresources/kube_apiserver_serving_certificate_controller.go) | Both controllers resolve storage and obtain cluster-scoped apply and read handles before choosing the create or delete helper. A nil client defers either path. During delivery, each ensures both reads before both applies. Each watches Cluster and provider updates plus its own two named read/apply pairs. The Cluster informer supplies the 30-second resync. The separate HostedCluster ReadDesire feeds the create monitor. Only KAS uses the work-agent field manager. [Cluster informer wiring](../../backend/pkg/utils/controllerutils/cluster_watching_controller.go#L80-L116) |
| [Shared builder](../../backend/pkg/controllers/cluster/k8sresources/certificate_desires.go) | Desires describe SecretProviderClass/SecretSync, not certificate contents. External secret-sync materializes the TLS Secret. The separate [serving-CA read](#cluster-create-convergence-and-completion) mirrors the public certificate for cluster create and credential results. |
| [KAS mapping](../../backend/pkg/controllers/cluster/k8sresources/kube_apiserver_serving_certificate_controller.go) | After ensuring the supporting desires, the controller requires nonempty customer `DNS.BaseDomainPrefix` and provider `DNS.BaseDomain` to form the API hostname and store the named-certificate mapping. |
| [Create completion checks](../../backend/pkg/controllers/cluster/operations/operation_cluster_create_checks.go) | Two independent reads must succeed. The ingress SecretSync must have a nonzero `status.lastSuccessfulSyncTime`, and the HostedCluster must report `IngressDefaultCertificateSynced=True`. The create monitor also requires both confirmed certificate references. It has no separate delivery check for the KAS SecretSync. |
| [Ownership exclusions](../../backend/pkg/controllers/clusterresources/desire_names.go) | KAS desire names transfer in place from ClusterResources; certificate controllers remove documents on deletion while namespace teardown removes Kubernetes objects. |

### Ingress-certificate selection and legacy wiring

[Full PNG](diagrams/controller-flows/ingress-certificate-selection.png) · [Graphviz source](diagrams/controller-flows/ingress-certificate-selection.dot)

![Unconditional legacy ingress filtering and separate external certificate ownership](diagrams/controller-flows/ingress-certificate-selection.png)

[ClusterResources](#clusterresources) suppresses four legacy desire names
case-insensitively for every subscription, independent of version and AFEC.
On a nondeleting cluster, a nonnil resource response and [usable management-cluster storage](#clusterresources) allow the stale sweep to retire owner-tagged legacy ApplyDesires even when the response omits those names.
The sweep starts from a cached owner-tagged ApplyDesire missing from the wanted set. If the live document still has a non-Delete type, the controller converts it to `Spec.Type=Delete` and clears the apply payload and conditions. For an existing Delete it preserves status and purges immediately when `SuccessfullyDeleted=True`. Otherwise it waits for kube-applier. A live GET returning NotFound also completes the helper. Either result permits deleting the matching
ReadDesire by scope and name, regardless of the read's ownership tag.
ClusterResources sets `spec.operatorConfiguration.ingressOperator.defaultCertificate.name` in the HostedCluster manifest. It preserves the existing HostedCluster ApplyDesire until the base release image and desired version are available. Kube-applier applies the resulting reference. Independently, the ingress delivery controller ensures the SecretProviderClass and SecretSync desires and records the same name in `ServiceProviderCluster.Spec.DesiredHostedCluster`. [Manifest and ApplyDesire](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L384-L425) · [Version gate](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L500-L515) · [Ingress delivery and provider write](../../backend/pkg/controllers/cluster/k8sresources/ingress_certificate_controller.go#L173-L204)

| Edge evidence | Meaning |
|---|---|
| [Manifest processing and name predicate](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go), [unit cases](../../backend/pkg/controllers/clusterresources/cluster_resources_controller_test.go) | ManagedCluster, DefaultIngressConfigMap and default-ingress SecretSync/SecretProviderClass are suppressed case-insensitively, regardless of AFEC, version or previous selection. Existing owned legacy intents are reaped as stale through [EnsureApplyDesireRemoved](../../backend/pkg/kubeapplierhelpers/desire_deletion.go), not raw document deletion. Kube-applier checks the named target, requests deletion when needed and polls while deletion is pending. A missing live ApplyDesire skips this path and permits paired-read cleanup directly. |
| [Deployment topology](../../topology.yaml) · [Fleet registration](../../fleet/registration/pipeline.yaml) · [ACM uninstall](#acm-uninstall) | Fleet registration has no ACM policy deployment prerequisite. The cleanup controller waits for ownership transfer, then removes legacy infrastructure. ClusterResources independently suppresses and retires its four legacy desires. Neither removal path proves guest certificate delivery, retention or renewal. |
| [Dedicated delivery](#serving-certificate-delivery) | Publishes desires for delivery into the HostedCluster namespace. The create monitor checks the mirrored ingress SecretSync’s nonzero `lastSuccessfulSyncTime` and the HostedCluster’s `IngressDefaultCertificateSynced=True` condition. |
| [Multiversion lifecycle checks](../../test/e2e/complete_cluster_create_multiversion.go), [ingress verifiers](../../test/util/verifiers/ingress.go) | Tests explicitly skip affected candidate ingress checks, separately test nonempty TLS data/default-ingress-cert wiring, and require the ACM cluster-ingress-cert Secret to be absent. The [serving-app verifier](../../test/util/verifiers/serving_app.go#L80) waits for ingress availability and a router external IP before checking DNS. These checks run in tests. |

This selection changes intent and external delivery paths, not ARM operation state.
The existing [cluster-create completion predicates](#cluster-create-convergence-and-completion)
still apply; neither persisted selection nor successful desire creation proves
guest certificate readiness.

### Cluster update

[Full PNG](diagrams/controller-flows/cluster-update.png) · [Graphviz source](diagrams/controller-flows/cluster-update.dot)

![Cluster update controller digraph](diagrams/controller-flows/cluster-update.png)

PUT and PATCH validate the effective API allow-list. An invalid list returns HTTP 400 before the frontend replaces the cluster or creates an Update operation. [Accepted prefixes and PATCH semantics](#cluster-api-authorized-cidrs) · [Update transaction](../../frontend/pkg/frontend/cluster.go#L660-L693)

The dispatcher reads and patches Cluster Service configuration. ClusterResources independently reads the parent resource manifest by cluster ID, reuses a recent successful response, and processes the manifest for the observed management cluster. [Cluster update](../../internal/ocm/client.go#L384-L395) · [Resource manifest GET](../../internal/ocm/client.go#L354-L365) · [Manifest placement and cache](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L196-L257)

[Frontend update admission](../../frontend/pkg/frontend/cluster.go) combines cached node-pool inventory and SPC/SPNP state with a live target-cluster read. Deleting cached pools remain version-skew validation inputs and require cached SPNP state until they leave the inventory. Missing required provider state produces a contextual internal error, with no GetOrCreate or live parent fallback. These [admission inputs remain best effort](#admission-caches-and-startup), not an atomic snapshot.

The dashed edges back to the frontend apply to later requests. [ControlPlaneActiveVersions](../../backend/pkg/controllers/cluster/version/control_plane_active_version_controller.go#L121-L162) records active versions and desired channels on the provider. For a version change, admission checks [control-plane skew](../../internal/admission/admit_cluster.go#L893-L930) and [channel reachability](../../internal/admission/admit_cluster.go#L980-L1030). For each cached pool it checks the pool's configured version and its provider's [lowest and highest active versions](../../internal/admission/utils.go#L39-L66). The lowest active control-plane line also feeds the [registry pull-identity](../../internal/admission/admit_cluster.go#L695-L738) and [KMS key-rotation](../../internal/admission/admit_cluster.go#L1126-L1155) checks.

A 4.y to 5.y request also needs the v5 image source. [ActualHostedCluster](../../backend/pkg/controllers/cluster/hostedcluster/actual_hosted_cluster_controller.go#L109-L159) copies the observed sources on a successful read, clears them on confirmed absence and retains the previous observation on an unsuccessful read. [Admission](../../internal/admission/admit_cluster.go#L1064-L1098) checks the [exact source string](../../internal/utils/apihelpers/hostedcluster.go#L25-L29) independently of channel reachability. See [PUT Cluster (Update)](#put-cluster-update) for the diagnostics.

The dispatcher checks the cluster twice, first in cache and then with a live read. Both must show a nondeleting cluster with a nonempty CS ID. Before the CS GET, it also needs a cached subscription with a nonnil `Properties.TenantId` and a live ServiceProviderCluster. A missing subscription or provider document defers the comparison. A present subscription with nil properties or tenant ID returns an error. After the one-minute per-key cooldown, resync can repair drift without a new ARM request. [Dispatch gates](../../backend/pkg/controllers/cluster/update/cluster_cluster_service_update_dispatch_controller.go#L129-L195) · [Subscription guard tests](../../backend/pkg/controllers/cluster/update/cluster_cluster_service_update_dispatch_controller_test.go#L204-L220)

The [dispatcher](#clusterclusterserviceupdatedispatch) compares the autoscaler settings embedded in the CS cluster GET with the requested settings. The operation poller shares its own [cluster GET](../../backend/pkg/controllers/cluster/operations/operation_cluster_update.go#L226-L241) between its CS state and spec checks. For autoscaling convergence it compares the [mirrored HostedCluster spec](../../backend/pkg/controllers/cluster/operations/operation_cluster_update_state_calculation.go#L225-L264) with the request. The separate component readiness check uses the mirrored cluster-autoscaler conditions when the lowest active control-plane version is 4.20 or later.

[Operation completion](../../backend/pkg/controllers/cluster/operations/operation_cluster_update.go) evaluates the assigned version and stored observations independently of the [legacy controller’s reconcile status](#triggercontrolplaneupgrade). Non-True validation conditions (including Unknown) lasting at least ten minutes also fail the operation with `InvalidResource` once the operation is at least ten minutes old (both timestamps nonzero), without an additional probe-freshness check. The operation consumes stored conditions even when a transient Unknown result was suppressed; sizing, identities and backup maintenance continue independently.

For the desired-version edge, the operation poller requires `Spec.ControlPlaneVersion.DesiredVersion` to equal an SRE exact pin, or else the experimental exact override, when present. With neither provider pin nor experimental exact override it compares only major/minor to the customer `Version.ID`. The operation does not read the Fleet rollout pin or wait for its exact version to settle. A pin on a different major/minor immediately contributes `InvalidRequestContent`. Other resolution mismatches initially wait and contribute `InternalServerError` strictly after 129 seconds from the first locally observed mismatch. [Resolution check](../../backend/pkg/controllers/cluster/operations/operation_cluster_update_checks.go#L97)

For a requested line change, a Fleet lookup error returns before the controller reads the HostedCluster. A matching provider pin authorizes the change directly. A customer exact override skips the Fleet lookup and still requires an eligible observation when the provider pin does not match. [Acceptance order](../../backend/pkg/controllers/cluster/version/accept_control_plane_minor_version_controller.go#L120-L165)

The [release-image controller](#hostedclusterreleaseimagesmanagement) stores the base payload, channel and optional control-plane override once the assigned release line matches the [accepted minor](#acceptcontrolplaneminorversion). [ClusterResources](#clusterresources) overlays the stored release on the HostedCluster manifest. Until a new minor is accepted, the previously stored image remains available.

The [cluster-scoped read publisher](../../backend/pkg/controllers/cluster/readdesires/create_cluster_scoped_read_desires_controller.go#L128-L194) requests both the HostedCluster and cluster-autoscaler ControlPlaneComponent for a cached nondeleting cluster with a nonnil CS ID, nonempty DNS prefix, observed placement and an available per-management-cluster client. The release overlay gates the HostedCluster manifest. The mirror edge means the [configuration comparisons](../../backend/pkg/controllers/cluster/operations/operation_cluster_update_state_calculation.go) and [autoscaler gate](../../backend/pkg/controllers/cluster/operations/operation_cluster_update_checks.go#L301), not HostedCluster availability or installed-version completion. Active versions choose whether the autoscaler readiness gate applies; there is no direct upgrade-controller failure edge into operation evaluation. The [update catalog entry](#operationclusterupdate) records the comparison limitations and retained-content behavior.

The operation node combines **all** completion observations, not alternative
success paths: the [registered calculators](../../backend/pkg/controllers/cluster/operations/operation_cluster_update.go#L117) and [shared evaluator](../../backend/pkg/utils/operationutils/operation_status_calculator.go#L80)
evaluate validation, desired-version resolution, CS state and configuration,
HostedCluster configuration and autoscaler state, then select the worst result.
Partial observations and errors flow into the shared deadline helper; observation
errors retry before expiry but become a safe timeout failure strictly after expiry. Missing active versions
remain pending, while versions below 4.20 bypass only the autoscaler component
check. [SynchronizeOperation](../../backend/pkg/controllers/cluster/operations/operation_cluster_update.go#L145)
also requires the matching active operation and a nondeleting cluster. A missing CS
ID leaves its CS observations pending while the independent checks run. The deadline edge is a failure bound, not a success
observation; only terminal results collected without observation errors win over it.

### Control-plane version rollout

[Full PNG](diagrams/controller-flows/control-plane-version-rollout.png) · [Graphviz source](diagrams/controller-flows/control-plane-version-rollout.dot)

![Control-plane version rollout digraph](diagrams/controller-flows/control-plane-version-rollout.png)

[Seeding](#controlplaneversionrolloutseeding) creates the channel document and
[best selection](../../backend/pkg/controllers/cluster/version/rollout/best_version_controller.go#L64-L106) stores the greater of the graph candidate and any configured channel minimum. When neither supplies a candidate, the previous best stays in place.
For a requested line change, [minor acceptance](../../backend/pkg/controllers/cluster/version/accept_control_plane_minor_version_controller.go#L120-L165) consults the mirrored conditions only after pin checks return without an error or an authorizing pin.
The [candidate watches](#zstreamprogressivedesiredversionrollout) enqueue a channel for reevaluation. Progressive assignment skips providers whose desired version is still nil.
Assignment compares that stored Fleet best with the [channel pin](#admin-api-post-rolloutversionpin).
A pin with an exact version remains active if the threshold or stored best is absent,
or if the stored best is at or below the threshold. A higher stored best takes precedence.
If it later falls back to the threshold or below, the pin becomes active again. [Target selection](../../backend/pkg/controllers/cluster/version/rollout/effective_exact_version.go)

[Initial](#initialnormalclusterdesiredversion) and [minor-version](#minorupgradenormalclusterdesiredversion)
assignments read the requested channel on a cluster reconcile. A missing rollout or effective target schedules a 10s retry. Other lookup errors return for rate-limited retry. The [normal rollout](#zstreamprogressivedesiredversionrollout)
uses provider membership and bounded canary/rolling gates. [Forced assignment](#forcedclusterdesiredversion)
reads the provider pin first, then the cluster’s experimental exact override or Immediate policy. The override needs no rollout. When the effective channel target reaches the provider pin’s threshold, forced assignment clears the provider pin and adopts the target in one replacement. Progressive assignment can use the target as soon as it meets the provider threshold, even before that clear. Its own replacement updates desired state and transition time.
[Single-cluster](#admin-api-post-controlplaneversionpin) and
[fleet](#admin-api-post-fleetcontrolplaneversionpin) admin handlers write `ServiceProviderCluster.Spec.PinnedVersion`. They
skip rollback-history validation for prerelease targets, but still enforce syntax,
no build metadata and release-line constraints. Plain `x.y.z` rollback targets
require the previous distinct Completed version when history is available.
Immediate follows the effective target within the desired minor independently
of canary progress. For both Immediate and progressive z-stream assignment, a
lower stored best alone cannot roll back a cluster. An active channel pin can. Solid assignment edges are alternative ownership
paths. [Version observation](#controlplaneactiveversions) supplies the completed
history and timestamps for both [status collection](#controlplaneversionstatuscollector)
and normal assignment's own snapshot calculations. Persisted aggregate counts are
observations; normal assignment recomputes its decision inputs. A prior Completed
target with a Partial still present counts as mismatched during rollback. An assigned version
is not upgrade completion, and automatic z-stream rollout creates no ARM operation.
For an allowlisted target, [image management](#hostedclusterreleaseimagesmanagement) requires the accepted minor to match the desired release line before it assigns the recognized base payload and overrides the control-plane payload. ClusterResources overlays the release fields on the CS manifest and publishes the HostedCluster ApplyDesire. Kube-applier applies that manifest to Kubernetes. [Desire publication](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L423-L439) · [Kubernetes apply](../../kube-applier/pkg/controllers/apply_desire/controller.go#L378-L388). The external-convergence node does not require a deployed Maestro agent; the
[manifest delivery panel](#manifest-delivery-boundaries) identifies the publisher, applier and readers involved.

The same mirrored control-plane history also feeds [post-upgrade alert metrics](#clusterupgradenewalertmetrics). The observer correlates episodes independently of version assignment and operation completion.

### HostedCluster release images

[Full PNG](diagrams/controller-flows/hostedcluster-release-images.png) · [Graphviz source](diagrams/controller-flows/hostedcluster-release-images.dot)

![HostedCluster release-image selection and delivery](diagrams/controller-flows/hostedcluster-release-images.png)

The management-cluster installer takes the HyperShift operator image digest from deployment configuration. The table describes the separate release images selected for each HostedCluster. [Chart values](../../hypershiftoperator/values.yaml#L5-L6) · [Installer job](../../hypershiftoperator/deploy/templates/installer.job.yaml#L46-L57)

| Edge | Source and condition |
|---|---|
| Requested line → release gate | [Minor acceptance](#acceptcontrolplaneminorversion) records the requested major.minor. A [failed pin lookup](../../backend/pkg/controllers/cluster/version/accept_control_plane_minor_version_controller.go#L120-L132) defers a change even with an eligible mirror. [Image management](#hostedclusterreleaseimagesmanagement) compares it with the major.minor of the assigned exact version before resolving either image. |
| Desired version → recognized base | [Resolution](../../internal/cpoutofband/helpers/helpers.go) supplies the base for the image controller and the recognized version for new CS cluster creation. Existing clusters receive the release through the HostedCluster overlay. |
| Image controller → provider intent | [Image reconciliation](#hostedclusterreleaseimagesmanagement) stores the base payload, its channel (empty for nightly) and the optional allowlisted override together. After selection returns to an ordinary target, it clears the override and sets the annotation to the base. Both branches require a usable base payload before the single provider replacement. A lookup or nightly rewrite error leaves the previous intent in place. |
| Provider and CS manifest → ApplyDesire | [Overlay](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L399-L423) waits for required provider fields before publishing the HostedCluster, while processing other objects. For a returned HostedCluster, missing prerequisites protect its desire ID from stale cleanup. The [overlay implementation](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L500-L545) checks for a desired version and a populated base image, so it can still project the previously stored release while a new minor awaits acceptance. It copies a nonempty provider channel and otherwise preserves the channel from the returned manifest. |
| Kubernetes → observed version | [Kube-applier](#applydesirecontroller) delivers the desired manifest. [ControlPlaneActiveVersions](#controlplaneactiveversions) reads mirrored control-plane history. The same [HostedCluster mirror](../../backend/pkg/kubeapplierhelpers/clusters.go#L85-L107) supplies the optional cluster UUID to the image controller; a read-desire event can retrigger lookup. Neither image selection nor policy submission establishes the installed version. |

### Mock-FPA grants and deployment-stack execution

[Full PNG](diagrams/controller-flows/deployment-stack-lifecycle.png) · [DOT source](diagrams/controller-flows/deployment-stack-lifecycle.dot)

![Mock-FPA grant and deployment-stack lifecycle](diagrams/controller-flows/deployment-stack-lifecycle.png)

| Edge / gate | Source evidence |
|---|---|
| Intent → provider map → stack desire | [Intent](../../backend/pkg/controllers/cluster/mockfparoleassignments/mock_fpa_role_assignments_intent_controller.go) can establish the map before MRG confirmation on a nondeleting cluster; during deletion it continues only while the confirmed MRG reference remains. The [publisher](../../backend/pkg/controllers/cluster/mockfparoleassignments/mock_fpa_role_assignments_controller.go) always requires confirmed MRG ownership for grant publication. Resource-ID reservation is persisted first; the second container write is not atomic with it. |
| Stack desire → executor → Azure → executor → Cosmos | [Executor](../../backend/pkg/controllers/azuredeploymentstackdesires/controller.go) distinguishes a submitted Apply correlation, subsequent GET, transient retry, settled cooldown and observed absence for Delete. Cosmos document retirement invokes none of those Azure APIs. |
| Observation → Cluster Service gate | [Creation](../../backend/pkg/controllers/cluster/creation/cluster_cluster_service_create_controller.go) and [predicate](../../arohcp-cosmos-client/apihelpers/coreapihelpers/serviceprovider_cluster.go) require current hash, successful Apply, nonempty assignment map, every reserved assignment managed and not draining. Real-FPA deployments skip this gate and use their separate deny prerequisite. |
| Observation → old-key retirement | The intent controller retains the old grant until the replacement succeeds. For a retired, reserved key it accepts a current successful Apply whose resource list omits the ID. Its removal check also accepts a current confirmed Delete. The mock publisher uses Apply even for an empty template. [Retirement predicate](../../backend/pkg/controllers/cluster/mockfparoleassignments/mock_fpa_role_assignments_intent_controller.go#L366-L416) |
| Teardown → record retirement | The [MRG observer](../../backend/pkg/controllers/cluster/azureresources/managed_resource_group_controller.go#L398-L465) promotes a positively owned pending reference during deletion and returns before evaluating orphan deletion. An Azure `ResourceGroupNotFound` response or a group without matching ownership clears both references and the controller’s deadline. For an owned group with a reported state other than Deleting, both deletion timestamps and a nil or empty CS ID allow the observer to request group deletion. Removal of the group is expected to remove its stack and grants. Independently, the [publisher](../../backend/pkg/controllers/cluster/mockfparoleassignments/mock_fpa_role_assignments_controller.go#L152-L174) can retire the Cosmos desire whenever the deleting cluster lacks a confirmed group reference, even if a pending reference remains. [Child cleanup](../../backend/pkg/controllers/cluster/deletion/cluster_child_resources_cleanup_controller.go#L687-L746) preserves the mock desire during its sweep while either reference exists. [Final deletion](../../backend/pkg/controllers/cluster/deletion/cluster_deletion_controller.go) waits for the separate container to drain. |

### Rollout catalog discovery and retirement

[Full PNG](diagrams/controller-flows/rollout-catalog-lifecycle.png) · [Graphviz source](diagrams/controller-flows/rollout-catalog-lifecycle.dot)

![Rollout discovery, reference accounting and conditional retirement](diagrams/controller-flows/rollout-catalog-lifecycle.png)

| Edge evidence | Meaning |
|---|---|
| [Graph-data client](../../internal/cincinnati/graph_data.go) and [prospective seeder](../../backend/pkg/controllers/cluster/version/rollout/cincinnati_seeding_controller.go) | A complete validated archive yields profiles at or above the floor; create-only reconciliation preserves existing rollout state. |
| [Requested/pinned seeder](../../backend/pkg/controllers/cluster/version/rollout/rollout_seeding_controller.go) | Independently seeds cluster-required channels, without the prospective support-floor gate. |
| [Reference collection](../../backend/pkg/controllers/cluster/version/rollout/rollout_references.go) and [watches](../../backend/pkg/controllers/cluster/version/rollout/rollout_reference_watches.go) | Desired, active, requested, override and provider-pin references include deleting clusters. A channel pin on the rollout contributes no cluster ID. Updates queue both old and new dependencies. |
| [Status collector](../../backend/pkg/controllers/cluster/version/rollout/status_collector_controller.go) | Publishes the reference count and five upgrade maps together; incomplete scans leave all old status intact. Upgrade membership excludes deletion, whereas references do not. |
| [Retirement](../../backend/pkg/controllers/cluster/version/rollout/rollout_retirement_controller.go) and [conditional delete](../../arohcp-cosmos-client/storage/cosmosstorageutils/crud_helpers.go) | A nonzero profile, a false [floor comparison](../../backend/pkg/controllers/cluster/version/rollout/config.go#L26-L35) and published zero are required; ETag conflicts wait for a new rollout observation. Soft deletion is not external cluster teardown. |

### Credential revocation

[Full PNG](diagrams/controller-flows/credential-revocation.png) · [Graphviz source](diagrams/controller-flows/credential-revocation.dot)

![Credential revocation, from the accepted operation to observed teardown](diagrams/controller-flows/credential-revocation.png)

| Transition | Source evidence |
|---|---|
| Accept and dispatch | The [frontend](../../frontend/pkg/frontend/frontend.go#L587) commits the revoke marker, new operation and selected cancellations in one Resources transaction. The [dispatcher](../../backend/pkg/controllers/cluster/credentialrevocation/operations/dispatch_revoke_credentials.go#L94) requires the marker to match before linking the revocation. |
| Mark requests and observe revocation | The [marker](../../backend/pkg/controllers/cluster/credentialrevocation/creation/revocation_mark_requests.go#L73) reads the revocation and lists requests live. For a cached, nondeleting revocation, the [publisher](../../backend/pkg/controllers/cluster/credentialrevocation/creation/revocation_desires.go#L115-L163) waits for the parent’s nonnil Cluster Service ID, observed management-cluster ID and nonempty control-plane namespace on the ServiceProviderCluster, and an available kube-applier client before ensuring the desires. The [completion controller](../../backend/pkg/controllers/cluster/credentialrevocation/deletion/revocation_completion.go#L90) records the mirrored result as `CertificatesRevoked=True`. That condition and `CredentialsMarkedForDeletion=True` together permit teardown. |
| Cluster deletion | The [cluster deletion marker](../../backend/pkg/controllers/cluster/deletion/cluster_credential_deletion_marker_controller.go#L142-L159) rechecks each unmarked revocation live and replaces it with `Status.DeletionTimestamp` set. This path is independent of the two normal completion conditions. [Cluster DELETE](../../frontend/pkg/frontend/cluster.go#L787-L794) cancels active operations targeting the cluster itself in its transaction. |
| Finish the ARM operation | [Teardown](../../backend/pkg/controllers/cluster/credentialrevocation/deletion/revocation_deletion.go#L86) requires cached provider placement and an available management-cluster storage client. The [desire deletion helper](../../backend/pkg/kubeapplierhelpers/desire_deletion.go#L40-L106) removes reads after all listed applies are [absent or confirmed deleted and purged](../../backend/pkg/kubeapplierhelpers/desire_deletion.go#L112-L159). The controller then removes the revocation document. The [operation poller](../../backend/pkg/controllers/cluster/credentialrevocation/operations/operation_revoke_credentials.go#L89) requires a still-Deleting operation with a reference and waits for a live NotFound. It clears the cluster marker if the cached marker matches and records operation success separately. |

### Cluster delete

[Full PNG](diagrams/controller-flows/cluster-delete.png) · [Graphviz source](diagrams/controller-flows/cluster-delete.dot)

![Cluster delete controller digraph](diagrams/controller-flows/cluster-delete.png)

Direct cluster DELETE and the [deleted-subscription cascade](../../frontend/pkg/frontend/helpers.go#L136-L158) share the [cluster transaction helper](../../frontend/pkg/frontend/cluster.go#L778-L833). It starts [child deletion](../../frontend/pkg/frontend/cluster.go#L839-L872) for each listed child that lacks a deletion timestamp. Each child follows its own [node-pool](#node-pool-delete) or [external-auth](#external-auth-delete) dispatch and cleanup path. [NodePoolDeletionController](../../backend/pkg/controllers/nodepool/deletion/node_pool_deletion_controller.go#L92-L149) and [ExternalAuthDeletionController](../../backend/pkg/controllers/externalauth/deletion/external_auth_deletion_controller.go#L97-L150) require both child deletion timestamps and a nil child CS ID in cache and live. They remove the child document once its applicable desire and descendant checks also pass. Cluster child cleanup checks both live lists for absence.

[ClusterResources](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go) uses the cached provider’s observed placement for teardown, even after the CS ID clears. The [removal chain](../../backend/pkg/controllers/clusterresources/apply_desire_removal_chain.go#L126-L140) lists existing intents and resolves storage for that management cluster. A nil client defers all stages, and a list or lookup error returns for retry. With a client, the controller first drops NodePool and supporting configuration ApplyDesires, then works through any remaining owned ApplyDesires for ManagedCluster, shared-namespace ingress manifests, HostedCluster, PodNetworkInstance, PodNetwork and finally the two cluster namespaces. Empty stages pass immediately. Kube-applier executes Delete intents and reports completion; HyperShift and Kubernetes controllers perform finalizer and dependent-resource cleanup. During each explicit deletion stage, ClusterResources removes the same-name ReadDesire after the ApplyDesire is purged or already absent. Once every known stage has drained, it sweeps the remaining owned orphan ReadDesires. [Removal chain](../../backend/pkg/controllers/clusterresources/apply_desire_removal_chain.go#L165-L246) [Delete dispatch](../../backend/pkg/controllers/cluster/deletion/cluster_cluster_service_delete_dispatch_controller.go) independently calls Cluster Service DELETE, so external teardown can overlap the removal chain. [Child cleanup](../../backend/pkg/controllers/cluster/deletion/cluster_child_resources_cleanup_controller.go) waits for resource and credential children, and preserves owned ApplyDesires for their controllers and removes provider state only after managed-resource-group and TLS references, confirmed/pending data-plane OIDC credentials and cluster-scoped desires clear (subject to the placement/client fallbacks in the catalog). [Managed-resource-group reconciliation](../../backend/pkg/controllers/cluster/azureresources/managed_resource_group_controller.go) observes deletion during normal flow but also initiates Azure deletion for orphaned managed resource groups (when both deletion timestamps are set, the CS ID is nil or empty, and the group still reports this cluster as its owner and a provisioning state other than Deleting). Unset, empty, malformed or foreign `ManagedBy` instead clears tracking without deleting the group; cleared references therefore do not prove Azure absence. The separate [orphan-group cleaner](#orphanedmanagedresourcegroupcleanup) is a background repair path whose subscription AFEC ownership and dry-run/delete mode do not gate EnsureManagedResourceGroup or typical deletion; it is not the group-deletion actor in this diagram.

If a deleting PVC's snapshot source-protection finalizer stalls the control-plane namespace, the management-agent [SnapshotPVCFinalizerCleanupController](#snapshotpvcfinalizercleanupcontroller) reacts to PVC add/update or source VolumeSnapshot deletion. After its grace period and cached/live snapshot checks it removes only that finalizer; Kubernetes can then finish PVC and namespace deletion, which kube-applier reports to ClusterResources. The branch is conditional: cleanup also applies outside namespace teardown, and it does not issue the Namespace Delete intent, require HostedCluster absence or gate ARM completion directly. See the [controller entry](#snapshotpvcfinalizercleanupcontroller) for the wait, retry and live-snapshot safeguards.

When no CS target exists and the ID is nil, delete dispatch can stamp the cluster after its grace period. This also satisfies the [whole-cluster federation retirement gate](../../backend/pkg/controllers/cluster/dataplaneworkloads/identity_oidc_federation_intent_controller.go#L178) without an ID-clearer pass.

The [managed-resource-group controller](../../backend/pkg/controllers/cluster/azureresources/managed_resource_group_controller.go#L146-L161) checks a deleting cluster’s pending-only group immediately and promotes it on positive ownership. With a confirmed reference it can GET the group whenever the deadline is unset or has been reached. A future deadline defers that GET. Its direct BeginDelete additionally requires verified ownership, a CS deletion stamp, a nil/empty CS ID and a group whose provisioning state is present and differs from Deleting.

During deletion, each [TLS observer](../../backend/pkg/controllers/cluster/azureresources/tls_certificate_sync.go#L129) clears its entire provider certificate field when neither reference is present or Key Vault confirms absence. While the provider exists, provider removal and final cluster deletion both require the KAS and ingress fields to be nil. The [final controller](../../backend/pkg/controllers/cluster/deletion/cluster_deletion_controller.go#L115) independently rechecks both deletion timestamps and a nil Cluster Service ID.

With no recoverable pending target, [dispatch](../../backend/pkg/controllers/cluster/deletion/cluster_cluster_service_delete_dispatch_controller.go#L158-L204) may stamp a nil or empty CS ID after 120 seconds from first observation. An empty nonnil ID leaves the cluster blocked. The [ID clearer](#clusterdeletionclusterserviceidclearer) requires a nonempty ID, and child and final cleanup require nil.

Before cluster-scoped cleanup, the [child-resource lists](../../backend/pkg/controllers/cluster/deletion/cluster_child_resources_cleanup_controller.go#L519) must contain no node pools, external auths, credential requests or revocations. The child ARM operation records can still be pending when those lists become empty.

The provider-removal desire gate is conditional: child cleanup skips it when
placement is missing or client lookup returns nil without an error. Lookup failures
stop cleanup and block provider removal. Final cluster deletion also bypasses desire
checks when placement is unknown, but waits while the client is nil when placement is known
and returns lookup errors. Neither bypass proves Kubernetes teardown. Final
deletion marks matching Billing documents before removing the Resources cluster;
those cross-container writes are not atomic.

After the cluster document disappears, the monitor uses the billing ID captured at acceptance. The linked record must match the target and have a nonzero cutoff. A billing cache read error or missing cutoff returns an error for rate-limited retry, even after the former cluster deadline. A mismatched identity fails the operation. After shared cleanup succeeds, the monitor stores the cutoff as `LastTransitionTime`, or the clock sampled before cleanup if the operation has no link. An accepted direct DELETE supplies an `Azure-AsyncOperation` URL whose status response projects this time as `endTime`. A [subscription cascade](#put-subscription) records completion without a per-cluster polling URL or notification. [Completion branches](../../backend/pkg/controllers/cluster/operations/operation_cluster_delete.go#L200-L223) · [ARM projection](../../arohcp-cosmos-client/storage/cosmosstorageutils/types_operation.go#L95-L108)

The independent [backup and repository cleanup panel](#backup-and-repository-cleanup)
separates asynchronous storage retirement from the primary ARM deletion path.
The [snapshot PVC controller](../../mgmt-agent/pkg/controller/snapshotpvcfinalizercleanup/controller.go#L239-L304) can release the source-protection finalizer after one minute of PVC deletion. Both its cache and a complete live list in the PVC namespace must contain no VolumeSnapshot naming that PVC as its source. Other PVC finalizers can still hold namespace deletion.

The HostedCluster can remain visible after Kubernetes accepts deletion. The
management-cluster metric `hostedClusterAPI_deletion_timestamp_seconds` reports
its `metadata.deletionTimestamp` in Unix seconds and reports zero when the
field is unset. The `userJourneyClusterDeletionStuck` alert fires when a
latest positive timestamp in a group is **more than 48 hours old** and the expression stays true
for **15 minutes**. The rule groups observations by HostedCluster identity and placement labels. Loss of the series can
clear the alert while the ARM operation is still pending. [Gauge definition](../../observability/prometheus/values-mgmt.yaml#L182) · [Alert expression](../../observability/alerts/hosted-cluster-deletion-stuck-prometheusRule.yaml#L12) · [Deployed expression](../../dev-infrastructure/modules/metrics/rules/generatedRPHCPPrometheusAlertingRules.bicep#L850) · [Boundary and missing-series cases](../../observability/alerts/hosted-cluster-deletion-stuck-prometheusRule_test.yaml#L16) · [ARM delete completion](../../backend/pkg/controllers/cluster/operations/operation_cluster_delete.go#L151)

At evaluation time, the [5m, 30m and 1h](../../observability/alerts/UserJourneyKubeApiserverAvailabilityRecord-prometheusRule-KSM.yaml) and [15m, 6h and 3d SLI rules](../../observability/alerts/HCPkasRecord-prometheusRule-KSM.yaml#L87-L197) omit the KAS availability sum and count when a **positive** deletion timestamp
matches on `name`, `namespace`, `_id`, `resource_id` and `cluster`.
The 5m, 15m, 30m and 1h windows sample every minute, the 6h window every five minutes, and the 3d window every 30 minutes. At each step, the rule requires a matching availability sample with value ≥ 0 at the 15-minute offset. The sum uses the `status="True"` series, the count uses any status, and both also require an availability series at evaluation time.
A zero or absent deletion timestamp leaves those eligibility checks in effect. The [regional recording rules](../../dev-infrastructure/modules/metrics/rules/generatedHCPRecordingRules.bicep#L71-L94) group by region and keep it out of the deletion match.
For each [KAS burn alert](../../observability/alerts/UserJourneyKubeApiserverAvailabilityMonitor-prometheusRule-KSM.yaml#L25-L108), both windows must exceed the listed error fraction (`1 − sum/count`) and both counts must exceed their minimum for the full hold period.

| Short / long window | Error fraction in each window | Short / long counts | Hold |
|---|---|---|---|
| 5m / 1h | > 14.4 × (1 − 0.9995) | > 3 / > 54 | 10m |
| 30m / 6h | > 6 × (1 − 0.9995) | > 27 / > 64 | 30m |
| 6h / 3d | > 1 × (1 − 0.9995) | > 64 / > 130 | 3h |

The 30m/6h alert reads the current 30m records and the last 6h sum and count samples within 30m. The 6h/3d alert uses that lookback for both windows. A gap can therefore preserve a firing alert until fresh samples show recovery or the retained samples age out. The 30m/6h alert loses its short-window input on deletion. The 6h/3d alert explicitly excludes a positive deletion timestamp and requires a matching raw KAS availability series of any status. Either deletion or loss of that raw series clears the latter alert even while older SLI samples remain. [Alert expressions](../../observability/alerts/UserJourneyKubeApiserverAvailabilityMonitor-prometheusRule-KSM.yaml#L54-L108) · [Gap, deletion, recovery and missing-metric cases](../../observability/alerts/UserJourneyKubeApiserverAvailabilityMonitor-prometheusRule-KSM_test.yaml#L364-L800)

The [golden-signals burn panel](../../observability/grafana-dashboards/kas-monitor/kas_golden_signals.json#L145-L162) uses the deletion-filtered 15m and 6h records. The deletion-stuck alert continues to evaluate its own age and duration predicates.
The [per-cluster KAS Availability Over Time panel](../../observability/grafana-dashboards/sre/cluster-health/per-cluster-drill-in.json#L499-L505) charts the raw `status="True"` gauge, so a deleting cluster can remain visible there. [Zero and positive timestamp cases](../../observability/alerts/UserJourneyKubeApiserverAvailabilityRecord-prometheusRule-KSM_test.yaml) · [Burn alert test](../../observability/alerts/UserJourneyKubeApiserverAvailabilityMonitor-prometheusRule-KSM_test.yaml#L324-L357)

### Backup and repository cleanup

[Full PNG](diagrams/controller-flows/backup-repository-cleanup.png) · [Graphviz source](diagrams/controller-flows/backup-repository-cleanup.dot)

![Backup and repository cleanup digraph](diagrams/controller-flows/backup-repository-cleanup.png)

The separate [BackupCleanup](#backupcleanup) branch requires live HC absence, an eligible backup and [checks for associated operations, opt-outs and existing requests](../../mgmt-agent/pkg/controller/backupcleanup/controller.go#L337-L457) before requesting Velero deletion without waiting for TTL. Pending requests poll; processed requests with a remaining Backup retry, but stuck `InProgress` requests are not repaired. [BackupSchedule](../../backend/pkg/controllers/cluster/backups/schedule_controller.go#L106-L135) requires the cluster deletion timestamp and observed placement. With the per-management-cluster client, it [retires one schedule-tagged desire per pass](../../backend/pkg/controllers/cluster/backups/schedule_controller.go#L218-L268). Kube-applier deletes the Schedule for a Delete-type ApplyDesire. Once tagged applies have drained, BackupSchedule removes the tagged reads. [KeyRotationBackup](../../backend/pkg/controllers/cluster/backups/key_rotation_controller.go) purges its Cosmos desires on cluster deletion and leaves the Backup CR to Velero.

RepositoryCleanup can add its finalizer while the HostedCluster still exists. It protects a recognized, nonterminating Kopia repository when preservation is off and the referenced BackupStorageLocation resolves to a public Azure prefix. An unprotected repository that is already terminating passes through without acquiring the finalizer. [Retirement plan](../../mgmt-agent/pkg/controller/repositorycleanup/plan.go#L192-L230) · [Storage target](../../mgmt-agent/pkg/controller/repositorycleanup/storage/target.go#L95-L135)
Retirement of a protected repository requires HC absence and [consumer checks](../../mgmt-agent/pkg/controller/repositorycleanup/plan.go#L385-L471).
Matching or unscoped Backups and Schedules block retirement. Every active Restore
or PodVolumeRestore blocks it; other active transfers block for a matching or
unknown namespace. The repository finalizer hands off to a live-verified immutable cleanup CR before release. [Cleanup planning](../../mgmt-agent/pkg/controller/repositorycleanup/plan.go#L248) requires repository-name absence and maintenance draining before the [direct Azure sweep](../../mgmt-agent/pkg/controller/repositorycleanup/storage/delete.go#L65); the [driver rechecks dependencies after sweeping](../../mgmt-agent/pkg/controller/repositorycleanup/controller.go#L642) before persisting completion. Completion retains a monitored tombstone, not proof of permanent soft-delete purge. A blocked pass with no action schedules a one-minute recheck. A [sweep failure](../../mgmt-agent/pkg/controller/repositorycleanup/controller.go#L630-L638) attempts to record `SweepFailed` and returns an error for rate-limited retry. A completed tombstone schedules its next sweep after ten minutes. This asynchronous branch has no edge to ARM success: neither ARM success nor Backup absence proves repository cleanup complete.

The schedule SLO alerts match Velero samples to deletion gauges by management cluster
and namespace. Any zero gauge in that pair admits its samples, even if another
HostedCluster in the namespace is deleting. Freshness and latency use this
filter. Never-succeeded applies it to the current candidate while its cadence
history uses unfiltered status and success series. The error ratio filters the
measured outcomes and attempt-volume threshold. Its zero-fill terms use
unfiltered attempts. The traffic rule counts recurring 6-hourly, daily and weekly
attempts across the management cluster. [Freshness](../../observability/alerts/backup-slo-hcp-prometheusRule.yaml#L98) · [Never succeeded](../../observability/alerts/backup-slo-hcp-prometheusRule.yaml#L206) · [Errors](../../observability/alerts/backup-slo-hcp-prometheusRule.yaml#L372) · [Latency](../../observability/alerts/backup-slo-hcp-prometheusRule.yaml#L451) · [Traffic](../../observability/alerts/backup-slo-hcp-prometheusRule.yaml#L496)

The HCP workspace records Velero outcomes for schedule labels ending in
`-6-hourly`, `-daily` or `-weekly` after the PodMonitor relabels HCP metrics.
The testing `-10min` schedule and on-demand key-rotation Backups fall outside
that selection. The rules add five-minute rates for failures, partial failures
and validation failures. Adding successes gives the completed-outcome rate.
Attempt series supply zeros for missing outcomes, keeping failure-only clusters
visible. The deployed rules deduplicate replicas, aggregate by management cluster
and region, and sum one-minute samples of each rate over 30 days. They have no
deletion-gauge filter, so matching samples can contribute during deletion. The
schedule alerts above read raw metrics. ARM delete completion, BackupCleanup’s
`DeleteBackupRequest` and RepositoryCleanup’s Azure sweep each use their own
resource checks independently of these rates. [Cadences](../../backend/pkg/controllers/cluster/backups/config.go#L56-L68) · [Schedule names](../../backend/pkg/controllers/cluster/backups/schedule.go#L29-L32) · [PodMonitor](../../velero/deploy/templates/velero-podmonitor.yaml#L22-L35) · [Recording rules](../../observability/recording-rules/backup-slo-recordingRule.yaml) · [HCP workspace](../../dev-infrastructure/templates/monitoring.bicep#L99-L105) · [Deployed expressions](../../dev-infrastructure/modules/metrics/rules/generatedHCPRecordingRules.bicep#L605-L633) · [Rule tests](../../observability/recording-rules/backup-slo-recordingRule_test.yaml)

The missing-gauge alert requires one hour with recurring backup-status and
HostedCluster availability series present but **no deletion-gauge series anywhere
on that management cluster**. The availability sample’s value is immaterial. A
gauge in another namespace suppresses the alert. These metrics run independently
of the live HostedCluster absence check, Velero deletion and repository sweeping.
[Absence expression](../../observability/alerts/backup-slo-hcp-prometheusRule.yaml#L545) · [Missing-gauge fixtures](../../observability/alerts/backup-slo-hcp-prometheusRule_test.yaml#L1094) · [Deployed expression](../../dev-infrastructure/modules/metrics/rules/generatedRPHCPPrometheusAlertingRules.bicep#L536)

The HCP workspace evaluates four severity-4 overload alerts over the Velero series it receives.
At scrape time, a matching Backup name or DeleteBackupRequest’s `spec.backupName` supplies
the hosted-cluster namespace label. With environment filtering enabled, HCP remote write
keeps series whose `namespace` or `hostedcontrolplane` matches that environment’s
`ocm-` prefix. The transitional services-workspace copy resets the Velero series’ namespace
to `velero`. [Namespace extraction](../../observability/prometheus/values-mgmt.yaml#L88-L107) · [Object and phase metrics](../../observability/prometheus/values-mgmt.yaml#L189-L248) · [Workspace routing](../../observability/prometheus/deploy/templates/prometheus.yaml#L129-L179)

For queue depth it counts unique `(cluster, name, namespace)` identities with an info series
and subtracts those with an active phase beyond the queued states. A Backup with no
phase, New, Queued or ReadyToStart counts as queued. For a DeleteBackupRequest, no phase
or New counts. More than 300 queued objects of either kind on one management cluster
for 30 minutes fires that kind’s alert. A single request continuously InProgress for an
hour fires a per-request alert. A fourth alert fires above 100 Backups per cluster
for an hour when their phase series shows none of the active queued, InProgress or
terminal states in the rule (for example, Backups in Finalizing). These observations neither issue deletes nor determine cleanup progress. [HCP rule registration](../../observability/alerts-rp-hcps.yaml) · [Phase filters and timing](../../observability/alerts/backup-slo-overload-hcp-prometheusRule.yaml) · [Queue edge cases](../../observability/alerts/backup-slo-overload-hcp-prometheusRule_test.yaml) · [Generated HCP rules](../../dev-infrastructure/modules/metrics/rules/generatedRPHCPPrometheusAlertingRules.bicep#L877-L975)

### Billing metadata and record lifecycle

[Full PNG](diagrams/controller-flows/billing-lifecycle.png) · [Graphviz source](diagrams/controller-flows/billing-lifecycle.dot)

![Billing creation, managed-group reconciliation and conditional cutoff](diagrams/controller-flows/billing-lifecycle.png)

This is an accounting-record flow, not an additional ARM CREATE-completion gate
or an Azure resource-group provisioning flow. Billing and Resources writes are
separate; the cluster UID distinguishes incarnations that reuse an ARM path.

| Edge evidence | Verified contract |
|---|---|
| [Creation and link](../../backend/pkg/controllers/billing/create_billing_doc.go) | Rechecks Succeeded, UID and missing link on the live cluster. Links the billing record found by UID in cache, falling back to a live GET on a miss. Only a cache and live billing miss needs a configured managed group and a successful live subscription GET. An empty tenant ID is [omitted from the record](../../arohcp-cosmos-client/storage/billingcosmosstorage/types_billingdocument.go#L56-L63). Billing creation precedes the cluster-link replacement. |
| [Metadata repair](../../backend/pkg/controllers/billing/reconcile_billing_managed_resource_group.go) and [registration](../../backend/pkg/controllers/billing/registration.go) | Billing add/update and cluster events target the cluster key. Cached identity/deletion gates protect the active record; repair changes only the configured managed-group field, not watermarks or Azure resources. |
| [Orphan decisions](../../backend/pkg/controllers/billing/orphaned_billing_cleanup.go) | Missing cluster or consistent UID/link to another record establishes candidacy; ambiguity clears an existing observation. Persisted first observation must age 24h before a confirmation-time cutoff. |
| [Patch predicates](../../arohcp-cosmos-client/storage/billingcosmosstorage/types_billingdocument.go) and [multi-record writer](../../arohcp-cosmos-client/storage/billingcosmosstorage/crud_billing.go) | Absent/null deletionTime is rechecked server-side. Normal cluster deletion queries only record IDs and patches every active match; no physical deletion or cross-container atomicity. |
| [Cluster deletion](../../backend/pkg/controllers/cluster/deletion/cluster_deletion_controller.go) | The controller supplies its current clock time to the billing cutoff helper before deleting the cluster document; external billing processing and its watermarks remain outside this checkout. |
| [Admission](../../frontend/pkg/frontend/cluster.go#L799-L820) and [operation completion](../../backend/pkg/controllers/cluster/operations/operation_cluster_delete.go#L200-L223) | A direct DELETE or a [subscription cascade](../../frontend/pkg/frontend/helpers.go#L136-L158) saves the cluster’s explicit billing ID on its DELETE operation. After cluster removal, the monitor records that billing cutoff as the linked operation’s successful transition time. On an unlinked attempt, the [shared helper](../../backend/pkg/utils/operationutils/utils.go#L708-L765) samples the clock before cleanup. It persists the selected time after cleanup succeeds. |

For a successfully provisioned, linked cluster, poll the accepted direct DELETE operation until it succeeds. The [status response](../../arohcp-cosmos-client/storage/cosmosstorageutils/types_operation.go#L95-L109) then exposes the stored billing cutoff as `endTime`. Pending operations omit `endTime`. Failed or canceled operations report their own terminal transition time. The interval starts at the billing record’s creation time. [Frontend admission](../../frontend/pkg/frontend/cluster.go#L926-L945) supplies `systemData.createdAt`. If the stored SystemData exists but CreatedAt is nil, billing uses its clock. It rejects a zero result. The emitter rounds usage quantities. The emitter owns processing watermarks. [Billing creation](../../backend/pkg/controllers/billing/create_billing_doc.go#L144-L152) · [Customer-visible hosting lifetime](../hosting-billing-lifetime.md)

### Node pool create

[Full PNG](diagrams/controller-flows/nodepool-create.png) · [Graphviz source](diagrams/controller-flows/nodepool-create.dot)

![Node pool create controller digraph](diagrams/controller-flows/nodepool-create.png)

[Frontend create admission](../../frontend/pkg/frontend/node_pool.go#L227-L264) prefetches the parent SPC. For a supplied version the [skew validator](../../internal/validation/validators.go#L910-L930) needs its lowest and highest active control-plane versions. The [create path](../../internal/admission/admit_nodepool.go#L477-L509) has no existing SPNP or active pool versions. Parent-cluster and target-existence reads remain live. The live parent's Cluster Service ID must already be non-nil before frontend admission, unlike external-auth create; a missing ID or missing SPC fails with an internal error before the resource/operation transaction. Admission does not create provider state. The [reader](../../backend/pkg/controllers/nodepool/readdesires/create_nodepool_scoped_read_desires_controller.go#L106) requires a cached nondeleting pool with a nonempty CS ID, from which it derives the cluster ID. The cached parent supplies the DNS prefix and its provider supplies observed placement for the per-management-cluster storage client.

When admission stores a Marketplace image, the [create builder](../../internal/ocm/convert.go#L712-L752)
includes the four components in the Azure node-pool image on a new CS POST.
The POST also carries an explicit empty labels object when the stored pool has no labels.
Adoption skips the POST. The create operation’s status checks do not read the VM image. [Serialized create payload](../../internal/ocm/convert_test.go#L632-L648)

[Node-pool creation](../../backend/pkg/controllers/nodepool/creation/node_pool_cluster_service_create_controller.go) returns an error for rate-limited retry if the cached parent Cluster Service ID is nil or empty. With a nonempty ID it looks up the deterministic pool HREF. A successful adapter read adopts it. A typed 404 from either the pool or its linked version leads to a POST attempt. The adapter also resolves the version after POST, so a link-read error can leave a created pool without its HREF recorded in Cosmos. After adapter success a separate Cosmos Replace records the locally constructed HREF. [Linked version read](../../internal/ocm/client.go#L183-L202) · [Adoption, POST and HREF write](../../backend/pkg/controllers/nodepool/creation/node_pool_cluster_service_create_controller.go#L133-L163) · [404 handling](../../backend/pkg/controllers/nodepool/creation/node_pool_cluster_service_create_controller.go#L172-L181) The POST response does not supply the stored ID. An ETag conflict allows the next pass to adopt the existing pool. POST proceeds independently of the service-provider desired version and validation. [Create-operation completion](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_create.go) requires **all applicable sources**: Cluster Service node-pool status, observed Kubernetes labels/taints/scaling/health (health skipped for fixed zero replicas), and the opt-in disk-encryption-set permission check. The [status reader](../../internal/ocm/client.go#L438-L452) calls the pool status endpoint. The [parent manifest poll](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L182-L217) uses the parent CS ID and observed management cluster for both create and update. The [create mirror check](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_create_checks.go#L93-L121) can evaluate retained ReadDesire content independently of the live CS read. The [permission calculator](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_create_checks.go) waits for an applicable condition, contributes failure only after the operation and its False/Unknown condition are both at least 30 minutes old. The overall deadline remains independent. The [premium OS disk validation](#node-pool-premium-os-disk-validation) contributes to user-facing requirements status independently of these completion checks.

The permission validator reads the subscription live. A failed GET stops that reconcile before
it calls CheckAccessV2. The create monitor independently checks the cached subscription
and pool before reading the permission condition. A subscription cache miss makes this
check inapplicable even if an older failure remains on the provider. Other cache errors
are observation errors. [Validation inputs](../../backend/pkg/controllers/nodepool/validation/nodepool_validation_controller.go#L173-L190) · [CheckAccessV2 calls](../../backend/pkg/utils/validationutils/nodepool_disk_encryption_set_permissions_validation.go#L102-L120) · [Monitor applicability](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_create_checks.go#L137-L175)

`OperationNodePoolCreate` checks the mirrored HyperShift NodePool. For a positive replica
count or an autoscaling pool, it requires `AllNodesHealthy=True` and `AllMachinesReady=True`.
The production Resource Health E2E spec lists `brazilsouth` as lacking the reporting
function app and skips that region before assigning pooled identities or creating a resource group.
Rollout gating excludes this spec. In eligible runs it waits for ARM node-pool
creation to finish, then waits until exactly one guest Node belonging to the pool
is both Ready and schedulable. It records the time of that observation, then polls
Azure Resource Health using the **cluster** ARM ID and requires `Available` with
a nonnil `ReportedTime` strictly later than the recorded time. These are post-create test assertions. The operation’s status
calculators do not query Azure Resource Health.
[Mirrored health conditions](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_create_state_calculation.go#L113-L138) ·
[Status calculators](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_create.go#L110-L118) ·
[Rollout exclusion](../../test/cmd/aro-hcp-tests/suites.go#L40-L54) ·
[Spec labels, production guard and region check](../../test/e2e/cluster_resource_health.go#L60-L105) ·
[Guest Node count](../../test/util/verifiers/nodes.go#L243-L272) ·
[Readiness observation and cluster ARM ID](../../test/e2e/cluster_resource_health.go#L182-L206) ·
[Resource Health freshness assertion](../../test/e2e/cluster_resource_health.go#L247-L261)

A second post-create spec uses the same production, region and rollout gates.
It first expects an `Available` report for the cluster ARM ID with a `ReportedTime`
later than the test’s observation of one Ready, schedulable worker. In the
stopped-VM scenario, it expects that Node’s `Ready` condition to be present and
either `False` or `Unknown`. For the same cluster ARM ID, it expects
`Unavailable` or `Degraded` with a nonnil `ReportedTime` strictly later than
the timestamp the test records at the start of the VM stop request.
[Spec gates](../../test/e2e/cluster_resource_health_unavailable.go#L59-L90) ·
[Readiness observation and cluster ARM ID](../../test/e2e/cluster_resource_health_unavailable.go#L181-L194) ·
[Initial availability](../../test/e2e/cluster_resource_health_unavailable.go#L225-L235) ·
[Freshness baseline](../../test/e2e/cluster_resource_health_unavailable.go#L277) ·
[Node condition](../../test/e2e/cluster_resource_health_unavailable.go#L305-L311) ·
[Resource Health assertion](../../test/e2e/cluster_resource_health_unavailable.go#L342-L355)

[NodePoolVersion](../../backend/pkg/controllers/nodepool/version/nodepool_version_controller.go#L120-L141) reads the requested version from the pool, the resolved desired version from its provider, and active control-plane versions from the parent provider. The [skew check](../../backend/pkg/controllers/nodepool/version/nodepool_version_controller.go#L292) also reads observed pool versions. The [active-version reducer](../../backend/pkg/controllers/nodepool/version/nodepool_active_version_controller.go#L195-L222) derives the ordered list from mirrored node versions. The [provider and customer writes](../../backend/pkg/controllers/nodepool/version/nodepool_active_version_controller.go#L137-L184) persist it separately. This feeds version assignment and upgrade decisions independently of create completion.

The [requirements aggregator](../../backend/pkg/controllers/nodepool/status/nodepool_requirements_valid_aggregator.go#L84-L125) folds all stored provider validations into the node pool’s customer-visible `RequirementsValid` condition. The [disk encryption set resource check](#nodepoolvalidationazurenodepooldiskencryptionsetvalidation) feeds that aggregate for every configured set. Before reading the permissions condition, the [create poller](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_create_checks.go#L137-L176) checks the cached subscription feature, opt-in tag and encryption-set ID. An applicable pool waits for a missing condition. After opt-out the poller ignores a retained failure, even before the validator removes it. [Permissions validator](#nodepoolvalidationazurenodepooldiskencryptionsetpermissionsvalidation)

### Node pool premium OS disk validation

[Full PNG](diagrams/controller-flows/nodepool-premium-os-disk.png) · [Graphviz source](diagrams/controller-flows/nodepool-premium-os-disk.dot)

![Premium OS disk capability and node-pool requirements status](diagrams/controller-flows/nodepool-premium-os-disk.png)

A key processed during cooldown schedules another pass one second after expiry and returns before live reads. After reconciling the provider condition, all four outcomes set a jittered cooldown. Failed and Unknown also schedule a retry one second after expiry. A provider-write ETag conflict returns before either scheduling step and relies on the provider informer to enqueue the key again. [Cooldown check](../../backend/pkg/controllers/nodepool/validation/nodepool_validation_controller.go#L140-L150) · [Provider write and retry scheduling](../../backend/pkg/controllers/nodepool/validation/nodepool_validation_controller.go#L213-L249) · [Cooldown durations](../../backend/pkg/utils/validationutils/validation_result.go#L27-L32)

The [validator](../../backend/pkg/utils/validationutils/azure_nodepool_premium_os_disk_validation.go#L43) selects by effective storage account type, including the [default for an empty field](../../arohcp-cosmos-client/api/coreapi/types_nodepool.go#L262-L268). The [wrapper](../../backend/pkg/controllers/nodepool/validation/nodepool_validation_controller.go#L138) reconciles its named condition even without an active operation. The [aggregator](../../backend/pkg/utils/statusutils/requirements_valid.go#L53) reports `False/Degraded` for any stored non-True condition and `True/Valid` when all recorded conditions are True or the list is empty. An error reading the Subscription ends the pass before validation. A missing tenant on a retrieved Subscription yields Unknown for a premium disk. Each Unknown from this validator requests error reporting. After condition handling, the wrapper schedules the cooldown retry and returns an error even if suppression retained the previous provider condition. The workqueue also rate-limits the failed key. If that retry runs during cooldown, the clean early return can clear child `Degraded` without another SKU lookup or provider validation update. [Unknown outcomes](../../backend/pkg/utils/validationutils/azure_nodepool_premium_os_disk_validation.go#L52-L80) · [Workqueue error handling](../../internal/controllerutils/generic_watching_controller.go#L185-L192) The [node-pool watcher](../../backend/pkg/utils/controllerutils/nodepool_watching_controller.go#L132-L151) reports the result on its [child Controller](../../backend/pkg/utils/controllerutils/util.go#L357-L381). [NodePoolDegradedAggregator](../../backend/pkg/controllers/nodepool/status/nodepool_degraded_aggregator.go#L159-L182) folds child health into `NodePool.Status.Conditions[Degraded]` after its inertia period. A cached NodePool NotFound ends the watcher pass before validation or a child status write. If the pool exists but the cached provider singleton is missing, the syncer returns nil before validation and the watcher still reconciles the child condition to `Degraded=False`. When the [SKU lookup](../../backend/pkg/azure/cachedreader/virtual_machine_resource_skus_cached_reader.go#L185-L195) finds no matching VM size, the validator returns Unknown. A matching SKU with a [reported PremiumIO value](../../backend/pkg/utils/validationutils/resource_sku_capabilities.go#L119-L125) other than case-insensitive True yields a failed validation and a successful reconcile.

The June and September 2026 previews and both stable APIs expose `UserFacingConditions`. Among validations, the [create monitor](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_create_checks.go#L137-L161) checks only the applicable disk-encryption-set permission condition, alongside its separate CS and mirrored NodePool checks. The [update monitor](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_update.go) evaluates version, Cluster Service and mirrored NodePool state. The [delete monitor](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_delete.go#L125-L177) checks resource disappearance or, while the pool exists, operation ownership, deadline and deletion progress. None of these monitors reads the premium condition.

### Node pool update

[Full PNG](diagrams/controller-flows/nodepool-update.png) · [Graphviz source](diagrams/controller-flows/nodepool-update.dot)

![Node pool update controller digraph](diagrams/controller-flows/nodepool-update.png)

The backend publishes a pool-scoped ReadDesire for the Kubernetes NodePool. Its target uses the parent DNS prefix and lowercased pool name. The read manager starts a watcher for that target. The update poller can evaluate content already stored by the watcher while manifest reconciliation proceeds independently. [Target and read publication](../../backend/pkg/controllers/nodepool/readdesires/create_nodepool_scoped_read_desires_controller.go#L106-L184) · [Reader lifecycle](../../kube-applier/pkg/controllers/read_desire_manager/controller.go#L287-L340) · [Mirrored NodePool check](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_update_checks.go#L218-L260)

[Frontend update admission](../../frontend/pkg/frontend/node_pool.go) requires cached SPC and SPNP state; parent-cluster and target-node-pool reads remain live. Missing required provider state fails with an internal error, without a live fallback or provider creation, before the resource/operation transaction. PUT and PATCH preserve the stored image selection even when tags change. The [drift comparison](../../internal/ocm/node_pool_update_dispatch_config.go#L118-L125) omits the VM image. The [PATCH dispatcher](../../backend/pkg/controllers/nodepool/update/node_pool_cluster_service_update_dispatch_controller.go#L198-L203) calls the [builder in update mode](../../backend/pkg/controllers/nodepool/update/node_pool_cluster_service_update_dispatch_controller.go#L249-L252), which omits the [create-only image fields](../../internal/ocm/convert.go#L712-L756).

For a changed version ID, [admission](../../internal/admission/admit_nodepool.go#L477-L509) skips the skew check when the target matches the provider's desired version. Otherwise the [shared validator](../../internal/validation/validators.go#L910-L930) accepts a target already active in the pool even when both control-plane extrema are unknown. Any other target requires both bounds. [Unknown-bound test cases](../../internal/validation/validators_test.go#L267-L302)

During backend resolution, [NodePoolVersion](../../backend/pkg/controllers/nodepool/version/nodepool_version_controller.go#L283-L304) also checks that the exact release exists in Cincinnati.

The dispatcher defers to the next sync when `UpdateNodePool` returns a typed HTTP 400 whose reason matches either the parent-cluster or node-pool state check. Other errors propagate. Cluster Service may already have accepted the PATCH when the adapter discovers a missing response body or fails to resolve the linked version. On the next eligible sync, the dispatcher GETs the current pool and sends another PATCH only if the configuration still differs. [Live comparison](../../backend/pkg/controllers/nodepool/update/node_pool_cluster_service_update_dispatch_controller.go#L155-L175) · [Update adapter](../../internal/ocm/client.go#L474-L491) · [Linked version lookup](../../internal/ocm/client.go#L183-L202) · [Response handling](../../backend/pkg/controllers/nodepool/update/node_pool_cluster_service_update_dispatch_controller.go#L201-L242) · [Deferred and error cases](../../backend/pkg/controllers/nodepool/update/node_pool_cluster_service_update_dispatch_controller_test.go#L142-L197)

When the last customer label is removed, the dispatcher sends `"labels": {}` if CS still reports labels. An already unlabeled CS pool needs no label change. [Comparison cases](../../internal/ocm/node_pool_update_dispatch_config_test.go#L32-L53) · [PATCH payload test](../../internal/ocm/convert_test.go#L632-L648)

The dispatcher requires a nondeleting pool with a nonempty CS ID in cache and in the live document. On resync it compares the current CS configuration with the desired projection and PATCHes drift, subject to the one-minute per-key cooldown. Version policy dispatch independently requires a cached nondeleting pool with a nonempty CS ID, a resolved desired version and a nonempty provider active-version list. A matching first active version or matching newest CS policy suppresses the policy POST. [Configuration dispatch](../../backend/pkg/controllers/nodepool/update/node_pool_cluster_service_update_dispatch_controller.go#L107) · [Upgrade dispatch](../../backend/pkg/controllers/nodepool/version/trigger_node_pool_upgrade_controller.go#L112)

[Update completion](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_update.go) requires **all four observations** to succeed: version resolution, Cluster Service status, Cluster Service configuration and mirrored Kubernetes NodePool spec/status. The [premium disk condition](#node-pool-premium-os-disk-validation) feeds requirements status independently. Frontend validation rejects changes to the [VM size and OS disk profile](../../internal/validation/validate_nodepools.go#L343-L352) on update. [NodePoolVersion](../../backend/pkg/controllers/nodepool/version/nodepool_version_controller.go) rechecks a changed target against the parent provider’s active control-plane versions and the pool provider’s active versions; [NodePoolActiveVersions](../../backend/pkg/controllers/nodepool/version/nodepool_active_version_controller.go) records both provider and customer-visible observations.

A missing resolved version or failed live Controller GET, including 404, is an observation error. On a mismatch with an existing row, missing `IntentFailed` returns Accepted without starting the timer. `True / VersionUpgradeNotAccepted` fails immediately. Other present values enter the process-local timing branch and fail strictly more than 129 seconds after its first observation for that operation. Both failures report `InvalidRequestContent`. The syncer writes `IntentFailed`; the wrapper separately reports `Degraded`. [Resolution check](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_update_checks.go#L56-L133) · [Condition producer](../../backend/pkg/controllers/nodepool/version/nodepool_version_controller.go#L212-L261) · [Wrapper status](../../backend/pkg/utils/controllerutils/nodepool_watching_controller.go#L123-L154)

The [three CS-dependent checks](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_update_checks.go#L142-L262) need a nonempty CS ID and one successful shared [GetNodePool call](../../internal/ocm/client.go#L421-L435). A linked version requires an [additional HTTP GET](../../internal/ocm/client.go#L187-L200). A typed 404 leaves all three Updating. The [mirror reader](../../backend/pkg/kubeapplierhelpers/nodepools.go#L50-L70) can use retained content after an unsuccessful read. The [HyperShift spec comparison](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_update_state_calculation.go#L134-L166) takes the drain timeout from the customer override, falling back to the stored CS value. Status completion requires replicas plus AllNodesHealthy and AllMachinesReady. Both health checks are skipped for fixed zero replicas.

The Cluster Service deployment passes the worker HAProxy image through `--data-plane-ha-proxy-image` when the chart value is set. The rollout fixture tracks the digest from `clustersService.dataPlaneHAProxyImage` after checking that the rendered argument exists. Its contract identifies `hypershift.openshift.io/haproxy-image` on the NodePool as the override and the HyperShift operator’s `IMAGE_SHARED_INGRESS_HAPROXY` as the fallback. The ARM update monitor reads neither image when deciding completion. [Chart argument](../../cluster-service/deploy/templates/deployment.yaml#L242-L244) · [Operator fallback](../../hypershiftoperator/deploy/templates/installer.job.yaml#L66) · [Override precedence](../../tooling/helmtest/testrunner/node_rollout_config.go#L89-L104) · [Fixture extraction](../../tooling/helmtest/testrunner/node_rollout_config.go#L247-L269) · [ARM update checks](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_update_checks.go)

ARM update completion uses the replica count and applicable health conditions from the mirrored NodePool. The first active version can already match the target while older nodes remain. [Operation status comparison](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_update_state_calculation.go#L170-L229) · [Mixed-version dispatch test](../../backend/pkg/controllers/nodepool/version/trigger_node_pool_upgrade_controller_test.go#L80-L84)

The two-minor upgrade test skips targets `4.22.26`, `4.22.27`, `4.22.28`, and `4.22.29`. For eligible targets it waits for the ARM update, then selects guest Nodes belonging to the pool. It requires at least one Node. Each must be Ready, report the Kubernetes minor mapped to the target OpenShift release, and list an image name absent from the pool’s pre-upgrade image set. A separate ARM GET checks the requested version ID. [Test gate](../../test/e2e/nodepool_version_upgrade.go#L400-L406) · [Upgrade test](../../test/e2e/nodepool_version_upgrade.go#L482-L512) · [Guest verifier](../../test/util/verifiers/nodes.go#L322-L360) · [Version and image checks](../../test/util/verifiers/nodes.go#L506-L548)

### Node pool delete

[Full PNG](diagrams/controller-flows/nodepool-delete.png) · [Graphviz source](diagrams/controller-flows/nodepool-delete.dot)

![Node pool delete controller digraph](diagrams/controller-flows/nodepool-delete.png)

[Explicit frontend DELETE](../../frontend/pkg/frontend/node_pool.go) checks the cached sibling-pool inventory for best-effort last-pool protection before writing deletion intent. Target and operation reads remain live. [Cache lag and concurrent deletes](#admission-caches-and-startup) can still defeat this check; the [cluster delete transaction](../../frontend/pkg/frontend/cluster.go#L838-L855) lists child pools from storage and calls the [transaction helper](../../frontend/pkg/frontend/node_pool.go#L723-L775) for each pool with an unset deletion timestamp, including the last pool. A pool already marked for deletion keeps its existing operation and deadline. The [retry test](../../frontend/pkg/frontend/cluster_delete_test.go#L148-L171) also covers a pool created after the parent operation failed.

The [node-pool dispatcher](../../backend/pkg/controllers/nodepool/deletion/node_pool_cluster_service_delete_dispatch_controller.go#L110-L150) requires `DeletionTimestamp` to be set and `ClusterServiceDeletionTimestamp` to be nil on both the cached and live pool. ApplyDesire cleanup proceeds independently. With a nil or empty pool ID it skips the external DELETE and stamps dispatch after 120s from first observing deletion. An empty nonnil ID remains ineligible for both the clearer and the nil-only cleanup gates. With both timestamps and a nonempty pool ID, the clearer calls `GetNodePool`. A typed 404 from the pool **or its linked version** clears the ID. Other errors retry, and a successful GET leaves the ID in place. [Clearer gates](../../backend/pkg/controllers/nodepool/deletion/node_pool_cluster_service_id_clearer.go#L83) · [GET and Replace](../../backend/pkg/controllers/nodepool/deletion/node_pool_cluster_service_id_clearer.go#L123) · [Adapter](../../internal/ocm/client.go#L421-L435)

[Child cleanup](../../backend/pkg/controllers/nodepool/deletion/node_pool_child_resources_cleanup_controller.go) removes eligible descendants after both deletion timestamps exist and the ID is nil, retaining controller-owned ApplyDesires and ClusterResources-owned ReadDesires. Missing placement or a nil client without an error bypasses its provider-removal desire gate; client-resolution errors block that gate and stop cleanup. Final deletion bypasses only missing placement, waits while the client is nil when placement is known, and returns lookup errors. ClusterResources stops publishing a deleting node pool, while external controllers may still be converging. [OperationNodePoolDelete](../../backend/pkg/controllers/nodepool/operations/operation_node_pool_delete.go) succeeds on document absence, not a fresh Kubernetes inventory, and fails a remaining, matching-owned resource strictly after its persisted delete deadline (50m by default), before the normal CS guards. Document absence wins; cleanup continues after ARM failure.

The single-pool teardown branch is independent of Cluster Service delete dispatch.
Its [reconciliation prerequisites](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L166)
are the cached parent Cluster and ServiceProviderCluster, observed management-cluster
placement, a nonnil parent Cluster Service ID, and a successful nonnil resource
response (fresh or cached). The parent must still be nondeleting. Before examining the pool manifests, ClusterResources must also [resolve the management-cluster client and open cluster-scoped ApplyDesire storage](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L265-L279). A nil client defers the pass. A storage lookup or resource-fetch error returns for retry.
While processing manifests, [ClusterResources](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L330-L353)
omits a deleting or absent node pool. A different node-pool lister error is collected
and also skips that manifest before its desired ID is recorded. The
[stale sweep still runs](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L488-L492)
before the controller returns the collected errors.
[EnsureApplyDesireRemoved](../../backend/pkg/kubeapplierhelpers/desire_deletion.go#L112)
live-reads each selected stale ApplyDesire. On conversion to `Type=Delete`, it clears the apply payload and conditions. For an existing Delete it preserves the conditions and purges the document once
[ApplyDesireController](../../kube-applier/pkg/controllers/apply_desire/controller.go) has recorded `SuccessfullyDeleted=True`. An unconfirmed Delete stays pending. A live ApplyDesire GET
returning NotFound also permits cleanup. In either case it
[deletes any ReadDesire of the same scope and name](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L962-L981)
regardless of its tag, accepting NotFound. The [apply name](../../backend/pkg/controllers/clusterresources/desire_names.go#L37)
is `NodePool`, which the [paired-read filter](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L906-L917)
excludes. The ordinary [NodePool mirror](../../arohcp-cosmos-client/api/kubeapplierapi/resource_names.go#L22)
is `readonlyhypershiftnodepool`. Its [writer's tag](../../backend/pkg/controllers/nodepool/readdesires/create_nodepool_scoped_read_desires_controller.go#L213)
makes it eligible for [child cleanup](../../backend/pkg/controllers/nodepool/deletion/node_pool_child_resources_cleanup_controller.go#L388-L425)
once both timestamps are set, the pool ID is nil and a placement and client are available.
These document removals contribute to the provider's scoped-desire gate and
the final resource's ApplyDesire gate where placement is known. Other ApplyDesire owners must
retire their intents independently; these removals do not replace the independent
deletion-timestamp and nil-ID prerequisites. Whole-cluster deletion
uses the [ordered cluster teardown](#cluster-delete) instead. Dropping a desire
document alone never requests Kubernetes deletion.

### External auth create

[Full PNG](diagrams/controller-flows/externalauth-create.png) · [Graphviz source](diagrams/controller-flows/externalauth-create.dot)

![External auth create controller digraph](diagrams/controller-flows/externalauth-create.png)

[Frontend create](../../frontend/pkg/frontend/external_auth.go) requires an existing
parent and passing validation/conflict checks, but no parent Cluster Service ID.
It atomically stores the resource and an operation with the external-auth ARM ID
in `ExternalID` and an empty `InternalID`.
[Backend creation](../../backend/pkg/controllers/externalauth/creation/external_auth_cluster_service_create_controller.go)
requires a nondeleting child with a nil or empty ID in both cached and live reads,
and returns an error for rate-limited retry if the cached parent lacks a nonempty CS ID. It GETs the deterministic
child HREF and adopts on success. Only a typed CS 404 leads to a POST. After
adoption or POST success it [stores the locally constructed child HREF](../../backend/pkg/controllers/externalauth/creation/external_auth_cluster_service_create_controller.go#L154)
on the resource. The create poller uses that HREF for its Cluster Service GET.

A missing or empty stored HREF or a typed 404 from the poller’s GET yields Provisioning in its sole status check. The poller can report Provisioning while the create deadline is absent or has yet to pass. Strictly after a stored deadline, the same pending result yields Failed with `DeadlineExceeded`. A successful GET satisfies the check even after expiry. Only the create dispatcher issues POST. [Existence check](../../backend/pkg/controllers/externalauth/operations/operation_external_auth_create_checks.go#L38-L56) · [Poller and status write](../../backend/pkg/controllers/externalauth/operations/operation_external_auth_create.go#L157-L175) · [Deadline precedence](../../backend/pkg/utils/operationutils/operation_state.go#L176-L196)

[CreateServiceProviderExternalAuth](#createserviceproviderexternalauth) creates a separate provider singleton, and [OIDC health observation](#externalauthoidcclientsdegradedcontroller) plus the [user-facing aggregator](#externalauthuserfacingdegradedaggregator) independently expose health. Health observation reuses the parent HostedCluster ReadDesire, not an external-auth-scoped read pipeline; these background controllers do not gate the create poller.

### External auth update

[Full PNG](diagrams/controller-flows/externalauth-update.png) · [Graphviz source](diagrams/controller-flows/externalauth-update.dot)

![External auth update controller digraph](diagrams/controller-flows/externalauth-update.png)

The backend publishes a cluster-scoped ReadDesire for the parent HostedCluster. The reader watches that Kubernetes object and writes its observed content to the ReadDesire. Each external auth update under that cluster uses the same parent observation. [Read publication](../../backend/pkg/controllers/cluster/readdesires/create_cluster_scoped_read_desires_controller.go#L132-L205) · [Observation write](../../kube-applier/pkg/controllers/read_desire_kubernetes/controller.go#L304-L356) · [Parent lookup](../../backend/pkg/controllers/externalauth/operations/operation_external_auth_update_checks.go#L81-L108)

[Frontend update](../../frontend/pkg/frontend/external_auth.go#L492-L529) checks
every rule in the decoded PUT or merged PATCH resource and runs admission before creating the transaction. An
accepted update preserves the resource Cluster Service ID and writes an
operation with an empty `InternalID`.
[Claim-validation gate](#putpatch-externalauth-update)

After the one-minute per-key cooldown, the [dispatcher](../../backend/pkg/controllers/externalauth/update/external_auth_cluster_service_update_dispatch_controller.go#L107-L162) checks the cached ExternalAuth and then reads it live. Both must have no deletion timestamp and a nonempty CS ID before it fetches the CS configuration. Equal [canonical projections](../../backend/pkg/controllers/externalauth/update/external_auth_cluster_service_update_dispatch_controller.go#L151-L176) finish the pass. Drift triggers a PATCH and a later resync can repair it. Recognized [PATCH 400 responses](../../backend/pkg/controllers/externalauth/update/external_auth_cluster_service_update_dispatch_controller.go#L201-L244) for a non-updatable parent or for console configuration without a ready pool defer to the next sync. The poller locates
the resource using `Operation.ExternalID` and treats missing ID as pending while
still enforcing its persisted deadline. Frontend
acceptance and backend completion therefore have different prerequisites.

[Update completion checks](../../backend/pkg/controllers/externalauth/operations/operation_external_auth_update_state_calculation.go) compare both Cluster Service configuration and the parent HostedCluster spec read through its existing ReadDesire. Authentication status is explicitly not checked. This is stricter than the create poller's existence check, but is still not end-to-end authentication validation.

The external configuration path crosses a service boundary: the local adapter
submits desired external-auth configuration to Cluster Service, while
[ClusterResources](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go)
separately fetches the parent cluster's manifests and writes apply intents.
The diagram does not assert that a successful external-auth API call has already
produced the HostedCluster manifest or made authentication functional. The
HostedCluster read can expose retained last-observed content; the update poller's
configuration comparison is not a fresh-read or rollout-readiness guarantee.

The parent HostedCluster manifest also passes the [release overlay](#hostedcluster-release-images) before kube-applier can deliver updated authentication configuration. The external-auth operation continues to evaluate the observed configuration independently.

### External auth delete

[Full PNG](diagrams/controller-flows/externalauth-delete.png) · [Graphviz source](diagrams/controller-flows/externalauth-delete.dot)

![External auth delete controller digraph](diagrams/controller-flows/externalauth-delete.png)

The [explicit DELETE](../../frontend/pkg/frontend/external_auth.go#L561-L596) returns 204 for an absent external auth. It checks the [child and parent provisioning states](../../frontend/pkg/frontend/helpers.go#L54-L129) before starting its transaction. The [parent cascade](../../frontend/pkg/frontend/cluster.go#L855-L871) calls the [same child helper](../../frontend/pkg/frontend/external_auth.go#L599-L650) directly for each live-listed external auth without a deletion timestamp. These operations and child replacements join the parent transaction. A previously marked child keeps its operation and deadline.

The [delete dispatcher](../../backend/pkg/controllers/externalauth/deletion/external_auth_cluster_service_delete_dispatch_controller.go#L102-L142) requires `DeletionTimestamp` to be set and `ClusterServiceDeletionTimestamp` to be nil on both the cached and live external auth. [ID clearing](../../backend/pkg/controllers/externalauth/deletion/external_auth_cluster_service_id_clearer.go), child cleanup and document deletion are separate reconciliations. [Operation completion](../../backend/pkg/controllers/externalauth/operations/operation_external_auth_delete.go) observes the document disappearing. The delete poller does not read the parent HostedCluster OIDC configuration or test authentication.

With a nil or empty CS ID, the dispatcher skips the external DELETE and stamps dispatch after 120s from its first observation of deletion. With a nonempty ID, a 404 has the same grace period. A successful DELETE or the recognized parent-uninstalling response can stamp dispatch immediately. [Child cleanup](../../backend/pkg/controllers/externalauth/deletion/external_auth_child_resources_cleanup_controller.go#L72) and [final deletion](../../backend/pkg/controllers/externalauth/deletion/external_auth_deletion_controller.go#L97) require both timestamps and a **nil** ID, not merely an empty ID string; an empty nonnil ID is not normalized by these controllers. Cleanup deletes the provider singleton but excludes Controller status documents, which also do not block final deletion. CS errors can fail the operation while asynchronous cleanup continues; the diagram separates that outcome from successful absence observation.

With a recorded management cluster, final deletion also needs an available kube-applier client and empty live lists of this external auth’s ApplyDesires and ReadDesires. An absent cached parent provider or nil placement skips that check. A union removal event or the one-minute external-auth resync rechecks the gate. Child cleanup removes Resources descendants. Kube-applier reports desire status. If owner-specific cleanup leaves a valid scoped desire behind, the orphan sweep retains it while its external-auth parent appears in the Resources snapshot. That row can keep the parent in Resources even after the ARM delete operation fails at its deadline. [Orphan predicate](../../backend/pkg/controllers/mismatch/delete_orphaned_cosmos.go#L257-L274) · [Delete monitor](../../backend/pkg/controllers/externalauth/operations/operation_external_auth_delete.go#L124-L155) · [Cross-container gate](../../backend/pkg/controllers/externalauth/deletion/external_auth_deletion_controller.go#L195-L259) · [Desire ownership and cleanup](#kube-applier-and-shared-informer-management)

### ACM uninstall lifecycle

![Guarded management-cluster ACM cleanup](diagrams/controller-flows/acm-uninstall.png)
[Full PNG](diagrams/controller-flows/acm-uninstall.png) · [DOT source](diagrams/controller-flows/acm-uninstall.dot)

| Edge evidence | Contract |
|---|---|
| [Startup](../../mgmt-agent/cmd/options.go) · [worker and reconcile](../../mgmt-agent/pkg/controller/acmuninstall/controller.go) | Leader-elected singleton; prerequisites latch only after all pass. Pending work retries at 30s, errors are rate-limited, successful cleanup rechecks deletion stages at 15m. |
| [Ownership cleanup](../../mgmt-agent/pkg/controller/acmuninstall/ownership_cleanup_controller.go) | Independent one-time inventory enqueues named AppliedManifestWork-owned candidates. Per object, set nondeleting ManifestWork Orphan policy, clear finalizers on deleting AppliedManifestWorks, then remove those named owner references. Each modifying step waits for another verification pass; other OCM owners can still block uninstall. |
| [Independent namespace worker](../../mgmt-agent/pkg/controller/acmuninstall/orphaned_klusterlet_namespace_controller.go) · [Namespace admission policy](../../mgmt-agent/deploy/templates/namespace-delete-policy.yaml) | Namespace events drive a separate queue. Before deleting a matching namespace or clearing policy finalizers, the worker must find neither a HostedCluster nor a HostedControlPlane. The [list helper](../../mgmt-agent/pkg/controller/acmuninstall/ownership_cleanup_controller.go#L613-L622) treats [NotFound and NoMatch](../../mgmt-agent/pkg/controller/acmuninstall/controller.go#L491-L493) as empty for each resource type. Clearing finalizers on a stuck ConfigurationPolicy can let Kubernetes finish deleting that instance and its CRD. The uninstall worker’s final check waits for that CRD along with the other OCM CRDs. ARM deletion has its own completion checks. [Policy resource type](../../mgmt-agent/pkg/controller/acmuninstall/orphaned_klusterlet_namespace_controller.go#L60-L62) · [Instance finalizers](../../vendor/k8s.io/apimachinery/pkg/apis/meta/v1/types.go#L217-L220) · [CRD instance cleanup](../../vendor/k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1/types.go#L393-L395) · [Uninstall check](../../mgmt-agent/pkg/controller/acmuninstall/controller.go#L448-L488) |
| [Ownership gates](../../mgmt-agent/pkg/controller/acmuninstall/ownership_gates.go) | PodNetworks, PodNetworkInstances and selected HostedCluster resources must lack ACM owners; the controller observes but does not remove those owner references. |
| [ManagedCluster drain](../../mgmt-agent/pkg/controller/acmuninstall/controller.go) · [barrier test](../../mgmt-agent/pkg/controller/acmuninstall/controller_test.go) · [RBAC](../../mgmt-agent/deploy/templates/clusterrole.yaml) | After ownership/annotation prerequisites latch, list/delete non-local ManagedClusters before requesting MCE deletion. Keep `local-cluster` for MCE removal; preserve finalizers and do not repeat deletes for terminating registrations. Any remaining non-local entry blocks MCE deletion; missing API counts as empty. This ordering does not establish that external ACM cleanup controllers are healthy. |
| [Ordered mutations](../../mgmt-agent/pkg/controller/acmuninstall/controller.go) | Only after that drain, delete MCE, its namespace, AppliedManifestWorks and OCM CRDs in sequence. Clear finalizers only on AppliedManifestWorks; wait for observed absence at each stage. No individual ARM lifecycle depends on this background migration. |

## 4. Shared Fields and Ownership

### Data-plane federation ownership

| Provider field / external state | Writers, readers and contract |
|---|---|
| `Status.ManagedIdentitiesWithDataPlaneWorkloadsOIDCFederation` | [Intent](#dataplaneworkloadidentityoidcfederationintentcontroller) creates/retires assignments keyed by lowercase identity ARM ID plus operator; [executor](#dataplaneworkloadidentityoidcfederationcontroller) records external progress and removes completed deconfigurations. The [serialized key and fields](../../arohcp-cosmos-client/api/coreapi/types_serviceprovider_cluster.go#L416) belong to Resources storage. |
| `TargetIdentity.{ClientID,PrincipalID,TenantID}` / `DeconfigureTimestamp` | Intent derives the tuple from ARM-resolved metadata, cancels retirement when desired again, stamps removed assignments, and clears tracking on identity replacement. The identity's tenant is not necessarily the issuer's cluster subscription tenant. |
| `EnsuredIdentity` | Intent clears the stamp on identity replacement. The executor clears it before Azure calls if the staged pending set is nonempty, and stamps the target after ensuring every desired credential even if an obsolete delete failed. CS-create and ARM-create require equality with TargetIdentity and nil deconfigure timestamp. Failed rechecks of confirmed credentials may retain the stamp. |
| `PendingAzureResources` / `AzureResources` | Executor persists pending before Azure writes, records confirmed IDs and cleanup progress; intent clears both for identity replacement. JSON names are `pendingFederatedIdentityCredentials` / `federatedIdentityCredentials`. Child cleanup requires both lists empty across assignments, not live Azure proof. |
| `Spec.EarliestRecheckTimesByController[DataPlaneWorkloadIdentityOIDCFederationController]` | Executor writes a jittered 1–1.5h recheck after an error-free Azure-idle pass, removes it when its own pass drains the map, and bypasses cooldown for new/unensured/obsolete work. Live-cluster 24h retirement grace is evaluated separately on 1m resyncs. |
| Azure federated identity credential children | Executor directly reconciles issuer/subject/audience, deletes stale credentials and drains retired assignments. Intent, frontend and completion observers do not issue these Azure writes. CS teardown can overlap. Drained provider tracking describes reconciliation progress, independently of live Azure inventory. |

The important distinction is requested state versus externally confirmed state.
The API normally owns customer configuration; controllers fill runtime observations
and operation state. Writers commonly copy the fetched document and use ETags to
preserve unrelated fields. This is not an atomic ownership fence: individual
controllers differ in cache/live rechecks, conflict handling and cross-document
write ordering, as described in their contracts.

### ARM resource and operation fields

The [deadline ownership table](#operation-deadlines-and-ownership) enumerates the
cluster, node-pool and external-auth create/update/delete deadline fields, the
node-pool deletion-duration override, frontend/cascade writers and monitoring
consumers. These are persisted intent and monitoring bounds, not resource-existence
observations.

| Field / object | Writers and downstream meaning |
|---|---|
| Response-only `OperatorIdentityRoleSet`: `ID`, `Name`, `Type`, `Properties.ControlPlaneOperators`, `Properties.DataPlaneOperators` | [Frontend discovery](#operator-identity-role-set-discovery) assembles IDs and version-filtered operators (`Name`, `Required`, `RoleDefinitions[].Name/ResourceID`) from CS catalog availability and startup configuration. No persisted field owner or create/update/delete lifecycle is introduced; the response does not establish Azure identity/assignment existence. |
| Fleet `Stamp.Status.Conditions[Approved]` / management-cluster `Spec.SchedulingPolicy` | [Admin actions](#other-admin-writes-and-external-actions) write approval and scheduling intent; Fleet registration and placement consume it. These writes do not provision AKS resources. |
| Service-provider cluster `Spec.DesiredHostedClusterControlPlaneSize` / `Status.DesiredHostedClusterControlPlaneSize` | Admin writes or clears the desired SRE override; [ClusterClusterServiceUpdateDispatch](#clusterclusterserviceupdatedispatch) applies effective configuration, and [DesiredControlPlaneSize](#desiredcontrolplanesize) records Cluster Service confirmation. |
| Cluster `CustomerProperties.API.AuthorizedCIDRs` | Frontend PUT/PATCH writes the validated customer networks. Cluster Service create and update dispatch project them into the API access policy. OperationClusterUpdate compares the desired policy with Cluster Service and the mirrored HostedCluster. [Request validation](#cluster-api-authorized-cidrs) · [Payload projection](../../internal/ocm/cluster_update_dispatch_config.go#L548-L563) · [Completion checks](#operationclusterupdate) |
| Cluster `CustomerProperties`; node-pool/external-auth `Properties` | Frontend create/update writes customer intent. [Create admission](../../internal/admission/admit_cluster.go#L102-L108) defaults an empty DNS prefix to `cluster`. [DNS allocation](../../backend/pkg/controllers/cluster/dns/allocation.go#L83-L93) can supply that default when confirming an owned claim. For a cluster with a CS ID and an empty prefix, [ClusterBaseDomainPrefixSync](#clusterbasedomainprefixsync) copies the live CS domain prefix. Dispatch/version controllers react to relevant differences. |
| Provider `Status.MockFirstPartyApplicationRoleAssignmentsOverManagedResourceGroup` | [Intent](#mockfparoleassignmentsintent) owns membership, case-preserved principal/role and retirement stamps; [publisher](#mockfparoleassignments) reserves immutable per-key IDs before creating desire intent. Actual Azure grants are observed through the executor, not this map alone. |
| `DeploymentStackDesire.Spec` / `.Status` | [Publisher](#mockfparoleassignments) owns spec and identity; [executor](#azuredeploymentstackdesires) owns observed hash/time, typed stack/error and conditions. Whole-spec hashes distinguish current observations; ETags prevent stale observation overwrites. [Cleanup](#clusterchildresourcescleanupcontroller), [migration](#cosmosmigration) and [orphan sweeper](#deleteorphanedcosmosresources-1) can retire/reserialize its Cosmos document without mutating Azure. |
| Cluster `ServiceProviderProperties.ProvisioningState`; node-pool/external-auth `Properties.ProvisioningState` | Frontend marks Accepted/Deleting; the matching operation controller writes progress/terminal state. This is ARM request state, not a complete inventory of external resources. |
| `ServiceProviderProperties.ActiveOperationID` | Frontend sets the new operation reference. Create/update pollers compare it with the cached operation ID; the shared persistence helper separately rechecks the live resource before updating its state and clearing the reference on terminal completion. A live mismatch or missing resource skips the resource write, not necessarily the Operation write. |
| External-auth create/update `Operation.ExternalID` / `InternalID` | Frontend writes the ARM resource ID / empty ID, even for a resource with an existing Cluster Service ID. Pollers use `ExternalID` to look up the resource and its backend-owned `ServiceProviderProperties.ClusterServiceID`. The operation does not copy or clear the resource's ID. |
| Cluster/node-pool `ServiceProviderProperties.UpdateOperationCompletionDeadline` | Frontend PUT/PATCH admission resets this to now + 90m for each update. With `ExperimentalReleaseFeatures`, the resource-specific `aro-hcp.experimental.cluster.max-update-duration` or `aro-hcp.experimental.nodepool.max-update-duration` tag overrides it (Go duration, minimum 1m). The matching update operation controller consumes it and reports pending reasons on timeout. |
| `Operation.Status`, `Error`, `LastTransitionTime`, `NotificationURI` | Frontend initializes/cancels requests; operation controllers update status through the shared helper, which retains an existing error when the new error is nil. Notification POST follows persistence; clearing its URI is a separate read/Replace, so notification failure does not roll back status and successful delivery is not exactly once. |
| `ServiceProviderProperties.DeletionTimestamp` | Frontend stamps deletion intent; dispatch, cleanup and final deletion controllers consume it. Deletion timestamp alone does not mean external resources are gone. |
| Cluster `PendingClusterServiceID` / `ClusterServiceID` | [Pending ID assignment](#clusterpendingclusterserviceidassign) reserves the ID. [Cluster creation](#clusterclusterservicecreate) confirms the external ID and clears pending. During teardown, [delete dispatch](#clusterclusterservicedeletedispatch) can instead promote pending to confirmed before issuing DELETE; that promotion is not external-existence proof. The [ID clearer](#clusterdeletionclusterserviceidclearer) clears confirmed ID after a typed Cluster Service 404. Node-pool/external-auth create and clear controllers share their confirmed-ID fields; the node-pool clearer also treats a linked-version GET 404 as absence. |
| `ClusterServiceDeletionTimestamp` | Each delete dispatcher stamps completion of dispatch/creation-race handling; cleanup also requires the confirmed ID cleared. It is not a timestamp of all Azure/Kubernetes deletion. |
| Cluster `ClusterUID`, `BillingDocumentCosmosID`; Billing document `DeletionTime` | [Frontend cluster admission](../../internal/admission/admit_cluster.go) generates the immutable UID on CREATE; UPDATE does not backfill an absent UID. [CreateBillingDoc](#createbillingdoc) creates billing and links it. [ClusterDeletionController](#clusterdeletioncontroller) and [OrphanedBillingCleanup](#orphanedbillingcleanup) mark billing deleted. |
| `Operation.BillingDocumentID` and `Operation.LastTransitionTime` | Both [cluster DELETE](#delete-cluster) and the [deleted-subscription cascade](#put-subscription) snapshot the cluster’s billing ID on the new cluster operation in Resources. After cluster removal, [OperationClusterDelete](#operationclusterdelete) uses the matching Billing record’s cutoff for linked success. The stored time feeds [lifecycle counts and duration](#operationlifecyclemetrics), [phase metrics](#operationphasemetrics) and any authorized status response. Terminal notification requires a callback and a nonempty URI. Cascade operations have no notification URI. |
| Cluster `ServiceProviderProperties.API.URL`, `.Console.URL`, `.DNS.BaseDomain`, `.Platform.IssuerURL` | [ClusterPropertiesSync](#clusterpropertiessync) writes observed URLs. ClusterDNSAllocation publishes claimed names before CS POST; ClusterDNSBackfill fills missing legacy names and verifies them. Frontend clears supplied read-only values on create; updates preserve stored values. |
| Fleet DNSClaim; ServiceProviderCluster `Spec.DesiredDNSBaseDomain` | ClusterDNSAllocation persists intent and creates an exclusive parent-zone/slug claim with ClusterUUID equal to ARO ClusterUID. ClusterDNSBackfill establishes legacy claims. DNSClaimCleanup records DeletionTimestamp after live-confirmed owner disappearance, retains names seven days, then conditionally soft-deletes. |
| Cluster `Identity.UserAssignedIdentities` | Frontend supplies identity intent without create-body client/principal IDs; [ClusterIdentitySync](#clusteridentitysync) fills resolved identity fields or clears stale values when the provider has no matching identity. Updates preserve stored resolved values. Azure identities themselves are not created by that syncer. |
| Cluster/node-pool `Status.ActiveVersions` | [ControlPlaneActiveVersions](#controlplaneactiveversions) writes distinct major.minor cluster versions; [NodePoolActiveVersions](#nodepoolactiveversions) writes full node-pool versions. Both stable APIs return these stored observations through `properties.status.activeVersions`; customer configuration remains separately owned. |
| ARM Degraded / RequirementsValid conditions | Resource-specific aggregators combine Controller and applicable desire conditions for internal Degraded, or service-provider validation conditions for user-facing RequirementsValid. A validation failure and a reconcile error are separate signals; aggregation does not itself complete an ARM operation. |

### Service-provider state, fleet and external observations

| Field / object | Writers and downstream meaning |
|---|---|
| NodePool `ServiceProviderProperties.MarketplaceImage` | [Frontend create admission](#put-nodepool-create) writes the optional image once. [CS creation](#nodepoolclusterservicecreate) consumes it for a new pool. [Update dispatch](#nodepoolclusterserviceupdatedispatch) omits the image from its PATCH projection. |
| `ServiceProviderNodePool.Status.Validations[AzureNodePoolPremiumOSDiskValidation]` | The [premium OS disk validator](#nodepoolvalidationazurenodepoolpremiumosdiskvalidation) owns this condition. The node-pool requirements aggregator projects recorded failures and unknowns onto `NodePool.Status.UserFacingConditions[RequirementsValid]`. |
| `ServiceProviderNodePool.Status.Validations[AzureNodePoolEncryptionAtHostValidation]` / `[AzureNodePoolDiskEncryptionSetValidation]` / `[AzureNodePoolDiskEncryptionSetPermissionsValidation]` | The three named validation controllers write or remove their own conditions through the shared wrapper. RequirementsValid aggregates all three; only the applicable permission condition is consumed by OperationNodePoolCreate with a 30-minute grace. CS and Kubernetes convergence require their own observations. |
| Billing `/managedResourceGroup` | CreateBillingDoc initializes the configured managed-group ARM ID; ReconcileBillingManagedResourceGroup repairs only active, UID-linked records and can clear stale metadata when configuration is absent. Neither mutates Azure or overwrites billing watermarks. |
| Billing `/orphanedSince` and `/deletionTime` | OrphanedBillingCleanup persists/clears candidate time and records confirmation-time cutoff after a 24h grace period. ClusterDeletionController independently records cutoffs before deleting a cluster. Server-side absent/null deletionTime predicates preserve an existing cutoff across races; the linked cluster DELETE reads this same cutoff for its successful `endTime`. |
| ConfigurationPolicy `metadata.finalizers` in retiring klusterlet namespaces | [Klusterlet namespace cleanup](#cleanup-orphaned-klusterlet-namespace) clears every finalizer after the namespace deletion step. The controller leaves namespace finalizers to Kubernetes. |
| ACM/MCE objects and OCM CRDs | Management-agent [acm-uninstall](#acm-uninstall) patches the HyperShift operator opt-out annotation, then deletes non-local ManagedClusters while preserving their finalizers and keeping `local-cluster` for MCE. Their observed absence gates MCE deletion. Later stages clear AppliedManifestWork finalizers and wait for ordered cleanup. External finalizers/garbage collection can delay completion; no Cosmos or ARM operation writes. |
| Default-ingress ConfigMap ApplyDesire | [ClusterResources](#clusterresources) suppresses new legacy wiring and retires its legacy ApplyDesires through explicit Delete intents. If a selected cached ApplyDesire is absent on live GET, its paired ReadDesire can be removed immediately. The controller neither authors `data.default-certificate-name` nor reads prior selection. Removed ACM deployment templates do not restore the suppressed desire or configure the guest default reference. |
| Fleet ManagementCluster `Status.KubeApplierCosmosContainerMaxScale` | [Registration CLI](#fleet-registration-writes-and-admin-projection) writes the configured autoscale maximum (RU/s), and admin responses expose it. Storage validation requires positive values on every create/update, including unchanged legacy zero. [Backend storage](#per-controller-and-per-container-ru-budgets) uses it on first limited MC-container budget construction; cached budgets are not refreshed. This is not an Azure throughput mutation. |
| Provider `Spec.ControlPlaneVersion.AcceptedMinorVersion` | [AcceptControlPlaneMinorVersion](#acceptcontrolplaneminorversion) records the accepted customer release line. [Image management](#hostedclusterreleaseimagesmanagement) compares it with the major.minor of the desired exact version before changing release intent. [Active-version history](#controlplaneactiveversions) supplies independent evidence of external progress. |
| Provider `Status.ControlPlaneVersionHistory`, control-plane and HostedCluster namespaces | [ActualHostedCluster](#actualhostedcluster) mirrors version history. [ServiceProviderClusterPropertiesSync](../../backend/pkg/controllers/cluster/properties/serviceprovidercluster_properties_sync.go#L97-L114) stores the observed namespace and derives the control-plane namespace from the HostedCluster namespace and name. [Post-upgrade metrics](#clusterupgradenewalertmetrics) uses history and both namespace fields to attribute cached alert episodes; its only output is monitoring data. |
| Provider `Spec.DesiredHostedCluster` release fields and `hypershift.openshift.io/force-upgrade-to` | [Image management](#hostedclusterreleaseimagesmanagement) owns the base release, resolved channel and optional control-plane override in Resources. Certificate controllers share the provider object. [ClusterResources](#clusterresources) overlays the release fields and any nonempty channel, and derives the annotation on the HostedCluster intent; kube-applier owns delivery. |
| Bound service-account signing-key mapping | Cluster Service supplies the manifest. [ClusterResources](#clusterresources) writes the mapped intent. HyperShift defines `old-key.pub` as an optional previous public key in the referenced Secret. On a live cluster, an owned intent omitted from the wanted set can trigger an explicit Kubernetes Delete of the SecretSync through kube-applier. When enforced for the sync-controller identity, the admission policy requires a same-name SecretSync owner reference on the Secret. Kubernetes garbage collection can then remove the dependent Secret. This path does not observe that removal. Whole-cluster teardown instead drops the signing-key SecretSync and SecretProviderClass intent documents and leaves remaining namespaced objects to namespace cleanup. [HyperShift API](../../vendor/github.com/openshift/hypershift/api/hypershift/v1beta1/hostedcluster_types.go#L724-L734) · [Stale sweep](../../backend/pkg/controllers/clusterresources/cluster_resources_controller.go#L946-L981) · [Explicit deletion](../../backend/pkg/kubeapplierhelpers/desire_deletion.go) · [Owner policy](../../secret-sync-controller/deploy/templates/create_update_secrets_types.yaml#L1-L28) · [Cascade set](../../backend/pkg/controllers/clusterresources/apply_desire_removal_steps.go#L102-L109) · [Intent removal](../../backend/pkg/controllers/clusterresources/apply_desire_removal_steps.go#L198-L204) |
| HostedCluster ApplyDesire `spec.autoscaling.kubeClientQPS` / `kubeClientBurst` | [ClusterResources](#clusterresources) overwrites CS-derived manifest values with 200 / 300, preserving other autoscaling fields; kube-applier applies the resulting intent and HyperShift consumes it. These are not writes to customer API state or proof of autoscaler readiness. |
| External-auth provider and health fields | [CreateServiceProviderExternalAuth](#createserviceproviderexternalauth) creates the `default` provider singleton. [ExternalAuthOIDCClientsDegradedController](#externalauthoidcclientsdegradedcontroller) writes its `Status.Conditions[OIDCClientsDegraded]`; [ExternalAuthOIDCCACertValidityController](#externalauthoidccacertvaliditycontroller) writes `Status.Conditions[OIDCIssuerCACertificateInvalid]`; the [user-facing aggregator](#externalauthuserfacingdegradedaggregator) writes ExternalAuth `Status.UserFacingConditions[Degraded]`. [ExternalAuthDegradedAggregator](#externalauthdegradedaggregator) independently writes internal `Status.Conditions[Degraded]` from Controller status. [Child cleanup](#externalauthchildresourcescleanupcontroller) deletes the provider singleton; neither health field gates create/update operation completion. |
| Service-provider cluster `Spec.ControlPlaneVersion.DesiredVersion` / `DesiredVersionLastTransitionTime` | [Initial assignment](#initialnormalclusterdesiredversion), [minor-version assignment](#minorupgradenormalclusterdesiredversion), [normal rollout](#zstreamprogressivedesiredversionrollout) and [forced assignment](#forcedclusterdesiredversion) write the target and transition time. Initial assignment also backfills a missing/zero time without changing the target. Cluster creation, release-image management, manifest generation and operation completion consume desired state; it is not an observed version. |
| Cluster `ServiceProviderProperties.ExperimentalFeatures.ZStreamUpdatePolicy` | Frontend admission projects the AFEC-gated `aro-hcp.experimental.cluster.z-stream-update-policy` tag; its only valid value is `Immediate`. Removing the tag or AFEC clears the policy. [Forced assignment](#forcedclusterdesiredversion) follows the desired channel's effective z-stream target without progressive gates (a downgrade requires an active channel pin), after pins and exact overrides. |
| Cluster `ServiceProviderProperties.ExperimentalFeatures.BackupScheduleOverride` | Frontend admission projects the AFEC-gated `aro-hcp.experimental.cluster.backup-schedule-override` tag; its only valid value is `Enabled`. Removing the tag or AFEC clears the override. [BackupSchedule](#backupschedule) uses it to lift the deployment-wide `--backup-schedule-state` pause for one cluster so a single test can opt into active backups; it cannot pause a cluster and it never defeats the admin API pause. |
| Cluster `ServiceProviderProperties.ExperimentalFeatures.ControlPlaneAvailability` | [Frontend admission](../../internal/admission/admit_cluster.go) projects the AFEC-gated `aro-hcp.experimental.cluster.single-replica` tag only for UPDATE of persisted `SingleReplica` state; an old tag alone cannot qualify. Missing/empty effective tag opts out; missing AFEC clears experimental state. [Validation](../../internal/validation/validate_cluster.go) separately rejects CREATE; admission rejects new UPDATE opt-ins. [Placement](#placement) reads stored availability for NIC reservations. [Cluster Service dispatch](../../internal/ocm/cluster_update_dispatch_config.go) sets or removes its single-replica property; [OperationClusterUpdate](../../backend/pkg/controllers/cluster/operations/operation_cluster_update_state_calculation.go) compares both observed HostedCluster availability policies with desired state. These readers do not authorize new opt-ins or equate intent with external convergence. |
| Service-provider cluster `Spec.PinnedVersion` | [Admin API ControlPlaneVersionPin](#admin-api-post-controlplaneversionpin) and [FleetControlPlaneVersionPin](#admin-api-post-fleetcontrolplaneversionpin) set `ExactVersion` and optional `UntilExactVersion`; sending a nil `ExactVersion` clears the pin. [Forced assignment](#forcedclusterdesiredversion) also clears the pin once the effective channel target reaches the provider release threshold. Pins precede experimental exact versions and normal assignment. |
| Fleet `ControlPlaneVersionRollout.Spec.Version.{ID,ChannelGroup}` | [Requested/pinned seeding](#controlplaneversionrolloutseeding) and [Cincinnati discovery](#controlplaneversioncincinnatiseeding) set the profile on creation. Shared Cosmos conversion fills absent/zero legacy profiles on read; [migration](#cosmosrolloutversionmigration) and ordinary rollout replacements persist them. Assignment consumers still parse channel names; [status collection](#controlplaneversionstatuscollector) keys reference counts by this profile and [retirement](#controlplaneversionrolloutretirement) compares it with the backend floor. |
| Fleet `ControlPlaneVersionRollout.Spec.BestExactVersion` | [Seeding](#controlplaneversionrolloutseeding) creates requested/pinned channel documents without a best version. [Best selection](#controlplaneversionbestversionselection) writes the greater of the graph candidate and any configured channel minimum. Assignment uses it when the rollout pin is inactive. |
| Fleet `ControlPlaneVersionRollout.Spec.PinnedVersion` | [RolloutVersionPin](#admin-api-post-rolloutversionpin) sets or clears the channel exact version and optional threshold. When assignment consults the rollout, it uses the pin only with a non-nil exact version and an absent threshold, an absent stored best or a stored best at or below the threshold. A higher stored best leaves the pin fields intact. |
| Fleet rollout status count maps | [Status collector](#controlplaneversionstatuscollector) alone persists desired, mismatched, failed, achieved and successful counts. Normal assignment recomputes its own snapshot counts to avoid collector lag. |
| Fleet rollout `Status.LastAssignmentTime` / `Status.Conditions` | [Normal assignment](#zstreamprogressivedesiredversionrollout) reserves batches before provider writes and reports Progressing/Degraded. Persisted cooldown protects across restarts; it does not claim external completion. |
| Service-provider cluster `Status.ControlPlaneVersion.ActiveVersions` / `Status.DesiredVersionChannels` | [ControlPlaneActiveVersions](#controlplaneactiveversions) records only the HostedCluster `status.controlPlaneVersion.history` prefix through its first parseable Completed entry, without legacy version-history fallback and independently copies desired channels. Matching version/state entries retain nonzero transition times; otherwise the observer supplies its current time. These are not copied external completion timestamps or a freshness guarantee. Completed entries and their observation times drive rollout accounting; desired target and active history can differ. |
| Service-provider cluster `Status.ImageContentSources` | [ActualHostedCluster](#actualhostedcluster) records the successfully observed HostedCluster source list. [Cluster update admission](#cluster-update) consumes it for a 4.y to 5.y request. |
| Node-pool desired / active versions | [NodePoolVersion](#nodepoolversion) writes `Spec.NodePoolVersion.DesiredVersion`; [NodePoolActiveVersions](#nodepoolactiveversions) writes `Status.NodePoolVersion.ActiveVersions`. [TriggerNodePoolUpgrade](#triggernodepoolupgrade) compares them. Later [pool](#node-pool-update) and [cluster](#cluster-update) version admission read provider observations. The separate customer `NodePool.Status.ActiveVersions` supplies GET responses. |
| Service-provider cluster `Status.Placement.Conditions[CapacityAvailable]` | [Placement](#placement) records True with selected Spec placement, False for known lack of capacity/eligibility, or Unknown for incomplete observations. [OperationClusterCreate](#operationclustercreate) consumes it when placement remains unresolved at the overall deadline. |
| Management cluster `Status.SharedIngressIPAddresses` / `SharedIngressAvailable` / `Ready` | [SharedIngressReportingController](#sharedingressreportingcontroller) copies Service IPs and availability; [ManagementClusterLifecycleController](#managementclusterlifecyclecontroller) combines availability with registrations into Ready. [Admin responses](../../admin/server/handlers/stamp/managementcluster.go) expose observed IPs. |
| ServiceProviderCluster `Spec.ManagementClusterResourceID` / `Status.ManagementClusterResourceID` | [Placement](#placement) chooses the target; [ManagementClusterPlacementSync](#managementclusterplacementsync) fills initially unknown observed placement from Cluster Service and does not refresh it once nonnil. Desired placement enables creation; recorded observed placement enables per-cluster kube-applier access, not a continuously revalidated location. |
| Scheduling `Status.PendingAssignedClusters` | [Placement](#placement) reserves before the provider write. [CapacityReportingController](#capacityreportingcontroller) removes entries observed in either ready or not-ready populations only when ReportCurrent=True and overall totals are present; otherwise reservations remain. [PendingCleanup](#pendingcleanup) removes nil entries, missing providers, mismatched placement and unresolved reservations for deleting/terminal clusters. A matching placement retains its reservation even during deletion; unresolved placement with a missing cached Cluster also retains it. These cross-document writes are not atomic. |
| Scheduling observed capacity / scale ceiling; fleet HCP resource requirements | Fleet capacity reporting owns observed resources and `CapacityDataCurrent`. [Scale-ceiling reporting](#managementclusterscaleceilingreportingcontroller) owns `ScaleCeiling` and `ScalingDataCurrent`. After a denied ARM observation, [placement](../../backend/pkg/controllers/cluster/placement/placement_controller.go#L331-L348) still reads the stored condition and ceiling. A previously True condition can continue to pass this gate. Missing scheduling or a missing/non-True scaling condition leaves eligibility unknown after policy and Ready checks. [HCPResourceRequirementsController](#hcpresourcerequirementscontroller) writes default and per-configuration ready-population averages, SampleSize, SamplesAvailable and change-only LastUpdatedAt; stale configurations are cleared, not deleted. Placement retains SWIFT NIC eligibility and selection, but prefers lower known CPU/memory contention against current capacity for zero-NIC demand. Aggregate HCP demand is not used for placement. |
| `Status.AzureResources.ManagedResourceGroup` and `Spec.EarliestRecheckTimesByController["EnsureManagedResourceGroup"]` | [EnsureManagedResourceGroup](#ensuremanagedresourcegroup) tracks pending and confirmed references and owns the persisted poll deadline. Confirmation or clearing removes its deadline entry. Creation confirms a successfully provisioned group with positive, case-insensitive cluster-ID ownership. During deletion it promotes an owned pending group to retain its grant, or clears both references on absence or non-ownership. Both deletion timestamps and a cleared Cluster Service ID permit Azure deletion of an owned group subject to its provisioning state. Deny and role controllers need the confirmed pointer. Provider cleanup needs both references gone. |
| `Status.AzureResources.KubeAPIServerCertificate` / `IngressCertificate` | [KubeAPIServerTLSCertificate and IngressTLSCertificate](#kubeapiservertlscertificate-and-ingresstlscertificate) each own one pointer's `PendingReference`/`AzureReference`, independently of the other. [IngressCertificate](#ingresscertificate) consumes `IngressCertificate.AzureReference` to gate SecretProviderClass/SecretSync delivery; it does not write the pointer itself. [OperationClusterCreate](#operationclustercreate) consumes both `AzureReference`s (TLS certificate check) and separately observes the ingress SecretSync's own synced status (`defaultIngressServingCertificate` check) before CREATE can succeed. |
| `Status.AzureResources.DenyAssignments` / `RoleAssignments` | Their respective controllers track `PendingAzureResources` and confirmed `AzureResources`. Denies can confirm after a successful polled PUT in the same pass and own their nested `EarliestRecheckTime`; roles confirm new assignments only on a later GET and own `Spec.EarliestRecheckTimesByController["IdentityRoleAssignments"]`. Both consume legacy identity metadata, not the aggregate `ManagedIdentityDetails` map. Each preserves unrelated provider fields through ETag-guarded replacements; multi-phase Azure/Cosmos effects are not atomic. |
| `Status.MSIManagedIdentities`, `Status.DataPlaneOperatorsManagedIdentities`, `Status.ManagedIdentityDetails` | [FetchMSIIdentitiesInfo](#fetchmsiidentitiesinfo) writes service-managed and control-plane identity metadata after a successful data-plane request. Request or response-validation failures leave that metadata intact. [FetchDataPlaneOperatorsManagedIdentitiesInfo](#fetchdataplaneoperatorsmanagedidentitiesinfo) writes operator identity metadata, including per-identity ARM `RetrievalError` values. Deny and role assignment controllers read the two legacy identity maps. [ClusterIdentitySync](#clusteridentitysync) reads the legacy MSI map. [FetchManagedIdentitiesInfo](#fetchmanagedidentitiesinfo) writes `Status.ManagedIdentityDetails` by lowercased resource ID. [Federation intent](#dataplaneworkloadidentityoidcfederationintentcontroller) consumes the ARM source's resolved identity tuple. |
| `Spec.EarliestRecheckTimesByController` | Each of the identity readers ([MSI](#fetchmsiidentitiesinfo), [data-plane operators](#fetchdataplaneoperatorsmanagedidentitiesinfo) and [aggregate identity details](#fetchmanagedidentitiesinfo)), [identity role assignments](#identityroleassignments), the [OIDC federation executor](#dataplaneworkloadidentityoidcfederationcontroller) and [managed resource group reconciler](#ensuremanagedresourcegroup) reads and writes its own runtime-name key. A deadline for one does not postpone the others. Deny assignments use the separate `Status.AzureResources.DenyAssignments.EarliestRecheckTime`. |
| `Status.Validations` | Each registered validation writes its own condition in the service-provider cluster or node pool; requirements aggregators consume the set. Cluster create/update monitors consume recorded cluster conditions; node-pool create consumes only the applicable disk-encryption-set permission condition, with its separate 30-minute grace. Node-pool update does not consume validation conditions. |
| ServiceProviderCluster `Status.HostedClusterNamespace`, `ControlPlaneNamespace`, `ServingCABundle` | [ServiceProviderClusterPropertiesSync](#serviceproviderclusterpropertiessync) derives namespaces from mirrored HostedCluster identity and copies nonempty serving-CA content, retaining an old bundle when content is absent. Credential desire creation uses the control-plane namespace. Cluster create requires a nonempty bundle. The frontend includes the stored CA when present in a successful credential result. [Create convergence](#cluster-create-convergence-and-completion) · [Credential result](#post-requestadmincredential) |
| ServiceProviderCluster `Spec.BackupScheduleState` | Admin backup PATCH writes Enabled/Disabled; [BackupSchedule](#backupschedule) reconciles Velero intent. It is the highest-precedence pause lever: neither the deployment-wide `--backup-schedule-state` nor the experimental override can resume a cluster paused here. Mirrored Kubernetes status reports results separately. Disabled means paused schedule intent, not suppression of schedule creation; desired state does not prove a completed backup. |
| Velero deletion intent | [BackupCleanup](#backupcleanup) SSA-applies `DeleteBackupRequest.spec.backupName` and retries its processed requests; Velero owns request status and Backup/data deletion. Backup/repository opt-outs do not cancel issued requests or Velero TTL. |
| Repository cleanup intent / protection / status | [RepositoryCleanup](#repositorycleanup) owns its repository finalizer, immutable `BackupRepositoryCleanup.spec` and intent finalizer, and `status.conditions[Complete]` through separate SSA managers. No owner reference ties the cleanup CR to the repository. Completed tombstones remain monitored; explicit removal requires fresh verification. No Cosmos field records cleanup completion. |
| Kubernetes PVC `metadata.finalizers` | External snapshot controller owns the normal source-protection lifecycle. Management-agent [SnapshotPVCFinalizerCleanupController](#snapshotpvcfinalizercleanupcontroller) removes only `snapshot.storage.kubernetes.io/pvc-as-source-protection` from a deleting PVC in any namespace when cached and live snapshot checks show no references; other finalizers remain under their respective owners. This Kubernetes update has no Cosmos field or direct ARM-operation write. |
| `ApplyDesire` / `ReadDesire` | Backend/fleet writers own desired content/targets and can reset status when replacing intent; kube-applier reports execution/observation status. Its refetching status helper does not fence results against a changed spec/target. Credential cleanup and live ClusterResources stale cleanup use Delete intents. For each stale cached owner-tagged ApplyDesire, ClusterResources waits only while the live Delete still lacks confirmation. During whole-cluster deletion, ClusterResources drops NodePool/supporting configuration ApplyDesires without deleting their objects; its ordered chain uses Delete intents and waits for the other recognized objects. For a selected ApplyDesire, successful purge or a live GET returning NotFound permits removal of the paired read by scope and name. After the chain drains, orphan cleanup checks the read's own tag; unknown owned ApplyDesires can remain. |
| Per-HCP ingress metric identity | [KSMHCP](#ksmhcpcontroller) reads the HCP cluster ID and control-plane namespace resource ID, then writes the corresponding ServiceMonitor relabelings. Guest IngressController conditions supply the status values. A later HCP or namespace update can fill or remove an identity label. |
| Kubernetes CapacityReport | Management-agent [capacity-reporting](#capacity-reporting) server-side applies status, preserving zero CPU/memory/SWIFT-NIC quantities and replacing `hostedControlPlanes` atomically. Kube-applier mirrors it; Fleet scheduling accepts overall totals only with ReportCurrent=True and otherwise preserves observations/reservations while marking CapacityDataCurrent False or Unknown. HCP resource-requirement aggregation skips non-current reports and uses ready-only/default or per-size totals without legacy fallback. On collection failure the agent attempts to retain the previous payload and publish ReportCurrent=False. The sole status writer owns `hostedControlPlanes.resources`, `readyResources` and `byClusterSizingConfiguration`; successful collections also write legacy usage/requested fields. Observed HC size selects optional buckets. |

| Field / resource | Ownership and gate |
|---|---|
| Fleet rollout `Status.ReferencingClusterCount` | [StatusCollector](#controlplaneversionstatuscollector) publishes distinct parent-cluster references, including deletion paths; [retirement](#controlplaneversionrolloutretirement) requires observed zero, a nonzero profile and a false floor comparison (below floor or parse failure). Nil is not zero; scan errors preserve prior state. |
| Fleet rollout active document / soft-delete envelope | Requested/pinned and prospective seeders create absent documents; retirement conditionally soft-deletes the evaluated ETag. The admin rollout pin handler owns the channel pin, best selection owns the stored best, status collection owns counts, and progressive assignment owns reservation/conditions; no controller owns all fields. |
| Provider `Spec.DesiredHostedCluster.Spec.Configuration.APIServer.ServingCerts.NamedCertificates` | [KAS delivery](#kubeapiserverservingcertificatek8sresources) owns the service-secret/API-hostname mapping once the cluster stores both the customer DNS prefix and provider base domain, preserving unrelated configuration. Kubernetes delivery and API-server readiness remain external observations. |
| Dedicated certificate desire pairs | [KAS delivery](#kubeapiserverservingcertificatek8sresources) and [ingress delivery](#ingresscertificate) own separate names, intent and exact-name document cleanup. Kube-applier applies the resources; secret-sync reads Key Vault; namespace teardown deletes the objects. |

### Credential and controller bookkeeping

| Field / object | Writers and downstream meaning |
|---|---|
| Cluster `RevokeCredentialsOperationID` | Frontend sets the marker in the revoke transaction. Credential dispatch consults it. After observing the referenced revocation absent, the [revoke poller](../../backend/pkg/controllers/cluster/credentialrevocation/operations/operation_revoke_credentials.go#L127-L145) checks the cached marker, fetches the live cluster and clears the field with its ETag without repeating the marker comparison. It records operation success separately. |
| Credential request spec / status | The [frontend](../../frontend/pkg/frontend/frontend.go#L569) stores the caller’s validated CSR on the operation. [Credential dispatch](../../backend/pkg/controllers/cluster/credentialrequest/operations/dispatch_request_credential.go#L192-L204) copies it into `Spec.CertificateSigningRequestPEM` when creating the request document. [Issuance observation](#systemadmincredentialissuanceobserver) writes signed certificate and terminal conditions. Revocation marking and cluster deletion mark requests for cleanup; cleanup tears down desires and removes marked requests. Separately, [RevokedGC](#systemadmincredentialrevokedgc) removes requests at age 48h without requiring revocation, issuance or completed artifact cleanup; its name is not a revocation guarantee. |
| Credential revocation conditions / deletion timestamp | MarkRequests records request marking. Completion joins that condition with observed certificate revocation and stamps deletion. The cluster deletion marker can also stamp deletion during parent teardown. Deletion owns the child artifacts and document. The operation poller observes document absence for a still-Deleting operation. |
| Child `Controller` conditions and reconcile metadata | Generic wrappers persist bookkeeping; version/other syncers can set intent conditions. Degraded aggregators read them. “No domain write” in the catalog does not imply the wrapper never writes a Controller document. |
| Kubernetes Session status / secrets | Sessiongate's [control-plane controller](#sessioncontrolplanecontroller) owns session expiry, readiness, endpoint and credential references; [DataplaneController](#dataplanecontroller) consumes them to configure its in-memory proxy registry. |

## Regeneration

Use the separate [generation prompt](../prompts/controller-data-flow.md). Editable
DOT sources and their PNG renders live together in
[diagrams/controller-flows](diagrams/controller-flows/). Refresh controller inventory,
source evidence, ownership and diagrams together when behavior or registration changes.

Render all panels from the repository root with
`bash docs/generated/diagrams/controller-flows/render.sh` (Graphviz `dot` and
DejaVu Sans required). The rendering command is repeatable within a fixed renderer
and font environment, not a cross-version byte-reproducibility guarantee.
Render in scratch first and preserve existing PNGs
when unchanged DOT semantics differ only because of the renderer or font environment.
Panels with changed DOT semantics must be rerendered and visually inspected;
record environment-specific comparison results outside the generated reference.
