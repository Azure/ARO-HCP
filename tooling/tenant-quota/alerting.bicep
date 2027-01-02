// Prometheus alert rules for tenant-quota in the opstool environment
// Uses the shared Action Group from the Infra pipeline

@description('Azure Monitor Workspace resource ID')
param azureMonitorWorkspaceId string

@description('Shared Action Group resource ID from Infra pipeline')
param sharedActionGroupId string

@description('Enable or disable alerting')
param alertingEnabled bool = true

@description('Whether the tenant-quota image bumper PR collector is enabled')
param imageBumperPRsCollectionEnabled bool = true

// Usage/limit ratio excluding Network Watchers
var azureQuotaUsageRatioFiltered = 'azure_quota_usage{localized_name!~"(?i)^network watchers$"} / azure_quota_limit{localized_name!~"(?i)^network watchers$"}'

// E2E resource group alert thresholds — relaxed initially; see TODOs on each rule
var e2eExpiredCountInfoThreshold = 10 // TODO: tighten to 0 once cleanup-sweeper reliably clears expired RGs
var e2eExpiredCountEscalationThreshold = 25 // TODO: tighten to 5 once cleanup-sweeper baseline improves
var e2eMaxExpiredAgeSeconds = 604800 // 7 days; TODO: tighten to 86400 (1 day)

// Prow CI alert thresholds
var prowHighFrequencyMinRuns = 5
var prowScheduledMinRuns = 3
var prowHealthcheckMaxConsecutiveFailures = 6 // 6 runs × 2h interval = 12h sustained failure
var prowE2EParallelMinSuccessfulRuns = 20
var prowE2EParallelP95MaxSeconds = 10800 // 3h
var prowCollectionMaxAgeSeconds = 900 // 15 minutes
var prowBatchMaxConsecutiveFailures = 4
var prowInvalidJobsMaxPercentage = '0.10'

// Tracked imgctl bundle Prow jobs (still named image-updater-*). Cron lines in
// openshift/release (ci-operator/jobs/Azure/ARO-HCP/Azure-ARO-HCP-main-periodics.yaml):
// add-ons daily 06:00 UTC, control-plane every 4h with an 8h overnight gap,
// observability every 12h. Each stall threshold is the longest gap plus 2h.
var trackedJobAddons = 'periodic-ci-azure-aro-hcp-main-image-updater-image-updater-add-ons'
var trackedJobControlPlane = 'periodic-ci-azure-aro-hcp-main-image-updater-image-updater-control-plane'
var trackedJobObservability = 'periodic-ci-azure-aro-hcp-main-image-updater-image-updater-observability'
var prowTrackedJobStallAddonsMaxSeconds = 93600 // 26h
var prowTrackedJobStallControlPlaneMaxSeconds = 36000 // 10h
var prowTrackedJobStallObservabilityMaxSeconds = 50400 // 14h
var prowTrackedJobMaxDurationSeconds = 1800 // 30 minutes
var prowTrackedJobFailureStreak = 2 // consecutive failed completed runs

// Image bumper PR age alert thresholds
var imageBumperPRMaxAgeSeconds = 86400 // 24 hours
var imageBumperPRCollectionMaxAgeSeconds = 10800 // 3 hours (3x 1h poll interval)

