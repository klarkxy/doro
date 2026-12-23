# Trust Mode (`--trust-mode` / YOLO Default) & `coding` Preset

## Phase 1 (v0.1) Default: YOLO

Before interactive fine-grained approval (#17) and process/sandbox isolation (#5, #7) are implemented, `doro` executes JavaScript **in-process** with the host process's OS identity.

In Phase 1 (`v0.1`), the `doro` CLI defaults to **YOLO mode** (`--trust-mode=true` by default) so interactive Agent, `-p`, `doro mcp`, `doro acp` (planned, #54), `--preset coding`, and `--mcp-server` work out of the box without blocking on permission ceremonies. Fine-grained permissions and approvals will be added incrementally in later releases.

- Even when you trust the model provider, **both model-generated JavaScript and untrusted file/tool outputs read by scripts can contain prompt injection**.
- Pass `--confirm` in Agent modes if you want an inline `y/n` prompt before each `run_code` invocation.
- Pass `--trust-mode=false` to explicitly refuse modes or capabilities that run untrusted code in-process.
- Go package callers (`preset.Registry.Build`, `mcpserver.New`) still require explicit `TrustMode: true` in their structs so library embedders opt in deliberately.

## Matrix of Trust-Mode Policy (`--trust-mode=false` behavior)

| Mode / Capability | Default in CLI (v0.1) | Refused when `--trust-mode=false`? | Rationale |
| --- | --- | --- | --- |
| `doro` (interactive Agent) | Allowed (YOLO) | **Yes** | Runs model-generated JS in-process without isolation or approval |
| `doro -p "..."` (one-shot Agent) | Allowed (YOLO) | **Yes** | Runs model-generated JS in-process without isolation or approval |
| `doro mcp` | Allowed (YOLO) | **Yes** | Runs caller-supplied (typically another Agent's) JS in-process |
| `doro run <file>` (zero modules) | Allowed | No | Human-authored script, zero host capabilities |
| `doro repl` (zero modules) | Allowed | No | Human-authored input, zero host capabilities |
| `--preset coding` (in any mode) | Allowed (YOLO) | **Yes** | Registers workspace file writes and local command execution (`fs`, `exec`, `coding`) |
| `--mcp-server <name>=<endpoint>` (in any mode) | Allowed (YOLO) | **Yes** | Connects to downstream MCP servers and exposes external tools (`mcp`, `mcp/<n>`) |

## `coding` Preset Boundaries

Activating `--preset coding` registers three modules (`require("fs")`, `require("exec")`, and `require("coding")`):

1. **Zero modules by default**: without `--preset coding`, `require("fs")`, `require("exec")`, and `require("coding")` fail with `capability not found`.
2. **Workspace confinement (`fs`)**:
   - All paths are strictly confined to `--workdir` (defaulting to current working directory).
   - Relative `..` traversals, host absolute paths outside the workspace, and symlinks/junctions pointing outside the workspace are rejected without leaking host parent paths.
   - `.git` is protected against accidental `write`, `edit`, and `remove`, and workspace root cannot be removed.
3. **Bounded command execution (`exec`)**:
   - Commands are executed directly without an implicit shell wrapper (`exec.CommandContext`).
   - `cwd` is confined to the workspace; `timeoutMs` defaults to 30s (capped at 5m); `stdout` and `stderr` are truncated at `maxOutputBytes` (default 64 KiB, capped at 256 KiB) with explicit `stdoutTruncated` / `stderrTruncated` flags.
   - Every child process automatically inherits recursion-guard markers (`DORO_NESTED=1` and incremented `DORO_NESTING_DEPTH`) so commands cannot accidentally spawn nested `doro` Agent loops unless `--allow-nested` is explicitly passed.
