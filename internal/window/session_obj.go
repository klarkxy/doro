package window

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/klarkxy/doro/internal/tui"
	"github.com/klarkxy/doro/mode"
)

// SessionSetResult reports updated display settings from `session.set(...)`.
type SessionSetResult struct {
	AgentCodeFoldLines int  `json:"agent_code_fold"`
	ResultFoldLines    int  `json:"result_fold"`
	Color              bool `json:"color"`
}

// setSessionDisplaySettings applies strictly display-only settings (`fold`,
// `result_fold`, `agent_code_fold`, `color`). All security/capability keys
// (`trust`, `presets`, `capabilities`, `modules`, `workdir`, `api_key`, etc.)
// and unknown keys are rejected with ErrPrivilegeEscalation.
func (w *Window) setSessionDisplaySettings(opts map[string]any) (map[string]any, error) {
	if len(opts) == 0 {
		return nil, fmt.Errorf("%w: session.set(opts) requires at least one display option (fold, result_fold, agent_code_fold, color)", mode.ErrInvalidArgument)
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	agentFold := w.renderer.AgentCodeFoldLines()
	resultFold := w.renderer.ResultFoldLines()
	color := w.renderer.ColorEnabled()
	hasAgentFold := false
	hasResultFold := false
	hasColor := false

	for k, v := range opts {
		switch k {
		case "fold":
			n, ok := toIntArg(v)
			if !ok {
				return nil, fmt.Errorf("%w: session.set({ fold }) requires an integer", mode.ErrInvalidArgument)
			}
			agentFold = n
			resultFold = n
			hasAgentFold = true
			hasResultFold = true
		case "result_fold":
			n, ok := toIntArg(v)
			if !ok {
				return nil, fmt.Errorf("%w: session.set({ result_fold }) requires an integer", mode.ErrInvalidArgument)
			}
			resultFold = n
			hasResultFold = true
		case "agent_code_fold":
			n, ok := toIntArg(v)
			if !ok {
				return nil, fmt.Errorf("%w: session.set({ agent_code_fold }) requires an integer", mode.ErrInvalidArgument)
			}
			agentFold = n
			hasAgentFold = true
		case "color":
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: session.set({ color }) requires a boolean", mode.ErrInvalidArgument)
			}
			color = b
			hasColor = true
		case "trust", "trust_mode", "capabilities", "presets", "modules", "workdir", "workdirs", "api_key", "apiKey", "key", "endpoint", "base_url", "confine_workdir":
			return nil, fmt.Errorf("%w: session.set() cannot modify %q (trust and capabilities are read-only inside the window)", ErrPrivilegeEscalation, k)
		default:
			return nil, fmt.Errorf("%w: session.set() does not accept %q (only display settings fold/result_fold/agent_code_fold/color are permitted)", ErrPrivilegeEscalation, k)
		}
	}

	if hasAgentFold {
		w.renderer.SetAgentCodeFoldLines(agentFold)
	}
	if hasResultFold {
		w.renderer.SetResultFoldLines(resultFold)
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

func (w *Window) sessionStatus() map[string]any {
	w.mu.RLock()
	sess := w.sess
	cwd := w.cfg.WorkDir
	modules := slices.Clone(w.cfg.RegisteredModules)
	presets := slices.Clone(w.cfg.Presets)
	trustMode := w.cfg.TrustMode
	ctrl := w.cfg.HostSessionControl
	w.mu.RUnlock()

	agentFold := w.renderer.AgentCodeFoldLines()
	resultFold := w.renderer.ResultFoldLines()

	if modules == nil {
		modules = []string{}
	}
	if presets == nil {
		presets = []string{}
	}

	sessionID := ""
	floorDepth := 0
	if sess != nil {
		sessionID = sess.ID()
		floorDepth = sess.FloorDepth()
	}

	out := map[string]any{
		"session_id":  sessionID,
		"cwd":         cwd,
		"modules":     modules,
		"presets":     presets,
		"trust_mode":  trustMode,
		"floor_depth": floorDepth,
		"turn_count":  w.record.Len(),
		"fold": map[string]any{
			"agent_code": agentFold,
			"result":     resultFold,
		},
		"color": w.renderer.ColorEnabled(),
	}
	if ctrl != nil {
		if view, err := ctrl.Status(); err == nil {
			out["session_id"] = view.SessionID
			out["state"] = string(view.State)
			out["vm_generation"] = view.VMGeneration
			out["has_archive"] = view.HasArchive
			if view.CWD != "" {
				out["cwd"] = view.CWD
			}
		}
	}
	return out
}

func (w *Window) sessionShow(turnNum int64) (map[string]any, error) {
	if turnNum <= 0 {
		return nil, fmt.Errorf("%w: session.show(n) requires a positive turn number", mode.ErrInvalidArgument)
	}
	t, ok := w.record.Get(turnNum)
	if !ok {
		return nil, fmt.Errorf("window: turn %d not found in public record", turnNum)
	}
	rendered := w.renderer.RenderShow(int(t.TurnSeq), t.Actor, t.Code, t.HasResult, t.Result, tui.ResultRenderOptions{
		FloorDepth:  0,
		TurnIndex:   int(t.TurnSeq),
		IsUndefined: t.IsUndefined,
		IsNull:      t.IsNull,
		Preview:     t.Preview,
		Truncated:   t.Truncated,
		Unfolded:    true,
	})
	return map[string]any{
		"turn_seq":   t.TurnSeq,
		"actor":      t.Actor,
		"code":       t.Code,
		"has_result": t.HasResult,
		"result":     t.Result,
		"rendered":   tui.StripANSI(rendered),
	}, nil
}

func (w *Window) sessionSave(rawPath string) (map[string]any, error) {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return nil, fmt.Errorf("%w: session.save(file) requires a non-empty file path", mode.ErrInvalidArgument)
	}

	content := w.record.ExportJS()

	if w.cfg.SaveFileFunc != nil {
		resolved, err := w.cfg.SaveFileFunc(p, []byte(content))
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"path":  resolved,
			"turns": w.record.Len(),
			"bytes": len(content),
		}, nil
	}

	baseDir := strings.TrimSpace(w.cfg.WorkDir)
	target := p
	if !filepath.IsAbs(target) && baseDir != "" {
		target = filepath.Join(baseDir, target)
	}
	target = filepath.Clean(target)

	if dir := filepath.Dir(target); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("session.save: create parent dir: %w", err)
		}
	}
	if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
		return nil, fmt.Errorf("session.save: write %q: %w", target, err)
	}
	return map[string]any{
		"path":  filepath.ToSlash(target),
		"turns": w.record.Len(),
		"bytes": len(content),
	}, nil
}

