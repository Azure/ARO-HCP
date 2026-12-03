param azureMonitoring string

param location string = resourceGroup().location

resource hcpKmsRecordingRules 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {
  name: 'hcp-kms-recording-rules'
  location: location
  properties: {
    scopes: [
      azureMonitoring
    ]
    enabled: true
    interval: 'PT1M'
    rules: [
      {
        record: 'hostedClusterAPI_kubeapiserver_available:ratio_avg_30d'
        expression: 'avg by (name, namespace, _id, resource_id, cluster, region) (avg_over_time(hostedClusterAPI_kubeapiserver_available{status="True"}[30d])) and on (name, namespace, _id, resource_id, cluster) count by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available)'
      }
      {
        record: 'hostedClusterAPI_kubeapiserver_available:ratio_avg_7d'
        expression: 'avg by (name, namespace, _id, resource_id, cluster, region) (avg_over_time(hostedClusterAPI_kubeapiserver_available{status="True"}[1w])) and on (name, namespace, _id, resource_id, cluster) count by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available)'
      }
      {
        record: 'hostedClusterAPI_kubeapiserver_available:ratio_avg_1d'
        expression: 'avg by (name, namespace, _id, resource_id, cluster, region) (avg_over_time(hostedClusterAPI_kubeapiserver_available{status="True"}[1d])) and on (name, namespace, _id, resource_id, cluster) count by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available)'
      }
      {
        record: 'hostedClusterAPI_kubeapiserver_available:ratio_avg_3d'
        expression: 'avg by (name, namespace, _id, resource_id, cluster, region) (avg_over_time(hostedClusterAPI_kubeapiserver_available{status="True"}[3d])) and on (name, namespace, _id, resource_id, cluster) count by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available)'
      }
      {
        record: 'hostedClusterAPI_kubeapiserver_available:sum_over_time_30m'
        expression: 'sum by (name, namespace, _id, resource_id, cluster, region) (sum_over_time(hostedClusterAPI_kubeapiserver_available{status="True"}[30m])) and on (name, namespace, _id, resource_id, cluster) count by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available)'
      }
      {
        record: 'hostedClusterAPI_kubeapiserver_available:sum_over_time_1h'
        expression: 'sum by (name, namespace, _id, resource_id, cluster, region) (sum_over_time(hostedClusterAPI_kubeapiserver_available{status="True"}[1h])) and on (name, namespace, _id, resource_id, cluster) count by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available)'
      }
      {
        record: 'hostedClusterAPI_kubeapiserver_available:sum_over_time_2h'
        expression: 'sum by (name, namespace, _id, resource_id, cluster, region) (sum_over_time(hostedClusterAPI_kubeapiserver_available{status="True"}[2h])) and on (name, namespace, _id, resource_id, cluster) count by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available)'
      }
      {
        record: 'hostedClusterAPI_kubeapiserver_available:sum_over_time_6h'
        expression: 'sum by (name, namespace, _id, resource_id, cluster, region) (sum_over_time(hostedClusterAPI_kubeapiserver_available{status="True"}[6h])) and on (name, namespace, _id, resource_id, cluster) count by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available)'
      }
      {
        record: 'hostedClusterAPI_kubeapiserver_available:count_over_time_30m'
        expression: 'sum by (name, namespace, _id, resource_id, cluster, region) (count_over_time(hostedClusterAPI_kubeapiserver_available{status="True"}[30m])) and on (name, namespace, _id, resource_id, cluster) count by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available)'
      }
      {
        record: 'hostedClusterAPI_kubeapiserver_available:count_over_time_1h'
        expression: 'sum by (name, namespace, _id, resource_id, cluster, region) (count_over_time(hostedClusterAPI_kubeapiserver_available{status="True"}[1h])) and on (name, namespace, _id, resource_id, cluster) count by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available)'
      }
      {
        record: 'hostedClusterAPI_kubeapiserver_available:count_over_time_2h'
        expression: 'sum by (name, namespace, _id, resource_id, cluster, region) (count_over_time(hostedClusterAPI_kubeapiserver_available{status="True"}[2h])) and on (name, namespace, _id, resource_id, cluster) count by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available)'
      }
      {
        record: 'hostedClusterAPI_kubeapiserver_available:count_over_time_6h'
        expression: 'sum by (name, namespace, _id, resource_id, cluster, region) (count_over_time(hostedClusterAPI_kubeapiserver_available{status="True"}[6h])) and on (name, namespace, _id, resource_id, cluster) count by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available)'
      }
      {
        record: 'hostedClusterAPI_kubeapiserver_available:count_over_time_1d'
        expression: 'sum by (name, namespace, _id, resource_id, cluster, region) (count_over_time(hostedClusterAPI_kubeapiserver_available{status="True"}[1d])) and on (name, namespace, _id, resource_id, cluster) count by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available)'
      }
      {
        record: 'hostedClusterAPI_kubeapiserver_available:count_over_time_3d'
        expression: 'sum by (name, namespace, _id, resource_id, cluster, region) (count_over_time(hostedClusterAPI_kubeapiserver_available{status="True"}[3d])) and on (name, namespace, _id, resource_id, cluster) count by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available)'
      }
      {
        record: 'hostedClusterAPI_kubeapiserver_available:sli_sum_15m'
        expression: '(sum by (name, namespace, _id, resource_id, cluster, region) (sum_over_time((hostedClusterAPI_kubeapiserver_available{status="True"} and on (name, namespace, _id, resource_id, cluster) max by (name, namespace, _id, resource_id, cluster, region) ((hostedClusterAPI_kubeapiserver_available offset 15m) >= 0))[15m:1m])) and on (name, namespace, _id, resource_id, cluster) count by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available)) unless on (name, namespace, _id, resource_id, cluster) (hostedClusterAPI_deletion_timestamp_seconds > 0)'
      }
      {
        record: 'hostedClusterAPI_kubeapiserver_available:sli_count_15m'
        expression: '(sum by (name, namespace, _id, resource_id, cluster, region) (count_over_time((max by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available) and on (name, namespace, _id, resource_id, cluster) max by (name, namespace, _id, resource_id, cluster, region) ((hostedClusterAPI_kubeapiserver_available offset 15m) >= 0))[15m:1m])) and on (name, namespace, _id, resource_id, cluster) count by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available)) unless on (name, namespace, _id, resource_id, cluster) (hostedClusterAPI_deletion_timestamp_seconds > 0)'
      }
      {
        record: 'hostedClusterAPI_kubeapiserver_available:sli_sum_6h'
        expression: '(sum by (name, namespace, _id, resource_id, cluster, region) (sum_over_time((hostedClusterAPI_kubeapiserver_available{status="True"} and on (name, namespace, _id, resource_id, cluster) max by (name, namespace, _id, resource_id, cluster, region) ((hostedClusterAPI_kubeapiserver_available offset 15m) >= 0))[6h:5m])) and on (name, namespace, _id, resource_id, cluster) count by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available)) unless on (name, namespace, _id, resource_id, cluster) (hostedClusterAPI_deletion_timestamp_seconds > 0)'
      }
      {
        record: 'hostedClusterAPI_kubeapiserver_available:sli_count_6h'
        expression: '(sum by (name, namespace, _id, resource_id, cluster, region) (count_over_time((max by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available) and on (name, namespace, _id, resource_id, cluster) max by (name, namespace, _id, resource_id, cluster, region) ((hostedClusterAPI_kubeapiserver_available offset 15m) >= 0))[6h:5m])) and on (name, namespace, _id, resource_id, cluster) count by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available)) unless on (name, namespace, _id, resource_id, cluster) (hostedClusterAPI_deletion_timestamp_seconds > 0)'
      }
      {
        record: 'hostedClusterAPI_kubeapiserver_available:sli_sum_3d'
        expression: '(sum by (name, namespace, _id, resource_id, cluster, region) (sum_over_time((hostedClusterAPI_kubeapiserver_available{status="True"} and on (name, namespace, _id, resource_id, cluster) max by (name, namespace, _id, resource_id, cluster, region) ((hostedClusterAPI_kubeapiserver_available offset 15m) >= 0))[3d:30m])) and on (name, namespace, _id, resource_id, cluster) count by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available)) unless on (name, namespace, _id, resource_id, cluster) (hostedClusterAPI_deletion_timestamp_seconds > 0)'
      }
      {
        record: 'hostedClusterAPI_kubeapiserver_available:sli_count_3d'
        expression: '(sum by (name, namespace, _id, resource_id, cluster, region) (count_over_time((max by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available) and on (name, namespace, _id, resource_id, cluster) max by (name, namespace, _id, resource_id, cluster, region) ((hostedClusterAPI_kubeapiserver_available offset 15m) >= 0))[3d:30m])) and on (name, namespace, _id, resource_id, cluster) count by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available)) unless on (name, namespace, _id, resource_id, cluster) (hostedClusterAPI_deletion_timestamp_seconds > 0)'
      }
    ]
  }
}

