package hostcap

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/bgproc"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

const (
	execStartUsage     = "await exec.start(cmd, args?, { cwd?, env?, secretEnv?, stdin?, maxLogBytes? }?) -> ProcessInfo"
	execStatusUsage    = "await exec.status(id) -> ProcessInfo"
	execLogsUsage      = "await exec.logs(id, { after?, stream?, maxBytes?, tailLines? }?) -> { id, status, chunks, nextCursor, droppedBytes, truncated }"
	execWaitReadyUsage = "await exec.waitReady(id, { pattern?, regex?, stream?, after?, port?, host?, url?, timeoutMs? }) -> { ready, status, matched?, exitCode?, timedOut, elapsedMs, nextCursor }"
	execWaitExitUsage  = "await exec.waitExit(id, { timeoutMs? }?) -> ProcessInfo & { timedOut }"
	execStopUsage      = "await exec.stop(id, { graceMs? }?) -> ProcessInfo"
	execRestartUsage   = "await exec.restart(id, { graceMs? }?) -> ProcessInfo"
	execListUsage      = "await exec.list() -> ProcessInfo[]"
)

func (w *workspace) execStart(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx = w.withActiveCWD(ctx)
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: exec.start(cmd, args?, opts?) requires cmd", mode.ErrInvalidArgument)
	}
	cmdName, ok := args[0].(string)
	if !ok || strings.TrimSpace(cmdName) == "" {
		return nil, fmt.Errorf("%w: exec.start cmd must be a non-empty string", mode.ErrInvalidArgument)
	}

	var cmdArgs []string
	if len(args) >= 2 && args[1] != nil {
		rawSlice, ok := args[1].([]any)
		if !ok {
			return nil, fmt.Errorf("%w: exec.start args must be an array of strings", mode.ErrInvalidArgument)
		}
		cmdArgs = make([]string, len(rawSlice))
		for i, item := range rawSlice {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("%w: exec.start args[%d] must be a string", mode.ErrInvalidArgument, i)
			}
			cmdArgs[i] = s
		}
	}

	cwdAbs := w.guard.EffectiveCWD(ctx)
	var envOverrides map[string]any
	var rawSecretEnv map[string]any
	var stdinText string
	var maxLogBytes int

	if len(args) >= 3 && args[2] != nil {
		opts, ok := args[2].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: exec.start opts must be an object", mode.ErrInvalidArgument)
		}
		if v, exists := opts["cwd"]; exists && v != nil {
			cwdStr, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("%w: exec.start opts.cwd must be a string", mode.ErrInvalidArgument)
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
				return nil, fmt.Errorf("%w: exec.start opts.env must be an object mapping variable names to strings or null", mode.ErrInvalidArgument)
			}
			envOverrides = m
		}
		if v, exists := opts["secretEnv"]; exists && v != nil {
			m, ok := v.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%w: exec.start opts.secretEnv must be an object mapping variable names to secret refs or handles", mode.ErrInvalidArgument)
			}
			rawSecretEnv = m
		}
		if v, exists := opts["stdin"]; exists && v != nil {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("%w: exec.start opts.stdin must be a string", mode.ErrInvalidArgument)
			}
			stdinText = s
		}
		if v, exists := opts["maxLogBytes"]; exists && v != nil {
			n, err := toPositiveInt(v, "maxLogBytes")
			if err != nil {
				return nil, err
			}
			maxLogBytes = n
		}
	}

	bgMgr := w.activeBGProc(ctx)
	if bgMgr == nil {
		return nil, bgproc.ErrManagerClosed
	}

	state := w.activeState(ctx)
	// Register shared Build model keys in place on this window's bgproc scrubber
	// before WaitReady pattern/regex probes can inspect logs, without mutating w.secrets.
	if state != nil && state.secrets != nil {
		w.registerModelKeysInto(state.secrets)
	}
	scrubber := w.activeSecrets(ctx).Clone()
	scrubber.AddFromEnv(os.Environ())
	childState, err := state.applyCommandEnvOverrides(envOverrides, scrubber)
	if err != nil {
		return nil, err
	}
	secretValues, secretEnvNames, err := w.resolveSecretEnv(ctx, rawSecretEnv, scrubber)
	if err != nil {
		if rh := receipts.FromContext(ctx).Attempt(receipts.KindExecStart, true, commandBasename(cmdName)); rh != nil {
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
	rh := receipts.FromContext(ctx).Attempt(receipts.KindExecStart, true, cmdBase)
	if err := w.checkApproval(ctx, approval.Action{
		Kind:           approval.ActionExecStart,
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
			return nil, fmt.Errorf("exec.start %q failed: %s (hint: %s)", safeCmd, msg, hint)
		}
		return nil, fmt.Errorf("exec.start %q failed: %s", safeCmd, msg)
	}
	if runtime.GOOS == "windows" {
		if err := ValidateBatchArgs(cmdName, execTarget, cmdArgs); err != nil {
			rh.MarkDenied("invalid_argument", err.Error())
			return nil, err
		}
	}

	windowEnv := preserveInheritedNestingEnv(childState.Environ(), state.Environ())
	childEnv := injectSecretEnv(scrubber.ScrubEnv(w.childEnv(windowEnv)), secretValues, state.caseFold)

	rh.MarkStarted(&receipts.CommandMeta{Command: cmdBase, ArgCount: len(cmdArgs)})
	info, err := bgMgr.Start(ctx, bgproc.StartSpec{
		Command:        execTarget,
		DisplayCommand: cmdBase,
		Args:           cmdArgs,
		CWD:            cwdAbs,
		Env:            childEnv,
		Stdin:          stdinText,
		MaxLogBytes:    maxLogBytes,
	})
	if err != nil {
		safeErr := w.sanitizeBGError(ctx, scrubber, "exec.start", cmdBase, err)
		rh.MarkFailed(receiptErrorCategory(err, "exec_error"), safeErr.Error(), &receipts.CommandMeta{
			Command:  cmdBase,
			ArgCount: len(cmdArgs),
		})
		return nil, safeErr
	}
	state.recordBGSecretNames(info.ID, secretEnvNames)
	rh.MarkCompleted(nil, &receipts.CommandMeta{
		Command:   cmdBase,
		ArgCount:  len(cmdArgs),
		ProcessID: info.ID,
	})
	return w.bgInfoToJSMap(ctx, info), nil
}

func (w *workspace) execStatus(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id, err := parseBGProcID("exec.status", args)
	if err != nil {
		return nil, err
	}
	if err := w.checkApproval(ctx, approval.Action{
		Kind:     approval.ActionFSRead,
		Mutating: false,
		Target:   id,
		Detail:   fmt.Sprintf("exec.status %s", id),
	}, nil); err != nil {
		return nil, err
	}
	bgMgr := w.activeBGProc(ctx)
	if bgMgr == nil {
		return nil, bgproc.ErrManagerClosed
	}
	info, err := bgMgr.Status(id)
	if err != nil {
		return nil, w.sanitizeBGError(ctx, w.activeSecrets(ctx), "exec.status", id, err)
	}
	return w.bgInfoToJSMap(ctx, info), nil
}

func (w *workspace) execLogs(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id, err := parseBGProcID("exec.logs", args)
	if err != nil {
		return nil, err
	}
	var opts bgproc.LogsOptions
	if len(args) >= 2 && args[1] != nil {
		m, ok := args[1].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: exec.logs opts must be an object", mode.ErrInvalidArgument)
		}
		if v, exists := m["after"]; exists && v != nil {
			n, err := toNonNegativeInt64(v, "after")
			if err != nil {
				return nil, err
			}
			opts.After = n
		}
		if v, exists := m["stream"]; exists && v != nil {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("%w: stream must be a string", mode.ErrInvalidArgument)
			}
			opts.Stream = s
		}
		if v, exists := m["maxBytes"]; exists && v != nil {
			n, err := toPositiveInt(v, "maxBytes")
			if err != nil {
				return nil, err
			}
			opts.MaxBytes = n
		}
		if v, exists := m["tailLines"]; exists && v != nil {
			n, err := toNonNegativeInt(v, "tailLines")
			if err != nil {
				return nil, err
			}
			opts.TailLines = n
		}
	}

	if err := w.checkApproval(ctx, approval.Action{
		Kind:     approval.ActionFSRead,
		Mutating: false,
		Target:   id,
		Detail:   fmt.Sprintf("exec.logs %s", id),
	}, nil); err != nil {
		return nil, err
	}
	bgMgr := w.activeBGProc(ctx)
	if bgMgr == nil {
		return nil, bgproc.ErrManagerClosed
	}
	scrubber := w.activeSecrets(ctx)
	res, err := bgMgr.LogsWithScrubber(id, opts, scrubber)
	if err != nil {
		return nil, w.sanitizeBGError(ctx, scrubber, "exec.logs", id, err)
	}
	chunks := make([]any, len(res.Chunks))
	for i, ch := range res.Chunks {
		text := ch.Text
		if scrubber != nil {
			text = scrubber.RedactOverlapping(text)
		}
		chunks[i] = map[string]any{
			"seq":       ch.Seq,
			"stream":    ch.Stream,
			"text":      text,
			"timestamp": ch.Timestamp.UTC().Format(time.RFC3339Nano),
		}
	}
	return map[string]any{
		"id":           res.ID,
		"status":       string(res.Status),
		"chunks":       chunks,
		"nextCursor":   res.NextCursor,
		"droppedBytes": res.DroppedBytes,
		"truncated":    res.Truncated,
	}, nil
}

