# Quickstart: TUI (`doro` / `doro repl`)

Running `doro` opens an IPython-style scrolling JavaScript terminal window where humans and the built-in Agent share the exact same live JS runtime. Without a configured model, `doro` acts as a pure local JS workbench (`doro repl`).

## 1. Launch

```sh
# Default local workbench (fs,exec enabled; pure JS REPL if no model configured)
doro

# Read-only confined workbench
doro --cap fs:read --workdir . --confine-workdir

# Prompt for confirmation before mutating writes or subprocess execution
doro --cap fs,exec --approval mutating

# Enable online npm package acquisition (opt-in; disabled by default)
doro --npm-cache-dir ./npm-cache

# Pure JS sandbox with zero optional host capabilities
doro repl --cap none
```

## 2. Prompts, Recipients & History

- **Active prompt vs lightweight history**: The editable line spells out the active mode and recipient — `JS › `, `问 doro › `, or `问 <recipient> › ` — with multiline continuations (`· `) aligned under `›`. After submission, history stays lightweight: `› ` for JS and `? ` for AI questions. *(Non-TTY/pipe fallback keeps `user › `.)*
- **Per-segment Agent headers**: Contiguous output from the same Agent prints its header once per segment (`◉ doro`, or `◉ doro (延迟)` for stale/late packets), re-appearing on speaker switches, nested returns, or resumed turns.
- **Mode & recipient switching**:
  - Press `Ctrl+/` to toggle between JS and AI while preserving your draft, cursor, and per-mode/per-recipient history (never submits).
  - Use first-line dot commands when terminals or IMEs intercept `Ctrl+/`:
    - `.mode js` — switch to JS
    - `.mode ai` — switch to AI (current recipient)
    - `.mode ai <recipient>` or `.to <recipient>` — target a specific recipient *(Phase 1 ships with the default built-in `doro` recipient; additional recipients and multi-recipient history/draft isolation become active once added by the host / Phase 2 `.invite`)*
    - `.mode toggle` — toggle JS / AI
  - Unavailable recipients display a clear warning and preserve your draft without silently rerouting.
  - Pure comments (`// ...` or `/* ... */`) still borrow the floor to ask the configured Agent (`await doro.ask("...")`). Bracketed multiline paste keeps embedded lines (including `.mode js`) literal.
- **Append-only scrollback & `NO_COLOR`**: Printed history is never rewritten in place, and background notices do not overwrite your active input. Under `NO_COLOR`, monochrome terminals, or redirected output, all prompt labels, segment headers, and recall summaries remain readable with zero ANSI escapes.

## 3. Append-Only Detail Recall & Retrieval Hints

Long or truncated results emit a retrieval hint such as `…完整结果可用 _n 取回（session.show(n)）` so you can inspect the live binding `_n` or read the archived record via `session.show(n)`.

Use these dot commands to **append** details at the bottom of scrollback (without rewriting history, executing JS, or mutating Agent context):

| Command | Effect |
|---|---|
| `.trace` | Append a summary of the current session's Agent trace groups |
| `.trace <step\|_n\|call_id>` | Append details for one specific step, result, or call ID |
| `.failures` | Append recorded failure summaries |
| `.receipts` | Append host action receipts and file-change summaries |
| `.diff [path]` | Append unified diffs for tracked workspace edits |
| `.undo [path]` | Revert tracked changes via `session.undo(...)` |

## 4. Terminal Deep View Fallbacks

When a turn or `show_view` / `ask_view` returns a `{ deepui: ... }` view:

- **Charts & metrics** render as aligned text summaries and bar approximations.
- **Tables** render as CJK-aligned text tables.
- **Forms & choices** render as equivalent numbered text options in interactive sessions (non-interactive sessions emit an explicit notice). Ordinary forms cannot authorize high-risk approvals.
- **Unsupported visual types** (such as diagrams, flowcharts, or maps) print an explicit capability notice instead of raw JSON dumps or silent omission.

## 5. Node-First JS & npm Packages

- **Top-level static `import` & `await`** work directly in interactive turns with **true live read-only bindings**:

```js
import fs from "node:fs/promises";
import path from "node:path";
const files = await fs.readdir(".", { withFileTypes: true });
files.filter(d => d.isFile()).map(d => d.name);
```

- **Surgical edit, grep, diff, and undo**:

```js
import { grep } from "doro/grep";
import { edit } from "doro/edit";

await grep("func main", { glob: "**/*.go" });
await edit("README.md", { target: "draft", replacement: "stable" });
await session.diff();       // review tracked unified diffs
await session.undo();       // roll back safely (Git-aware)
```

- **Install & use npm packages on demand** (no local `node` binary required; start with `--npm-cache-dir ./npm-cache` or user config `npm`, not `--npm-offline` or `--approval readonly`). `npm` is a registered module (not a global), and top-level static `import` runs in the turn prologue before `npm.install` unless `auto_fetch` is enabled — use `await import(...)` in the same turn or split static `import` into Turn 2:

