# Upgrade & Rollback Guide (`#435` / `#436` / `#440`)

This guide covers upgrading existing `doro` scripts, MCP/ACP configurations, and workspaces to the Node-first runtime (`node:fs/promises`, `node:path`, `doro/edit`, `doro/grep`, `session.diff()`, `npm.install()`, and interactive ESM `import`), as well as rolling back cleanly via `--compat-legacy-fs` if you have legacy scripts that have not yet migrated.

---

## 1. API Migration Cheat Sheet

| Legacy API (pre-`#428`) | Recommended Node-First Replacement | Notes |
|---|---|---|
| `await fs.read("a.txt")` | `import fs from "node:fs/promises"; await fs.readFile("a.txt", "utf8")` | Calling legacy `fs.read("a.txt")` on Node `fs` throws `TypeError` (`ERR_INVALID_ARG_TYPE`) with a migration hint instead of failing silently. |
| `await fs.write("a.txt", text)` | `await fs.writeFile("a.txt", text, "utf8")` | Preserves BOM/CRLF for text files; checks implicit external drift (`ERR_DORO_CONFLICT`). |
| `await fs.list("dir")` | `await fs.readdir("dir", { withFileTypes: true })` | Honors `PathGuard` sensitive-path filtering. |
| `await fs.stat("a.txt")` | `await fs.stat("a.txt")` | Standard Node `Stats` object (`isFile()`, `isDirectory()`, etc.). |
| `await fs.remove("a.txt")` | `await fs.unlink("a.txt")` or `await fs.rm("dir", { recursive: true, force: true })` | Never follows symlinks during removal. |
| `await fs.edit("a.txt", { target, replacement })` | `import { edit } from "doro/edit"; await edit("a.txt", { target, replacement })` | Separate from `node:fs`; requires `--cap fs`; rejects 0-match & ambiguous edits; supports `dryRun` and atomic multi-hunk `edits`. |
| `await fs.grep("pat", { path })` | `import { grep } from "doro/grep"; await grep("pat", { path })` | Separate from `node:fs`; requires `--cap fs:read`+; honors `.gitignore` and `PathGuard`. |
| `await fs.diff("a.txt")` | `await session.diff("a.txt")` *(TUI / REPL / GUI / MCP)* | Paired with `await session.undo("a.txt")` in TUI, `doro repl`, Desktop GUI, and `doro mcp`. One-shot `doro run` scripts and `doro acp` sessions run without the `session` module (`doro acp` surfaces per-turn `receipts` and `diff` summaries on `run_code` results) — keep `--compat-legacy-fs` for legacy scripts that require `fs.diff()` on those surfaces. |
| `await glob("**/*.ts")` | `import { glob } from "node:fs/promises"` (AsyncIterable) or `import { globby } from "globby"` | Global `glob` shortcut is no longer injected by default (use `--compat-legacy-fs` if needed). |
| `cd("sub")` / `pwd()` | `process.chdir("sub")` / `process.cwd()` (global `cd`/`pwd` sugar kept) | Never calls host `os.Chdir`; strictly per-window and guarded by `PathGuard`. |
| `--preset coding` / `--preset readonly` | `--cap fs,exec` / `--cap fs:read` | Removed with exit code `2` and migration diagnostics (see [CLI.md](../CLI.md)). |

---

## 2. Step-by-Step Upgrade Checklist

1. **Back up active configs, skills, npm lockfiles, and npm cache outside discovery roots** (see [integrations/MIGRATION.md](../integrations/MIGRATION.md) for Codex CLI and Antigravity plugin backups). If you use `--npm-lockfile` / `--npm-offline`, record and copy both the active `doro-lock.json` file and its paired `--npm-cache-dir` directory before modifying or pruning dependencies.
2. **Validate your config offline before restarting**:
   ```sh
   doro doctor --workdir . --cap fs:read
   doro doctor --mcp-config ./doro.mcp.json
   ```
3. **Update scripts and prompts**:
   - Replace `fs.read` / `fs.write` / `fs.list` / `fs.remove` with `node:fs/promises`.
   - Import `edit` from `"doro/edit"` and `grep` from `"doro/grep"` where structured surgical edits or `.gitignore`-aware search are desired.
   - Replace `fs.diff(path)` with `session.diff(path)` in TUI, `doro repl`, Desktop GUI, and `doro mcp`; for one-shot `doro run` or `doro acp` scripts that depend on `fs.diff()`, retain `--compat-legacy-fs` until migrated.
   - Use top-level static `import` (e.g. `import fs from "node:fs/promises"; import path from "node:path";`) or `await import("...")` for ESM/npm packages.