resource hcpKasApiserverRequestRecordingRules 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {
  name: 'hcp-kas-apiserver-request-recording-rules'
  location: location
  properties: {
    scopes: [
      azureMonitoring
    ]
    enabled: true
    interval: 'PT1M'
    rules: [
      {
        record: 'kas:apiserver_request_total:rate5m'
        expression: 'sum by (namespace, cluster, region) (rate(apiserver_request_total{namespace=~"ocm-.*"}[5m]))'
      }
      {
        record: 'kas:apiserver_request_5xx:rate5m'
        expression: 'sum by (namespace, cluster, region) (rate(apiserver_request_total{code=~"5..",namespace=~"ocm-.*"}[5m]))'
      }
      {
        record: 'kas:apiserver_request_total:rate_avg_30d'
        expression: 'avg_over_time(kas:apiserver_request_total:rate5m[30d:5m])'
      }
      {
        record: 'kas:apiserver_request_5xx:rate_avg_30d'
        expression: 'avg_over_time(kas:apiserver_request_5xx:rate5m[30d:5m])'
      }
      {
        record: 'kas:apiserver_request_total:rate_avg_1h'
        expression: 'avg_over_time(kas:apiserver_request_total:rate5m[1h])'
      }
      {
        record: 'kas:apiserver_request_5xx:rate_avg_1h'
        expression: 'avg_over_time(kas:apiserver_request_5xx:rate5m[1h])'
      }
      {
        record: 'kas:apiserver_request_total:rate_avg_6h'
        expression: 'avg_over_time(kas:apiserver_request_total:rate5m[6h])'
      }
      {
        record: 'kas:apiserver_request_5xx:rate_avg_6h'
        expression: 'avg_over_time(kas:apiserver_request_5xx:rate5m[6h])'
      }
      {
        record: 'kas:apiserver_request_total:rate_avg_3d'
        expression: 'avg_over_time(kas:apiserver_request_total:rate5m[3d])'
      }
      {
        record: 'kas:apiserver_request_5xx:rate_avg_3d'
        expression: 'avg_over_time(kas:apiserver_request_5xx:rate5m[3d])'
      }
      {
        record: 'kas:apiserver_request_total:rate_avg_5m'
        expression: 'avg_over_time(kas:apiserver_request_total:rate5m[5m])'
      }
      {
        record: 'kas:apiserver_request_5xx:rate_avg_5m'
        expression: 'avg_over_time(kas:apiserver_request_5xx:rate5m[5m])'
      }
      {
        record: 'kas:apiserver_request_total:rate_avg_30m'
        expression: 'avg_over_time(kas:apiserver_request_total:rate5m[30m])'
      }
      {
        record: 'kas:apiserver_request_5xx:rate_avg_30m'
        expression: 'avg_over_time(kas:apiserver_request_5xx:rate5m[30m])'
      }
    ]
  }
}