func (w *workspace) execWaitReady(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id, err := parseBGProcID("exec.waitReady", args)
	if err != nil {
		return nil, err
	}
	if len(args) < 2 || args[1] == nil {
		return nil, fmt.Errorf("%w: exec.waitReady(id, opts) requires opts", mode.ErrInvalidArgument)
	}
	m, ok := args[1].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: exec.waitReady opts must be an object", mode.ErrInvalidArgument)
	}

	var opts bgproc.WaitReadyOptions
	if v, exists := m["pattern"]; exists && v != nil {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%w: pattern must be a string", mode.ErrInvalidArgument)
		}
		opts.Pattern = s
	}
	if v, exists := m["regex"]; exists && v != nil {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%w: regex must be a string", mode.ErrInvalidArgument)
		}
		opts.Regex = s
	}
	if v, exists := m["stream"]; exists && v != nil {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%w: stream must be a string", mode.ErrInvalidArgument)
		}
		opts.Stream = s
	}
	if v, exists := m["after"]; exists && v != nil {
		n, err := toNonNegativeInt64(v, "after")
		if err != nil {
			return nil, err
		}
		opts.After = n
	}
	if v, exists := m["port"]; exists && v != nil {
		n, err := toPositiveInt(v, "port")
		if err != nil {
			return nil, err
		}
		opts.Port = n
	}
	if v, exists := m["host"]; exists && v != nil {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%w: host must be a string", mode.ErrInvalidArgument)
		}
		opts.Host = s
	}
	if v, exists := m["url"]; exists && v != nil {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%w: url must be a string", mode.ErrInvalidArgument)
		}
		opts.URL = s
	}
	if v, exists := m["timeoutMs"]; exists && v != nil {
		ms, err := toNonNegativeInt64(v, "timeoutMs")
		if err != nil {
			return nil, err
		}
		if ms > 0 {
			const maxMs = int64(math.MaxInt64 / time.Millisecond)
			opts.Timeout = time.Duration(min(ms, maxMs)) * time.Millisecond
		}
	}

	bgMgr := w.activeBGProc(ctx)
	if bgMgr == nil {
		return nil, bgproc.ErrManagerClosed
	}
	scrubber := w.activeSecrets(ctx)

	hasNetProbe := opts.Port > 0 || strings.TrimSpace(opts.URL) != ""
	if hasNetProbe {
		var probeTargets []string
		if opts.Port > 0 {
			host := strings.TrimSpace(opts.Host)
			if host == "" {
				host = "127.0.0.1"
			}
			probeTargets = append(probeTargets, fmt.Sprintf("tcp://%s:%d", host, opts.Port))
		}
		if u := strings.TrimSpace(opts.URL); u != "" {
			probeTargets = append(probeTargets, u)
		}
		targetStr := strings.Join(probeTargets, ", ")
		if scrubber != nil {
			targetStr = scrubber.RedactOverlapping(targetStr)
		}
		if err := w.checkApproval(ctx, approval.Action{
			Kind:         approval.ActionKind("exec.waitReady"),
			Mutating:     false,
			Target:       targetStr,
			Detail:       fmt.Sprintf("exec.waitReady network probe for %s -> %s", id, targetStr),
			BoundaryNote: "readiness probe initiates loopback TCP/HTTP requests",
		}, nil); err != nil {
			return nil, err
		}
	} else {
		if err := w.checkApproval(ctx, approval.Action{
			Kind:     approval.ActionFSRead,
			Mutating: false,
			Target:   id,
			Detail:   fmt.Sprintf("exec.waitReady log watch on %s", id),
		}, nil); err != nil {
			return nil, err
		}
	}

	res, err := bgMgr.WaitReadyWithScrubber(ctx, id, opts, scrubber)
	if err != nil {
		return nil, w.sanitizeBGError(ctx, scrubber, "exec.waitReady", id, err)
	}
	out := map[string]any{
		"ready":      res.Ready,
		"status":     string(res.Status),
		"timedOut":   res.TimedOut,
		"elapsedMs":  res.ElapsedMs,
		"nextCursor": res.NextCursor,
	}
	if res.Matched != "" {
		matched := res.Matched
		if scrubber := w.activeSecrets(ctx); scrubber != nil {
			matched = scrubber.RedactOverlapping(matched)
		}
		out["matched"] = matched
	}
	if res.ExitCode != nil {
		out["exitCode"] = int64(*res.ExitCode)
	}
	return out, nil
}