4. **Verify archive boundaries**:
   - Cold archive scopes include a canonical capability and resource boundary fingerprint (`host_caps`, workspaces, `confine_workdir`, guardrails, `modules_dir`, downstream MCP targets, and npm lockfile/registry identity).
   - Sessions archived before an upgrade or under a different capability/lockfile configuration do not silently cross-load; start fresh or inspect with `doro doctor`.
5. **Run offline compatibility verification**:
   ```sh
   DORO_NPMCOMPAT_OFFLINE=1 go test -v -count=1 ./verify/npmcompat/...
   ```

---

## 3. Rollback Procedure (`--compat-legacy-fs`)

If an existing automation script or MCP workflow still calls legacy `fs.read("...")`, `fs.write("...", ...)`, `fs.edit(...)`, `fs.grep(...)`, `fs.list(...)`, `fs.diff(...)`, or global `glob(...)`, you can roll back immediately **without downgrading the `doro` binary**:

### CLI / TUI / `doro run` / `doro -p` / `doro acp`

```sh
doro --compat-legacy-fs --cap fs,exec
doro run --compat-legacy-fs legacy-task.js
doro acp --compat-legacy-fs --cap fs,exec
```

### MCP (`doro mcp`)

Pass `--compat-legacy-fs` on the command line or set `"compat_legacy_fs": true` in your explicit MCP config file:

```json
{
  "host_caps": ["fs", "exec"],
  "compat_legacy_fs": true,
  "confine_workdir": true
}
```

### What `--compat-legacy-fs` Preserves

- Re-enables legacy `fs` (`read`, `write`, `edit`, `grep`, `list`, `glob`, `stat`, `remove`, `diff`) and global `fs` / `glob` shortcuts according to your active `--cap` level (`--cap fs:read` mounts read-only legacy `fs` where writes fail `EROFS`; `--cap none` omits `fs`), backed by the **exact same `PathGuard`, `approval.Engine`, `receipts`, and `filediff.Tracker` safety pipeline**.
- Keeps `node:fs/promises`, `doro/edit`, `doro/grep`, `session.diff()`, `session.undo()`, and all other `nodestdlib` built-ins available in parallel so you can migrate scripts incrementally. *(Note: under `--compat-legacy-fs`, bare `fs` resolves to the legacy native `fs` module and `node:fs` is intentionally not registered; use `node:fs/promises` for Node-standard file calls during migration.)*
- Does **not** relax `HostCaps`, `PathGuard`, `--confine-workdir`, approval modes, or secret scrubbing.

### Full Binary / Plugin Rollback

If you also need to revert an Antigravity plugin, Codex Skill bundle, or offline npm workspace to a prior release:
1. Move the updated bundle/Skill completely outside all discovery roots (never overlay old and new bundles).
2. Restore your backed-up pre-upgrade binary, Skill/plugin bundle, MCP registration, and (if using `--npm-lockfile` / `--npm-offline`) the matching pre-upgrade `doro-lock.json` and `--npm-cache-dir` directory.
3. Verify zero duplicate registrations (`codex mcp list --json` or `agy plugin list --json` + `agy mcp list`), rerun the two-turn sanity check in [integrations/MIGRATION.md](../integrations/MIGRATION.md), and (when rolling back to a release that already supports `--npm-offline` / `--npm-lockfile`) start with `--npm-offline --npm-lockfile <restored-lock> --npm-cache-dir <restored-cache>` and import a locked package to confirm offline replay succeeds.

---

## 4. Phase 1 Window, Archive & `APP` Compatibility / Rollback (`#447`–`#454`)

The Phase 1 continuous-interaction window update (lightweight JS rows, explicit `JS ›` / `问 doro ›` prompts, on-demand trace folding, inline Deep View, and uppercase `APP` UI copy) preserves existing user configs, archives, and extension identifiers without destructive migration.

### What Is Preserved

