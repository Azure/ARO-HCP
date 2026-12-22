@description('Graph uniqueName of the Entra application to look up (the normalized name — lowercase, spaces replaced with dashes — NOT the display name).')
param applicationName string

@description('Whether this pipeline manages the application. A managed application is looked up in Graph. An unmanaged one with applicationId set is not, so the deployment identity needs no Graph permissions.')
param manage bool

@description('Application (client) ID of an existing application this pipeline does not manage. Output as appId, without calling Graph, when manage is false. When empty, the application is looked up in Graph instead, so appId is never silently empty.')
param applicationId string = ''

@description('When false, nothing is looked up and appId is empty, e.g. when the component that uses the application is not deployed.')
param enabled bool = true

@description('When true, also look up the service principal and output its principalId. Only managed applications are looked up.')
param lookupSp bool = false

extension microsoftGraphBeta

var lookUpInGraph = enabled && (manage || empty(applicationId))

resource entraApp 'Microsoft.Graph/applications@beta' existing = if (lookUpInGraph) {
  uniqueName: applicationName
}

resource entraSp 'Microsoft.Graph/servicePrincipals@beta' existing = if (lookUpInGraph && lookupSp) {
  #disable-next-line BCP318
  appId: entraApp.appId
}

#disable-next-line BCP318
output appId string = enabled ? (lookUpInGraph ? entraApp.appId : applicationId) : ''
output tenantId string = tenant().tenantId

#disable-next-line BCP318
output principalId string = lookUpInGraph && lookupSp ? entraSp.id : ''