func (w *Window) buildSessionExports() map[string]any {
	exports := map[string]any{
		"status": mode.NewSyncFunc("session.status", func(_ context.Context, _ []any) (any, error) {
			return w.sessionStatus(), nil
		}),
		"history": mode.NewSyncFunc("session.history", func(_ context.Context, args []any) (any, error) {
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
				out[i] = map[string]any{
					"turn_seq":      t.TurnSeq,
					"actor":         t.Actor,
					"floor_depth":   t.FloorDepth,
					"code":          t.Code,
					"status":        string(t.Status),
					"has_result":    t.HasResult,
					"folded_result": tui.StripANSI(t.FoldedResult),
					"folded_lines":  t.FoldedLines,
					"error_message": t.ErrorMessage,
				}
			}
			return out, nil
		}),
		"show": mode.NewSyncFunc("session.show", func(_ context.Context, args []any) (any, error) {
			if len(args) < 1 {
				return nil, fmt.Errorf("%w: session.show(n) requires a turn number", mode.ErrInvalidArgument)
			}
			n, ok := toIntArg(args[0])
			if !ok {
				return nil, fmt.Errorf("%w: session.show(n) requires an integer turn number", mode.ErrInvalidArgument)
			}
			return w.sessionShow(int64(n))
		}),
		"save": mode.NewFunc("session.save", func(_ context.Context, args []any) (any, error) {
			if len(args) < 1 {
				return nil, fmt.Errorf("%w: session.save(file) requires a file path", mode.ErrInvalidArgument)
			}
			p, ok := args[0].(string)
			if !ok {
				return nil, fmt.Errorf("%w: session.save(file) path must be a string", mode.ErrInvalidArgument)
			}
			return w.sessionSave(p)
		}),
		"set": mode.NewSyncFunc("session.set", func(_ context.Context, args []any) (any, error) {
			if len(args) < 1 {
				return nil, fmt.Errorf("%w: session.set(opts) requires an options object", mode.ErrInvalidArgument)
			}
			opts, ok := args[0].(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%w: session.set(opts) argument must be an object", mode.ErrInvalidArgument)
			}
			return w.setSessionDisplaySettings(opts)
		}),
		"reset": mode.NewFunc("session.reset", func(ctx context.Context, _ []any) (any, error) {
			w.schedulePostTurnReset()
			if w.cfg.HostSessionControl != nil {
				res, err := w.cfg.HostSessionControl.Reset(ctx)
				if err != nil {
					return nil, err
				}
				return structToPlainMap(res)
			}
			return map[string]any{
				"action":    "reset",
				"scheduled": true,
			}, nil
		}),
		"archive": mode.NewFunc("session.archive", func(_ context.Context, _ []any) (any, error) {
			if w.cfg.HostSessionControl == nil {
				return nil, errors.New("session.archive() requires a host-managed session")
			}
			view, err := w.cfg.HostSessionControl.ArchiveInfo()
			if err != nil {
				return nil, err
			}
			return structToPlainMap(view)
		}),
		"restore": mode.NewFunc("session.restore", func(ctx context.Context, args []any) (any, error) {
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
		}),
		"close": mode.NewFunc("session.close", func(ctx context.Context, _ []any) (any, error) {
			w.schedulePostTurnClose()
			if w.cfg.HostSessionControl != nil {
				res, err := w.cfg.HostSessionControl.Close(ctx)
				if err != nil {
					return nil, err
				}
				return structToPlainMap(res)
			}
			return map[string]any{
				"action":    "close",
				"scheduled": true,
			}, nil
		}),
	}
	return exports
}

