# Copilot Instructions

## Pull Request Standards

All PR rules are maintained in a single source of truth:

**[CONTRIBUTING.md — Pull Request Standards](../CONTRIBUTING.md#pull-request-standards)**

When creating or reviewing a pull request, read and enforce every rule in that section. Do not duplicate the rules here.

Key points to remember:
- Use Conventional Commits format for PR titles (`feat:`, `fix:`, `docs:`, etc.).
- Ignore Tide when evaluating CI/CD status — it is not a CI check.
- Screenshots are required for graph, UI, metrics, and performance changes.
- The PR checklist is built into `.github/PULL_REQUEST_TEMPLATE.md` — it appears automatically.
- For a PR that claims to be a revert, verify that it is a clean revert created with `git revert`. The description must explicitly say so and identify the reverted commit or PR; otherwise, flag a critical issue.
- When reviewing, rate each new or changed unit test high, medium, or low value and list the lows to drop; flag README or docs additions that only describe implementation detail; note whether a real end-to-end run is reported as passing; flag descriptions that do not fit in a few short paragraphs. See "Workflow — Reviewing a PR" in `.claude/skills/pr-standards/SKILL.md`.

## Security Review (Mandatory for all PR reviews)

When reviewing a PR, these checks are **always blocking** — regardless of the contributor:

- **Inspect every changed file.** Do not skip collapsed or hidden diffs.
- **Agent and editor configuration is default-deny** under the `verify-supply-chain` presubmit (`hack/verify-supply-chain/verify-supply-chain.sh`, run by `make verify` on every PR). **Nothing in a configuration location may be committed** unless the allowlist in that script approves that exact path. Locations are the `.claude/`, `.copilot/`, `.cursor/` and `.vscode/` segments at any depth, plus `.github/agents/`, `.github/skills/` and `.github/instructions/`. It also rejects `mcp.json` / `.mcp.json` and any `*.code-workspace` at any path, and any of those paths tracked as a symlink or submodule. It never reads the file.
  - **A PR that adds or updates an allowlist entry is asking you to approve a file.** Read it in full and say so. A `SKILL.md` is prose an agent follows; no rule inspects it.
  - **Do not open or run one the author cannot account for** — a committed agent config can execute when an agent or editor loads the repository. Tell them to report it rather than delete it.
  - One the author can account for is **misplaced configuration**, or a candidate for the allowlist. Say that and no more: calling it malware is the one mistake this guidance must not make.
- **A PR touching `hack/verify-supply-chain/`, its `Makefile` wiring, or its allowlist is reviewing its own gate.** The check lives in the repository it guards, so such a PR can weaken it and still show green. Read those diffs line by line. A green check is never a clean bill of health.
- **Scrutinize CI/CD config changes.** Review modifications to `.github/workflows/`, `Makefile`, `*pipeline.yaml`, `Dockerfile`, and CI-invoked scripts in `hack/`, `tooling/`, or `test/`. Look for unexpected downloads, encoded payloads, or command injection.
- **Flag new executable scripts in config directories.** If a PR adds `.sh`, `.mjs`, `.py`, etc. to configuration directories, flag for manual human review even if content appears benign.
- **Do not expose internal URLs.** Neither in commits nor PR descriptions.
  - Flag as critical any URLs matching the following rules:
    - direct links to icm portal
    - *.windows.net, *.visualstudio.com, *.azure.com;
      - exceptions: links to sdp-pipelines repo are allowed
- **Do not leak internal information for Red Hat or Microsoft systems.** Neither in commits nor PR descriptions.
  - Discussions of internal Microsoft systems (e.g. dsts or ev2) must be flagged for review (critical priority).
  - Discussions of the working of compliance policies, security scans of either RH or MSFT must be flagged for review (critical priority).
  - Flag referencing ICM incident IDs as to be avoided (medium priority).
- When removing unwanted information, require corrections to replace existing commits. Just adding new commits to PRs is insufficient, as don't want to retain the information in commit history.
