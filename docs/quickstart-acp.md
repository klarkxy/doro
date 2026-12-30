# Quickstart: ACP (`doro acp`)

`doro acp` runs an Agent Client Protocol (ACP) stdio server backed by the same persistent JavaScript window, unified capability card, approval engine, and receipts pipeline as `doro` TUI and `doro mcp`.

## 1. Prerequisite: Model Configuration

`doro acp` resolves a model configuration before establishing an ACP session; in a fresh environment with no model configured it exits immediately with code `2` (`model configuration not found`). Configure a model first using any of these options:

- Run interactive `doro` once to complete the guided first-run model setup wizard (`~/.doro/config.json`), **or**
- Pass `--config <path>` pointing to a user model config file, **or**
- Set provider environment variables (e.g., `OPENAI_API_KEY` / `ANTHROPIC_API_KEY` and `DORO_MODEL`; see [CLI.md](../CLI.md)).

## 2. Launch

`doro acp` starts with **zero host capabilities** unless configured via `--cap` or user config `host_caps`:

```sh
# Read-only analysis with strict confinement
doro acp --cap fs:read --workdir . --confine-workdir --approval readonly

# Full local dev with per-action confirmation for mutating/exec operations
doro acp --cap fs,exec --workdir . --confine-workdir --approval mutating

# Offline npm lockfile replay
doro acp --cap fs:read --workdir . --npm-lockfile ./doro-lock.json --npm-offline
```

Register `doro acp` in your ACP-compatible editor/client as a stdio agent command, for example:

```json
{
  "command": "doro",
  "args": ["acp", "--cap", "fs:read", "--workdir", ".", "--confine-workdir", "--approval", "readonly"]
}
```

## 3. What the ACP Agent Sees

- **Single tool (`run_code`)**: exposes only `code` and `inputs` (the ACP session binds a persistent `session_id` automatically).
- **Compact Capability Card**: advertises only mounted capabilities (`node:fs/promises`, `node:path`, `doro/edit` on write, `doro/grep` on read+, `exec`/`$`, installed npm packages) without dumping large static catalogs, and attaches redacted host receipts and compact diff metadata to `run_code` tool results.
- **Interactive confirmation & questions**:
  - Dispatch-time approval requests map to ACP `session/request_permission` (single-use gates; `*Sync` FS/exec calls never deadlock the event loop and fail closed with `ERR_DORO_SYNC_APPROVAL_REQUIRED` if interactive confirmation is needed).
  - `await user.ask("...")` maps plain prompts to client questioning; secret prompts (`await user.ask("...", { secret: true })`) fail closed whenever the ACP client cannot guarantee non-echoing secret capture (never falling back to plaintext echo).
- **Subagent boundary**: `doro acp` does not expose built-in subagents (`doro.new`/`doro.fork`); orchestration belongs to the upstream ACP client.

## 4. Standard Node & Doro Helpers Inside Turns

Read-only inspection (`--cap fs:read` or `--cap fs`):

```js
import fs from "node:fs/promises";
import { grep } from "doro/grep";

const hits = await grep("TODO", { glob: "**/*.go" });
```

Surgical edits require write filesystem capability (`--cap fs`; `doro/edit` is omitted under `--cap none` and `--cap fs:read`), and attach structured `receipts` & `diff` metadata to the `run_code` tool result:

```js
import { edit } from "doro/edit";
await edit("notes.txt", { target: "old line", replacement: "new line" });
```

## 5. Safety & Rollback

- Workspace `.doro.json` can never enable `host_caps`, `trust_mode`, `npm` settings (`npm.auto_fetch`, registries, lockfile/cache overrides), `compat_legacy_fs`, or weaken `PathGuard`.
- `PathGuard` is an in-process guardrail, not an OS sandbox; `--cap exec` allows subprocesses to access OS resources outside `PathGuard`.
- Need legacy `fs.*` globals during migration? Pass `--compat-legacy-fs` (see [Upgrade and Rollback](upgrade-and-rollback.md)).
