#!/bin/bash

set -o errexit
set -o nounset
set -o pipefail

# Usage: RESOURCE_GROUP=<resource-group-name> KUSTO_INSTANCE=<kusto-instance-name> REGION=<region> [DRY_RUN=true] ./delete.kusto.instance.sh
#
# Deletes a region's Kusto instance and then its resource group, which also holds the
# action groups and alerts that the geography pipeline deploys next to the instance.
# If the region keeps using Kusto, for example to recreate an instance that failed to
# deploy with a different SKU, run these pipelines for the region afterwards, in order:
#   - geography-pipeline.yaml recreates the instance, its databases, action groups and alerts,
#   - region-pipeline.yaml recreates REGION's data connections,
#   - svc-pipeline.yaml and mgmt-pipeline.yaml grant their clusters access to the databases.
#
# Regions can share a Kusto instance and its resource group, so nothing is deleted unless:
#   - the instance is located in REGION (the eastus2euap rollout uses an instance in eastus2),
#   - every data connection other than REGION's own reads from a source that no longer exists,
#   - the resource group holds no other Kusto instance and has no locks.
#
# Environment variables:
#   RESOURCE_GROUP               - Resource group of the Kusto instance (required)
#   KUSTO_INSTANCE               - Name of the Kusto instance (required)
#   REGION                       - Region to delete the Kusto instance for (required)
#   AUDIT_LOGS_DATA_CONNECTION   - Names of REGION's own data connections, which do not
#   ALERT_EVENTS_DATA_CONNECTION   block the deletion (optional)
#   MAESTRO_MQTT_DATA_CONNECTION
#   DRY_RUN                      - Set to 'true' to preview actions without deleting (optional, default: false)

KUSTO_API_VERSION="2024-04-13"

usage() {
    echo "Usage: RESOURCE_GROUP=<resource-group-name> KUSTO_INSTANCE=<kusto-instance-name> REGION=<region> [DRY_RUN=true] ./delete.kusto.instance.sh"
}

if [[ -z "${RESOURCE_GROUP:-}" ]]; then
    echo "Error: RESOURCE_GROUP environment variable is required"
    usage
    exit 1
fi

if [[ -z "${KUSTO_INSTANCE:-}" ]]; then
    echo "Error: KUSTO_INSTANCE environment variable is required"
    usage
    exit 1
fi

if [[ -z "${REGION:-}" ]]; then
    echo "Error: REGION environment variable is required"
    usage
    exit 1
fi

DRY_RUN="${DRY_RUN:-false}"

# Function to log actions
log() {
    local level="$1"
    shift
    local message="$*"
    case "$level" in
        INFO) echo "(i) $message" ;;
        WARN) echo "(w) $message" ;;
        ERROR) echo "(!) $message" ;;
        SUCCESS) echo "(o) $message" ;;
        STEP) echo "(~) $message" ;;
    esac
}

# Azure returns locations as names (eastus2) or display names (East US 2).
normalize_location() {
    local location="${1,,}"
    echo "${location// /}"
}

# Mirrors isKustoOwnerRegion in the geography action group and Kusto monitoring templates.
is_owner_region() {
    local location
    location="$(normalize_location "$1")"
    [[ "$location" == "$REGION" ]] || [[ "$REGION" == "eastus2euap" && "$location" == "eastus2" ]]
}

is_own_data_connection() {
    local name="${1,,}" own
    for own in "${AUDIT_LOGS_DATA_CONNECTION:-}" "${ALERT_EVENTS_DATA_CONNECTION:-}" "${MAESTRO_MQTT_DATA_CONNECTION:-}"; do
        if [[ -n "$own" && "$name" == "${own,,}" ]]; then
            return 0
        fi
    done
    return 1
}

# Prints the result of the JMESPath query for every page of the list at the URL, because
# az rest does not follow nextLink.
list_pages() {
    local url="$1" query="$2" page
    while [[ -n "$url" ]]; do
        # The first line is the link to the next page, which is empty on the last page.
        page="$(az rest --method get --url "$url" --query "[nextLink || '', ${query}][]" --output tsv)" || return 1
        url="$(head -n 1 <<<"$page")"
        tail -n +2 <<<"$page"
    done
}

# Prints "<data connection ID><TAB><source resource ID>" for every data connection of the instance.
list_data_connections() {
    local cluster_id="$1" database_ids database_id
    database_ids="$(list_pages "${cluster_id}/databases?api-version=${KUSTO_API_VERSION}" "value[].id")" || return 1
    while IFS= read -r database_id; do
        if [[ -z "$database_id" ]]; then
            continue
        fi
        list_pages "${database_id}/dataConnections?api-version=${KUSTO_API_VERSION}" \
            "value[].[id, properties.eventHubResourceId || properties.iotHubResourceId || properties.cosmosDbAccountResourceId || properties.storageAccountResourceId || '']" || return 1
    done <<<"$database_ids"
}

