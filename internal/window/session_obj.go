package window

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/mode"
)

// PathGuardedSaveFileFunc builds a SaveFileFunc hardened with pathguard.PathGuard
// (symlink hop resolution, PathOpWrite sensitive-path & workspace confinement,
// parent-dir creation, post-MkdirAll re-verification, and directory rejection).
func PathGuardedSaveFileFunc(guard *pathguard.PathGuard) func(ctx context.Context, path string, content []byte) (string, error) {
	return func(ctx context.Context, rawPath string, content []byte) (string, error) {
		if guard == nil {
			return "", ErrSaveNotPermitted
		}
		if ctx == nil {
			ctx = context.Background()
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}

		absPath, displayPath, hops, err := guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
		if err != nil {
			return "", err
		}
		if err := guard.CheckOperationWithHops(pathguard.PathOpWrite, rawPath, absPath, displayPath, hops); err != nil {
			return "", err
		}

		parentDir := filepath.Dir(absPath)
		if parentDir != "" && parentDir != "." {
			if err := os.MkdirAll(parentDir, 0o755); err != nil {
				return "", fmt.Errorf("session.save: create parent directories for %q failed", displayPath)
			}
		}

		// Re-verify symlink hops after MkdirAll and ensure target is not protected or a directory.
		absPath, displayPath, hops, err = guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
		if err != nil {
			return "", err
		}
		if err := guard.CheckOperationWithHops(pathguard.PathOpWrite, rawPath, absPath, displayPath, hops); err != nil {
			return "", err
		}

		perm := fs.FileMode(0o600)
		if info, statErr := os.Stat(absPath); statErr == nil {
			if info.IsDir() {
				return "", fmt.Errorf("session.save: cannot overwrite directory %q", displayPath)
			}
			perm = info.Mode().Perm()
		}

		if err := os.WriteFile(absPath, content, perm); err != nil {
			return "", fmt.Errorf("session.save: write %q failed", displayPath)
		}
		return filepath.ToSlash(displayPath), nil
	}
}

// setSessionDisplaySettings applies strictly display-only settings (`fold`,
// `result_fold`, `agent_code_fold`, `color`). All security/capability keys
// (`trust`, `host_caps`, `presets`, `capabilities`, `modules`, `workdir`, `api_key`, etc.)
// and unknown keys are rejected with ErrPrivilegeEscalation.
func (w *Window) setSessionDisplaySettings(opts map[string]any) (map[string]any, error) {
	if len(opts) == 0 {
		return nil, fmt.Errorf("%w: session.set(opts) requires at least one display option (fold, result_fold, agent_code_fold, color)", mode.ErrInvalidArgument)
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	// Validate all keys first and capture values deterministically so `fold`
	// applies as the base threshold and explicit `result_fold` / `agent_code_fold`
	// always take precedence regardless of Go map iteration order.
	var (
		foldAll        int
		hasFoldAll     bool
		specificAgent  int
		hasAgentFold   bool
		specificResult int
		hasResultFold  bool
		color          = w.renderer.ColorEnabled()
		hasColor       bool
	)

	for k, v := range opts {
		switch k {
		case "fold":
			n, ok := toIntArg(v)
			if !ok {
				return nil, fmt.Errorf("%w: session.set({ fold }) requires an integer", mode.ErrInvalidArgument)
			}
			foldAll = n
			hasFoldAll = true
		case "result_fold":
			n, ok := toIntArg(v)
			if !ok {
				return nil, fmt.Errorf("%w: session.set({ result_fold }) requires an integer", mode.ErrInvalidArgument)
			}
			specificResult = n
			hasResultFold = true
		case "agent_code_fold":
			n, ok := toIntArg(v)
			if !ok {
				return nil, fmt.Errorf("%w: session.set({ agent_code_fold }) requires an integer", mode.ErrInvalidArgument)
			}
			specificAgent = n
			hasAgentFold = true
		case "color":
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: session.set({ color }) requires a boolean", mode.ErrInvalidArgument)
			}
			color = b
			hasColor = true
		case "trust", "trust_mode", "host_caps", "capabilities", "presets", "modules", "workdir", "workdirs", "api_key", "apiKey", "key", "endpoint", "base_url", "confine_workdir":
			return nil, fmt.Errorf("%w: session.set() cannot modify %q (trust and capabilities are read-only inside the window)", ErrPrivilegeEscalation, k)
		default:
			return nil, fmt.Errorf("%w: session.set() does not accept %q (only display settings fold/result_fold/agent_code_fold/color are permitted)", ErrPrivilegeEscalation, k)
		}
	}

	if hasFoldAll {
		w.renderer.SetAgentCodeFoldLines(foldAll)
		w.renderer.SetResultFoldLines(foldAll)
	}
	if hasAgentFold {
		w.renderer.SetAgentCodeFoldLines(specificAgent)
	}
	if hasResultFold {
		w.renderer.SetResultFoldLines(specificResult)
	}
	if hasColor {
		w.renderer.SetColor(color)
	}

	return map[string]any{
		"agent_code_fold": w.renderer.AgentCodeFoldLines(),
		"result_fold":     w.renderer.ResultFoldLines(),
		"color":           w.renderer.ColorEnabled(),
	}, nil
}

