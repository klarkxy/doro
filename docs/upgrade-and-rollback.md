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
