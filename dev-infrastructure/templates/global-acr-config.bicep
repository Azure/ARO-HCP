/*
Configures the global ACRs created by global-acr.bicep: pull-through cache
rules, artifact sync, diagnostic settings and dashboards.

Deployed as a deployment stack, so anything removed from this template is
deleted on the next rollout. It must not contain role assignments (they go to
global-acr-config-permissions.bicep) or the registries themselves (they stay
in global-acr.bicep, so a stack can never delete a registry and its images).
*/
import {
  ocpCacheRules
  ocpRedhatProdCacheRules
  ocpRedhatPendingCacheRules
  ocpControlPlaneEmbargoCacheRules
  svcCacheRules
} from '../modules/acr/global-cache-rules.bicep'

param ocpAcrName string

param ocpControlPlaneEmbargoAcrName string

param svcAcrName string

param globalKeyVaultName string

param location string

@description('Deploy mise artifact sync, only valid in Microsoft Production and AME Tenants')
param deployMiseArtifactSync bool = false

@description('Enable diagnostic settings (repository/login events + metrics) for the OCP ACR')
param ocpAcrDiagnosticSettingsEnabled bool = false

@description('Name of the Log Analytics workspace to create for OCP ACR diagnostic logs')
param ocpAcrLogAnalyticsWorkspaceName string = ''

@description('SKU for the OCP ACR diagnostics Log Analytics workspace')
param ocpAcrLogAnalyticsWorkspaceSku string = 'PerGB2018'

@description('Retention in days for the OCP ACR diagnostics Log Analytics workspace. Azure requires 30-730 days.')
@minValue(30)
@maxValue(730)
param ocpAcrLogAnalyticsWorkspaceRetentionInDays int = 90

@description('Enable the ACR overview dashboard (request volume, result codes, top repositories, latency, and 429 throttling) for the OCP ACR. Requires ocpAcrDiagnosticSettingsEnabled.')
param ocpAcrOverviewDashboardEnabled bool = false

@description('Name of the Azure portal dashboard resource for OCP ACR overview/throttling visibility')
@minLength(1)
param ocpAcrOverviewDashboardName string = 'placeholder-dashboard-name'

@description('Enable diagnostic settings (repository/login events + metrics) for the OCP control plane embargo ACR')
param ocpControlPlaneEmbargoAcrDiagnosticSettingsEnabled bool = false

@description('Name of the Log Analytics workspace to create for OCP control plane embargo ACR diagnostic logs')
param ocpControlPlaneEmbargoAcrLogAnalyticsWorkspaceName string = ''

@description('SKU for the OCP control plane embargo ACR diagnostics Log Analytics workspace')
param ocpControlPlaneEmbargoAcrLogAnalyticsWorkspaceSku string = 'PerGB2018'

@description('Retention in days for the OCP control plane embargo ACR diagnostics Log Analytics workspace. Azure requires 30-730 days.')
@minValue(30)
@maxValue(730)
param ocpControlPlaneEmbargoAcrLogAnalyticsWorkspaceRetentionInDays int = 90

@description('Enable the ACR overview dashboard (request volume, result codes, top repositories, latency, and 429 throttling) for the OCP control plane embargo ACR. Requires ocpControlPlaneEmbargoAcrDiagnosticSettingsEnabled.')
param ocpControlPlaneEmbargoAcrOverviewDashboardEnabled bool = false

@description('Name of the Azure portal dashboard resource for OCP control plane embargo ACR overview/throttling visibility')
@minLength(1)
param ocpControlPlaneEmbargoAcrOverviewDashboardName string = 'placeholder-dashboard-name'

//
//   O C P   A C R
//

module ocpCaching '../modules/acr/cache.bicep' = {
  name: '${ocpAcrName}-caching'
  params: {
    acrName: ocpAcrName
    location: location
    quayRepositoriesToCache: ocpCacheRules
    keyVaultName: globalKeyVaultName
  }
}

