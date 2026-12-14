using '../templates/global-acr-config-permissions.bicep'

param svcAcrName = '{{ .acr.svc.name }}'
param ocpAcrName = '{{ .acr.ocp.name }}'
param ocpControlPlaneEmbargoAcrName = '{{ .acr.ocpControlPlaneEmbargo.name }}'

param globalKeyVaultName = '{{ .global.keyVault.name }}'
