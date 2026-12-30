# Quickstart: MCP (`doro mcp`)

`doro mcp` exposes a single persistent JavaScript workbench tool — **`run_code`** — over MCP stdio to any compatible Agent Harness (Claude Code, Codex CLI, Cursor, Antigravity, etc.). It never reads model credentials and starts with **zero host capabilities** by default.

## 1. Launch with Explicit Capabilities

```sh
# Read-only workspace inspection (strictly confined, zero writes/subprocesses)
doro mcp --cap fs:read --workdir . --confine-workdir --approval readonly

# Full local dev profile (Node fs, doro/edit, doro/grep, exec/$, process.env)
doro mcp --cap fs,exec --workdir . --confine-workdir

# With offline npm lockfile replay (zero network)
doro mcp --cap fs:read --workdir . --npm-lockfile ./doro-lock.json --npm-offline
```

Or use a config file (`integrations/doro.mcp.example.json` / `integrations/doro.mcp.readonly.example.json`):

```sh
doro doctor --mcp-config integrations/doro.mcp.example.json
doro mcp --config integrations/doro.mcp.example.json --show-config
doro mcp --config integrations/doro.mcp.example.json
```

## 2. Two-Turn Node-First Workflow via `run_code`

Turn 1 — use standard `node:fs/promises` + `node:path` (or `doro/grep` / `doro/edit`) in a named window:

```json
{
  "session": "repo-check",
  "code": "import fs from 'node:fs/promises';\nimport path from 'node:path';\nconst raw = await fs.readFile(path.join('.', 'go.mod'), 'utf8');\nconst lines = raw.split(/\\r?\\n/).filter(Boolean);\nreturn { lineCount: lines.length, moduleLine: lines[0] };"
}
```

Turn 2 — reuse `lines` without re-reading disk, or inspect diffs after an edit via `session.diff()`:

```json
{
  "session": "repo-check",
  "code": "lines.filter(l => l.startsWith('go '))"
}
```

## 3. Installing & Importing npm Packages (Optional)

When npm acquisition is enabled, install once per window and import normally (approving `npm.install` never grants `fs`/`exec`/`env`):

```js
await npm.install("zod@3.25.76");
import { z } from "zod";
z.object({ ok: z.boolean() }).parse({ ok: true });
```

## 4. Safety & Rollback Reminders

- **`PathGuard` is not an OS sandbox**: enabling `--cap exec` (even with `fs:read,exec`) allows launched subprocesses to access files/network under OS user permissions.
- **Cold archive wake-up**: if a named window was archived while idle, the first `run_code` call returns `status: "session_archived"` without executing code; resend on the next turn (re-run top-level `import` for `live_import_binding` entries).
- **Legacy scripts**: pass `--compat-legacy-fs` (or `"compat_legacy_fs": true`) to restore legacy `fs.read`/`fs.write`/`fs.diff` globals while migrating. See [Upgrade and Rollback](upgrade-and-rollback.md).
