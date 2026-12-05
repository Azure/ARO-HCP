---
name: bootstrap-api-version
description: Bootstrap a new ARM API version by copying the latest version, wiring it into the frontend, SDK, tests, and integration fixtures. Invoke with the new version string — either a preview version (e.g. "2027-03-15-preview") or a stable version (e.g. "2027-03-15").
---

# Bootstrap a New API Version

Scaffold a new ARM API version as an identical copy of the latest existing version, then wire it into every registration point, test suite, and build target. The new version may be a **preview** version (with a `-preview` suffix) or a **stable** (GA) version (no suffix); the steps are identical apart from the version suffix, which is dropped everywhere for stable versions. The result is a branch with two commits: one for the API scaffold, one for the E2E test.

## Version kinds: preview vs. stable

`NEW_VERSION` is either:
- **Preview**: ends in `-preview` (e.g. `2027-03-15-preview`). Use the preview spelling of each token. Framework method and type names use the eight date digits for both kinds.
- **Stable**: no suffix (e.g. `2027-03-15`). Every derived token drops the suffix entirely.

Derive **IS_PREVIEW** once (true when `NEW_VERSION` ends in `-preview`) and apply it consistently to every derived value below. A half-converted mix of stable and preview tokens will not compile and will fail OpenAPI/lint checks.

## Inputs

The user provides:
- **NEW_VERSION**: the API version string — a preview version like `2027-03-15-preview` or a stable version like `2027-03-15`

Derived values (each keeps the `preview` token only when IS_PREVIEW is true):
- **NEW_PKG**: version string without hyphens, prefixed with `v`, keeping the trailing `preview` word only for preview versions (e.g. `v20270315preview` for preview, `v20270315` for stable)
- **PREV_PKG**: the version package to copy from — discover by listing the existing version package directories (which include both stable `v<digits>/` and preview `v<digits>preview/` forms) and picking the most recent by version date. When promoting a preview to its first stable release, PREV_PKG is normally that latest preview.
- **PREV_VERSION**: the dash-separated form of PREV_PKG, preserving its own suffix if it has one (e.g. `2026-06-30-preview`, or `2026-06-30` for a stable predecessor)
- **TIMEBOMB_DATE**: one calendar month after the version date, in RFC3339 UTC format

## Discovery

Before making any changes, read the codebase to find current registration points. The patterns below describe WHAT to look for and WHERE, not exact paths — paths may drift as the repo evolves. Version directories exist in both preview (`v<digits>preview`) and stable (`v<digits>`) forms; match both when searching.

- **TypeSpec version enum**: Search for `enum Versions` in `api/` `.tsp` files
- **API build config**: Find the derived `VERSION` and the `swagger`, `models` and `testsdk` targets in `api/Makefile`
- **API spec readme**: Find the spec-level `readme.md` under `api/redhatopenshift/.../hcpopenshiftclusters/` — it has `package-<version>` tag blocks (preview versions include the `-preview` suffix, stable versions do not) used by `make -C api lint-openapi`
- **Language-specific SDK configs**: Search for `readme.go.md` and `readme.python.md` alongside the main `readme.md` in the API spec directory — these have per-version tag blocks and (for Go) a `batch` list
- **Frontend registration**: Search for `RegisterVersion` calls and blank imports of previous API version packages in `frontend/`
- **Integration test registry**: Search for `AllAPIVersions` in `test-integration/`
- **Cross-version test constants**: Search for the previous version's dash-separated string in `test-integration/` test files
- **Version compliance fixtures**: Find `artifacts/VersionCompliance/` under `test-integration/` and list its `expected/` directories
- **Defaults consistency test**: Search for `TestEnsureDefaultsConsistency` and find where previous versions are tested
- **OpenAPI spec path in defaults test**: Search for `openapi.json` in `internal/azureapi/typespec_defaults_test.go` or similar
- **E2E framework helpers**: Locate `test/util/framework/helpers_PREV_PKG.go` and its callers
- **E2E test files**: Find the latest `test/e2e/cluster_create_v*.go` with a deployment timebomb. Its version can differ from PREV_PKG
- **Import alias rules**: Check `.golangci.yml` for `importas` rules referencing SDK packages

## Step-by-step checklist

