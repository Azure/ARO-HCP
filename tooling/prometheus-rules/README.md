# prometheus-rules

A CLI tool for generating Azure Monitor Prometheus rule groups from Prometheus Operator rule definitions.

## Overview

This tool converts Kubernetes PrometheusRule custom resources (used by the Prometheus Operator) into Azure Bicep templates that deploy `Microsoft.AlertsManagement/prometheusRuleGroups` resources. It supports both alerting rules and recording rules, and includes built-in testing to ensure rule correctness.

## Features

- Converts PrometheusRule CRDs to Azure Bicep templates
- Supports both alerting rules and recording rules (generated into separate files)
- Validates rules using `promtool test rules`
- Maps Prometheus severity labels to IcM (Incident Management) severity levels
- Automatically generates IcM correlation IDs for proper incident aggregation
- Supports expression replacements for platform-specific adjustments

## Recent Change

- Added support for `labelsToExtract` in config.
- During generation, labels listed in `labelsToExtract` are detected from the `description` annotation template text and then appended to generated alert metadata in configured order.
- This ensures generated alert title/correlation fields can include extra routing context (such as cluster/namespace/pod) without hard-coding those labels in the generator.
- Using `description` as the signal for which labels to append is not perfectly precise, but for upstream-managed alert sources that cannot be edited directly (for example, `kubernetesControlPlane-prometheusRule.yaml`), it provides a practical way to preserve useful alert scoping.

## Usage

### Build

```bash
make
```

### Run

```bash
# Generate everything (alerts + recording rules)
make run

# Generate all alerts or all recording rules
make alerts          # All 4 alert configs
make recording-rules # Both recording-rules configs

# Generate individually
make run-sl-services              # Alerting rules: SL queue, services datasource
make run-sre-hcps                 # Alerting rules: SRE queue, HCPs datasource
make run-rp-services              # Alerting rules: RP queue, services datasource
make run-rp-hcps                  # Alerting rules: RP queue, HCPs datasource
make run-msft-services            # Alerting rules: MSFT queue, services datasource
make run-recording-rules-services # Recording rules: services datasource
make run-recording-rules-hcps    # Recording rules: HCPs datasource

# Custom configuration
go run . --config-file path/to/config.yaml
```

Note: `run`, `alerts`, and `recording-rules` automatically run `fmt-devinfra` after generation. Individual `run-*` targets do not.

### Command-line Options

