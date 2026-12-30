# Quickstart: Desktop GUI (`desktop/`)

The `doro` Desktop client (MyGo + CrychicUI) provides a graphical persistent JavaScript workbench sharing the exact same `Host` manager, `mode.Session`, `internal/fsbackend`, `internal/nodestdlib`, `internal/npmpkg`, approval gates, and receipts pipeline as `doro` TUI, MCP, and ACP.

For the full Chinese desktop handbook (including preview panel limits, Deep View grammar, and portable Windows packaging), see [desktop/README.md](../desktop/README.md).

## 1. Build & Launch

From the `desktop/` module (Go 1.27.3+):

```sh
cd desktop
go test -count=1 ./...
go run .
```

## 2. Lightweight JS REPL & Shared Prompt Flow

Open `doro` Desktop and compute right away. Ordinary JavaScript runs render as clean, IPython-style rows — each input appears once followed directly by its result, with no permanent execution cards, titles, step columns, toolbars, or nested borders:

```text
› 1+2
3
› 3+4
7
› 5+6
11
JS › ▏
```

1. **Active prompt vs history**: Only the active line is editable and spells out the current target in plain text (`JS ›`, `问 doro ›`, or `问 <recipient> ›`). Once submitted, history simplifies to `›` (JS) or `?` (AI question), with aligned `·` continuation markers for multiline input. There is no fixed bottom input bar.
2. **Separated drafts & mode switching**: Press `Ctrl+/` (or click the active prompt) to toggle between JS and AI without submitting. JS, AI, and each recipient keep separate drafts, histories, cursors, and selections. If a recipient becomes unavailable, Desktop shows a warning and keeps your draft instead of silently rerouting. IME composition confirmation and multiline paste do not accidentally submit.
3. **Per-segment Agent headers & run state**: Contiguous Agent replies print a speaker header once per segment (`◉ doro`; switching speakers, returning from a nested question, or late packets re-label the source, e.g. `◉ doro (延迟)`). While running, the prompt yields to the active run status and returns after soft interrupt (`Ctrl+C`).
4. **Access `_n`, duration, copy & backfill on demand**: Hover or keyboard-focus any row, or right-click to open the context menu, for `_n`, execution duration, copy, backfill-to-prompt, reference insertion, or Inspector view. Drag-selecting or `Ctrl+A` / `Ctrl+C` copies only readable transcript text without floating action chrome.
5. **Run Node-first JS & static `import` directly**:
   ```js
   import fs from "node:fs/promises";
   import { grep } from "doro/grep";
   import { edit } from "doro/edit";

   const hits = await grep("TODO", { glob: "**/*.ts" });
   ```

## 3. On-Demand Trace Folding & Inspector

- **Folding behavior**: A single short Agent JS step (`<= 15` code lines, `<= 20` log lines, `<= 20` result lines, not truncated) renders inline. Longer single steps or contiguous same-author Agent steps (`>= 2`) collapse into a lightweight summary (`执行了 N 步 JavaScript`) that expands in chronological order without moving your prompt focus or cursor. Groups never merge across authors, questions, approvals, Deep View cards, or session/VM generations.
- **Always-visible impacts**: Collapsed summaries surface file changes, canceled step counts, and failure counts (`查看变更`, `⊘ N 步已取消`, `查看错误`). Press `Ctrl+E` (or click `查看错误`) to expand and jump straight to a failed step; click `查看变更` to open the diff/undo panel without touching your draft.
- **Safe inspection**: Press `Ctrl+J` for Variables & Results or inspect any historical row to see paired logs (preview capped at 250 lines / 16 KiB, expandable to 1000 lines / 64 KiB), duration, errors, diff jumps, and `_n` / `session.show(n)` retrieval hints. Object previews are read-only snapshots that never trigger getters or Proxy side effects.

## 4. Inline Deep View & Read-Only Archive Replay

- **Single-boundary inline layout**: Explanations, code, charts, forms, and conclusions render inline in execution order with at most one necessary visual boundary.
- **Chart zoom & table citation follow-up**: Toggle `放大图表` / `还原尺寸` inline on charts. Clicking a chart point (`追问这个点`) or a table row (`追问此行`) attaches a removable citation chip **only** to that window's AI question draft — it never auto-sends and never overwrites your JS draft.
- **Forms & approvals**: Ordinary Deep View forms collect structured input only and cannot authorize high-risk actions (`run_code` / mutating approvals).
- **Snapshot vs live VM isolation**: Historical cards are labeled with their VM generation (`历史快照 · VM 代次 N（独立于当前活 VM）`) so older charts never bind to newer same-name variables in the live VM.
- **Read-only archive replay**: Reopening an archived window loads at most the **40** most recent records as read-only snapshots (`归档快照 · VM 代次 N（只读）`). Historical forms and approvals (`历史审批`) show no action buttons and perform zero JS execution, network requests, or re-submission.

## 5. `APP` Sidebar & Compatibility

- Open or collapse the uppercase **`APP`** panel from the sidebar (below `新建窗口`), the top bar, or **`Ctrl+Shift+X`**. Sidebar search matches windows, `APP`, and the legacy `插件` alias (`搜索窗口 / APP…`), and the APP manager includes a `筛选 APP…` filter.
- Collapsing both sidebars leaves the full REPL and AI prompt workflow usable.
- Legacy extension compatibility is preserved unchanged: panel ID `doro.plugins`, state file `plugins.json`, discovery roots `.doro/plugins` and `<config>/doro/plugins/`, and `plugin.json` / `extensions["io.github.klarkxy.doro"]` (`doro.desktop/v0.1`).