// Each VM gets its own status binding before bootstrap. Until publication,
// the Window or HostBridge may still point at the previous generation.
type statusVM struct {
	sess          *mode.Session
	sessionID     string
	generation    int
	bridgeModules []string
}

func (w *Window) effectiveModules(owner *statusVM) []string {
	if owner != nil {
		return append([]string{}, owner.bridgeModules...)
	}
	if w.cfg.HostBridge != nil {
		return append([]string{}, w.cfg.HostBridge.registeredModules()...)
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	return append([]string{}, w.activeCatalog.native...)
}

// WorkDir returns the host's effective working directory. The configured
// root is still available to standalone windows without a host controller.
func (w *Window) WorkDir() string {
	if c := w.cfg.HostSessionControl; c != nil {
		if state, err := c.Status(); err == nil && state.CWD != "" {
			return state.CWD
		}
	}
	return w.cfg.WorkDir
}

func (w *Window) sessionStatus() (map[string]any, error) {
	return w.sessionStatusFor(context.Background(), nil)
}

func (w *Window) sessionStatusFor(ctx context.Context, owner *statusVM) (map[string]any, error) {
	w.mu.RLock()
	sess := w.sess
	sessionID := w.sessionID
	vmGen := w.vmGeneration
	closed := w.closed
	cwd := w.cfg.WorkDir
	hostCaps := slices.Clone(w.cfg.HostCaps)
	trustMode := w.cfg.TrustMode
	ctrl := w.cfg.HostSessionControl
	w.mu.RUnlock()

	if owner != nil {
		sess, sessionID, vmGen = owner.sess, owner.sessionID, owner.generation
	} else if w.cfg.HostBridge != nil {
		sess = w.cfg.HostBridge.CurrentSession()
	}
	modules := w.effectiveModules(owner)
	if hostCaps == nil {
		hostCaps = []string{}
	}

	floorDepth := 0
	if sess != nil {
		if d := sess.FloorDepth(); d > 0 {
			floorDepth = d - 1
		}
	}

	state := "hot"
	if closed || sess == nil || sess.Closed() {
		state = "closed"
	}

	out := map[string]any{
		"session_id":    sessionID,
		"state":         state,
		"vm_generation": vmGen,
		"cwd":           cwd,
		"modules":       modules,
		"host_caps":     hostCaps,
		"trust_mode":    trustMode,
		"floor_depth":   floorDepth,
		"turn_count":    w.record.Len(),
		"fold": map[string]any{
			"agent_code": w.renderer.AgentCodeFoldLines(),
			"result":     w.renderer.ResultFoldLines(),
		},
		"color": w.renderer.ColorEnabled(),
	}
	activity := mode.BackgroundActivity{State: "stopped"}
	if ctrl != nil {
		view, err := ctrl.Status()
		if err != nil {
			return nil, fmt.Errorf("session.status: %w", err)
		}
		if owner != nil && view.SessionID != sessionID {
			return nil, mode.ErrClosed
		}
		if view.CWD != "" {
			out["cwd"] = view.CWD
		}
		if owner == nil || (view.VMGeneration == vmGen && view.VMID == sess.ID()) {
			out["session_id"] = view.SessionID
			out["state"] = string(view.State)
			out["vm_generation"] = view.VMGeneration
			activity = view.BackgroundActivity
			if view.LastReconcile != nil && w.cfg.ModeOptions.InputLimits.MaxDepth != 1 {
				if recMap, err := structToPlainMap(view.LastReconcile); err == nil {
					out["last_reconcile"] = recMap
				}
			}
		} else {
			// Reset and wake publish the candidate's cd changes only after
			// OnSessionReady succeeds. Read the same live directory as pwd().
			activity = sess.BackgroundActivity()
			if dir := pathguard.CWDFromContext(pathguard.CaptureCWD(ctx)); dir != "" {
				out["cwd"] = filepath.ToSlash(dir)
			}
		}
		out["has_archive"] = view.HasArchive
	} else if sess != nil {
		activity = sess.BackgroundActivity()
		if ws := w.activeWindowState(ctx); ws != nil {
			if live := ws.EffectiveCWD(ctx); live != "" {
				out["cwd"] = filepath.ToSlash(live)
			}
		} else if dir := pathguard.CWDFromContext(pathguard.CaptureCWD(ctx)); dir != "" {
			out["cwd"] = filepath.ToSlash(dir)
		}
	}
	out["background_activity"] = map[string]any{
		"state":             activity.State,
		"timers":            activity.Timers,
		"pending_calls":     activity.PendingCalls,
		"unconfirmed_calls": activity.UnconfirmedCalls,
	}
	if liveCWD, ok := out["cwd"].(string); ok && strings.TrimSpace(liveCWD) != "" {
		if pc := w.RefreshProjectContext(liveCWD); pc != nil && (pc.ProjectRoot != "" || len(pc.Instructions) > 0) {
			out["project_context"] = pc.InspectSummary()
		}
	} else if pc := w.ProjectContext(); pc != nil && (pc.ProjectRoot != "" || len(pc.Instructions) > 0) {
		out["project_context"] = pc.InspectSummary()
	}
	return out, nil
}

// Use the same JSON field names as tool feedback and expose only plain JS data.
func (t PublicTurn) addBackgroundWarnings(out map[string]any) error {
	if !t.HasBackgroundWarnings() {
		return nil
	}
	fields, err := structToPlainMap(t.BackgroundWarnings)
	if err != nil {
		return err
	}
	maps.Copy(out, fields)
	return nil
}

func (w *Window) sessionShow(turnNum int64) (map[string]any, error) {
	if turnNum <= 0 {
		return nil, fmt.Errorf("%w: session.show(n) requires a positive turn number", mode.ErrInvalidArgument)
	}
	t, ok := w.record.Get(turnNum)
	if !ok {
		return nil, fmt.Errorf("window: turn %d not found in public record", turnNum)
	}

	var renderedParts []string
	if t.Code != "" || t.HasResult {
		showBody := w.renderer.RenderShow(int(t.TurnSeq), t.Actor, t.Code, t.HasResult, t.Result, console.ResultRenderOptions{
			FloorDepth:  0,
			TurnIndex:   int(t.TurnSeq),
			IsUndefined: t.IsUndefined,
			IsNull:      t.IsNull,
			Preview:     t.Preview,
			Truncated:   t.Truncated,
			Unfolded:    true,
		})
		if showBody != "" {
			renderedParts = append(renderedParts, console.StripANSI(showBody))
		}
	}
	if len(t.Logs) > 0 || t.LogsTruncated || t.LogsDropped > 0 {
		logs := console.StripANSI(w.renderer.RenderLogs(0, t.Logs, t.LogsTruncated, t.LogsDropped, t.BackgroundLogs))
		if logs != "" {
			renderedParts = append(renderedParts, logs)
		}
	}
	if notice := t.BackgroundNotice(); notice != "" {
		renderedParts = append(renderedParts, console.StripANSI(w.renderer.RenderSystemNotice(0, notice)))
	}
	if t.Error != nil || t.ErrorMessage != "" {
		errInfo := console.ErrorInfo{
			Status:  string(t.Status),
			Message: t.ErrorMessage,
			Source:  t.Code,
		}
		if t.Error != nil {
			if t.Error.Status != "" {
				errInfo.Status = t.Error.Status
			}
			if t.Error.Message != "" {
				errInfo.Message = t.Error.Message
			}
			errInfo.Filename = t.Error.Filename
			errInfo.Line = t.Error.Line
			errInfo.Column = t.Error.Column
			errInfo.Stack = t.Error.Stack
		}
		errRendered := console.StripANSI(w.renderer.RenderError(errInfo, 0))
		if errRendered != "" {
			renderedParts = append(renderedParts, errRendered)
		}
	}

	if t.Notice != "" {
		renderedParts = append(renderedParts, console.StripANSI(w.renderer.RenderSystemNotice(0, t.Notice)))
	}
	logsOut := make([]any, len(t.Logs))
	for i, entry := range t.Logs {
		logsOut[i] = map[string]any{
			"level":   entry.Level,
			"message": entry.Message,
		}
	}

	out := map[string]any{
		"turn_seq":        t.TurnSeq,
		"actor":           t.Actor,
		"floor_depth":     t.FloorDepth,
		"code":            t.Code,
		"status":          string(t.Status),
		"has_result":      t.HasResult,
		"result":          t.Result,
		"preview":         t.Preview,
		"truncated":       t.Truncated,
		"value_available": t.ValueAvailable,
		"logs":            logsOut,
		"logs_truncated":  t.LogsTruncated,
		"logs_dropped":    t.LogsDropped,
		"error_message":   t.ErrorMessage,
		"rendered":        strings.Join(renderedParts, "\n"),
	}
	if t.Notice != "" {
		out["notice"] = t.Notice
	}
	if err := t.addBackgroundWarnings(out); err != nil {
		return nil, err
	}
	if t.Error != nil {
		if errMap, err := structToPlainMap(t.Error); err == nil {
			out["error"] = errMap
		}
	}
	return out, nil
}

func newSessionSaveFunc(handler mode.HostFuncHandler) *mode.HostFunc {
	return mode.NewHostFunc(mode.HostFuncOptions{
		Name: "session.save", CaptureContext: pathguard.CaptureCWD,
		Description: "await session.save(file) -> {path, turns, bytes}",
		Detail:      "Write the public transcript as JavaScript to a host-authorized path. This may overwrite a file. Only present when saving is permitted.\nExample: await session.save(\"transcript.js\")",
	}, handler)
}

func (w *Window) sessionSave(ctx context.Context, rawPath string) (map[string]any, error) {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return nil, fmt.Errorf("%w: session.save(file) requires a non-empty file path", mode.ErrInvalidArgument)
	}
	if w.cfg.SaveFileFunc == nil {
		return nil, ErrSaveNotPermitted
	}

	displayPath := p
	outOfWS := false
	if guard := w.activePathGuard(); guard != nil {
		absPath, disp, hops, err := guard.ResolvePathWithHopsCtx(ctx, p, false)
		if err != nil {
			if rh := receipts.FromContext(ctx).Attempt(receipts.KindSessionSave, true, p); rh != nil {
				rh.MarkDenied("path_guard", err.Error())
			}
			return nil, err
		}
		if err := guard.CheckOperationWithHops(pathguard.PathOpWrite, p, absPath, disp, hops); err != nil {
			if rh := receipts.FromContext(ctx).Attempt(receipts.KindSessionSave, true, disp); rh != nil {
				rh.MarkDenied("path_guard", err.Error())
			}
			return nil, err
		}
		displayPath = disp
		_, inWS := guard.MatchRoot(absPath)
		outOfWS = !inWS
	}

	rh := receipts.FromContext(ctx).Attempt(receipts.KindSessionSave, true, displayPath)
	if eng := w.activeApproval(ctx); eng != nil {
		if err := eng.Check(ctx, approval.Action{
			Kind:           approval.ActionSessionSave,
			Mutating:       true,
			OutOfWorkspace: outOfWS,
			Target:         displayPath,
			Detail:         fmt.Sprintf("turns=%d", w.record.Len()),
		}, rh); err != nil {
			return nil, err
		}
	}

	rh.MarkStarted(nil)
	content := w.record.ExportJS()
	resolved, err := w.cfg.SaveFileFunc(ctx, p, []byte(content))
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			rh.MarkFailed("io_error", err.Error(), nil)
		}
		return nil, err
	}
	rh.MarkCompleted(nil, nil)
	return map[string]any{
		"path":  resolved,
		"turns": w.record.Len(),
		"bytes": len(content),
	}, nil
}

