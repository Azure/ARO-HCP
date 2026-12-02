# Customer-visible hosting lifetime

For a successfully provisioned cluster deleted through the normal ARM DELETE
flow, hosting usage runs from the cluster's `systemData.createdAt` to the
successful DELETE operation's `endTime`. Customers can retain the final response
from the `Azure-AsyncOperation` URL to calculate the expected hosting duration;
the billing emitter applies its quantity rounding to that duration.

The cluster deletion controller preserves the cluster's billing-document ID on
the DELETE operation before removing the cluster document. After removal,
the operation controller selects and persists one
completion timestamp, writes it as the billing document's `deletionTime`, then
publishes `Succeeded` using that same timestamp as `lastTransitionTime`. The ARM
status response exposes `lastTransitionTime` as `endTime` for terminal operations.

The records are in different Cosmos containers. Persisting the timestamp before
the final writes makes retries and lost responses reuse the same value. Successful
operation status is not published until the billing write has succeeded. The
stored billing-document ID prevents a later cluster incarnation at the same ARM
ID from receiving the old cluster's cutoff. An already established billing cutoff
is retained and used as the operation endpoint rather than extending billed usage.

Failed or expired DELETE operations, orphan cleanup, and in-flight deletions
without the new billing identity retain their existing cutoff behavior. These
paths do not establish this successful-DELETE contract. Previously emitted usage
is not recalculated.