resource hcpKasLatencyRecordingRules 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {
  name: 'hcp-kas-latency-recording-rules'
  location: location
  properties: {
    scopes: [
      azureMonitoring
    ]
    enabled: true
    interval: 'PT1M'
    rules: [
      {
        record: 'kas:apiserver_request_terminations:rate5m'
        expression: 'sum by (namespace, cluster, region) (rate(apiserver_request_terminations_total{namespace=~"ocm-.*"}[5m]))'
      }
      {
        record: 'kas:apiserver_inflight_requests:avg_5m'
        expression: 'avg_over_time(sum by (namespace, cluster, request_kind, region) (apiserver_current_inflight_requests{namespace=~"ocm-.*"})[5m:1m])'
      }
    ]
  }
}

resource userjourneyKubeapiserverAvailabilityRecordingRules 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {
  name: 'userjourney-kubeapiserver-availability-recording-rules'
  location: location
  properties: {
    scopes: [
      azureMonitoring
    ]
    enabled: true
    interval: 'PT1M'
    rules: [
      {
        record: 'hostedClusterAPI_kubeapiserver_available:sli_sum_5m'
        expression: '(sum by (name, namespace, _id, resource_id, cluster, region) (sum_over_time((hostedClusterAPI_kubeapiserver_available{status="True"} and on (name, namespace, _id, resource_id, cluster) max by (name, namespace, _id, resource_id, cluster, region) ((hostedClusterAPI_kubeapiserver_available offset 15m) >= 0))[5m:1m])) and on (name, namespace, _id, resource_id, cluster) count by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available)) unless on (name, namespace, _id, resource_id, cluster) (hostedClusterAPI_deletion_timestamp_seconds > 0)'
      }
      {
        record: 'hostedClusterAPI_kubeapiserver_available:sli_count_5m'
        expression: '(sum by (name, namespace, _id, resource_id, cluster, region) (count_over_time((max by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available) and on (name, namespace, _id, resource_id, cluster) max by (name, namespace, _id, resource_id, cluster, region) ((hostedClusterAPI_kubeapiserver_available offset 15m) >= 0))[5m:1m])) and on (name, namespace, _id, resource_id, cluster) count by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available)) unless on (name, namespace, _id, resource_id, cluster) (hostedClusterAPI_deletion_timestamp_seconds > 0)'
      }
      {
        record: 'hostedClusterAPI_kubeapiserver_available:sli_sum_1h'
        expression: '(sum by (name, namespace, _id, resource_id, cluster, region) (sum_over_time((hostedClusterAPI_kubeapiserver_available{status="True"} and on (name, namespace, _id, resource_id, cluster) max by (name, namespace, _id, resource_id, cluster, region) ((hostedClusterAPI_kubeapiserver_available offset 15m) >= 0))[1h:1m])) and on (name, namespace, _id, resource_id, cluster) count by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available)) unless on (name, namespace, _id, resource_id, cluster) (hostedClusterAPI_deletion_timestamp_seconds > 0)'
      }
      {
        record: 'hostedClusterAPI_kubeapiserver_available:sli_count_1h'
        expression: '(sum by (name, namespace, _id, resource_id, cluster, region) (count_over_time((max by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available) and on (name, namespace, _id, resource_id, cluster) max by (name, namespace, _id, resource_id, cluster, region) ((hostedClusterAPI_kubeapiserver_available offset 15m) >= 0))[1h:1m])) and on (name, namespace, _id, resource_id, cluster) count by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available)) unless on (name, namespace, _id, resource_id, cluster) (hostedClusterAPI_deletion_timestamp_seconds > 0)'
      }
      {
        record: 'hostedClusterAPI_kubeapiserver_available:sli_sum_30m'
        expression: '(sum by (name, namespace, _id, resource_id, cluster, region) (sum_over_time((hostedClusterAPI_kubeapiserver_available{status="True"} and on (name, namespace, _id, resource_id, cluster) max by (name, namespace, _id, resource_id, cluster, region) ((hostedClusterAPI_kubeapiserver_available offset 15m) >= 0))[30m:1m])) and on (name, namespace, _id, resource_id, cluster) count by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available)) unless on (name, namespace, _id, resource_id, cluster) (hostedClusterAPI_deletion_timestamp_seconds > 0)'
      }
      {
        record: 'hostedClusterAPI_kubeapiserver_available:sli_count_30m'
        expression: '(sum by (name, namespace, _id, resource_id, cluster, region) (count_over_time((max by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available) and on (name, namespace, _id, resource_id, cluster) max by (name, namespace, _id, resource_id, cluster, region) ((hostedClusterAPI_kubeapiserver_available offset 15m) >= 0))[30m:1m])) and on (name, namespace, _id, resource_id, cluster) count by (name, namespace, _id, resource_id, cluster, region) (hostedClusterAPI_kubeapiserver_available)) unless on (name, namespace, _id, resource_id, cluster) (hostedClusterAPI_deletion_timestamp_seconds > 0)'
      }
    ]
  }
}

