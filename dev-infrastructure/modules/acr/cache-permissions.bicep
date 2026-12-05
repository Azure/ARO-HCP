/*
Grants the system identity of each ACR cache credential set read access to its
pull secrets in the KV. The credential sets are created by cache.bicep.
*/

@description('Name of the ACR that holds the credential sets')
param acrName string

@description('Name of the KV that contains the pull secrets for ACR caching')
param keyVaultName string

@description('Names of the credential sets (one per cache rule) to grant access to')
param credentialSetNames string[]

resource acrResource 'Microsoft.ContainerRegistry/registries@2023-11-01-preview' existing = {
  name: acrName
}

resource keyVault 'Microsoft.KeyVault/vaults@2026-02-01' existing = {
  name: keyVaultName
}

resource cachePullCredential 'Microsoft.ContainerRegistry/registries/credentialSets@2023-01-01-preview' existing = [
  for name in credentialSetNames: {
    name: name
    parent: acrResource
  }
]

// Same role assignment name as the one cache.bicep used to create, so existing
// assignments are updated in place.
resource secretAccessPermission 'Microsoft.Authorization/roleAssignments@2022-04-01' = [
  for (name, i) in credentialSetNames: {
    scope: keyVault
    name: guid(keyVault.id, 'quayPullSecrets', 'read', name, acrName)
    properties: {
      roleDefinitionId: subscriptionResourceId(
        'Microsoft.Authorization/roleDefinitions/',
        '4633458b-17de-408a-b874-0445c86b69e6'
      )
      principalId: cachePullCredential[i].identity.principalId
      principalType: 'ServicePrincipal'
    }
  }
]