- **User configuration & unknown fields**: Saving provider/model settings from Desktop onboarding updates `~/.doro/config.json` (or platform `<UserConfigDir>/doro/config.json`) atomically while preserving existing providers, `model_options`, and **all unknown fields**. Corrupted JSON is never silently overwritten without an explicit backup-and-rewrite choice. Workspace `.doro.json` still cannot weaken `PathGuard` or enable `host_caps`, `npm`, or `compat_legacy_fs`.
- **Legacy archives & read-only replay**:
  - Archived records missing explicit source/actor metadata degrade neutrally (`ActorUnknown`) without fabricating speakers or executing code.
  - Reopening an archived Desktop window replays up to the **40** most recent records strictly read-only (`归档快照 · VM 代次 N（只读）`): Deep View cards stay detached from the live VM, historical forms are read-only, and historical approvals render as `历史审批` with zero action buttons. No JS executes, no network requests fire, and no forms or approvals re-submit.
  - Capability/resource-boundary fingerprinting continues to prevent cross-loading archives created under different `--cap`, workspace, or lockfile boundaries.
- **Legacy `APP` / plugin compatibility**: Renaming the user-facing entry to uppercase **`APP`** (`Ctrl+Shift+X`) does **not** rename any persistent ID or path. Desktop keeps:
  - Panel ID: `doro.plugins` (and view prefix `plugin:<id>:<view>`)
  - Persisted state file: `plugins.json` alongside `layout.json` and `workspace.json`
  - Discovery roots: `<workspace>/.doro/plugins` and `<UserConfigDir>/doro/plugins/`
  - Manifest & namespace: `plugin.json` (Agent Plugins 1.1.0 / 1.0.0) and `extensions["io.github.klarkxy.doro"]` (`apiVersion: "doro.desktop/v0.1"`)
  - Sidebar search matches both `APP` and the legacy term `插件`; a single malformed plugin stays isolated without blocking other APPs or the REPL.

### Rolling Back the Desktop Window Update

1. Close all running `doro Desktop.exe` instances (do not delete `layout.json`, `workspace.json`, `plugins.json`, or `~/.doro/config.json`).
2. Launch the previous release's `doro Desktop.exe` from its original directory (portable installations never overwrite another version's folder).
3. Your user config (including unknown fields), saved project index, layout preferences, and `plugins.json` pinned/unloaded state remain intact. If rolling back CLI/TUI scripts that still rely on legacy `fs.*` globals, pass `--compat-legacy-fs` as described in Section 3.

---

## 5. Phase 2 Multi-Agent, Subagent & Cross-Task Approval Notes / Rollback (`#455`–`#457`)

Phase 2 adds opt-in GUI/TUI collaboration capabilities on top of Phase 1 without breaking single-Agent workflows, legacy configs, archives, or MCP/ACP boundaries:

- **Minimal change when unused**: Windows with no invited participants and no `require("subagent")` calls keep identical single-Agent / pure-JS `_` / `_n` semantics (Desktop AI mode adds an opt-in 「邀请参与者」 entry when a model is configured). Note that interactive windows always attach a host-level `WriteGuard` across human turns and Agent turns, so cross-writer stale overwrites to the same file (for example, human JS modifying a file after the Agent read it and before the Agent writes without re-reading) now fail safely with a write-conflict error instead of silently clobbering changes.
- **Unchanged MCP & ACP boundary**: `doro mcp` and `doro acp` still expose strictly one tool (`run_code`) and do **not** mount `require("subagent")` or multi-participant orchestration.
- **Read-only archive & exit safety**:
  - Closing or archiving a GUI/TUI window cancels and drains all active subagents and atomically revokes every pending cross-task approval.
  - Reopening an archived Desktop window within the same process displays historical subagent entries strictly as read-only snapshots (`归档只读`) with zero code execution and zero automatic re-dispatch.
- **No privilege escalation & fail-closed rollback**:
  - Subagents default to read-only. Scoped write tasks (`mode: "write"` with `writePaths` or `isolatedWorkspace: true`) can never exceed the parent window's `HostCaps`, reject stale/revoked/mismatched/duplicate approvals before touching disk, fail closed whenever no approval channel is connected, and reject concurrent same-file write collisions cleanly.
  - To disable subagent writes without rolling back the binary, run the window with `--cap fs:read` or `--cap none` (or omit `mode: "write"`): subagent write requests fail immediately with `escalation_denied` / `readonly_violation`.
  - Rolling back to a Phase 1 binary requires no config or archive migration: `~/.doro/config.json`, `layout.json`, `workspace.json`, `plugins.json`, and existing archives remain fully compatible (any archived read-only subagent rows or onboarding notices are ignored or rendered neutrally as static records).