// Both overlays mount session.history. Standalone archive and restore
// methods are stubs, and a detached bridge has no active controls.
func (*windowOverlayRegistry) GlobalSessionControls() (history, archiveRestore bool) {
	return true, false
}

func (d *deferredWindowOverlayRegistry) GlobalSessionControls() (history, archiveRestore bool) {
	w, err := d.bridge.activeWindow()
	if err != nil {
		return false, false
	}
	return true, w.cfg.HostSessionControl != nil
}

func (w *Window) sessionHistoryJS(args []any) (any, error) {
	limit := 0
	if len(args) >= 1 && args[0] != nil {
		n, ok := toIntArg(args[0])
		if !ok || n < 0 {
			return nil, fmt.Errorf("%w: session.history(limit?) expects a non-negative integer", mode.ErrInvalidArgument)
		}
		limit = n
	}
	turns := w.record.History(limit)
	out := make([]any, len(turns))
	for i, t := range turns {
		row := map[string]any{
			"turn_seq":        t.TurnSeq,
			"actor":           t.Actor,
			"floor_depth":     t.FloorDepth,
			"code":            t.Code,
			"status":          string(t.Status),
			"has_result":      t.HasResult,
			"preview":         t.Preview,
			"truncated":       t.Truncated,
			"value_available": t.ValueAvailable,
			"folded_result":   console.StripANSI(t.FoldedResult),
			"folded_lines":    t.FoldedLines,
			"error_message":   t.ErrorMessage,
		}
		if t.Notice != "" {
			row["notice"] = t.Notice
		}
		if err := t.addBackgroundWarnings(row); err != nil {
			return nil, err
		}
		out[i] = row
	}
	return out, nil
}