resource etcdDiskBackendCommitBucketRates 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {
  name: 'etcd_disk_backend_commit_bucket_rates'
  location: location
  properties: {
    scopes: [
      azureMonitoring
    ]
    enabled: true
    interval: 'PT1M'
    rules: [
      {
        record: 'namespace_cluster_pod:etcd_disk_backend_commit_duration_seconds_bucket:rate5m'
        expression: 'sum by (namespace, cluster, pod, le, region) (max without (prometheus_replica) (rate(etcd_disk_backend_commit_duration_seconds_bucket{namespace=~"ocm-.*"}[5m])))'
      }
      {
        record: 'namespace_cluster_pod:etcd_disk_backend_commit_duration_seconds_bucket:rate30m'
        expression: 'sum by (namespace, cluster, pod, le, region) (max without (prometheus_replica) (rate(etcd_disk_backend_commit_duration_seconds_bucket{namespace=~"ocm-.*"}[30m])))'
      }
      {
        record: 'namespace_cluster_pod:etcd_disk_backend_commit_duration_seconds_bucket:rate1h'
        expression: 'sum by (namespace, cluster, pod, le, region) (max without (prometheus_replica) (rate(etcd_disk_backend_commit_duration_seconds_bucket{namespace=~"ocm-.*"}[1h])))'
      }
      {
        record: 'namespace_cluster_pod:etcd_disk_backend_commit_duration_seconds_bucket:rate6h'
        expression: 'sum by (namespace, cluster, pod, le, region) (max without (prometheus_replica) (rate(etcd_disk_backend_commit_duration_seconds_bucket{namespace=~"ocm-.*"}[6h])))'
      }
      {
        record: 'namespace_cluster_pod:etcd_disk_backend_commit_duration_seconds_bucket:rate3d'
        expression: 'sum by (namespace, cluster, pod, le, region) (max without (prometheus_replica) (rate(etcd_disk_backend_commit_duration_seconds_bucket{namespace=~"ocm-.*"}[3d])))'
      }
    ]
  }
}

resource etcdNetworkPeerRoundTripTimeBucketRates 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {
  name: 'etcd_network_peer_round_trip_time_bucket_rates'
  location: location
  properties: {
    scopes: [
      azureMonitoring
    ]
    enabled: true
    interval: 'PT1M'
    rules: [
      {
        record: 'namespace_cluster:etcd_network_peer_round_trip_time_seconds_bucket:rate5m'
        expression: 'sum by (namespace, cluster, le, region) (max without (prometheus_replica) (rate(etcd_network_peer_round_trip_time_seconds_bucket{namespace=~"ocm-.*"}[5m])))'
      }
      {
        record: 'namespace_cluster:etcd_network_peer_round_trip_time_seconds_bucket:rate30m'
        expression: 'sum by (namespace, cluster, le, region) (max without (prometheus_replica) (rate(etcd_network_peer_round_trip_time_seconds_bucket{namespace=~"ocm-.*"}[30m])))'
      }
      {
        record: 'namespace_cluster:etcd_network_peer_round_trip_time_seconds_bucket:rate1h'
        expression: 'sum by (namespace, cluster, le, region) (max without (prometheus_replica) (rate(etcd_network_peer_round_trip_time_seconds_bucket{namespace=~"ocm-.*"}[1h])))'
      }
      {
        record: 'namespace_cluster:etcd_network_peer_round_trip_time_seconds_bucket:rate6h'
        expression: 'sum by (namespace, cluster, le, region) (max without (prometheus_replica) (rate(etcd_network_peer_round_trip_time_seconds_bucket{namespace=~"ocm-.*"}[6h])))'
      }
      {
        record: 'namespace_cluster:etcd_network_peer_round_trip_time_seconds_bucket:rate3d'
        expression: 'sum by (namespace, cluster, le, region) (max without (prometheus_replica) (rate(etcd_network_peer_round_trip_time_seconds_bucket{namespace=~"ocm-.*"}[3d])))'
      }
    ]
  }
}