- `--config-file` (required): Path to configuration YAML file
- `--force-info-severity`: Override all alert severities to "info" level (useful for testing)
- `--verify-alert-metrics`: Run the [alert metric gate](#alert-metric-gate) instead of generating rules. Rule configs are passed as arguments.
- `--base-ref`: With `--verify-alert-metrics`, the git revision to compare against (default: derived from the Prow environment, see below)
- `--exemptions-file`: With `--verify-alert-metrics`, the exemptions file (`observability/alert-metric-exemptions.yaml`)

## Configuration

The tool expects a YAML configuration file with the following structure:

```yaml
prometheusRules:
  # Directories containing rule files (each must have a corresponding _test file)
  rulesFolders:
    - path/to/rules

  # Rule files without tests (not recommended)
  untestedRules:
    - path/to/untested/rules.yaml

  # Output Bicep file path
  outputBicep: path/to/output.bicep

  # Default evaluation interval for rule groups (e.g., "1m")
  defaultEvaluationInterval: "1m"

  # Expression replacements (for platform-specific adjustments)
  outputReplacements:
    - from: 'original_expression'
      to: 'replaced_expression'
```

## Rule Testing

All rules in `rulesFolders` **must** have corresponding test files:
- Rule file: `alerts.yaml`
- Test file: `alerts_test.yaml`

Tests are executed using `promtool test rules` during the generation process. If any test fails, the generation will abort.

## Alert Metric Gate

`make verify-alert-metrics` (also run by `make -C observability alerts`, and therefore by the `observability-prometheus` presubmit) enforces the policy in [docs/alerts.md, "New metrics: use a separate PR"](../../docs/alerts.md#new-metrics-use-a-separate-pr). It fails when an alerting rule that is new, or whose `expr` changed, uses a metric that does not exist on the base branch.

```bash
make verify-alert-metrics                         # compare with the base commit (see below)
make verify-alert-metrics BASE_REF=upstream/main  # compare with a specific revision
go run . --verify-alert-metrics --exemptions-file ../../observability/alert-metric-exemptions.yaml \
  [--base-ref <rev>] <alerts-*.yaml and recording-rules-*.yaml configs>
```

How it works:

1. **Base commit.** The `--base-ref` flag (`BASE_REF` in make) wins. Otherwise, Prow rehearsals (`JOB_NAME=rehearse-*`) and jobs that do not test a pull request (`JOB_TYPE` periodic or postsubmit) print `SKIP` and pass. Presubmit and batch jobs use `PULL_BASE_SHA`, which must be set and present in the clone; anything else is an error. Local runs use the merge base of `HEAD` with `upstream/main` or `origin/main`, whichever is newer, and print a warning and pass when neither exists.
2. **Rules.** The configs are loaded like the generator loads them (`rulesFolders` without `*_test` files, `untestedRules`, and the `rulesFolders` of `testDependencies`), from the working tree for the head side and with `git show <base>:<path>` for the base side. The base revision is never checked out, and nothing is written to the repository. A rule file that only the head configs list counts as entirely new. When a head config does not exist at base (for example after a rename), the base side also loads the rule configs that exist at base in the same directory, so a rename does not make every alert look new.
3. **Gated alerts.** An alert is gated when its file, group and name do not exist at base, or when its normalized expression (parsed and re-printed by the PromQL parser) changed. Expressions are compared as written in the rule files, before output replacements and the generator's PromQL rewrites. Label, annotation, `for` and severity changes are not gated, and deleted alerts are ignored.
4. **Metrics.** The metric names of each gated alert are taken from the PromQL AST: every vector selector's name, or the value of an equality `__name__` matcher. A regex or negative `__name__` matcher prints a warning and is not checked.
5. **Classification.** A metric passes when it is exempted, or when it is known on the base branch: recorded by a base rule or by a recording rule in a hand-written Bicep file (`record: '...'`, for example `underlay_clusters`), or referenced by any base rule's `expr`. Series of the same family (`_bucket`, `_count`, `_sum`, `_total`, `_created`) count as the same metric. Otherwise it fails as:
   - `recorded-in-same-pr`: a recording rule that this change adds;
   - `introduced-in-same-pr`: the name (or a sibling's) is on a line that the change adds and appears nowhere in the base tree (`git grep -w`). Added lines in rule files and the files next to them (such as the upstream rule copy and its patch), rule configs, generated rule output, `*_test.yaml`, `testdata/`, Grafana dashboards, docs and the exemptions file do not count: they use metrics without emitting them. For local runs, uncommitted and untracked files are part of the change;
   - `unknown-metric`: anything else.

   Every violation is reported in one pass, sorted by file, group, alert and metric, and the command exits with status 1.

The exemptions file lists metrics that already exist in PROD (exact `metric:` or anchored `regex:`, with a mandatory `reason:` and an optional `jira:`). Unknown keys and missing reasons are errors. An exemption that is no longer needed, because a base rule now references the metric, prints a "stale exemption" warning. See [docs/alerts.md](../../docs/alerts.md#the-alert-metric-gate) for the author-facing guide and the known limitations.

## Severity Mapping

Severity follows the Azure Common Engineering Naming (CEN) standard so alerts route cleanly into IcM. It is set independently of burn rate: burn rate decides when an alert fires, severity decides who is paged at what urgency.

Use the IcM severity number as the `severity` label: `2`, `2.5`, `3`, or `4`. The legacy `critical` / `warning` / `info` labels are still accepted (deprecated) and map to the same numbers. `1` is rejected (Azure CEN reserves Sev 1 for declared major incidents), and any other value fails generation rather than silently defaulting to Sev 4. The label value is a string, so both `severity: 3` and `severity: "3"` are accepted.

| Severity label       | IcM Severity | Urgency                                     |
|----------------------|--------------|-----------------------------------------------|
| `2` (or `critical`)  | 2            | Needs immediate attention.                    |
| `2.5` (or `25`)      | 2.5          | Needs attention at start of next shift.       |
| `3` (or `warning`)   | 3            | Needs prompt investigation.                   |
| `4` (or `info`)      | 4            | Can wait; no immediate action required.       |

Severity validation runs over every input rule, including upstream-managed `untestedRules` such as `kubernetesControlPlane-prometheusRule.yaml` (refreshed by `make -B -C observability alerts/kubernetesControlPlane-prometheusRule.yaml`). A future upstream resync that introduces an unmapped severity will fail generation by design; if that happens, extend the mapping in `severityFor` when the new value is legitimate rather than disabling the check.

See: [IcM best practices - Severity levels](https://msazure.visualstudio.com/AzureRedHatOpenShift/_wiki/wikis/ARO.wiki/838022/IcM-best-practices?anchor=severity-levels)

## Output

The tool generates Azure Bicep templates with two different formats:

### Alerting Rules

- Output filename must contain `AlertingRules`
- Includes action group integrations for IcM
- Each alert includes:
  - Custom IcM title: `#{cluster}: {description}`
  - Correlation ID for proper incident aggregation
  - Severity mapping
  - All original labels and annotations

### Recording Rules

- Output filename must contain `RecordingRules`
- Simpler structure without alerting-specific features
- Used to pre-compute frequently-used queries

## Development

### Prerequisites

- Go 1.x+
- `promtool` (from Prometheus)

### Testing

```bash
# Run all tests
go test ./...

# Run with coverage
go test -cover ./...
```

### Project Structure

```
.
├── main.go              # CLI entry point
├── main_test.go         # CLI tests
├── gate_git_test.go     # End-to-end tests of --verify-alert-metrics against git repositories
├── internal/
│   ├── generator.go     # Core rule generation logic
│   ├── generator_test.go
│   ├── writer.go        # Expression replacement utilities
│   ├── writer_test.go
│   └── metricgate/      # Alert metric gate (--verify-alert-metrics)
│       ├── base.go      # Base commit resolution
│       ├── exemptions.go
│       ├── extract.go   # Metric names from PromQL
│       ├── gate.go      # Change detection and classification (no I/O)
│       ├── git.go       # git show/diff/grep access to the base revision
│       ├── rules.go     # Rule loading from the working tree or a git revision
│       └── verify.go    # Entry point
└── README.md
```

## IcM Integration

The tool automatically configures IcM integration for alerting rules:

1. **Correlation ID**: Generated from alert name + cluster label + labels referenced in description
2. **Title**: Formatted as `cluster: description`
3. **Action Groups**: Referenced from Bicep parameters

For more information on IcM customization, see:
- [Customize ICM Fields](https://msazure.visualstudio.com/One/_git/EngSys-MDA-GenevaDocs?path=/documentation/alerts/HowDoI/CustomizeICMFields.md)
- [Prometheus IcM Connector Setup](https://dev.azure.com/msazure/One/_git/EngSys-MDA-GenevaDocs?path=/documentation/metrics/Prometheus/PromIcMConnectorsetup.md)
- [IcM Action Documentation](https://eng.ms/docs/products/icm/developers/connectors/icmaction#edit-an-azure-monitor-icm-connector-definition-icm-action)

## Known Limitations

- Query offsets are not supported (will generate a warning)
- Alert limits are not supported (will generate a warning)
- Minimum evaluation interval is 1 minute (shorter intervals will be adjusted)
