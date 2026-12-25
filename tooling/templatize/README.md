# ARO HCP Templatize Tooling

## Local Development

- Get [config](config) values
- Create output folder if doesn't exist
- Generate output file using input template file and config values
- Command example

For local development we share on subscription. We use the current username as region stamp to generate unique resourcegroup names.

```sh
~/aro/ARO-HCP/tooling/templatize$ go run . generate --config-file="testdata/config.yaml" --input="testdata/helm.sh" --output="output" --cloud="public" --deploy-env="dev" --region="taiwan" --region-stamp=${USER} --cx-stamp="1"

      --config-file string   (Required) config file path
      --input string         (Required) input file path
      --output string        (Required) output file path
      --cloud string         (Required) the cloud (public, fairfax)
      --deploy-env string    (Required) the deploy environment
      --region string        (Required) resources location
      --region-stamp string  (Required) stamp of a region
      --cx-stamp string      (Required) stamp of a CX underlay
```

To inspect the actual config variables available during templating with the `generate` command, use the `inspect` command.

```sh
~/aro/ARO-HCP/tooling/templatize$ go run . inspect --config-file="testdata/config.yaml" --cloud="public" --deploy-env="dev" --region="taiwan" --region-stamp=${USER} --cx-stamp="1"
```

## [Config](config)

- Retrieve values from a single configuration file according to the cloud, environment, and region.
- Replace `region`, `regionStamp` and `cxStamp` values.

## Pipeline validation

From the repository root, validate each topology against its matching configuration:

```sh
make validate-config-pipelines
make validate-config-pipelines-dev-ci
```

Helm validation checks distinct placeholder names across values and namespace files
against the 64-parameter deployment limit, minus the
[reserved parameters defined in ARO-Tools](https://github.com/Azure/ARO-Tools/blob/main/pipelines/types/ev2_parameters.go).

Values and namespace templates are always validated with the resolved configuration.
`--skip-helm-param-budget-validation` skips only the budget check. The dev-CI
Makefile target uses this flag for direct deployments, while the main-topology
target enforces the budget.

Both targets use `--dev-mode` to validate one region. This controls regional
coverage independently of budget enforcement.

### Deployment stack scopes

`make validate-config-pipelines` also runs `pipeline validate stack-scopes`, which
fails when two executions of the same cloud and environment would deploy the
same `ARMStack` step into the same subscription and resource group.

For every `ARMStack` step (except `operation: delete`), the check renders the
resource group for every region the step executes in, following
`executionConstraints` the way rollouts do, and for stamps 1 and 2 of stamped
resource groups. Each region and stamp deploys its own deployment stack, so two
executions that land in the same scope (the resource group, or the subscription
for `deploymentLevel: Subscription`) manage the same resources with two stacks.
When they run different commits, one stack deletes what the other one still
deploys. For example, two regions of one geography listed for a step whose
resource group is per geography:

```yaml
- name: kusto-infra
  resourceGroup: '{{ .kusto.rg }}'   # hcp-kusto-<env>-<geo>
  executionConstraints:
  - environments: [prod]
    regions: [eastus2, centralus]    # both render hcp-kusto-prod-us
```

To fix a collision, give the step one execution per scope: move it to its own
resource group entry that targets the same resource group but lists a single
region per environment in its `executionConstraints`, move it to a region- or
stamp-scoped resource group, or keep it as `action: ARM`.

The check compares scopes, not resource IDs, so it also flags a step whose
executions deploy different resources (for example, names include the region).
List such a step in `exemptions` in `cmd/pipeline/validate/stackscopes/check.go`
with the reason; the check then prints the collision as exempt instead of
failing. When a boolean configuration value decides which execution deploys
anything (for example `kusto.manageInstance` for `kusto-infra/deploy`), list the
step in `ownerFlags` with the path of that value instead: executions where it is
false are skipped, and two executions where it is true still fail.

The check reads the int/stg/prod environments from
`config/config.msft.clouds-overlay.yaml`. Values set only in configuration
outside this repository, such as which region owns a shared Kusto cluster, are
not visible here, so run the same command against that full configuration too.
The local dev runner ignores `executionConstraints`.
