# `doro` Harness Integration Templates

`doro mcp` works with any MCP-compatible Agent Harness. Use the portable **Agent Plugins 1.1.0** bundle ([`doro-plugin/`](./doro-plugin/README.md)), inline CLI flags, or a minimal JSON config file (`doro mcp --config doro.json`, see [`doro.mcp.example.json`](./doro.mcp.example.json)).

For standalone MCP setups (without a plugin loader), install the universal doro mode Skill [`doro-mode/SKILL.md`](./doro-mode/SKILL.md) alongside the MCP server so the model knows how to discover mounted capabilities (`help()`, `require.available()`), avoid common evaluation pitfalls, use `session: "new"` in parallel swarms, and handle two-beat `session_archived` wake-ups.

---

Upgrading an existing installation? Follow the [doro mode migration checklist](./MIGRATION.md) to preserve custom rules and verify that only one copy loads.

For [offline Codex and Antigravity checks](./HOSTS.md), compare registration, enabled tools and a two-turn call before investigating model choice.

## 0. Universal Agent Plugin (Agent Plugins 1.1.0 — Recommended)

[`integrations/doro-plugin/`](./doro-plugin/README.md) is a portable [Agent Plugins 1.1.0](https://agent-plugins.org/) package containing:
- `plugin.json` (`1.1.0/plugin.schema.json`) & `mcp.json` (`1.1.0/mcp.schema.json`)
- `skills/doro-mode/SKILL.md` (progressive-disclosure skill)
- `mcp_config.json` & `rules/AGENTS.md` (Antigravity compatibility & concise routing rule)

Install `integrations/doro-plugin/` directly in any Agent Plugins 1.1-compatible client (or copy it to `~/.gemini/config/plugins/doro/` on Antigravity).

---

## 1. Claude Code

Add [`.mcp.json`](./.mcp.json) to your project root (or register via CLI):

```bash
claude mcp add doro -- doro mcp --cap fs,exec --workdir .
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
      "args": ["mcp", "--cap", "fs,exec", "--workdir", "${workspaceFolder}"]
    }
  }
}
```

## 3. Codex CLI

Install the [Skill](./doro-mode/SKILL.md) once, for example at `$CODEX_HOME/skills/doro-mode/SKILL.md`.
Check `codex mcp list --json` for duplicate registrations. A connected server can still have `run_code` filtered by `disabled_tools`.

Add to `~/.codex/config.toml`:

```toml
[mcp_servers.doro]
command = "doro"
args = ["mcp", "--cap", "fs,exec"]
```

## 4. Antigravity

### Option A: Universal Agent Plugin (Recommended)

Copy [`integrations/doro-plugin/`](./doro-plugin/README.md) to `~/.gemini/config/plugins/doro/` (`%USERPROFILE%\.gemini\config\plugins\doro\` on Windows), and remove any duplicate standalone `"doro"` entry from `~/.gemini/config/mcp_config.json`. This bundles:
- `plugin.json` & `mcp.json` (Agent Plugins 1.1.0 standard, server key `mode`, tool `run_code`) plus `mcp_config.json` (eager-loaded `run_code` fallback for Antigravity installations with the Agent Plugins spec flag off)
- `rules/AGENTS.md` (concise routing rule so Antigravity reaches for `doro` when scripting/filtering beats chaining tools)
- `skills/doro-mode/SKILL.md` (progressive-disclosure usage, exploration, and session lifecycle guide)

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

Copy `integrations/doro-mode/SKILL.md` to your skills directory (e.g. `~/.agents/skills/doro-mode/SKILL.md`).

## 5. DSH (DeepSeek Harness)

Configure `doro` as a stdio MCP server in your DSH MCP settings:

```json
{
  "mcpServers": {
    "doro": {
      "command": "doro",
      "args": ["mcp", "--cap", "fs,exec", "--max-hot-vms", "64", "--idle-ttl", "30m"]
    }
  }
}
```

---

## Common CLI Flags (`doro mcp`)

- `--config <path>`: load `host_caps`, `workdirs`, `confine_workdir`, `guardrails`, `modules_dir`, `mcp_servers`, hot VM pool, archive, and egress budget settings from JSON (explicit CLI flags override config values).
- `--cap fs:read` mounts read-only `fs` (`read`, `list`, `grep`, `glob`, `stat`) and `workspace` (`cd`, `pwd`) along with global shortcuts `fs`, `glob`, `cd`, `pwd`. Use `help(require("fs").grep)` to check search options.
- `--cap fs,exec` mounts full `fs` (including `write`, `edit`, `remove`), `workspace`, `exec`, `$`, and `process` (`exec` automatically implies `env`). Other canonical combinations (`none`, `env`, `exec`, `fs:read,env`, `fs:read,exec`, `fs`, `fs,env`) are supported via repeatable or comma-separated `--cap` flags. No host capability is mounted by default. (`PathGuard` is not an OS sandbox; whenever `exec` is enabled — including `fs:read,exec` — the window is not read-only.)
- `--workdir <dir>` (repeatable) & `--confine-workdir`: configure one or more workspace directories.
- `--max-summary-bytes <n>` limits the startup task index in each of the tool description and server instructions (64–16384 UTF-8 bytes, default 1024). The flag overrides `max_summary_bytes` in the MCP config. Use `help.search(query)` for the live catalog. Restart the server and refresh the client's tool list to update the index.
- `--max-hot-vms <n>`: max live Hot VMs (default `64`, `0` = unlimited).
- `--idle-ttl <dur>`: idle demotion TTL (default `30m`, `0` = disabled).
- `--archive-dir <dir>` / `--no-archive` / `--archive-retention <dur>`: cold session archive persistence (default `~/.doro/sessions`, 7-day retention).
- `--timeout <dur>`: default per-call soft-interrupt timeout (default `120s`, `0` = unlimited; overridable per call via `timeout_ms`).

## Read once and inspect later

Start `doro mcp --cap fs:read --workdir . --confine-workdir` in a workspace with an `events.jsonl` file containing one record such as `{"id":1,"score":4}` per line. Send the following code to `run_code` with `session: "new"`. Only the count, score sum and two IDs leave the window.

```js results-summary
const rows = await (async () => {
  const page = await require("fs").read("events.jsonl")
  if (page.truncated) throw Error("Partial input. Retry smaller line ranges.")
  return page.content.split(/\r?\n/).filter(Boolean).map(line => JSON.parse(line))
})()
return {
  count: rows.length,
  sum: rows.reduce((total, row) => total + row.score, 0),
  sample: rows.slice(0, 2).map(row => row.id)
}
```

If the first turn succeeded, reuse the returned `session_id` for a second `run_code` call. This reads the saved array even if the file is no longer available.

```js results-slice
rows.slice(500, 503).map(({ id, score }) => ({ id, score }))
```

Here `_1` holds the summary if this was turn 1. The name `rows` holds the data. If you returned the array itself and received `truncated: true`, use the reference in `notice` in the same live VM. Never parse a sample as complete input. A client may also store an intact MCP reply in a file.

For clients with smaller inline displays, try `--max-result-bytes 8192 --max-log-bytes 4096` or set `max_result_bytes` and `max_log_bytes` in that server's JSON config. The defaults are 65536 bytes for the result and 32768 bytes each for foreground and background logs. Allow space for the rest of the MCP message. See [window lifetime, safe batching and measured sizes](large-results.md).

## Working with named sessions

Reuse the returned `session` or `session_id` to keep a window's directory and explicit environment changes. Use `session: "new"` for independent workers. A reset clears JS values and retains logical history. If a call returns `session_archived`, its code did not run. Read the notice and decide whether to restore selected JSON data or initialize again. Never replay a write automatically.

Check `(await fs.read(path)).truncated` before parsing a whole file. A separate MCP response limit controls the preview sent to the caller. Keep large data in the live window and return small summaries. See [MCP diagnostics](../CLI.md#mcp-窗口与诊断) for timing fields and log privacy.

### Run the receipt examples

Run the [receipt handler](./doro-mode/SKILL.md#read-the-full-mcp-receipt) and
[named-window examples](./doro-mode/SKILL.md#live-values-and-history) from the
repository root with Go and cached dependencies. The test builds a local
binary, calls `run_code` over MCP stdio and restarts the server with an
isolated temporary archive. No model or host installation is needed.

```sh
go test -count=1 -v -run '^TestDoroModeReceipts$' ./verify
```

Each line pairs the caller's decision with its full receipt. For `basket`,
look for `timeout` followed by a successful calculation, then
`session_archived` without a `turn_seq`. The next call continues the logical
turn count in a new VM. Restoring the data and redeclaring the function
produces the same sum, `32`.
