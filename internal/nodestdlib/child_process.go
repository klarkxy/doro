package nodestdlib

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/hostcap/capstate"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

const (
	defaultChildProcMaxOutput = 4 * 1024 * 1024  // 4 MiB per stream
	hardChildProcMaxOutput    = 32 * 1024 * 1024 // 32 MiB per stream
	childProcWaitDelay        = 2 * time.Second
)

type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.limit <= 0 {
		return len(p), nil
	}
	rem := b.limit - b.buf.Len()
	if rem <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > rem {
		_, _ = b.buf.Write(p[:rem])
		b.truncated = true
		return len(p), nil
	}
	_, _ = b.buf.Write(p)
	return len(p), nil
}

func buildChildProcessHostExports(opts Options) map[string]any {
	execEnabled := opts.HostCaps.Exec

	runHandler := func(ctx context.Context, args []any, syncMode bool) (any, error) {
		if !execEnabled {
			return nil, fmt.Errorf("ERR_DORO_CAPABILITY_DENIED: child_process requires --cap exec")
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(args) < 1 {
			return nil, fmt.Errorf("%w: child_process command must be a non-empty string", mode.ErrInvalidArgument)
		}
		file, ok := args[0].(string)
		if !ok || strings.TrimSpace(file) == "" {
			return nil, fmt.Errorf("%w: child_process command must be a non-empty string", mode.ErrInvalidArgument)
		}

		var cmdArgs []string
		if len(args) >= 2 && args[1] != nil {
			rawSlice, ok := args[1].([]any)
			if !ok {
				return nil, fmt.Errorf("%w: child_process args must be an array of strings", mode.ErrInvalidArgument)
			}
			cmdArgs = make([]string, len(rawSlice))
			for i, item := range rawSlice {
				s, ok := item.(string)
				if !ok {
					return nil, fmt.Errorf("%w: child_process args[%d] must be a string", mode.ErrInvalidArgument, i)
				}
				cmdArgs[i] = s
			}
		}

		var reqOpts map[string]any
		if len(args) >= 3 && args[2] != nil {
			m, ok := args[2].(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%w: child_process options must be an object", mode.ErrInvalidArgument)
			}
			reqOpts = m
		}

		return executeChildProcess(ctx, opts, file, cmdArgs, reqOpts, syncMode)
	}

	return map[string]any{
		"execEnabled": execEnabled,
		"execAsync": mode.NewFunc("child_process.execFile", func(ctx context.Context, args []any) (any, error) {
			return runHandler(ctx, args, false)
		}),
		"execSync": mode.NewSyncFunc("child_process.execFileSync", func(ctx context.Context, args []any) (any, error) {
			return runHandler(ctx, args, true)
		}),
	}
}

func resolveEffectiveGuard(opts Options, ws *capstate.WindowState) (*pathguard.PathGuard, error) {
	if opts.Guard != nil {
		return opts.Guard, nil
	}
	if ws != nil {
		if root := strings.TrimSpace(ws.CWD()); root != "" {
			return pathguard.NewPathGuard([]string{root}, opts.ConfineWorkDir, pathguard.PathGuardConfig{})
		}
	}
	return nil, nil
}

func resolveAndVerifyChildCWD(ctx context.Context, guard *pathguard.PathGuard, rawCWD string, confineWorkDir bool) (string, error) {
	if guard != nil {
		resolved, display, hops, err := guard.ResolvePathWithHopsCtx(ctx, rawCWD, true)
		if err != nil {
			return "", err
		}
		if err := guard.CheckOperationWithHops(pathguard.PathOpList, rawCWD, resolved, display, hops); err != nil {
			return "", err
		}
		fi, err := os.Stat(resolved)
		if err != nil || !fi.IsDir() {
			return "", fmt.Errorf("child_process cwd %q is not an existing directory", display)
		}
		if realPath, err := filepath.EvalSymlinks(resolved); err == nil && !sameCanonicalPath(realPath, resolved) {
			if err := guard.CheckOperationWithHops(pathguard.PathOpList, rawCWD, realPath, display, append(hops, resolved)); err != nil {
				return "", err
			}
			resolved = realPath
		}
		return filepath.Clean(resolved), nil
	}
	if confineWorkDir {
		return "", fmt.Errorf("ERR_DORO_CAPABILITY_DENIED: child_process options.cwd requires PathGuard when ConfineWorkDir is enabled")
	}
	abs, err := filepath.Abs(rawCWD)
	if err != nil {
		return "", err
	}
	fi, err := os.Stat(abs)
	if err != nil || !fi.IsDir() {
		return "", fmt.Errorf("child_process cwd %q is not an existing directory", rawCWD)
	}
	if realPath, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(realPath), nil
	}
	return filepath.Clean(abs), nil
}

