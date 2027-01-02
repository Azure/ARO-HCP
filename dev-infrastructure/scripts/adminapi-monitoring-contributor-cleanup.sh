#!/bin/bash
#
# Temporary migration (ARO-30656): remove after rollout.
#
# Deletes the Monitoring Contributor role assignment that the removed
# adminapi-apr-assignment ARM step granted to the Admin API managed
# identity on the shared regional resource group.
#
# TODO(ARO-30656): remove this script and its pipeline step once every
# deployed environment has run it once.

set -euo pipefail

: "${SUBSCRIPTION_ID:?SUBSCRIPTION_ID must be set}"
: "${RESOURCE_GROUP:?RESOURCE_GROUP must be set}"
: "${ADMIN_API_PRINCIPAL_ID:?ADMIN_API_PRINCIPAL_ID must be set}"

SCOPE="/subscriptions/${SUBSCRIPTION_ID}/resourceGroups/${RESOURCE_GROUP}"
# Monitoring Contributor
ROLE_ID="749f88d5-cbae-40b8-bcfc-e573ddc772fa"

# List first and delete by assignment ID: deleting by assignee/role/scope
# directly fails when no assignment exists, which would break the
# idempotency the rollout relies on.
ASSIGNMENT_IDS=$(az role assignment list \
    --subscription "${SUBSCRIPTION_ID}" \
    --assignee-object-id "${ADMIN_API_PRINCIPAL_ID}" \
    --role "${ROLE_ID}" \
    --scope "${SCOPE}" \
    --query "[].id" \
    -o tsv \
    --only-show-errors)

if [ -z "${ASSIGNMENT_IDS}" ]; then
    echo "No Monitoring Contributor assignment for ${ADMIN_API_PRINCIPAL_ID} on ${SCOPE}; nothing to do"
    exit 0
fi

for id in ${ASSIGNMENT_IDS}; do
    echo "Deleting role assignment ${id}"
    az role assignment delete --ids "${id}" --only-show-errors
done

echo "Removed Monitoring Contributor access for ${ADMIN_API_PRINCIPAL_ID} on ${SCOPE}"
