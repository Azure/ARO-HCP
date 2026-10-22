# Slot-manager

## Code layout

The `slotmanager` package at this level holds the CLI: `cmd.go` wires the
subcommands, and each command lives in its own file (`acquire.go`,
`release.go`, `release_repo.go`, `assets_cmd.go`, `external_subscription.go`)
with flags, environment defaults and light orchestration only. Everything else
is a subpackage:

| Package | Responsibility |
|---|---|
| `acquire` | The acquire algorithm. `NewPlan` resolves environment, candidate pools and runtime region without side effects; `Plan.Run` leases from the first available pool, then resolves subscriptions, acquires and admits assets, publishes the runtime contract and rolls back on failure. |
| `catalog` | Catalog model and loading, pool selection, slot expansion, asset requirements and inventories, VM family policy. |
| `lease` | Lease proxy client, lease journal, acquired-slot state, shared-dir paths, runtime contract env file. |
| `boskosconfig` | Rendering and validating the generated Boskos config in `openshift/release`. |
| `clusterprofile` | Credentials and customer-subscription lookup from cluster profile directories. |
| `assets` | Asset registry and the per-kind handlers (`e2eidentities`, `infrastructureidentities`, `mockidentities`, `azureutil`). |
| `subscriptions` | Provider registration and RBAC for `reconcile-external-subscription`. |
| `azureclient` | Shared ARM client options. |

`catalog` depends on no other slot-manager package; `lease`, `boskosconfig`,
`clusterprofile` and `assets` depend on `catalog`, and `acquire` depends on all
of these.

## Dedicated DEV mock identities

DEV and dev-xs slots declare `mock_identities: {allocation: dedicated}`.
Each primary slot owns one MSI mock and two distinct authenticating ARM helpers
(backend and Clusters Service). There is no additional identity lease or lock.
The names are `aro-hcp-slot-<UUIDv5>-{msi,backend,cs}`; the UUID input is the
lowercase customer subscription ID, `/`, and the primary slot resource name.
Changing region does not change identities. Graph's immutable `uniqueName`
application key and service-principal `appId` alternate key make concurrent
Owner retries converge without choosing an arbitrary display-name match.
Display-name collisions fail closed. No identity-ID catalog is maintained.

Every admission reads Graph, public Key Vault certificates, and
subscription RBAC. These checks never create, reset, rotate, repair, or clean up this
asset. Resolution is persisted only as acquired runtime state, not as discovery
input; admission detects identity changes while the lease is held. Publication
requires a complete validated three-principal bundle. Release retains all backing
resources. These rules do not change other assets' existing cleanup semantics.

