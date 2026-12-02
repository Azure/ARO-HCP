# Customer-visible hosting lifetime

For a successfully provisioned cluster deleted through the normal ARM DELETE
flow, hosting usage runs from `systemData.createdAt` to the successful DELETE
operation's `endTime`. Customers can retain the final response from the
`Azure-AsyncOperation` URL to calculate their expected hosting duration, subject
to the billing emitter's quantity rounding.

The cluster deletion controller remains responsible for deciding when cleanup is
finished. Its final handler records that time on the active DELETE operation,
writes the same value to the billing document's `deletionTime`, then deletes the
cluster document. On retry it reads and reuses the recorded time.

The operation controller observes that the cluster is gone and publishes success
using the recorded time as `lastTransitionTime`, exposed by ARM as `endTime`.
It does not read or write billing documents. The timestamp describes cleanup
completion, not when a later poll or notification observes success.

The operation and billing documents live in different Cosmos containers. Saving
the timestamp before stopping billing ensures that retries and lost responses do
not move the cutoff. Billing must be stopped before the cluster is removed.

Failed or expired DELETE operations, orphan cleanup, and legacy deletions without
a recorded completion time retain their existing behavior. Existing billing
cutoffs are never overwritten and previously emitted usage is not recalculated;
these fallback paths do not establish the successful-DELETE timestamp contract.