// Job names are lowercase: Azure Monitor Prometheus lowercases label values at
// ingestion. Expressions must be inline literals interpolating only plain vars:
// the alertdiagnostics corpus parser (test/util/alertdiagnostics) resolves one
// interpolation level and rejects var-valued expressions.
var prowHighFrequencyRuns = 'sum by (job_name, job_type) (prow_ci_job_info{job_type=~"presubmit|batch"})'
var prowHighFrequencyFailures = 'sum by (job_name, job_type) (prow_ci_job_info{job_type=~"presubmit|batch",result=~"failure|error"})'
// The tracked jobs are excluded from ScheduledJobPermafailing: their own
// rules cover repeated failures, so a bad day does not fire two alerts for
// the same job. The exclusion is written out because the corpus parser
// resolves one interpolation level only; keep it in step with the
// trackedJob* names above when the jobs are renamed.
var prowScheduledRuns = 'sum by (job_name, job_type) (prow_ci_job_info{job_type=~"periodic|postsubmit",job_name!~"periodic-ci-azure-aro-hcp-main-image-updater-image-updater-(add-ons|control-plane|observability)"})'
var prowScheduledFailures = 'sum by (job_name, job_type) (prow_ci_job_info{job_type=~"periodic|postsubmit",result=~"failure|error",job_name!~"periodic-ci-azure-aro-hcp-main-image-updater-image-updater-(add-ons|control-plane|observability)"})'
var prowHealthcheckConsecutiveFailures = 'prow_ci_job_consecutive_failures{job_name=~"periodic-ci-Azure-ARO-HCP-main-periodic-healthcheck-provision-.*"}'

// Prometheus Rule Group for tenant-quota alerts
resource tenantQuotaAlerts 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {
  name: 'tenant-quota-alerts'
  location: resourceGroup().location
  properties: {
    enabled: alertingEnabled
    interval: 'PT1M'
    scopes: [
      azureMonitorWorkspaceId
    ]
    rules: [
      {
        alert: 'TenantQuotaCritical'
        enabled: true
        expression: 'tenant_quota_usage_percentage >= 95'
        for: 'PT30M'
        severity: 2
        labels: {
          severity: 'critical'
        }
        annotations: {
          summary: 'Tenant quota usage is critical'
          description: 'Tenant {{ $labels.tenant_name }} is at {{ $value }}% capacity'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/dev-ci-monitoring.md'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT10M'
        }
      }
      {
        alert: 'TenantQuotaWarning'
        enabled: true
        expression: 'tenant_quota_usage_percentage >= 90 and tenant_quota_usage_percentage < 95'
        for: 'PT30M'
        severity: 3
        labels: {
          severity: 'warning'
        }
        annotations: {
          summary: 'Tenant quota usage is high'
          description: 'Tenant {{ $labels.tenant_name }} is at {{ $value }}% capacity'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/dev-ci-monitoring.md'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT10M'
        }
      }
      {
        alert: 'TenantQuotaInfo'
        enabled: true
        expression: 'tenant_quota_usage_percentage >= 80 and tenant_quota_usage_percentage < 90'
        for: 'PT30M'
        severity: 4
        labels: {
          severity: 'info'
        }
        annotations: {
          summary: 'Tenant quota usage is elevated'
          description: 'Tenant {{ $labels.tenant_name }} is at {{ $value }}% capacity'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/dev-ci-monitoring.md'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT10M'
        }
      }
      {
        alert: 'TenantQuotaCollectorUp'
        enabled: true
        expression: 'absent(up{job="tenant-quota-collector",namespace="tenant-quota"} == 1)'
        for: 'PT30M'
        severity: 3
        labels: {
          severity: 'warning'
        }
        annotations: {
          summary: 'Tenant quota collector is unreachable'
          description: 'tenant-quota-collector has not been reachable for 30 minutes. Check the pod status, service endpoints, and Prometheus scrape target health in the tenant-quota namespace.'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/dev-ci-monitoring.md#exporter-health-checks'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT10M'
        }
      }
      {
        alert: 'TenantQuotaMetricsStale'
        enabled: true
        expression: 'absent(tenant_quota_usage_percentage)'
        for: 'PT6H'
        severity: 2
        labels: {
          severity: 'critical'
        }
        annotations: {
          summary: 'Tenant quota metrics are stale'
          description: 'No tenant_quota_usage_percentage metrics received for 6 hours. Possible causes: (1) Collector pod is down - check: kubectl get pods -n tenant-quota, (2) Service principal client secret expired - check with: go run ./tooling/entra-app-credentials ensure-secret --dry-run (see tooling/tenant-quota/README.md, "Check and renew a client secret"), then renew with ensure-secret --rotate, (3) Prometheus not scraping - check ServiceMonitor in tenant-quota namespace. See tooling/tenant-quota/README.md for full troubleshooting.'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/dev-ci-monitoring.md#exporter-health-checks'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT1H'
        }
      }
    ]
  }
}

