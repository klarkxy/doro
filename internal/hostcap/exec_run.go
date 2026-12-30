package hostcap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

const (
	defaultExecMaxOutput = 4 * 1024 * 1024  // 4 MiB per stream
	hardExecMaxOutput    = 32 * 1024 * 1024 // 32 MiB per stream
	execProcessWaitDelay = 2 * time.Second
)

func (w *workspace) execModule() map[string]any {
	return map[string]any{
		"run": mode.NewHostFunc(mode.HostFuncOptions{
			Name: "exec.run", Description: execRunUsage, Detail: execRunHelp(), CaptureContext: w.captureChildContext,
		}, debuglog.Measure("exec.run", w.execRun)),
		"start": mode.NewHostFunc(mode.HostFuncOptions{
			Name: "exec.start", Description: execStartUsage, Detail: execBGHelp("exec.start"), CaptureContext: w.captureChildContext,
		}, debuglog.Measure("exec.start", w.execStart)),
		"status": mode.NewHostFunc(mode.HostFuncOptions{
			Name: "exec.status", Description: execStatusUsage, Detail: execBGHelp("exec.status"),
		}, w.execStatus),
		"logs": mode.NewHostFunc(mode.HostFuncOptions{
			Name: "exec.logs", Description: execLogsUsage, Detail: execBGHelp("exec.logs"),
		}, w.execLogs),
		"waitReady": mode.NewHostFunc(mode.HostFuncOptions{
			Name: "exec.waitReady", Description: execWaitReadyUsage, Detail: execBGHelp("exec.waitReady"),
		}, w.execWaitReady),
		"waitExit": mode.NewHostFunc(mode.HostFuncOptions{
			Name: "exec.waitExit", Description: execWaitExitUsage, Detail: execBGHelp("exec.waitExit"),
		}, w.execWaitExit),
		"stop": mode.NewHostFunc(mode.HostFuncOptions{
			Name: "exec.stop", Description: execStopUsage, Detail: execBGHelp("exec.stop"),
		}, debuglog.Measure("exec.stop", w.execStop)),
		"restart": mode.NewHostFunc(mode.HostFuncOptions{
			Name: "exec.restart", Description: execRestartUsage, Detail: execBGHelp("exec.restart"),
		}, debuglog.Measure("exec.restart", w.execRestart)),
		"list": mode.NewHostFunc(mode.HostFuncOptions{
			Name: "exec.list", Description: execListUsage, Detail: execBGHelp("exec.list"),
		}, w.execList),
	}
}

