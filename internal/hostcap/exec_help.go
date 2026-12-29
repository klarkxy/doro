package hostcap

import (
	"fmt"

	"github.com/klarkxy/doro/mode"
)

func execRunHelp() string {
	return fmt.Sprintf(`Start a local subprocess directly, without shell expansion. Requires trusted host access. Commands can modify files and other host state.
cmd is a nonempty executable name or path. args defaults to [] and must contain strings. Pass [] before options. cwd defaults to the window directory. env optionally overrides/adds (string) or deletes (null) variables for this command only, merged onto the window env snapshot without mutating process.env or archive, and participates in PATH/PATHEXT lookup and secret/nesting checks. secretEnv optionally passes authorized developer secrets (by seeded dev-secret env name or opaque SecretHandle) to this single subprocess only (doro model API keys are strictly forbidden). stdin defaults to empty text. quiet defaults to false and suppresses live streaming when true.
timeoutMs defaults to 0 (no extra deadline, turn cancellation still applies). An explicit timeout returns timedOut: true and exitCode: -1. Nonzero exits resolve with exitCode. Launch errors reject.
maxOutputBytes is a positive per-stream budget (default %d bytes, clamped to %d). Check stdoutTruncated and stderrTruncated before parsing a returned result.
The host separately limits the estimated size of the whole return object, including both streams and metadata (mode.Session default %d MiB, configurable). Exceeding it rejects the call even after a successful exit. No result or flags reach JS. If safe to rerun, request less output or fetch it in batches.
%s
Example: await require("exec").run("git", ["--version"], {timeoutMs: 5000})`,
		defaultExecMaxOutput, hardExecMaxOutput, mode.DefaultMaxInputBytes>>20, resultBudgetHelp)
}

func execBGHelp(name string) string {
	switch name {
	case "exec.start":
		return `Start a long-lived background process (e.g. local dev server) owned by this window/VM generation. Outlives the current turn and is automatically reaped with its entire process tree on stop, reset, archive, or window close. Supports { cwd?, env?, secretEnv?, stdin?, maxLogBytes? }.
Example: const srv = await require("exec").start("go", ["run", "./cmd/devsrv"])`
	case "exec.status":
		return `Return the current ProcessInfo snapshot (status, pid, exitCode, byte counts, nextCursor) for a background process id in this window.`
	case "exec.logs":
		return `Read bounded, UTF-8-safe, secret-redacted stdout/stderr chunks from a background process. Options: { after?, stream?: "all"|"stdout"|"stderr", maxBytes?, tailLines? }. Advance after using res.nextCursor for incremental polling.`
	case "exec.waitReady":
		return `Wait until a background process satisfies a log pattern/regex, loopback TCP port, or loopback HTTP(S) URL probe, or exits early, or times out. Timeout sets timedOut: true and NEVER stops the process. Non-loopback hosts/URLs are rejected.
Example: await require("exec").waitReady(srv.id, { pattern: "READY", timeoutMs: 10000 })`
	case "exec.waitExit":
		return `Wait until a background process exits or timeoutMs elapses. Timeout sets timedOut: true and NEVER stops the process.`
	case "exec.stop":
		return `Stop a background process and its entire OS process tree cleanly (SIGTERM + graceMs -> SIGKILL on Unix; Job Object termination on Windows). Idempotent.`
	case "exec.restart":
		return `Stop a background process (if still running) and start a fresh instance returning a new handle id.`
	case "exec.list":
		return `List all tracked background processes owned by the current window/VM generation.`
	default:
		return ""
	}
}

func dollarHelp() *mode.PackageHelp {
	const parseHelp = `$.parse(strings, values) -> string[] splits a template into argv without starting a process. Supply literal segments and interpolated values separately.
Example: require("$").parse(["git ", ""], ["--version"])`
	return &mode.PackageHelp{
		Summary: "Tagged template for local commands via exec.run (no shell). Supports .env(), .secretEnv(), .nothrow(), .quiet(), .timeout(), .stdin(), .text(), .lines(), .json(), .bytes() and $.parse.",
		Detail: "Use const $ = require(\"$\") and await $`${cmd} ${args}`. Scalars stay in one argument. Unquoted, whitespace-separated arrays expand into arguments. Backslashes are literal. No glob or shell expansion.\n" +
			fmt.Sprintf(`The first await, .then(), .catch(), .finally() or output helper starts a local subprocess with trusted host access. It may modify host state. Chain options first: .env(vars) merges temporary string overrides or null deletions for this command without mutating process.env, .secretEnv(vars) passes authorized developer secrets (by seeded dev-secret env name or SecretHandle; model keys forbidden) to this command only, .quiet() suppresses live output, .stdin(text) supplies input, .timeout(ms) sets an extra deadline (default 0). Nonzero exits and timeouts reject with ProcessError unless .nothrow() is set. Launch errors still reject.
Await yields {exitCode, stdout, stderr, stdoutTruncated, stderrTruncated, timedOut, durationMs}. Check both truncation flags (default %d bytes per stream). See help("function:exec:run") for custom limits.
On the wrapper, await .text(), .lines(), .json() or .bytes() for stdout as text, lines, parsed JSON or UTF-8 bytes. On the resolved result these helpers are synchronous.
%s`, defaultExecMaxOutput, parseHelp) +
			"\nExample: const $ = require(\"$\"); await $`git --version`.quiet().text()",
		Members: map[string]string{"parse": parseHelp},
	}
}