resource subscriptionQuotaAlerts 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {
  name: 'subscription-quota-alerts'
  location: resourceGroup().location
  properties: {
    enabled: alertingEnabled
    interval: 'PT1M'
    scopes: [
      azureMonitorWorkspaceId
    ]
    rules: [
      {
        alert: 'AzureQuotaCritical'
        enabled: true
        expression: '${azureQuotaUsageRatioFiltered} > 0.95'
        for: 'PT30M'
        severity: 2
        labels: {
          severity: 'critical'
        }
        annotations: {
          summary: 'Azure quota critical: {{ $labels.source }}/{{ $labels.quota_name }}'
          description: '{{ $labels.quota_name }} at {{ $value | humanizePercentage }} in {{ $labels.subscription_name }}/{{ $labels.region }}'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/dev-ci-monitoring.md'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT10M'
        }
      }
      {
        alert: 'AzureQuotaWarning'
        enabled: true
        expression: '${azureQuotaUsageRatioFiltered} > 0.80 and ${azureQuotaUsageRatioFiltered} <= 0.95'
        for: 'PT30M'
        severity: 3
        labels: {
          severity: 'warning'
        }
        annotations: {
          summary: 'Azure quota warning: {{ $labels.source }}/{{ $labels.quota_name }}'
          description: '{{ $labels.quota_name }} at {{ $value | humanizePercentage }} in {{ $labels.subscription_name }}/{{ $labels.region }}'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/dev-ci-monitoring.md'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT10M'
        }
      }
      {
        alert: 'AzureQuotaMetricsStale'
        enabled: true
        expression: 'absent(azure_quota_usage)'
        for: 'PT30M'
        severity: 2
        labels: {
          severity: 'critical'
        }
        annotations: {
          summary: 'Subscription quota usage metrics are stale'
          description: 'No azure_quota_usage metrics received for 30 minutes. Check the tenant-quota-collector pod status, Prometheus scrape target health, and service principal credentials.'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/dev-ci-monitoring.md#exporter-health-checks'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT1H'
        }
      }
      {
        alert: 'AzureQuotaLimitMetricsStale'
        enabled: true
        expression: 'absent(azure_quota_limit)'
        for: 'PT30M'
        severity: 2
        labels: {
          severity: 'critical'
        }
        annotations: {
          summary: 'Subscription quota limit metrics are stale'
          description: 'No azure_quota_limit metrics received for 30 minutes. Check the tenant-quota-collector pod status, Prometheus scrape target health, and service principal credentials.'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/dev-ci-monitoring.md#exporter-health-checks'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT1H'
        }
      }
    ]
  }
}

