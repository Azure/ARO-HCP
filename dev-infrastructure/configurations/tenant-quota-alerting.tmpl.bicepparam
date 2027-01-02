using '../../tooling/tenant-quota/alerting.bicep'

param azureMonitorWorkspaceId = '__azureMonitorWorkspaceId__'
param sharedActionGroupId = '__sharedActionGroupId__'
param alertingEnabled = {{ .opstool.alerting.enabled }}
param githubActionsAlertingEnabled = {{ .opstool.githubActionsAlerting.alertingEnabled }}
param githubActionsStartupGracePeriod = '{{ .opstool.githubActionsAlerting.startupGracePeriod }}'