module ocpRedhatProdCaching '../modules/acr/cache.bicep' = {
  name: '${ocpAcrName}-redhat-prod-caching'
  params: {
    acrName: ocpAcrName
    location: location
    quayRepositoriesToCache: ocpRedhatProdCacheRules
    keyVaultName: globalKeyVaultName
  }
}

module ocpRedhatPendingCaching '../modules/acr/cache.bicep' = {
  name: '${ocpAcrName}-redhat-pending-caching'
  params: {
    acrName: ocpAcrName
    location: location
    quayRepositoriesToCache: ocpRedhatPendingCacheRules
    keyVaultName: globalKeyVaultName
  }
}

module ocpAcrLogAnalyticsWorkspace '../modules/monitor/log-analytics-workspace.bicep' = if (ocpAcrDiagnosticSettingsEnabled) {
  // The OCP ACR (ocpAcrName) is shared by every dev-cloud environment that
  // enables this flag; ocpAcrLogAnalyticsWorkspaceName is configured to
  // resolve to the same static value in every one of them (see config.yaml),
  // so this module name resolves identically too and each environment's
  // redeploy idempotently updates the same workspace instead of creating a
  // new one (Azure caps diagnosticSettings at 5 per resource - a per-env
  // workspace/name would blow past that with 6 dev-cloud environments).
  name: '${ocpAcrName}-diagnostics-workspace'
  params: {
    workspaceName: ocpAcrLogAnalyticsWorkspaceName
    location: location
    sku: ocpAcrLogAnalyticsWorkspaceSku
    retentionInDays: ocpAcrLogAnalyticsWorkspaceRetentionInDays
  }
}

module ocpAcrDiagnosticSettings '../modules/acr/diagnostic-settings.bicep' = if (ocpAcrDiagnosticSettingsEnabled) {
  // Same rationale as ocpAcrLogAnalyticsWorkspace above: this resolves to one
  // shared diagnosticSettings resource on the shared ACR, not one per
  // environment.
  name: '${ocpAcrName}-diagnostic-settings'
  params: {
    acrName: ocpAcrName
    logAnalyticsWorkspaceId: ocpAcrLogAnalyticsWorkspace!.outputs.workspaceId
    diagnosticSettingsName: '${ocpAcrName}-diagnostic-logs'
  }
}

module ocpAcrOverviewDashboard '../modules/monitor/acr-dashboard.bicep' = if (ocpAcrOverviewDashboardEnabled && ocpAcrDiagnosticSettingsEnabled) {
  // Same rationale as ocpAcrLogAnalyticsWorkspace/ocpAcrDiagnosticSettings
  // above: one shared dashboard for the shared ACR, not one per environment.
  // Also requires ocpAcrDiagnosticSettingsEnabled: the dashboard queries the
  // diagnostics Log Analytics workspace (ocpAcrLogAnalyticsWorkspace), which
  // only exists when diagnostic settings are enabled.
  name: '${ocpAcrName}-overview-dashboard'
  params: {
    dashboardName: ocpAcrOverviewDashboardName
    location: location
    dashboardTitle: 'ACR ${ocpAcrName} Overview'
    logAnalyticsWorkspaceId: ocpAcrLogAnalyticsWorkspace!.outputs.workspaceId
  }
}

//
//   O C P   C O N T R O L   P L A N E   E M B A R G O   A C R
//

module ocpControlPlaneEmbargoCaching '../modules/acr/cache.bicep' = {
  name: '${ocpControlPlaneEmbargoAcrName}-caching'
  params: {
    acrName: ocpControlPlaneEmbargoAcrName
    location: location
    quayRepositoriesToCache: ocpControlPlaneEmbargoCacheRules
    keyVaultName: globalKeyVaultName
  }
}

