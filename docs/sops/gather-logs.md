# Must-Gather Commands Documentation

This document provides comprehensive documentation for the `hcpctl must-gather` commands, specifically the `legacy-query` and `clean` subcommands.

## Overview

The must-gather commands are designed to collect and process diagnostic data from Azure Data Explorer (Kusto) clusters for ARO-HCP (Azure Red Hat OpenShift - Hosted Control Planes) environments. These commands help with troubleshooting and analysis by gathering logs and cleaning sensitive information.

## Commands

### 0. query

The `query` command is supported in the Kusto instances owned by SLSRE. See this Link for an up to date list of clusters and URLs:  [hcp/components-and-architecture/kusto](https://eng.ms/docs/cloud-ai-platform/azure-core/azure-cloud-native-and-management-platform/control-plane-bburns/azure-red-hat-openshift/azure-redhat-openshift-team-doc/hcp/components-and-architecture/kusto)

### 1. query

Use query to fetch data for a specific HCP.

For `query` and `query-infra`, `--timestamp-min` and `--timestamp-max` use **UTC** in the format `YYYY-MM-DD HH:MM:SS`. Use a space, not `T`, between the date and time, omit the timezone suffix, and quote each value. The defaults cover the last 24 hours and are displayed in this same format by `--help`.

#### Usage Examples

**Basic usage with required parameters:**
```bash
hcpctl must-gather query \
  --kusto my-kusto-cluster \
  --region eastus \
  --subscription-id 12345678-1234-1234-1234-123456789012 \
  --resource-group my-resource-group
```

**With custom output path and time range:**
```bash
hcpctl must-gather query \
  --kusto my-kusto-cluster \
  --region eastus \
  --subscription-id 12345678-1234-1234-1234-123456789012 \
  --resource-group my-resource-group \
  --output-path ./my-diagnostics \
  --timestamp-min "2024-01-01 00:00:00" \
  --timestamp-max "2024-01-02 00:00:00"
```

**Skip hosted control plane logs:**
```bash
hcpctl must-gather query \
  --kusto my-kusto-cluster \
  --region eastus \
  --subscription-id 12345678-1234-1234-1234-123456789012 \
  --resource-group my-resource-group \
  --skip-hcp-logs
```

**With custom timeout and result limit:**
```bash
hcpctl must-gather query \
  --kusto my-kusto-cluster \
  --region eastus \
  --subscription-id 12345678-1234-1234-1234-123456789012 \
  --resource-group my-resource-group \
  --query-timeout 10m \
  --limit 1000
```

**Split output by pod name (for concurrency/timing debugging):**
```bash
hcpctl must-gather query \
  --kusto my-kusto-cluster \
  --region eastus \
  --subscription-id 12345678-1234-1234-1234-123456789012 \
  --resource-group my-resource-group \
  --split-by-pod
```

#### Handling large data

Kusto has limits for what a query can return, in order to overcome these, you can check the `json` files created. These contain information on the datasize queried. You can then use the `limit` and `timestamp` parameters to reduce the number of log rows gathered. These filters are applied per query.

Alternatively you can disable limits, by setting `limit` to `-1`. Caution watch the query size, if it is taking very long (i.e. more than five minutes) reduce the window by setting a limit and/or timestamps.

### 2. clean

The `clean` command processes must-gather data to remove sensitive information using the [openshift/must-gather-clean](https://github.com/openshift/must-gather-clean) tool.

*Important:* If you are cleaning data from MSFT environments, this tool *MUST* be run using the configuration in `sdp-pipelines`!

#### must-gather-clean Binary

The `must-gather-clean` binary is automatically downloaded from the [openshift/must-gather-clean releases](https://github.com/openshift/must-gather-clean/releases) page when the `--must-gather-clean-binary` flag is omitted. The latest version is checked against the locally cached version; if a newer version is available, it is downloaded automatically. If GitHub is unreachable, the previously cached binary is used as a fallback. The cached binary is stored in your OS cache directory (`~/.cache/hcpctl/bin/must-gather-clean/` on Linux, `~/Library/Caches/hcpctl/bin/must-gather-clean/` on macOS).

To pin to a specific version, use `--must-gather-clean-version v0.1.0`. This skips the latest version check and downloads the specified version if not already cached. Once cached, a pinned version works fully offline.

To override the cache directory, use `--cache-dir /path/to/cache` or set the `HCPCTL_CACHE_DIR` environment variable.

To use a specific binary instead (skipping download entirely), pass `--must-gather-clean-binary /path/to/must-gather-clean`.

#### Usage Examples

**Basic usage (auto-downloads must-gather-clean):**
```bash
hcpctl must-gather clean \
  --path-to-clean ./must-gather-20240101-120000 \
  --service-config-path /home/jboll/workspace/opensource/ARO-HCP/config \
  --cleaned-output-path ./cleaned-output
```

**With explicit binary path:**
```bash
hcpctl must-gather clean \
  --path-to-clean ./must-gather-20240101-120000 \
  --service-config-path /home/jboll/workspace/opensource/ARO-HCP/config \
  --must-gather-clean-binary /usr/local/bin/must-gather-clean \
  --cleaned-output-path ./cleaned-output
```

**With custom clean configuration:**
```bash
hcpctl must-gather clean \
  --path-to-clean ./must-gather-20240101-120000 \
  --service-config-path /home/jboll/workspace/opensource/ARO-HCP/config \
  --cleaned-output-path ./cleaned-output \
  --clean-config-path ./custom-clean-config.json
```

#### Troubleshooting

If you need to force a re-download or clear cached binaries:

**Linux/macOS:**
```bash
rm -rf ~/.cache/hcpctl/bin/must-gather-clean
```

**macOS (alternative location):**
```bash
rm -rf ~/Library/Caches/hcpctl/bin/must-gather-clean
```

### 3. query-infra

This command fetches all service logs for a given cluster. This can produce quite a lot of data and usually you should use the above `query` command instead.

#### Usage Examples

```bash
hcpctl must-gather query-infra \
  --kusto hcp-dev-us-2 \
  --region eastus2 \
  --infra-cluster prow-j1231233-mgmt-1 \
  --infra-cluster prow-j3453453-svc \
  --timestamp-min "2024-01-01 00:00:00" \
  --timestamp-max "2024-01-02 00:00:00"
```