resource e2eExpiredRGAlerts 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {
  name: 'e2e-expired-resource-group-alerts'
  location: resourceGroup().location
  properties: {
    enabled: alertingEnabled
    interval: 'PT1M'
    scopes: [
      azureMonitorWorkspaceId
    ]
    rules: [
      {
        alert: 'E2EExpiredResourceGroupsInfo'
        enabled: true
        expression: 'count by (subscription_id, subscription_name) (e2e_resource_group_expiry_timestamp < time()) > ${e2eExpiredCountInfoThreshold}'
        for: 'PT2H'
        severity: 4
        labels: {
          severity: 'info'
        }
        annotations: {
          summary: 'Expired E2E resource groups detected'
          description: '{{ $value }} E2E resource groups past their deleteAfter TTL in {{ $labels.subscription_name }}. Check the cleanup-sweeper and periodic cleanup job.'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/cleanup.md'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT10M'
        }
      }
      {
        alert: 'E2EExpiredResourceGroupsEscalation'
        enabled: true
        expression: 'count by (subscription_id, subscription_name) (e2e_resource_group_expiry_timestamp < time()) > ${e2eExpiredCountEscalationThreshold}'
        for: 'PT2H'
        severity: 4
        labels: {
          severity: 'info'
        }
        annotations: {
          summary: 'Many expired E2E resource groups detected'
          description: '{{ $value }} E2E resource groups past their deleteAfter TTL in {{ $labels.subscription_name }}. Resource cleanup is likely broken.'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/cleanup.md'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT10M'
        }
      }
      {
        alert: 'E2EExpiredResourceGroupStale'
        enabled: true
        expression: 'max by (subscription_id, subscription_name) (time() - (e2e_resource_group_expiry_timestamp < time())) > ${e2eMaxExpiredAgeSeconds}'
        for: 'PT15M'
        severity: 4
        labels: {
          severity: 'info'
        }
        annotations: {
          summary: 'E2E resource group expired for over {{ $value | humanizeDuration }}'
          description: 'Oldest expired E2E resource group in {{ $labels.subscription_name }} has been past its TTL for {{ $value | humanizeDuration }}. Manual cleanup may be required.'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/cleanup.md'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT10M'
        }
      }
      {
        alert: 'E2EResourceGroupMetricsStale'
        enabled: true
        expression: 'absent(e2e_resource_group_expiry_timestamp)'
        for: 'PT30M'
        severity: 2
        labels: {
          severity: 'critical'
        }
        annotations: {
          summary: 'E2E resource group metrics are stale'
          description: 'No e2e_resource_group_expiry_timestamp metrics received for 30 minutes. The resource group collector may have stopped. Check the tenant-quota-collector pod status and Prometheus scrape target health.'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/dev-ci-monitoring.md#exporter-health-checks'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT10M'
        }
      }
    ]
  }
}