func sameCanonicalPath(a, b string) bool {
	ca := filepath.Clean(a)
	cb := filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func boundedRedactedPreview(text string, scrubber *secrets.SecretScrubber, maxBytes int) string {
	s := strings.ReplaceAll(strings.ReplaceAll(text, "\r", " "), "\n", " ")
	if scrubber != nil {
		s = scrubber.RedactOverlapping(s)
	}
	if maxBytes > 0 && len(s) > maxBytes {
		cut := maxBytes
		for cut > 0 && (s[cut]&0xc0) == 0x80 {
			cut--
		}
		s = s[:cut] + "..."
	}
	return s
}

func executeChildProcess(
	ctx context.Context,
	opts Options,
	file string,
	cmdArgs []string,
	reqOpts map[string]any,
	syncMode bool,
) (map[string]any, error) {
	ws := activeWindowState(ctx, opts)

	// 1. Resolve effective PathGuard (falling back to WindowState's workspace root)
	// and validate CWD.
	guard, err := resolveEffectiveGuard(opts, ws)
	if err != nil {
		return nil, err
	}

	cwdAbs := ""
	if ws != nil {
		cwdAbs = ws.EffectiveCWD(ctx)
	} else if guard != nil {
		cwdAbs = guard.EffectiveCWD(ctx)
	}
	explicitCWD := ""
	if reqOpts != nil {
		if rawCwd, ok := reqOpts["cwd"]; ok && rawCwd != nil {
			cwdStr, ok := rawCwd.(string)
			if !ok {
				return nil, fmt.Errorf("%w: child_process options.cwd must be a string", mode.ErrInvalidArgument)
			}
			resolved, err := resolveAndVerifyChildCWD(ctx, guard, cwdStr, opts.ConfineWorkDir)
			if err != nil {
				return nil, err
			}
			explicitCWD = cwdStr
			cwdAbs = resolved
		}
	}

	// 2. Parse timeout, maxBuffer, stdin input, and shell mode.
	var timeout time.Duration
	maxOutput := opts.MaxExecOutputBytes
	var stdinText string
	useShell := false

	if reqOpts != nil {
		if v, ok := reqOpts["timeout"]; ok && v != nil {
			ms, err := toNonNegativeInt64(v, "timeout")
			if err != nil {
				return nil, err
			}
			if ms > 0 {
				const maxMs = int64(math.MaxInt64 / time.Millisecond)
				timeout = time.Duration(min(ms, maxMs)) * time.Millisecond
			}
		}
		if v, ok := reqOpts["maxBuffer"]; ok && v != nil {
			n, err := toNonNegativeInt64(v, "maxBuffer")
			if err != nil {
				return nil, err
			}
			if n > 0 {
				maxOutput = int(min(n, hardChildProcMaxOutput))
			}
		}
		if v, ok := reqOpts["input"]; ok && v != nil {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("%w: child_process options.input must be a string", mode.ErrInvalidArgument)
			}
			stdinText = s
		}
		if v, ok := reqOpts["shell"]; ok && v != nil {
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: child_process options.shell must be a boolean", mode.ErrInvalidArgument)
			}
			useShell = b
		}
	}

	// 3. Build merged secret scrubber (host env + opts.Scrubber + ws.Vault().Scrubber())
	// and clean subprocess environment.
	scrubber := effectiveScrubber(ws, opts.Scrubber)

	var baseEnv []string
	if ws != nil {
		baseEnv = ws.Environ()
	} else {
		baseEnv = os.Environ()
	}

	if reqOpts != nil {
		if rawEnv, ok := reqOpts["env"]; ok && rawEnv != nil {
			envMap, ok := rawEnv.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%w: child_process options.env must be an object", mode.ErrInvalidArgument)
			}
			custom := make([]string, 0, len(envMap))
			for k, val := range envMap {
				if val == nil {
					continue
				}
				if isHiddenEnvName(k, ws, opts) {
					continue
				}
				sv := fmt.Sprint(val)
				if strings.ContainsRune(k, '=') || strings.ContainsRune(k, '\x00') || strings.ContainsRune(sv, '\x00') {
					return nil, fmt.Errorf("%w: invalid child_process env entry", mode.ErrInvalidArgument)
				}
				if !secrets.IsProtectedInternalEnvVar(k) && scrubber.MatchesValue(sv) {
					return nil, fmt.Errorf("%w: refusing to pass registered secret in child_process env", mode.ErrInvalidArgument)
				}
				custom = append(custom, k+"="+sv)
			}
			baseEnv = custom
		}
	}

	// Strip any hidden env var names from baseEnv (e.g. --secret-env / Vault) before ScrubEnv.
	filteredEnv := make([]string, 0, len(baseEnv))
	for _, entry := range baseEnv {
		k, _, ok := strings.Cut(entry, "=")
		if !ok || isHiddenEnvName(k, ws, opts) {
			continue
		}
		filteredEnv = append(filteredEnv, entry)
	}
	if opts.ChildEnv != nil {
		filteredEnv = opts.ChildEnv(filteredEnv)
	}
	cleanEnv := scrubber.ScrubEnv(filteredEnv)

	// 4. Record receipt attempt & enforce dispatch-time approval with unspoofable target/detail.
	shellBin := "/bin/sh"
	if runtime.GOOS == "windows" {
		shellBin = "cmd.exe"
	}
	var cmdBase, detail string
	if useShell {
		fullCmd := file
		if len(cmdArgs) > 0 {
			fullCmd = file + " " + strings.Join(cmdArgs, " ")
		}
		cmdBase = shellBin
		detail = fmt.Sprintf("child_process shell=true (%s): %s", shellBin, boundedRedactedPreview(fullCmd, scrubber, 240))
	} else {
		cmdBase = commandBasenameSafe(file)
		preview := file
		if len(cmdArgs) > 0 {
			preview = file + " " + strings.Join(cmdArgs, " ")
		}
		detail = fmt.Sprintf("child_process %s", boundedRedactedPreview(preview, scrubber, 240))
	}
	rh := receipts.FromContext(ctx).Attempt(receipts.KindExecRun, true, cmdBase)

	eng := approval.FromContext(ctx)
	if eng == nil && ws != nil {
		eng = ws.ApprovalEngine()
	}
	if eng == nil {
		eng = opts.Approval
	}

	outOfWorkspace := false
	if guard != nil && cwdAbs != "" {
		_, within := guard.MatchRoot(cwdAbs)
		outOfWorkspace = !within
	}

	act := approval.Action{
		Kind:           approval.ActionExecRun,
		Mutating:       true,
		OutOfWorkspace: outOfWorkspace,
		Target:         cmdBase,
		Detail:         detail,
	}

	// Never block/deadlock the JS event loop on interactive confirmation during sync calls.
	if syncMode && eng != nil && eng.Mode != approval.ModeYOLO {
		if eng.Mode == approval.ModeReadOnly {
			rh.MarkDenied("approval_denied", "readonly approval policy denies subprocess execution")
			return nil, fmt.Errorf("ERR_DORO_CAPABILITY_DENIED: %w", approval.ErrDenied)
		}
		rh.MarkDenied("sync_approval_required", "synchronous child_process call cannot prompt for interactive approval")
		return nil, fmt.Errorf("ERR_DORO_SYNC_APPROVAL_REQUIRED: synchronous child_process call requires interactive approval; use async execFile/spawn instead")
	}

	if err := eng.Check(ctx, act, rh); err != nil {
		return nil, err
	}

	// 4b. Post-approval TOCTOU re-verification of CWD.
	if explicitCWD != "" {
		reverified, err := resolveAndVerifyChildCWD(ctx, guard, explicitCWD, opts.ConfineWorkDir)
		if err != nil {
			rh.MarkDenied("cwd_invalid", err.Error())
			return nil, err
		}
		if !sameCanonicalPath(cwdAbs, reverified) {
			msg := "ERR_DORO_CONFLICT: child_process cwd changed during approval"
			rh.MarkDenied("cwd_changed", msg)
			return nil, errors.New(msg)
		}
		cwdAbs = reverified
	} else if guard != nil && cwdAbs != "" {
		reverified, err := resolveAndVerifyChildCWD(ctx, guard, cwdAbs, opts.ConfineWorkDir)
		if err != nil {
			rh.MarkDenied("cwd_invalid", err.Error())
			return nil, err
		}
		cwdAbs = reverified
	}

	// 5. Execute bounded command.
	runCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	var cmd *exec.Cmd
	if useShell {
		fullCmd := file
		if len(cmdArgs) > 0 {
			fullCmd = file + " " + strings.Join(cmdArgs, " ")
		}
		if runtime.GOOS == "windows" {
			cmd = exec.CommandContext(runCtx, "cmd.exe", "/d", "/s", "/c", fullCmd)
		} else {
			cmd = exec.CommandContext(runCtx, "/bin/sh", "-c", fullCmd)
		}
	} else {
		cmd = exec.CommandContext(runCtx, file, cmdArgs...)
		if runtime.GOOS == "windows" {
			if err := capstate.ValidateBatchArgs(file, cmd.Path, cmdArgs); err != nil {
				rh.MarkDenied("invalid_argument", err.Error())
				return nil, err
			}
		}
	}
	if cwdAbs != "" {
		cmd.Dir = cwdAbs
	}
	cmd.Env = cleanEnv
	cmd.WaitDelay = childProcWaitDelay

	stdoutBuf := &limitedBuffer{limit: maxOutput}
	stderrBuf := &limitedBuffer{limit: maxOutput}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf
	if stdinText != "" {
		cmd.Stdin = strings.NewReader(stdinText)
	}

	rh.MarkStarted(&receipts.CommandMeta{Command: cmdBase, ArgCount: len(cmdArgs)})
	runErr := cmd.Run()

	stdoutStr := scrubber.RedactOverlapping(stdoutBuf.buf.String())
	stderrStr := scrubber.RedactOverlapping(stderrBuf.buf.String())
	timedOut := timeout > 0 && errors.Is(runCtx.Err(), context.DeadlineExceeded)
	truncated := stdoutBuf.truncated || stderrBuf.truncated

	exitCode := 0
	errCode := ""
	errMsg := ""
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			exitCode = exitErr.ExitCode()
			errMsg = scrubber.RedactOverlapping(fmt.Sprintf("Command failed: %s (exit code %d)", cmdBase, exitCode))
		} else if errors.Is(runErr, exec.ErrNotFound) || errors.Is(runErr, os.ErrNotExist) {
			exitCode = -1
			errCode = "ENOENT"
			errMsg = scrubber.RedactOverlapping(fmt.Sprintf("spawn %s ENOENT", cmdBase))
		} else if timedOut {
			exitCode = -1
			errCode = "ETIMEDOUT"
			errMsg = scrubber.RedactOverlapping(fmt.Sprintf("Command timed out: %s", cmdBase))
		} else {
			exitCode = -1
			errMsg = scrubber.RedactOverlapping(runErr.Error())
		}
	}

	ec := exitCode
	meta := &receipts.CommandMeta{
		Command:   cmdBase,
		ArgCount:  len(cmdArgs),
		ExitCode:  &ec,
		TimedOut:  timedOut,
		Truncated: truncated,
	}
	if runErr != nil {
		cat := "exec_failed"
		if errCode == "ENOENT" {
			cat = "not_found"
		} else if timedOut {
			cat = "timeout"
		}
		rh.MarkFailed(cat, errMsg, meta)
	} else {
		rh.MarkCompleted(nil, meta)
	}

	return map[string]any{
		"stdout":    stdoutStr,
		"stderr":    stderrStr,
		"status":    int64(exitCode),
		"timedOut":  timedOut,
		"truncated": truncated,
		"errCode":   errCode,
		"errMsg":    errMsg,
	}, nil
}

