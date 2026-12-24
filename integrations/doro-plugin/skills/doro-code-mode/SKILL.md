---
name: doro-code-mode
description: Use doro's `run_code` MCP JavaScript window for multi-step analysis, batch inspection, data transformation, stateful cross-turn scripting, and cross-platform command orchestration across any Agent Harness.
---

# Using `doro` Code Mode (`run_code`)

`doro mcp` exposes a single `run_code` tool backed by a persistent JavaScript window (powered by goja) with host-mounted capabilities (such as `--preset coding`, local CommonJS modules, or bridged downstream MCP servers).

## When to Reach for `run_code`

Prefer `run_code` over chaining many individual tool calls or writing brittle one-line shell/Python pipelines when you need to:
- Inspect, filter, parse, or aggregate large files, logs, JSON/JSONL, or directory trees in memory and return only a compact summary.
- Run parallel reads, greps, or commands in a single turn with `Promise.all(...)`.
- Explore data across multiple turns while keeping intermediate variables and parsed structures alive in memory.
- Run cross-platform commands with structured argument interpolation (`$`) without shell-escaping bugs.

## 1. Discover Capabilities Inside the Window

`doro mcp` mounts **zero modules by default** unless launched with `--preset`, `--modules-dir`, `--mcp-server`, or `--config`. Never assume or guess method signatures — inspect live capabilities inside the window:
- `help()` — window overview: mounted modules, unavailable capabilities, built-ins, current top-level globals, and history vars.
- `help("fs")` / `help(fn)` — inspect a specific module, function, or value.
- `dir()` / `dir(obj)` — list visible window symbols or an object's own property names.
- `require.available()` / `require.list()` — list available vs already-loaded CommonJS modules.

> **MCP vs CLI globals:** In `doro mcp`, load preset/host modules explicitly with CommonJS `require(...)` (e.g. `const fs = require("fs")`). In named sessions, `session` is available both globally (`session.status()`) and via `require("session")`.

## 2. Evaluation Rules & Common Pitfalls

- **Top-level `await` & return values**: Top-level `await` is supported. Either end with an expression or use explicit `return value`.
- **Statement blocks do not auto-return**: Ending a script with a `try { ... } catch { ... }`, `if`, loop, or assignment does **not** return a value (`has_result: false`). Assign to a variable and add a trailing expression, or use `return`.
- **CommonJS only**: Use `require("...")`. Static or dynamic ESM `import`/`export` syntax is rejected.
- **Persistent bindings & `const`**: Top-level `const`/`let`/`var` bindings survive across turns in a named session. Reassigning a previous-turn `const` throws `TypeError`; re-declare `const x = ...` to intentionally replace it.
- **Built-in helpers**:
  - `inputs` — per-turn JSON snapshot passed via the `inputs` argument (omit or pass `{}` when unused).
  - `_`, `_error`, `_1`, `_2`, ... — last result, last error, and prior turn results kept in the window so you can reuse them without recomputing.
  - `sleep(ms)` — async delay that honors soft-interrupt cancellation.

## 3. Common Capabilities (`--preset coding`)

When `--preset coding` is enabled, `require.available()` exposes:
- `require("fs")`: `read`, `write`, `edit`, `list`, `grep`, `glob`, `stat`, `remove`. Key shapes: `await fs.read(path, { startLine?, endLine?, maxBytes? })` returns `{ path, content, bytes, truncated }` (read text from `.content`); `help("fs")` lists export names and sync/async status.
- `require("exec")`: `exec.run(...)` for structured subprocess execution.
- `require("$")`: zero-shell tagged template over `exec.run` with identical behavior on Windows, macOS, and Linux:
  - Backslashes are literal (`C:\path` stays `C:\path`), no shell glob/variable expansion.
  - Scalar `${arg}` is always one argument; array `${args}` expands into multiple arguments.
  - Returns a chainable thenable (`.nothrow()`, `.quiet()`, `.timeout(ms)`, `.stdin(str)`) resolving to `{ stdout, stderr, exitCode, ... }`; non-zero exits reject by default unless `.nothrow()` is chained before `await`. Both the wrapper and resolved result expose `.text()`, `.lines()`, `.json()`, and `.bytes()`.