# Prints "exists" or "deleted", or the error when the state of the resource cannot be determined.
# Event Hubs answers EntityNotFound for a deleted event hub whose namespace still exists.
resource_state() {
    local output
    if output="$(az resource show --ids "$1" --query id --output tsv 2>&1)"; then
        echo "exists"
    elif grep -q -E '\((ResourceNotFound|ResourceGroupNotFound|ParentResourceNotFound|EntityNotFound)\)' <<<"$output"; then
        echo "deleted"
    else
        echo "$output"
    fi
}

REGION="$(normalize_location "$REGION")"

echo "🧹 Starting deletion of Kusto instance '$KUSTO_INSTANCE' and resource group '$RESOURCE_GROUP' for region '$REGION'"
if [[ "$DRY_RUN" == "true" ]]; then
    echo "🔍 DRY RUN MODE - No resources will actually be deleted"
fi

rg_exists="$(az group exists --name "$RESOURCE_GROUP" --output tsv)"
if [[ "$rg_exists" != "true" ]]; then
    log SUCCESS "Resource group '$RESOURCE_GROUP' does not exist, nothing to delete"
    exit 0
fi

log STEP "Checking that resource group '$RESOURCE_GROUP' only serves region '$REGION'"
blockers=()
cluster_id=""

clusters="$(az resource list --resource-group "$RESOURCE_GROUP" --resource-type "Microsoft.Kusto/clusters" \
    --query "[].[name, id, location]" --output tsv)"
while IFS=$'\t' read -r name id location; do
    if [[ -z "$name" ]]; then
        continue
    fi
    if [[ "${name,,}" != "${KUSTO_INSTANCE,,}" ]]; then
        blockers+=("the resource group also holds Kusto instance '$name'")
        continue
    fi
    cluster_id="$id"
    if ! is_owner_region "$location"; then
        blockers+=("Kusto instance '$name' is located in '$location', so it belongs to another region")
    fi
done <<<"$clusters"

if [[ -n "$cluster_id" ]]; then
    if ! data_connections="$(list_data_connections "$cluster_id")"; then
        log ERROR "Failed to list the data connections of Kusto instance '$KUSTO_INSTANCE'"
        exit 1
    fi
    while IFS=$'\t' read -r data_connection_id source_id; do
        if [[ -z "$data_connection_id" ]]; then
            continue
        fi
        data_connection="${data_connection_id##*/}"
        if is_own_data_connection "$data_connection"; then
            log INFO "Data connection '$data_connection' belongs to region '$REGION'"
            continue
        fi
        if [[ -z "$source_id" ]]; then
            blockers+=("data connection '$data_connection' has no source to check")
            continue
        fi
        state="$(resource_state "$source_id")"
        case "$state" in
            deleted) log INFO "Data connection '$data_connection' reads from deleted source '$source_id'" ;;
            exists) blockers+=("data connection '$data_connection' reads from existing source '$source_id'") ;;
            *) blockers+=("could not check source '$source_id' of data connection '$data_connection': $state") ;;
        esac
    done <<<"$data_connections"
else
    log WARN "Kusto instance '$KUSTO_INSTANCE' not found in resource group '$RESOURCE_GROUP'"
    rg_location="$(az group show --name "$RESOURCE_GROUP" --query location --output tsv)"
    if ! is_owner_region "$rg_location"; then
        blockers+=("the resource group is located in '$rg_location', so it belongs to another region")
    fi
fi

locks="$(az lock list --resource-group "$RESOURCE_GROUP" --query "[].id" --output tsv)"
while read -r lock; do
    if [[ -n "$lock" ]]; then
        blockers+=("lock '$lock'")
    fi
done <<<"$locks"

if (( ${#blockers[@]} > 0 )); then
    log ERROR "Refusing to delete resource group '$RESOURCE_GROUP' for region '$REGION':"
    for blocker in "${blockers[@]}"; do
        log ERROR "  - $blocker"
    done
    exit 1
fi

if [[ "$DRY_RUN" == "true" ]]; then
    log INFO "Listing all resources in resource group '$RESOURCE_GROUP':"
    az resource list --resource-group "$RESOURCE_GROUP" --query "[].{Name:name, Type:type}" --output table
    if [[ -n "$cluster_id" ]]; then
        log INFO "[DRY RUN] Would delete Kusto instance: $KUSTO_INSTANCE"
    fi
    log INFO "[DRY RUN] Would delete resource group: $RESOURCE_GROUP"
    exit 0
fi

if [[ -n "$cluster_id" ]]; then
    log STEP "Deleting Kusto instance: $KUSTO_INSTANCE"
    if ! az resource delete --ids "$cluster_id" --output none; then
        log ERROR "Failed to delete Kusto instance: $KUSTO_INSTANCE"
        exit 1
    fi
    log SUCCESS "Deleted Kusto instance: $KUSTO_INSTANCE"
fi

log STEP "Deleting resource group: $RESOURCE_GROUP"
if ! az group delete --name "$RESOURCE_GROUP" --yes --output none; then
    log ERROR "Failed to delete resource group: $RESOURCE_GROUP"
    exit 1
fi
log SUCCESS "Deleted resource group: $RESOURCE_GROUP"
