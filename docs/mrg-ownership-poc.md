# Managed resource group ownership PoC

Related work: [ARO-27732](https://redhat.atlassian.net/browse/ARO-27732).

An RP must establish that an MRG belongs to its own data instance before treating
an absent Cosmos cluster as an orphan. Subscription AFECs describe routing, and
cannot distinguish a production RP from an ephemeral CI RP sharing a subscription.

## Implemented path

The backend accepts `--managed-resource-group-ownership-marker`. The value is
written as the `aroHcpRPInstance` Azure tag in the MRG creation request. It identifies
the RP data instance, remains stable across redeployments and recovery, and is not
a credential or an authorization mechanism.

For Red Hat deployments, `backend.managedResourceGroupOwnershipMarker` resolves to
`{{ .ctx.environment }}-{{ .ctx.regionShort }}`. Existing deployment naming makes
CI jobs and personal environments distinct. Microsoft environments deliberately
have no assigned marker: configure a stable, unique value explicitly for each
regional RP in the deployment configuration before testing them. Do not inherit
one shared marker across public regions or rotate it as an ordinary config change.

`EnsureManagedResourceGroup` includes the tag when creating a new group. Its
existing cluster watch also reconciles confirmed MRGs for live local clusters at
the normal five-minute resync, without listing subscriptions or using AFECs to
claim groups. Backfill checks the live `managedBy` and location, preserves other
tags, skips absent/deleting groups, and reports an error rather than overwriting
another RP's marker. Errors use the existing controller retry queue.

The finder retains its AFEC subscription checks and its cache/Cosmos existence
checks. Discovery only enqueues MRGs with the exact local ownership value. Azure
tag names are case insensitive; marker values are case sensitive. The processor
checks the live tag again before reporting presence or requesting deletion, so
an already queued group is skipped if its marker has changed. Without a configured
marker, discovery and processing do nothing. Untagged MRGs are never implicitly PROD.

The Helm deployment remains in `dry-run`. This does not disable the separate,
existing cluster deletion lifecycle.

## Verification

From `backend/`:

```sh
go test -race ./cmd ./pkg/app ./pkg/controllers/cluster/azureresources \
  ./pkg/controllers/cluster/deletion ./pkg/utils/controllerutils
```

The tests cover creation-time tagging, idempotent backfill, preserving tags,
rejecting foreign owners/regions, Azure failures, missing local clusters,
discovery filtering, changed live ownership, and unconfigured markers. Config and
Helm fixtures are generated with `make -C config materialize`.

For an Azure validation, use a disposable environment in dry-run, check the tag
on a newly created MRG, then remove the tag from an MRG belonging to a known local
cluster and observe backfill. An MRG with another RP's marker must not be
reported or deleted. Validate two concurrent RP instances with different markers.

## Intentionally outside this PoC

- No cleanup of unmarked legacy MRGs. Fleet-wide backfill must be verified complete
  first; deploying the controller is not proof of completion. Legacy candidates
  also need checks against every relevant RP database and dry-run review.
- Public region marker assignment and fleet-wide uniqueness enforcement are deployment
  follow-ups; this PoC permits empty configuration to disable ownership processing.
- No production activation, RBAC/deny-assignment changes, or automatic deletion
  enablement. Validate tag permissions, customer tag restrictions, marker uniqueness
  and the FPA's deletion boundaries before enabling deletion.
- The creator path in this repository is covered. Other MRG creators, including
  Cluster Service where applicable, still need verification and equivalent
  creation-time tagging before rollout is considered complete.
- Backfill performs a GET on each confirmed live cluster's MRG every five minutes.
  It does not persist a backfill-complete bit in Cosmos. Measure ARM traffic before
  fleet-wide rollout. Tag PATCH merges the last observed tags; concurrent tag
  writers need validation before this is used outside the PoC.
