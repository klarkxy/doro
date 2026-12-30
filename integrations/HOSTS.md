# doro mode host checks

Windows amd64, 2026-12-26. Tested with Go 1.26.0, a local `doro v0.1.0-dev`
build from `5c40749`, plugin 0.1.0, Codex CLI 0.179.0 and Antigravity CLI
(`agy`) 1.6.4. **Codex called `run_code` directly. Antigravity exposed a
plugin inventory.** No desktop or model turn was run.

Both Codex reruns on 2026-12-27 passed with the local build from `67930e4`,
Go 1.26.0 and Codex CLI 0.179.0.

## Repeat offline

Run from the repository root in disposable PowerShell with cached Go
dependencies. Point `TEMP`, `TMP`, `TMPDIR` and `GOTMPDIR` at an empty
scratch directory. The last two tests skip without explicit executable
paths. For a non-npm install, set `$codex` to the native CLI path directly.

```powershell
$env:GOPROXY = 'off'
go test -count=1 -run '^TestIntegrationsPluginBundleConsistency$' .
go test -count=1 -v -run '^TestDoroModeInstallTemplates$' ./verify
go test -count=1 -v -run '^TestCodex' ./verify

# Codex CLI
$npm = Split-Path -Parent (Get-Command codex -ErrorAction Stop).Source
$native = @(Get-ChildItem -LiteralPath (Join-Path $npm 'node_modules/@openai/codex') -File -Recurse -Filter codex.exe)
if ($native.Count -ne 1) { throw 'Select the intended native Codex CLI binary' }
$codex = $native[0].FullName
go test -count=1 -v -run '^TestDoroModeCodex$' ./verify -args -codex-bin $codex

# Antigravity CLI
$agy = (Get-Command agy.exe -ErrorAction Stop).Source
go test -count=1 -v -run '^TestDoroModeAntigravity$' ./verify -args -agy-bin $agy
```

Tests use synthetic inputs, temporary homes and an environment allowlist
without credentials. They check configuration paths before CLI mutations.
Codex uses `--no-daemon`, file credential stores and loopback endpoints.
Windows can still expose other Skill roots. Tests check fixture paths and
markers without logging raw inventories or prompts.

`thread/start` can return while an MCP server is still `starting`. The
probe rechecks only `mcpServerStatus/list` in that case, with a 10-second
retry budget. An RPC error stops the check and reports the method and
code even if the response ID is null or missing. An empty inventory
requires an explicit `"data": []`. The check fails if `result` is null
or `data` is missing or null.

## Evidence by layer

