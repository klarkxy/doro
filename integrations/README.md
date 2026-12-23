# `doro` Harness Integration Templates

`doro mcp` works with any MCP-compatible Agent Harness. Use either inline CLI flags or a minimal JSON config file (`doro mcp --config doro.json`, see [`doro.mcp.example.json`](./doro.mcp.example.json)).

For best results, install the universal Skill [`doro-code-mode/SKILL.md`](./doro-code-mode/SKILL.md) alongside the MCP server so the model knows when to use `run_code`, how to use `session: "new"` in parallel swarms, and how to handle two-beat `session_archived` wake-ups.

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

Add to your Antigravity MCP configuration:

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