func (w *Window) sessionShowJS(args []any) (any, error) {
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: session.show(n) requires a turn number", mode.ErrInvalidArgument)
	}
	n, ok := toIntArg(args[0])
	if !ok {
		return nil, fmt.Errorf("%w: session.show(n) requires an integer turn number", mode.ErrInvalidArgument)
	}
	return w.sessionShow(int64(n))
}

func (w *Window) sessionSetJS(args []any) (any, error) {
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: session.set(opts) requires an options object", mode.ErrInvalidArgument)
	}
	opts, ok := args[0].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: session.set(opts) argument must be an object", mode.ErrInvalidArgument)
	}
	return w.setSessionDisplaySettings(opts)
}

func (w *Window) sessionResetJS() (any, error) {
	sess := w.currentSession()
	if w.cfg.HostSessionControl != nil {
		view, err := w.cfg.HostSessionControl.Status()
		if err != nil {
			return nil, err
		}
		w.schedulePostTurnAction(sess, "reset")
		return map[string]any{
			"action":        "reset",
			"scheduled":     true,
			"session_id":    view.SessionID,
			"state":         string(view.State),
			"vm_generation": view.VMGeneration,
		}, nil
	}
	w.schedulePostTurnAction(sess, "reset")
	w.mu.RLock()
	sid := w.sessionID
	vmGen := w.vmGeneration
	w.mu.RUnlock()
	return map[string]any{
		"action":        "reset",
		"scheduled":     true,
		"session_id":    sid,
		"state":         "hot",
		"vm_generation": vmGen,
	}, nil
}

