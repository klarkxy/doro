# Upgrading to doro mode

The Skill ID changes from `doro-code-mode` to `doro-mode`. The CLI and plugin
are still `doro`. Keep your MCP server key `mode` and tool `run_code`.

> **Host capability (`HostCaps`), Node-first FS (`#435`/`#436`), approval & archive scope upgrade**: Launch arguments and
> MCP config files now use `--cap` / `"host_caps"` (`--cap fs,exec` for dev
> filesystem + command execution + background processes with implicit `env`, or
> `--cap fs:read` for read-only filesystem inspection; legacy
> `--preset` and `"presets"` flags are removed with exit code `2` and migration
> errors — see [CLI.md](../CLI.md)). The default filesystem API is standard
> `node:fs/promises` + `node:path`, paired with optional `doro/edit` (`--cap fs`),
> `doro/grep` (`--cap fs:read`+), and `await session.diff(path)` / `await session.undo(path)`.
> Existing scripts that still call legacy `fs.read`/`fs.write`/`fs.diff` can opt into
> `--compat-legacy-fs` (or `"compat_legacy_fs": true`) while migrating — see
> [docs/upgrade-and-rollback.md](../docs/upgrade-and-rollback.md) and
> [docs/node-npm-compatibility.md](../docs/node-npm-compatibility.md).
> Optional `"approval"` (`yolo`, `mutating`, `all`, `readonly`), `"extra_secret_env_vars"`,
> and npm lockfile/registry options are supported in explicit MCP config files and strictly
> rejected in workspace `.doro.json`. `run_code` attaches bounded `receipts`, compact
> `diff_summary` (drill down via `await session.diff(path)`), and Beat-1 `reconcile` notices
> on archive wake-up. Physical cold archive scopes incorporate a canonical capability and
> resource boundary fingerprint (workspaces, `host_caps`, `confine_workdir`,
> guardrails, `modules_dir`, npm lockfile/registry identity, and downstream MCP targets);
> sessions archived under legacy un-fingerprinted scopes do not auto-fallback, and different
> capability configs no longer collide.

## Choose Read-Only vs Dev Profile

- **Read-only (`--cap fs:read --confine-workdir --approval readonly` / [`doro.mcp.readonly.example.json`](./doro.mcp.readonly.example.json))**: exposes read-only `node:fs` / `node:fs/promises`, `doro/grep`, `node:path`, and `process.cwd()`; zero writes or subprocesses.
- **Dev (`--cap fs,exec` / [`doro.mcp.example.json`](./doro.mcp.example.json))**: adds writable `node:fs` / `node:fs/promises`, `doro/edit`, `session.diff()` / `session.undo()`, `exec.run`, background dev-server controls (`exec.start`/`status`/`logs`/`waitReady`/`waitExit`/`stop`/`restart`/`list`), `$`, `node:child_process`, and `process.env`. (`PathGuard` is an in-process guardrail, not an OS sandbox.)
- Validate before reloading with `doro doctor --mcp-config <path>` and `doro mcp --config <path> --show-config` (offline, zero unauthorized commands launched).

## Upgrade one installation

1. Locate **all** active Skill roots and plugins, including project overrides.
   Before upgrading, back up the **entire** installed Skill directory or plugin
   bundle, including unmodified files, plus global and project rules and the
   host's MCP registrations (including launch arguments and overrides). Keep the
   backup outside all discovery roots. Keep one provider for
   this workspace, either the standalone Skill or the plugin.
2. **Standalone** — rename the installed `doro-code-mode/` directory to
   `doro-mode/` in the same root, for example `~/.agents/skills/doro-mode/`.
   Replace its `SKILL.md` with the [new copy](./doro-mode/SKILL.md). If both
   directories already exist, compare them first and move the old one out
   of discovery. Reapply local edits without changing `name: doro-mode`.
3. **Plugin** — update the existing `doro` plugin through the host. For a
   manual copy, move the old bundle out of discovery and install the
   [whole new bundle](./doro-plugin/README.md) at its original path. Overlaying
   directories can leave `skills/doro-code-mode/` active alongside
   `skills/doro-mode/`. Merge back your custom rules and MCP overrides.
4. In global and project `AGENTS.md` files, nested rules and any explicit
   Skill lists, change only the old references. Update `doro Code Mode` to
   `doro mode`, `$doro-code-mode` to `$doro-mode` and paths ending in
   `doro-code-mode/SKILL.md` to the **actual path** of the retained provider.
   When switching providers, update the entire path, including the discovery
   root and the plugin's `skills/` prefix. Keep unrelated rules,
   permissions and general `code-mode` keywords. Review the diff against
   your backup before reloading the host.

## Check a clean install or upgrade

In a fresh host conversation, verify that the Skill inventory has exactly
one active `doro-mode`, no `doro-code-mode`, and that opening it resolves
to the new file. Confirm that global and project instructions still apply.
Check the tool list for a single `run_code` from the intended server. Send
these two argument objects separately, on the same connection in a fresh
named window (pick another name if already in use).

```jsonl
{"session":"mode-check","code":"const subtotal = 6 * 7;"}
{"session":"mode-check","code":"subtotal + 1"}
```

Both receipts should be `completed` with the same `session_id` and
`vm_generation`. Expect `has_result: false`, then `has_result: true` and
`result: 43`. An archive notice (`session_archived`) means the code did not run
(check `reconcile` and `notice` before deciding whether to restore bindings). Use
a fresh name for this check.

## Disable or Roll Back Cleanly (Codex & Antigravity)

- **Disable without deleting**:
  - **Codex CLI**: set `enabled = false` under `[mcp_servers.doro]` in `~/.codex/config.toml` and verify via `codex mcp list --json` that no alias duplicates remain (`codex mcp remove <alias>`).
  - **Antigravity**: run `agy plugin disable doro` and verify `enabled: false` in `agy plugin list --json` plus zero duplicate standalone `"doro"` entries in `agy mcp list`.
- **Full rollback**:
  1. Move the new Skill or plugin bundle completely outside all discovery roots (never leave old and new bundles side by side).
  2. Restore your complete pre-upgrade backup (Skill or plugin bundle, rules, and MCP registration) at its exact original path.
  3. Reload the host, verify there are no duplicate MCP servers (`codex mcp list --json` or `agy plugin list --json` + `agy mcp list`), and confirm the previous Skill and single `run_code` tool are discoverable again.

## Host comparison for [#151](https://github.com/klarkxy/doro/issues/151)

Run matched trials of the old and new names in separate fresh conversations
**before** asking the model to load a Skill or call a tool. Hold the host,
model and settings, task wording, workspace, permissions, server binary,
tool description and routing instructions fixed apart from the name and
path substitutions. Use the same Skill body and description for both arms
to isolate naming. Avoid mentioning doro in the task.

Record the installation type and arm, whether the Skill actually loaded,
whether `run_code` was visible and whether the model chose it unprompted
on its first tool choice. Record missing observations as unknown. Report
the first-choice count over all observable trials per arm, plus the count
among tool-visible trials, and list missing observations separately.
Keep trial results in #151 and prefix related issue titles with `[doro mode]`.
The offline protocol check below verifies
tool availability and reuse independently of model selection.

```sh
go test -count=1 -run '^TestIntegrationsPluginBundleConsistency$' .
go test -count=1 -run '^TestDoroModeInstallTemplates$' ./verify
```
