# Quickstart: Desktop GUI (`desktop/`)

The `doro` Desktop client (MyGo + CrychicUI) provides a graphical persistent JavaScript workbench sharing the exact same `Host` manager, `mode.Session`, `internal/fsbackend`, `internal/nodestdlib`, `internal/npmpkg`, approval gates, and receipts pipeline as `doro` TUI, MCP, and ACP.

## 1. Build & Launch

See [desktop/README.md](../desktop/README.md) for platform build prerequisites. From the `desktop/` module:

```sh
cd desktop
go test -count=1 ./...
go run .
```

## 2. Core Workbench Flow

1. **Workspace, Capabilities & Approval Policy**:
   - Add or switch project folders directly in the workbench sidebar.
   - Host capabilities (`host_caps.interactive`, default `fs,exec`) and workspace confinement (`confine_workdir`) are configured in trusted user config (`~/.doro/config.json`; see [desktop/README.md](../desktop/README.md) and [CLI.md](../CLI.md)).
   - The Desktop workbench launches embedded windows with `--confirm` (`mutating` approval mode), prompting inline for mutating writes, deletes, out-of-workspace reads, and subprocess execution.
2. **Run Node-First JS & Static `import` Directly**:
   ```js
   import fs from "node:fs/promises";
   import { grep } from "doro/grep";
   import { edit } from "doro/edit";

   const hits = await grep("TODO", { glob: "**/*.ts" });
   ```
3. **Inspect Receipts, Diffs & Undo**:
   - Every turn displays redacted host action receipts and compact diff summaries.
   - Run `await session.diff(path?)` to inspect unified diffs or `await session.undo(path?)` to roll back tracked file changes.
4. **Enable & Manage npm Packages Safely**:
   - `npm` is **disabled by default** until configured. Enable it either in trusted user config (`~/.doro/config.json`, then create a new window):
     ```json
     {
       "npm": { "cache_dir": "./npm-cache" }
     }
     ```
     or via startup flags (`go run . --npm-cache-dir ./npm-cache`, or `--npm-lockfile ./doro-lock.json --npm-offline` for offline replay).
   - Acquire the module explicitly via `require("npm")`, then import dynamically in the same turn (or use static `import` on a later turn):
     ```js
     const npm = require("npm");
     await npm.install("ms@2.1.3");
     const { default: ms } = await import("ms");
     ms("2h"); // 7200000
     ```
   - Every install enforces constant-time SRI `sha512`, zero lifecycle scripts, and zero `.node` native addons; approving package installation never grants `fs`, `exec`, or `env` capabilities.
5. **Interactive Approvals & Secrets**:
   - Under Desktop's `mutating` confirmation mode, mutating file writes, edits, deletes, out-of-workspace reads, and subprocess calls present an inline single-use confirmation dialog.
   - Synchronous `*Sync` calls never freeze the UI or JS event loop; they fail closed with `ERR_DORO_SYNC_APPROVAL_REQUIRED` whenever interactive confirmation is needed.

## 3. Safety & Rollback

- `PathGuard` is an in-process guardrail, not an OS sandbox; enabling `exec` allows subprocesses to access OS resources under your user account.
- Legacy scripts that still rely on old `fs.read`/`fs.write` globals can opt into compatibility mode either by launching Desktop with `--compat-legacy-fs` (`go run . --compat-legacy-fs`) or by setting `"compat_legacy_fs": true` in trusted user config (`~/.doro/config.json`) and opening a new window (see [Upgrade and Rollback](upgrade-and-rollback.md)).
