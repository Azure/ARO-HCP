#!/bin/bash
set -o errexit
set -o nounset
set -o pipefail

# Function to display usage
usage() {
    echo "Usage: Set environment variables and run the script"
    echo ""
    echo "Required environment variables:"
    echo "  GLOBAL_RESOURCE_GROUP: Azure resource group containing resources to clean up"
    echo ""
    echo "Optional environment variables:"
    echo "  DRY_RUN: Set to any value to simulate deletions without actually deleting"
    echo ""
    echo "Examples:"
    echo "  # Normal cleanup"
    echo "  export GLOBAL_RESOURCE_GROUP=my-cleanup-rg"
    echo "  $0"
    echo ""
    echo "  # Dry run to see what would be deleted"
    echo "  export GLOBAL_RESOURCE_GROUP=my-cleanup-rg"
    echo "  export DRY_RUN=1"
    echo "  $0"
    exit 1
}

# Check if required environment variables are set
if [ -z "${GLOBAL_RESOURCE_GROUP:-}" ]; then
    echo "Error: GLOBAL_RESOURCE_GROUP environment variable is not set"
    usage
fi

# Check if DRY_RUN mode is enabled
if [ -n "${DRY_RUN:-}" ]; then
    echo "DRY_RUN mode enabled - will only show what would be deleted, not actually delete anything"
    DRY_RUN_MODE=true
else
    DRY_RUN_MODE=false
fi

# Function to execute or just log a command based on DRY_RUN mode
execute() {
    if [ "$DRY_RUN_MODE" = true ]; then
        echo "[DRY_RUN] Command: $*"
    else
        "$@"
    fi
}

#
#   this is the place where you want to add housekeeping logic for global resources
#   keep in mind that we don't need this housekeeping anymore once azuer deployment
#   stacks become available in EV2
#

#
#   C O N T A I N E R   A P P   J O B S
#
# oc-mirror jobs of OpenShift versions removed from imageSync.ocMirror.operatorVersionsToMirror and the retired
# acm-mirror job. The ARM deployment that created them never deletes, and the imagemirror stack does not own them.
JOB_NAME_PREFIX="${JOB_NAME_PREFIX:-}"
CONTAINER_APP_JOBS_TO_DELETE=("${JOB_NAME_PREFIX}acm-mirror" "${JOB_NAME_PREFIX}oc-mirror-4-18" "${JOB_NAME_PREFIX}oc-mirror-4-19")
# stg shared this resource group with prod before it moved to its own global subscription
if [ "$JOB_NAME_PREFIX" = "prod-" ]; then
    CONTAINER_APP_JOBS_TO_DELETE+=("stg-acm-mirror" "stg-oc-mirror-4-18" "stg-oc-mirror-4-19" "stg-oc-mirror-4-20" "stg-oc-mirror-4-21" "stg-oc-mirror-4-22")
fi
# list once so that a failed lookup fails the step instead of being read as "job does not exist"
EXISTING_JOBS="$(az resource list --resource-group "$GLOBAL_RESOURCE_GROUP" --resource-type Microsoft.App/jobs --query "[].name" --output tsv)"
for job in "${CONTAINER_APP_JOBS_TO_DELETE[@]}"; do
    if grep -qixF -- "$job" <<< "$EXISTING_JOBS"; then
        execute az resource delete --resource-group "$GLOBAL_RESOURCE_GROUP" --resource-type Microsoft.App/jobs --name "$job"
    else
        echo "Container app job '$job' does not exist in resource group '$GLOBAL_RESOURCE_GROUP', skipping."
    fi
done