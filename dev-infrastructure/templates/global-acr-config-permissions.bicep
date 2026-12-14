/*
Role assignments for the ACR configuration deployed by global-acr-config.bicep.

Kept out of that deployment stack on purpose: the INT/STG/PROD deploy role
cannot delete role assignments, so a stack that drops one fails its rollout.
*/
import {
  ocpCacheRules
  ocpRedhatProdCacheRules
  ocpRedhatPendingCacheRules
  ocpControlPlaneEmbargoCacheRules
  svcCacheRules
} from '../modules/acr/global-cache-rules.bicep'

param ocpAcrName string

param ocpControlPlaneEmbargoAcrName string

param svcAcrName string

param globalKeyVaultName string

module ocpCachePermissions '../modules/acr/cache-permissions.bicep' = {
  name: '${ocpAcrName}-cache-permissions'
  params: {
    acrName: ocpAcrName
    keyVaultName: globalKeyVaultName
    credentialSetNames: map(
      concat(ocpCacheRules, ocpRedhatProdCacheRules, ocpRedhatPendingCacheRules),
      rule => rule.ruleName
    )
  }
}

module ocpControlPlaneEmbargoCachePermissions '../modules/acr/cache-permissions.bicep' = {
  name: '${ocpControlPlaneEmbargoAcrName}-cache-permissions'
  params: {
    acrName: ocpControlPlaneEmbargoAcrName
    keyVaultName: globalKeyVaultName
    credentialSetNames: map(ocpControlPlaneEmbargoCacheRules, rule => rule.ruleName)
  }
}

module svcCachePermissions '../modules/acr/cache-permissions.bicep' = {
  name: '${svcAcrName}-cache-permissions'
  params: {
    acrName: svcAcrName
    keyVaultName: globalKeyVaultName
    credentialSetNames: map(svcCacheRules, rule => rule.ruleName)
  }
}