Split into two commits (see Commit Strategy below).

---

### Commit 1: API scaffold

#### 1. TypeSpec version enum

Add a new variant to the `Versions` enum in the main `.tsp` file, following existing entries. The member name is the underscore form, the value the dash form; both carry the `preview` suffix only for preview versions:

```
v2027_03_15_preview: "2027-03-15-preview"   // preview
v2027_03_15:         "2027-03-15"           // stable
```

Run `make -C api swagger` to format and compile the TypeSpec. This emits the OpenAPI spec, examples, and version directory — under `preview/` for preview versions, `stable/` for stable.

#### 2. API build configuration

Verify that `make -s -C api version` prints NEW_PKG. The Makefile derives its default from the generated OpenAPI spec directories.

#### 2a. API spec readme

Update the spec-level `readme.md` at `api/redhatopenshift/.../hcpopenshiftclusters/readme.md`:
- Update the default `tag:` value at the top to `package-NEW_VERSION`
- Add a new `Tag: package-NEW_VERSION` block (before the previous version's tag — newest first) pointing to the new version's `openapi.json`

This file uses the dash-separated version format (`package-<NEW_VERSION>`, e.g. `package-2027-03-15-preview` for preview or `package-2027-03-15` for stable) and is required by `make -C api lint-openapi`. For a stable version, make sure the `openapi.json` path points at the `stable/` tree rather than `preview/`.

#### 2b. Language-specific SDK configs

Find `readme.go.md` and `readme.python.md` in the same directory as the main API `readme.md`. These have per-version tag blocks for autorest code generation:

- **`readme.go.md`**: Add NEW_VERSION to the `batch` list under `$(go) && $(multiapi)`, and add a new `Tag: package-NEW_VERSION and go` section (before the previous version's tag) with the output folder path.
- **`readme.python.md`**: Add a new `Tag: package-NEW_VERSION and python` section (before the previous version's tag) with namespace and output folder using the underscore-separated version (e.g. `v2027_03_15_preview` for preview, `v2027_03_15` for stable).

#### 3. Internal API version package

Run `make -C api models VERSION="$NEW_PKG"` to emit `internal/azureapi/NEW_PKG/generated/`. Copy every hand-written Go file, including tests, from `internal/azureapi/PREV_PKG/` to `internal/azureapi/NEW_PKG/`. Substitute the package name throughout, including generated-package imports. Preserve the rest of each file, including its license header.

In the shared `arohcp-cosmos-client/api/metadataapi/apiversions.go`, add the typed constant for NEW_VERSION. Its name is `APIVersionVYYYYMMDDPreview` for preview and `APIVersionVYYYYMMDD` for stable. Two copied expressions must reference the new constant:

- In `register.go`, return `string(metadataapi.<new constant>)` from `version.String()`. This is the registry key.
- In `conversion_fuzz_test.go`, pass `metadataapi.<new constant>` to `coreapitesting.RoundTripFuzzFuncs`. Version-dependent field overrides live in `arohcp-cosmos-client/apitesting/coreapitesting/fuzz.go`.

#### 4. Frontend registration

Find where previous versions are registered in the frontend:
- A blank-import file (imports version packages for their `init()` side effects) — add a new blank import
- The file containing `RegisterVersion` calls — add import + call for the new package

#### 5. Test SDK generation

```bash
make -C api testsdk VERSION="$NEW_PKG"
```

Wire the generated SDK into `test/go.mod` with a `require` and local `replace` following the previous version. In `test/util/framework/hcp_helper.go`, import the new SDK and extend `checkOperationResult` with the existing `cmpopts.IgnoreFields` entries for `SystemData` on its `HcpOpenShiftCluster`, `NodePool` and `ExternalAuth` types.

With that consumer in place, run `make vendor` from the repository root before the Go checks in steps 8a and 10. Its `tidy` prerequisite would drop an unused SDK requirement. The generated SDK stays outside `go.work` and its imported packages enter the root vendor tree through the local replacement.

#### 6. Integration test infrastructure

- Find `AllAPIVersions()` and add a `RegisterVersion` call for the new version (with its import)
- Find cross-version test constants (version strings like `"2025-12-23-preview"`) and add one for the new version

#### 7. Version compliance test fixtures

For each scenario directory under the `VersionCompliance` artifacts tree, copy the previous version's expected response files to the new version:
- `expected/get/PREV_VERSION.json` → `expected/get/NEW_VERSION.json`
- `expected/list/PREV_VERSION.json` → `expected/list/NEW_VERSION.json`

Since the new version is initially identical, these are exact copies. The file names use the dash-separated version, so the new files carry NEW_VERSION with or without the `-preview` suffix as appropriate.

#### 8. Defaults consistency test

Find the defaults consistency test(s) that test each API version's defaults against internal canonical defaults. Add test cases for the new version following the pattern of the previous version's cases. This requires importing the new version package.

#### 8a. Cross-version conversion and read-only tests

Edit the four shared test files in `internal/azureapi/` in place. Import `github.com/Azure/ARO-HCP/internal/azureapi/NEW_PKG` in each. The first three tests each build a private registry. Append `NEW_PKG.RegisterVersion` to **each** local `[]func(coreapi.APIRegistry) error` list. Their `t.Run(versionName, ...)` uses the dashed ARM string from `version.String()`.

| File and test | Coverage for the new version |
| --- | --- |
| `kms_keyvaulttype_conversion_test.go` · `TestClusterKeyVaultTypePreservation` | Registration adds the case. All versions must preserve the persisted Managed HSM key vault type when an update omits etcd, including versions before the field was exposed in 2026-10-01 stable. |
| `container_registry_conversion_test.go` · `TestClusterContainerRegistryPreservation` | Replace the single-version `!=` check with `metadataapi.APIVersion(versionName).LT(metadataapi.APIVersionV20261001)` for the older preservation-only branch. The boundary is **2026-10-01 stable**. It and later versions, including later previews, exercise `absent`, `null` and `valid`, each for `create` and `update`. |
| `subnet_conversion_test.go` · `TestClusterVNetIntegrationSubnetConversion` | Keep the special case for exactly `APIVersionV20240610Preview` (create without a subnet, preserve the existing subnet on update). The new version takes the table path for `absent`, `null`, `empty`, `malformed` and `valid`, each for `create` and `legacy-update`. |
| `readonly_test.go` · `TestClearReadOnlyFields` | Add a `versions` map entry keyed by NEW_VERSION. Supply typed nil pointers to `NEW_PKG.HcpOpenShiftCluster`, `NEW_PKG.NodePool` and `NEW_PKG.ExternalAuth` in that order to match `cases[i]`. Use `metadataapi.APIVersion(version).GE(metadataapi.APIVersionV20260630Preview)` for `status` at **2026-06-30-preview** and later. Keep the older external-auth `condition` case. Extend the `version == "2026-10-01"` guard to `metadataapi.APIVersion(version).GE(metadataapi.APIVersionV20261001)` (import metadataapi), retaining `i != 2`. This exercises `activeVersions` for clusters and node pools starting with **2026-10-01 stable**, including later previews. |

Use the ordering in `metadataapi.APIVersion` for feature cutoffs. It orders by date and places a same-date preview before stable. New API versions must use a later date than their predecessor.

Run all four tests from the repository root. Check the exact passing names in Go's JSON output. NEW_VERSION here is the dashed string, including `-preview` only for a preview. The separate defaults consistency tests use the package token (for example `v20261001`).

```bash
(
  set -eu
  : "${NEW_VERSION:?set the target ARM version}"
  events=$(mktemp)
  trap 'rm -f "$events"' EXIT
  go test -count=1 -json -run '^(TestClusterKeyVaultTypePreservation|TestClusterContainerRegistryPreservation|TestClusterVNetIntegrationSubnetConversion|TestClearReadOnlyFields)$' ./internal/azureapi > "$events" || {
    cat "$events" >&2
    exit 1
  }
  passed() {
    jq -es --arg name "$1" 'any(.[]; .Action == "pass" and .Test == $name)' "$events" >/dev/null ||
      { echo "Missing PASS for $1" >&2; exit 1; }
  }
  passed "TestClusterKeyVaultTypePreservation/$NEW_VERSION"
  for field in absent null valid; do
    for op in create update; do
      passed "TestClusterContainerRegistryPreservation/$NEW_VERSION/$field/$op"
    done
  done
  for field in absent null empty malformed valid; do
    for op in create legacy-update; do
      passed "TestClusterVNetIntegrationSubnetConversion/$NEW_VERSION/$field/$op"
    done
  done
  for resource in cluster nodepool externalauth; do
    passed "TestClearReadOnlyFields/$NEW_VERSION/$resource"
  done
)
```

#### 9. Defaults test OpenAPI path

Find the test that reads the OpenAPI spec to verify defaults (searches for `openapi.json` path). Update the path to point to the new version's spec. For a stable version, this path is under the `stable/` tree rather than `preview/`.

#### 10. Format and verify

```bash
make fmt                        # goimports
make licenses                   # add Apache 2.0 headers to new files
make lint                       # check for issues
make -C api validate-examples   # validate OpenAPI example files against the spec
make -C api lint-openapi        # lint specs against Azure ARM rules
make test                       # run unit tests
make verify                     # full CI verification (deepcopy, json-format, materialize, etc.)
```

---

### Commit 2: E2E test with timebomb

#### 11. E2E test framework helpers

Copy the **entire** `test/util/framework/helpers_PREV_PKG.go` verbatim to `helpers_NEW_PKG.go`, with only mechanical version substitutions. Preserve every function, type, comment, tag, timing and error path, including `WithJobTags`, `RecordTestStepID`, `beginOperation` and their associated recorder calls. Apply the same rule to every version-specific helper file if the framework splits the helpers across files.

Derive the source and destination tokens independently. The SDK path uses `vYYYYMMDD[preview]`, the SDK alias uses `hcpsdkYYYYMMDD[preview]`, and ARM literals use `YYYY-MM-DD[-preview]`. Function, type and client-factory field names use bare `YYYYMMDD` in both kinds. Replace whole package, alias and ARM tokens before date-only identifiers so stable-to-preview and preview-to-stable copies acquire exactly the intended suffixes. Keep references to other API versions intact.

Add the matching SDK import and cached client factory field in `per_test_framework.go`. Check the SDK alias against `.golangci.yml`.

#### 12. E2E test file

Author the new spec using the latest versioned cluster create test as the template. Key elements:

- **Labels**: `RequireNothing`, `Critical`, `Positive`, `AroRpApiCompatible`
- **Timebomb pattern**: Attempt creation with the new helper. On `framework.IsAPINotDeployedError(err)`, skip before TIMEBOMB_DATE and fail at or after it. Assert success for the normal path.
- **Test flow**: create resource group → create customer resources → create HCP cluster → get credentials → verify cluster health
- Use the new version's framework helpers for creation. Credential retrieval can use any version's helper (it's version-independent).

#### 13. Record E2E test specs

```bash
make vendor                     # refresh vendoring after the E2E helper imports
make record-nonlocal-e2e
(cd test && UPDATE=true go test -run TestMainListSuitesForEachSuite ./cmd/aro-hcp-tests/)
```

The Make target regenerates `nonlocal-e2e-specs.txt` and filters out RP API compatible specs. The Go test regenerates the separate per-suite listings in `test/testdata/zz_fixture_TestMainListSuitesForEachSuite_*.txt`. Verify the new spec name appears in the applicable suite listings and commit the changed generated fixtures.

#### 14. Final formatting and copy verification

```bash
make fmt && make lint
```

Before committing, compare each mechanical copy to the expected file derived from its predecessor. Run the API and fixture checks for commit 1 and the framework check for commit 2. The Bash gate below runs all three together after formatting. It uses the predecessor file list so an omitted destination fails. OpenAPI output, generated models, the SDK and generated suite listings have their own generators. The four shared tests, registration edits and the new timebomb spec have their own checks above.

```bash
(
  set -euo pipefail
  : "${PREV_VERSION:?}" "${NEW_VERSION:?}"
  prev_pkg=v${PREV_VERSION//-/}
  new_pkg=v${NEW_VERSION//-/}
  prev_digits=${prev_pkg#v}; prev_digits=${prev_digits%preview}
  new_digits=${new_pkg#v}; new_digits=${new_digits%preview}
  prev_const=APIVersionV${prev_pkg#v}; prev_const=${prev_const/preview/Preview}
  new_const=APIVersionV${new_pkg#v}; new_const=${new_const/preview/Preview}

  expected=$(mktemp -d)
  trap 'rm -rf "$expected"' EXIT
  api_dir=internal/azureapi
  for src in "$api_dir/$prev_pkg"/*.go; do
    name=${src##*/}
    # Limit the two constant changes to their exact call sites.
    edits=(-e "s/$prev_pkg/$new_pkg/g")
    case "$name" in
      register.go)
        edits+=(-e "s/return string(metadataapi\.$prev_const)/return string(metadataapi.$new_const)/") ;;
      conversion_fuzz_test.go)
        edits+=(-e "s/RoundTripFuzzFuncs(metadataapi\.$prev_const)/RoundTripFuzzFuncs(metadataapi.$new_const)/") ;;
    esac
    sed "${edits[@]}" "$src" | gofmt > "$expected/$name"
    diff -u "$expected/$name" "$api_dir/$new_pkg/$name"
  done
  grep -Fq "return string(metadataapi.$new_const)" "$expected/register.go"
  grep -Fq "RoundTripFuzzFuncs(metadataapi.$new_const)" "$expected/conversion_fuzz_test.go"

  shopt -s globstar
  for src in test-integration/frontend/artifacts/VersionCompliance/**/expected/{get,list}/"$PREV_VERSION.json"; do
    cmp "$src" "${src%/*}/$NEW_VERSION.json"
  done

  for src in test/util/framework/*"$prev_pkg"*.go; do
    dest=${src/"$prev_pkg"/"$new_pkg"}
    sed -e "s/$prev_pkg/$new_pkg/g" \
        -e "s/hcpsdk${prev_pkg#v}/hcpsdk${new_pkg#v}/g" \
        -e "s/$PREV_VERSION/$NEW_VERSION/g" \
        -e "s/$prev_digits/$new_digits/g" "$src" | gofmt > "$expected/helper.go"
    diff -u "$expected/helper.go" "$dest"
  done
)
```

---

## Commit strategy

Split into exactly two commits:

1. **`api: scaffold new API version NEW_VERSION`**
   Body: "Add the NEW_VERSION API version as a copy of PREV_VERSION with no feature changes. This establishes the version entry point so new features can be added incrementally in follow-up PRs."
   Contains: steps 1-10 (including 2a and 2b)

2. **`test: add E2E test with timebomb for NEW_VERSION API version`**
   Contains: steps 11-14

## Common pitfalls

- **Preview vs. stable suffix**: NEW_VERSION may be a stable version with no `-preview` suffix. When it is stable, every derived token drops the suffix — package directory (`v<digits>` not `v<digits>preview`), enum member and value, autorest tags (`package-<date>`), Python namespace (`v<y>_<m>_<d>`), SDK module path, and the `hcpsdk…` import alias — and TypeSpec emits the spec under the `stable/` tree rather than `preview/`. Derive IS_PREVIEW once and apply it consistently; a half-converted mix of stable and preview tokens will not compile or will fail OpenAPI/lint checks.
- **Forgetting `register.go` String() update**: The copied `register.go` must return the NEW version string, not the previous one. The fuzz test also requires the new API version constant.
- **Import alias enforcement**: `.golangci.yml` may enforce import aliases for SDK packages. Check the `importas` config and use any required aliases (dropping the `preview` suffix for stable versions).
- **License headers**: Run `make licenses` before committing — all new `.go` files need Apache 2.0 headers.
- **Commit regenerated dependencies**: After each `make vendor`, stage both generated trees with `git add -f vendor/ image-sync/oc-mirror/acrauth/vendor/` as specified in `CONTRIBUTING.md`. Include the resulting changes and any updated Go module and workspace files in the corresponding bootstrap commit.
- **Version compliance fixtures**: Initially identical copies. When features are later added to the new version, these fixtures must be updated or `TestVersionCompliance` will fail with a clear diff showing exactly what to fix.
- **E2E file naming**: E2E test files must NOT use the `_test.go` suffix (except the entry point). Follow the convention of existing test files.
- **Copilot instructions**: Per `CONTRIBUTING.md`, also add a condensed version of any new skill to `.github/copilot-instructions.md` for GitHub Copilot compatibility.
