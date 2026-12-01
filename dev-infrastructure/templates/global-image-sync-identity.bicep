/*
Identity of the oc-mirror jobs deployed by global-image-sync.bicep, and its
access to the ACRs and the pull secret.

Kept out of that deployment stack on purpose: the INT/STG/PROD deploy role
cannot delete role assignments, so a stack that drops one fails its rollout. The identity
lives here too because the jobs need its role assignments before they start.
*/

@description('Azure Region Location')
param location string

@description('Specifies the name of the user assigned managed identity.')
param imageSyncManagedIdentity string = 'image-sync'

@description('Resource group of the ACR containerapps will get permissions on')
param acrResourceGroup string

@description('Name of the service component ACR registry')
param svcAcrName string

@description('Name of the OCP ACR registry')
param ocpAcrName string

@description('Name of the keyvault where the pull secret is stored')
param keyVaultName string

@description('The name of the pull secret for the oc-mirror job')
param ocpPullSecretName string

resource uami 'Microsoft.ManagedIdentity/userAssignedIdentities@2023-01-31' = {
  name: imageSyncManagedIdentity
  location: location
}

module acrPushPullPermissions '../modules/acr/acr-permissions.bicep' = [
  for acrName in [svcAcrName, ocpAcrName]: {
    name: '${imageSyncManagedIdentity}-${acrName}-acr-pushpull'
    scope: resourceGroup(acrResourceGroup)
    params: {
      principalIds: [uami.properties.principalId]
      grantPushAccess: true
      grantPullAccess: true
      acrName: acrName
    }
  }
]

module pullSecretPermission '../modules/keyvault/keyvault-secret-access.bicep' = [
  for secretName in [ocpPullSecretName]: {
    name: guid(imageSyncManagedIdentity, location, keyVaultName, secretName, 'secret-user')
    params: {
      keyVaultName: keyVaultName
      secretName: secretName
      roleName: 'Key Vault Secrets User'
      managedIdentityPrincipalIds: [uami.properties.principalId]
    }
  }
]
