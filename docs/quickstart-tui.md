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

## 2. Human + Agent Shared Window Basics

- **Code executes directly**; **pure comments** (`// ...` or `/* ... */`) borrow the floor to ask the configured Agent (`await doro.ask("...")`).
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

## 3. Interrupts & Inspection

- **Ctrl+C (once)**: soft-interrupts the running turn while preserving the VM, variables, `_n` results, and loaded ESM/CJS modules.
- **Ctrl+C (twice while stuck)**: hard-destroys the VM cleanly (logical session history remains accessible via `session.history()`).
- **Inspect**: `help()`, `help.search("edit")`, `dir()`, `session.status()`.
- **Rollback**: pass `--compat-legacy-fs` if you have legacy `fs.read`/`fs.write` scripts (see [Upgrade and Rollback](upgrade-and-rollback.md)).
- **Security notice**: `PathGuard` protects in-process file APIs (`.env`, `.git`, credentials, `--confine-workdir`), but is **not an OS sandbox** when `--cap exec` is enabled.
