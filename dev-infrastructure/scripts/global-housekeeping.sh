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
    echo "  GLOBAL_KEY_VAULT: global Key Vault to delete retired secrets from"
    echo ""
    echo "Optional environment variables:"
    echo "  RETIRED_KEY_VAULT_SECRETS: Comma-separated names (no spaces) of secrets to delete from GLOBAL_KEY_VAULT"
    echo "  RETIRED_ACR_CACHE_RULES: Comma-separated names (no spaces) of SVC ACR cache rules to delete,"
    echo "                           together with their credential sets"
    echo "  SVC_ACR_NAME: SVC ACR to delete RETIRED_ACR_CACHE_RULES from (required with it)"
    echo "  JOB_NAME_PREFIX: Environment prefix of the Container App job names (e.g. int-), empty for dev"
    echo "  DRY_RUN: Set to any value to simulate deletions without actually deleting"
    echo ""
    echo "Examples:"
    echo "  # Normal cleanup"
    echo "  export GLOBAL_RESOURCE_GROUP=my-cleanup-rg"
    echo "  export GLOBAL_KEY_VAULT=my-global-kv"
    echo "  $0"
    echo ""
    echo "  # Dry run to see what would be deleted"
    echo "  export GLOBAL_RESOURCE_GROUP=my-cleanup-rg"
    echo "  export GLOBAL_KEY_VAULT=my-global-kv"
    echo "  export DRY_RUN=1"
    echo "  $0"
    exit 1
}

# Check if required environment variables are set
if [ -z "${GLOBAL_RESOURCE_GROUP:-}" ]; then
    echo "Error: GLOBAL_RESOURCE_GROUP environment variable is not set"
    usage
fi
if [ -z "${GLOBAL_KEY_VAULT:-}" ]; then
    echo "Error: GLOBAL_KEY_VAULT environment variable is not set"
    usage
fi
# Key Vault secret names contain only letters, digits and hyphens.
retired_secrets_pattern='^[0-9A-Za-z-]+(,[0-9A-Za-z-]+)*$'
if [[ -n "${RETIRED_KEY_VAULT_SECRETS:-}" && ! "${RETIRED_KEY_VAULT_SECRETS}" =~ ${retired_secrets_pattern} ]]; then
    echo "Error: RETIRED_KEY_VAULT_SECRETS must be comma-separated Key Vault secret names (letters, digits and hyphens)"
    usage
fi
# ACR cache rule and credential set names follow the same character set.
if [[ -n "${RETIRED_ACR_CACHE_RULES:-}" && ! "${RETIRED_ACR_CACHE_RULES}" =~ ${retired_secrets_pattern} ]]; then
    echo "Error: RETIRED_ACR_CACHE_RULES must be comma-separated ACR cache rule names (letters, digits and hyphens)"
    usage
fi
if [[ -n "${RETIRED_ACR_CACHE_RULES:-}" && -z "${SVC_ACR_NAME:-}" ]]; then
    echo "Error: SVC_ACR_NAME environment variable is not set"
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
#   A C R   C A C H E   R U L E S
#
# The ACR deployment is incremental: dropping a cache.bicep module from global-acr.bicep stops
# managing its cache rule, but the rule and its credential set stay deployed until they are
# deleted here. The cache rule references its credential set, so delete the rule first.
# Deleting the credential set deletes its system-assigned identity and leaves the Key Vault role
# assignment that identity held behind. globalMSI has no Microsoft.Authorization/roleAssignments/
# delete, so housekeeping cannot remove it; the cleanup-sweeper shared-leftovers workflow deletes
# role assignments whose principal no longer exists (see docs/ci/cleanup.md).
if [ -n "${RETIRED_ACR_CACHE_RULES:-}" ]; then
    IFS=',' read -r -a retired_cache_rules <<< "${RETIRED_ACR_CACHE_RULES}"
    # List once so that a failed lookup fails the step instead of being read as "already absent".
    existing_cache_rules="$(az acr cache list --registry "${SVC_ACR_NAME}" --query "[].name" --output tsv)"
    existing_credential_sets="$(az acr credential-set list --registry "${SVC_ACR_NAME}" --query "[].name" --output tsv)"
    for cache_rule in "${retired_cache_rules[@]}"; do
        if grep -qxF "${cache_rule}" <<< "${existing_cache_rules}"; then
            echo "Deleting retired cache rule ${cache_rule} from ACR ${SVC_ACR_NAME}"
            execute az acr cache delete --registry "${SVC_ACR_NAME}" --name "${cache_rule}" --yes
        else
            echo "Retired cache rule ${cache_rule} is already absent from ACR ${SVC_ACR_NAME}"
        fi
        if ! grep -qxF "${cache_rule}" <<< "${existing_credential_sets}"; then
            echo "Retired credential set ${cache_rule} is already absent from ACR ${SVC_ACR_NAME}"
            continue
        fi
        echo "Deleting retired credential set ${cache_rule} from ACR ${SVC_ACR_NAME}"
        execute az acr credential-set delete --registry "${SVC_ACR_NAME}" --name "${cache_rule}" --yes
    done
fi

#
# The SecretSync step only writes the secrets declared in data/encryptedsecrets.yaml, so a secret
# removed from that file keeps its copy in the vault until it is deleted here (soft delete).
# Retired secrets are deleted after the cache rules above so no cache rule is left authenticating
# with a secret that no longer exists.
if [ -n "${RETIRED_KEY_VAULT_SECRETS:-}" ]; then
    IFS=',' read -r -a retired_secrets <<< "${RETIRED_KEY_VAULT_SECRETS}"
    existing_secrets="$(az keyvault secret list --vault-name "${GLOBAL_KEY_VAULT}" --query "[].name" --output tsv)"
    for secret in "${retired_secrets[@]}"; do
        if ! grep -qxF "${secret}" <<< "${existing_secrets}"; then
            echo "Retired secret ${secret} is already absent from Key Vault ${GLOBAL_KEY_VAULT}"
            continue
        fi
        echo "Deleting retired secret ${secret} from Key Vault ${GLOBAL_KEY_VAULT}"
        execute az keyvault secret delete --vault-name "${GLOBAL_KEY_VAULT}" --name "${secret}" --output none
    done
fi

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