resource etcdDiskWalFsyncBucketRates 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {
  name: 'etcd_disk_wal_fsync_bucket_rates'
  location: location
  properties: {
    scopes: [
      azureMonitoring
    ]
    enabled: true
    interval: 'PT1M'
    rules: [
      {
        record: 'namespace_cluster_pod:etcd_disk_wal_fsync_duration_seconds_bucket:rate5m'
        expression: 'sum by (namespace, cluster, pod, le, region) (max without (prometheus_replica) (rate(etcd_disk_wal_fsync_duration_seconds_bucket{namespace=~"ocm-.*"}[5m])))'
      }
      {
        record: 'namespace_cluster_pod:etcd_disk_wal_fsync_duration_seconds_bucket:rate30m'
        expression: 'sum by (namespace, cluster, pod, le, region) (max without (prometheus_replica) (rate(etcd_disk_wal_fsync_duration_seconds_bucket{namespace=~"ocm-.*"}[30m])))'
      }
      {
        record: 'namespace_cluster_pod:etcd_disk_wal_fsync_duration_seconds_bucket:rate1h'
        expression: 'sum by (namespace, cluster, pod, le, region) (max without (prometheus_replica) (rate(etcd_disk_wal_fsync_duration_seconds_bucket{namespace=~"ocm-.*"}[1h])))'
      }
      {
        record: 'namespace_cluster_pod:etcd_disk_wal_fsync_duration_seconds_bucket:rate6h'
        expression: 'sum by (namespace, cluster, pod, le, region) (max without (prometheus_replica) (rate(etcd_disk_wal_fsync_duration_seconds_bucket{namespace=~"ocm-.*"}[6h])))'
      }
      {
        record: 'namespace_cluster_pod:etcd_disk_wal_fsync_duration_seconds_bucket:rate3d'
        expression: 'sum by (namespace, cluster, pod, le, region) (max without (prometheus_replica) (rate(etcd_disk_wal_fsync_duration_seconds_bucket{namespace=~"ocm-.*"}[3d])))'
      }
    ]
  }
}

resource etcdRequestDurationBucketRates 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {
  name: 'etcd_request_duration_bucket_rates'
  location: location
  properties: {
    scopes: [
      azureMonitoring
    ]
    enabled: true
    interval: 'PT1M'
    rules: [
      {
        record: 'namespace_cluster_pod:etcd_request_duration_seconds_bucket:rate5m'
        expression: 'sum by (namespace, cluster, pod, le, region) (max without (prometheus_replica) (rate(etcd_request_duration_seconds_bucket{namespace=~"ocm-.*"}[5m])))'
      }
      {
        record: 'namespace_cluster_pod:etcd_request_duration_seconds_bucket:rate30m'
        expression: 'sum by (namespace, cluster, pod, le, region) (max without (prometheus_replica) (rate(etcd_request_duration_seconds_bucket{namespace=~"ocm-.*"}[30m])))'
      }
      {
        record: 'namespace_cluster_pod:etcd_request_duration_seconds_bucket:rate1h'
        expression: 'sum by (namespace, cluster, pod, le, region) (max without (prometheus_replica) (rate(etcd_request_duration_seconds_bucket{namespace=~"ocm-.*"}[1h])))'
      }
      {
        record: 'namespace_cluster_pod:etcd_request_duration_seconds_bucket:rate6h'
        expression: 'sum by (namespace, cluster, pod, le, region) (max without (prometheus_replica) (rate(etcd_request_duration_seconds_bucket{namespace=~"ocm-.*"}[6h])))'
      }
      {
        record: 'namespace_cluster_pod:etcd_request_duration_seconds_bucket:rate3d'
        expression: 'sum by (namespace, cluster, pod, le, region) (max without (prometheus_replica) (rate(etcd_request_duration_seconds_bucket{namespace=~"ocm-.*"}[3d])))'
      }
    ]
  }
}

resource hcpEtcdGrpcLatencyRecordingRules 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {
  name: 'hcp-etcd-grpc-latency-recording-rules'
  location: location
  properties: {
    scopes: [
      azureMonitoring
    ]
    enabled: true
    interval: 'PT1M'
    rules: [
      {
        record: 'etcd:grpc_server_handling:read_latency_p99:rate5m'
        expression: 'histogram_quantile(0.99, sum by (namespace, cluster, le, region) (rate(grpc_server_handling_seconds_bucket{grpc_method="Range",grpc_service="etcdserverpb.KV",namespace=~"ocm-.*"}[5m])))'
      }
      {
        record: 'etcd:grpc_server_handling:read_latency_p95:rate5m'
        expression: 'histogram_quantile(0.95, sum by (namespace, cluster, le, region) (rate(grpc_server_handling_seconds_bucket{grpc_method="Range",grpc_service="etcdserverpb.KV",namespace=~"ocm-.*"}[5m])))'
      }
      {
        record: 'etcd:grpc_server_handling:write_latency_p99:rate5m'
        expression: 'histogram_quantile(0.99, sum by (namespace, cluster, le, region) (rate(grpc_server_handling_seconds_bucket{grpc_method="Txn",grpc_service="etcdserverpb.KV",namespace=~"ocm-.*"}[5m])))'
      }
      {
        record: 'etcd:grpc_server_handling:write_latency_p95:rate5m'
        expression: 'histogram_quantile(0.95, sum by (namespace, cluster, le, region) (rate(grpc_server_handling_seconds_bucket{grpc_method="Txn",grpc_service="etcdserverpb.KV",namespace=~"ocm-.*"}[5m])))'
      }
    ]
  }
}

