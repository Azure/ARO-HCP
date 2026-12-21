# clusterByResourceGroup

## Purpose

Resolves the HCP cluster that currently exists in a resource group, so identity-seeded
(`--seed=identity`) snapshots can pin discovery to a cluster without relying on ARM request logs.
It is the Cosmos discovery filter minus the ARM-seed predicate: subscription (optional) and
resource group in, one cluster ARM resource id and its subscription id out.

`cosmosResourceSnapshots` is a change feed, so a row is written only when a document changes. An
idle cluster created before the window has no in-window row, so this query scans history up to the
window end (`timestamp <= FullEndTime`) instead of within the window. Because that scan sees every
historical revision, each cluster is collapsed to its latest snapshot (`arg_max` on `content._ts`)
and dropped when that snapshot is soft-deleted (`content.deletionTimestamp` set, mirroring the live
`NOT IS_DEFINED(c.deletionTimestamp)` storage filter). A resource group that once held a deleted
cluster therefore does not resolve a stale id or report historical ids as ambiguous.

The subscription filter is applied only when a subscription was supplied. Without it the lookup is
resource-group-only, which is how `from-resource` works when the caller passes just
`--resource-group`.

## What to Look For

Exactly one row. Zero rows means no HCP cluster existed in that scope at or before the window end
(wrong subscription or resource group, or the cluster was created later). More than one row means
the resource group holds several clusters: narrow with `--subscription`, or select one explicitly
with `--cluster-resource-id`.