resource prowCIAlerts 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {
  name: 'prow-ci-alerts'
  location: resourceGroup().location
  properties: {
    enabled: alertingEnabled
    interval: 'PT1M'
    scopes: [
      azureMonitorWorkspaceId
    ]
    rules: [
      {
        alert: 'ProwCIHighFrequencyJobPermafailing'
        enabled: true
        expression: '(${prowHighFrequencyFailures} / ${prowHighFrequencyRuns}) == 1 and on (job_name, job_type) ${prowHighFrequencyRuns} >= ${prowHighFrequencyMinRuns}'
        for: 'PT15M'
        severity: 3
        labels: {
          severity: 'warning'
        }
        annotations: {
          summary: 'Prow CI job is consistently failing'
          description: '{{ $labels.job_name }} ({{ $labels.job_type }}) has failed every run in the 24-hour window with at least ${prowHighFrequencyMinRuns} completed runs.'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/operations.md'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT10M'
        }
      }
      {
        alert: 'ProwCIScheduledJobPermafailing'
        enabled: true
        expression: '(${prowScheduledFailures} / ${prowScheduledRuns}) == 1 and on (job_name, job_type) ${prowScheduledRuns} >= ${prowScheduledMinRuns}'
        for: 'PT30M'
        severity: 3
        labels: {
          severity: 'warning'
        }
        annotations: {
          summary: 'Scheduled Prow CI job is consistently failing'
          description: '{{ $labels.job_name }} ({{ $labels.job_type }}) has failed every run in the 24-hour window with at least ${prowScheduledMinRuns} completed runs.'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/operations.md'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT10M'
        }
      }
      {
        alert: 'ProwCIHealthcheckProvisionSuccessRateLow'
        enabled: true
        expression: 'label_replace(${prowHealthcheckConsecutiveFailures}, "region", "$1", "job_name", ".*-provision-(.*)") >= ${prowHealthcheckMaxConsecutiveFailures}'
        for: 'PT30M'
        severity: 3
        labels: {
          severity: 'warning'
        }
        annotations: {
          summary: 'Regional Prow provision healthcheck has ${prowHealthcheckMaxConsecutiveFailures}+ consecutive failures (12-hour sustained failure)'
          description: 'Provision healthchecks in {{ $labels.region }} have {{ $value }} consecutive failures (${prowHealthcheckMaxConsecutiveFailures} failures × 2h interval = 12-hour sustained failure window).'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/dev-region-load-management.md'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT10M'
        }
      }
      {
        alert: 'ProwCIE2EParallelDurationP95High'
        enabled: true
        expression: 'histogram_quantile(0.95, sum by (job_name, le) (prow_ci_job_duration_window_runs{job_name="pull-ci-Azure-ARO-HCP-main-e2e-parallel",result="success"})) > ${prowE2EParallelP95MaxSeconds} and on (job_name) sum by (job_name) (prow_ci_job_duration_window_runs{job_name="pull-ci-Azure-ARO-HCP-main-e2e-parallel",result="success",le="+Inf"}) >= ${prowE2EParallelMinSuccessfulRuns}'
        for: 'PT30M'
        severity: 3
        labels: {
          severity: 'warning'
        }
        annotations: {
          summary: 'Prow e2e-parallel P95 duration exceeds 3h'
          description: '{{ $labels.job_name }} successful-run P95 duration is {{ $value | humanizeDuration }} over the 24-hour window.'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/operations.md'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT10M'
        }
      }
      {
        alert: 'ProwCICollectionStale'
        enabled: true
        expression: 'time() - prow_ci_collection_last_success_timestamp_seconds > ${prowCollectionMaxAgeSeconds}'
        for: 'PT15M'
        severity: 2
        labels: {
          severity: 'critical'
        }
        annotations: {
          summary: 'Prow CI metrics collection is stale'
          description: 'The last successful Prow collection was {{ $value | humanizeDuration }} ago. Check exporter logs and connectivity to prow.ci.openshift.org.'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/dev-ci-monitoring.md#exporter-health-checks'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT10M'
        }
      }
      {
        alert: 'ProwCIInvalidJobsDetected'
        enabled: true
        expression: 'sum(increase(prow_ci_invalid_jobs_total[24h])) / (sum(prow_ci_cached_runs) + sum(increase(prow_ci_invalid_jobs_total[24h]))) > ${prowInvalidJobsMaxPercentage}'
        for: 'PT1M'
        severity: 3
        labels: {
          severity: 'warning'
        }
        annotations: {
          summary: 'High rate of malformed completed Prow CI jobs detected'
          description: 'Malformed completed Prow jobs exceeded 10% of all completed jobs in the last 24h.'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/dev-ci-monitoring.md#exporter-health-checks'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT10M'
        }
      }
      {
        alert: 'ProwCINoCachedRuns'
        enabled: true
        expression: 'prow_ci_collection_success == 1 and prow_ci_cached_runs == 0'
        for: 'PT15M'
        severity: 2
        labels: {
          severity: 'critical'
        }
        annotations: {
          summary: 'Prow collection succeeds but exports no completed runs'
          description: 'The exporter can reach Prow but has no cached ARO-HCP runs. Check repository matching and the Prow response format.'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/dev-ci-monitoring.md#exporter-health-checks'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT10M'
        }
      }
      {
        alert: 'ProwCIMergeQueueBlocked'
        enabled: true
        expression: 'prow_ci_job_consecutive_failures{job_type="batch"} >= ${prowBatchMaxConsecutiveFailures}'
        for: 'PT1M'
        severity: 2
        labels: {
          severity: 'critical'
        }
        annotations: {
          summary: 'Prow merge queue job has failed ${prowBatchMaxConsecutiveFailures} consecutive times'
          description: '{{ $labels.job_name }} has {{ $value }} consecutive Tide batch failures. Inspect the merge queue and failing job before retesting.'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/operations.md'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT10M'
        }
      }
      {
        alert: 'ProwCITrackedJobStalled'
        enabled: true
        expression: '((max by (job_name, job_type) (time() - prow_ci_tracked_job_last_completion_timestamp_seconds{job_name="${trackedJobAddons}"}) > ${prowTrackedJobStallAddonsMaxSeconds}) or (max by (job_name, job_type) (time() - prow_ci_tracked_job_last_completion_timestamp_seconds{job_name="${trackedJobControlPlane}"}) > ${prowTrackedJobStallControlPlaneMaxSeconds}) or (max by (job_name, job_type) (time() - prow_ci_tracked_job_last_completion_timestamp_seconds{job_name="${trackedJobObservability}"}) > ${prowTrackedJobStallObservabilityMaxSeconds})) and on() (time() - prow_ci_collection_last_success_timestamp_seconds < ${prowCollectionMaxAgeSeconds})'
        for: 'PT15M'
        severity: 3
        labels: {
          severity: 'warning'
        }
        annotations: {
          summary: 'Tracked imgctl Prow job has not completed in over its stall threshold'
          description: '{{ $labels.job_name }} last completed {{ $value | humanizeDuration }} ago, past its stall threshold. Check the job history on Prow.'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/operations.md#image-refresh-job-alerts'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT10M'
        }
      }
      {
        alert: 'ProwCITrackedJobSeriesAbsent'
        enabled: true
        expression: '((absent(prow_ci_tracked_job_last_completion_timestamp_seconds{job_name="${trackedJobAddons}"}) unless on(job_name) prow_ci_tracked_job_active_start_timestamp_seconds{job_name="${trackedJobAddons}"}) or (absent(prow_ci_tracked_job_last_completion_timestamp_seconds{job_name="${trackedJobControlPlane}"}) unless on(job_name) prow_ci_tracked_job_active_start_timestamp_seconds{job_name="${trackedJobControlPlane}"}) or (absent(prow_ci_tracked_job_last_completion_timestamp_seconds{job_name="${trackedJobObservability}"}) unless on(job_name) prow_ci_tracked_job_active_start_timestamp_seconds{job_name="${trackedJobObservability}"})) and on() (time() - prow_ci_collection_last_success_timestamp_seconds < ${prowCollectionMaxAgeSeconds})'
        for: 'PT30M'
        severity: 3
        labels: {
          severity: 'warning'
        }
        annotations: {
          summary: 'Tracked imgctl Prow job has no completed-run series'
          description: 'No completed-run series for {{ $labels.job_name }} and no run in flight. Check the job history on Prow and that the job still exists.'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/operations.md#image-refresh-job-alerts'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT10M'
        }
      }
      {
        alert: 'ProwCITrackedJobRunStuck'
        enabled: true
        expression: 'max by (job_name, job_type) (time() - prow_ci_tracked_job_active_start_timestamp_seconds{job_name=~"${trackedJobAddons}|${trackedJobControlPlane}|${trackedJobObservability}"}) > ${prowTrackedJobMaxDurationSeconds} and on() (time() - prow_ci_collection_last_success_timestamp_seconds < ${prowCollectionMaxAgeSeconds})'
        for: 'PT15M'
        severity: 3
        labels: {
          severity: 'warning'
        }
        annotations: {
          summary: 'Tracked imgctl Prow job run is stuck in flight'
          description: '{{ $labels.job_name }} run has been executing for {{ $value | humanizeDuration }} (bound 30m). Check the running build on Prow.'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/operations.md#image-refresh-job-alerts'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT10M'
        }
      }
      {
        alert: 'ProwCITrackedJobRepeatedFailures'
        enabled: true
        expression: '(max by (job_name, job_type) (max_over_time(prow_ci_tracked_job_consecutive_failures{job_name=~"${trackedJobAddons}|${trackedJobControlPlane}|${trackedJobObservability}"}[30m])) >= ${prowTrackedJobFailureStreak} unless on(job_name) prow_ci_tracked_job_consecutive_failures{job_name=~"${trackedJobAddons}|${trackedJobControlPlane}|${trackedJobObservability}"} < ${prowTrackedJobFailureStreak}) and on() (time() - prow_ci_collection_last_success_timestamp_seconds < ${prowCollectionMaxAgeSeconds})'
        for: 'PT15M'
        severity: 3
        labels: {
          severity: 'warning'
        }
        annotations: {
          summary: 'Tracked imgctl Prow job failed several runs in a row'
          description: '{{ $labels.job_name }} failed its last {{ $value }} completed runs. Check the first failing build on Prow.'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/operations.md#image-refresh-job-alerts'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT10M'
        }
      }
    ]
  }
}