The nonsecret `LEASED_MOCK_IDENTITY_BUNDLE` contains slot/subscription identity
and `msi`, `backend`, `clustersService` entries with client ID, principal ID and
certificate name. Consumers reject malformed provided bundles rather than falling
back to legacy pools. New consumers do not resolve old static-pool leases;
personal-development configuration remains supported. Acquire/release are no-ops
for this dedicated asset. Admission alone resolves and verifies its bundle, then
the orchestrator validates and persists resolved state before publication.
Pre-admission validation defers only the missing mock bundle: other resolved
assets must still match their dedicated containers or held leases before any
admission cleanup runs. Failed mock readmission clears the prior bundle on every
error path, including credential setup and identity drift.
See [slot mock identities](../../../../docs/ci/dev-mock-identities.md#slot-mock-identities).

Local state validation has three distinct contracts:

- `ValidateForRelease` accepts the partial write-ahead journal, including failed
  acquisition/admission and lease-return progress, without runtime readiness.
- `ValidateForAdmission` checks structure, subscriptions, held leases, nonmock
  resolved assets and any existing mock bundle. Only an absent mock bundle may
  await discovery. It performs no remote checks.
- `ValidateForPublication` reruns those shared local invariants after handlers
  have mutated state and additionally requires all admission-produced bundles.
  The complete state is then persisted before any runtime exports are built.

These phases do not cache validation success: post-admission mutation must not
bypass held-lease or subscription guards. Neither phase repeats remote discovery.

Slot-manager is a CI-only allocator of a complete E2E environment, not a raw
Boskos resource. A **slot** is one allocatable E2E environment instance. A
**pool** groups slots with compatible deployment, subscription, region, and asset
requirements. An **asset** is a resource set the environment needs in addition to
the primary slot. **Admission** verifies and, where needed, cleans an allocated
asset before reuse. A **runtime contract** is the non-secret set of resolved
values downstream job steps consume.

The catalog describes intent; acquired state records the exact allocation; the
runtime contract publishes that resolved allocation. A **dedicated** asset is
assigned deterministically to one primary slot and needs no separate lease. A
**leased** asset is independently acquired from an asset pool. Every catalog and
state document requires `version: 2`. The acquire and release steps use the same
runner image; completed job artifacts are read-only, and cross-version recovery
is unsupported.

## A job's path

```text
catalog → select environment and pool → lease primary slot
  → resolve subscriptions and runtime region
  → acquire or resolve declared assets
  → admit assets (fail closed unless explicitly opted out)
  → publish runtime contract
  → run job against the lease
  → release primary and independent asset leases
```

Presence of an asset declaration means the asset is required. Slot-manager
acquires or resolves, admits, and publishes every declared asset before the job
runs. The runtime contract is withheld until admission succeeds or an explicit
opt-out permits publication. E2E identity cleanup opt-outs still run the configured
consumer guard. Release returns recorded leases; it does not generally destroy
persistent backing resources.

## Catalog

The catalog groups named pools into logical environments. Each environment has
one deployment environment; each pool declares its E2E subscription, region
behavior, slot count, and required assets. Infrastructure subscription binding
is required only when a pool in that environment declares an infrastructure
asset.

```yaml
version: 2
asset_pools:
- name: dev-infrastructure-identities
  kind: infrastructure_identities
  provisioning: managed
  boskos_resource_type: aro-hcp-dev-infrastructure-identities
  resource_name_prefix: aro-hcp-dev-infrastructure-identities
  infrastructure_identities:
    provisioning_region: westus3
environments:
  dev:
    deployment_environment:
      name: ci01
      infrastructure_subscription: "ARO HCP E2E Infrastructure (EA Subscription)"
    pools:
    - name: shard0
      region_mode: weighted
      regions: [westus3, centralus, canadacentral]
      slot_count: 5
      subscriptions:
        e2e: "ARO HCP E2E Hosted Clusters (EA Subscription)"
      slot_assets:
        e2e_identities:
          allocation: dedicated
          provisioning_region: westus3
          resource_group_prefix: aro-hcp-msi-container-dev-shard0
          resource_group_count: 58
        infrastructure_identities:
          allocation: leased
          asset_pool: dev-infrastructure-identities
```

A pool's `name` is stable within its environment; subscription and region are
properties, not identifiers. Default Boskos and asset names derive from
environment, pool, and slot index. Explicit naming overrides may preserve
existing inventory. `deployment_environment.name` must match
`[A-Za-z0-9][A-Za-z0-9_-]*`. Workflow configuration must not override the
acquired deployment environment; a different deployment environment is a
separate logical environment with its own footprint and asset demand.

Every pool declares `subscriptions.e2e`. The optional
`deployment_environment.infrastructure_subscription` locates infrastructure
assets. Slot-manager resolves required subscription names to exactly one
cluster profile and Azure subscription ID, verifies infrastructure bindings
against the profile when demanded, and persists resolved names and IDs. Missing
or mismatched required bindings fail acquisition. Without infrastructure
demand, no infrastructure profile file is read and no infrastructure
subscription is needed in state or exports.

Region selection is pool behavior, and it never influences which pool is
selected:

- `runtime-selected`: the location override is the runtime region, with the
  pool region as fallback;
- `weighted`: an ordered allowlist and caller-supplied weights select a region
  deterministically from `BUILD_ID`; an override must be one of the declared
  regions and then takes precedence over the weights.

The only region input is `MULTISTAGE_PARAM_OVERRIDE_LOCATION`. Downstream steps
use the acquired region; they must not select it again.

Candidate pools come from the legacy route unless the job supplies a pool
selector. The legacy route filters by `--allowed-subscriptions`. The selector
route is selected by `--pool-selector` when the flag is supplied explicitly, even
when empty, or when `POOL_SELECTOR` (or `MULTISTAGE_PARAM_OVERRIDE_POOL_SELECTOR`)
is nonempty; an empty environment value means "not set", because CI injects
declared step environment variables even when they are empty. An empty selector
selects every pool in the environment. The selector is a comma-separated list of
`key=value` requirements, all of which must match, scoped to the resolved
environment. It matches the reserved `pool.name` label and optional pool `labels`
whose keys use the `slots.aro-hcp.azure.com/` prefix. Every other operator
(negation, set membership, existence) and every unknown key is rejected, so a
typo or a stale label cannot silently select a different set of pools. Callers
that need a set of pools name it with a label rather than with a more expressive
selector, for example
`--pool-selector=slots.aro-hcp.azure.com/consumer=aro-hcp-int`.

`ALLOWED_SUBSCRIPTIONS` is not a routing input. It narrows the candidate pools in
both routes, so a job can pin a tenant while selecting pools by label. The PROD
canary no longer needs it: the Test-Tenant pool carries its own consumer label,
`slots.aro-hcp.azure.com/consumer=aro-hcp-prod-canary`, and the canary gate job
selects that label, while every job that selects `consumer=aro-hcp-prod` gets only
the Red Hat tenant pools.

There is no fixed region mode and no `ALLOWED_LOCATIONS`: a pool's identity is
its labels and subscription, and its region is a property of the run. This keeps
each input with a single meaning, so the same override cannot both filter pools
and choose the runtime region. The permitted regions for PROD, STG and INT are
maintained outside slot-manager, so a runtime-selected environment accepts the
override as given and the consumer is responsible for supplying a region its
environment supports.

Every pool requires `slot_assets.e2e_identities`; missing or null is invalid.
`slot_assets` entries for other kinds are opt-in, and their presence makes them
required. Each asset uses `allocation: dedicated` or `allocation: leased`.
Provisioning is `managed` (default) or `unmanaged`; this changes who provisions
backing resources, not the admission requirement. Asset-intrinsic details such
as the standard identity set belong to the asset, not the catalog.

Top-level `asset_pools` define independently leased inventory: a globally unique
name, kind, provisioning ownership, Boskos resource type, stable naming, and
kind-specific configuration. Capacity is derived from all consumers, not
configured independently:

```text
required capacity = sum(consumer pool slot_count * units_per_slot)
```

`units_per_slot` defaults to one. Consumers of an asset pool must resolve to
compatible subscriptions and asset configuration. Unknown, unused,
under-capacity, multiply defined, or incompatible pools are invalid. Derived
capacity drives Boskos inventory and backing-resource management.

## Asset lifecycle

Every asset kind follows the same behavior: resolve a dedicated asset or acquire
its independent lease; persist lease ownership immediately; admit the asset;
publish only its owned runtime values; and release its recorded lease. Handlers
own the asset-specific readiness checks and cleanup. Release returns every
recorded independent lease, without deleting persistent backing resources
unless that asset explicitly defines otherwise.

Pool apply reconciles managed backing resources; pool validation checks
backing inventory without mutation. Unmanaged pools are externally provisioned
and validated when selected. Generic commands validate catalog demand and
inventory before acting, including when an asset-kind filter is used.

Admission is handler-owned and fail-closed. The emergency option
`slot-manager acquire --disable-asset-admission=<kind>` skips admission only for
the named kind; acquisition, resolution, structural validation, publication,
and release remain required. The repeatable, comma-separated option accepts
`ARO_HCP_DISABLE_ASSET_ADMISSION` as its default; explicit CLI values replace
that default, and `--disable-asset-admission=` clears it. Unknown or
unimplemented kinds fail before leasing. Each skipped demanded asset produces a
warning. Use only as a temporary mitigation: skipped assets are not guaranteed
ready for reuse.

## Acquire, persist, fail, release

Acquisition validates the catalog, selects an environment and candidate pool,
leases the primary slot, and immediately journals it. It then resolves the
profile and subscriptions, acquires or resolves declared assets in deterministic
registry order, persists each independent lease and resolved asset before
continuing, admits assets, builds exports, and atomically publishes the runtime
contract. Each independent Boskos acquisition has its own
`--lease-proxy-timeout`; the primary slot's optional
`--max-wait-for-lease` is not reused for secondary acquisitions. All asset
admission handlers share a configurable budget, default 10 minutes.

If acquisition fails after partial allocation, slot-manager attempts to release
everything already journaled. If cleanup or the process fails, Test Platform
job-lifecycle reconciliation provides eventual lease cleanup. Admission fails
closed on missing resources, incomplete inventory, Azure list/delete errors,
unexpected resource shape, inability to establish readiness, or export-owner
collision. Admission assumes exclusive allocation ownership; it cannot protect
against concurrent external writers. Admission is idempotent so interrupted
attempts can be retried safely.

State at `${SHARED_DIR}/aro-hcp-slot-state.yaml` is a write-ahead release
journal. It records the exact primary and independent lease names as well as the
resolved allocation. Successful returns are persisted individually and skipped
on retry. Before each return, a `returning` marker is persisted; success changes
it to `returned`. An interrupted request or failed post-return write leaves an
uncertain outcome. Do not blindly return that name again: it may belong to
another job. Slot-manager reports uncertainty and leaves ownership
reconciliation to Test Platform. If return intent cannot be persisted, cleanup
fails closed. Other recorded leases are still attempted with independent,
uncancelled bounded contexts.

Release is best-effort across the complete journal: one failed return does not
prevent attempts for the others, and errors are reported after all attempts.
Partial journal state can be released without the catalog, resolved
subscriptions, or installed asset handlers. An existing state file must be
released before another acquisition in the same shared directory. After
successful release, local state and runtime-contract files are removed.

## Runtime contract

After successful admission, slot-manager atomically writes
`${SHARED_DIR}/aro-hcp-slot.env`. Core exports include:

- `ARO_HCP_DEPLOY_ENV`
- `CUSTOMER_SUBSCRIPTION`
- `CUSTOMER_SUBSCRIPTION_ID`
- `SELECTED_CLUSTER_PROFILE_DIR`
- `SELECTED_LOCATION`
- `ARO_HCP_E2E_VM_FAMILY_POLICY`
- `ARO_HCP_E2E_SLOT_NAME`
- `ARO_HCP_E2E_SLOT_RESOURCE_TYPE`

Asset handlers own their exports: E2E identities own `LEASED_MSI_CONTAINERS`
and `ARO_HCP_IDENTITY_CONSUMER_GUARD`;
infrastructure identities own `LEASED_INFRASTRUCTURE_IDENTITY_BUNDLE`. The
latter is JSON containing service and management resource groups and identity
names. `INFRA_SUBSCRIPTION_ID` is exported only when infrastructure demand
requires and resolves it. Each export has exactly one owner; collisions fail.
Values are shell-escaped. The contract contains no credentials. Downstream steps
source it and must not re-resolve acquired behavior.

## E2E identity asset

E2E identity assets are `dedicated`: each slot receives a deterministic set of
persistent managed-identity resource groups. The groups contain the standard
per-HCP identity set defined by
[`managed-identities.bicep`](../../../e2e-setup/bicep/modules/managed-identities.bicep).
For slot index `N`, names derive from:

```text
<resource_group_prefix>-<N, two digits>-<M, two digits>
```

where `M` ranges from zero to `resource_group_count - 1`. An optional
`identity_container_provisioning_count` may reserve larger physical inventory;
it defaults to `resource_group_count` and cannot be smaller. Physical count
controls pool provisioning and validation; `resource_group_count` controls the
lease. Only its admitted safe subset is exported as `LEASED_MSI_CONTAINERS`.

Admission enumerates each group's identities, requires the standard identities
and valid principal IDs, then discovers and deletes their role assignments in
the E2E subscription, including child scopes. Unexpected identities are
reported but not cleaned. Each synchronous deletion must succeed or return
`404`; incomplete enumeration or deletion failure blocks publication. FIC
cleanup is not part of E2E identity admission. Release does not delete identity
resource groups or identities.

### Identity consumer policy

`identity_consumer_guard` is an optional catalog environment policy with values
`disabled`, `audit`, or `enforce`. It defaults to `disabled`; the canonical catalog
explicitly selects `enforce` for INT, STG and PROD. `--identity-consumer-guard`
overrides `ARO_HCP_IDENTITY_CONSUMER_GUARD`, which overrides the catalog. The
resolved value is exported to tests, so acquisition and per-spec teardown use
the same policy without environment-name branching.

Enforcement inventories every cluster and child node-pool page through the
stable `2026-10-01` SDK before cleanup. It excludes referenced containers and
fails closed on incomplete inventory. Audit retains scans and logs but allows
cleanup and reuse; disabled performs no consumer requests. Acquisition cleans
only admitted principals using the existing cleanup-worker limit.

`--asset-admission-option=e2e_identities.minimum-containers=N` permits a positive
minimum safe capacity; the default requires the full slot allocation to avoid
admitting a suite with only enough identities for one spec. Slot ownership is
unchanged. `admitted_identity_containers` is persisted before runtime publication.
The cleanup opt-out suppresses admission mutations, not the configured guard.

Per-spec teardown releases safe containers independently, preserving referenced
containers and their principal-associated RBAC. Incomplete inventories block
all mutations; cleanup failure keeps the affected reservation busy. A child-list
`404` is tolerated only after GET confirms that its exact parent resource is
absent. The [operator guide](../../../../docs/ci/slot-assets.md#temporary-identity-consumer-guard)
describes controls, troubleshooting and limitations.


`apply-pool-assets` creates or updates managed identity groups;
`validate-pool-assets` performs read-only shape validation. E2E identity pool
management skips unmanaged pools by default; explicitly selecting a pool or
subscription includes them and may modify unmanaged backing resources.

## Infrastructure identity asset

Infrastructure identities are a leased bundle, one bundle per slot, from a
top-level asset pool in the consumer environment's infrastructure subscription.
Capacity is derived from all consumer slots. A bundle contains the UAMIs needed
by one ephemeral service cluster and two management stamps. Its resource groups
derive from the Boskos bundle name as `<bundle>-svc`, `<bundle>-mgmt-1`, and
`<bundle>-mgmt-2`; identity topology is intrinsic to the asset.

Admission requires the complete identity set and valid principal IDs, then
removes federated credentials and role assignments for those principals in the
infrastructure subscription. Missing identities, incomplete enumeration, or
delete errors fail closed. Release returns the Boskos lease but preserves the
persistent identities and resource groups. Publication writes
`LEASED_INFRASTRUCTURE_IDENTITY_BUNDLE` with `serviceResourceGroup`,
`serviceAksIdentityName`, `managementResourceGroups`, and
`managementAksIdentityNames`. Deployment resolves client and principal IDs from
those names. AKS-created kubelet and Key Vault provider identities are outside
this asset.

## VM / worker SKU policy

An optional pool-level `vm_family_policy` constrains SKU selection for that
pool's customer subscription. `worker_families` and `helper_families` are
ordered Azure Resource SKU family identifiers. Top-level lists are defaults;
regional lists replace only the specified role, and omitted roles inherit the
pool default. Region keys are lowercase Azure region names.

Slot-manager resolves policy against the acquired **runtime region**, including
weighted and runtime-selected pools, and exports the resolved JSON object as
`ARO_HCP_E2E_VM_FAMILY_POLICY`. Consumers must not re-resolve it. A pool without
policy exports `{}` to clear inherited policy. Unset/null whole policy means no
policy; omitted worker policy prefers DSv6, DSv5, then DASv5, while helpers keep
their independent defaults. Explicit worker lists express quota, eligibility,
or legacy-preference exceptions. Invalid configuration, including explicit
empty/null role lists or unknown fields, fails rather than silently falling back.
The region must be chosen at acquire;
consumers reject a subsequent location that differs from `SELECTED_LOCATION`.

See [E2E VM size selection](../../../e2e/README.md#selecting-vm-sizes-skus) for
how tests select a SKU under this policy.

## Suite parallelism from leased identities

`LEASED_MSI_CONTAINERS` is the runtime identity ceiling. Opted-in suites may
derive their default worker count from its length. `ARO_HCP_SUITE_PARALLELISM`
is a separate user or CI override; the lease does not set it. Suite parallelism
precedence is user override, opted-in acquired count, then suite fallback. An
explicitly empty override opts out of the acquired default. Explicit
`--max-concurrency` limits execution workers independently; the runner uses the
minimum of that value and suite parallelism. This worker limit does not change
the leased identity budget. See
[`docs/ci/e2e-capacity.md`](../../../../docs/ci/e2e-capacity.md) for
capacity and quota formulas.

## Inventory commands

- `sync-boskos-config` and `validate-boskos-config` reconcile or validate
  derived Boskos inventory for primary slots and independent asset pools.
- `apply-pool-assets` reconciles managed backing resources.
- `validate-pool-assets` validates declared backing resources, including
  unmanaged resources when explicitly selected.
- `reconcile-external-subscription` prepares one externally owned DEV subscription,
  selected by its catalog display name, across all of its `dev` and `dev-xs`
  pools: provider registration, the two subscription RBAC deployments, the E2E
  identity containers (the `e2e_identities` apply path) and the slot mock grants.
  It never creates Entra applications, certificates or owners; for an unmanaged
  pool that is `apply-pool-assets --asset mock_identities`, which creates the
  identities only and takes the subscription ID from `EXTERNAL_SUBSCRIPTION_ID`,
  because that operator cannot read the subscription. It binds flags to raw options like
  `acquire` and `release`: `Validate`, then `Complete(ctx)`, then `Run(ctx)`.
  The owner-facing procedure is
  [`External Subscription Management`](../../../../docs/ci/external-subscription-management.md).

### Subscription preparation package

`slot-manager/subscriptions` holds the subscription-level tasks, independent of
the catalog: they take explicit subscription IDs and plain parameters.

- `RegisterProviders` uses the command's Azure credential to register providers
  and wait for them across subscriptions, reporting all failures together.
- `Deployer.Deploy` runs incremental subscription-scope deployments.
  `CIBotRBAC` and `MockRBAC` select the compiled canonical
  `ci-bot-rbac-subscription.bicep` and
  `e2e-subscription-rbac-assignment-subscription.bicep`, the same per-subscription
  modules that `ci-bot-rbac.bicep` and `mock-identity-rbac.bicep` use in dev-ci,
  so there is one RBAC policy. `ResolveServicePrincipalID` replaces the Bicep
  Graph lookup.
- `mockidentities.Handler.ReconcileSubscriptionRoles` takes a pool request, like
  the other asset handlers, and grants or verifies the slot mock identities'
  subscription roles without Graph or vault writes.

Ownership of mock identities follows the pool's `e2e_identities.provisioning`.
For a managed pool `apply-pool-assets` creates the identities and grants their
roles. For an unmanaged pool the ARO-HCP operator has no rights on the
subscription, so apply and validate handle the identities only, and the
subscription's owner grants the roles through `reconcile-external-subscription`.
Neither path checks for Owner up front; a missing right surfaces as the Azure
authorization error. Lease admission still verifies roles for every pool.

This is intended to be adopted by the dev-ci privileged rollout in place of
`e2e-register-providers.sh` and the Graph-extension Bicep wrappers, either through
thin `slot-manager` subcommands over this package or a smaller binary importing
it. Adoption still has to settle: retries for ARM `UnknownFailure` and Graph
replication delay (`automatedRetry` in the pipelines today), `ci.dev.e2eSubscriptions`
versus infrastructure subscriptions (`CIBotOptions`), the optional Clusters
Service ARM helper principal (`MockPrincipals`), and running many subscriptions
inside the 30 minute Shell step limit.

All derive capacity from complete catalog demand. See
[`docs/ci/slot-assets.md`](../../../../docs/ci/slot-assets.md#managing-slot-assets)
for how to run them and
[`docs/ci/e2e-subscription-onboarding.md`](../../../../docs/ci/e2e-subscription-onboarding.md)
for onboarding procedures.

## Future assets

The asset registry remains an extension point. Dedicated mock identities use
the persistent preparation and admission policy described above.

## Feature progress

- E2E identity assets are live.
- The infrastructure identity asset exists; catalog demand and pool rollout
  are separate from this design.
- Dedicated mock identity assets are implemented for DEV/dev-xs.
