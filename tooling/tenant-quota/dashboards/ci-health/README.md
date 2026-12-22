# CI Health dashboard (Azure Data Explorer)

Definition of the CI Health dashboard over the `ServiceLogs` database
(`ciJobOutcomes`, `ciTestResults`, `ciTestNames`, `ciFailurePatterns`, `ciRunRefs`, `ciPullRequests`). The
`tenant-quota-collector dashboards` command renders it into an ADX dashboard
document (schema 52) and updates an existing dashboard with it.

```
spec.json              title, data source, data floor, time range, base query order, page order
params.json            parameters (kind, pages, values/query, harnessDefault)
notice.md              footer of every page's "About this page" tile
base/<file>.kql        base queries; {{VAR}} placeholders are filled from spec.json "vars"
kql/<page>/info.md     page description
kql/<page>/manifest.json   tile layout, visuals, cross-filters, drillthroughs, links, color rules
kql/<page>/<tile>.kql  query of each tile
checks/*.kql           DEV-only invariants run by TestDevTiles (not part of the dashboard)
out/dashboard.json     the rendered document; a test fails when it is stale
```

`{{DATA_FLOOR}}` in any KQL or markdown is replaced by `spec.json` `dataFloor`
(the first day with complete data; `ABORTED` runs are excluded everywhere).
Unknown JSON keys, a missing `.kql`, an unknown parameter kind, or a reference
to an unknown page or parameter fail the render.

## Change the dashboard

1. Edit KQL, manifests or parameters.
2. Re-render and commit the result:

   ```sh
   go run . dashboards render --out dashboards/ci-health/out/dashboard.json
   go test ./dashboards ./pkg/adxdashboard
   ```

3. Run every tile against DEV (read-only; needs a login that can query
   `ServiceLogs`). It checks that each column a tile configures exists, runs
   Test detail with a selected test, and verifies the lane invariants:

   ```sh
   ADX_DEV_TILE_CHECK=1 AZURE_TOKEN_CREDENTIALS=dev go test ./dashboards -run TestDevTiles -v
   ```

Rules learned the hard way (each is enforced by the generator or its tests):

- A query's `usedVariables` must list base queries and parameters it uses,
  transitively. The generator computes it from the identifiers in the text, so
  a query must spell the names of what it needs.
- Multi-select parameters use `includeAllOption` + `allIsNull` and default to
  `all`; test emptiness with `isempty(_x)`, not `array_length(_x)`.
- Cross-filters use `"interaction": "column"` and act on the clicked column.
- A table loses its order when `union`ed with a hint row: number the rows with
  `serialize` before the union and sort after it.
- `first`, `end` and `others` are reserved KQL words; a base query cannot nest a
  `let`.

## Deploy

```sh
# Read the stored dashboard, merge, print the document that would be sent. Writes nothing.
AZURE_TOKEN_CREDENTIALS=dev go run . dashboards deploy --dashboard-id <id> --dry-run

# Replace the dashboard content.
AZURE_TOKEN_CREDENTIALS=dev go run . dashboards deploy --dashboard-id <id>
```

`<id>` is the server id in the dashboard URL (`.../dashboards/<id>`), not the
`id` inside `out/dashboard.json`. The merge keeps the stored `id`, `eTag`,
`schema_version`, `createdBy`, `createdAt` and `embeddedApps` and replaces
everything else, so edits made in the ADX UI are overwritten (export first).
A stale eTag makes the service reject the write; run again.

The command uses the ambient Azure login. That identity must be an **editor**
of the dashboard (see below).

### Grant the CI bot editor access

The `Microsoft.Azure.ARO.HCP.DevCI.Dashboards` service group (child of
`DevCI.Unprivileged`, `../pipeline.yaml`) runs `dashboards deploy` in the
`dev-ci` postsubmit as the **OpenShift Release Bot** service principal (the DEV
bot; the INT, STG and Prod bots carry a suffix in their display name),
authenticated through `az login
--service-principal`. The dashboard id comes from `opstool.dashboards.ciHealth.id`
in `config/config-dev-ci.yaml`.

ADX dashboards have no ARM resource, so this permission is **manual, one-off and
not managed by any pipeline**. An existing editor of the dashboard (the owner)
adds the bot once, and leaves the entry in place:

```sh
ID=49688873-9554-4c68-816b-08a54574fb50                  # opstool.dashboards.ciHealth.id
# object id of the service principal whose display name is exactly "OpenShift Release Bot"
BOT=$(az ad sp list --filter "displayName eq 'OpenShift Release Bot'" --query '[].id' -o tsv)
[ "$(echo "$BOT" | wc -l)" -eq 1 ] || { echo "expected exactly one match, got: $BOT" >&2; exit 1; }
TOKEN=$(az account get-access-token --resource 35e917a9-4d95-4062-9d97-5781291353b9 --query accessToken -o tsv)

curl -sS -o /dev/null -w '%{http_code}\n' -X PUT \
  -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d "[{\"id\":\"$BOT\",\"type\":\"user\",\"permission\":\"editor\"}]" \
  "https://dashboards.kusto.windows.net/dashboards/$ID/permissions/members"      # 204 expected

# verify: the bot is listed with permission "editor"
curl -sS -H "Authorization: Bearer $TOKEN" "https://dashboards.kusto.windows.net/dashboards/$ID/permissions"
```

(`type` must be `user` even for a service principal; the service rejects
`servicePrincipal` and `app`, and does not validate the id against the
directory, so double-check the object id.) The same call works for any other
identity; replace `BOT`. A deploy by an identity that is not an editor fails
with 401/403. If the dashboard is re-imported or replaced, the new id must go
into the config and the grant must be repeated.

To check the grant without touching the rollout, log in as the bot in an
isolated profile and dry-run:

```sh
export AZURE_CONFIG_DIR=$(mktemp -d) AZURE_TOKEN_CREDENTIALS=dev
az login --service-principal -u "$AZURE_CLIENT_ID" -p "$AZURE_CLIENT_SECRET" --tenant "$AZURE_TENANT_ID" --output none
go run . dashboards deploy --dashboard-id "$ID" --dry-run
```

The dashboards service is not a supported public API. It is used because ADX
dashboards have no ARM resource or CI/CD story; if it changes, the deploy fails
loudly (non-2xx) and the dashboard keeps its last content.

## First import

There is no create call. Import `out/dashboard.json` once in ADX
(Dashboards, Import from file), share it, and use the new dashboard's id.

## Schema

`pkg/adxdashboard/schema52/` is the published schema
(`https://dataexplorer.azure.com/static/d/schema/52/`), with one edit:
`variableName` used two look-around patterns that Go's regexp cannot compile;
they are written as the equivalent `not` + `pattern` pairs.