resource imageBumperPRAlerts 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {
  name: 'image-bumper-pr-alerts'
  location: resourceGroup().location
  properties: {
    enabled: alertingEnabled
    interval: 'PT1M'
    scopes: [
      azureMonitorWorkspaceId
    ]
    rules: [
      {
        alert: 'ImageBumperPROpenTooLong'
        enabled: imageBumperPRsCollectionEnabled
        expression: 'max(image_bumper_prs_collection_last_success_timestamp_seconds) - on() group_right() max by (pr_number, bundle, html_url) (image_bumper_pr_created_timestamp_seconds) > ${imageBumperPRMaxAgeSeconds} and on() (time() - image_bumper_prs_collection_last_success_timestamp_seconds < ${imageBumperPRCollectionMaxAgeSeconds})'
        for: 'PT15M'
        severity: 3
        labels: {
          severity: 'warning'
        }
        annotations: {
          summary: 'Image bumper PR open longer than 24h: {{ $labels.bundle }} (#{{ $labels.pr_number }})'
          description: '{{ $labels.bundle }} image bumper PR #{{ $labels.pr_number }} has been open for {{ $value | humanizeDuration }}: {{ $labels.html_url }}. Check image_bumper_pr_info for current blocker.'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/operations.md#image-bumper-pr-alerts'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT10M'
        }
      }
      {
        alert: 'ImageBumperPRsCollectionStale'
        enabled: imageBumperPRsCollectionEnabled
        expression: 'absent(image_bumper_prs_collection_last_success_timestamp_seconds) or time() - image_bumper_prs_collection_last_success_timestamp_seconds > ${imageBumperPRCollectionMaxAgeSeconds}'
        for: 'PT15M'
        severity: 2
        labels: {
          severity: 'critical'
        }
        annotations: {
          summary: 'Image bumper PR inventory collection is stale or its metric is absent'
          description: 'The image bumper PR inventory collection succeeded too long ago, or the collection success metric is absent (for example because the exporter does not register the collector or lacks GitHub access). Check that the collector is enabled, the rollout is complete, and the configured GitHub API is reachable.'
          runbook_url: 'https://github.com/Azure/ARO-HCP/blob/main/docs/ci/dev-ci-monitoring.md#exporter-health-checks'
        }
        actions: [
          {
            actionGroupId: sharedActionGroupId
          }
        ]
        resolveConfiguration: {
          autoResolved: true
          timeToResolve: 'PT10M'
        }
      }
    ]
  }
}

output alertRuleGroupId string = tenantQuotaAlerts.id
output subscriptionAlertRuleGroupId string = subscriptionQuotaAlerts.id
output e2eExpiredRGAlertRuleGroupId string = e2eExpiredRGAlerts.id
output prowCIAlertRuleGroupId string = prowCIAlerts.id
output imageBumperPRAlertRuleGroupId string = imageBumperPRAlerts.id