func (w *Window) sessionCloseJS() (any, error) {
	sess := w.currentSession()
	if w.cfg.HostSessionControl != nil {
		view, err := w.cfg.HostSessionControl.Status()
		if err != nil {
			return nil, err
		}
		w.schedulePostTurnAction(sess, "close")
		return map[string]any{
			"action":        "close",
			"scheduled":     true,
			"session_id":    view.SessionID,
			"state":         string(view.State),
			"vm_generation": view.VMGeneration,
		}, nil
	}
	w.schedulePostTurnAction(sess, "close")
	w.mu.RLock()
	sid := w.sessionID
	vmGen := w.vmGeneration
	w.mu.RUnlock()
	return map[string]any{
		"action":        "close",
		"scheduled":     true,
		"session_id":    sid,
		"state":         "hot",
		"vm_generation": vmGen,
	}, nil
}

func (w *Window) sessionArchiveJS() (any, error) {
	if w.cfg.HostSessionControl == nil {
		return nil, errors.New("session.archive() requires a host-managed session")
	}
	view, err := w.cfg.HostSessionControl.ArchiveInfo()
	if err != nil {
		return nil, err
	}
	return structToPlainMap(view)
}

func (w *Window) sessionRestoreJS(ctx context.Context, args []any) (any, error) {
	if w.cfg.HostSessionControl == nil {
		return nil, errors.New("session.restore() requires a host-managed session")
	}
	var names []string
	if len(args) >= 1 && args[0] != nil {
		switch v := args[0].(type) {
		case string:
			name := strings.TrimSpace(v)
			if name == "" {
				return nil, fmt.Errorf("%w: session.restore name must be non-empty", mode.ErrInvalidArgument)
			}
			names = []string{name}
		case []any:
			names = make([]string, 0, len(v))
			for _, item := range v {
				s, ok := item.(string)
				if !ok || strings.TrimSpace(s) == "" {
					return nil, fmt.Errorf("%w: session.restore names must be non-empty strings", mode.ErrInvalidArgument)
				}
				names = append(names, strings.TrimSpace(s))
			}
		default:
			return nil, fmt.Errorf("%w: session.restore(names?) expects a string or array of variable names", mode.ErrInvalidArgument)
		}
	}
	rep, err := w.cfg.HostSessionControl.Restore(ctx, names)
	if err != nil {
		return nil, err
	}
	return structToPlainMap(rep)
}