func (w *workspace) execWaitExit(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id, err := parseBGProcID("exec.waitExit", args)
	if err != nil {
		return nil, err
	}
	var timeout time.Duration
	if len(args) >= 2 && args[1] != nil {
		switch v := args[1].(type) {
		case map[string]any:
			if rawMs, exists := v["timeoutMs"]; exists && rawMs != nil {
				ms, err := toNonNegativeInt64(rawMs, "timeoutMs")
				if err != nil {
					return nil, err
				}
				if ms > 0 {
					const maxMs = int64(math.MaxInt64 / time.Millisecond)
					timeout = time.Duration(min(ms, maxMs)) * time.Millisecond
				}
			}
		case int64, float64:
			ms, err := toNonNegativeInt64(v, "timeoutMs")
			if err != nil {
				return nil, err
			}
			if ms > 0 {
				const maxMs = int64(math.MaxInt64 / time.Millisecond)
				timeout = time.Duration(min(ms, maxMs)) * time.Millisecond
			}
		default:
			return nil, fmt.Errorf("%w: exec.waitExit opts must be an object or timeoutMs number", mode.ErrInvalidArgument)
		}
	}

	if err := w.checkApproval(ctx, approval.Action{
		Kind:     approval.ActionFSRead,
		Mutating: false,
		Target:   id,
		Detail:   fmt.Sprintf("exec.waitExit %s", id),
	}, nil); err != nil {
		return nil, err
	}
	bgMgr := w.activeBGProc(ctx)
	if bgMgr == nil {
		return nil, bgproc.ErrManagerClosed
	}
	info, timedOut, err := bgMgr.WaitExit(ctx, id, timeout)
	if err != nil {
		return nil, w.sanitizeBGError(ctx, w.activeSecrets(ctx), "exec.waitExit", id, err)
	}
	out := w.bgInfoToJSMap(ctx, info)
	out["timedOut"] = timedOut
	return out, nil
}

