// bicep func to extract subscription, resourcegroup from a resource id

@export()
type resourceGroupReference = {
  subscriptionId: string
  name: string
}

@export()
func resourceGroupFromResourceId(resourceId string) resourceGroupReference => {
  subscriptionId: resourceId != '' ? split(resourceId, '/')[2] : ''
  name: resourceId != '' ? split(resourceId, '/')[4] : ''
}

@export()
type msiRef = {
  resourceGroup: resourceGroupReference
  name: string
}

@export()
func msiRefFromId(msiResourceId string) msiRef => {
  resourceGroup: resourceGroupFromResourceId(msiResourceId)
  name: last(split(msiResourceId, '/'))
}

@export()
func isMsiResourceId(resourceId string) bool =>
  contains(resourceId, '/providers/Microsoft.ManagedIdentity/userAssignedIdentities/')

@export()
type acrRef = {
  resourceGroup: resourceGroupReference
  name: string
}

@export()
func acrRefFromId(acrResourceId string) acrRef => {
  resourceGroup: resourceGroupFromResourceId(acrResourceId)
  name: last(split(acrResourceId, '/'))
}

// The registry that acrResourceId replaces during a rename, as a list so it can be
// appended to a list of ACR resource IDs. Empty when no rename is in progress.
@export()
func previousAcrResourceIds(acrResourceId string, previousAcrName string) string[] =>
  empty(previousAcrName) || previousAcrName == acrRefFromId(acrResourceId).name
    ? []
    : ['${substring(acrResourceId, 0, lastIndexOf(acrResourceId, '/'))}/${previousAcrName}']

@export()
type dnsZoneRef = {
  resourceGroup: resourceGroupReference
  name: string
}

@export()
func dnsZoneRefFromId(dnsZoneResourceId string) dnsZoneRef => {
  resourceGroup: resourceGroupFromResourceId(dnsZoneResourceId)
  name: last(split(dnsZoneResourceId, '/'))
}

@export()
type monitoringWorkspaceRef = {
  resourceGroup: resourceGroupReference
  name: string
}

@export()
func monitoringWorkspaceRefFromId(monitoringWorkspaceResourceId string) monitoringWorkspaceRef => {
  resourceGroup: resourceGroupFromResourceId(monitoringWorkspaceResourceId)
  name: last(split(monitoringWorkspaceResourceId, '/'))
}

@export()
type cosmosDBAccountRef = {
  resourceGroup: resourceGroupReference
  name: string
}

@export()
func cosmosDBAccountRefFromId(cosmosDBAccountResourceId string) cosmosDBAccountRef => {
  resourceGroup: resourceGroupFromResourceId(cosmosDBAccountResourceId)
  name: last(split(cosmosDBAccountResourceId, '/'))
}

@export()
type eventgridNamespaceRef = {
  resourceGroup: resourceGroupReference
  name: string
}

@export()
func eventgridNamespaceRefFromId(eventgridNamespaceResourceId string) eventgridNamespaceRef => {
  resourceGroup: resourceGroupFromResourceId(eventgridNamespaceResourceId)
  name: last(split(eventgridNamespaceResourceId, '/'))
}

@export()
type grafanaRef = {
  resourceGroup: resourceGroupReference
  name: string
}

@export()
func grafanaRefFromId(grafanaResourceId string) grafanaRef => {
  resourceGroup: resourceGroupFromResourceId(grafanaResourceId)
  name: last(split(grafanaResourceId, '/'))
}

@export()
type frontdoorProfileRef = {
  resourceGroup: resourceGroupReference
  name: string
}

@export()
func frontdoorProfileRefFromId(frontdoorProfileResourceId string) frontdoorProfileRef => {
  resourceGroup: resourceGroupFromResourceId(frontdoorProfileResourceId)
  name: last(split(frontdoorProfileResourceId, '/'))
}

@export()
type kustoRef = {
  resourceGroup: resourceGroupReference
  name: string
}

@export()
func kustoRefFromId(kustoResourceId string) kustoRef => {
  resourceGroup: resourceGroupFromResourceId(kustoResourceId)
  name: kustoResourceId != '' ? last(split(kustoResourceId, '/')) : ''
}

@export()
type dnsRecordRef = {
  recordName: string
  zoneName: string
}

@export()
func dnsRecordRefFromFqdn(fqdn string) dnsRecordRef => {
  recordName: split(fqdn, '.')[0]
  zoneName: join(skip(split(fqdn, '.'), 1), '.')
}