func (w *workspace) execRun(ctx context.Context, args []any) (any, error) {
	endExec := w.beginExec()
	defer endExec()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx = w.withActiveCWD(ctx)
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: exec.run(cmd, args?, opts?) requires cmd", mode.ErrInvalidArgument)
	}
	cmdName, ok := args[0].(string)
	if !ok || strings.TrimSpace(cmdName) == "" {
		return nil, fmt.Errorf("%w: exec.run cmd must be a non-empty string", mode.ErrInvalidArgument)
	}

	var cmdArgs []string
	if len(args) >= 2 && args[1] != nil {
		rawSlice, ok := args[1].([]any)
		if !ok {
			return nil, fmt.Errorf("%w: exec.run args must be an array of strings", mode.ErrInvalidArgument)
		}
		cmdArgs = make([]string, len(rawSlice))
		for i, item := range rawSlice {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("%w: exec.run args[%d] must be a string", mode.ErrInvalidArgument, i)
			}
			cmdArgs[i] = s
		}
	}

	cwdAbs := w.guard.EffectiveCWD(ctx)
	var timeout time.Duration
	hasExplicitTimeout := false
	maxOutput := defaultExecMaxOutput
	var stdinText string
	quiet := false
	var envOverrides map[string]any
	var rawSecretEnv map[string]any

	if len(args) >= 3 && args[2] != nil {
		opts, ok := args[2].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: exec.run opts must be an object", mode.ErrInvalidArgument)
		}
		if v, exists := opts["cwd"]; exists && v != nil {
			cwdStr, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("%w: exec.run opts.cwd must be a string", mode.ErrInvalidArgument)
			}
			resolvedCwd, displayCwd, err := w.guard.ResolvePathCtx(ctx, cwdStr, true)
			if err != nil {
				return nil, err
			}
			fi, err := os.Stat(resolvedCwd)
			if err != nil || !fi.IsDir() {
				return nil, fmt.Errorf("exec cwd %q is not an existing directory", displayCwd)
			}
			cwdAbs = resolvedCwd
		}
		if v, exists := opts["env"]; exists && v != nil {
			m, ok := v.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%w: exec.run opts.env must be an object mapping variable names to strings or null", mode.ErrInvalidArgument)
			}
			envOverrides = m
		}
		if v, exists := opts["secretEnv"]; exists && v != nil {
			m, ok := v.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%w: exec.run opts.secretEnv must be an object mapping variable names to secret refs or handles", mode.ErrInvalidArgument)
			}
			rawSecretEnv = m
		}
		if v, exists := opts["timeoutMs"]; exists && v != nil {
			ms, err := toNonNegativeInt64(v, "timeoutMs")
			if err != nil {
				return nil, err
			}
			if ms > 0 {
				const maxTimeoutMs = int64(math.MaxInt64 / time.Millisecond)
				clamped := min(ms, maxTimeoutMs)
				timeout = time.Duration(clamped) * time.Millisecond
				hasExplicitTimeout = true
			}
		}
		if v, exists := opts["maxOutputBytes"]; exists && v != nil {
			n, err := toPositiveInt64(v, "maxOutputBytes")
			if err != nil {
				return nil, err
			}
			maxOutput = int(min(n, hardExecMaxOutput))
		}
		if v, exists := opts["stdin"]; exists && v != nil {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("%w: exec.run opts.stdin must be a string", mode.ErrInvalidArgument)
			}
			stdinText = s
		}
		if v, exists := opts["quiet"]; exists && v != nil {
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: exec.run opts.quiet must be a boolean", mode.ErrInvalidArgument)
			}
			quiet = b
		}
	}

	state := w.activeState(ctx)
	hostEnv := os.Environ()
	if w.secrets != nil {
		// Persist any host-level API credentials discovered in os.Environ() after
		// workspace creation onto both the registry-level scrubber and the active
		// WindowState scrubber (if distinct) so both current-generation file reads
		// and future generations reusing WindowState keep redacting rotated keys,
		// without copying window-private secrets onto w.secrets.
		w.secrets.AddFromEnv(hostEnv)
	}
	if state != nil && state.Secrets() != nil && state.Secrets() != w.secrets {
		state.Secrets().AddFromEnv(hostEnv)
	}
	liveScrubber := w.liveSecrets(ctx)
	scrubber := liveScrubber.current()
	childState, err := state.ApplyCommandEnvOverrides(envOverrides, scrubber)
	if err != nil {
		return nil, err
	}
	secretValues, secretEnvNames, err := w.resolveSecretEnv(ctx, rawSecretEnv, scrubber)
	if err != nil {
		if rh := receipts.FromContext(ctx).Attempt(receipts.KindExecRun, true, commandBasename(cmdName)); rh != nil {
			rh.MarkDenied(receiptErrorCategory(err, "secret_forbidden"), err.Error())
		}
		return nil, err
	}

	resolvedCmd := resolveCommandPath(cmdName, cwdAbs, childState, scrubber)
	execTarget := cmdName
	if resolvedCmd != "" {
		execTarget = resolvedCmd
	}

	cmdBase := commandBasename(cmdName)
	rh := receipts.FromContext(ctx).Attempt(receipts.KindExecRun, true, cmdBase)
	if err := w.checkApproval(ctx, approval.Action{
		Kind:           approval.ActionExecRun,
		Mutating:       true,
		OutOfWorkspace: w.isOutOfWorkspace(cwdAbs),
		Target:         cmdBase,
		Detail:         formatExecApprovalDetail(w.safeDisplayExecTarget(ctx, execTarget), cmdArgs, w.safeDisplayDir(ctx, cwdAbs), scrubber),
		SecretEnvNames: secretEnvNames,
		BoundaryNote:   execBoundaryNote,
	}, rh); err != nil {
		return nil, err
	}

	if resolvedCmd == "" && (!hasPathSeparator(cmdName) || runtime.GOOS == "windows") {
		notFoundErr := &exec.Error{Name: cmdName, Err: exec.ErrNotFound}
		safeCmd := scrubber.RedactOverlapping(cmdName)
		msg := scrubber.RedactOverlapping(notFoundErr.Error())
		rh.MarkFailed("not_found", msg, &receipts.CommandMeta{Command: cmdBase, ArgCount: len(cmdArgs)})
		if hint := unixBuiltinHint(cmdName, w.fsAccess); hint != "" {
			return nil, fmt.Errorf("exec %q failed: %s (hint: %s)", safeCmd, msg, hint)
		}
		return nil, fmt.Errorf("exec %q failed: %s", safeCmd, msg)
	}
	if runtime.GOOS == "windows" {
		if err := ValidateBatchArgs(cmdName, resolvedCmd, cmdArgs); err != nil {
			rh.MarkDenied("invalid_argument", err.Error())
			return nil, err
		}
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if hasExplicitTimeout {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	// Build child env from per-window isolated env merged with any single-command
	// overrides (never mutating live process.env or host os.Environ), preserving
	// inherited recursion-guard markers and always scrubbing doro API keys before
	// injecting any explicitly authorized single-command secretEnv dev secrets.
	windowEnv := preserveInheritedNestingEnv(childState.Environ(), state.Environ())

	cmd := exec.CommandContext(runCtx, execTarget, cmdArgs...)
	if resolvedCmd != "" && len(cmd.Args) > 0 {
		cmd.Args[0] = cmdName
	}
	if runtime.GOOS == "windows" {
		if err := ValidateBatchArgs(cmdName, cmd.Path, cmdArgs); err != nil {
			rh.MarkDenied("invalid_argument", err.Error())
			return nil, err
		}
	}
	cmd.Dir = cwdAbs
	cmd.Env = injectSecretEnv(liveScrubber.current().ScrubEnv(w.childEnv(windowEnv)), secretValues, state.CaseFold())
	cmd.WaitDelay = execProcessWaitDelay

	procTree := prepareProcessTree(cmd)

	captureLimit := func() int {
		lookahead := liveScrubber.current().MaxSecretLen()
		return min(maxOutput+lookahead, hardExecMaxOutput+lookahead)
	}
	stdoutBuf := &limitedBuffer{liveLimit: captureLimit}
	stderrBuf := &limitedBuffer{liveLimit: captureLimit}

	var stdoutStream, stderrStream *redactingStreamWriter
	if w.onExecOutput != nil && !quiet {
		stdoutStream = newLiveRedactingStreamWriter("stdout", maxOutput, liveScrubber, w.onExecOutput)
		stderrStream = newLiveRedactingStreamWriter("stderr", maxOutput, liveScrubber, w.onExecOutput)
		cmd.Stdout = io.MultiWriter(stdoutBuf, stdoutStream)
		cmd.Stderr = io.MultiWriter(stderrBuf, stderrStream)
	} else {
		cmd.Stdout = stdoutBuf
		cmd.Stderr = stderrBuf
	}
	if stdinText != "" {
		cmd.Stdin = strings.NewReader(stdinText)
	}

	rh.MarkStarted(&receipts.CommandMeta{Command: cmdBase, ArgCount: len(cmdArgs)})
	start := time.Now()
	started := false
	if startErr := cmd.Start(); startErr != nil {
		procTree.close(false)
		err = startErr
	} else {
		started = true
		_ = procTree.afterStart()
		err = cmd.Wait()
		procTree.close(runCtx.Err() != nil)
	}
	durationMs := time.Since(start).Milliseconds()

	// Capture the execution outcome once. Re-read the live scrubber and converge
	// if another Build registers a new secret while finalizing stdout/stderr or
	// flushing live streams so stdout, stderr, and any start error share a
	// consistent up-to-date scrubber snapshot.
	stopErr := runCtx.Err()
	var (
		stdoutStr       string
		stdoutTruncated bool
		stderrStr       string
		stderrTruncated bool
		flushed         bool
	)
	flushStreams := func(stdoutTrunc, stderrTrunc bool) {
		if flushed {
			return
		}
		if stdoutStream != nil {
			stdoutStream.Flush(stdoutTrunc)
		}
		if stderrStream != nil {
			stderrStream.Flush(stderrTrunc)
		}
		flushed = true
	}
	const maxFinalizeRedactionRetries = 16
	stabilized := false
	for range maxFinalizeRedactionRetries {
		if ctx.Err() != nil {
			flushStreams(true, true)
			return nil, ctx.Err()
		}
		sc, verBefore := liveScrubber.currentWithVersion()
		stdoutStr, stdoutTruncated = finalizeExecStream(stdoutBuf, maxOutput, sc, stopErr != nil)
		stderrStr, stderrTruncated = finalizeExecStream(stderrBuf, maxOutput, sc, stopErr != nil)
		flushStreams(stdoutTruncated || stopErr != nil, stderrTruncated || stopErr != nil)
		if liveScrubber.sourceVersionSum() == verBefore {
			stabilized = true
			break
		}
	}
	if !stabilized {
		// Fail closed on unconfirmed output while preserving the command's
		// exit/timeout receipt semantics.
		if stdoutBuf.hasOutput() {
			stdoutStr = ""
			stdoutTruncated = true
		}
		if stderrBuf.hasOutput() {
			stderrStr = ""
			stderrTruncated = true
		}
	}

	if hasExplicitTimeout && errors.Is(stopErr, context.DeadlineExceeded) && ctx.Err() == nil {
		// Once the OS process started, a timeout leaves external side effects
		// unconfirmed; leave the receipt in StatusStarted so Finalize records
		// StatusUnknown + HasUnknownWrite=true (or MarkFailed only if Start never ran).
		if !started {
			ec := -1
			rh.MarkFailed("timeout", "command timed out before start", &receipts.CommandMeta{
				Command:   cmdBase,
				ArgCount:  len(cmdArgs),
				ExitCode:  &ec,
				TimedOut:  true,
				Truncated: stdoutTruncated || stderrTruncated,
			})
		}
		return map[string]any{
			"exitCode":        int64(-1),
			"stdout":          stdoutStr,
			"stderr":          stderrStr,
			"stdoutTruncated": stdoutTruncated,
			"stderrTruncated": stderrTruncated,
			"timedOut":        true,
			"durationMs":      durationMs,
		}, nil
	}
	if ctx.Err() != nil {
		// Leave started receipts non-terminal so turn Finalize(true) marks them
		// StatusUnknown + HasUnknownWrite=true instead of masking as StatusFailed.
		if !started {
			rh.MarkFailed("canceled", ctx.Err().Error(), &receipts.CommandMeta{
				Command:   cmdBase,
				ArgCount:  len(cmdArgs),
				Truncated: stdoutTruncated || stderrTruncated,
			})
		}
		return nil, ctx.Err()
	}

	exitCode := int64(0)
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = int64(exitErr.ExitCode())
		} else {
			errScrubber := liveScrubber.current()
			safeCmd := errScrubber.Redact(cmdName)
			msg := errScrubber.Redact(err.Error())
			rh.MarkFailed("exec_error", msg, &receipts.CommandMeta{Command: cmdBase, ArgCount: len(cmdArgs)})
			if errors.Is(err, exec.ErrNotFound) {
				if hint := unixBuiltinHint(cmdName, w.fsAccess); hint != "" {
					return nil, fmt.Errorf("exec %q failed: %s (hint: %s)", safeCmd, msg, hint)
				}
			}
			return nil, fmt.Errorf("exec %q failed: %s", safeCmd, msg)
		}
	}

	ec := int(exitCode)
	cmdMeta := &receipts.CommandMeta{
		Command:   cmdBase,
		ArgCount:  len(cmdArgs),
		ExitCode:  &ec,
		Truncated: stdoutTruncated || stderrTruncated,
	}
	if exitCode != 0 {
		rh.MarkFailed("non_zero_exit", fmt.Sprintf("exit status %d", ec), cmdMeta)
	} else {
		rh.MarkCompleted(nil, cmdMeta)
	}

	return map[string]any{
		"exitCode":        exitCode,
		"stdout":          stdoutStr,
		"stderr":          stderrStr,
		"stdoutTruncated": stdoutTruncated,
		"stderrTruncated": stderrTruncated,
		"timedOut":        false,
		"durationMs":      durationMs,
	}, nil
}

