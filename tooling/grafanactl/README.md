# grafanactl

A command-line utility for managing Azure Managed Grafana instances, used in the ARO HCP context.

## Overview

grafanactl helps maintain Azure Managed Grafana instances by providing tools to:
- List all datasources in a Grafana instance
- Remove orphaned Azure Monitor Workspace integrations
- Clean up stale datasources pointing to deleted resources
- Sync dashboards and folders from git to Grafana

This tool is particularly useful when Azure Monitor Workspaces (Prometheus instances) are removed from your infrastructure but their references remain in Grafana, creating stale integrations.

## Installation

Build the tool from source:

```bash
go build -o grafanactl .
```

## Authentication

grafanactl uses Azure Active Directory authentication. Ensure you are logged into Azure CLI:

```bash
az login
```

The tool will use the same authentication context as other Azure CLI tools.

## Usage

### Common Flags

All commands require these basic parameters:

- `--subscription` - Azure subscription ID
- `--resource-group` - Azure resource group name
- `--grafana-name` - Azure Managed Grafana instance name
- `--output` - Output format: `table` (default) or `json`
- `-v, --verbosity` - Set logging verbosity level (0-10)

### List Commands

#### List Datasources

Display all datasources configured in your Grafana instance:

```bash
grafanactl list datasources \
  --subscription "your-subscription-id" \
  --resource-group "your-resource-group" \
  --grafana-name "your-grafana-instance"
```

Output formats:
- **Table format** (default): Human-readable table with ID, name, type, and URL
- **JSON format**: Machine-readable JSON for scripting and integration

```bash
# JSON output for scripting
grafanactl list datasources \
  --subscription "your-subscription-id" \
  --resource-group "your-resource-group" \
  --grafana-name "your-grafana-instance" \
  --output json
```

### Clean Commands

Clean commands help maintain your Grafana instance by removing stale references and orphaned resources.

#### Clean Datasources (Azure Monitor Workspace Integrations)

Remove orphaned Azure Monitor Workspace integrations from the Grafana resource. This cleans up references to Azure Monitor Workspaces that no longer exist:

```bash
# Preview changes (dry-run)
grafanactl clean datasources \
  --subscription "your-subscription-id" \
  --resource-group "your-resource-group" \
  --grafana-name "your-grafana-instance" \
  --dry-run

# Apply changes
grafanactl clean datasources \
  --subscription "your-subscription-id" \
  --resource-group "your-resource-group" \
  --grafana-name "your-grafana-instance"
```

#### Fixup Datasources

Delete orphaned datasources within the Grafana instance itself. This removes any Managed Prometheus datasources that are no longer valid:

```bash
# Preview changes (dry-run)
grafanactl clean fixup-datasources \
  --subscription "your-subscription-id" \
  --resource-group "your-resource-group" \
  --grafana-name "your-grafana-instance" \
  --dry-run

# Apply changes
grafanactl clean fixup-datasources \
  --subscription "your-subscription-id" \
  --resource-group "your-resource-group" \
  --grafana-name "your-grafana-instance"
```

### Sync Commands

Sync commands help keep your Grafana instance in sync with dashboard definitions stored in git.

#### Sync Dashboards

Synchronize dashboards and folders from a configuration file to Grafana. This will:
- Create folders that don't exist in Grafana
- Create or update dashboards from JSON files
- Delete stale dashboards that are no longer in git (excluding Azure managed folders)
- Validate dashboards and report errors/warnings

```bash
# Preview changes (dry-run)
grafanactl sync dashboards \
  --subscription "your-subscription-id" \
  --resource-group "your-resource-group" \
  --grafana-name "your-grafana-instance" \
  --config-file "../../observability/observability.yaml" \
  --dry-run

# Apply changes
grafanactl sync dashboards \
  --subscription "your-subscription-id" \
  --resource-group "your-resource-group" \
  --grafana-name "your-grafana-instance" \
  --config-file "../../observability/observability.yaml"
```

The config file (e.g., `observability.yaml`) defines:
- `grafana-dashboards.dashboardFolders`: List of folders with `name` and `path` to dashboard JSON files
- `grafana-dashboards.azureManagedFolders`: List of folder names managed by Azure (will not be modified)

Sync only touches the folders named in the config file. It leaves every other folder in the instance alone, including the `PR-<number>` preview folders that CI creates for dashboard PRs (See [PR preview](../../docs/grafana-dashboards.md#pr-preview)).

### Preview Commands

Preview commands deploy the dashboards a pull request changes, so that a reviewer can see
them before they merge. CI runs them; you rarely run them by hand. See
[PR preview](../../docs/grafana-dashboards.md#pr-preview).

#### Create a Preview

Upload the dashboards the pull request changed into a folder named `PR-<number>`, and
report the links in the job log and in a comment on the pull request.

```bash
GITHUB_TOKEN="your-token" grafanactl preview create \
  --pr 1234 \
  --base-sha "${PULL_BASE_SHA}" \
  --head-sha "${PULL_PULL_SHA}" \
  --subscription "your-subscription-id" \
  --resource-group "your-resource-group" \
  --grafana-name "your-grafana-instance"
```

Which dashboards changed is read from git, by comparing the head commit with the merge
base of the two commits. The command does nothing and succeeds when the pull request
changes no dashboard.

Each dashboard is stored under `pr-<number>-<its own uid>`, so a preview never replaces
a dashboard that main deployed, nor the preview of another pull request. A UID longer
than the 40 characters Grafana accepts is shortened, and stays the same across runs.

The comment carries a `<!-- grafana-preview -->` marker.
A second push finds that marker and updates the comment.
The links are logged before the comment is
written, so a pull request still reports them even when GitHub cannot be reached.

`GITHUB_TOKEN` holds the credential, which keeps it out of the process arguments. Without
it the command uploads the dashboards and writes no comment. `--dry-run` uploads nothing
and writes no comment.

#### Delete a Preview

Delete the preview folder of one pull request:

```bash
GITHUB_TOKEN="your-token" grafanactl preview delete \
  --pr 1234 \
  --subscription "your-subscription-id" \
  --resource-group "your-resource-group" \
  --grafana-name "your-grafana-instance"
```

> [!NOTE]
> `GITHUB_TOKEN` is required. Use the `--dry-run` flag to preview the changes without actually running them.

The `grafanactl preview delete` command first reads the state of the pull request; a pull request that is still open keeps its preview folder and no resources are deleted.

When the command is run on a PR that is closed/merged:
1. The dashboard preview comment on the PR is updated to "being deleted". If this fails, the command will exit with a non-zero status (skipping the folder deletion).
2. If the comment edit is successful, the PR preview folder is deleted from Grafana.
3. The PR comment is then updated to "deleted". If this fails, the command will exit with a zero status and the comment will be permanently left saying "being deleted".

The `grafanactl preview delete` command _updates_ the preview comment, but never _creates_ one. A closed pull request that _does not have_ a preview comment will have its Grafana preview folder deleted, and no PR comment edits will be made.

Each comment write carries the start time of the run. A `preview create` run that started earlier therefore cannot write its links back over the comment of a deletion that is in progress. A `preview create` run that started later wins instead: the deletion then exits with a non-zero status and keeps the folder, so the links that run posted keep working.

Only the comments of the account specified by `--github-actor` will be edited. By default, this is the account that `preview create` comments as. If no comment is found that was created by the specified `--github-actor`, nothing will be edited.

## Error Handling

- The tool includes retry logic for transient Azure API failures
- Use `--verbosity` flag to increase logging detail for troubleshooting
- Always use `--dry-run` first to preview changes before applying them