## 6. Key Shortcuts

| Shortcut | Action |
|---|---|
| `Ctrl+/` | Toggle AI / JS mode without submitting |
| `Enter` / `Shift+Enter` / `Ctrl+Enter` | Submit / newline / run now |
| `Ctrl+C` | Copy selection, clear draft, or soft-interrupt |
| `Tab` / `Ctrl+Space` | JS completion |
| `Ctrl+E` | Jump to failed step |
| `Ctrl+J` | Open Variables & Results inspector |
| `Ctrl+K` | Search windows / APP |
| `Ctrl+N` / `Ctrl+B` / `Ctrl+I` | New window / toggle left sidebar / window details |
| `Ctrl+Shift+X` | Toggle `APP` panel |
| `Ctrl+End` | Jump to active prompt / latest output |

## 7. Multi-Agent Collaboration (Phase 2: `#455`–`#457`)

Desktop GUI supports two complementary collaboration modes in the same window (without changing the single `run_code` model tool contract or adding orchestration to `doro mcp` / `doro acp`):

1. **In-session participants (`#455`, shared live VM / independent model contexts)**:
   - In AI mode, open **`邀请参与者`** / **`参与者 (N)`** above the active prompt to invite another Agent into the live window (or call `doro.new({ name, model, history_scope })` in JS).
   - **Onboarding disclosure**: Every invitation explicitly displays the visible public history range (`from_join` / `recent` / `all`), granted host capabilities, target model/provider destination, and the **shared-VM security notice** (*the shared VM is not a confidentiality boundary*; private model histories are never copied and VMs are never cloned).
   - **Addressing & leaving**: Switch the default recipient with the inline pills, address a single turn with `@<name> <msg>` without changing the default recipient, or click **`退出`** (`doro.leave(name)`). If the active recipient leaves or goes offline, Desktop warns clearly and preserves your draft instead of silently rerouting.
   - **Safe human takeover**: Stopping an active run immediately revokes pending approvals, stops subsequent Agent dispatches, preserves valid JS variables and your draft, and waits cooperatively for floor release without auto-destroying a still-busy VM (click Stop a second time to explicitly force-reset). Takeover notices report both **already-occurred external file side effects** and **still-running background subagent tasks**.

2. **Independent parallel subagents (`#456`)**:
   - Dispatch isolated tasks from JS or Agent `run_code` via `require("subagent")` (`spawn`, `list`, `status`, `open`, `transcript`, `wait`, `result`, `cancel`). Each subagent runs in its own Session, JS VM, transcript, and cancel scope with bounded budgets and pure-JSON transfer (mutable handles, secrets, recursive dispatch, and `DORO_NESTED` bypasses are rejected).
   - The main document shows only a lightweight inline task entry; subagent logs stay in the right-side **`独立子任务`** panel. Background completions never steal focus, never overwrite your draft, and never alter main-window `_` or `_n`. Reopened archived tasks are strictly read-only snapshots (`归档只读`) and never re-dispatch.

3. **Cross-task approvals & same-file write conflict protection (`#457`)**:
   - Subagents are **read-only by default**. When a host grants write access (`mode: "write"` with explicit `writePaths` or `isolatedWorkspace: true`), permissions never exceed the parent window's `HostCaps` (`fs`), and every mutating operation requires **host-independent cross-task approval**.
   - Even while a parent turn is blocked in `await subagent.wait(id)` (or while you are typing at an idle prompt), Desktop renders a non-focus-stealing **`跨任务审批`** card showing **dispatcher**, **child task ID/title**, **target path**, **impact scope**, and **precondition digest**.
   - Approvals are strictly bound to `(TaskID, RequestID, VMGeneration, ArgsHash, TargetPath, Precondition)`. If the file content/mtime/size, target path, scope, or VM generation changes before execution — or if a duplicate/late/revoked reply arrives — Desktop rejects the stale approval cleanly and performs zero writes. Missing approval channels always fail closed.
   - Concurrent writes to the same canonical file (parent vs child or two concurrent subagents) are caught by the host-level write coordinator and rejected with a structured conflict error instead of silently clobbering. Closing or archiving a window cancels and drains all active subagents and pending approvals cleanly.

## 8. Workspace, npm, Approvals & Rollback

1. **Workspace & capabilities**: Host capabilities (`host_caps.interactive`, default `fs,exec`) and `confine_workdir` come from trusted user config (`~/.doro/config.json`; see [CLI.md](../CLI.md)). Desktop launches embedded windows with `--confirm` (`mutating` approval mode), prompting inline for mutating writes, deletes, out-of-workspace reads, and subprocess execution. Synchronous `*Sync` calls never deadlock the UI; they fail closed with `ERR_DORO_SYNC_APPROVAL_REQUIRED` when confirmation is required.
2. **Optional `npm` packages**: `npm` is **disabled by default**. Enable it via `~/.doro/config.json` (`{ "npm": { "cache_dir": "./npm-cache" } }`) or `go run . --npm-cache-dir ./npm-cache` (or `--npm-lockfile ./doro-lock.json --npm-offline` for offline replay), then run `const npm = require("npm"); await npm.install("ms@2.1.3"); const { default: ms } = await import("ms");`.
3. **Safety & rollback**: `PathGuard` is an in-process guardrail, not an OS sandbox. For legacy `fs.read`/`fs.write` scripts use `--compat-legacy-fs` or `"compat_legacy_fs": true`. For legacy config, archive, APP state, Phase 2 rollback notes, and binary rollback, see [Upgrade and Rollback](upgrade-and-rollback.md).
