# Regenerate the field-level writer mapping

Update `docs/generated/written-by-mapping.json` and the corresponding Cosmos
field comments for production writer changes since the baseline.

## Pin the comparison

Use the merge commit of [#8282](https://github.com/Azure/ARO-HCP/pull/8282)
as the fixed baseline for every run. From the repository root, fetch upstream
main and pin its head. Record both full SHAs in the run report. To replay a run,
set `HEAD_SHA` to its recorded main commit.

```bash
set -eu
git fetch https://github.com/Azure/ARO-HCP.git refs/heads/main
die() { printf '%s\n' "$1" >&2; exit 1; }
base=247de33869e9e115b4d6362eb68f1e5b30862a18
head=$(git rev-parse --verify "${HEAD_SHA:-FETCH_HEAD}^{commit}") ||
    die "Cannot resolve head. Check HEAD_SHA and fetch the upstream commit."
git merge-base --is-ancestor "$head" FETCH_HEAD ||
    die "Cannot verify the pinned head is on upstream main. Check HEAD_SHA and fetch sufficient history."
git merge-base --is-ancestor "$base" "$head" ||
    die "Cannot verify the #8282 baseline is an ancestor of the pinned head. Fetch sufficient history and check HEAD_SHA."
printf 'baseline=%s\nhead=%s\n' "$base" "$head"
git diff --find-renames "$base" "$head"
```

## Establish scope and evidence

1. Read repository and applicable directory guidance. Work from the pinned
   head's tree and use its current mapping as the starting point.
2. Compare production source at both endpoints. Inspect additions and deletions
   in persisted types, controller registrations, frontend endpoints, admin actions
   and their helpers. Check Go and JSON paths through nested and embedded types
   for moves or renames. Include every new persisted field and every existing
   field that gained or lost a writer, even when its declaration did not change.
   Follow the [field-level writer annotations](../../CLAUDE.md#field-level-writer-annotations)
   rule for JSON-tagged fields under `arohcp-cosmos-client/api/`. Attribute a
   nested write only to the persisted leaf the actor sets or clears. Replacing
   the Cosmos document does not make the actor a writer of the enclosing structs.
   For example, setting `Spec.ControlPlaneVersion.AcceptedMinorVersion` records
   a writer only on `AcceptedMinorVersion`.
   Exclude fields declared on `coreapi.CosmosMetadata`, `coreapi.Controller`,
   and `coreapi.ControllerStatus`. Nearly every writer touches these fields
   for persistence or controller bookkeeping, so listing those writers gives
   little information about field ownership.
3. Trace each candidate from its registered controller or handler to the field
   assignment and the Cosmos create, replace, patch or executed transaction.
   Follow shared syncers, desire builders and conditional paths. To drop a
   writer, identify its baseline write and verify that no path from that actor
   still persists the field at the head. Moving an assignment into a helper
   preserves ownership. Clearing a stored value is itself a write.
4. For each verified delta, record the before/after source evidence and the
   complete active writer list at the head. Preserve all still-active co-writers
   on touched fields and leave unrelated entries alone. Skip historical gaps.
   If all deltas are already reflected in both mapping and comments, leave an
   empty diff.

Useful entry points (discover new ones rather than treating this as a closed
list):

- `frontend/pkg/frontend/`, `admin/server/`
- `backend/pkg/app/backend.go`, `backend/pkg/controllers/`,
  `backend/pkg/azure/cachedreader/`, `backend/pkg/utils/validationutils/`
- `fleet/pkg/manager/manager.go`, `fleet/pkg/controllers/`
- `kube-applier/pkg/app/`, `kube-applier/pkg/controllers/`
- `mgmt-agent/cmd/`, `mgmt-agent/pkg/controller/`
- `sessiongate/pkg/controller/` and its startup wiring
- `internal/controllerutils/`, `backend/pkg/utils/controllerutils/`,
  `internal/database/unioninformers/`
- `arohcp-cosmos-client/api/{coreapi,fleetapi,kubeapplierapi,metadataapi}/`,
  `arohcp-cosmos-client/apihelpers/`,
  `arohcp-cosmos-client/storage/`, `internal/database/{informers,listers}/`
- Azure client interfaces, OCM/Cluster Service adapters, desire builders,
  validation implementations, and lifecycle tests called by these controllers.

## Writer naming conventions

Use these canonical forms for writer names in the JSON output. Consistency is
critical because the codegen tool (`hack/writtenby/`) applies these names
directly into source comments.

- **Controller names**: Use the string value of the `*ControllerName` constant
  defined in the controller package (e.g. `ClusterDNSAllocation`,
  `ControlPlaneActiveVersions`, `PlacementController`). Do not abbreviate or
  paraphrase. Do not add trailing periods.
- **Frontend actions**: `Frontend {METHOD} {Resource}` with optional
  parenthetical qualifier for create-only or update-only paths.
  Examples: `Frontend PUT/PATCH Cluster`, `Frontend PUT Cluster (Create)`,
  `Frontend DELETE NodePool`.
- **Admin API actions**: `Admin API {HandlerName}` with optional parenthetical
  qualifier. Example: `Admin API RolloutVersionPinHandler (set/clear)`.
- **System/infrastructure writers**: Use a descriptive label when no controller
  name constant exists. Example: `Cosmos storage (persistence metadata)`.
- **No wildcards**: Expand wildcard references like `ClusterDeletion*
  controllers` into the individual controller names.
- **No trailing periods**: Writer names must not end with a period.
- **Parenthetical qualifiers**: When a writer only writes a field under
  specific conditions, add a parenthetical qualifier. Keep commas inside
  parentheses (they will not be split).
  Example: `Frontend PUT Cluster (Create)`.

## JSON output format

Edit the existing JSON mapping at `docs/generated/written-by-mapping.json`. The
schema is:

```json
{
  "file-relative-to-api-dir": {
    "StructTypeName": {
      "FieldName": ["WriterA", "WriterB"]
    }
  }
}
```

Concrete rules:

- **Top-level keys**: File paths relative to `arohcp-cosmos-client/api/`
  (e.g. `coreapi/types_cluster.go`).
- **Second-level keys**: Go struct type names as declared in the source
  (e.g. `ClusterCustomerProperties`).
- **Third-level keys**: Go field names (not json tag names).
- **Values**: Arrays of writer name strings. Writers within each array must be
  sorted alphabetically (Go default string ordering). This ensures
  deterministic output and avoids churn.
- **Coverage**: For each affected field list all current writers. Remove the
  entry when the field is removed or its last writer disappears. Omit empty
  writer arrays.
- **Sort keys**: Insert new keys in alphabetical order within their objects
  and preserve the ordering of unrelated entries.

Example:

```json
{
  "coreapi/types_serviceprovider_cluster.go": {
    "ServiceProviderClusterSpecVersion": {
      "AcceptedMinorVersion": [
        "AcceptControlPlaneMinorVersion"
      ]
    }
  }
}
```

## Applying annotations

After updating the mapping, run the generator from the repository root:

```bash
go run ./hack/writtenby/
```

The generator visits mapped fields only. When the last writer disappears and
the field survives, remove its mapping entry **and** delete its stale
`// Written by:` comment manually. Run the generator again and verify that
the second run produces no additional changes.

## Verification and delivery

- Cross-check each affected field's Go declaration, generated comment and
  sorted mapping against its production writers. Use the controller name
  constant or canonical endpoint name. In the PR description, record both
  SHAs and tabulate additions, removals and already-covered deltas, citing
  the source evidence for each.
- Review the net diff for unrelated edits. After regeneration, run
  `go build ./...` from `arohcp-cosmos-client/`.
- Regeneration is a documentation task. Do not change runtime behavior or
  contact live Azure/Kubernetes resources to manufacture evidence.