resource arohcpIngressHcpLivenessFilter 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {
  name: 'arohcp_ingress_hcp_liveness_filter'
  location: location
  properties: {
    scopes: [
      azureMonitoring
    ]
    enabled: true
    interval: 'PT1M'
    rules: [
      {
        record: 'hostedClusterAPI_kubeapiserver_available:live'
        expression: 'hostedClusterAPI_kubeapiserver_available{status="True"} == 1 unless on (_id) (hostedClusterAPI_deletion_timestamp_seconds > 0)'
      }
    ]
  }
}

resource arohcpIngressAvailabilitySloRecordingRules 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {
  name: 'arohcp_ingress_availability_slo_recording_rules'
  location: location
  properties: {
    scopes: [
      azureMonitoring
    ]
    enabled: true
    interval: 'PT1M'
    rules: [
      {
        record: 'availability:ingress_canary:ratio'
        expression: 'sum by (_id, cluster, region) (max without (prometheus_replica) (ingress_canary_route_reachable)) / count by (_id, cluster, region) (max without (prometheus_replica) (ingress_canary_route_reachable))'
      }
      {
        record: 'errors:ingress_canary:error_rate'
        expression: '1 - availability:ingress_canary:ratio'
      }
    ]
  }
}

resource arohcpIngressAvailabilitySloWindowedRecordingRules 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {
  name: 'arohcp_ingress_availability_slo_windowed_recording_rules'
  location: location
  properties: {
    scopes: [
      azureMonitoring
    ]
    enabled: true
    interval: 'PT1M'
    rules: [
      {
        record: 'errors:ingress_canary:succeeded_1m'
        expression: 'sum by (_id, cluster, region) (max without (prometheus_replica) (ingress_canary_route_reachable))'
      }
      {
        record: 'errors:ingress_canary:total_1m'
        expression: 'count by (_id, cluster, region) (max without (prometheus_replica) (ingress_canary_route_reachable))'
      }
      {
        record: 'errors:ingress_canary:succeeded_5m'
        expression: 'sum_over_time(errors:ingress_canary:succeeded_1m[5m])'
      }
      {
        record: 'errors:ingress_canary:total_5m'
        expression: 'sum_over_time(errors:ingress_canary:total_1m[5m])'
      }
      {
        record: 'errors:ingress_canary:failed_5m'
        expression: 'errors:ingress_canary:total_5m - errors:ingress_canary:succeeded_5m'
      }
      {
        record: 'errors:ingress_canary:error_rate_5m'
        expression: 'errors:ingress_canary:failed_5m / clamp_min(errors:ingress_canary:total_5m, 1)'
      }
      {
        record: 'errors:ingress_canary:succeeded_30m'
        expression: 'sum_over_time(errors:ingress_canary:succeeded_1m[30m])'
      }
      {
        record: 'errors:ingress_canary:total_30m'
        expression: 'sum_over_time(errors:ingress_canary:total_1m[30m])'
      }
      {
        record: 'errors:ingress_canary:failed_30m'
        expression: 'errors:ingress_canary:total_30m - errors:ingress_canary:succeeded_30m'
      }
      {
        record: 'errors:ingress_canary:error_rate_30m'
        expression: 'errors:ingress_canary:failed_30m / clamp_min(errors:ingress_canary:total_30m, 1)'
      }
      {
        record: 'errors:ingress_canary:succeeded_1h'
        expression: 'sum_over_time(errors:ingress_canary:succeeded_1m[1h])'
      }
      {
        record: 'errors:ingress_canary:total_1h'
        expression: 'sum_over_time(errors:ingress_canary:total_1m[1h])'
      }
      {
        record: 'errors:ingress_canary:failed_1h'
        expression: 'errors:ingress_canary:total_1h - errors:ingress_canary:succeeded_1h'
      }
      {
        record: 'errors:ingress_canary:error_rate_1h'
        expression: 'errors:ingress_canary:failed_1h / clamp_min(errors:ingress_canary:total_1h, 1)'
      }
    ]
  }
}

