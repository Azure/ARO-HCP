using '../templates/kusto-grant-ingest.bicep'

param arobitKustoEnabled = {{ .arobit.kusto.enabled }}

param svcDatabaseName = '{{ .kusto.serviceLogsDatabase }}'
param hcpDatabaseName = '{{ .kusto.hostedControlPlaneLogsDatabase }}'
param allAroHcpLogsDatabaseName = '{{ .kusto.allAroHcpLogsDatabase }}'

param kustoResourceId = '__kustoResourceId__'

param clusterLogPrincipalId = '__clusterLogPrincipalId__'
param adminApiPrincipalId = '__adminApiPrincipalId__'
param exporterPrincipalId = '__exporterPrincipalId__'

param backendPrincipalId = '__backendPrincipalId__'
param monitoringEventsDatabaseName = '{{ .kusto.monitoringEventsDatabase }}'

param clusterType = 'svc'