All two-turn checks use the [migration example](./MIGRATION.md#check-a-clean-install-or-upgrade).
Each pair completed in the same named window with matching session IDs
and VM generation 1.
Turn 1 had no result. Turn 2 returned 43.

| Layer | Observed before invocation | Two-turn evidence |
| --- | --- | --- |
| Templates and direct stdio | Both Skills byte-identical. [Standalone](./.mcp.json) key `doro` and both plugin files with key `mode` started a server identifying as `doro`. Only `run_code` was listed. | Go MCP client passed all three. |
| Codex CLI | `debug prompt-input` rendered synthetic global and project rules and the Skill path. `skills/list` found one enabled doro Skill. A fresh ephemeral read-only thread in `app-server --stdio` reported `starting` → `ready`. `mcpServerStatus/list` showed `doro` connected with one tool. | `mcpServer/tool/call` passed on fresh install, before and after upgrade, after rollback and after re-enabling. `--no-archive` kept the example name reusable across processes. |
| Antigravity CLI | Manual copy and `agy plugin install <directory>` worked. With doro on PATH, `plugin validate --strict --json` counted one server, rule and Skill. `plugin list --json` listed `doro`, `mode`, `AGENTS.md` and the Skill even when disabled. | No direct CLI tool call available. An independent Go client passed using both installed MCP files at each upgrade stage and the standalone registration. |

The simulated `doro-code-mode` → `doro-mode` upgrade changed the ID, path
and rule references while keeping the Skill body, description, binary and
launch flags fixed. Codex retained its registration. An overlaid plugin
listed **both** Skills. Reinstalling the entire plugin removed the old one,
replaced local rule edits and preserved a disabled state. The test manually
reapplied a customization and restored the old bundle on rollback.
[Back up before upgrading](./MIGRATION.md).

## Lifecycle Matrix: Codex CLI & Antigravity (No Duplicate Registrations)

Keep **one** registration and **one** `doro-mode` Skill per workspace. Verify offline static parity first with `doro doctor --mcp-config <path>` (or `doro doctor --cap fs:read` / `--cap fs,exec` — checks `host_caps`, `approval`, `archive_scope`, and read-only `project_context` hints without spawning unauthorized commands).

| Action | Codex CLI | Antigravity (`agy`) |
| --- | --- | --- |
| **Install (dev)** | Register `[mcp_servers.doro]` with `args = ["mcp", "--cap", "fs,exec"]` (or `codex mcp add doro -- doro mcp --cap fs,exec`; add `--compat-legacy-fs` only if legacy `fs.*` globals are still needed) and copy `integrations/doro-mode/SKILL.md` to `$CODEX_HOME/skills/doro-mode/SKILL.md`. | Run `agy plugin install ./integrations/doro-plugin` (or copy the bundle to `~/.gemini/config/plugins/doro/`). Remove any standalone `"doro"` entry in `mcp_config.json` (`agy mcp list`) so plugin `mode` is the sole server. |
| **Install (read-only)** | Use `args = ["mcp", "--cap", "fs:read", "--confine-workdir", "--approval", "readonly"]` (or `--config /path/to/doro.mcp.readonly.example.json`). Exposes read-only `node:fs/promises`, `doro/grep`, and `node:path` (zero writes or subprocesses). | Edit both `mcp.json` and `mcp_config.json` inside the plugin to pass `["mcp", "--cap", "fs:read", "--confine-workdir", "--approval", "readonly"]` (or `--config ...`). |
| **Verify no duplicates** | `codex mcp list --json` must list a single `doro` entry with `run_code` not in `disabled_tools`; `skills/list` must list one `doro-mode` Skill. Remove stale aliases via `codex mcp remove <alias>`. | `agy plugin list --json` must show one `doro` plugin (`enabled: true`, server `mode`, rule `AGENTS.md`, Skill `doro-mode`) and `agy mcp list` must show no overlapping standalone `doro` server. |
| **Upgrade** | Back up `$CODEX_HOME/skills/doro-mode/` and `config.toml` outside discovery roots; replace `SKILL.md` in place (move any old `doro-code-mode/` out of discovery) and update launch flags to `--cap`. | Back up the entire plugin directory outside discovery roots; move the old bundle out and install the whole new bundle as a unit (never overlay directories); reapply local rule/arg overrides and verify `enabled: true`. |
| **Disable** | Set `enabled = false` under `[mcp_servers.doro]` in `config.toml` (leaving `disabled_tools` empty so state is unambiguous); confirm `codex mcp list --json` reports `doro` disabled. | Run `agy plugin disable doro` and verify `enabled: false` in `agy plugin list --json` (note `plugin list` still shows the components while disabled). Re-enable with `agy plugin enable doro`. |
| **Rollback** | Move the updated Skill outside discovery roots, restore the backed-up Skill directory and `config.toml` registration, reload Codex, and rerun the two-turn check in [MIGRATION.md](./MIGRATION.md#check-a-clean-install-or-upgrade). | Move the updated plugin bundle outside discovery roots, restore the complete backed-up bundle at its original path, reload Antigravity, and verify `agy plugin list --json` + `agy mcp list` + the two-turn check. |

## Diagnose a missing tool

1. Run `doro doctor` (with `--mcp-config <path>` or matching `--cap` / `--approval` flags) in the intended workspace. In the clean fixture its
   isolated MCP handshake, listing and two turns passed. It skipped the model
   and external host, while verifying `host_caps`, `approval`, `archive_scope`,
   and read-only `project_context` hints offline without launching downstream servers.
   Check launch flags and PATH separately. Without
   `doro` on PATH, strict agy validation failed even though it counted
   all three plugin components.
2. Compare registrations and the **enabled tool list**. Repeated Codex adds
   under one name yielded one registration. An alias exposed two connected
   copies. Immediately after `mcp remove doro_copy`, `mcp list --json`
   showed only the enabled `doro` registration, before any config rewrite.
   With `enabled = false`, the runtime listed `doro` as disabled with no
   tools. With `disabled_tools = ["run_code"]`, it stayed **connected with
   zero tools**. Rules and Skill remained visible in both cases. In agy,
   check `plugin list --json` for `enabled` alongside `mcp list`, which showed
   only standalone registrations. A separate `doro` entry coexisted with
   plugin `mode`.
3. Check task terms before calling. Direct stdio exposed `filesystem`,
   `subprocess` and `help.search` in both `run_code.description` and
   the server instructions exposed by the Go SDK's `InitializeResult()`.
   This checks the session metadata. The SDK can populate it from
   `server/discover` or an `initialize` response.
   With an unexecuted PATH stub, only adding
   `--cli "shopctl=金额格式化 format currency"` exposed those extra terms.
   Searches for `金额格式化` and `shopctl` each went from zero to one match.
   Codex showed the same description change and search results. Both reruns
   logged `instructions in status=absent` for each server listing `run_code`.
   This means `mcpServerStatus/list` omitted the `instructions` field. The
   probe reports `null`, `empty` and `nonempty` separately without logging
   the text. The rendered input lacked the task index. Model visibility
   remains unknown.

## Remaining manual checks

These checks used fresh processes. Compare existing and new sessions after
each change and record whether reload or restart was necessary. Check both
desktops and live Antigravity rule injection, Skill opening, server mapping
and enabled tools. An earlier `doro_mode` error alone cannot establish the
mapping. Mark tool retrieval, deferred loading and use of server instructions
unknown unless observed.

For [the comparison tasks](../verify/eval/README.md), vary naming, routing
and capability hints separately. Distinguish unavailable tools, missing
description terms, failed host retrieval, visible but unchosen tools and
in-window search failures. Record first choice, reuse, extra round trips
and correctness, including the single-file control. These offline checks
provide no model selection rate.
