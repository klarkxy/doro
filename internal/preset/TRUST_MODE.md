# Trust Mode (`--trust-mode`) & `coding` Preset

## Why `--trust-mode` exists

Before interactive approval (#17) and process/sandbox isolation (#5, #7) are implemented, `doro` executes JavaScript **in-process** with the host process's OS identity.

Even when you trust the model provider, **both model-generated JavaScript and untrusted file/tool outputs read by scripts can contain prompt injection**. A script running with `--preset coding` or `--mcp-server` can modify workspace files, run local CLI tools, or invoke downstream MCP tools without per-call confirmation.

Passing `--trust-mode` explicitly acknowledges that you are running in a trusted environment without isolation or per-call approval.

## Matrix of Trust-Mode Requirements

| Mode / Capability | Requires `--trust-mode`? | Rationale |
| --- | --- | --- |
| `doro` (interactive Agent) | **Yes** | Runs model-generated JS in-process without isolation or approval |
| `doro -p "..."` (one-shot Agent) | **Yes** | Runs model-generated JS in-process without isolation or approval |
| `doro mcp` | **Yes** | Runs caller-supplied (typically another Agent's) JS in-process |
| `doro run <file>` (zero modules) | No | Human-authored script, zero host capabilities |
| `doro repl` (zero modules) | No | Human-authored input, zero host capabilities |
| `--preset coding` (in any mode) | **Yes** | Registers workspace file writes and local command execution (`fs`, `exec`, `coding`) |
| `--mcp-server <name>=<endpoint>` (in any mode) | **Yes** | Connects to downstream MCP servers and exposes external tools (`mcp`, `mcp/<name>`) |

## `coding` Preset Boundaries

Activating `--preset coding --trust-mode` registers three modules (`require("fs")`, `require("exec")`, and `require("coding")`):

1. **Zero modules by default**: without `--preset coding`, `require("fs")`, `require("exec")`, and `require("coding")` fail with `capability not found`.
2. **Workspace confinement (`fs`)**:
   - All paths are strictly confined to `--workdir` (defaulting to current working directory).
   - Relative `..` traversals, host absolute paths outside the workspace, and symlinks/junctions pointing outside the workspace are rejected without leaking host parent paths.
   - `.git` is protected against accidental `write`, `edit`, and `remove`, and workspace root cannot be removed.
3. **Bounded command execution (`exec`)**:
   - Commands are executed directly without an implicit shell wrapper (`exec.CommandContext`).
   - `cwd` is confined to the workspace; `timeoutMs` defaults to 30s (capped at 5m); `stdout` and `stderr` are truncated at `maxOutputBytes` (default 64 KiB, capped at 256 KiB) with explicit `stdoutTruncated` / `stderrTruncated` flags.
   - Every child process automatically inherits recursion-guard markers (`DORO_NESTED=1` and incremented `DORO_NESTING_DEPTH`) so commands cannot accidentally spawn nested `doro` Agent loops unless `--allow-nested` is explicitly passed.