```js
// Same-turn install + dynamic import:
const npm = require("npm");
await npm.install("ms@2.1.3");
const { default: ms } = await import("ms");
ms("2h"); // 7200000
```

```js
// Turn 2 (after install in the same window) — static import works directly:
import ms from "ms";
ms("2h"); // 7200000
```

## 6. Multi-Agent Collaboration, Subagents & Cross-Task Approvals (Phase 2)

`doro` TUI supports in-session multi-participant collaboration (`#455`) and independent parallel subagents (`#456` + `#457`) in the same window while keeping the model on a single `run_code` tool (`doro mcp` and `doro acp` intentionally do not expose these capabilities).

### In-Session Participants (Shared Live VM, Independent Contexts)

| Command / Syntax | Effect |
|---|---|
| `.invite <name> [model=<m>] [provider=<p>] [scope=from_join\|recent\|all] [recent=<n>]` | Invite an Agent sharing the live JS VM with its own empty private model context and `PublicRecord` cursor; prints an explicit **Onboarding Disclosure** (visible history range, granted capabilities, model/provider destination, and shared-VM warning). |
| `.participants` | List active human and Agent participants, default recipient marker (`*`), models, and cursors. |
| `.to <name>` | Switch the default AI recipient without submitting or overwriting drafts. |
| `@<name> <msg>` | Single-turn address in AI mode (or comment `// @<name> <msg>`) without changing the default recipient. Unavailable/left targets fail cleanly with draft preserved (never silently rerouted). |
| `.leave <name>` | Remove an invited participant (warns without rerouting if it was the active recipient). |

Equivalent JS APIs (`doro.new(...)`, `doro.participants()`, `doro.leave(name)`, `<name>.ask(...)`) share the same host-enforced security boundaries (no privilege/credential escalation, no private-context copying, no VM cloning).

### Independent Subagents, Cross-Task Approvals & Conflict Protection

- **Dispatch from JS / `run_code`**: `const sa = require("subagent")` exposes `spawn`, `list`, `status`, `open`, `transcript`, `wait`, `result`, and `cancel`. Subagents run in isolated Sessions/VMs with pure-JSON input/output transfer (secrets, host handles, functions, recursive dispatch, and `DORO_NESTED` bypasses are rejected). Background completions never overwrite your draft or alter main-window `_` / `_n`.
- **Append-only TUI task & approval commands**:

| Command | Effect |
|---|---|
| `.tasks` / `.subagents` | Append a lightweight summary list of subagent tasks |
| `.task <id>` / `.task open <id>` | Append the subagent's isolated sub-window transcript |
| `.task result <id>` | Append a read-only preview of a finished subagent's bounded result |
| `.task cancel <id> [reason]` | Cancel one subagent's independent scope without affecting siblings or the main VM |
| `.approvals` | List pending cross-task approvals with request ID, dispatcher, task, target path, and impact scope |
| `.approve <request_id>` / `.deny <request_id> [reason]` | Settle a pending cross-task approval without mutating your draft |

- **Host-independent cross-task approvals**: Subagents default to read-only. When spawned with `mode: "write"` and explicit `writePaths` or `isolatedWorkspace: true` (bounded by parent `HostCaps`, never escalating), every mutating file operation prompts independently — even while the parent turn is blocked in `await subagent.wait(id)` — explicitly displaying **dispatcher**, **child task ID/title**, **target path**, **impact scope**, and **precondition digest** (plain text safe under `NO_COLOR`). Stale approvals (file content/version/path/scope/VM generation changed, duplicate, or revoked) are rejected cleanly with zero disk writes; missing approval channels always fail closed.
- **Same-file write conflict protection**: Concurrent writes to the same canonical file (parent + child or two concurrent subagents) are detected by the host-level write coordinator and rejected with a structured conflict error instead of silently clobbering.

## 7. Interrupts, Safe Takeover, Inspection & Rollback

- **Ctrl+C (once) / Safe Takeover**: soft-interrupts the running turn, stops subsequent Agent dispatches, revokes pending approvals, preserves the VM, variables, `_n` results, loaded ESM/CJS modules, and your draft, and explicitly reports **both already-occurred external file changes and any still-running background subagent tasks** before restoring the prompt.
- **Ctrl+C (twice while stuck)**: hard-destroys the VM cleanly (logical session history remains accessible via `session.history()`).
- **Inspect**: `help()`, `help.search("edit")`, `dir()`, `session.status()`, `session.show(n)`.
- **Rollback**: pass `--compat-legacy-fs` if you have legacy `fs.read`/`fs.write` scripts (see [Upgrade and Rollback](upgrade-and-rollback.md)).
- **Security notice**: `PathGuard` protects in-process file APIs (`.env`, `.git`, credentials, `--confine-workdir`), but is **not an OS sandbox** when `--cap exec` is enabled.
