targetScope = 'subscription'

param globalMSIId string

@description('Principal ID of the global pipeline managed identity. Passed from the preceding output step so the role assignment name is known at deployment start.')
param globalMSIPrincipalId string

// Must match sdp-pipelines hcp/subscriptions/global-msi-role-assignments.bicep:
// guid(subscription().id, principalId, 'b24988ac-6180-42a0-ab88-20f7382dd24c').
// Using the MSI resource id or the full role-definition resource id here creates a
// different assignment name for the same (scope, principal, role), and ARM fails
// with RoleAssignmentExists.
var contributorRoleGuid = 'b24988ac-6180-42a0-ab88-20f7382dd24c'
var contributorRoleId = subscriptionResourceId(
  'Microsoft.Authorization/roleDefinitions',
  contributorRoleGuid
)

var keyVaultPurgeOperator = subscriptionResourceId(
  'Microsoft.Authorization/roleDefinitions',
  'a68e7c17-0ab2-4c09-9a58-125dae29748c'
)

resource aroDevopsMSIResourceGroupContributor 'Microsoft.Authorization/roleAssignments@2022-04-01' = {
  name: guid(subscription().id, globalMSIPrincipalId, contributorRoleGuid)
  properties: {
    principalId: globalMSIPrincipalId
    principalType: 'ServicePrincipal'
    roleDefinitionId: contributorRoleId
  }
}

resource aroDevopsMSIResourceGroupKeyVaultPurgeOperator 'Microsoft.Authorization/roleAssignments@2022-04-01' = {
  name: guid(subscription().id, globalMSIId, keyVaultPurgeOperator)
  properties: {
    principalId: globalMSIPrincipalId
    principalType: 'ServicePrincipal'
    roleDefinitionId: keyVaultPurgeOperator
  }
}
