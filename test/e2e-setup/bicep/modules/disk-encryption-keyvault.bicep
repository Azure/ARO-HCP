// Dedicated Key Vault holding the customer-managed key for a Disk Encryption Set (DES).
//
// It is intentionally separate from the customer Key Vault created by
// customer-infra.bicep (which holds the etcd KMS key and can be private):
// - A DES requires soft delete and purge protection on its Key Vault.
// - The E2E test runner creates the DES key through the Key Vault data plane,
//   which is unreachable when the etcd Key Vault has publicNetworkAccess disabled.

@description('Cluster name used to ensure unique resource names within the resource group')
param clusterName string

@description('Soft delete retention in days (purge protection keeps the vault for this long after deletion)')
param softDeleteRetentionInDays int = 7

@description('Location for the Key Vault')
param location string = resourceGroup().location

// Key Vault names are globally unique and must be 3-24 alphanumeric/hyphen characters.
var desKeyVaultName = 'des-kv-${toLower(uniqueString(resourceGroup().id, clusterName))}'

resource desKeyVault 'Microsoft.KeyVault/vaults@2024-12-01-preview' = {
  name: desKeyVaultName
  location: location
  properties: {
    enableRbacAuthorization: true
    enableSoftDelete: true
    enablePurgeProtection: true
    softDeleteRetentionInDays: softDeleteRetentionInDays
    tenantId: subscription().tenantId
    publicNetworkAccess: 'Enabled'
    sku: {
      family: 'A'
      name: 'standard'
    }
  }
}

// Key Vault Crypto Officer: lets the test runner create the DES key.
// https://learn.microsoft.com/en-us/azure/role-based-access-control/built-in-roles/security#key-vault-crypto-officer
var keyVaultCryptoOfficerRoleId = subscriptionResourceId(
  'Microsoft.Authorization/roleDefinitions',
  '14b46e9e-c2b7-41b4-b07b-48a6ebf60603'
)

resource desKeyVaultCryptoOfficerRoleAssignment 'Microsoft.Authorization/roleAssignments@2022-04-01' = {
  name: guid(resourceGroup().id, deployer().objectId, keyVaultCryptoOfficerRoleId, desKeyVault.id)
  scope: desKeyVault
  properties: {
    principalId: deployer().objectId
    principalType: contains(deployer(), 'userPrincipalName') && !empty(deployer().userPrincipalName) ? 'User' : 'ServicePrincipal'
    roleDefinitionId: keyVaultCryptoOfficerRoleId
  }
}

output keyVaultName string = desKeyVaultName
