# backend / resourceInternalId

## Summary

Resolves the Clusters Service internal ID for a resource from the backend datadump, linking the ARM resource to its CS representation.

Identity-seeded runs (`--seed=identity`) scan `cosmosResourceSnapshots` history up to the window end
rather than within the window, since it is a change feed — otherwise an idle cluster with no
in-window changes yields no internal ID and every dependent `clustersService/*` query returns
nothing. Because that scan can span a delete and recreate under the same ARM resource id, the rows
are collapsed to the latest snapshot and dropped when soft-deleted, so the current internal id wins
over a stale one.

## What to Look For

A URI referring to the Clusters Service API related to this document.

## Where to Go Next

If this does not exist, check `conditions/backend/resourceControllerConditions.md` to see why a Clusters Service document was not created.
