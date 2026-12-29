# Trust Mode (`--trust-mode` / YOLO Default), Guardrails & `HostCaps`

## Phase 1 (v0.1) Default: YOLO

Before interactive fine-grained approval (#17) and OS process/sandbox isolation (#5, #7) are implemented, `doro` executes JavaScript **in-process** with the host process's OS identity.

In Phase 1 (`v0.1`), the `doro` CLI defaults to **YOLO mode** (`--trust-mode=true` by default) so interactive Agent, `-p`, `doro mcp`, `--cap fs,exec` (and `fs` / `exec` / `env`), and `--mcp-server` work out of the box without blocking on permission ceremonies. Fine-grained permissions and approvals will be added incrementally in later releases.

- Even when you trust the model provider, **both model-generated JavaScript and untrusted file/tool outputs read by scripts can contain prompt injection**.
- Pass `--confirm` in Agent modes if you want an inline `y/n` prompt before each `run_code` invocation.
- Pass `--trust-mode=false` to explicitly refuse modes or capabilities that run untrusted code in-process. When `--cap` explicitly requests a trust-requiring capability (`fs` write, `exec`, or `env`), `--trust-mode=false` fails closed with exit code `2` (never silently degrades).
- Go package callers (`hostcap.Build`, `mcpserver.New`) still require explicit `TrustMode: true` in their structs when trust-requiring capabilities or downstream MCP servers are requested, so library embedders opt in deliberately.

## Matrix of Trust-Mode Policy (`--trust-mode=false` behavior)

| Mode / Capability | Default in CLI (v0.1) | Refused when `--trust-mode=false`? | Rationale |
| --- | --- | --- | --- |
| `doro` (interactive Agent) | Allowed (YOLO) | **Yes** | Runs model-generated JS in-process without isolation or approval |
| `doro -p "..."` (one-shot Agent) | Allowed (YOLO) | **Yes** | Runs model-generated JS in-process without isolation or approval |
| `doro mcp` | Allowed (YOLO) | **Yes** | Runs caller-supplied (typically another Agent's) JS in-process |
| `doro acp` | Allowed (YOLO) | **Yes** | Runs model-generated JS in-process via ACP without isolation |
| `doro run <file>` / `doro repl` (no model, no explicit `--cap` and no user-config `host_caps`) | Allowed (`fs,exec` under YOLO) | No (degrades to `none`; `doro run` retains base `process` without `env`) | Human-authored input/script; degrades only when neither `--cap` nor user-config `host_caps` explicitly requests trust-requiring capabilities (explicit user-config `host_caps` requiring trust mode fails closed with exit code `2`) |
| `--cap none` / `--cap fs:read` (in pure no-model `doro`/`repl`/`run`) | Allowed | No | Zero optional host capabilities (`doro run --cap none` still mounts base `process` without `process.env`) or read-only `PathGuard`-bounded `fs` + `workspace` |
| `--cap fs`, `--cap exec`, `--cap env` (in any mode) | Allowed (YOLO) | **Yes** | Registers local file mutation (`fs`), command execution (`exec`, `$`), or host environment (`process.env`); `exec` automatically implies `env` |
| `--mcp-server <name>=<endpoint>` (in any mode) | Allowed (YOLO) | **Yes** | Connects to downstream MCP servers and exposes external tools (`mcp`, `mcp/<n>`) |

## `HostCaps` Neutral Modules, Boundaries & Guardrails

Host capabilities are configured via `--cap` (repeatable or comma-separated) or JSON `host_caps` using five tokens (`none`, `fs:read`, `fs`, `exec`, `env`) normalized into **9 canonical combinations** (`fs` covers `fs:read`; `exec` automatically implies `env`; `none` must be standalone; legacy `--preset`, `"presets"`, `require("coding")`, and `require("readonly")` are removed with migration errors):

1. **Zero optional capabilities by default for Agent/MCP/ACP**: `doro -p`, `doro acp`, and `doro mcp` mount zero optional host modules unless configured via `--cap` / `host_caps`, `--modules-dir`, or `--mcp-server`. Mounted neutral modules (`fs`, `workspace` `{cd, pwd}`, `exec`, `$`, `process`) automatically expose matching `globalThis` shortcuts (`fs`, `glob`, `cd`, `pwd`, `exec`, `$`, `process`).
2. **Multi-workspace & optional strict confinement (`fs` / `workspace` / `exec` cwd)**:
   - Multiple workspaces can be configured via repeatable or comma-separated `--workdir` flags or `workdirs: [...]` in user-level configuration files; the first workspace is the primary working directory.
   - **Default (`--confine-workdir=false`)**: `fs.*` is not hard-locked to a single starting directory—relative paths resolve against each window's `cwd` (`workspace.cd()` / `workspace.pwd()`), and explicit cross-directory or absolute paths are permitted subject to sensitive-path guardrails.
   - **Opt-in strict confinement (`--confine-workdir` / `confine_workdir: true`)**: restricts all `fs.*` paths, `glob`, `workspace.cd()`, and `exec.run` `cwd` strictly to the **union** of configured workspaces, rejecting `..` traversals, outside absolute paths, and symlinks / Windows NTFS directory junctions that escape configured workspaces without leaking host parent paths.
3. **Sensitive path & file guardrails (`PathGuard`)**:
   - **Default write/edit/remove protection**:
     - `.git` / `.git/` internals at any directory depth (`builtin:git-internals`).
     - Critical OS system directories such as `C:\Windows`, `C:\Program Files`, `/etc`, `/System`, `/bin`, `/sbin`, `/usr/bin`, `/boot`, `/proc`, `/sys`, `/dev` (`builtin:system-dir`).
     - Configured workspace roots, ancestors of configured workspaces, the user's home directory, and filesystem roots cannot be removed; recursive directory removal inspects descendants (without following symlinks) and refuses if any protected file or directory would be deleted.
   - **Default read/write/edit/remove protection**:
     - `.env` and `.env.*` (`builtin:dotenv`), while explicitly allowing template files such as `.env.example`, `.env.sample`, `.env.template`, `.env.dist`, and `.env.*.example`.
     - Common credential and key paths: `~/.ssh/` (`builtin:ssh-credentials`), `~/.aws/` (`builtin:aws-credentials`), `~/.gnupg/` (`builtin:gnupg-credentials`), `~/.doro/config.json`, `<UserConfigDir>/doro/config.json`, and `.doro.json` at any depth (`builtin:doro-config`, allowing explicit templates such as `.doro.example.json` and `.doro.json.example`), cold session archives `~/.doro/sessions/` (`builtin:doro-sessions`), private keys `*.pem`, `*.key`, `*.p12`, `*.pfx`, `id_rsa`, `id_ed25519`, `id_ecdsa`, `id_dsa` (`builtin:private-key`), and `.netrc` / `_netrc` (`builtin:netrc`).
     - Symlinks and NTFS junctions (including dangling leaf symlinks pointing to non-existent targets) are resolved before guardrail evaluation so a symlink pointing to a protected target cannot bypass the rule. Windows drive-relative paths (`C:.env`) and NTFS Alternate Data Streams (`::$DATA`) are rejected.
   - **Extensible rules & workspace `.doro.json` hardening**: configuration supports `guardrails.protected_paths` (all operations), `guardrails.protected_write_paths` (mutating operations), and user-level `guardrails.allowed_paths` (explicit exceptions). Workspace `<WorkDir>/.doro.json` strictly rejects `host_caps`, `presets`, `trust_mode`, `mcp_servers`, `modules_dir`, `cli`, `mcp_hints`, `workdirs`, `confine_workdir`, and `guardrails.allowed_paths` across all entry points, and rejects `api_key` and `base_url` (including empty strings) in model-config-reading entry points so untrusted repositories cannot escalate capabilities, inject credentials, redirect authenticated LLM requests, or weaken confinement/guardrails. Refusal errors wrap `ErrPathGuardDenied` and identify the triggered rule without exposing secret values.
4. **Secrets v0.1 (`#81`)**:
   - `doro`'s own model API key environment variables (`DORO_API_KEY`, `ANTHROPIC_API_KEY`, `ANTHROPIC_AUTH_TOKEN`, `OPENAI_API_KEY`, `GEMINI_API_KEY`) are always stripped by name from `process.env` and child process environments (`exec.run`, `$`, and stdio `--mcp-server` subprocesses) while leaving unrelated environment variables intact.
   - Any registered `doro` API key literal of at least `8` bytes (`MinRedactSecretLen`) is also stripped by value from non-internal child env vars and redacted to `***` in `exec.run` stdout/stderr, `fs.read`/`fs.grep` outputs, and downstream MCP bridge outputs (shorter placeholder tokens such as `"1"` or `"test"` are stripped by reserved env var name only so they do not corrupt ordinary text or unrelated env vars).
   - In model-config-reading entry points, workspace `<WorkDir>/.doro.json` refuses `api_key` and `base_url` (including empty strings) and directs users to user-level config (`~/.doro/config.json` or `<UserConfigDir>/doro/config.json`), environment variables, or `--base-url` (non-model entry points such as `doro mcp` are unaffected).
   - **Personal gateway recommendation**: `doro` does **not** filter arbitrary sensitive content in conversations. For stronger credential isolation in v0.1, connect `doro` through a local personal gateway (such as `magpie`) so `doro` holds only a low-value local token and sensitive content filtering is handled by the gateway.
5. **Capability-layer safety valves (`#92`)**:
   - `fs.read`: default `4 MiB`, hard cap `32 MiB`; line-scan cap `64 MiB`; `fs.edit` cap `32 MiB`.
   - `fs.list`: default `2000` entries, hard cap `50000`.
   - `fs.grep`: default `500` items (cap `5000`), file-scan cap `20000` files, single-file scan cap `16 MiB`; respects `.gitignore` (including nested `.gitignore` and negation rules) by default (`noIgnore: true` disables `.gitignore`/`node_modules` filtering only and never bypasses `PathGuard` sensitive-path or workspace-confinement rules).
   - `exec.run`: executed directly without an implicit shell wrapper (`exec.CommandContext`); no hardcoded 5-minute ceiling (follows the outer context or explicit `timeoutMs`); stdout and stderr default to `4 MiB` per stream (capped at `32 MiB`) with explicit `stdoutTruncated` / `stderrTruncated` flags.
   - Downstream MCP bridge (`mcp`): default `16 MiB` result size valve (configurable).
   - Every child process automatically inherits recursion-guard markers (`DORO_NESTED=1` and incremented `DORO_NESTING_DEPTH`) so commands cannot accidentally spawn nested `doro` Agent loops unless `--allow-nested` is explicitly passed.

## Honest Scope Before Isolation (`#5`/`#7`) & Approval (`#17`)

In v0.1, **`fs.*` guardrails (`PathGuard`) are application-level protections inside the `doro` host process, not an OS sandbox**:

- Before process/sandbox isolation (#5, #7) and command-level interactive approval (#17) ship, **`exec.run` / `$` runs child commands with the host user's OS privileges** and is not kernel-confined. Whenever `exec` is enabled (including `fs:read,exec`), the window is **NOT** read-only: a child command can still mutate files, read files outside the workspace, or read user-level config files on disk.
- These `fs.*` guardrails and secret-scrubbing rules exist to prevent accidental leakage and hand-slip destruction (`.env`, `.git/`, system files, inherited API keys) and serve directly as the pre-classification rule base for #17 interactive approval.
