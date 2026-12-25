---
name: cleanup-orphaned-sal
description: Use when a resource group in the ARO-HCP dev subscription cannot be deleted because an orphaned RedHatOpenShift service association link (SAL) remains after HCP cluster deletion.
---

# Clean Up Resource Groups Blocked by Orphaned Service Association Links

A `RedHatOpenShift` service association link can remain on a VNet integration subnet after its HCP cluster is deleted. A link with `allowDelete: false` blocks subnet, VNet, and resource group deletion with `InUseSubnetCannotBeDeleted`. Deleting the link requires the RP's first-party application identity.

## 1. Confirm the target and find the blocking link

From the existing user CLI session, set `TARGET_SUBSCRIPTION` to the verified dev subscription ID and `TARGET_RG` to the resource group the user asked to delete. Check the group ID and review the failed VNet deletions. Increase the activity log lookback if the failure is older than 24 hours.

```bash
az group show --subscription "$TARGET_SUBSCRIPTION" -g "$TARGET_RG" --query id -o tsv
az monitor activity-log list --subscription "$TARGET_SUBSCRIPTION" -g "$TARGET_RG" \
  --status Failed --offset 1d \
  --query "reverse(sort_by([?operationName.value=='Microsoft.Network/virtualNetworks/delete'], &eventTimestamp))[].properties.statusMessage" \
  -o json
```

Find the exact `serviceAssociationLinks/RedHatOpenShift` ID in the failure and confirm it belongs to the target subscription and group. Set `TARGET_VNET` and `TARGET_SUBNET` from that ID. Read the subnet and confirm the link is still present before proceeding.

```bash
az network vnet subnet show --subscription "$TARGET_SUBSCRIPTION" -g "$TARGET_RG" \
  --vnet-name "$TARGET_VNET" -n "$TARGET_SUBNET" \
  --query '{id:id,links:serviceAssociationLinks}' -o json
```

## 2. Verify HCP ownership through the dev RP

Query the frontend of each dev RP deployment that can serve the subscription. Use the direct frontend access documented in [HCP cluster creation flow](../../../docs/ops/hcp-cluster-creation-flow.md#port-forward-to-the-rp-frontend). Send this GET to the frontend, substituting the verified subscription ID for `{subscriptionId}`.

```text
GET /subscriptions/{subscriptionId}/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters?api-version=2025-12-23-preview
```

Follow all `nextLink` pages. Compare the full subnet ID case-insensitively with each cluster's `properties.platform.vnetIntegrationSubnetId` and `properties.platform.subnetId`. Include clusters in other resource groups and clusters still deleting. The generic ARM inventory does not cover dev clusters created directly through the frontend.

If any cluster still owns the subnet, finish its normal RP deletion first. Stop if any relevant deployment or page cannot be checked, or if the subnet owner is uncertain. Before deleting the resource group, also verify it contains no live HCP clusters or resources still needed by another cluster.

## 3. Remove the verified orphaned link

Set `SAL_ID` to the exact link ID returned by the subnet query. Use the dev service Key Vault subscription for `DEV_KEY_VAULT_SUBSCRIPTION` and the top-level `firstPartyAppClientId` and `tenantId` from `config/rendered/dev/<env>/<region>.yaml` for `FPA_CLIENT_ID` and `FPA_TENANT_ID`. Recheck ownership immediately before deletion.

Run the whole block in one Bash session. The subshell keeps the credentials and Azure CLI session in a private temporary directory and removes them when it exits, including after a command failure or interrupt.

```bash
(
  set -eu
  shopt -s nocasematch
  expected_sal_id="/subscriptions/${TARGET_SUBSCRIPTION:?}/resourceGroups/${TARGET_RG:?}/providers/Microsoft.Network/virtualNetworks/${TARGET_VNET:?}/subnets/${TARGET_SUBNET:?}/serviceAssociationLinks/RedHatOpenShift"
  if [[ ${SAL_ID:?} != "$expected_sal_id" ]]; then
    printf '%s\n' 'The SAL ID does not match the verified target subnet.' >&2
    exit 1
  fi
  : "${DEV_KEY_VAULT_SUBSCRIPTION:?}" "${FPA_CLIENT_ID:?}" "${FPA_TENANT_ID:?}"

  umask 077
  fpa_dir=$(mktemp -d "${TMPDIR:-/tmp}/aro-hcp-fpa.XXXXXXXX")
  trap 'rm -rf -- "$fpa_dir"' EXIT
  trap 'exit 129' HUP
  trap 'exit 130' INT
  trap 'exit 143' TERM

  az keyvault secret download --subscription "$DEV_KEY_VAULT_SUBSCRIPTION" \
    --vault-name aro-hcp-dev-svc-kv --name firstPartyCert2 \
    --file "$fpa_dir/fpa.pfx" --encoding base64
  openssl pkcs12 -passin pass: -in "$fpa_dir/fpa.pfx" -out "$fpa_dir/fpa.pem" -nodes

  export AZURE_CONFIG_DIR="$fpa_dir/azure"
  az login --service-principal --username "$FPA_CLIENT_ID" \
    --certificate "$fpa_dir/fpa.pem" --tenant "$FPA_TENANT_ID" --output none
  az rest --subscription "$TARGET_SUBSCRIPTION" --method DELETE \
    --url "$SAL_ID?api-version=2021-08-01"
)
```

## 4. Verify the link is gone and delete the resource group

Repeat the subnet query from step 1 in the user session until a successful response shows the exact `RedHatOpenShift` link ID is absent. If the subnet query fails or the link persists, stop and investigate before deleting the resource group.

```bash
az group delete --subscription "$TARGET_SUBSCRIPTION" -g "$TARGET_RG" --yes --no-wait
az group wait --subscription "$TARGET_SUBSCRIPTION" --deleted -g "$TARGET_RG"
az group exists --subscription "$TARGET_SUBSCRIPTION" -n "$TARGET_RG"
```

The last command should return `false`. For multiple groups, repeat the checks and cleanup for each group. For int, stage, and prod, open an Azure support request.