func (w *workspace) execStop(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id, err := parseBGProcID("exec.stop", args)
	if err != nil {
		return nil, err
	}
	grace, err := parseBGGrace(args)
	if err != nil {
		return nil, err
	}
	bgMgr := w.activeBGProc(ctx)
	if bgMgr == nil {
		return nil, bgproc.ErrManagerClosed
	}

	outOfWS := false
	detail := fmt.Sprintf("stop background process %s", id)
	if info, statErr := bgMgr.Status(id); statErr == nil {
		outOfWS = w.isOutOfWorkspace(info.CWD)
		detail = fmt.Sprintf("stop background process %s (%s)", id, info.Command)
	}
	rh := receipts.FromContext(ctx).Attempt(receipts.KindExecStop, true, id)
	if err := w.checkApproval(ctx, approval.Action{
		Kind:           approval.ActionExecStop,
		Mutating:       true,
		OutOfWorkspace: outOfWS,
		Target:         id,
		Detail:         detail,
	}, rh); err != nil {
		return nil, err
	}
	rh.MarkStarted(&receipts.CommandMeta{ProcessID: id})
	info, err := bgMgr.Stop(ctx, id, grace)
	if err != nil {
		safeErr := w.sanitizeBGError(ctx, w.activeSecrets(ctx), "exec.stop", id, err)
		rh.MarkFailed(receiptErrorCategory(err, "exec_error"), safeErr.Error(), &receipts.CommandMeta{ProcessID: id})
		return nil, safeErr
	}
	rh.MarkCompleted(nil, &receipts.CommandMeta{
		Command:   info.Command,
		ExitCode:  info.ExitCode,
		ProcessID: info.ID,
	})
	return w.bgInfoToJSMap(ctx, info), nil
}