module ocpControlPlaneEmbargoAcrLogAnalyticsWorkspace '../modules/monitor/log-analytics-workspace.bicep' = if (ocpControlPlaneEmbargoAcrDiagnosticSettingsEnabled) {
  // Same rationale as ocpAcrLogAnalyticsWorkspace above: the embargo ACR is
  // shared by every dev-cloud environment, so the workspace name must resolve
  // to one static value in all of them or each environment's redeploy creates
  // a new workspace and blows past the 5-diagnosticSettings-per-resource cap.
  name: '${ocpControlPlaneEmbargoAcrName}-diagnostics-workspace'
  params: {
    workspaceName: ocpControlPlaneEmbargoAcrLogAnalyticsWorkspaceName
    location: location
    sku: ocpControlPlaneEmbargoAcrLogAnalyticsWorkspaceSku
    retentionInDays: ocpControlPlaneEmbargoAcrLogAnalyticsWorkspaceRetentionInDays
  }
}

module ocpControlPlaneEmbargoAcrDiagnosticSettings '../modules/acr/diagnostic-settings.bicep' = if (ocpControlPlaneEmbargoAcrDiagnosticSettingsEnabled) {
  // Same rationale as ocpControlPlaneEmbargoAcrLogAnalyticsWorkspace above:
  // one shared diagnosticSettings resource on the shared ACR, not one per
  // environment.
  name: '${ocpControlPlaneEmbargoAcrName}-diagnostic-settings'
  params: {
    acrName: ocpControlPlaneEmbargoAcrName
    logAnalyticsWorkspaceId: ocpControlPlaneEmbargoAcrLogAnalyticsWorkspace!.outputs.workspaceId
    diagnosticSettingsName: '${ocpControlPlaneEmbargoAcrName}-diagnostic-logs'
  }
}

module ocpControlPlaneEmbargoAcrOverviewDashboard '../modules/monitor/acr-dashboard.bicep' = if (ocpControlPlaneEmbargoAcrOverviewDashboardEnabled && ocpControlPlaneEmbargoAcrDiagnosticSettingsEnabled) {
  // Same rationale as the two modules above: one shared dashboard for the
  // shared ACR, not one per environment. Also requires
  // ocpControlPlaneEmbargoAcrDiagnosticSettingsEnabled: the dashboard queries
  // the diagnostics Log Analytics workspace, which only exists when
  // diagnostic settings are enabled.
  name: '${ocpControlPlaneEmbargoAcrName}-overview-dashboard'
  params: {
    dashboardName: ocpControlPlaneEmbargoAcrOverviewDashboardName
    location: location
    dashboardTitle: 'ACR ${ocpControlPlaneEmbargoAcrName} Overview'
    logAnalyticsWorkspaceId: ocpControlPlaneEmbargoAcrLogAnalyticsWorkspace!.outputs.workspaceId
  }
}

//
//   S V C   A C R
//

module svcCaching '../modules/acr/cache.bicep' = {
  name: '${svcAcrName}-caching'
  params: {
    acrName: svcAcrName
    location: location
    quayRepositoriesToCache: svcCacheRules
    keyVaultName: globalKeyVaultName
  }
}

module svcPublicCaching '../modules/acr/public-cache.bicep' = {
  name: '${svcAcrName}-public-caching'
  params: {
    acrName: svcAcrName
    publicRepositoriesToCache: [
      {
        ruleName: 'k8s-ingress-nginx'
        sourceRepo: 'registry.k8s.io/ingress-nginx/*'
        targetRepo: 'k8s-cache/ingress-nginx/*'
      }
      {
        ruleName: 'quay-thanos'
        sourceRepo: 'quay.io/thanos/*'
        targetRepo: 'thanos/*'
      }
    ]
  }
}

module miseArtifactSync '../modules/acr/mcr-artifact-sync.bicep' = if (deployMiseArtifactSync) {
  name: 'mise-artifact-sync'
  params: {
    acrName: svcAcrName
    artifactSyncRuleName: 'miseArtifactSync'
    sourceRepositoryPath: 'mcr.microsoft.com/msftonly/mise/mise-1p-container-image'
    targetRepositoryName: 'mise-1p-container-image'
    artifactSyncStatus: 'Active'
  }
}
