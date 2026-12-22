Load all of CLAUDE.md for context

## Image Bump Procedure

The image-updater tool updates container image digests, SHAs, and version
fields in `config/config.yaml`. Before running `./imgctl` directly, build it
from the repository root:

```bash
cd tooling/imgctl && make build
```

Run `./imgctl` from `tooling/imgctl`. The bump examples start from the
repository root unless already in `tooling/imgctl`.

### Available Components

Components and groups are defined in `tooling/imgctl/config.yaml`.
Refer to that file for the authoritative list of component and group names.

ACM-related components (those whose names start with `acm-`) require extra
post-bump steps described below.

### Branch Strategy

All bump work MUST happen on a dedicated branch, never on main. Create a branch
before making any changes. Name the branch after the component(s) being updated
or excluded:

- Single component: `bump-<component>` (e.g. `bump-hypershift`)
- Multiple components: `bump-<component1>-<component2>` (e.g. `bump-velero-server-hypershift`)
- All except some: `bump-all-except-<excluded>` (e.g. `bump-all-except-hypershift`)
- All components: `bump-all`

```bash
git checkout -b bump-<name> main
```

### Bump a Single Component

```bash
cd tooling/imgctl
./imgctl update --config config.yaml --tags --components <name> --output-format markdown
```

Example: `--components hypershift`

### Bump All Components

```bash
cd tooling/imgctl
./imgctl update --config config.yaml --tags --output-format markdown
```

### Bump All Except Some Components

Use `--exclude-components` to skip specific components:

```bash
cd tooling/imgctl
./imgctl update --config config.yaml --tags --exclude-components hypershift,velero-server --output-format markdown
```

### Bump by Group

```bash
cd tooling/imgctl
./imgctl update --config config.yaml --tags --groups hypershift-stack --output-format markdown
```

### Post-Bump Steps

After running the updater, you MUST regenerate configs and digests.

#### Standard components (non-ACM)

```bash
make -C config materialize
```

Run this from the repo root (`/path/to/ARO-HCP`).

### Commit and PR Strategy

All bump changes (image digest update, rendered configs, fixtures) go into a
single commit. The commit message is used directly as the PR title and body,
so format it carefully:

- **Title**: `chore: bump <component-name(s)> image(s)`
- **Body**: The markdown table output from the `imgctl update` command

The `--output-format markdown` flag produces a table like:

```
| Name | Old Digest | New Digest | Tag | Date | Status |
| --- | --- | --- | --- | --- | --- |
| hypershift | 5c4ce9ac3f41… | a190b2bd63a0… | latest | 2026-03-25 08:24 | updated |
```

Include this table in the commit body so the PR inherits it automatically.
Reviewers can then see what changed at a glance.

### Force Update

Add `--force` to update even when digests already match. This is useful for
regenerating version tag comments but should not be used by default as it
produces unnecessary changes when nothing has actually been updated.

### Dry Run

To preview changes without writing:

```bash
./imgctl update --config config.yaml --tags --components hypershift --dry-run --output-format markdown
```

### Repository Version Upgrade

Some components create new Quay repos for each y-stream (minor) version. The
`update --repositories` mode detects when a next y-stream repo appears on
Quay and updates the config files. Components opt in via the
`repoVersionUpgrade` field in `config.yaml`.

The `update` command has two mutually exclusive modes:
- `--tags`/`-t`: Update image tags/digests → routes to `runUpdateTags()`
- `--repositories`/`-r`: Check and update repository version upgrades → routes to `runUpdateRepositories()`

One of `--tags` or `--repositories` must be specified; omitting both returns an error.

```bash
cd tooling/imgctl

# Dry run — report only, no file changes
./imgctl update --config config.yaml --repositories --dry-run

# Update repo versions in both config files
make update-repositories
```

After running `update-repositories`, rematerialize and refresh fixtures:

```bash
make -C config materialize
make update-helm-fixtures
make yamlfmt
```

**How it works**: The tool iterates over images that have
`source.repoVersionUpgrade.repoPrefix` set, extracts the version suffix from
the repo name (e.g. `216` → version `2.16`), increments the y-stream version
(`2.16` → `2.17`), builds the next repo name, and checks Quay for its existence.

**Important**: A new repo existing does NOT mean it is GA. Always confirm GA
status in the relevant release channel before merging any upgrade PR.

### Troubleshooting

- Some images require Azure auth (`useAuth: true`). Make sure `az` is logged in.
- Private Quay.io and generic registry credentials are read from `~/.docker/config.json`.
- Use `-v 2` for debug output if an update fails silently.