func (w *workspace) execRestart(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id, err := parseBGProcID("exec.restart", args)
	if err != nil {
		return nil, err
	}
	grace, err := parseBGGrace(args)
	if err != nil {
		return nil, err
	}
	bgMgr := w.activeBGProc(ctx)
	if bgMgr == nil {
		return nil, bgproc.ErrManagerClosed
	}

	state := w.activeState(ctx)
	scrubber := w.activeSecrets(ctx)
	secretNames := state.getBGSecretNames(id)
	outOfWS := false
	detail := fmt.Sprintf("restart background process %s", id)
	if spec, specErr := bgMgr.Spec(id); specErr == nil {
		outOfWS = w.isOutOfWorkspace(spec.CWD)
		detail = fmt.Sprintf("restart %s: %s", id, formatExecApprovalDetail(w.safeDisplayExecTarget(ctx, spec.Command), spec.Args, w.safeDisplayDir(ctx, spec.CWD), scrubber))
	} else if info, statErr := bgMgr.Status(id); statErr == nil {
		outOfWS = w.isOutOfWorkspace(info.CWD)
		detail = fmt.Sprintf("restart background process %s (%s)", id, info.Command)
	}
	rh := receipts.FromContext(ctx).Attempt(receipts.KindExecRestart, true, id)
	if err := w.checkApproval(ctx, approval.Action{
		Kind:           approval.ActionExecRestart,
		Mutating:       true,
		OutOfWorkspace: outOfWS,
		Target:         id,
		Detail:         detail,
		SecretEnvNames: secretNames,
		BoundaryNote:   execBoundaryNote,
	}, rh); err != nil {
		return nil, err
	}
	rh.MarkStarted(&receipts.CommandMeta{ProcessID: id})
	info, err := bgMgr.Restart(ctx, id, grace, nil)
	if err != nil {
		safeErr := w.sanitizeBGError(ctx, w.activeSecrets(ctx), "exec.restart", id, err)
		rh.MarkFailed(receiptErrorCategory(err, "exec_error"), safeErr.Error(), &receipts.CommandMeta{ProcessID: id})
		return nil, safeErr
	}
	state.recordBGSecretNames(info.ID, secretNames)
	rh.MarkCompleted(nil, &receipts.CommandMeta{
		Command:   info.Command,
		ProcessID: info.ID,
	})
	return w.bgInfoToJSMap(ctx, info), nil
}

