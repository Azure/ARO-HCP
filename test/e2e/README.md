# E2E Testing - ARO HCP E2E Test Suite

The E2E test suite will work in every environment of the ARO-HCP project. Its main purpose is to ensure specific functionality based on the environment and its usage.

For more information about ARO HCP environments, see the [ARO HCP Environments documentation](https://github.com/Azure/ARO-HCP/blob/main/docs/environments.md).

## Writing and running new E2E Test cases

### SWIFT Networking

The newer API-version default cluster parameters set `DisableSwift = true` to
reduce consumption of management-cluster SWIFT NICs. The request builder sets
`aro-hcp.experimental.cluster.disable-swift: "true"` and omits
`properties.platform.vnetIntegrationSubnetId`. The customer subscription must
have the `ExperimentalReleaseFeatures` AFEC registered; there is no fallback to
SWIFT when the opt-in is unavailable. The `2024-06-10-preview` helpers retain
their existing non-SWIFT behavior.

Set `clusterParams.DisableSwift = false` explicitly for private API or private
KMS scenarios, which always require VNet integration. Public SWIFT coverage is
retained by the OCP-version install table (`2025-12-23-preview`), node-pool
deletion (`2026-09-01-preview`), telemetry (`2025-12-23-preview`), cluster/node-pool active versions
(`2026-10-01`), and the independent HyperShift presubmit test. The install
table covers each available OCP release line; entries without resolvable releases
skip before creating a cluster. There is not yet a `2026-06-30-preview` creation
test, and `2024-06-10-preview` cannot express SWIFT networking on creation.
Private application ingress alone does not require SWIFT. Customer infrastructure
still creates the integration subnet, but non-SWIFT requests do not use it.

The opt-in authorizes creation only. Networking remains immutable: removing the
tag or revoking AFEC does not change an existing cluster's networking or prevent
ordinary updates. An honored `"true"` tag together with an integration subnet is
rejected. Tag names are case-insensitive; values must be exactly `"true"` or
`"false"`. Without AFEC, the tag is ignored and normal subnet requirements apply.

### SWIFT Telemetry Coverage

`Engineering should report complete healthy SWIFT router, ignition, KAS, DNS and worker checks in Kusto`
creates an explicitly SWIFT-enabled cluster and two workers. See the
[test](swift_recorder.go) and [`VerifySwiftRouterChecks` implementation/KQL](../util/verifiers/swift.go).
It uses the test context's Azure credential, not management-cluster credentials,
and service config `kusto.kustoName`, `kusto.location`, `kusto.serviceLogsDatabase`.
The credential needs query access to `cosmosResourceSnapshots`,
`kubernetesResourceSnapshots`, and `containerLogs` in that database.

Mapping is exact: customer ARM ID -> child cluster ReadDesire HostedCluster ->
fleet management-cluster document -> AKS telemetry cluster and HCP namespace
(`metadata.namespace + "-" + metadata.name`). ReadDesire matching is
case-insensitive and slash-delimited, excluding similarly named clusters and
node-pool ReadDesires; it does not use Cluster Service log CID or `spec.infraID`.
`spec.managementCluster` joins fleet `resourceID` case-insensitively; the last
segment of fleet `status.aksResourceID` supplies the telemetry cluster name.
Cosmos joins retain environment, region, and snapshot-emitting service cluster
(not the target management cluster) to avoid collisions across personal/CI installs.
Latest documents are selected by `content._ts`, then snapshot `timestamp`, before
excluding tombstones or absent/deleting manifests; duplicates do not multiply
scope. Mapping documents may predate test start. The linked KQL specifies the
manifest fields and fleet resource types.

Kubernetes evidence must be since test start: latest snapshots, filtered for
deletion afterward, establish router Deployment replicas and every Running,
nondeleting private-router Pod UID. Missing/ambiguous mapping, replicas, or reports
cannot pass. Kusto returns bounded summaries, not raw probe logs.

Call `VerifySwiftRouterChecks(ctx, credential, resourceID, startTime, workers, timeout)`
with a nonzero test start and positive worker count/timeout; this test allows
20 minutes. Every current router needs a latest healthy, complete summary matching
its UID/node, emitted during the test and ingested within the last eight minutes.
The budget is extra margin over the 15-minute dedicated-test budget for Kusto
ingestion lag; the eight-minute ingestion-time freshness bound and every per-router
health check are unchanged, so an older summary, a missing router, or a failed probe
still fails. The budget stays bounded so a genuinely broken or absent healthy record
fails instead of waiting indefinitely.
All [probe roles and DNS coverage](../../swift-recorder/LOG_RECORDS.md#role-matrix-and-tls-identities)
must be present, including all peers and at least the requested worker count.
Non-TCP targets require HTTP success (verified TLS for HTTPS); worker TCP refusal
counts as reachability, not SSH readiness. Partial/canceled passes, missing coverage,
and protocol failures fail. The verifier owns polling, one-minute query deadlines,
and delta-only timeout diagnostics; do not wrap it in another `Eventually`.

### Let's Encrypt guest DNS prerequisite

The Let's Encrypt ingress-certificate test waits for guest DNS before creating its
ClusterIssuer. The DNS ClusterOperator must be available and not degraded, and
`openshift-dns/dns-default` must have a ready, nonterminating UDP endpoint.
A short-lived pod in the `cert-manager` namespace then resolves the ACME hostname
using `ClusterFirst` DNS. Runner-side DNS resolution is not a substitute for this
workload-network check.

The operator, endpoint, and pod checks share a ten-minute deadline. The probe uses
the sample-app fixture's fixed `agnhost:2.39` image, does not mount service-account
credentials, and is deleted on success, failure, or cancellation. The existing
five-minute ClusterIssuer readiness timeout and certificate/HTTPS assertions
remain independent of this prerequisite.

While waiting for issuance, the test wakes processing ACME Orders whose owned
Challenges are all valid by updating a dedicated annotation at most once every
30 seconds per Order UID. Only the Certificate's controller-owner UID chain is
eligible, and atomic UID/resource-version checks protect each metadata-only patch.
This works around missing processing-Order polling in the pinned cert-manager;
remove it when the pin includes [the upstream fix](https://github.com/cert-manager/cert-manager/pull/9463).
It does not restart cert-manager, recreate Orders, extend the ten-minute issuance
wait, or bypass certificate and HTTPS validation.

Failed tests write `ingress-certificate-diagnostics/` under their artifact
directory before guest teardown. These artifacts include bounded cert-manager
controller logs, issuer conditions/events, and guest DNS readiness state. They
exclude Secret resources, pod environment variables, token projections, and
issuer specifications. Artifact-collection errors do not replace the test failure.
Collection is skipped when the per-test artifact directory is empty, including
local runs without `ARTIFACT_DIR`.

### Insights Operator and console.redhat.com registration

The Insights Operator runs on the hosted cluster's worker nodes (the customer's
data plane), not on the service or management clusters. A NodePool with
schedulable workers must exist before the operator can start reporting.

On ARO HCP, `openshift-config/pull-secret` does not contain the
cloud.openshift.com token by default. The token reaches the hosted cluster through a
day-2 flow: `kube-system/additional-pull-secret` is created with the token, the
HostedClusterConfigOperator (HCCO) merges it into `kube-system/global-pull-secret`, and the Insights Operator reads
`global-pull-secret` as a fallback to discover the token and begin reporting to
console.redhat.com.

The test verifies the operator transitions to Available=True, Degraded=False,
Disabled=False after token injection. A second spec additionally checks that the
cluster appears in console.redhat.com via the OCM clusters\_mgmt API; this spec
is excluded from rollout gating to avoid blocking on external console
availability.

### Resource Naming

> **Important:** These tests are running in parallel so it is **VITAL** that we avoid naming collisions with other tests that may be running in CI at the same time. This may break CI runs until the duplicate resources are removed!
- The customer resource group name must be unique across the subscription. Using NewResourceGroup() from the framework will provide a unique resource group name as well as handle the cleanup.
- The managed resource group name must be unique across the subscription. If you use the provided bicep templates they will handle this by appending `-managed` suffix to the customer resource group name to create a unique managed resource group name.
- If the test creates more than one cluster at a time, the names of the clusters must be unique.
- Bicep deployment names must be unique within the same resource group.
- When using your own customized bicep templates or creating resources via other means such as direct API calls be sure to follow the above rules, appending a 6 character random string to the cluster and managed resource group names is likely sufficient.
- For new tests, remember updating test fixtures that help checking tests are executed in the right environment. To do so run `make update-go-fixtures` or `make update` in the `test` folder to trigger fixture update.

### Test cases with per-test cluster (**main focus**)

When writing E2E test cases that provision their own cluster (i.e., the test case is responsible for creating and deleting the cluster within its `Context` or `It` block), follow these guidelines:

- **Label Requirement:** You **MUST** add the `RequireNothing` label to these test cases. This label ensures the test is always considered for CI execution.
- **Triggering in CI:** These tests will automatically run in the CI pipeline when a pull request is created or updated. Specifically, they are executed as part of the `ci/prow/integration...` and `ci/prow/stage...` jobs.

See [`test/e2e/complete_cluster_create_multiversion.go`](complete_cluster_create_multiversion.go) for a reference implementation.

> **Note:** Creating per-test cluster test cases is the **main focus** of this test suite. Whenever possible, prefer writing per-test cluster test cases over per-run cluster test cases. Priority may change in future.

#### Running per-run test cases with per-test cluster in OpenShift CI

There is a [`aro-hcp-tests-run-aro-hcp-tests` step](https://steps.ci.openshift.org/reference/aro-hcp-tests-run-aro-hcp-tests)
in OpenShift CI step registry which can run a test suite of per-run test cases.

This is used in jobs such as
`branch-ci-Azure-ARO-HCP-main-e2e-integration-e2e-parallel`.

#### Running per-run test cases with per-test cluster locally

First of all, you need to build the `aro-hcp-tests` binary. This tool is used
to run individual test cases as well as test suites.

```
$ cd ~/projects/ARO-HCP
$ make -C test
```

One can use `list` command to inspect available test cases:

```
$ ./test/aro-hcp-tests list | jq '.[].name'
"Customer should not be able to create a 4.18 HCP cluster"
"Customer should be able to create a HCP cluster without CNI"
"Customer should be able to create an HCP cluster and custom node pool osDisk size using bicep template"
"Customer should be able to create an HCP cluster using bicep templates"
"Customer should be able to create a cluster with an external auth config and get the external auth config"
"HCP Nodepools GPU instances creates and deletes vm type NC6sv3 in a single cluster"
"Customer should be able to create an HCP cluster with Image Registry not present"
```

Then login with AZ CLI to your azure account and export environment variables
`CUSTOMER_SUBSCRIPTION` and `LOCATION` (you don't need a service principal to
run tests locally, that option should be used for CI runs only):

```bash
export CUSTOMER_SUBSCRIPTION=<subscriptionName>
export LOCATION=uksouth
```

You can also redefine default OpenShift versions the E2E test cases will use
when deploying ARO HCP hosted cluster, eg.:

```bash
$ export ARO_HCP_OPENSHIFT_CONTROLPLANE_VERSION=4.21
$ export ARO_HCP_OPENSHIFT_NODEPOOL_VERSION=4.21.0
```

Cluster parameters retain the full selected `OpenshiftVersionId` until the
`BuildHCPClusterFromParams*` request boundary. For an exact control-plane build
(including nightly), the builder sends its release line in `properties.version.id`
and the full build in `aro-hcp.experimental.cluster.control-plane-exact-version`.
This uses existing RP support to preserve the pin through GET and unrelated PATCH
requests; it does not change customer `version.id` behavior. The subscription must
have the `ExperimentalReleaseFeatures` AFEC registered.

Use `PickAtLeastOpenshiftVersionId` on the raw parameters before building requests
when a test requires a minimum version. Builders preserve explicit exact-version
tags for bare version IDs and never mutate the input parameters. Version-changing
PATCH requests must use `ControlPlaneExactVersionPatchTags` to replace an exact pin
or explicitly send it as `null` when following a release line. Unrelated PATCHes
should omit it. Node-pool version IDs remain concrete versions.

When `ARO_HCP_OPENSHIFT_CONTROLPLANE_VERSION` is set, you can also set
`ARO_HCP_OPENSHIFT_LATEST_Z_STREAM=true` to resolve that major.minor (or full
semver) to the latest z-stream install version in the active channel group
(`ARO_HCP_OPENSHIFT_CHANNEL_GROUP`, default `candidate`):

```bash
$ export ARO_HCP_OPENSHIFT_CONTROLPLANE_VERSION=4.20
$ export ARO_HCP_OPENSHIFT_LATEST_Z_STREAM=true
# e.g. resolves to 4.20.15 (whatever is latest in the channel)
```

So finally, you can run a particular test case:

```bash
$ ./test/aro-hcp-tests run-test "Customer should not be able to create a 4.18 HCP cluster"
```

Or `integration/parallel` test suite:

```bash
$ ./test/aro-hcp-tests run-suite "integration/parallel" --junit-path="junit.xml"
```

Each environment has one suite, `<env>/parallel`, which selects every test that
environment can run, Slow-labeled ones included. Jobs and gates run that suite
directly, so a single job covers the whole spec set:

```bash
./test/aro-hcp-tests list tests --suite "stage/parallel" --output names
./test/aro-hcp-tests run-suite "stage/parallel"
./test/aro-hcp-tests list tests --suite "prod/parallel" --output names
./test/aro-hcp-tests run-suite "prod/parallel"
```

The `expect-failure` suite collects exactly the tests labeled
`labels.ExpectFailure("ARO-123")` — reproducers for known, unfixed bugs or work
in progress features that are expected to fail. The label takes a mandatory JIRA
tracking-issue ID and renders as `ExpectFailure:ARO-123`, so each expected failure
carries its tracking ticket. These tests are excluded from every other suite so
their failures do not pollute normal CI. The suite is used to verify a fix has
landed: each test flips from failing to passing once its bug is fixed, at which
point the label is removed.

```bash
./test/aro-hcp-tests list tests --suite "expect-failure" --output names
./test/aro-hcp-tests run-suite "expect-failure"
```

### Test cases with per-run cluster
> **Important**
> - You can use the `FALLBACK_TO_BICEP` environment variable to populate the e2esetup models and run tests that require e2esetup to be present.
> - Currently, per-run test cases can only be executed locally. Running these tests in CI is not yet supported.

When writing E2E test cases that use a **per-run cluster** (i.e., the cluster is created once for the test run and shared across multiple test cases), follow these guidelines:

- **Setup Requirement (Test Case Structure):** These tests require the e2esetup models to be populated. This can be achieved by either:
  - Setting the `FALLBACK_TO_BICEP` environment variable to the name of a Bicep file to be used for populating e2esetup models, **or**
  - Setting the `SETUP_FILEPATH` environment variable to the path of a valid `e2e-setup.json` file describing your cluster and environment.
- **Label Recommendation:** You **SHOULD NOT** add the `RequireNothing` label to these test cases; instead of `RequireNothing` use `RequireHappyPath`, or other labels that indicate the test's requirements (e.g. `Create-Cluster`, `Setup-Validation`, `Teardown Validation`, etc.) so the test runner can select appropriate tests based on the environment and setup.

For more details on the setup file and fallback logic, see the [Setup File](#setup-file) and [Fallback to Bicep Setup](#fallback-to-bicep-setup) sections below.

> **Note:**
> - The cluster and its resource group will be deleted after running the tests.
> - Fallback to Bicep setup is only supported when running against the integration or higher environment.
> - Test case files should be named with the `_test.go` suffix. For example, see [`test/e2e/cluster_list_test.go`](cluster_list_test.go) for a reference.
> - When using `FALLBACK_TO_BICEP`, you must run the `bicep-build` Makefile rule before running the E2E Test Suite to ensure the Bicep file is properly built and available.
> - If `FALLBACK_TO_BICEP` is set, the `SETUP_FILEPATH` variable must either be unset or set to a non-existent `e2e-setup.json` file. This ensures the test suite will trigger the fallback logic and use the Bicep file for setup.

#### Build Tag (per-run only)
To distinguish E2E test suite from unit tests, initial ginkgo file *e2e_test.go* has a build tag **E2Etests**. The build tag has to be explicitly set when running (or building) the E2E test suite.

#### Setup File
To run the E2E Test Suite against a pre-created cluster, set the environment variable **SETUP_FILEPATH** to the path of the `setup.json` file that describes your cluster and environment. This allows the test suite to use the provided configuration instead of provisioning new resources.

The structure and models for the `setup.json` file are defined in */test/util/integration/setup_models.go*. These models consist of:
- Test profile name and tags
- Customer environment
- Cluster and its nodepools

#### Fallback to Bicep Setup

If you want the E2E Test Suite to use a Bicep file as a fallback for setup, set the environment variable **FALLBACK_TO_BICEP** to the name of the Bicep file (without the `.bicep` extension) you wish to use (e.g., `demo` for `demo.bicep`).

#### Running per-run test cases locally against integration environment using Bicep fallback

1. Login with AZ CLI
2. Export environment variables CUSTOMER_SUBSCRIPTION, and FALLBACK_TO_BICEP (do not set SETUP_FILEPATH, or set it to a non-existent file):

```bash
export CUSTOMER_SUBSCRIPTION=<subscriptionName>
export LOCATION=uksouth
export FALLBACK_TO_BICEP=demo  # for demo.bicep
unset SETUP_FILEPATH  # or: export SETUP_FILEPATH=nonexistent-e2e-setup.json
```

3. Build the Bicep file before running tests:

```bash
make bicep-build
```

4. Run test suite with the `RequireHappyPath` label:

Run all test cases: `ginkgo --tags E2Etests --label-filter='PreLaunchSetup:HappyPathInfra' ./`

Run specific test case: `ginkgo --tags E2Etests --label-filter='PreLaunchSetup:HappyPathInfra' --focus "<regex>" ./`

Run in debug mode: `ginkgo --tags E2Etests --label-filter='PreLaunchSetup:HappyPathInfra' --vv ./`

## Job attribution tags

`run-suite` and `run-test` accept `--job-name` (defaults to `$JOB_NAME`) and
`--job-id` (defaults to `$BUILD_ID`). These values tag resources created by tests:

| Flag | ARM tag |
| --- | --- |
| `--job-name` | `jobName.aro-hcp-ci.redhat.com` |
| `--job-id` | `jobID.aro-hcp-ci.redhat.com` |

```bash
./test/aro-hcp-tests run-suite integration/parallel --job-name local-debug --job-id run-123
```

Explicit flags override the defaults. Empty or whitespace-only values omit the
corresponding tag, and values longer than ARM's 256-character limit are rejected
before running tests. The runner passes resolved values to worker processes through
`ARO_HCP_TEST_JOB_NAME` and `ARO_HCP_TEST_JOB_ID`, without changing `JOB_NAME` or
`BUILD_ID`. These internal variables take precedence when present, even when empty.

The flags apply only to `Microsoft.RedHatOpenShift` clusters and node pools
created through SDK helpers and Bicep templates. External auth resources do not
support tags. Supporting Azure resources and deployment records do not receive
these tags. Experimental-feature tags are preserved.

Resource groups retain their existing `$BUILD_ID`-based job-ID and expiry tags
for cleanup. `cleanup --job-id` continues to select resource groups using that
original build ID, independently of the HCP resource flag overrides.

Before framework cleanup, each test validates the configured job tags on the
`Microsoft.RedHatOpenShift` clusters and node pools remaining in its resource
groups. Missing or incorrect values fail the test and identify the resource and
tag; resource deletion still runs. Only non-empty configured job values are
required. This also runs with cleanup disabled. Resources already deleted by the
test cannot be checked, and external auths (which do not support tags), other
providers, and shared resource groups are excluded.

When adding HCP creation paths, use `framework.WithJobTags(existingTags)` for SDK
clusters and node pools. By convention, Bicep deployment callers explicitly pass
`"jobTags": framework.WithJobTags(map[string]*string{})` in their parameter map.
Templates accept this optional object and forward it through modules that create
HCP clusters and node pools, merging it with any resource-specific tags.

Experimental-feature tags use a separate namespace, for example
`aro-hcp.experimental.cluster.size-override=Minimal` and
`aro-hcp.experimental.cluster.single-replica=SingleReplica`. They are honored only
when the subscription registers `Microsoft.RedHatOpenShift/ExperimentalReleaseFeatures`.
See `arohcp-cosmos-client/api/metadataapi/featureflags.go` for supported keys.

## E2E Test Suite Configuration
To run the test suite, you must configure the following environment variables.

### Customer Subscription (CUSTOMER_SUBSCRIPTION)
Set the **CUSTOMER_SUBSCRIPTION** environment variable to the **name** of the Azure subscription you want the client to use. The specified subscription must already be registered.

### Artifact Directory (ARTIFACT_DIR)
Set the **ARTIFACT_DIR** environment variable to specify the directory where test artifacts and logs will be saved. This is especially useful in CI environments to collect and persist test outputs.

When a versioned `CreateNodePoolFromParam` helper fails during bringup, it gathers
an Azure failure bundle before returning the original error. Each failure gets
its own `azure-failure-<nodepool>-<timestamp>-<suffix>/` directory beneath the
test's artifact directory, including VM console logs. Collection has a single
five-minute budget independent of the failed provisioning context.

The bundle contains full typed Azure networking objects from the supplied
customer and managed resource groups: load balancers, NICs, VNets/subnets, NSGs,
route tables, NAT gateways, public IPs, private endpoints and DNS zone groups,
and private DNS zones, records and VNet links. Worker NIC effective routes and
effective NSGs are queried best-effort. VM summaries and instance views exclude
bootstrap data, extension settings and credential-bearing URLs. Console logs
and instance views are gathered independently. References outside those two
resource groups are not followed; no Kubernetes collection or active network
probe is added.

Start with `manifest.json` for collection times, operation status, errors and
artifact paths. Successful pages are retained even if later requests fail or
the deadline expires. Empty results are distinguished from failed or skipped
operations. Effective-state queries require the NIC diagnostic action
permissions and may be unavailable during early VM provisioning. This bundle
captures configuration at failure time, not historical packet delivery or the
backend selected for an individual connection.

#### Test Timing Analysis

Timing metadata records the running spec's setup through framework teardown,
including ARM evidence collection, debug collection, resource deletion, Key
Vault/Managed HSM purge and identity release. ARM deployment operations are
collected before deletion; final timing metadata and the spec outcome are saved
after teardown, including failed or timed-out cleanup. SDK logging stays open
through teardown.

The report shows one segmented bar per test. Hover a test to see its recorded
stages. Stages start collapsed; expand a stage to see its operations. Uncovered
time is labeled **No recorded operation**. It means missing operation coverage,
not idle time. The elapsed envelope excludes Prow builds and pre/post-job steps.

Every `By` step records a span, as do the framework setup before the first step,
ARM metadata harvest, debug collection and each cleanup phase. A current report
therefore has no uncovered interval for a completed test, and **No recorded
operation** in a fresh report means new work that is not yet instrumented.
Historical metadata is labeled as-is rather than reconstructed.

The overview chart is sized to 90% of the outer viewport height, with a 640px
minimum. Embedded reports fall back to 640px when cross-origin restrictions hide
the viewport. The horizontal slider navigates the full time range. Sort tests by
start time, total duration (longest first) or name. The Skipped, Passed and
Failed filters change only the chart, alongside a visible test count; the
full-run summary is unchanged.

The full-run summary reports minimum, mean and maximum durations plus sample counts for
recorded cluster creation, nodepool creation, cluster deletion, resource-group
cleanup, cluster update, nodepool update, resource-group deletion, upgrade
convergence and Key Vault or Managed HSM key creation, plus full cleanup,
truncated to whole seconds. Segment colors match the summary.
Only passing tests contribute averages; interrupted spans and failed, timed-out
or unknown-outcome tests are excluded. Typed resource-operation averages also
require an explicit successful operation outcome: failed attempts, including
expected rejections in passing tests, and unknown historical outcomes remain on
the timeline but do not contribute averages or sample counts. Distinct concurrent
successful operations remain separate samples. Resource-group cleanup includes
contained resources and purge, so categories are independent and must not be
added together.

Cluster creation with a nonpositive timeout does not wait for provisioning. Its
`create-cluster-request` span measures submission and the initial status poll,
not resource readiness. It remains visible on the timeline but is excluded from
creation averages, even when both the request and the test pass.

Historical metadata remains readable, but its missing cleanup intervals and
unknown outcomes are labeled rather than reconstructed. Regenerate a report with:

```bash
./test/aro-hcp-tests visualize --timing-input "$SHARED_DIR" --output "$ARTIFACT_DIR/test-timing"
```

#### Suite queue order

The suite scheduler is FIFO: it hands out the first spec whose conflict group,
taints and MI pool capacity allow it to run. Specs declaring `labels.StartPriority(N)`
enter the queue ahead of lower priority specs, and `0` is the default. The
`Speed:Slow` label only excludes a spec from `rp-api-compat-all/parallel` and
has no effect on queue order.

Priority values come from measured durations, not from guesses. Rank a spec set
from the `timing-metadata-*.yaml` files of recent runs and assign the band that
matches its average:

| Priority | Measured average |
|---:|---|
| 90 | 50 minutes or more |
| 80 | 45 to 50 minutes |
| 70 | 40 to 45 minutes |
| 60 | 35 to 40 minutes |
| 50 | 30 to 35 minutes |
| 40 | 25 to 30 minutes |
| 30 | 20 to 25 minutes |
| 20 | 15 to 20 minutes |

Specs below 15 minutes carry no label and keep registration order. The bands
cover the suite concurrency (75 containers in Stage, 58 in dev, 25 in Prod), so
the first wave is made of the longest measured specs instead of file order.

`./test/aro-hcp-tests list tests --suite <suite> --output names` prints the
resulting queue order, so a priority change is reviewable before it runs in CI.

#### Start-priority scores

`priorities` reviews environment-normalized scores from CI telemetry for a fixed
window. It reports proposed bands without running tests or editing sources:

```bash
# Review the scores for the last 30 days.
./test/aro-hcp-tests priorities --kusto hcp-dev-us-2 --region eastus2 --since 720h --output table

# Save the exact input and replay it later without Azure credentials.
./test/aro-hcp-tests priorities --kusto hcp-dev-us-2 --region eastus2 --since 720h --save-input observations.json
./test/aro-hcp-tests priorities --input observations.json --output json
```

`priorities` reads `ciJobOutcomes`, `ciProcessedJobs`, `ciTestResults` and
`ciTestNames` from the `ServiceLogs` database. Only successful, processed runs
and passed `e2e` results contribute: each spec's mean in an environment is
divided by that environment's median, the best ratio is multiplied by the pooled
global median, and the result in minutes selects a band. A spec needs at least
three distinct builds in an environment before it may propose anything, so
skips, failures and unprocessed runs never masquerade as zero-duration tests.

The table includes nonzero exclusion counts. Scored rows show contributing
builds and environments; insufficient rows show the eligible evidence available.
A missing or conflicting test name prevents a proposal, but valid durations
still contribute to the normalization medians.

`refresh-priorities` maps those proposals onto the exact `labels.StartPriority`
call that declares them:

```bash
./test/aro-hcp-tests refresh-priorities --report report.json --catalog before.json --repo .
```

The catalog comes from `./test/aro-hcp-tests list tests --output json` in the
checkout being edited. Without `--write` the command only previews the plan, and
a single unmappable or stale proposal aborts the whole batch before any write.
`--verify-catalog` checks a rebuilt catalog against the same plan.

### Shared Directory (SHARED_DIR)
Set the **SHARED_DIR** environment variable to specify a directory for sharing files between different CI steps or test invocations. This directory is used for storing files that need to be accessed across multiple test runs or scripts.

### Cluster-creation start pacing (ARO_HCP_E2E_CLUSTER_CREATE_PACING)

**Pacing is opt-in and off by default.** Set the **ARO_HCP_E2E_CLUSTER_CREATE_PACING** environment variable to "<max>/<window>" to rate-limit HCP cluster-creation *starts* across the spec subprocesses of a run. The recommended sizing for a suite with no measurement of its own is `12/6m`. Leaving the variable unset, or setting "0", "off" or "disabled", disables pacing; pacing is also off entirely when `ARTIFACT_DIR` is unset.

Before a cluster creation begins, the framework records a timestamp in `cluster-create-pacing-state.yaml` inside `ARTIFACT_DIR` (flock-protected by `cluster-create-pacing.lock` alongside it, the same shared-state pattern as the managed identities pool) and waits until fewer than `max` starts were recorded within the trailing `window`. The lock sits next to the state file rather than in the system temp directory, so two runs on the same host with different `ARTIFACT_DIR`s never coordinate with each other. Nothing is held for a cluster's lifetime, so a crashed spec strands nothing.

The window caps recorded *starts*, not creations in flight: a run waits once `max` starts have landed inside one trailing window even if none of those clusters is still being created, and the "initial burst of 12" below describes a run that begins with fresh pacing state. Because the state lives in `ARTIFACT_DIR`, runs that share an `ARTIFACT_DIR` also share the budget — deliberately, since they draw on the same subscription. CI gives each run its own artifacts directory; back-to-back local runs into one directory see the earlier run's recent starts and wait on them until they age out.

Once the window has filled, a persisted next-admission timestamp additionally spaces subsequent starts at least `window`/`max` apart (one per 30s at `12/6m`): without it, the capacity freed by the initial burst aging out would be refilled as another synchronized batch of `max` starts — re-forming the very wave pacing exists to spread. The result is an initial burst of 12 starts, then one start per 30s.

This spreads the synchronized wave of cluster bring-ups that can saturate subscription-level ARM quotas roughly ten minutes after a parallel suite starts — the trigger investigated in ARO-29937. At `12/6m` a fresh run delays nothing until its 13th start inside a trailing 6-minute window — a run whose creations start that often paces even if only a few are in flight at once. The pacer fails open: state-file errors or a wait exceeding 30 minutes proceed unpaced, and only context cancellation while waiting aborts the creation. The wait happens before the per-call creation timeout is armed, so it consumes the spec's budget rather than `ClusterCreationTimeout`.

**Why opt-in.** Pacing is a targeted mitigation, not a property every suite wants. It can add up to 30 minutes per creation, and at high concurrency the suite makespan is the critical path, so the delay lands on the tail. It only helps when the creation burst itself is what saturates the budget. Observed ARM throttling has also been seen to track steady-state subscription load — other clients in the subscription, or long-lived clusters being reconciled — with a flat concurrent-cluster count and no creation wave involved; spreading starts does not help in that case. Measure which shape you have before enabling it (see below).

**Worst-case suite impact.** The 30-minute fail-open valve bounds a single pace call, not a suite. For the shape these suites have — every spec starting its one cluster concurrently — the waits also happen concurrently, so the added wall time is the last admission's wait, not the per-creation wait multiplied by the number of creations. With the default 12/6m window, a synchronized backlog admits its first 12 starts immediately and the k-th start after that at roughly `6m + (k−13)×30s` (the initial burst must age out of the window before the first queued start is admitted), reaching the valve around the 61st start; creations admitted early provision while later ones wait, so most of the stagger overlaps with provisioning time. A spec that creates clusters sequentially paces each one with a fresh 30-minute budget — in practice a later creation usually finds the window already turned over, but the per-call bound is the number to size against.

**Before enabling it for a suite.** Establish that the throttling you are seeing actually tracks the creation wave rather than steady-state subscription load. If ARM throttling appears while the concurrent-cluster count is flat and no creations are in flight, pacing starts will not help and only costs runtime.

**Validating the impact.** A run measures its own pacing cost: every paced creation logs `paced HCP cluster creation start` with its `waited` duration, and a valve engagement logs `WARN: cluster-creation pacing wait exceeded`. To validate a sizing before relying on it, run the suite twice on the same revision — once with `ARO_HCP_E2E_CLUSTER_CREATE_PACING=12/6m`, once with it unset — and compare job duration, the extracted waits (`grep -r "paced HCP cluster creation start" $ARTIFACT_DIR`), any valve warnings, and the quota-failure rate pacing exists to prevent (ARO-29937). Valve warnings on an otherwise healthy run mean the window is under-provisioned for that suite size: raise `max`/`window` instead of accepting the unpaced tail, which would re-form a batch.

### Azure Location (LOCATION)
Set the **LOCATION** environment variable to the Azure region (e.g., "uksouth") where resources should be provisioned and tests should run. This allows you to control the geographic location of your test resources.

### *Optional:* Development Environment

To run the E2E tests against the [development environment](https://github.com/Azure/ARO-HCP/blob/main/docs/personal-dev.md), set the environment variable `AROHCP_ENV` to `development`. This environment requires port-forwarding to be set up before running the tests.

After building the test binary, one can run `rp-api-compat-all` test suite,
which contains all E2E test cases compatible with dev environment.

```bash
./test/aro-hcp-tests list tests --suite "rp-api-compat-all/parallel" | jq '.[].name'
./test/aro-hcp-tests run-suite "rp-api-compat-all/parallel"
```
Or this could be simplified by just running the following make command which would set the required environment variable, build the binary and execute the complete suite against your RP .
Set the config variables accordingly to run the metrics tests locally.
```bash
export ARO_HCP_CONFIG_FILE="REPOROOT/config/config.yaml"; \
export CLOUD="dev"; \
export DEPLOY_ENV="pers"; \
export REGION="westus3"; \
make e2e/local
```

Currently there are only few such E2E test cases, but in the future, most (but
not all) of the E2E tests will use ARO-HCP RP API to communicate with ARO HCP
so that it will be possible to run them in all environments, from development
environment to production.

To run a single E2E test towards a local environment, you can use the following command:
```bash
make e2e-local/run-test TEST_NAME="Customer should be able to create an HCP cluster and manage pull secrets"
```

## Guidelines for Writing E2E Test Cases

For instructions and best practices on creating ARO HCP E2E test cases, refer to [this document](https://docs.google.com/document/d/1e0ZTi8qbM3oO-sq0NVJ6gLlj1S9S5iKIGaKQIXxonfk/edit?tab=t.0#heading=h.4oto1giw5qo8). The resource:

- Provides essential background and guidance for test developers to write maintainable E2E tests.
- Serves as the source for creating the `AGENTS.md` file found in the test directory, which is used to inform code generation agents.

Be sure to review these guidelines before creating or updating ARO HCP E2E test cases.

## Selecting VM sizes (SKUs)

E2E tests must **not** hardcode VM SKUs. Across the many subscriptions and
regions the suite runs in, a fixed SKU may be quota-restricted (for example
`NotAvailableForSubscription`), which breaks node pool creation in that environment.

Instead, resolve VM sizes at runtime through the restriction-aware selector in
[`test/util/framework/vm_sku_selection.go`](../util/framework/vm_sku_selection.go):

- `tc.SelectVMSize(ctx, selector)` queries the Azure **Resource SKUs** API for the
  test location, filters out SKUs with applicable **Location** restrictions in
  the current subscription/location, applies the selector's capability filters,
  and returns a usable SKU. **Zone** restrictions constrain only zonal placement:
  even when every advertised zone is restricted, a non-zonal selector may use
  the SKU. When the selector requires zones, at least one advertised zone must
  remain unrestricted. It prefers the selector's ordered
  `Preferred` list first, then falls back to a deterministic, sorted pick when
  the selector permits discovery.
- Use the named selectors for common shapes: `DefaultWorkerVMSizeSelector()`,
  `SmallWorkerVMSizeSelector()`, `JumpboxVMSizeSelector()`,
  `ARM64NodePoolVMSizeSelector()`, `GPUNodePoolVMSizeSelector()`.
- The default node pool params (`NewDefaultNodePoolParams20240610` /
  `...20251223` / `...20260630`) leave `VMSize` empty; `CreateNodePoolFromParam*`
  resolves it via `DefaultWorkerVMSizeSelector()` automatically. The OS disk
  storage account type comes from the shared `DefaultDiskStorageAccountType`
  constant. Set `VMSize` explicitly only to pin a specific size (for example
  negative tests that assert on a specific SKU).

The optional `vm_family_policy` is resolved by slot-manager against the acquired
runtime region and exported as `ARO_HCP_E2E_VM_FAMILY_POLICY`. The suite consumes
that resolved policy; it does not select a region or load catalog configuration.
See the [slot-manager design](../cmd/aro-hcp-tests/slot-manager/DESIGN.md#vm--worker-sku-policy)
for the catalog and runtime contract.

Configured selectors search supplied families in order, then choose a usable
preferred size or deterministic discovery result within a family. If a family
has no suitable SKU, selection advances to the next configured family.
Restriction and capability checks still apply. These are family preferences,
not instance-size pins; keep the preference order in code and the slot catalog
rather than duplicating it here.

Local runs can supply a resolved policy through
`ARO_HCP_E2E_VM_FAMILY_POLICY`. Omit it to use the selector defaults. Keep the
usual local subscription, location, and authentication setup: a policy does not
choose a subscription or region, or grant quota.

Only reported **restrictions** are honoured; remaining quota headroom is not
checked. Ordered selection does not retry deployments after allocation or quota
failures. Azure SKU metadata and quota approval do not reserve physical capacity.

## Planning Azure vCPU quota

A test case that creates one default node pool requests **two 8-vCPU workers,
or 16 worker vCPUs**. This is customer-subscription demand, not the CI runner's
CPU request or the service/management cluster's control-plane capacity.
The [node pool constructors](../util/framework/helpers_v20240610preview.go)
define the default replica count; the
[VM size selectors](../util/framework/vm_sku_selection.go) define the worker
shapes. Tests can override replicas, create more pools or clusters, or use
specialized SKUs, so 16 is a baseline, not a per-test ceiling.

| Workload shape | Calculation | Worker/helper vCPUs |
| --- | --- | ---: |
| One default two-node pool | 2 workers × 8 vCPUs | 16 |
| Two small workers, when requested by a test | 2 workers × 4 vCPUs | 8 |
| One helper VM at the preferred shape | 1 helper × 2 vCPUs | 2 |
| Both three-node pools in the [nodepool autoscaling test](nodepool_autoscaling.go) | 2 pools × 3 workers × 8 vCPUs | 48 |

The autoscaling row describes the combined pool minima when both zonal and
non-zonal pools are created, not a maximum allocation. An autoscaling `Max`
setting is not evidence that the test allocates that many nodes. Use actual
selected SKU sizes and simultaneous node counts, including scale-out and
rolling-replacement overlap, when calculating peak demand. Helpers use their
own family quotas and can select a different size through fallback.

There is no fixed vCPU requirement for an entire E2E suite. Size each
subscription/region for all jobs that can overlap there:

```text
family peak = sum(simultaneously allocated VM count × vCPUs per VM
                  for every worker pool and helper using that family)
regional peak = sum(family peaks) + other regional VM usage
required headroom = planned peak + allowance for replacements and delayed cleanup
```

For example, 25 simultaneous default two-node pools need 400 worker vCPUs;
75 need 1,200. These are arithmetic examples, not concurrency settings or
complete-suite budgets: add helpers, additional pools, autoscaling, overlapping
jobs and existing usage. Apply the calculation to each family that fallback
can select as well as the shared regional total.

Inspect the selected suite's concurrency in
[`suites.go`](../cmd/aro-hcp-tests/suites.go) and
[`concurrency.go`](../cmd/aro-hcp-tests/concurrency.go):
`ARO_HCP_SUITE_PARALLELISM`, the acquired lease and `--max-concurrency` can affect
the effective worker count. Identity-container admission is an independent
resource ceiling, not a CPU reservation; a single spec can require multiple
containers. See [capacity and quotas](../../docs/ci/e2e-capacity.md#role-assignment-quota).

Check live family and regional usage/limits before enabling a pool or increasing
concurrency, and retain operational margin in both. Do not copy a subscription's
current quota values into this guide.

## Updating E2E Timeouts

Shared timeout constants live in [`test/util/framework/constants.go`](../util/framework/constants.go).

**When to add a constant:** Use a named constant when the same duration applies to **multiple test cases** (same ARM operation, framework helper, or verifier pattern). **When a literal is fine:** A timeout that is specific to one test and only used once (for example, polling for a CR inside a single `Eventually` block) can stay inline in that test.

Set each shared constant to the **99th percentile** of observed operation duration across environments (int, stage, prod as applicable). When tuning, change only the constant in `constants.go`—do not copy the value into individual tests.

Cluster and node pool update helpers set the experimental `max-update-duration` tag to the supplied timeout minus one minute. When update tags are omitted, the helpers first read the resource's current tags and preserve them while adding the timeout tag. Explicit tag maps keep their replacement semantics. This gives the server time to return pending reasons before the test context expires. The tag requires `ExperimentalReleaseFeatures`; update timeouts must be at least two minutes to allow the minimum one-minute server deadline.

Framework helpers include an API version suffix. See [`test/AGENTS.md`](../AGENTS.md) for naming conventions.

| Category | Constant | Typical use |
|----------|----------|-------------|
| Provisioning | `ClusterCreationTimeout` | `CreateHCPClusterFromParam20240610`, `CreateHCPClusterAndWait20240610`; preview: `CreateHCPClusterFromParam20251223`, `CreateHCPClusterAndWait20251223` |
| Provisioning | `NodePoolCreationTimeout` | `CreateNodePoolFromParam20240610`, `CreateNodePoolAndWait20240610`; preview: `CreateNodePoolFromParam20251223`, `CreateNodePoolAndWait20251223` |
| Provisioning | `ExternalAuthCreationTimeout` | `CreateOrUpdateExternalAuthAndWait20240610` |
| Access cluster | `GetAdminRESTConfigTimeout` | `GetAdminRESTConfigForHCPCluster20240610` |
| Deletion | `HCPClusterDeletionTimeout` | `DeleteHCPCluster20240610`, `DeleteAllHCPClusters20240610`, inline delete pollers |
| Deletion | `NodePoolDeletionTimeout` | `DeleteNodePool20240610`, inline node pool delete pollers |
| Deletion | `ExternalAuthDeletionTimeout` | `DeleteExternalAuth20240610`, inline external auth delete pollers |
| Update | `UpdateHCPClusterTimeout` | `UpdateHCPCluster20240610` (tags, IDMS, autoscaling PATCH); preview: `UpdateHCPCluster20251223` |
| Update | `HCPClusterVersionUpgradeTimeout` | Control plane version upgrades (`UpdateHCPCluster20240610`, `Eventually` verifiers) |
| Update | `NodePoolVersionUpgradeTimeout` | Node pool version upgrades (`UpdateNodePoolAndWait20240610`, `Eventually` verifiers) |
| Update | `NodePoolScalingTimeout` | Replica scale up/down, taints/labels with scaling (`UpdateNodePoolAndWait20240610`) |

### Provisioning durations (Kusto)

For **create** timeouts, run the following query (grouped by `resource_type`). Adjust `resourceType` or `controller_name` filters to narrow to clusters vs. node pools, etc.:

```kql
database('ServiceLogs').table('backendLogs')
| where timestamp between (ago(7d) .. now())
| where container_name == 'aro-hcp-backend'
| where log.msg has 'new status'
| where log.newStatus == 'Provisioning' or log.newStatus == 'Succeeded'
| where log.controller_name endswith 'create'
| project timestamp, resource_id = tostring(log.resource_id), status = tostring(log.newStatus), resource_type = tostring(log.resourceType), log.controller_name
| summarize
    provisioning_time = minif(timestamp, status == 'Provisioning'),
    succeeded_time    = minif(timestamp, status == 'Succeeded')
    by resource_id, resource_type
| where isnotempty(provisioning_time) and isnotempty(succeeded_time)
| extend duration = succeeded_time - provisioning_time
| summarize
    count  = count(),
    avg    = avg(duration),
    p50    = percentile(duration, 50),
    p90    = percentile(duration, 90),
    p95    = percentile(duration, 95),
    p99    = percentile(duration, 99),
    p999   = percentile(duration, 99.9),
    p9999  = percentile(duration, 99.99)
    by resource_type
```

### Deletion durations (Kusto)

For **delete** timeouts, run the following query. The key differences from the provisioning query are: `controller_name endswith 'delete'`, start is detected via `log.msg == 'checking operation'`, and end via `log.newStatus == 'Succeeded'`.

```kql
database('ServiceLogs').table('backendLogs')
| where timestamp between (ago(7d) .. now())
| where container_name == 'aro-hcp-backend'
| where log.controller_name endswith 'delete'
| where log.msg == 'checking operation'
    or (log.msg has 'Updating operation status' and log.newStatus == 'Succeeded')
| project timestamp, resource_id = tostring(log.resource_id), resource_type = tostring(log.resourceType),
    is_start = log.msg == 'checking operation',
    is_end   = log.newStatus == 'Succeeded'
| summarize
    start_time     = minif(timestamp, tobool(is_start)),
    succeeded_time = minif(timestamp, tobool(is_end))
    by resource_id, resource_type
| where isnotempty(start_time) and isnotempty(succeeded_time)
| extend duration = succeeded_time - start_time
| summarize
    count  = count(),
    avg    = avg(duration),
    p50    = percentile(duration, 50),
    p90    = percentile(duration, 90),
    p95    = percentile(duration, 95),
    p99    = percentile(duration, 99),
    p999   = percentile(duration, 99.9),
    p9999  = percentile(duration, 99.99)
    by resource_type
```

### Update durations

For **update** shared constants, use the same percentile approach but filter backend logs for the relevant controller (for example, `controller_name endswith 'update'`).

## General guidance to write E2E test with ginkgo

Keep description of specs and tests informational and comprehensive so that it can be read and understood as a complete sentence, e.g. "Get HCPOpenShiftCluster: it fails to get a nonexistent cluster with a Not Found error by preparing an HCP clusters client (and) by sending a GET request for the nonexistent cluster".

Wondering which labels to use? See the section on [Labels](#labels).

[Ginkgo documentation](https://onsi.github.io/ginkgo/)

[Gomega documentation](https://onsi.github.io/gomega/)

### Writing specs

Ginkgo consist of specs nodes structure which can look like:

- Describe -> It
- Describe -> Context -> It
- Describe -> Describe -> ...

Every node consist of arguments:
- description
- labels (optional, but very important)
- function.

Node *It* is the last node and contains the test itself. To describe useful test steps use function **By(message)**. Decorator **defer** is used to call functions after test finish (cleanup). To skip a test use function **Skip(message)** with appropriate message.

In higher level nodes, **BeforeEach** and **AfterEach** functions can be used to run the same code before and after every test.

### Labels

Labels are located in file [`test/util/labels/labels.go`](https://github.com/Azure/ARO-HCP/blob/main/test/util/labels/labels.go).

Test case environments labels:

- `RequireNothing`: This test case creates its own cluster (per-test cluster)
- `RequireHappyPath`: This test case expects populated e2esetup models (per-run cluster)

Importance labels include four levels:

- `Critical`: blockers for rollout
- `High`: significant problems affecting a feature
- `Medium`: less frequent scenarios
- `Low`: very specific scenarios or enhancements to user experience

Labels based on use cases:

- `Core-Infra-Service`: use for gating a rollout of ARO-HCP components
- `Create-Cluster`: applied to test cases related to cluster creation
- `Setup-Validation`/`Teardown-validation`: used for validation test cases run before and after tests

API usage and compatibility:

- `ARO-HCP-RP-API-Compatible`: test cases that don't use ARM API (eg. ARM
  templates) to communicate with ARO HCP RP, so that it can run against either
  ARO HCP RP or ARM endpoint (it can run in dev env. as well as in prod).
    - If your test case does not have this label use `make -C ../.. record-nonlocal-e2e`, (rule in root directory Makefile) to register test case.

Positivity labels:

- `Positive`/`Negative`: indicates positive/negative test scenarios

Run-type labels:

- `RolloutExcluded`: excludes the spec from rollout gating runs (Prow postsubmit in non-dev environments). The spec runs in all other run types: periodic, presubmit, and development.
- `RolloutGatingOnly`: excludes the spec from periodic, presubmit, and development runs. The spec runs only in rollout gating runs.

Retry labels:

- `allow-retry`: marks a test as safe to auto-retry during an EV2 gating run (INT, Stage or Prod) when it fails due to a known, actively tracked issue. Temporary by design (tracked in AROSLSRE-1721): every use must have an owner and a tracking issue, and must be removed once the underlying issue is fixed.

### Assertions

The GOMEGA module is used for asserting values. The following example shows the recommended notation for making assertions.

Example:
**Expect(variable).To/ToNot(BeNil(), BeEmpty(), BeTrue(), BeNumerically, ContainString ...)**