func commandBasenameSafe(cmd string) string {
	cleaned := strings.TrimSpace(cmd)
	cleaned = strings.ReplaceAll(cleaned, `\`, `/`)
	idx := strings.LastIndexByte(cleaned, '/')
	if idx >= 0 && idx+1 < len(cleaned) {
		return cleaned[idx+1:]
	}
	return cleaned
}

func toNonNegativeInt64(v any, field string) (int64, error) {
	switch n := v.(type) {
	case int64:
		if n < 0 {
			return 0, fmt.Errorf("%w: %s must be non-negative", mode.ErrInvalidArgument, field)
		}
		return n, nil
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || math.Trunc(n) != n {
			return 0, fmt.Errorf("%w: %s must be a non-negative integer", mode.ErrInvalidArgument, field)
		}
		return int64(n), nil
	default:
		return 0, fmt.Errorf("%w: %s must be a non-negative integer", mode.ErrInvalidArgument, field)
	}
}

const childProcessJS = `"use strict";
const host = require("doro/internal/nodestdlib/child_process");
const EventEmitter = require("events");
const { Readable } = require("stream");
const util = require("util");

function makeCapDenied(fnName) {
  const err = new Error("child_process." + fnName + " requires --cap exec");
  err.code = "ERR_DORO_CAPABILITY_DENIED";
  return err;
}

function makeUnsupported(fnName) {
  const err = new Error("child_process." + fnName + " is not supported in doro");
  err.code = "ERR_DORO_UNSUPPORTED";
  return err;
}

function normalizeHostError(err) {
  if (!(err instanceof Error)) {
    err = new Error(String(err));
  }
  const msg = String(err.message || "");
  if (msg.indexOf("ERR_DORO_CAPABILITY_DENIED") !== -1) {
    err.code = "ERR_DORO_CAPABILITY_DENIED";
  } else if (msg.indexOf("ERR_DORO_SYNC_APPROVAL_REQUIRED") !== -1) {
    err.code = "ERR_DORO_SYNC_APPROVAL_REQUIRED";
  } else if (msg.indexOf("ERR_DORO_CONFLICT") !== -1) {
    err.code = "ERR_DORO_CONFLICT";
  }
  return err;
}

function makeExecResultError(res) {
  const err = new Error(res.errMsg || ("Command failed with exit code " + res.status));
  err.code = res.errCode || res.status;
  err.status = res.status;
  err.stdout = res.stdout;
  err.stderr = res.stderr;
  err.killed = Boolean(res.timedOut);
  return err;
}

function normalizeExecFileArgs(file, args, options, callback) {
  let argList = [];
  let opts = {};
  let cb = null;
  if (typeof args === "function") {
    cb = args;
  } else if (Array.isArray(args)) {
    argList = args.map(String);
    if (typeof options === "function") {
      cb = options;
    } else {
      if (options && typeof options === "object") opts = options;
      if (typeof callback === "function") cb = callback;
    }
  } else if (args && typeof args === "object") {
    opts = args;
    if (typeof options === "function") cb = options;
  }
  return { file: String(file), argList, opts, cb };
}

function assertNonEmptyCommand(val, fnName) {
  if (typeof val !== "string" || val.length === 0) {
    const err = new TypeError("child_process." + fnName + ' "file" argument must be a non-empty string');
    err.code = "ERR_INVALID_ARG_TYPE";
    throw err;
  }
  return val;
}

function normalizeHostOpts(opts, forceShell) {
  const out = {};
  if (opts && typeof opts === "object") {
    if (opts.cwd !== undefined) out.cwd = String(opts.cwd);
    if (opts.env !== undefined) out.env = opts.env;
    if (opts.timeout !== undefined) out.timeout = opts.timeout;
    if (opts.maxBuffer !== undefined) out.maxBuffer = opts.maxBuffer;
    if (opts.input !== undefined) out.input = typeof opts.input === "string" ? opts.input : new TextDecoder().decode(opts.input);
    if (typeof opts.shell === "string") {
      const err = new Error("child_process custom shell path is not supported in doro");
      err.code = "ERR_DORO_UNSUPPORTED";
      throw err;
    }
    if (opts.shell === true) out.shell = true;
  }
  if (forceShell) out.shell = true;
  return out;
}

function encodeOutput(str, encoding) {
  if (!encoding || encoding === "utf8" || encoding === "utf-8") return str;
  if (encoding === "buffer") {
    if (typeof globalThis.Buffer === "function" && typeof globalThis.Buffer.from === "function") {
      return globalThis.Buffer.from(str, "utf8");
    }
    return new TextEncoder().encode(str);
  }
  return str;
}

function execFile(file, args, options, callback) {
  const parsed = normalizeExecFileArgs(file, args, options, callback);
  const child = new EventEmitter();
  child.pid = undefined;
  child.killed = false;
  child.kill = function kill() { child.killed = true; return false; };

  if (!host.execEnabled) {
    const err = makeCapDenied("execFile");
    if (parsed.cb) {
      queueMicrotask(function () { parsed.cb(err, "", ""); });
      return child;
    }
    throw err;
  }
  assertNonEmptyCommand(file, "execFile");

  const enc = parsed.opts && parsed.opts.encoding;
  const hostOpts = normalizeHostOpts(parsed.opts, false);
  host.execAsync(parsed.file, parsed.argList, hostOpts).then(
    function (res) {
      const stdout = encodeOutput(res.stdout || "", enc);
      const stderr = encodeOutput(res.stderr || "", enc);
      if (res.errMsg) {
        const err = makeExecResultError(res);
        if (parsed.cb) parsed.cb(err, stdout, stderr);
        else child.emit("error", err);
      } else {
        if (parsed.cb) parsed.cb(null, stdout, stderr);
      }
      child.emit("exit", res.status, null);
      child.emit("close", res.status, null);
    },
    function (rawErr) {
      const err = normalizeHostError(rawErr);
      if (parsed.cb) parsed.cb(err, "", "");
      else child.emit("error", err);
    }
  );
  return child;
}

execFile[util.promisify.custom] = function execFilePromisified(file, args, options) {
  const parsed = normalizeExecFileArgs(file, args, options, null);
  if (!host.execEnabled) {
    return Promise.reject(makeCapDenied("execFile"));
  }
  const enc = parsed.opts && parsed.opts.encoding;
  const hostOpts = normalizeHostOpts(parsed.opts, false);
  return host.execAsync(parsed.file, parsed.argList, hostOpts).then(
    function (res) {
      const stdout = encodeOutput(res.stdout || "", enc);
      const stderr = encodeOutput(res.stderr || "", enc);
      if (res.errMsg) {
        const err = makeExecResultError(res);
        err.stdout = stdout;
        err.stderr = stderr;
        throw err;
      }
      return { stdout, stderr };
    },
    function (rawErr) {
      throw normalizeHostError(rawErr);
    }
  );
};

function execFileSync(file, args, options) {
  if (!host.execEnabled) {
    throw makeCapDenied("execFileSync");
  }
  assertNonEmptyCommand(file, "execFileSync");
  let argList = [];
  let opts = {};
  if (Array.isArray(args)) {
    argList = args.map(String);
    if (options && typeof options === "object") opts = options;
  } else if (args && typeof args === "object") {
    opts = args;
  }
  let res;
  try {
    res = host.execSync(String(file), argList, normalizeHostOpts(opts, false));
  } catch (rawErr) {
    throw normalizeHostError(rawErr);
  }
  if (res.errMsg) {
    throw makeExecResultError(res);
  }
  const enc = opts && opts.encoding;
  return encodeOutput(res.stdout || "", enc || "buffer");
}

function exec(command, options, callback) {
  let opts = {};
  let cb = null;
  if (typeof options === "function") {
    cb = options;
  } else {
    if (options && typeof options === "object") opts = options;
    if (typeof callback === "function") cb = callback;
  }
  const child = new EventEmitter();
  child.pid = undefined;
  child.killed = false;
  child.kill = function kill() { child.killed = true; return false; };

  if (!host.execEnabled) {
    const err = makeCapDenied("exec");
    if (cb) {
      queueMicrotask(function () { cb(err, "", ""); });
      return child;
    }
    throw err;
  }
  const enc = opts && opts.encoding;
  host.execAsync(String(command), [], normalizeHostOpts(opts, true)).then(
    function (res) {
      const stdout = encodeOutput(res.stdout || "", enc);
      const stderr = encodeOutput(res.stderr || "", enc);
      if (res.errMsg) {
        const err = makeExecResultError(res);
        if (cb) cb(err, stdout, stderr);
        else child.emit("error", err);
      } else {
        if (cb) cb(null, stdout, stderr);
      }
      child.emit("exit", res.status, null);
      child.emit("close", res.status, null);
    },
    function (rawErr) {
      const err = normalizeHostError(rawErr);
      if (cb) cb(err, "", "");
      else child.emit("error", err);
    }
  );
  return child;
}

exec[util.promisify.custom] = function execPromisified(command, options) {
  if (!host.execEnabled) {
    return Promise.reject(makeCapDenied("exec"));
  }
  const opts = options && typeof options === "object" ? options : {};
  const enc = opts.encoding;
  return host.execAsync(String(command), [], normalizeHostOpts(opts, true)).then(
    function (res) {
      const stdout = encodeOutput(res.stdout || "", enc);
      const stderr = encodeOutput(res.stderr || "", enc);
      if (res.errMsg) {
        const err = makeExecResultError(res);
        err.stdout = stdout;
        err.stderr = stderr;
        throw err;
      }
      return { stdout, stderr };
    },
    function (rawErr) {
      throw normalizeHostError(rawErr);
    }
  );
};

function execSync(command, options) {
  if (!host.execEnabled) {
    throw makeCapDenied("execSync");
  }
  assertNonEmptyCommand(command, "execSync");
  const opts = options && typeof options === "object" ? options : {};
  let res;
  try {
    res = host.execSync(String(command), [], normalizeHostOpts(opts, true));
  } catch (rawErr) {
    throw normalizeHostError(rawErr);
  }
  if (res.errMsg) {
    throw makeExecResultError(res);
  }
  return encodeOutput(res.stdout || "", opts.encoding || "buffer");
}

function spawn(command, args, options) {
  if (!host.execEnabled) {
    throw makeCapDenied("spawn");
  }
  assertNonEmptyCommand(command, "spawn");
  let argList = [];
  let opts = {};
  if (Array.isArray(args)) {
    argList = args.map(String);
    if (options && typeof options === "object") opts = options;
  } else if (args && typeof args === "object") {
    opts = args;
  }
  const child = new EventEmitter();
  child.stdout = new Readable({ read() {} });
  child.stderr = new Readable({ read() {} });
  child.stdin = null;
  child.pid = undefined;
  child.exitCode = null;
  child.signalCode = null;
  child.killed = false;
  child.kill = function kill() { child.killed = true; return false; };

  host.execAsync(String(command), argList, normalizeHostOpts(opts, Boolean(opts.shell))).then(
    function (res) {
      if (res.stdout) child.stdout.push(res.stdout);
      child.stdout.push(null);
      if (res.stderr) child.stderr.push(res.stderr);
      child.stderr.push(null);
      if (res.errCode === "ENOENT") {
        child.emit("error", makeExecResultError(res));
      }
      child.exitCode = res.status;
      child.emit("exit", res.status, null);
      child.emit("close", res.status, null);
    },
    function (rawErr) {
      child.stdout.push(null);
      child.stderr.push(null);
      child.emit("error", normalizeHostError(rawErr));
      child.emit("close", null, null);
    }
  );
  return child;
}

function spawnSync(command, args, options) {
  if (!host.execEnabled) {
    throw makeCapDenied("spawnSync");
  }
  assertNonEmptyCommand(command, "spawnSync");
  let argList = [];
  let opts = {};
  if (Array.isArray(args)) {
    argList = args.map(String);
    if (options && typeof options === "object") opts = options;
  } else if (args && typeof args === "object") {
    opts = args;
  }
  let res;
  try {
    res = host.execSync(String(command), argList, normalizeHostOpts(opts, Boolean(opts.shell)));
  } catch (rawErr) {
    throw normalizeHostError(rawErr);
  }
  const enc = opts && opts.encoding;
  const stdout = encodeOutput(res.stdout || "", enc || "buffer");
  const stderr = encodeOutput(res.stderr || "", enc || "buffer");
  return {
    pid: 0,
    output: [null, stdout, stderr],
    stdout,
    stderr,
    status: res.status >= 0 ? res.status : null,
    signal: res.timedOut ? "SIGTERM" : null,
    error: res.errCode ? makeExecResultError(res) : undefined,
  };
}

function fork() {
  if (!host.execEnabled) {
    throw makeCapDenied("fork");
  }
  throw makeUnsupported("fork");
}

module.exports = {
  execFile,
  execFileSync,
  exec,
  execSync,
  spawn,
  spawnSync,
  fork,
};
`
