# doro Code Mode Routing

Use `doro`'s `run_code` MCP tool (persistent JavaScript window) whenever a short script is cleaner, safer, or more token-efficient than chaining individual tools or writing ad-hoc shell/Python one-liners:

- **Prefer `doro` for**: parsing/filtering/aggregating large files, logs, JSON/JSONL, or directory trees in memory and returning compact summaries; multi-turn stateful exploration (keeping intermediate variables alive across turns); parallel `Promise.all` batch inspection; and cross-platform command pipelines (`require("$")`) instead of fragile `python -c` or PowerShell/bash quoting.
- **Coexistence**: keep straightforward single-file reads, simple symbol searches, and standard code edits on dedicated file/search/edit tools. Reach for `doro` when computation, filtering, transformation, or cross-turn state adds value.
- **Discover, don't guess**: read the bundled `doro-code-mode` skill before non-trivial usage, and call `help()` / `help("fs")` / `require.available()` inside the window to inspect live mounted capabilities.
