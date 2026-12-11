using '../templates/fleet-alertsuppression-permissions.bicep'

param fleetMIName = '{{ .fleet.managedIdentityName }}'
param fleetMIResourceGroup = '{{ .svc.rg }}'
param useLeasedInfrastructureIdentities = {{ .infrastructureIdentities.useLeased }}
param infrastructureIdentityResourceGroup = '{{ .infrastructureIdentities.serviceResourceGroup }}'
