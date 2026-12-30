# `doro` Universal Agent Plugin (Agent Plugins 1.1.0)

Portable plugin bundle following the [Agent Plugins 1.1.0](https://agent-plugins.org/) specification, packaging `doro mcp` (`run_code`) together with the [doro mode Skill](./skills/doro-mode/SKILL.md).

## Contents

- `plugin.json` — standard Agent Plugins 1.1.0 manifest (`https://agent-plugins.org/schemas/1.1.0/plugin.schema.json`)
- `mcp.json` — standard Agent Plugins 1.1.0 MCP server definition (`https://agent-plugins.org/schemas/1.1.0/mcp.schema.json`) launching `doro mcp --cap fs,exec` (dev profile)
- `skills/doro-mode/SKILL.md` — progressive-disclosure guide covering capability discovery (`help()`, `dir()`, `require.available()`), evaluation rules/pitfalls, read-only (`--cap fs:read`) vs dev (`--cap fs,exec`) idioms, `session.diff()`, `exec.start`/`waitReady`/`logs`/`stop`, structured `receipts` / `diff_summary`, and session/archive reconciliation
- `mcp_config.json` & `rules/AGENTS.md` — Antigravity compatibility configuration and a concise routing rule. The validator reports that `mcp_config.json` is the fallback when the Agent Plugins spec flag is off. It requests `tools.run_code.eager: true`. Actual loading needs a live client check.

## Capability Profiles (Read-Only vs Dev)

- **Dev profile (default in `mcp.json` / `mcp_config.json`)**: `doro mcp --cap fs,exec --max-hot-vms 64 --idle-ttl 30m`
  - Mounts full `fs` (`read`, `write`, `edit`, `remove`, `list`, `grep`, `glob`, `stat`, `diff`), `workspace`, `exec` (`exec.run` plus background process controls `exec.start`/`status`/`logs`/`waitReady`/`waitExit`/`stop`/`restart`/`list`), `$`, and `process` (`exec` implies `env`).
  - `run_code` attaches bounded `receipts` and compact `diff_summary` whenever actions/mutations occur (use `await session.diff(path)` inside `run_code` for bounded unified diffs).
- **Read-only inspection profile**: switch `"args"` in both `mcp.json` and `mcp_config.json` to `["mcp", "--cap", "fs:read", "--confine-workdir", "--approval", "readonly"]` (or pass `"--config", "/path/to/doro.mcp.readonly.example.json"`).
  - Mounts only read-only `fs` (`read`, `list`, `grep`, `glob`, `stat`, `diff`) and `workspace` (`cd`, `pwd`) with zero write/exec/env capabilities.
- **Unattended approval guard**: passing `"--approval", "mutating"` or `"--approval", "all"` to `doro mcp` fails closed with structured `status: "approval_required"` (`ErrNoChannel`) and `0` side effects on any prompted action because `doro mcp` has no interactive human approval channel.

## Install, Upgrade, Disable & Rollback

1. Ensure the `doro` binary is on your `PATH` (or set `"command"` to its absolute path in both `mcp.json` and `mcp_config.json`). Run `doro doctor --mcp-config <path>` (or `doro doctor --cap fs,exec`) to verify offline config, approval, archive scope, and stdio handshake parity without executing external commands.
2. **Install**: install this directory into your Agent Plugins 1.1-compatible client, or copy it to Antigravity's plugins folder:
   - **macOS / Linux (Antigravity)**: `~/.gemini/config/plugins/doro/`
   - **Windows (Antigravity)**: `%USERPROFILE%\.gemini\config\plugins\doro\`
   - **Antigravity CLI**: from the repository root, run `agy plugin install ./integrations/doro-plugin`.
3. **Avoid duplicate registrations**: keep ONE provider per workspace. If you previously added a standalone `"doro"` entry in `~/.gemini/config/mcp_config.json` (check `agy mcp list`), remove it so only the plugin's `mode` server runs and owns session archives cleanly.
4. **Pin your workspace root (recommended)**: if your host launches plugin MCP servers from `$HOME` or the plugin directory instead of your workspace root, add `"--workdir", "/path/to/code"` (or `"--config", "/path/to/doro.mcp.json"`) to `args`, or set `workdirs` in `~/.doro/config.json`.
5. **Upgrade**: back up the existing plugin directory **outside** all plugin/skill discovery roots first, then replace the bundle as a unit (do not overlay directories, which can leave stale skills). Reapply custom args/rules and verify `agy plugin list --json` shows `enabled: true` and a single `doro-mode` skill.
6. **Disable**: disable via the host (`agy plugin disable doro`, then verify `enabled: false` in `agy plugin list --json`) instead of leaving partial files behind; re-enable with `agy plugin enable doro`.
7. **Rollback**: move the updated plugin directory outside all discovery roots, restore the complete backed-up bundle at its original path, reload the host, and verify with `agy plugin list --json` and `agy mcp list`. See `integrations/MIGRATION.md` and `integrations/HOSTS.md` in the repository.

## Customize & Versioning

- **Debug telemetry**: when running a `-tags debug` development build, add `"env": { "DORO_DEBUG_LOG": "/path/to/doro-debug" }` to record JSONL execution telemetry for feedback and tuning.
- **Versioning**: `plugin.json`'s `version` tracks the `doro` CLI release minor/major line (currently `0.1.0`).
