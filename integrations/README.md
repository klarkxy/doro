# `doro` Harness Integration Templates

`doro mcp` works with any MCP-compatible Agent Harness. Use the portable **Agent Plugins 1.1.0** bundle ([`doro-plugin/`](./doro-plugin/README.md)), inline CLI flags, or a minimal JSON config file (`doro mcp --config doro.json`, see [`doro.mcp.example.json`](./doro.mcp.example.json)).

For standalone MCP setups (without a plugin loader), install the universal Skill [`doro-code-mode/SKILL.md`](./doro-code-mode/SKILL.md) alongside the MCP server so the model knows how to discover mounted capabilities (`help()`, `require.available()`), avoid common evaluation pitfalls, use `session: "new"` in parallel swarms, and handle two-beat `session_archived` wake-ups.

---

## 0. Universal Agent Plugin (Agent Plugins 1.1.0 — Recommended)

[`integrations/doro-plugin/`](./doro-plugin/README.md) is a portable [Agent Plugins 1.1.0](https://agent-plugins.org/) package containing:
- `plugin.json` (`1.1.0/plugin.schema.json`) & `mcp.json` (`1.1.0/mcp.schema.json`)
- `skills/doro-code-mode/SKILL.md` (progressive-disclosure skill)
- `mcp_config.json` & `rules/AGENTS.md` (Antigravity compatibility & concise routing rule)

Install `integrations/doro-plugin/` directly in any Agent Plugins 1.1-compatible client (or copy it to `~/.gemini/config/plugins/doro/` on Antigravity).

---

## 1. Claude Code

Add [`.mcp.json`](./.mcp.json) to your project root (or register via CLI):

```bash
claude mcp add doro -- doro mcp --preset coding --workdir .
```

Or using a config file:

```json
{
  "mcpServers": {
    "doro": {
      "command": "doro",
      "args": ["mcp", "--config", "/path/to/doro.mcp.json"]
    }
  }
}
```

## 2. Cursor

Add to `.cursor/mcp.json` (project) or `~/.cursor/mcp.json` (global):

```json
{
  "mcpServers": {
    "doro": {
      "command": "doro",
      "args": ["mcp", "--preset", "coding", "--workdir", "${workspaceFolder}"]
    }
  }
}
```

## 3. Codex CLI

Add to `~/.codex/config.toml`:

```toml
[mcp_servers.doro]
command = "doro"
args = ["mcp", "--preset", "coding"]
```

## 4. Antigravity

### Option A: Universal Agent Plugin (Recommended)

Copy [`integrations/doro-plugin/`](./doro-plugin/README.md) to `~/.gemini/config/plugins/doro/` (`%USERPROFILE%\.gemini\config\plugins\doro\` on Windows), and remove any duplicate standalone `"doro"` entry from `~/.gemini/config/mcp_config.json`. This bundles:
- `plugin.json` & `mcp.json` (Agent Plugins 1.1.0 standard, server key `mode`, tool `run_code`) plus `mcp_config.json` (eager-loaded `run_code` fallback for Antigravity installations with the Agent Plugins spec flag off)
- `rules/AGENTS.md` (concise routing rule so Antigravity reaches for `doro` when scripting/filtering beats chaining tools)
- `skills/doro-code-mode/SKILL.md` (progressive-disclosure usage, exploration, and session lifecycle guide)

> Tip: add `"--workdir", "/path/to/code"` to `args` (or set `workdirs` in `~/.doro/config.json`) if your host spawns plugin MCP servers from `$HOME` rather than your project directory.

### Option B: Standalone MCP + Skill

Add to your Antigravity MCP configuration (`~/.gemini/config/mcp_config.json`):

```json
{
  "mcpServers": {
    "doro": {
      "command": "doro",
      "args": ["mcp", "--config", "/path/to/doro.mcp.json"]
    }
  }
}
```

Copy `integrations/doro-code-mode/SKILL.md` to your skills directory (e.g. `~/.agents/skills/doro-code-mode/SKILL.md`).

## 5. DSH (DeepSeek Harness)

Configure `doro` as a stdio MCP server in your DSH MCP settings:

```json
{
  "mcpServers": {
    "doro": {
      "command": "doro",
      "args": ["mcp", "--preset", "coding", "--max-hot-vms", "64", "--idle-ttl", "30m"]
    }
  }
}
```

---

## Common CLI Flags (`doro mcp`)

- `--config <path>`: load `presets`, `workdirs`, `confine_workdir`, `guardrails`, `modules_dir`, `mcp_servers`, hot VM pool, archive, and egress budget settings from JSON (explicit CLI flags override config values).
- `--preset coding`: mount `fs`, `exec`, and `coding` modules (zero modules mounted by default).
- `--workdir <dir>` (repeatable) & `--confine-workdir`: configure one or more workspace directories.
- `--max-hot-vms <n>`: max live Hot VMs (default `64`, `0` = unlimited).
- `--idle-ttl <dur>`: idle demotion TTL (default `30m`, `0` = disabled).
- `--archive-dir <dir>` / `--no-archive` / `--archive-retention <dur>`: cold session archive persistence (default `~/.doro/sessions`, 7-day retention).
- `--timeout <dur>`: default per-call soft-interrupt timeout (default `120s`, `0` = unlimited; overridable per call via `timeout_ms`).