func (w *Window) sessionSaveJS(ctx context.Context, args []any) (any, error) {
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: session.save(file) requires a file path", mode.ErrInvalidArgument)
	}
	p, ok := args[0].(string)
	if !ok {
		return nil, fmt.Errorf("%w: session.save(file) path must be a string", mode.ErrInvalidArgument)
	}
	return w.sessionSave(ctx, p)
}

func (w *Window) userAskJS(ctx context.Context, args []any) (any, error) {
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: user.ask(question, opts?) requires a question string", mode.ErrInvalidArgument)
	}
	q, ok := args[0].(string)
	if !ok {
		return nil, fmt.Errorf("%w: user.ask question must be a string", mode.ErrInvalidArgument)
	}
	secret := false
	if len(args) >= 2 && args[1] != nil {
		opts, ok := args[1].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: user.ask options must be an object", mode.ErrInvalidArgument)
		}
		if rawSec, exists := opts["secret"]; exists {
			b, ok := rawSec.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: user.ask options.secret must be a boolean", mode.ErrInvalidArgument)
			}
			secret = b
		}
	}
	return w.user.AskWithOptions(ctx, q, secret)
}

func (w *Window) doroAskJS(ctx context.Context, args []any) (any, error) {
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: doro.ask(msg) requires a prompt string", mode.ErrInvalidArgument)
	}
	msg, ok := args[0].(string)
	if !ok {
		return nil, fmt.Errorf("%w: doro.ask prompt must be a string", mode.ErrInvalidArgument)
	}
	return w.doro.Ask(ctx, msg)
}

