using '../templates/entra-app-lookup.bicep'

param applicationName = '{{ .mise.applicationName }}'
param enabled = {{ .mise.deploy }}
param manage = {{ .mise.manageEntraApp }}
param applicationId = '{{ .mise.applicationId }}'