- `require("coding")`: bundles `{ fs, exec, cd, pwd, glob, workdir }`.
- `require("process")`: window-scoped `cwd()`, `env`, `platform`, `argv` (doro model API keys are automatically scrubbed from env and output).
- **Optional mounts**: downstream MCP servers appear as `require("mcp")` / `require("mcp/<name>")` (`--mcp-server`), and local CommonJS modules via `--modules-dir`.

### Quick Idioms

```js
// 1. Parallel read + compact summary (avoids dumping raw files into context)
const fs = require("fs");
const files = await fs.glob("**/*.json");
const sizes = await Promise.all(files.slice(0, 50).map(async p => ({ p, size: (await fs.stat(p)).size })));
sizes.sort((a, b) => b.size - a.size).slice(0, 10);
```

```js
// 2. Zero-shell command execution with CRLF-safe line parsing
const $ = require("$");
const changed = await $`git status --short`.lines();
({ count: changed.length, sample: changed.slice(0, 10) });
```

```js
// 3. Cross-turn drill-down in a named session (turn 1 stores data; turn 2 slices it)
// Turn 1 (session: "log-audit"):
const fs = require("fs");
const rows = (await fs.read("app.jsonl")).content.split(/\r?\n/).filter(Boolean).map(JSON.parse);
({ total: rows.length, errors: rows.filter(r => r.level === "error").length });
// Turn 2 (session: "log-audit"):
rows.filter(r => r.level === "error").slice(0, 5);
```

## 4. Sessions, Parallel Swarms & Archive Wake-Up

- **One-shot calculation**: omit `session` for an ephemeral window that closes immediately after the turn.
- **Persistent state across turns**: pass a descriptive `session` name (e.g. `session: "pr-42-audit"`).
- **Parallel subagents / Swarm**: pass `session: "new"` on your first call to receive a unique, collision-free session name in the response's `session` field, then reuse that returned name on subsequent turns so parallel workers never collide on `"work"` or `"main"`.
- **In-window session controls** (in `doro mcp` named sessions, available via global `session.*` or `require("session")`; CLI/TUI windows expose global `session` only):
  - `await session.status()` — inspect logical `session_id`, `vm_generation`, `turn_count`, and archive state.
  - `await session.history(limit?)` — read prior turns preserved across VM generations.
  - `await session.archive()` — view the last archive manifest (restorable vs dropped bindings).
  - `await session.restore(names?)` — best-effort restore saved JSON bindings from the last archive directly into window globals (`names` optional: omit for all, or pass `"varName"` / `["a", "b"]`).
  - `await session.reset()` — schedule a clean VM reset after the current turn (keeps logical session & history, clears heap).
  - `await session.close()` — schedule session closure and delete its cold archive when done.
- **Subagent boundary**: `doro mcp` intentionally does **not** expose built-in subagent orchestration — keep multi-agent coordination in your host Harness.

### Handling Two-Beat Archive Wake-Up (`status: "session_archived"`)

Idle sessions demote from the Hot VM pool after `idle_ttl` (default `30m`), on LRU eviction, or across server restarts — preserving logical identity, `cwd`/`env`, and history on disk:
1. On the first call hitting an archived session, `doro` attaches a fresh empty VM under the **same `session_id`**, does **not** execute your submitted `code`, and returns `status: "session_archived"` with a `notice` listing previous bindings and history pointers.
2. Review the notice: either call `await session.restore()` / `await session.history()`, or simply resend/adjust your code on the next call (no extra flags needed).

## 5. Timeouts & Output Budgets

- Default per-call timeout is `120s` with **soft interrupt** (partial state may have changed while variables normally survive; if a stuck synchronous call exceeds interrupt grace, the VM is hard-destroyed with `session_closed: true` and the next call rebuilds a fresh session). Override per call with `timeout_ms` (e.g. `timeout_ms: 300000`, or `timeout_ms: 0` for unlimited).
- Response payloads are bounded (default `64 KiB` result / `32 KiB` logs). When `truncated: true`, bind large data to a named-session variable and slice or summarize it on a follow-up turn.
