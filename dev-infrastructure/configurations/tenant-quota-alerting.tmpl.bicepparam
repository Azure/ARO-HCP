using '../../tooling/tenant-quota/alerting.bicep'

param azureMonitorWorkspaceId = '__azureMonitorWorkspaceId__'
param sharedActionGroupId = '__sharedActionGroupId__'
param alertingEnabled = {{ .opstool.alerting.enabled }}
param imageBumperPRsCollectionEnabled = {{ .opstool.tenantQuota.imageBumperPRs.enabled }}
