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
of the dashboard. Sharing is done once, by an existing editor:

```sh
TOKEN=$(az account get-access-token --resource 35e917a9-4d95-4062-9d97-5781291353b9 --query accessToken -o tsv)
curl -X PUT -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '[{"id":"<object id of the identity>","type":"user","permission":"editor"}]' \
  https://dashboards.kusto.windows.net/dashboards/<id>/permissions/members
```

(`type` must be `user` even for a service principal; the service rejects
`servicePrincipal` and `app`.)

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
