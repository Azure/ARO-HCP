# HyperShift v2 checks in the ARO-HCP presubmit

The HyperShift CI job `e2e-aro-hcp-presubmit` runs ARO-HCP's
`hypershift-presubmit/parallel` test suite. That suite selects scenarios labeled
`Hypershift-Presubmit`, including the dedicated create-cluster scenario
`ARO-HCP HyperShift Presubmit should create a cluster and nodepool to completion`
in [cluster_create_hypershift_presubmit.go](../../test/e2e/hypershift/cluster_create_hypershift_presubmit.go)
(which also carries `Hypershift-Presubmit-Only` so non-HyperShift suites
exclude it) alongside shared RP API scenarios such as authorized CIDRs,
admin credential lifecycle, and private ingress.

For each test run, the CI job deploys an ARO-HCP environment with the PR-built
HyperShift Operator (HO). The dedicated create-cluster test case creates one
hosted cluster through the RP API with the PR-built Control Plane Operator (CPO)
image override, then creates a node pool. After Console setup, version-rollout
readiness, and the web application check, it calls the adapter to run the
selected upstream HyperShift v2 checks against that cluster. `TestContext`
retains ownership of diagnostics, service deletion, and identity cleanup.

The integration is enabled by `HYPERSHIFT_V2_BINARY`. Existing invocations with
that variable unset retain the ARO-HCP smoke checks. An enabled invocation checks
its executable and management kubeconfig before creating customer resources.

## Test execution

The sequence shows one CI job executing the ARO-HCP test case from the selected
test suite. The RP API handles cluster lifecycle requests. The v2 executable
inspects the resulting HostedCluster and control plane through the management
Kubernetes API (and guest API where required by upstream specs). Readiness and
workload checks use the guest cluster's API within the ARO-HCP test case.

```mermaid
sequenceDiagram
    participant J as CI job (openshift/release)
    box transparent Azure/ARO-HCP
        participant T as Create-cluster E2E test case
        participant A as v2 adapter
    end
    box transparent openshift/hypershift
        participant V as v2 test executable
    end
    box transparent Live environment
        participant R as ARO-HCP RP API
        participant M as Management Kubernetes API
    end

    J->>J: Build PR HO, CPO, and v2 images
    J->>J: Deploy the environment with the PR HO image
    Note over J,T: ARO-HCP suite: hypershift-presubmit/parallel
    J->>T: Execute the selected presubmit scenarios
    T->>R: Create hosted cluster with PR CPO override
    R-->>T: Cluster provisioned
    T->>R: Create node pool
    R-->>T: Node pool provisioned
    T->>T: Verify guest readiness and workload
    T->>A: Run v2 checks selected by HYPERSHIFT_V2_LABEL_FILTER
    A->>M: Find HostedCluster by Azure resource ID
    M-->>A: HostedCluster namespace and name
    A->>V: Start with management kubeconfig, HC identity, and label filter
    V->>M: Run matching upstream v2 specs
    M-->>V: Cluster and control-plane state
    V-->>A: Exit status and native JUnit
    A-->>T: Validated check result
    Note over T,R: TestContext gathers diagnostics and cleans up after success or failure
    T->>R: Delete hosted cluster and its node pool
    R-->>T: Deletion result
    T-->>J: Test case result and artifacts
    J->>J: Publish JUnit, tear down environment, release leases
```

The final cleanup section shows normal completion. `TestContext` also attempts
diagnostics and cleanup after setup or assertion failures. The adapter stops the
child executable when its context is canceled, and the CI workflow retains its
post-job environment teardown and lease-release steps.

## Inputs

- `HYPERSHIFT_V2_BINARY`: path to the upstream `test-e2e-v2` executable.
- `HYPERSHIFT_V2_MANAGEMENT_KUBECONFIG`: a separate management-cluster kubeconfig;
  the parent's service-cluster `KUBECONFIG` remains unchanged.
- `HYPERSHIFT_V2_LABEL_FILTER`: optional Ginkgo label filter override forwarded
  to `--ginkgo.label-filter`. When unset, each scenario uses its own default
  feature-label filter (on the standard create-cluster scenario,
  `(hosted-cluster-health || hosted-cluster-security || hosted-cluster-node-communication || hosted-cluster-metrics || control-plane-workloads || azure-workload-identity) && !lifecycle`),
  so additional cluster scenarios can select different v2 label filters without
  requiring CI step changes.
- `ARTIFACT_DIR`: the parent test runner's artifact destination. Each invocation
  creates a fresh `run-*` directory under the test case's `hypershift-v2`
  directory containing `target.json`, `output.log`, and `junit_hypershift_v2.xml`.

