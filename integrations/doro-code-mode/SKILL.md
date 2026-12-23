---
name: doro-code-mode
description: Use doro's `run_code` MCP JavaScript window for multi-step analysis, batch inspection, data transformation, and stateful cross-turn scripting across any Agent Harness.
---

# Using `doro` Code Mode (`run_code`)

`doro mcp` exposes a single `run_code` tool backed by a persistent JavaScript window with mounted capabilities (such as `fs`, `exec`, `coding`, local CommonJS modules, or bridged downstream MCP servers).

## When to Reach for `run_code`

Prefer `run_code` over chaining many individual tool calls when you need to:
- Inspect, filter, or aggregate large files, logs, JSON payloads, or directory trees in memory and return only a compact summary.
- Run parallel reads/searches/checks in a single turn with `Promise.all(...)`.
- Transform data across multiple steps while keeping intermediate variables alive between turns.

## Discovering Capabilities

Mounted capabilities depend on how `doro mcp` was launched (zero modules by default unless `--preset`, `--modules-dir`, `--mcp-server`, or `--config` is configured):
- Check the `run_code` tool description from `tools/list` for mounted presets, modules, and downstream MCP servers.
- Inside the window, call `help()` or `require.available()` (and `require.list()` for already-loaded modules).
- Note: `doro mcp` intentionally does **not** expose built-in subagent orchestration — keep multi-agent coordination in your host Harness.

## Sessions & Parallel Swarm Isolation

- **One-shot calculation**: omit `session` for an ephemeral window that closes immediately after the turn.
- **Persistent state across turns**: pass a descriptive `session` name (e.g. `session: "pr-42-audit"`). Top-level `const`/`let`/`var` bindings persist across calls.
- **Parallel subagents / Swarm**: pass `session: "new"` on your first call to receive a unique, collision-free session name in the response's `session` field, then reuse that returned name on subsequent turns so parallel workers never collide on `"work"` or `"main"`.
- **In-window session controls** (available in named sessions via global `session.*` or `const session = require("session")`):
  - `await session.status()` — inspect logical `session_id`, `vm_generation`, `turn_count`, and archive state.
  - `await session.history(limit?)` — read prior turns preserved across VM generations.
  - `await session.archive()` — view the last archive manifest (restorable vs dropped bindings).
  - `await session.restore(names?)` — best-effort restore saved JSON bindings from the last archive directly into window globals (`names` optional: omit for all, or pass `"varName"` / `["a", "b"]`).
  - `await session.reset()` — schedule a clean VM reset after the current turn (keeps logical session & history, clears heap).
  - `await session.close()` — schedule session closure and delete its cold archive when done.

## Handling Two-Beat Archive Wake-Up (`status: "session_archived"`)

Idle sessions demote from the Hot VM pool after `idle_ttl` (default `30m`), on LRU eviction, or across server restarts — preserving logical identity, `cwd`/`env`, and history on disk:
1. On the first call hitting an archived session, `doro` attaches a fresh empty VM under the **same `session_id`**, does **not** execute your submitted `code`, and returns `status: "session_archived"` with a `notice` listing previous bindings and history pointers.
2. Review the notice: either call `await session.restore()` / `await session.history()`, or simply resend/adjust your code on the next call (no extra flags needed).

## Timeouts & Output Budgets

- Default per-call timeout is `120s` with **soft interrupt** (partial state may have changed while variables normally survive; if a stuck synchronous call exceeds interrupt grace, the VM is hard-destroyed with `session_closed: true` and the next call rebuilds a fresh session). Override per call with `timeout_ms` (e.g. `timeout_ms: 300000`, or `timeout_ms: 0` for unlimited).
- Response payloads are bounded (default `64 KiB` result / `32 KiB` logs). If `truncated: true`, assign large data to a named-session variable and slice/summarize it in a follow-up turn.
