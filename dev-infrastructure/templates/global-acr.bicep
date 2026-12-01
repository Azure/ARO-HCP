/*
Sets up the global ACRs for SVC and OCP images and the global MSI's access to them.

Deployed as a plain ARM deployment, not a deployment stack: the registries
hold all pushed and mirrored images, so they must never be pruned by a stack,
and the INT/STG/PROD deploy role cannot delete role assignments. Cache rules,
diagnostics and dashboards live in global-acr-config.bicep (a stack).
*/
import { determineZoneRedundancyForRegion } from '../modules/common.bicep'

param ocpAcrName string
param ocpAcrSku string
param ocpAcrUntaggedImagesRetentionEnabled bool
param ocpAcrUntaggedImagesRetentionDays int

param ocpControlPlaneEmbargoAcrName string
param ocpControlPlaneEmbargoAcrSku string
param ocpControlPlaneEmbargoAcrUntaggedImagesRetentionEnabled bool
param ocpControlPlaneEmbargoAcrUntaggedImagesRetentionDays int

param svcAcrName string
param svcAcrSku string
param svcAcrUntaggedImagesRetentionEnabled bool
param svcAcrUntaggedImagesRetentionDays int

param globalMSIName string

param location string

@description('The zone redundancy mode for the OCP ACR')
param ocpAcrZoneRedundantMode string

@description('The zone redundancy mode for the OCP control plane embargo ACR')
param ocpControlPlaneEmbargoAcrZoneRedundantMode string

@description('The zone redundancy mode for the SVC ACR')
param svcAcrZoneRedundantMode string

resource globalMSI 'Microsoft.ManagedIdentity/userAssignedIdentities@2023-01-31' existing = {
  name: globalMSIName
}

//
//   O C P   A C R
//

module ocpAcr '../modules/acr/acr.bicep' = {
  name: ocpAcrName
  params: {
    acrName: ocpAcrName
    acrSku: ocpAcrSku
    retentionPolicy: {
      enabled: ocpAcrUntaggedImagesRetentionEnabled
      days: ocpAcrUntaggedImagesRetentionDays
    }
    location: location
    zoneRedundant: determineZoneRedundancyForRegion(location, ocpAcrZoneRedundantMode)
  }
}

//
//   O C P   C O N T R O L   P L A N E   E M B A R G O   A C R
//

module ocpControlPlaneEmbargoAcr '../modules/acr/acr.bicep' = {
  name: ocpControlPlaneEmbargoAcrName
  params: {
    acrName: ocpControlPlaneEmbargoAcrName
    acrSku: ocpControlPlaneEmbargoAcrSku
    retentionPolicy: {
      enabled: ocpControlPlaneEmbargoAcrUntaggedImagesRetentionEnabled
      days: ocpControlPlaneEmbargoAcrUntaggedImagesRetentionDays
    }
    location: location
    zoneRedundant: determineZoneRedundancyForRegion(location, ocpControlPlaneEmbargoAcrZoneRedundantMode)
  }
}

//
//   S V C   A C R
//

module svcAcr '../modules/acr/acr.bicep' = {
  name: svcAcrSku
  params: {
    acrName: svcAcrName
    acrSku: svcAcrSku
    retentionPolicy: {
      enabled: svcAcrUntaggedImagesRetentionEnabled
      days: svcAcrUntaggedImagesRetentionDays
    }
    location: location
    zoneRedundant: determineZoneRedundancyForRegion(location, svcAcrZoneRedundantMode)
  }
}

module globalMSISvcAcrAccess '../modules/acr/acr-permissions.bicep' = {
  name: '${globalMSIName}-svc-acr-access'
  params: {
    principalIds: [globalMSI.properties.principalId]
    grantPushAccess: true
    grantPullAccess: true
    acrName: svcAcrName
  }
  dependsOn: [
    svcAcr
  ]
}

module globalMSIOcpAcrAccess '../modules/acr/acr-permissions.bicep' = {
  name: '${globalMSIName}-ocp-acr-access'
  params: {
    principalIds: [globalMSI.properties.principalId]
    grantPushAccess: true
    grantPullAccess: true
    acrName: ocpAcrName
  }
  dependsOn: [
    ocpAcr
  ]
}

module globalMSIOcpControlPlaneEmbargoAcrAccess '../modules/acr/acr-permissions.bicep' = {
  name: '${globalMSIName}-ocp-control-plane-embargo-acr-access'
  params: {
    principalIds: [globalMSI.properties.principalId]
    grantPushAccess: true
    grantPullAccess: true
    acrName: ocpControlPlaneEmbargoAcrName
  }
  dependsOn: [
    ocpControlPlaneEmbargoAcr
  ]
}