resource arohcpIngressAvailabilitySloWindowedRecordingRulesSlow 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {
  name: 'arohcp_ingress_availability_slo_windowed_recording_rules_slow'
  location: location
  properties: {
    scopes: [
      azureMonitoring
    ]
    enabled: true
    interval: 'PT1M'
    rules: [
      {
        record: 'errors:ingress_canary:succeeded_1m_slow'
        expression: 'sum by (_id, cluster, region) (max without (prometheus_replica) (ingress_canary_route_reachable))'
      }
      {
        record: 'errors:ingress_canary:total_1m_slow'
        expression: 'count by (_id, cluster, region) (max without (prometheus_replica) (ingress_canary_route_reachable))'
      }
      {
        record: 'errors:ingress_canary:succeeded_6h'
        expression: 'sum_over_time(errors:ingress_canary:succeeded_1m_slow[6h])'
      }
      {
        record: 'errors:ingress_canary:total_6h'
        expression: 'sum_over_time(errors:ingress_canary:total_1m_slow[6h])'
      }
      {
        record: 'errors:ingress_canary:failed_6h'
        expression: 'errors:ingress_canary:total_6h - errors:ingress_canary:succeeded_6h'
      }
      {
        record: 'errors:ingress_canary:error_rate_6h'
        expression: 'errors:ingress_canary:failed_6h / clamp_min(errors:ingress_canary:total_6h, 1)'
      }
      {
        record: 'errors:ingress_canary:succeeded_3d'
        expression: 'sum_over_time(errors:ingress_canary:succeeded_1m_slow[3d])'
      }
      {
        record: 'errors:ingress_canary:total_3d'
        expression: 'sum_over_time(errors:ingress_canary:total_1m_slow[3d])'
      }
      {
        record: 'errors:ingress_canary:failed_3d'
        expression: 'errors:ingress_canary:total_3d - errors:ingress_canary:succeeded_3d'
      }
      {
        record: 'errors:ingress_canary:error_rate_3d'
        expression: 'errors:ingress_canary:failed_3d / clamp_min(errors:ingress_canary:total_3d, 1)'
      }
    ]
  }
}

resource arohcpIngressLatencySloRecordingRules 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {
  name: 'arohcp_ingress_latency_slo_recording_rules'
  location: location
  properties: {
    scopes: [
      azureMonitoring
    ]
    enabled: true
    interval: 'PT1M'
    rules: [
      {
        record: 'latency:ingress_canary:ratio'
        expression: 'sum by (_id, cluster, region) (rate(ingress_canary_check_duration_bucket{le="200.0"}[5m] offset 5m) and ignoring (le) (topk without (prometheus_replica, le) (1, rate(ingress_canary_check_duration_bucket{le="+inf"}[5m] offset 5m)))) / sum by (_id, cluster, region) (topk without (prometheus_replica, le) (1, rate(ingress_canary_check_duration_bucket{le="+inf"}[5m] offset 5m)))'
      }
      {
        record: 'errors:ingress_canary_latency:error_rate'
        expression: '1 - latency:ingress_canary:ratio'
      }
    ]
  }
}

resource arohcpNamespaceHcpClusterResourceIdRecordingRules 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {
  name: 'arohcp_namespace_hcp_cluster_resource_id_recording_rules'
  location: location
  properties: {
    scopes: [
      azureMonitoring
    ]
    enabled: true
    interval: 'PT1M'
    rules: [
      {
        record: 'info:kube_namespace:hcp_cluster_resource_id'
        expression: 'label_replace(max without (prometheus_replica, instance, pod, container, endpoint, service) (kube_namespace_annotations{annotation_azure_microsoft_com_hcp_cluster_azure_resource_id!="",job="kube-state-metrics"}), "hcp_cluster_resource_id", "$1", "annotation_azure_microsoft_com_hcp_cluster_azure_resource_id", "(.*)")'
      }
      {
        record: 'info:kube_namespace:hcp_cluster_subscription_id'
        expression: 'label_replace(max without (prometheus_replica, instance, pod, container, endpoint, service) (kube_namespace_annotations{annotation_azure_microsoft_com_hcp_cluster_azure_resource_id=~"(?i)/subscriptions/[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}/resourcegroups/.*",job="kube-state-metrics"}), "hcp_cluster_subscription_id", "$1", "annotation_azure_microsoft_com_hcp_cluster_azure_resource_id", "(?i)/subscriptions/([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})/resourcegroups/.*")'
      }
    ]
  }
}

resource arohcpNodeDrainRecordingRules 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {
  name: 'arohcp_node_drain_recording_rules'
  location: location
  properties: {
    scopes: [
      azureMonitoring
    ]
    enabled: true
    interval: 'PT1M'
    rules: [
      {
        record: 'duration:capiMachine_node_draining:seconds'
        expression: '(time() - max by (cluster, namespace, name, node, node_pool, region) (capiMachine_node_drain_start_time_seconds)) and on (cluster, namespace, name) (max by (cluster, namespace, name, region) (capiMachine_deleting_stage{reason="DrainingNode"}))'
      }
    ]
  }
}

