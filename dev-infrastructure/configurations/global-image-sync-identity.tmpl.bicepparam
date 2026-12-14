using '../templates/global-image-sync-identity.bicep'

param location = '{{ .global.region }}'

param acrResourceGroup = '{{ .global.rg }}'
param keyVaultName = '{{ .global.keyVault.name }}'

param svcAcrName = '{{ .acr.svc.name }}'

param ocpAcrName = '{{ .acr.ocp.name }}'
param ocpPullSecretName = '{{ .imageSync.ocMirror.pullSecretName }}'
