# doro mode routing

Use `doro`'s `run_code` MCP tool (persistent JavaScript window) whenever a short script is cleaner, safer, or more token-efficient than chaining individual tools or writing ad-hoc shell/Python one-liners:

- **Prefer `doro` for**: parsing/filtering/aggregating large files, logs, JSON/JSONL, or directory trees in memory and returning compact summaries; multi-turn stateful exploration (keeping intermediate variables alive across turns); parallel `Promise.all` batch inspection; local dev-server checks (`exec.start` / `exec.waitReady` / `exec.logs` / `exec.stop`); and cross-platform command pipelines (`require("$")`) instead of fragile `python -c` or PowerShell/bash quoting.
- **Respect configured capability profile**: read-only windows (`--cap fs:read`) expose only `fs` inspection (`read`, `list`, `grep`, `glob`, `stat`, `diff`) and `workspace`; dev windows (`--cap fs,exec`) additionally enable edits, commands, and background processes. Check `receipts` and `diff_summary` on responses, and call `await fs.diff(path)` inside `run_code` when you need a bounded unified diff.
- **Coexistence**: keep straightforward single-file reads, simple symbol searches, and standard code edits on dedicated file/search/edit tools. Reach for `doro` when computation, filtering, transformation, or cross-turn state adds value.
- **Discover, don't guess**: read the bundled `doro-mode` skill before non-trivial usage, and call `help()` / `help("fs")` / `require.available()` inside the window to inspect live mounted capabilities.