resource arohcpSwiftNetworkingSloRecordingRules 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {
  name: 'arohcp_swift_networking_slo_recording_rules'
  location: location
  properties: {
    scopes: [
      azureMonitoring
    ]
    enabled: true
    interval: 'PT1M'
    rules: [
      {
        record: 'swift_router_replicas:available'
        expression: 'sum by (cluster, region) (max by (cluster, namespace, deployment, region) (kube_deployment_status_replicas_available{deployment="router",job="kube-state-metrics",namespace=~"ocm-.*"}) - clamp_min(max by (cluster, namespace, deployment, region) (kube_deployment_status_replicas_available{deployment="router",job="kube-state-metrics",namespace=~"ocm-.*"}) - max by (cluster, namespace, deployment, region) (kube_deployment_spec_replicas{deployment="router",job="kube-state-metrics",namespace=~"ocm-.*"}), 0))'
      }
      {
        record: 'swift_router_replicas:configured'
        expression: 'sum by (cluster, region) (max by (cluster, namespace, deployment, region) (kube_deployment_spec_replicas{deployment="router",job="kube-state-metrics",namespace=~"ocm-.*"}))'
      }
      {
        record: 'swift_router_replicas:unavailable_sustained'
        expression: 'sum by (cluster, region) (min_over_time(clamp_min(max by (cluster, namespace, region) (kube_deployment_spec_replicas{deployment="router",job="kube-state-metrics",namespace=~"ocm-.*"}) - max by (cluster, namespace, region) (kube_deployment_status_replicas_available{deployment="router",job="kube-state-metrics",namespace=~"ocm-.*"}), 0)[11m:1m]) and on (cluster, namespace) (count_over_time((clamp_min(max by (cluster, namespace, region) (kube_deployment_spec_replicas{deployment="router",job="kube-state-metrics",namespace=~"ocm-.*"}) - max by (cluster, namespace, region) (kube_deployment_status_replicas_available{deployment="router",job="kube-state-metrics",namespace=~"ocm-.*"}), 0) > 0)[11m:1m]) >= 11)) or on (cluster) (0 * swift_router_replicas:configured)'
      }
      {
        record: 'swift_router_capacity:degraded'
        expression: '(swift_router_replicas:unavailable_sustained > bool 0) and on (cluster) (swift_router_replicas:configured > 0)'
      }
      {
        record: 'router:startup_latency:seconds'
        expression: '(time() - max by (cluster, namespace, pod, region) (kube_pod_created{job="kube-state-metrics",namespace=~"ocm-.*"})) * on (cluster, namespace, pod, region) max by (cluster, namespace, pod, region) (kube_pod_owner{job="kube-state-metrics",owner_kind="ReplicaSet",owner_name=~"router-.*"}) * on (cluster, namespace, pod, region) (max by (cluster, namespace, pod, region) (kube_pod_status_phase{job="kube-state-metrics",phase="Pending"}) == 1)'
      }
      {
        record: 'router:startup_latency:p99'
        expression: 'quantile by (cluster, namespace, region) (0.99, router:startup_latency:seconds)'
      }
    ]
  }
}

resource arohcpSwiftKonnectivityRecordingRules 'Microsoft.AlertsManagement/prometheusRuleGroups@2023-03-01' = {
  name: 'arohcp_swift_konnectivity_recording_rules'
  location: location
  properties: {
    scopes: [
      azureMonitoring
    ]
    enabled: true
    interval: 'PT1M'
    rules: [
      {
        record: 'konnectivity:stream_errors:rate5m'
        expression: 'sum by (cluster, namespace, region) (max by (cluster, namespace, region, pod, segment, code, packet_type) (rate(konnectivity_network_proxy_server_stream_errors_total[5m])))'
      }
      {
        record: 'konnectivity:stream_error_rate:5m'
        expression: '(sum by (cluster, namespace, region) (max without (prometheus_replica) (rate(konnectivity_network_proxy_server_stream_errors_total[5m]))) or on (cluster, namespace, region) (0 * sum by (cluster, namespace, region) (max without (prometheus_replica) (rate(konnectivity_network_proxy_server_stream_packets_total[5m]))))) / sum by (cluster, namespace, region) (max without (prometheus_replica) (rate(konnectivity_network_proxy_server_stream_packets_total[5m])))'
      }
      {
        record: 'konnectivity:dial_failure_rate:5m'
        expression: '(sum by (cluster, namespace, region) (max without (prometheus_replica) (rate(konnectivity_network_proxy_server_dial_failure_count[5m]))) or on (cluster, namespace, region) (0 * sum by (cluster, namespace, region) (max without (prometheus_replica) (rate(konnectivity_network_proxy_server_stream_packets_total{packet_type="DIAL_RSP",segment="from_agent"}[5m]))))) / ((sum by (cluster, namespace, region) (max without (prometheus_replica) (rate(konnectivity_network_proxy_server_dial_failure_count[5m]))) or on (cluster, namespace, region) (0 * sum by (cluster, namespace, region) (max without (prometheus_replica) (rate(konnectivity_network_proxy_server_stream_packets_total{packet_type="DIAL_RSP",segment="from_agent"}[5m]))))) + (sum by (cluster, namespace, region) (max without (prometheus_replica) (rate(konnectivity_network_proxy_server_stream_packets_total{packet_type="DIAL_RSP",segment="from_agent"}[5m]))) or on (cluster, namespace, region) (0 * sum by (cluster, namespace, region) (max without (prometheus_replica) (rate(konnectivity_network_proxy_server_dial_failure_count[5m]))))))'
      }
    ]
  }
}
