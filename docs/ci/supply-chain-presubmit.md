# Supply-Chain Presubmit

`make verify-supply-chain` (the first step of `make verify`, run by the
`ci/prow/verify` presubmit on every PR) blocks agent and editor configuration
that has not been reviewed. It is an interim control: the long-term
replacement is platform-provided enforcement that lives outside this
repository. When that exists, this check should be deleted rather than
brought up to meet it.

The check is implemented in `hack/verify-supply-chain/verify-supply-chain.sh`.
It decides everything from the git index — paths and modes from
`git ls-files --stage` — and never reads file contents. It is
**default-deny**: anything in a configuration location that is not on the
allowlist in the script fails, regardless of what the file contains.

## What it enforces

| Rule | Matches | Remediation |
|---|---|---|
| `unlisted-config` | Any file in a configuration location whose exact path is not in the allowlist. Locations: `.claude/`, `.copilot/`, `.cursor/`, `.vscode/` segments at any depth, plus `.github/agents/`, `.github/skills/`, `.github/instructions/`. | Remove the file — agent and editor configuration belongs in your local working copy. If it genuinely belongs in the repository (a new shared skill), say so in the PR, confirm it cannot execute anything by itself, have a second person read it in full, and add its exact path to `ALLOWED_PATHS` in the same PR. |
| `config-not-a-file` | A symlink or submodule in (or shadowing) a configuration location, including the location's directory itself and its ancestors. | Replace the alias with a real file or move the content; do not resolve it to find out what it points at. |
| `agent-settings` | `mcp.json` or `.mcp.json` by basename at any path. | Remove it from the commit; it belongs in your local working copy only. |
| `editor-config` | Any `*.code-workspace` at any path. | Remove it from the commit; it belongs in your local working copy only. |
| `stale-allowlist-entry` | An allowlist path that git no longer tracks. | Remove the entry from `ALLOWED_PATHS` in the same PR. |

## If the check fails

The failure is about *where* the file sits, not what it contains: nothing in
this check reads or parses the file, and no finding means malware. If the
file is not yours and the author cannot account for it, do not open or run
it — agent and editor configuration can execute when an agent or editor
loads the repository, which is how a known supply-chain attack worked.
Report it rather than investigating it, and let the security team decide.

## What is deliberately not covered

- File contents. An approved file can contain anything; a `command` key
  anywhere outside a configuration location reaches review unflagged.
- Agent instruction prose: `AGENTS.md`, `CLAUDE.md`, `GEMINI.md` and
  `.github/copilot-instructions.md` at any path (this repository tracks
  ~13, plus more in `vendor/`). These are a prompt-injection surface, not an
  execution one, and they are first-class project documents that maintainers
  edit routinely. The check covers *discovery surfaces* — locations where a
  new committed file is the exception and agents load what they find — and
  gating heavily-edited prose would add allowlist noise without verifying
  anything (an entry records a path, not prose). Reviewer guidance, not this
  gate, covers prose an agent reads and follows.
- Most of `.github/` (CI configuration), `Makefile`, `pipeline.yaml`,
  `Dockerfile` — these are covered by human review guidance, not this check.
- Approving a file is an assertion, not a proof: an allowlist entry records
  that someone read and accepted that file, and reviewer routing for changes
  to these paths is handled by OWNERS files, not by this check.

Because the check lives in the repository it guards, a PR that edits
`hack/verify-supply-chain/`, its `Makefile` wiring, or its allowlist is
reviewing its own gate — read those diffs line by line. See the
"Security self-check" bullet in `CONTRIBUTING.md`.
