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

// Regional-resource-group role assignments required by the fleet
// controller-manager's alert suppression controller (ARO-30656):
//
//   - Monitoring Reader on the regional resource group, so the controller
//     can list the Prometheus rule groups that feed the alert rule catalog.
//     The write side (alert processing rules) lives in the dedicated
//     resource group covered by fleet-apr-permissions.bicep.

@description('The name of the Fleet managed identity')
param fleetMIName string

@description('The resource group containing the Fleet managed identity')
param fleetMIResourceGroup string

param useLeasedInfrastructureIdentities bool = false
param infrastructureIdentityResourceGroup string = ''

// Monitoring Reader
// https://www.azadvertizer.net/azrolesadvertizer/43d0d8ad-25c7-4714-9337-8ba259a9fe05.html
var monitoringReaderRoleId = subscriptionResourceId(
  'Microsoft.Authorization/roleDefinitions',
  '43d0d8ad-25c7-4714-9337-8ba259a9fe05'
)

var identityScope = resourceGroup(useLeasedInfrastructureIdentities
  ? infrastructureIdentityResourceGroup
  : fleetMIResourceGroup)

resource fleetMSI 'Microsoft.ManagedIdentity/userAssignedIdentities@2023-01-31' existing = {
  scope: identityScope
  name: fleetMIName
}

resource regionalMonitoringReader 'Microsoft.Authorization/roleAssignments@2022-04-01' = {
  scope: resourceGroup()
  name: guid(resourceGroup().id, fleetMSI.id, monitoringReaderRoleId)
  properties: {
    roleDefinitionId: monitoringReaderRoleId
    principalId: fleetMSI.properties.principalId
    principalType: 'ServicePrincipal'
  }
}
