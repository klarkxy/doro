# `doro` Universal Agent Plugin (Agent Plugins 1.1.0)

Portable plugin bundle following the [Agent Plugins 1.1.0](https://agent-plugins.org/) specification, packaging `doro mcp` (`run_code`) together with the [doro mode Skill](./skills/doro-mode/SKILL.md).

## Contents

- `plugin.json` — standard Agent Plugins 1.1.0 manifest (`https://agent-plugins.org/schemas/1.1.0/plugin.schema.json`)
- `mcp.json` — standard Agent Plugins 1.1.0 MCP server definition (`https://agent-plugins.org/schemas/1.1.0/mcp.schema.json`) launching `doro mcp --cap fs,exec`
- `skills/doro-mode/SKILL.md` — progressive-disclosure guide covering capability discovery (`help()`, `dir()`, `require.available()`), evaluation rules/pitfalls, `--cap fs,exec` / `--cap fs:read` idioms, and session/archive lifecycle
- `mcp_config.json` & `rules/AGENTS.md` — Antigravity compatibility configuration and a concise routing rule. The validator reports that `mcp_config.json` is the fallback when the Agent Plugins spec flag is off. It requests `tools.run_code.eager: true`. Actual loading needs a live client check.

## Install

1. Ensure the `doro` binary is on your `PATH` (or set `"command"` to its absolute path in `mcp.json` / `mcp_config.json`).
2. Install this directory into your Agent Plugins 1.1-compatible client, or copy it to Antigravity's plugins folder:
   - **macOS / Linux (Antigravity)**: `~/.gemini/config/plugins/doro/`
   - **Windows (Antigravity)**: `%USERPROFILE%\.gemini\config\plugins\doro\`
3. **Pin your workspace root (recommended)**: if your host launches plugin MCP servers from `$HOME` or the plugin directory instead of your workspace root, add `"--workdir", "/path/to/code"` (or `"--config", "/path/to/doro.mcp.json"`) to `args`, or set `workdirs` in `~/.doro/config.json`. This keeps relative `fs.*` paths and archived session namespaces stable across restarts.
4. If you previously added a standalone `"doro"` server in your client's global MCP config, remove that duplicate entry so only the plugin's `mode` server runs and owns session archives cleanly.

From the repository root, Antigravity CLI also accepts `agy plugin install ./integrations/doro-plugin`. Back up an existing installation first. Reinstalling replaces local files and can preserve a disabled state. Check `enabled` in `agy plugin list --json` even when the Skill, rule and `mode` appear. Use `agy mcp list` to check for a duplicate standalone registration.

For upgrades, replace the bundle as a unit to avoid leaving stale skills.
Keep a backup outside the plugin search path, merge back any local settings
and rules, and update explicit Skill references to `doro-mode` in global
and project `AGENTS.md` files. See `integrations/MIGRATION.md` in the repository.

## Customize & Versioning

- **Debug telemetry**: when running a `-tags debug` development build, add `"env": { "DORO_DEBUG_LOG": "/path/to/doro-debug" }` to record JSONL execution telemetry for feedback and tuning.
- **Versioning**: `plugin.json`'s `version` tracks the `doro` CLI release minor/major line (currently `0.1.0`).