func (w *workspace) execList(ctx context.Context, _ []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := w.checkApproval(ctx, approval.Action{
		Kind:     approval.ActionFSRead,
		Mutating: false,
		Target:   "exec.list",
		Detail:   "exec.list",
	}, nil); err != nil {
		return nil, err
	}
	bgMgr := w.activeBGProc(ctx)
	if bgMgr == nil {
		return []any{}, nil
	}
	list := bgMgr.List()
	out := make([]any, len(list))
	for i, info := range list {
		out[i] = w.bgInfoToJSMap(ctx, info)
	}
	return out, nil
}

func parseBGProcID(fnName string, args []any) (string, error) {
	if len(args) < 1 {
		return "", fmt.Errorf("%w: %s(id) requires process id", mode.ErrInvalidArgument, fnName)
	}
	id, ok := args[0].(string)
	if !ok || strings.TrimSpace(id) == "" {
		return "", fmt.Errorf("%w: %s id must be a non-empty string", mode.ErrInvalidArgument, fnName)
	}
	return strings.TrimSpace(id), nil
}

func parseBGGrace(args []any) (time.Duration, error) {
	grace := bgproc.DefaultStopGrace
	if len(args) >= 2 && args[1] != nil {
		m, ok := args[1].(map[string]any)
		if !ok {
			return 0, fmt.Errorf("%w: opts must be an object", mode.ErrInvalidArgument)
		}
		if v, exists := m["graceMs"]; exists && v != nil {
			ms, err := toNonNegativeInt64(v, "graceMs")
			if err != nil {
				return 0, err
			}
			const maxMs = int64(math.MaxInt64 / time.Millisecond)
			grace = time.Duration(min(ms, maxMs)) * time.Millisecond
		}
	}
	return grace, nil
}

func (w *workspace) bgInfoToJSMap(ctx context.Context, info bgproc.Info) map[string]any {
	m := map[string]any{
		"id":                 info.ID,
		"pid":                int64(info.PID),
		"command":            info.Command,
		"cwd":                w.safeDisplayDir(ctx, info.CWD),
		"status":             string(info.Status),
		"startedAt":          info.StartedAt.UTC().Format(time.RFC3339Nano),
		"durationMs":         info.DurationMs,
		"stdoutBytes":        info.StdoutBytes,
		"stderrBytes":        info.StderrBytes,
		"stdoutDroppedBytes": info.StdoutDroppedBytes,
		"stderrDroppedBytes": info.StderrDroppedBytes,
		"nextCursor":         info.NextCursor,
	}
	if info.ExitCode != nil {
		m["exitCode"] = int64(*info.ExitCode)
	}
	if info.EndedAt != nil {
		m["endedAt"] = info.EndedAt.UTC().Format(time.RFC3339Nano)
	}
	return m
}

func (w *workspace) sanitizeBGError(_ context.Context, scrubber *secrets.SecretScrubber, op, target string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, bgproc.ErrManagerClosed) || errors.Is(err, bgproc.ErrMaxProcesses) ||
		errors.Is(err, bgproc.ErrProcessNotFound) || errors.Is(err, bgproc.ErrInvalidSpec) ||
		errors.Is(err, bgproc.ErrInvalidWaitOptions) || errors.Is(err, bgproc.ErrNonLoopbackTarget) {
		return err
	}
	var pathErr *os.PathError
	if w.guard != nil && w.guard.Confined() && errors.As(err, &pathErr) {
		return fmt.Errorf("%s %q failed: %v", op, commandBasename(target), pathErr.Err)
	}
	msg := err.Error()
	if scrubber != nil {
		msg = scrubber.RedactOverlapping(msg)
	}
	if w.guard != nil && w.guard.Confined() {
		if root := w.guard.PrimaryRoot(); root != "" {
			msg = strings.ReplaceAll(msg, root, ".")
			msg = strings.ReplaceAll(msg, strings.ReplaceAll(root, "\\", "/"), ".")
		}
	}
	return fmt.Errorf("%s %q failed: %s", op, commandBasename(target), msg)
}
