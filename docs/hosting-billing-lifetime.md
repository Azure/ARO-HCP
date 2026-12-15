# Customer-visible hosting lifetime

For a successfully provisioned cluster whose DELETE operation records an explicit
billing-document link, hosting usage runs from `systemData.createdAt` to the
successful DELETE operation's `endTime`. Customers can retain the final response
from the `Azure-AsyncOperation` URL to calculate their expected hosting duration,
subject to the billing emitter's quantity rounding.

The frontend copies the cluster's `billingDocumentCosmosID` onto the DELETE
operation in the transaction that creates the operation and marks the cluster
deleting. An absent link remains absent: it is not inferred from the cluster UID
or ARM resource ID. This also applies to the shared subscription-deletion path.

The cluster deletion controller is unchanged: it records the billing cutoff and
then removes the cluster document. After observing removal, the operation
controller reads the explicitly linked billing document through its lister and
publishes success using `deletionTime` as `lastTransitionTime`, exposed by ARM as
`endTime`. It never writes billing state. The saved ID identifies the original
billing document even after the cluster document disappears.

If the link is absent (including legacy operations), completion uses the current
time, as before. If a link is present but its document or cutoff has not reached
the cache, completion retries rather than substituting a different timestamp.
Linked resource/subscription identity must match. A mismatch fails the operation
with an internal-server error; retrying cannot repair an invalid link. Retries
after cache lag reuse the established billing cutoff, even if it predates a
retried DELETE request.

Existing cutoffs and previously emitted usage are not rewritten. This change
exposes the billing service's existing endpoint to the customer; it does not
change when the deletion controller stops billing.
