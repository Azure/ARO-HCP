# Image Updater

A tool that automatically fetches the latest container image digests from registries and updates ARO-HCP configuration files. It supports multiple registry types and authenticated access through the standard Docker credential store.

## Table of Contents

- [Quick Start](#quick-start)
- [Bundle Partition](#bundle-partition)
- [Releasing One Bundle](#releasing-one-bundle)
- [Run Summary](#run-summary)
- [Supported Registries](#supported-registries)
- [How It Works](#how-it-works)
- [Key Features](#key-features)
- [Common Usage Patterns](#common-usage-patterns)
  - [Development Workflow](#development-workflow)
  - [Groups](#groups)
  - [Output to File](#output-to-file)
  - [Debugging](#debugging)
- [Configuration](#configuration)
  - [Basic Image Configuration](#basic-image-configuration)
  - [Registry-Specific Examples](#registry-specific-examples)
  - [Architecture Examples](#architecture-examples)
- [Authentication](#authentication)
  - [Authentication Methods by Registry](#authentication-methods-by-registry)
  - [Docker Credentials](#docker-credentials)
- [Tag Selection](#tag-selection)
  - [Specific Tag (Pinning)](#specific-tag-pinning)
  - [Tag Pattern (Auto-updates)](#tag-pattern-auto-updates)
  - [Version Labels](#version-labels)
- [Architecture Filtering](#architecture-filtering)
  - [Single-Architecture (Default)](#single-architecture-default)
  - [Multi-Architecture Manifests](#multi-architecture-manifests)
- [Output Format](#output-format)
  - [Inline Comments](#inline-comments)
  - [Output Formats](#output-formats)
- [Command Reference](#command-reference)
  - [Flags](#flags)
  - [Verbosity Levels](#verbosity-levels)
- [Configuration Reference](#configuration-reference)
  - [Source Fields](#source-fields)
  - [Target Fields](#target-fields)
- [Reliability Features](#reliability-features)
  - [Automatic Retry](#automatic-retry)
  - [Context Cancellation](#context-cancellation)
- [Repository Version Upgrade](#repository-version-upgrade)

## Quick Start

From the repository root, build `imgctl` before running it directly:

```bash
cd tooling/imgctl && make build
```

Run the examples below from `tooling/imgctl`.

```bash
# Update all images
make update

# Preview changes without modifying files
./imgctl update --config config.yaml --tags --dry-run

# Update specific components only
./imgctl update --config config.yaml --tags --components hypershift,secretSyncController

# Update all images in a group
./imgctl update --config config.yaml --tags --groups hypershift-stack

# Save output to file
./imgctl update --config config.yaml --tags --output-file results.md --output-format markdown
```

## Bundle Partition

The configuration partitions the component groups into bundles. Every group must
belong to exactly one bundle, and every component must carry a group, so a new
image cannot silently drop out of an update.

```yaml
bundles:
  control-plane:
  - cs
  - hypershift-stack
  observability:
  - prom-stack
  - obs-agents
  add-ons:
  - platform-utils
  - velero
  - aro-ci-images
```

Validate the configuration and its bundle coverage before changing either:

```bash
make validate
# Or build and run validation directly:
make build && ./imgctl validate --config config.yaml
```

The repository `make verify` target runs the same check, so a component whose
group belongs to no bundle fails CI.

## Run Summary

`imgctl summary` turns the artifacts of a completed run into a
self-contained HTML page and an optional JSON file, so a run records what it
did instead of leaving only transient log lines.

```bash
./imgctl summary \
  --updates /tmp/image-updater-output.json \
  --receipt /tmp/image-updater-publish.out \
  --revision "$(git rev-parse HEAD)" \
  --branch main \
  --prebuilt \
  --output "${ARTIFACT_DIR}/imgctl-summary.html" \
  --json-output "${ARTIFACT_DIR}/imgctl-summary.json" \
  --body-output /tmp/image-updater-body.md \
  --job-url "${PROW_JOB_URL}"
```

The input is the JSON output of `update` (`--output-format json`). The page
shows the revision, the templatize source, the changed components with their
old and new digests, and the pull request.

The receipt is optional: generate the body before publishing with
`--updates` and `--body-output` only (no revision is needed), then pass
`--receipt` after `publish` so the page links the pull request. Without a receipt, `--pull-request-url` still
links an existing pull request, and `--job-url` links the run that produced the
card. The markdown body lists only changed components; the HTML and JSON
artifacts keep the complete result set.

## Releasing One Bundle

`imgctl release` publishes a single bundle as its own pull request. It
resets the checkout to the base commit, resolves only the bundle's components,
runs the repository render targets, publishes on the bundle branch and writes
the bundle card and JSON report.

Run from `tooling/imgctl`, because the target paths in the configuration
are relative to that directory; `--repo` points at the checkout root used for
git and the render targets:

```bash
cd tooling/imgctl
./imgctl release \
  --config config.yaml \
  --bundle control-plane \
  --repo ../.. \
  --base main \
  --base-commit "$(git rev-parse HEAD)" \
  --head-repo Azure/ARO-HCP \
  --app-id-file /path/app-id \
  --app-key-file /path/app-key \
  --artifact-dir "${ARTIFACT_DIR}"
```

The command resets the checkout and removes untracked files under `config/`,
`tooling/imgctl/` and the helm fixture paths, so each bundle starts
clean; do not point it at a checkout with untracked work in those paths. Target
paths are resolved against the process working directory and must resolve inside
`--repo`; the command refuses a configuration that points outside the checkout.

Defaults derive from the bundle: branch `bot/image-updater-<bundle>`, marker
`<!-- aro-hcp-image-updater-<bundle> -->`, title and commit message
`chore: update <bundle> image digests`. Use `--token-file` instead of the App
credentials, and `--dry-run` to commit locally without publishing.

On an unchanged proposal with failing Prow checks and no active Prow run, the
publisher can request `/retest-required` on the current head. Prow selects the
jobs. The publisher can request a retest in the same run as cancellation of a
stale hold on an unchanged proposal. Later runs can retry the same head. A retry
hold on the current head stays until the required jobs pass. If the publisher
replaces an unreviewed proposal, it asks Prow to clear the old retry hold as soon
as GitHub confirms the new head. If the stale hold remains, a later publisher run
can request cancellation again. Tide still requires CI on the replacement head.
Human holds and unknown hold provenance are left alone. Run one publisher at a
time per bundle branch:
Prow command receipts are checks against prior writes, not cross-run locks.

## Supported Registries

The tool works with any Docker Registry HTTP API v2 compatible registry, with specialized clients for:

- **Quay.io** - Uses Quay's API for enhanced tag discovery and pagination
- **Azure Container Registry (ACR)** - Uses Azure SDK with DefaultAzureCredential
- **Microsoft Container Registry (MCR)** - Uses Docker Registry HTTP API v2
- **Generic Registries** - Docker Hub, Harbor, GHCR, and other compatible registries

All registries support anonymous access by default for public images. Private registries require explicit `useAuth: true` configuration.

## How It Works

1. **Load Configuration**: Reads `config.yaml` to get list of images and target YAML files to update

2. **Authenticate** (if needed):
   - Reads registry credentials from the standard Docker config (`~/.docker/config.json`)
   - Uses Azure CLI, managed identity, or other `DefaultAzureCredential` sources for private ACR access

3. **Select Registry Client**: Automatically chooses the appropriate client based on registry URL
   - `quay.io` → QuayClient (Quay API with 100 tags/page pagination)
   - `*.azurecr.io` → ACRClient (Azure SDK)
   - Others → GenericRegistryClient (Docker Registry HTTP API v2)

4. **Fetch Images**: Fetches latest digests from registry with retry logic

5. **Filter and Validate**:
   - Filters tags by regex pattern (if specified)
   - Validates architecture (amd64, arm64, etc.) or multi-arch manifests
   - Sorts by timestamp to find the latest matching image

6. **Update YAML Files**:
   - Updates digest fields using JSONPath notation
   - Adds inline comments with version and timestamp: `# v1.2.3 (2025-01-15 10:30)`
   - Preserves YAML formatting, structure, and other comments

7. **Output Results**: Displays formatted table or writes to file (table/markdown/json)

## Key Features

### Registry & Authentication

- **Universal Registry Support**: Works with any Docker Registry HTTP API v2 compatible registry
- **Anonymous by Default**: No authentication for public registries (MCR, Docker Hub, public Quay.io)
- **Multiple Auth Methods**: Docker config and Azure `DefaultAzureCredential`

### Reliability & Performance

- **Automatic Retry Logic**: Exponential backoff for network errors and 5xx/429 responses
- **Smart Caching**: Eliminates duplicate API calls (~50% reduction)
- **Context Cancellation**: Graceful shutdown and timeout handling
- **Enhanced Logging**: Structured logging with verbosity levels (V(0), V(1), V(2))

### Flexibility

- **Architecture-Aware**: Filters by architecture (amd64, arm64, etc.) or multi-arch manifests
- **Flexible Tag Selection**: Exact tag or regex pattern matching
- **Component Filtering**: Update specific components, groups, or exclude certain ones
- **Multiple Output Formats**: Table, Markdown, or JSON to file or stdout
- **Digest Format Support**: Both `.digest` (sha256:...) and `.sha` (hash only) fields

## Common Usage Patterns

### Development Workflow

```bash
# Update all images with latest digests
./imgctl update --config config.yaml --tags

# Preview changes first
./imgctl update --config config.yaml --tags --dry-run

# Update only specific components
./imgctl update --config config.yaml --tags --components hypershift,secretSyncController

# Exclude certain components
./imgctl update --config config.yaml --tags --exclude-components secretSyncController
```

### Groups

Each image belongs to a `group`, allowing you to update logically related images together:

```bash
# Update all images in the hypershift-stack group
./imgctl update --config config.yaml --tags --groups hypershift-stack

# Update multiple groups at once
./imgctl update --config config.yaml --tags --groups hypershift-stack,velero

# Combine groups with individual components (union)
./imgctl update --config config.yaml --tags --components secretSyncController --groups hypershift-stack

# Update a group but exclude specific components
./imgctl update --config config.yaml --tags --groups hypershift-stack --exclude-components hypershift-shared-ingress

# Using Makefile
make update GROUPS=hypershift-stack,velero
make update GROUPS=hypershift-stack EXCLUDE_COMPONENTS=hypershift-shared-ingress
```

Example groups include `cs`, `hypershift-stack`, `prom-stack`, `obs-agents`, `velero`, and `platform-utils`. For the complete, current set of supported groups, refer to `config.yaml`.

### Output to File

```bash
# Save results as markdown
./imgctl update --config config.yaml --tags --output-file results.md --output-format markdown

# Save as JSON for automation
./imgctl update --config config.yaml --tags --output-file results.json --output-format json

# Use Makefile variables
make update OUTPUT_FILE=results.md OUTPUT_FORMAT=markdown
```

### Debugging

```bash
# Enable verbose logging (shows retry attempts, API calls)
./imgctl update --config config.yaml --tags -v=2

# Combine with dry-run for debugging without changes
./imgctl update --config config.yaml --tags --dry-run -v=2
```

### Pinning Images and Rolling Back

To pin an image to a specific digest and prevent automatic updates:

**Use Case**: You need to rollback to a known-good version or prevent an image from being automatically updated.

**Steps**:

1. **Identify the digest** you want to pin (e.g., from a previous working deployment or registry)

2. **Update `config.yaml`** to use a specific `tag` instead of `tagPattern`:

```yaml
clusters-service:
  source:
    image: quay.io/app-sre/aro-hcp-clusters-service
    tag: "abc1234"  # Pin to a specific tag instead of tagPattern
    useAuth: true
  targets:
  - jsonPath: defaults.clustersService.image.digest
    filePath: ../../config/config.yaml
```

3. **Authenticate to the registry** if the image is private.

```bash
docker login quay.io
```

4. **Run the image-updater** to apply the pinned digest:

```bash
# Update specific component
make update COMPONENTS=clusters-service
```

5. **Run materialize** to update rendered configs:

```bash
make -C config materialize
```

6. **Commit the changes** - the image will now stay pinned at this digest until you manually change it

**Note**: The tool will fetch the specified digest and update all target environments. Unlike `tagPattern`, this will not automatically update to newer images.

### Publishing the Digest Pull Request

`imgctl publish` turns the committed digest update into one pull request through the shared `tooling/github` library:

```bash
./imgctl publish --body-file /tmp/image-updater-output.md \
  --base-commit "$(git rev-parse HEAD)" \
  --paths tooling/imgctl/config.yaml \
  --paths-file /tmp/publishable-paths.txt \
  --app-id-file "$GITHUB_APP_ID_PATH" --app-key-file "$GITHUB_APP_KEY_PATH"
```

It stages and commits only the listed paths as `aro-hcp-robot[bot]`, refusing a checkout whose index already holds staged changes, and then pushes the rolling `bot/image-updater` branch with a lease pinned to the tip read before publication. Before pushing it refuses open proposals that use that branch without the `<!-- aro-hcp-image-updater -->` marker. If the base branch moved, it fetches the new tip and checks whether the prepared commit still merges cleanly. The library then verifies the head, the base, the title, the body and the complete changed-file set before returning a receipt.

Later runs fold into the same open pull request instead of opening a second one. `--dry-run` commits locally with no credentials, no remote reads and no publication. When App credentials are unavailable, `--token-file` supplies a GitHub token instead.

## Configuration

### Basic Image Configuration

```yaml
images:
  # Image with tag pattern
  secretSyncController:
    source:
      image: registry.k8s.io/secrets-store-sync/controller
      tagPattern: "^v\\d+\\.\\d+\\.\\d+$"  # Match semantic version tags
      multiArch: true
    targets:
    - jsonPath: defaults.secretSyncController.image.digest
      filePath: ../../config/config.yaml

  # Pinned to specific version
  hypershift:
    source:
      image: quay.io/example/hypershift-operator
      tag: "v1.0.0"  # Exact version (useful for rollbacks)
    targets:
    - jsonPath: defaults.hypershift.image.digest
      filePath: ../../config/config.yaml

  # Using generic tag with version label
  my-app:
    source:
      image: quay.io/example/my-app
      tag: "latest"
      versionLabel: "org.opencontainers.image.revision"  # Extract commit hash
    targets:
    - jsonPath: defaults.myApp.image.digest
      filePath: ../../config/config.yaml
```

### Registry-Specific Examples

**Quay.io (Public)**:
```yaml
hypershift:
  source:
    image: quay.io/example/hypershift-operator
    tagPattern: "^v\\d+\\.\\d+\\.\\d+$"  # Semantic versions
  targets:
  - jsonPath: defaults.hypershift.image.digest
    filePath: ../../config/config.yaml
```

**Quay.io (Private with Docker Credentials)**:
```yaml
clusters-service:
  source:
    image: quay.io/app-sre/aro-hcp-clusters-service
    tagPattern: "^[a-f0-9]{7}$"
    useAuth: true  # Required for private repos
  targets:
  - jsonPath: defaults.clustersService.image.digest
    filePath: ../../config/config.yaml
```

**Azure Container Registry (Private)**:
```yaml
tenant-quota:
  source:
    image: arohcpsvcdev.azurecr.io/tenant-quota-collector
    useAuth: true  # Uses Azure DefaultAzureCredential
  targets:
  - jsonPath: clouds.dev.defaults.opstool.tenantQuota.image.digest
    filePath: ../../config/config-dev-ci.yaml
```

**Azure Container Registry (Public)**:
```yaml
kubeEvents:
  source:
    image: kubernetesshared.azurecr.io/shared/kube-events
    tagPattern: "^\\d+\\.\\d+$"
    # useAuth defaults to false
  targets:
  - jsonPath: defaults.kubeEvents.image.digest
    filePath: ../../config/config.yaml
```

**Microsoft Container Registry**:
```yaml
acrPull:
  source:
    image: mcr.microsoft.com/aks/msi-acrpull
    tagPattern: "^v\\d+\\.\\d+\\.\\d+$"
    # Always uses anonymous access
  targets:
  - jsonPath: defaults.acrPull.image.digest
    filePath: ../../config/config.yaml
```

### Architecture Examples

**Single Architecture (Default)**:
```yaml
hypershift:
  source:
    image: quay.io/example/hypershift-operator
    tagPattern: "^sha256-[a-f0-9]{64}$"
    architecture: amd64  # Defaults to amd64, can use arm64, etc.
  targets:
  - jsonPath: defaults.hypershift.image.digest
    filePath: ../../config/config.yaml
```

**Multi-Architecture Manifest**:
```yaml
secretSyncController:
  source:
    image: registry.k8s.io/secrets-store-sync/controller
    tagPattern: "^v\\d+\\.\\d+\\.\\d+$"
    multiArch: true  # Returns manifest list digest
  targets:
  - jsonPath: defaults.secretSyncController.image.digest
    filePath: ../../config/config.yaml
```

**Using .sha field (without sha256: prefix)**:
```yaml
prometheus-operator:
  source:
    image: mcr.microsoft.com/oss/v2/prometheus/prometheus-operator
    tagPattern: "^v\\d+\\.\\d+\\.\\d+-?\\d?$"
    multiArch: true
  targets:
  - jsonPath: defaults.prometheus.prometheusOperator.image.sha  # Stores hash only
    filePath: ../../config/config.yaml
```

## Authentication

### Prerequisites

**Azure Authentication** (required only when accessing a private Azure Container Registry):

The ACR client uses the Azure SDK. Authenticate with the appropriate Azure account for the registry environment:

**For dev environment** (`arohcpsvcdev.azurecr.io`):
```bash
# Login with Red Hat account (@redhat.com)
az login
```

**For int/stg/prod environments** (`arohcpsvcint.azurecr.io`, etc.):
```bash
# Login with Microsoft account (b-* account or @microsoft.com)
az login
```

Authentication is only required when:
- Accessing private Azure Container Registries (`*.azurecr.io`)

Without proper authentication, you will encounter `401 Unauthorized` errors when accessing these Azure resources. Public registries (MCR, Quay.io, Docker Hub, etc.) do not require Azure authentication.

### Authentication Methods by Registry

| Registry | Default | Auth Methods |
|----------|---------|--------------|
| Quay.io (public) | Anonymous | None needed |
| Quay.io (private) | Requires auth | Docker config |
| ACR (public) | Anonymous | None needed |
| ACR (private) | Requires auth | DefaultAzureCredential (Azure CLI, Managed Identity, etc.) |
| MCR | Anonymous | Always public |
| Generic/Docker Hub | Anonymous | Docker config |


### Docker Credentials

For Quay.io and generic registries, use Docker credentials:

```bash
# Login to Quay.io
docker login quay.io
```

Credentials are stored in `~/.docker/config.json` and automatically used when `useAuth: true`.

## Tag Selection

### Specific Tag (Pinning)

Use when you need a specific version:

```yaml
source:
  image: quay.io/example/hypershift-operator
  tag: "v1.0.0"  # Exact tag name
```

**Benefits**:
- Fast (no tag listing required)
- Useful for rollbacks or testing specific releases

### Tag Pattern (Auto-updates)

Use regex to automatically select the latest matching tag:

```yaml
source:
  image: quay.io/example/hypershift-operator
  tagPattern: "^v\\d+\\.\\d+\\.\\d+$"  # Match semver tags
```

**Common Patterns**:
- `^[a-f0-9]{7}$` - 7-char commit hashes
- `^[a-f0-9]{40}$` - Full commit hashes
- `^sha256-[a-f0-9]{64}$` - SHA256-prefixed images
- `^v\\d+\\.\\d+\\.\\d+$` - Semantic versions (v1.2.3)
- `^main-.*` - Tags starting with "main-"
- `^latest$` - Only "latest" tag

### Version Labels

When using `tag` (like `tag: "latest"`), the tool extracts version info from container labels:

```yaml
source:
  image: quay.io/example/my-app
  tag: "latest"
  versionLabel: "org.opencontainers.image.revision"  # Default for 'tag'
```

This provides meaningful version info (like commit hash) even with generic tags.

## Architecture Filtering

### Single-Architecture (Default)

Filters for specific architecture (defaults to amd64):

```yaml
source:
  architecture: amd64  # Can be amd64, arm64, ppc64le, etc.
```

The tool:
1. Lists all matching tags
2. Skips multi-arch manifest lists
3. Verifies architecture and OS match
4. Returns first matching single-arch digest

### Multi-Architecture Manifests

For multi-arch manifest lists:

```yaml
source:
  multiArch: true  # Returns manifest list digest
```

The tool:
1. Lists all matching tags
2. Finds multi-arch manifest lists
3. Returns manifest list digest (not single-arch image)

**Note**: `multiArch` and `architecture` are mutually exclusive.

## Output Format

### Inline Comments

The tool adds version and timestamp comments to YAML files:

```yaml
defaults:
  hypershift:
    image:
      digest: sha256:abc123... # v1.2.3 (2025-11-24 14:30)
```

- **Version**: From container label (e.g., commit hash) or tag name
- **Timestamp**: When the image was created (YYYY-MM-DD HH:MM)

### Output Formats

Write results to file in different formats:

```bash
# Table format (default)
./imgctl update --config config.yaml --tags --output-file results.txt

# Markdown format
./imgctl update --config config.yaml --tags --output-file results.md --output-format markdown

# JSON format
./imgctl update --config config.yaml --tags --output-file results.json --output-format json
```

## Command Reference

### Flags

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--config` | string | - | Path to configuration file (required) |
| `--dry-run` | bool | false | Preview changes without modifying files |
| `-t, --tags` | bool | false | Update image tags/digests (mutually exclusive with `--repositories`) |
| `-r, --repositories` | bool | false | Check and update repository version upgrades (mutually exclusive with `--tags`) |
| `--components` | string | - | Comma-separated list of components to update |
| `--groups` | string | - | Comma-separated list of groups to update (can be combined with `--components`) |
| `--exclude-components` | string | - | Comma-separated list of components to exclude (applied after `--components`/`--groups`) |
| `--output-file` | string | - | Write results to file instead of stdout |
| `--output-format` | string | table | Output format: `table`, `markdown`, `json` |
| `-v, --verbosity` | int | 0 | Log verbosity: 0=clean, 1=summary, 2+=debug |

### Verbosity Levels

- **Level 0-1** (default): Clean summary output
  - Formatted table with updates
  - No verbose logging

- **Level 2+** (debug): Detailed troubleshooting info
  - Registry API calls
  - Retry attempts with backoff
  - Tag filtering steps
  - Manifest inspection

Use `-v=2` for debugging auth issues, tag filtering, or network failures.

## Configuration Reference

### Image Fields

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `group` | string | Yes | Logical group name for batch updates (e.g., `hypershift-stack`, `velero`, `prom-stack`) |
| `source` | object | Yes | Image source configuration (see below) |
| `targets` | list | Yes | Target files to update (see below) |

### Source Fields

| Field | Type | Required | Default | Description |
|-------|------|----------|---------|-------------|
| `image` | string | Yes | - | Full image reference (registry/repository) |
| `tag` | string | No | - | Exact tag (mutually exclusive with `tagPattern`) |
| `tagPattern` | string | No | - | Regex pattern (mutually exclusive with `tag`) |
| `versionLabel` | string | No | `org.opencontainers.image.revision` (with `tag`), empty (with `tagPattern`) | Container label to extract for version info |
| `architecture` | string | No | `amd64` | Target architecture (mutually exclusive with `multiArch`) |
| `multiArch` | bool | No | `false` | Fetch multi-arch manifest list (mutually exclusive with `architecture`) |
| `useAuth` | bool | No | `false` | Require authentication (needed for private registries) |
| `repoVersionUpgrade.repoPrefix` | string | No | - | Repo name prefix before version suffix; enables `--repositories` mode for this component |

### Target Fields

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `filePath` | string | Yes | Path to YAML file to update |
| `jsonPath` | string | Yes | Dot-notation path to field (e.g., `defaults.image.digest`) |

**Note**: Fields ending with `.digest` store full digest (`sha256:...`), fields ending with `.sha` store hash only.

## Reliability Features

### Automatic Retry

- **Initial Interval**: 500ms
- **Max Interval**: 60s
- **Max Elapsed Time**: 5 minutes
- **Multiplier**: 2.0 (exponential backoff)
- **Randomization**: 0.1 (jitter)

Retries on:
- Network errors
- HTTP 5xx errors
- HTTP 429 (rate limiting)

### Context Cancellation

- Supports Ctrl+C for graceful shutdown
- Timeout enforcement
- Proper resource cleanup

## Repository Version Upgrade

Some components publish new Quay repositories for each y-stream (minor) version (e.g. `acm-operator-bundle-acm-216` for ACM 2.16, `acm-operator-bundle-acm-217` for ACM 2.17). The `update --repositories` mode detects when a next y-stream repo appears and updates the config files. Components opt in via the `repoVersionUpgrade` field in their config entry.

### How It Works

1. Iterates over images with `source.repoVersionUpgrade.repoPrefix` configured
2. Extracts the version suffix from the repo name (e.g. `216` → version `2.16`)
3. Increments the y-stream (minor) version (`2.16` → `2.17`)
4. Builds the next repo name (`acm-operator-bundle-acm-217`)
5. Checks Quay.io API for the repo's existence
6. If found, updates both config files with the new repo name

### Configuration

Add `repoVersionUpgrade` to an image's source to enable repository version detection:

```yaml
acm-operator:
  group: hypershift-stack
  source:
    image: quay.io/redhat-user-workloads/crt-redhat-acm-tenant/acm-operator-bundle-acm-216
    tagPattern: "^v\\d+\\.\\d+\\.\\d+-\\d+$"
    repoVersionUpgrade:
      repoPrefix: "acm-operator-bundle-acm-"
  targets:
  - jsonPath: defaults.acm.operator.bundle.digest
    filePath: ../../config/config.yaml
```

### Usage

```bash
# Dry run — report only, no file changes
./imgctl update --config config.yaml --repositories --dry-run

# Update config files with new repo names
make update-repositories

# Or directly:
./imgctl update --config config.yaml --repositories
```

> **Important**: A new repo existing does NOT mean it is GA. Always confirm GA status in the relevant release channel before merging any upgrade PR.
