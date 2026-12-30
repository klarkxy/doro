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

1. **Choose Workspace & Capabilities**: select one or more workspace folders, capability profile (`fs:read` read-only vs `fs,exec` dev), confinement (`--confine-workdir`), and approval policy (`yolo`, `mutating`, `all`, `readonly`).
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
4. **Manage npm Packages Safely**:
   - Use `await npm.search(...)`, `await npm.info(...)`, and `await npm.install("pkg@ver")` (verified by constant-time SRI `sha512`, zero lifecycle scripts, zero `.node` native addons, and offline replay via `doro-lock.json`).
   - Approving package installation never grants `fs`, `exec`, or `env` capabilities.
5. **Interactive Approvals & Secrets**:
   - Under `mutating` or `all` approval mode, mutating file writes, edits, deletes, out-of-workspace reads, and subprocess calls present an inline single-use confirmation dialog.
   - Synchronous `*Sync` calls never freeze the UI or JS event loop; they fail closed with `ERR_DORO_SYNC_APPROVAL_REQUIRED` whenever interactive confirmation is needed.

## 3. Safety & Rollback

- `PathGuard` is an in-process guardrail, not an OS sandbox; enabling `exec` allows subprocesses to access OS resources under your user account.
- Legacy scripts that still rely on old `fs.read`/`fs.write` globals can opt into compatibility mode (`--compat-legacy-fs`; see [Upgrade and Rollback](upgrade-and-rollback.md)).
