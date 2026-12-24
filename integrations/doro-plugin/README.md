# `doro` Universal Agent Plugin (Agent Plugins 1.1.0)

Portable plugin bundle following the [Agent Plugins 1.1.0](https://agent-plugins.org/) specification, packaging `doro mcp` (`run_code`) together with the progressive-disclosure `doro-code-mode` skill.

## Contents

- `plugin.json` — standard Agent Plugins 1.1.0 manifest (`https://agent-plugins.org/schemas/1.1.0/plugin.schema.json`)
- `mcp.json` — standard Agent Plugins 1.1.0 MCP server definition (`https://agent-plugins.org/schemas/1.1.0/mcp.schema.json`) launching `doro mcp --preset coding`
- `skills/doro-code-mode/SKILL.md` — progressive-disclosure guide covering capability discovery (`help()`, `dir()`, `require.available()`), evaluation rules/pitfalls, `--preset coding` idioms, and session/archive lifecycle
- `mcp_config.json` & `rules/AGENTS.md` — Antigravity compatibility layer (eager-loaded `run_code` fallback when `enable-agent-plugins-spec` is off, plus a concise routing rule)

## Install

1. Ensure the `doro` binary is on your `PATH` (or set `"command"` to its absolute path in `mcp.json` / `mcp_config.json`).
2. Install this directory into your Agent Plugins 1.1-compatible client, or copy it to Antigravity's plugins folder:
   - **macOS / Linux (Antigravity)**: `~/.gemini/config/plugins/doro/`
   - **Windows (Antigravity)**: `%USERPROFILE%\.gemini\config\plugins\doro\`
3. If you previously added a standalone `"doro"` server in your client's global MCP config, remove that duplicate entry so the plugin owns its lifecycle cleanly.

## Customize

- Add `"--workdir", "/path/to/code"` (or `"--config", "/path/to/doro.mcp.json"`) to `args` to pin default workspace directories or guardrails.
- When running a `-tags debug` development build, add `"env": { "DORO_DEBUG_LOG": "/path/to/doro-debug" }` to record JSONL execution telemetry for feedback and tuning.
