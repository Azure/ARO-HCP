// Copyright 2026 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Role assignments on the dedicated alert-processing-rules resource group
// for the fleet controller-manager's alert suppression controller
// (ARO-30656). The controller renders suppression actual state — alert
// processing rules — into this resource group only, which keeps the blast
// radius of its write grant limited to the resources it owns. The catalog
// read side (Monitoring Reader on the regional resource group) lives in
// fleet-alertsuppression-permissions.bicep.

@description('The name of the Fleet managed identity')
param fleetMIName string

@description('The resource group containing the Fleet managed identity')
param fleetMIResourceGroup string

param useLeasedInfrastructureIdentities bool = false
param infrastructureIdentityResourceGroup string = ''

// Monitoring Contributor
// https://www.azadvertizer.net/azrolesadvertizer/749f88d5-cbae-40b8-bcfc-e573ddc772fa.html
var monitoringContributorRoleId = subscriptionResourceId(
  'Microsoft.Authorization/roleDefinitions',
  '749f88d5-cbae-40b8-bcfc-e573ddc772fa'
)

var identityScope = resourceGroup(useLeasedInfrastructureIdentities
  ? infrastructureIdentityResourceGroup
  : fleetMIResourceGroup)

resource fleetMSI 'Microsoft.ManagedIdentity/userAssignedIdentities@2023-01-31' existing = {
  scope: identityScope
  name: fleetMIName
}

resource aprMonitoringContributor 'Microsoft.Authorization/roleAssignments@2022-04-01' = {
  scope: resourceGroup()
  name: guid(resourceGroup().id, fleetMSI.id, monitoringContributorRoleId)
  properties: {
    roleDefinitionId: monitoringContributorRoleId
    principalId: fleetMSI.properties.principalId
    principalType: 'ServicePrincipal'
  }
}