func resolveCommandPath(cmdName, cwdAbs string, state *WindowState, scrubber *secrets.SecretScrubber) string {
	if state == nil {
		return ""
	}
	return lookupCommand(cmdName, cwdAbs, func(key string) (string, bool) {
		return state.EnvGetFiltered(key, scrubber)
	})
}

// hasPathSeparator reports whether name contains an OS path separator
// ('/' on Unix; '/' or '\' on Windows). On Unix, '\' is a valid filename
// character and must not bypass PATH lookup into the current working directory.
func hasPathSeparator(name string) bool {
	return hasPathSeparatorForOS(name, runtime.GOOS)
}

func hasPathSeparatorForOS(name, goos string) bool {
	if goos == "windows" {
		return strings.ContainsAny(name, `/\`)
	}
	return strings.ContainsRune(name, '/')
}

// CommandOnStartupPath checks a declared bare name with the same absolute
// PATH entries and extension rules as exec.run, without starting a process.
func CommandOnStartupPath(name string) bool {
	return !hasPathSeparator(name) && lookupCommand(name, "", os.LookupEnv) != ""
}

func lookupCommand(cmdName, cwdAbs string, getenv func(string) (string, bool)) string {
	if strings.TrimSpace(cmdName) == "" {
		return ""
	}
	hasSep := hasPathSeparator(cmdName)
	if runtime.GOOS == "windows" {
		pathExt, _ := getenv("PATHEXT")
		if strings.TrimSpace(pathExt) == "" {
			pathExt = ".COM;.EXE;.BAT;.CMD"
		}
		var exts []string
		for _, e := range strings.Split(pathExt, ";") {
			e = strings.TrimSpace(e)
			if e == "" {
				continue
			}
			if !strings.HasPrefix(e, ".") {
				e = "." + e
			}
			exts = append(exts, e)
		}
		findWin := func(base string) string {
			if filepath.Ext(base) != "" {
				if fi, err := os.Stat(base); err == nil && !fi.IsDir() {
					return base
				}
			}
			for _, ext := range exts {
				cand := base + ext
				if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
					return cand
				}
			}
			return ""
		}
		if hasSep || filepath.VolumeName(cmdName) != "" {
			base := cmdName
			if !filepath.IsAbs(base) {
				base = filepath.Join(cwdAbs, base)
			}
			return findWin(base)
		}
		pathVal, ok := getenv("PATH")
		if !ok || strings.TrimSpace(pathVal) == "" {
			return ""
		}
		for _, dir := range filepath.SplitList(pathVal) {
			// Skip empty or relative PATH entries (such as ".") to preserve Go's
			// os/exec.ErrDot protection against workspace-planted executable hijacking.
			if dir == "" || !filepath.IsAbs(dir) {
				continue
			}
			if found := findWin(filepath.Join(dir, cmdName)); found != "" {
				return found
			}
		}
		return ""
	}

	// Unix: resolve explicit relative/absolute paths or search absolute window PATH dirs.
	isExec := func(p string) bool {
		fi, err := os.Stat(p)
		return err == nil && !fi.IsDir() && fi.Mode().Perm()&0o111 != 0
	}
	if hasSep {
		base := cmdName
		if !filepath.IsAbs(base) {
			base = filepath.Join(cwdAbs, base)
		}
		if isExec(base) {
			return base
		}
		return ""
	}
	pathVal, ok := getenv("PATH")
	if !ok || strings.TrimSpace(pathVal) == "" {
		return ""
	}
	for _, dir := range filepath.SplitList(pathVal) {
		// Skip empty or relative PATH entries (preserving os/exec.ErrDot protection).
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		cand := filepath.Join(dir, cmdName)
		if isExec(cand) {
			return cand
		}
	}
	return ""
}

// preserveInheritedNestingEnv strips any per-command override of DORO_NESTED /
// DORO_NESTING_DEPTH and restores the inherited pre-override markers so a
// command's temporary env override can never clear DORO_NESTED or lower depth.
// Uses secrets.IsProtectedInternalEnvVar (exact non-trimmed case-insensitive
// comparison) so ordinary env vars with surrounding whitespace remain overridable
// and subject to secret validation/scrubbing.
func preserveInheritedNestingEnv(merged, inherited []string) []string {
	out := make([]string, 0, len(merged)+2)
	for _, entry := range merged {
		if k, _, ok := strings.Cut(entry, "="); ok && secrets.IsProtectedInternalEnvVar(k) {
			continue
		}
		out = append(out, entry)
	}
	for _, entry := range inherited {
		if k, _, ok := strings.Cut(entry, "="); ok && secrets.IsProtectedInternalEnvVar(k) {
			out = append(out, entry)
		}
	}
	return out
}

// defaultNestedChildEnv provides fallback recursion-guard env markers when
// ApplyOptions.ChildEnv is not supplied by the caller.
func defaultNestedChildEnv(base []string) []string {
	depth := 0
	for _, entry := range base {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(k, "DORO_NESTING_DEPTH") {
			if d, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && d > depth {
				depth = d
			} else if strings.TrimSpace(v) != "" {
				depth = max(depth, 1)
			}
		} else if strings.EqualFold(k, "DORO_NESTED") && strings.TrimSpace(v) != "" && v != "0" && !strings.EqualFold(v, "false") {
			depth = max(depth, 1)
		}
	}
	out := make([]string, 0, len(base)+2)
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok && (strings.EqualFold(k, "DORO_NESTED") || strings.EqualFold(k, "DORO_NESTING_DEPTH")) {
			continue
		}
		out = append(out, entry)
	}
	out = append(out, "DORO_NESTED=1", "DORO_NESTING_DEPTH="+strconv.Itoa(depth+1))
	return out
}