func (w *Window) buildUserExports() map[string]any {
	// Strictly ONLY name, ask(msg, opts?), status() — NO set/new/fork/compact/forget!
	return map[string]any{
		"name": w.user.Name(),
		"ask": mode.NewFunc("user.ask", func(ctx context.Context, args []any) (any, error) {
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
		}),
		"status": mode.NewSyncFunc("user.status", func(_ context.Context, _ []any) (any, error) {
			return structToPlainMap(w.user.Status())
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
			if len(args) < 1 {
				return nil, fmt.Errorf("%w: doro.ask(msg) requires a prompt string", mode.ErrInvalidArgument)
			}
			msg, ok := args[0].(string)
			if !ok {
				return nil, fmt.Errorf("%w: doro.ask prompt must be a string", mode.ErrInvalidArgument)
			}
			return w.doro.Ask(ctx, msg)
		}),
		"set": mode.NewSyncFunc("doro.set", func(_ context.Context, args []any) (any, error) {
			if len(args) < 1 {
				return nil, fmt.Errorf("%w: doro.set(opts) requires an options object", mode.ErrInvalidArgument)
			}
			opts, ok := args[0].(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%w: doro.set(opts) argument must be an object", mode.ErrInvalidArgument)
			}
			return w.doro.Set(opts)
		}),
		"status": mode.NewSyncFunc("doro.status", func(_ context.Context, _ []any) (any, error) {
			return structToPlainMap(w.doro.Status())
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
