# clusterByResourceGroup

## Purpose

Resolves the HCP cluster that currently exists in a resource group, so identity-seeded
(`--seed=identity`) snapshots can pin discovery to a cluster without relying on ARM request logs.
It is the Cosmos discovery filter minus the ARM-seed predicate: subscription (optional) and
resource group in, one cluster ARM resource id and its subscription id out.

`cosmosResourceSnapshots` contains change-feed and informer-list snapshots. An idle cluster created
before the window might have no in-window row, so this query scans history up to the window end
(`timestamp <= FullEndTime`). It filters to the `resources` container and selects the latest cluster
revision using the Cosmos timestamp, falling back to log time for older list rows without `_ts`.
Within the same revision second, the latest log observation wins. The selected cluster is dropped
if its snapshot is soft-deleted (`content.deletionTimestamp` set, mirroring the live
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