The adapter passes `--ginkgo.fail-on-empty` and validates the native v2 JUnit
report generically: it requires at least one passing testcase and fails on any
blocking `<failure>` or `<error>`, while allowing runtime precondition skips and
informing failures marked with `lifecycle="informing"` (matching upstream
HyperShift's `InformingAwareFailHandler`). Missing reports, malformed XML, empty
selections, all-skipped runs, and process errors fail the parent test case. The
child is stopped when the test case's context is canceled or its execution
deadline expires.

Cluster discovery matches the full Azure resource ID against the HostedCluster's
`azure.microsoft.com/hcp-cluster-azure-resource-id` annotation. It uses the actual
HostedCluster name and namespace, rather than guessing names or passing the
control-plane namespace. No matches or multiple matches fail the invocation.

## CI artifacts and rollout

The coordinated `openshift/release` change supplies the v2 executable from the
HyperShift PR's test image in the ARO-HCP test runner. It creates the management
kubeconfig outside the artifact directory. `hypershift-v2-provenance.json` records
the runner and upstream test image digests, binary checksum, PR refs, and HO/CPO
image digests. `hypershift-v2-build-info.txt` records the binary's Go build metadata.
Native JUnit, child output, and non-secret target metadata (`target.json`,
including `labelFilter`) are retained in the test case's invocation directory.

The CI step independently requires at least one fresh `junit_hypershift_v2.xml`
report whose sibling `target.json` records a non-empty `labelFilter` (and
matches `HYPERSHIFT_V2_LABEL_FILTER` when that override is explicitly set), with
at least one passing testcase and zero blocking failures or errors. This allows
multiple cluster scenarios in the same suite to run distinct scenario-owned v2
filters while catching missing reports or explicit override mismatches. During
the rollout transition, when `HYPERSHIFT_V2_LABEL_FILTER` is unset and the
temporary legacy `label` fallback is still active in `openshift/release`, a
green run can still reflect the previous promoted image's legacy
`hosted-cluster-conditions` filter; confirm that `target.json` records
`labelFilter` to verify the new scenario default ran before removing the legacy
fallback. Reports from earlier invocations cannot satisfy that check. The
combined runner uses amd64, matching the published ARO-HCP test image.

Rollout order across repositories:

1. Merge upstream HyperShift label and compatibility changes first.
2. Deploy the backward-compatible `openshift/release` step validator (accepting
   either `labelFilter` or legacy `label` in `target.json` while the previous
   image is still promoted, and pinning `HYPERSHIFT_V2_LABEL_FILTER` on older
   release branches that lack the upstream compatibility changes).
3. Merge the ARO-HCP adapter changes and promote the updated `aro-hcp-e2e-tests`
   image.
4. Remove the legacy `target.json` `label` fallback from `openshift/release`
   after the updated image has promoted.

Additional cluster variants and API-driven lifecycle test cases can be added
under `test/e2e/hypershift/` (owned by `hypershift-approvers`) and invoke the
same adapter while keeping cluster and identity ownership in their own ARO-HCP
test cases.

## Adding a new test or cluster scenario

```mermaid
flowchart TD
    Start(["Add an ARO-HCP HyperShift presubmit test"]) --> Q1{"Needs a new cluster topology<br/>or RP API flow?"}
    Q1 -- "No: runs on the standard cluster" --> HS["<b>openshift/hypershift only</b><br/>Add an informing v2 spec under<br/>test/e2e/v2/tests/ with an existing feature label"]
    Q1 -- "Yes: new cluster variant" --> ARO["<b>Azure/ARO-HCP only</b><br/>Add a scenario in test/e2e/hypershift/<br/>with HypershiftPresubmit + HypershiftPresubmitOnly"]
    ARO --> Golden["Refresh only the hypershift_presubmit<br/>golden fixture in test/testdata/"]
```

- **New check on the existing standard cluster:** add an informing v2 spec in
  `openshift/hypershift/test/e2e/v2/tests/` under one of the feature labels in
  `DefaultHyperShiftV2LabelFilter` (`test/e2e/hypershift/v2_runner.go`). No
  `Azure/ARO-HCP` or `openshift/release` changes are required.
- **New cluster variant:** add a new file in `test/e2e/hypershift/` labeled with
  both `labels.HypershiftPresubmit` and `labels.HypershiftPresubmitOnly`, call
  `NewHyperShiftV2ConfigFromEnv(filepath.Join(tc.LogDirPath, "hypershift-v2"), "<label-filter>")`
  and `RunHyperShiftV2(...)` after provisioning, and regenerate the suite golden
  fixture with:

  ```bash
  (cd test && UPDATE=true go test -run TestMainListSuitesForEachSuite ./cmd/aro-hcp-tests)
  ```

  Because `labels.HypershiftPresubmitOnly` is excluded from all non-HyperShift
  suites (`integration`, `stage`, `prod`, `dev`, `dev-cd-check`, `rp-api-compat-all`),
  only the `hypershift_presubmit` golden fixture changes, and no
  `openshift/release` changes are needed.

- **Reusing an existing RP API scenario in `test/e2e/`:** add
  `labels.HypershiftPresubmit` (without `labels.HypershiftPresubmitOnly`) so the
  scenario remains in ARO-HCP's own suites while also running in
  `hypershift-presubmit/parallel`.
