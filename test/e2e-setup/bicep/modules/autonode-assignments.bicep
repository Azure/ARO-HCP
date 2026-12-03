targetScope = 'resourceGroup'

@description('Name of the dp-autonode identity')
param dpAutoNodeMiName string

@description('Resource group name where the dp-autonode identity is located')
param resourceGroupName string

@description('The Network security group name for the HCP cluster resources')
param nsgName string

@description('The virtual network name for the HCP cluster resources')
param vnetName string

@description('RBAC scope to use for role assignments: resourceGroup or resource')
@allowed([
  'resource'
  'resourceGroup'
])
param rbacScope string = 'resourceGroup'

//
// E X I S T I N G   R E S O U R C E S
//

resource vnet 'Microsoft.Network/virtualNetworks@2022-07-01' existing = {
  name: vnetName
}

resource nsg 'Microsoft.Network/networkSecurityGroups@2022-07-01' existing = {
  name: nsgName
}

resource dpAutoNodeMi 'Microsoft.ManagedIdentity/userAssignedIdentities@2023-01-31' existing = {
  name: dpAutoNodeMiName
  scope: resourceGroup(resourceGroupName)
}

// Azure Red Hat OpenShift First Party Network lets AutoNode attach node network interfaces to the customer's subnet.
// The RP grants Virtual Machine Contributor separately on the managed resource group.
var firstPartyNetworkRoleId = subscriptionResourceId(
  'Microsoft.Authorization/roleDefinitions',
  '42f3c60f-e7b1-46d7-ba56-6de681664342'
)

resource dpAutoNodeFirstPartyNetworkRoleResourceGroupAssignment 'Microsoft.Authorization/roleAssignments@2022-04-01' = if (rbacScope == 'resourceGroup') {
  name: guid(resourceGroup().id, dpAutoNodeMi.id, firstPartyNetworkRoleId)
  scope: resourceGroup()
  properties: {
    principalId: dpAutoNodeMi.properties.principalId
    principalType: 'ServicePrincipal'
    roleDefinitionId: firstPartyNetworkRoleId
  }
}

resource dpAutoNodeFirstPartyNetworkRoleVnetAssignment 'Microsoft.Authorization/roleAssignments@2022-04-01' = if (rbacScope == 'resource') {
  name: guid(resourceGroup().id, dpAutoNodeMi.id, firstPartyNetworkRoleId, vnet.id)
  scope: vnet
  properties: {
    principalId: dpAutoNodeMi.properties.principalId
    principalType: 'ServicePrincipal'
    roleDefinitionId: firstPartyNetworkRoleId
  }
}

// No subnet-scoped assignment: the VNet-scoped grant above already covers the subnet via RBAC scope inheritance.

resource dpAutoNodeFirstPartyNetworkRoleNsgAssignment 'Microsoft.Authorization/roleAssignments@2022-04-01' = if (rbacScope == 'resource') {
  name: guid(resourceGroup().id, dpAutoNodeMi.id, firstPartyNetworkRoleId, nsg.id)
  scope: nsg
  properties: {
    principalId: dpAutoNodeMi.properties.principalId
    principalType: 'ServicePrincipal'
    roleDefinitionId: firstPartyNetworkRoleId
  }
}
