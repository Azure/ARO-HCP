# hypershift / hostedClusterMetadata

## Summary

Resolves the HostedCluster namespace and name on the management cluster from the management cluster content datadump.

Identity-seeded runs (`--seed=identity`) scan `cosmosResourceSnapshots` history up to the window end
rather than within the window, since it is a change feed — otherwise an idle cluster with no
in-window readdesire changes yields no metadata and every dependent `hypershift/*` query returns
nothing. Because that scan can span a delete and recreate under the same ARM resource id, whose
readdesires carry different namespaces and names, the rows are collapsed to the latest snapshot and
dropped when soft-deleted.

## What to Look For

If the RP Backend has collected the HostedCluster through ReadDesires, its
namespace and name should resolve.

| hostedClusterNamespace                          | hostedClusterName |
|-------------------------------------------------|-------------------|
| ocm-arohcpci01-2qa8i5btptoebe3jthlllaecau6mcmpa | ea-cluster        |

## Where to Go Next

If this query is empty, check the backend resource-controller conditions and
ReadDesire state collection.
