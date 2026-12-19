# KMS Plugin Identity

This operator has a **single** identity: a control plane identity used by
the Azure KMS plugin that runs next to the hosted kube-apiserver. It does
not have a data plane identity. The identity is `OnEnablement`: it is
only required when the cluster enables etcd data encryption with a
customer-managed key (`etcd.dataEncryption.keyManagementMode: CustomerManaged`).

## Why This Operator Is Needed

ARO HCP currently requires customer-managed etcd encryption rather than
providing a platform-managed default. The kube-apiserver uses
envelope encryption through the **KMS v2** API. Each object is encrypted
with a data encryption key (DEK), and the DEK is in turn encrypted with a
key-encryption key (KEK) that stays in the customer's Azure Key Vault and
never leaves it. The **Azure KMS plugin** is the component that performs
those KEK operations against Key Vault on behalf of the kube-apiserver.

## Architecture: What This Identity Actually Does

- **Where it runs:** next to the kube-apiserver in the hosted control plane
namespace on the management cluster, as part of the Hosted Control
Plane. One plugin instance serves the active key used to encrypt new
data. During a key rotation, a second instance serves the previous key
so existing data can still be read.
- **Key Vault calls:** the plugin only calls **Encrypt** and **Decrypt** on
the configured Key Vault key (vault name, key name and key version). With
KMS v2, the kube-apiserver reuses one DEK for many writes, so Encrypt is
called when a new DEK is generated (for example at startup or after a key
change), not on every write. The health checks also run an Encrypt and
Decrypt round trip, so these calls happen continuously.
- **Key rotation:** both the active and previous keys must be in the
**same** Key Vault, so one role assignment covers both.

## Control Plane RBAC Permissions

For the default `keyVaultType: KeyVault`, the identity uses the Azure built-in
role **Key Vault Crypto User** (`12338af0-0e69-4776-bea7-57ae8d297424`),
which only has `dataActions`. The Key Vault must use the **Azure RBAC**
permission model (not access policies).

For `keyVaultType: ManagedHSM` (OpenShift 4.22+), grant the KMS identity
**Managed HSM Crypto User** through the HSM's local data-plane RBAC at
`/keys/<key-name>`. An Azure RBAC `Key Vault Crypto User` assignment does
not authorize Managed HSM key operations. As with Key Vault, the plugin
only uses the key's encrypt and decrypt operations.

The permission table below describes the Key Vault configuration.

| #   | Azure RBAC Permission (DataAction)                                                          | Semantic Meaning                                                                                                                                                    | Used?   | Scope                                    |
| --- | ------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------- | ---------------------------------------- |
| 1   | `Microsoft.KeyVault/vaults/keys/encrypt/action`                                             | Encrypt a DEK with the KEK. Called by the plugin when a new DEK is generated and on health checks.                                                                  | **Yes** | Key Vault in the customer resource group |
| 2   | `Microsoft.KeyVault/vaults/keys/decrypt/action`                                             | Decrypt a DEK with the KEK so the kube-apiserver can read encrypted objects, and on health checks. Called by both the active-key and previous-key plugin instances. | **Yes** | Key Vault in the customer resource group |
| 3   | `Microsoft.KeyVault/vaults/keys/read`                                                       | Read key metadata/public material.                                                                                                                                  | No      | Key Vault in the customer resource group |
| 4   | `Microsoft.KeyVault/vaults/keys/wrap/action` `Microsoft.KeyVault/vaults/keys/unwrap/action` | Wrap/unwrap a key with the KEK. The plugin uses Encrypt/Decrypt instead.                                                                                            | No      | Key Vault in the customer resource group |
| 5   | `Microsoft.KeyVault/vaults/keys/sign/action` `Microsoft.KeyVault/vaults/keys/verify/action` | Sign/verify a digest with the key.                                                                                                                                  | No      | Key Vault in the customer resource group |
| 6   | `Microsoft.KeyVault/vaults/keys/backup/action`                                              | Download an encrypted backup of the key.                                                                                                                            | No      | Key Vault in the customer resource group |
| 7   | `Microsoft.KeyVault/vaults/keys/update/action`                                              | Update key attributes and release policy.                                                                                                                           | No      | Key Vault in the customer resource group |

> Source: built-in role definition (`az role definition list --name 12338af0-0e69-4776-bea7-57ae8d297424`).
> The DEV custom role "Azure Red Hat OpenShift KMS Plugin - Dev" in
> [`dev-infrastructure/configurations/dev-operator-roles.tmpl.bicepparam`](../../dev-infrastructure/configurations/dev-operator-roles.tmpl.bicepparam)
> copies the same 9 dataActions, but `internal/azure/cluster_scoped_identities_config.go`
> references the built-in role in both DEV and Public.

## See Also

- [Operator Identities Index](README.md)
- [`internal/azure/cluster_scoped_identities_config.go`](../../internal/azure/cluster_scoped_identities_config.go)
- [Key Vault Crypto User built-in role](https://learn.microsoft.com/azure/role-based-access-control/built-in-roles/security#key-vault-crypto-user)
