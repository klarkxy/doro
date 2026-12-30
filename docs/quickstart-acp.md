# Quickstart: ACP (`doro acp`)

`doro acp` runs an Agent Client Protocol (ACP) stdio server backed by the same persistent JavaScript window, unified capability card, approval engine, and receipts pipeline as `doro` TUI and `doro mcp`.

## 1. Launch

`doro acp` starts with **zero host capabilities** unless configured via `--cap` or user config `host_caps`:

```sh
# Read-only analysis with strict confinement
doro acp --cap fs:read --workdir . --confine-workdir --approval readonly

# Full local dev with per-action confirmation for mutating/exec operations
doro acp --cap fs,exec --workdir . --confine-workdir --approval mutating

# Offline npm lockfile replay
doro acp --cap fs:read --workdir . --npm-lockfile ./doro-lock.json --npm-offline
```

## 2. What the ACP Agent Sees

- **Single tool (`run_code`)**: exposes only `code` and `inputs` (the ACP session binds a persistent `session_id` automatically).
- **Compact Capability Card**: advertises only mounted capabilities (`node:fs/promises`, `node:path`, `doro/edit` on write, `doro/grep` on read+, `session.diff()`/`session.undo()`, `exec`/`$`, installed npm packages) without dumping large static catalogs.
- **Interactive confirmation & questions**:
  - Dispatch-time approval requests map to ACP `session/request_permission` (single-use gates; `*Sync` FS/exec calls never deadlock the event loop and fail closed with `ERR_DORO_SYNC_APPROVAL_REQUIRED` if interactive confirmation is needed).
  - `await user.ask("...")` maps directly to client questioning.
- **Subagent boundary**: `doro acp` does not expose built-in subagents (`doro.new`/`doro.fork`); orchestration belongs to the upstream ACP client.

## 3. Standard Node & Doro Helpers Inside Turns

```js
import fs from "node:fs/promises";
import { grep } from "doro/grep";
import { edit } from "doro/edit";

const hits = await grep("TODO", { glob: "**/*.go" });
// Surgical edit (fails closed on 0-match, ambiguity, or external drift)
await edit("notes.txt", { target: "old line", replacement: "new line" });
await session.diff("notes.txt"); // inspect unified diff; session.undo("notes.txt") rolls back
```

## 4. Safety & Rollback

- Workspace `.doro.json` can never enable `host_caps`, `trust_mode`, `npm_auto_fetch`, or weaken `PathGuard`.
- `PathGuard` is an in-process guardrail, not an OS sandbox; `--cap exec` allows subprocesses to access OS resources outside `PathGuard`.
- Need legacy `fs.*` globals during migration? Pass `--compat-legacy-fs` (see [Upgrade and Rollback](upgrade-and-rollback.md)).
