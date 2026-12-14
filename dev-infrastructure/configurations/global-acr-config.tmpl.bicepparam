using '../templates/global-acr-config.bicep'

param svcAcrName = '{{ .acr.svc.name }}'
param ocpAcrName = '{{ .acr.ocp.name }}'
param ocpControlPlaneEmbargoAcrName = '{{ .acr.ocpControlPlaneEmbargo.name }}'

param location = '{{ .global.region }}'

param globalKeyVaultName = '{{ .global.keyVault.name}}'

param deployMiseArtifactSync = {{ .mise.deploy }}

param ocpAcrDiagnosticSettingsEnabled = {{ .acr.ocp.diagnosticSettings.enabled }}
param ocpAcrLogAnalyticsWorkspaceName = '{{ .acr.ocp.diagnosticSettings.logAnalyticsWorkspace.name }}'
param ocpAcrLogAnalyticsWorkspaceSku = '{{ .acr.ocp.diagnosticSettings.logAnalyticsWorkspace.sku }}'
param ocpAcrLogAnalyticsWorkspaceRetentionInDays = {{ .acr.ocp.diagnosticSettings.logAnalyticsWorkspace.retentionInDays }}

param ocpAcrOverviewDashboardEnabled = {{ .acr.ocp.overviewDashboard.enabled }}
param ocpAcrOverviewDashboardName = '{{ .acr.ocp.overviewDashboard.name }}'

param ocpControlPlaneEmbargoAcrDiagnosticSettingsEnabled = {{ .acr.ocpControlPlaneEmbargo.diagnosticSettings.enabled }}
param ocpControlPlaneEmbargoAcrLogAnalyticsWorkspaceName = '{{ .acr.ocpControlPlaneEmbargo.diagnosticSettings.logAnalyticsWorkspace.name }}'
param ocpControlPlaneEmbargoAcrLogAnalyticsWorkspaceSku = '{{ .acr.ocpControlPlaneEmbargo.diagnosticSettings.logAnalyticsWorkspace.sku }}'
param ocpControlPlaneEmbargoAcrLogAnalyticsWorkspaceRetentionInDays = {{ .acr.ocpControlPlaneEmbargo.diagnosticSettings.logAnalyticsWorkspace.retentionInDays }}

param ocpControlPlaneEmbargoAcrOverviewDashboardEnabled = {{ .acr.ocpControlPlaneEmbargo.overviewDashboard.enabled }}
param ocpControlPlaneEmbargoAcrOverviewDashboardName = '{{ .acr.ocpControlPlaneEmbargo.overviewDashboard.name }}'