func (w *Window) doroSetJS(args []any) (any, error) {
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: doro.set(opts) requires an options object", mode.ErrInvalidArgument)
	}
	opts, ok := args[0].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: doro.set(opts) argument must be an object", mode.ErrInvalidArgument)
	}
	return w.doro.Set(opts)
}

func (w *Window) buildSessionExports(owner *statusVM) map[string]any {
	exports := map[string]any{
		"status": windowSessionFunc("status", true, func(ctx context.Context, _ []any) (any, error) {
			return w.sessionStatusFor(ctx, owner)
		}),
		"history": windowSessionFunc("history", true, func(_ context.Context, args []any) (any, error) {
			return w.sessionHistoryJS(args)
		}),
		"show": windowSessionFunc("show", true, func(_ context.Context, args []any) (any, error) {
			return w.sessionShowJS(args)
		}),
		"set": windowSessionFunc("set", true, func(_ context.Context, args []any) (any, error) {
			return w.sessionSetJS(args)
		}),
		"reset": windowSessionFunc("reset", true, func(_ context.Context, _ []any) (any, error) {
			return w.sessionResetJS()
		}),
		"archive": windowSessionFunc("archive", false, func(_ context.Context, _ []any) (any, error) {
			return w.sessionArchiveJS()
		}),
		"restore": windowSessionFunc("restore", false, func(ctx context.Context, args []any) (any, error) {
			return w.sessionRestoreJS(ctx, args)
		}),
		"close": windowSessionFunc("close", true, func(_ context.Context, _ []any) (any, error) {
			return w.sessionCloseJS()
		}),
	}
	// Mount `session.save` ONLY when an explicit host-authorized SaveFileFunc is supplied.
	if w.cfg.SaveFileFunc != nil {
		exports["save"] = newSessionSaveFunc(w.sessionSaveJS)
	}
	// Mount `session.diff` when filesystem capability (fs:read or fs) is enabled.
	if w.hasFSCapability() {
		exports["diff"] = newSessionDiffFunc(w.captureUndoContext, w.sessionDiffJS)
	}
	// Mount `session.undo` ONLY when FSReadWrite ("fs") capability is enabled.
	if w.canUndo() {
		exports["undo"] = newSessionUndoFunc(w.captureUndoContext, w.sessionUndoJS)
	}
	return exports
}

func (w *Window) buildUserExports() map[string]any {
	// Strictly ONLY name, ask(msg, opts?), status() — NO set/new/fork/compact/forget!
	return map[string]any{
		"name": w.user.Name(),
		"__askRaw": mode.NewFunc("user.ask", func(ctx context.Context, args []any) (any, error) {
			return w.userAskJS(ctx, args)
		}),
		"status": mode.NewSyncFunc("user.status", func(_ context.Context, _ []any) (any, error) {
			return w.user.statusMap(), nil
		}),
	}
}

func (w *Window) buildDoroExports() map[string]any {
	if w.doro == nil {
		return nil
	}
	return map[string]any{
		"name": w.doro.Name(),
		"ask": mode.NewFunc("doro.ask", func(ctx context.Context, args []any) (any, error) {
			return w.doroAskJS(ctx, args)
		}),
		"set": mode.NewSyncFunc("doro.set", func(_ context.Context, args []any) (any, error) {
			return w.doroSetJS(args)
		}),
		"status": mode.NewSyncFunc("doro.status", func(_ context.Context, _ []any) (any, error) {
			return w.doro.statusMap(), nil
		}),
		"compact": mode.NewSyncFunc("doro.compact", func(_ context.Context, _ []any) (any, error) {
			return w.doro.Compact(), nil
		}),
		"forget": mode.NewSyncFunc("doro.forget", func(_ context.Context, _ []any) (any, error) {
			return w.doro.Forget(), nil
		}),
	}
}

func structToPlainMap(v any) (map[string]any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func toIntArg(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case int32:
		return int(n), true
	case float64:
		if float64(int(n)) == n {
			return int(n), true
		}
		return 0, false
	default:
		return 0, false
	}
}
