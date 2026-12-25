package host

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/doro/mode"
)

// ArchiveBindingView is the JS/host-friendly representation of a binding inside session.archive().
type ArchiveBindingView struct {
	Name             string `json:"name"`
	IsConst          bool   `json:"is_const,omitempty"`
	Type             string `json:"type"`
	SizeBytes        int    `json:"size_bytes,omitempty"`
	Summary          string `json:"summary,omitempty"`
	Restorable       bool   `json:"restorable"`
	UnarchivedReason string `json:"unarchived_reason,omitempty"`
}

// ArchiveView is the read-only archive manifest returned by session.archive().
type ArchiveView struct {
	SessionID       string               `json:"session_id"`
	Namespace       string               `json:"namespace,omitempty"`
	Name            string               `json:"name"`
	HasArchive      bool                 `json:"has_archive"`
	ArchivedAt      string               `json:"archived_at,omitempty"`
	Reason          ArchiveReason        `json:"reason,omitempty"`
	VMGeneration    int                  `json:"vm_generation,omitempty"`
	Bindings        []ArchiveBindingView `json:"bindings,omitempty"`
	FilteredEnvKeys []string             `json:"filtered_env_keys,omitempty"`
	Note            string               `json:"note,omitempty"`
	HistoryCount    int                  `json:"history_count"`
}

// HistoryEntryView is the JS-facing entry returned by `session.history()`,
// aligned with window.PublicTurn (`turn_seq`, `actor`) while preserving host
// TurnRecord fields (`turn`, `participant`, `vm_generation`, etc.) for
// backwards compatibility.
type HistoryEntryView struct {
	TurnSeq       int           `json:"turn_seq"`
	Turn          int           `json:"turn"`
	VMGeneration  int           `json:"vm_generation"`
	Actor         string        `json:"actor,omitempty"`
	Participant   string        `json:"participant,omitempty"`
	Timestamp     time.Time     `json:"timestamp"`
	Duration      time.Duration `json:"duration"`
	Code          string        `json:"code"`
	Status        mode.Status   `json:"status"`
	HasResult     bool          `json:"has_result,omitempty"`
	ResultSummary string        `json:"result_summary,omitempty"`
	ErrorMessage  string        `json:"error_message,omitempty"`
}

// SessionStatusView is the read-only metadata returned by session.status().
type SessionStatusView struct {
	SessionID    string       `json:"session_id"`
	Namespace    string       `json:"namespace,omitempty"`
	Name         string       `json:"name"`
	State        SessionState `json:"state"`
	VMID         string       `json:"vm_id,omitempty"`
	VMGeneration int          `json:"vm_generation"`
	TurnCount    int          `json:"turn_count"`
	CWD          string       `json:"cwd,omitempty"`
	HasArchive   bool         `json:"has_archive"`
	ArchivedAt   string       `json:"archived_at,omitempty"`
}

// SessionActionResult reports the outcome of session.reset() or session.close().
// When invoked from inside an active JS turn, Scheduled is true and the action executes
// atomically as soon as the turn finishes.
type SessionActionResult struct {
	Action       string       `json:"action"`
	Scheduled    bool         `json:"scheduled"`
	SessionID    string       `json:"session_id"`
	State        SessionState `json:"state"`
	VMGeneration int          `json:"vm_generation"`
}

// SessionControl provides host-side control operations for a single logical Session,
// backing the in-window `session` JS API (`archive`, `restore`, `history`, `status`,
// `reset`, `close`).
type SessionControl struct {
	mgr *Manager
	key SessionKey
}

// SessionControl returns a SessionControl handle bound to key.
func (m *Manager) SessionControl(key SessionKey) *SessionControl {
	return &SessionControl{
		mgr: m,
		key: key.Normalize(),
	}
}

// ResolveSessionKey resolves a caller-supplied session name within namespace.
// If rawName equals SessionNameNew ("new"), a fresh unique session name (combining
// a monotonic sequence with 64 bits of crypto/rand entropy) is allocated via
// NewUniqueName and allocated=true is returned.
func (m *Manager) ResolveSessionKey(namespace, rawName string) (key SessionKey, allocated bool, err error) {
	ns := strings.TrimSpace(namespace)
	if ns != "" {
		ns = strings.Clone(ns)
	}
	name := strings.TrimSpace(rawName)
	if name == "" {
		return SessionKey{}, false, ErrInvalidSessionName
	}
	if strings.EqualFold(name, SessionNameNew) {
		unique := m.NewUniqueName("s")
		return SessionKey{Namespace: ns, Name: unique}, true, nil
	}
	return SessionKey{Namespace: ns, Name: strings.Clone(name)}, false, nil
}

// ArchiveInfo returns a read-only view of the session's last archive manifest and history count.
func (c *SessionControl) ArchiveInfo() (ArchiveView, error) {
	snap, ok := c.mgr.Get(c.key)
	if !ok {
		return ArchiveView{}, ErrSessionNotFound
	}
	view := ArchiveView{
		SessionID:    snap.SessionID,
		Namespace:    snap.Key.Namespace,
		Name:         snap.Key.Name,
		HistoryCount: len(snap.History),
	}
	if snap.LastArchive != nil {
		view.HasArchive = true
		if !snap.LastArchive.ArchivedAt.IsZero() {
			view.ArchivedAt = snap.LastArchive.ArchivedAt.UTC().Format(time.RFC3339)
		}
		view.Reason = snap.LastArchive.Reason
		view.VMGeneration = snap.LastArchive.VMGeneration
		view.FilteredEnvKeys = append([]string(nil), snap.LastArchive.FilteredEnvKeys...)
		view.Note = snap.LastArchive.Note
		if len(snap.LastArchive.Bindings) > 0 {
			view.Bindings = make([]ArchiveBindingView, len(snap.LastArchive.Bindings))
			for i, b := range snap.LastArchive.Bindings {
				view.Bindings[i] = ArchiveBindingView{
					Name:             b.Name,
					IsConst:          b.IsConst,
					Type:             b.Type,
					SizeBytes:        b.SizeBytes,
					Summary:          b.Summary,
					Restorable:       b.Restorable,
					UnarchivedReason: b.DroppedReason,
				}
			}
		}
	}
	return view, nil
}

// Restore performs best-effort restoration of serialized top-level bindings from the
// session's last archive (or all restorable bindings when names is empty).
// If the attached physical VM implements SlotRestorer, values are restored directly
// into VM slots; decoded values are also returned in RestoreReport.Values for JS callers.
func (c *SessionControl) Restore(ctx context.Context, names []string) (RestoreReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return RestoreReport{}, err
	}
	return c.mgr.restoreSessionArchive(ctx, c.key, names)
}

// History returns public turn records preserved across VM generations.
// When limit > 0, at most the most recent limit records are returned.
// Always returns a non-nil slice so JS callers receive [] rather than null.
func (c *SessionControl) History(limit int) ([]TurnRecord, error) {
	snap, ok := c.mgr.Get(c.key)
	if !ok {
		return nil, ErrSessionNotFound
	}
	if len(snap.History) == 0 {
		return []TurnRecord{}, nil
	}
	if limit > 0 && len(snap.History) > limit {
		return append([]TurnRecord(nil), snap.History[len(snap.History)-limit:]...), nil
	}
	return snap.History, nil
}

// Status returns read-only status metadata for the logical session.
func (c *SessionControl) Status() (SessionStatusView, error) {
	snap, ok := c.mgr.Get(c.key)
	if !ok {
		return SessionStatusView{}, ErrSessionNotFound
	}
	view := SessionStatusView{
		SessionID:    snap.SessionID,
		Namespace:    snap.Key.Namespace,
		Name:         snap.Key.Name,
		State:        snap.State,
		VMID:         snap.VMID,
		VMGeneration: snap.VMGeneration,
		TurnCount:    snap.TurnCount,
		CWD:          snap.CWD,
	}
	if snap.LastArchive != nil {
		view.HasArchive = true
		if !snap.LastArchive.ArchivedAt.IsZero() {
			view.ArchivedAt = snap.LastArchive.ArchivedAt.UTC().Format(time.RFC3339)
		}
	}
	return view, nil
}

// Reset replaces the session's physical VM (incrementing VMGeneration).
// If called while a foreground turn is executing on this session, Reset schedules a
// post-turn reset so the current turn finishes cleanly before the VM is recycled.
func (c *SessionControl) Reset(ctx context.Context) (SessionActionResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if scheduled, res, err := c.mgr.schedulePostTurnAction(c.key, postTurnReset); err != nil {
		return SessionActionResult{}, err
	} else if scheduled {
		return res, nil
	}

	snap, err := c.mgr.Reset(ctx, c.key)
	if err != nil {
		return SessionActionResult{}, err
	}
	return SessionActionResult{
		Action:       "reset",
		Scheduled:    false,
		SessionID:    snap.SessionID,
		State:        snap.State,
		VMGeneration: snap.VMGeneration,
	}, nil
}

// Close terminates the logical session and removes any persisted archive.
// If called while a foreground turn is executing on this session, Close schedules a
// post-turn close so the current turn returns cleanly before the session closes.
func (c *SessionControl) Close(ctx context.Context) (SessionActionResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if scheduled, res, err := c.mgr.schedulePostTurnAction(c.key, postTurnClose); err != nil {
		return SessionActionResult{}, err
	} else if scheduled {
		return res, nil
	}

	var sessionID string
	var vmGen int
	if snap, ok := c.mgr.Get(c.key); ok {
		sessionID = snap.SessionID
		vmGen = snap.VMGeneration
	}
	if err := c.mgr.CloseSession(ctx, c.key); err != nil {
		return SessionActionResult{}, err
	}
	return SessionActionResult{
		Action:       "close",
		Scheduled:    false,
		SessionID:    sessionID,
		State:        StateClosed,
		VMGeneration: vmGen,
	}, nil
}

// SessionModuleExports builds a native module export map suitable for registering as
// `require("session")` (or wiring to a global `session` object) inside a VM.
//
// Exposed methods:
//   - archive()          -> ArchiveView
//   - restore(names?)    -> RestoreReport (accepts no arg, a single name string, or an array of names)
//   - history(limit?)    -> []TurnRecord
//   - status()           -> SessionStatusView
//   - reset()            -> SessionActionResult
//   - close()            -> SessionActionResult
func SessionModuleExports(mgr *Manager, key SessionKey) map[string]any {
	ctrl := mgr.SessionControl(key)
	return map[string]any{
		"archive": mode.NewFunc("session.archive", func(_ context.Context, _ []any) (any, error) {
			view, err := ctrl.ArchiveInfo()
			if err != nil {
				return nil, err
			}
			return structToPlainMap(view)
		}),
		"restore": mode.NewFunc("session.restore", func(ctx context.Context, args []any) (any, error) {
			names, err := parseRestoreNamesArg(args)
			if err != nil {
				return nil, err
			}
			rep, err := ctrl.Restore(ctx, names)
			if err != nil {
				return nil, err
			}
			return structToPlainMap(rep)
		}),
		"history": mode.NewFunc("session.history", func(_ context.Context, args []any) (any, error) {
			limit, err := parseOptionalIntArg(args, "limit")
			if err != nil {
				return nil, err
			}
			hist, err := ctrl.History(limit)
			if err != nil {
				return nil, err
			}
			views := make([]HistoryEntryView, len(hist))
			for i, rec := range hist {
				views[i] = HistoryEntryView{
					TurnSeq:       rec.Turn,
					Turn:          rec.Turn,
					VMGeneration:  rec.VMGeneration,
					Actor:         rec.Participant,
					Participant:   rec.Participant,
					Timestamp:     rec.Timestamp,
					Duration:      rec.Duration,
					Code:          rec.Code,
					Status:        rec.Status,
					HasResult:     rec.HasResult,
					ResultSummary: rec.ResultSummary,
					ErrorMessage:  rec.ErrorMessage,
				}
			}
			return structToPlainSlice(views)
		}),
		"status": mode.NewFunc("session.status", func(_ context.Context, _ []any) (any, error) {
			st, err := ctrl.Status()
			if err != nil {
				return nil, err
			}
			return structToPlainMap(st)
		}),
		"reset": mode.NewFunc("session.reset", func(ctx context.Context, _ []any) (any, error) {
			res, err := ctrl.Reset(ctx)
			if err != nil {
				return nil, err
			}
			return structToPlainMap(res)
		}),
		"close": mode.NewFunc("session.close", func(ctx context.Context, _ []any) (any, error) {
			res, err := ctrl.Close(ctx)
			if err != nil {
				return nil, err
			}
			return structToPlainMap(res)
		}),
	}
}

func parseRestoreNamesArg(args []any) ([]string, error) {
	if len(args) == 0 || args[0] == nil {
		return nil, nil
	}
	switch v := args[0].(type) {
	case string:
		name := strings.TrimSpace(v)
		if name == "" {
			return nil, fmt.Errorf("%w: restore name must be non-empty", mode.ErrInvalidArgument)
		}
		return []string{name}, nil
	case []any:
		out := make([]string, 0, len(v))
		for i, elem := range v {
			s, ok := elem.(string)
			if !ok || strings.TrimSpace(s) == "" {
				return nil, fmt.Errorf("%w: restore names[%d] must be a non-empty string", mode.ErrInvalidArgument, i)
			}
			out = append(out, strings.TrimSpace(s))
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%w: restore expects an optional string or string[]", mode.ErrInvalidArgument)
	}
}

func parseOptionalIntArg(args []any, argName string) (int, error) {
	if len(args) == 0 || args[0] == nil {
		return 0, nil
	}
	switch v := args[0].(type) {
	case int64:
		if v < 0 {
			return 0, fmt.Errorf("%w: %s must be >= 0", mode.ErrInvalidArgument, argName)
		}
		return int(v), nil
	case float64:
		if v < 0 || v != float64(int64(v)) {
			return 0, fmt.Errorf("%w: %s must be a non-negative integer", mode.ErrInvalidArgument, argName)
		}
		return int(v), nil
	default:
		return 0, fmt.Errorf("%w: %s must be a non-negative integer", mode.ErrInvalidArgument, argName)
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

func structToPlainSlice(v any) ([]any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out []any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	if out == nil {
		return []any{}, nil
	}
	return out, nil
}

func buildRestorePlan(rec *ArchiveRecord, requested []string) (toRestore map[string]json.RawMessage, skipped []SkippedBinding) {
	if rec == nil {
		for _, name := range requested {
			skipped = append(skipped, SkippedBinding{Name: name, Reason: "no archive available"})
		}
		return nil, skipped
	}

	bindingByName := make(map[string]BindingSummary, len(rec.Bindings))
	for _, b := range rec.Bindings {
		bindingByName[b.Name] = b
	}

	var targets []string
	if len(requested) > 0 {
		seen := make(map[string]struct{}, len(requested))
		for _, raw := range requested {
			name := strings.TrimSpace(raw)
			if name == "" {
				continue
			}
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			targets = append(targets, name)
		}
	} else {
		seen := make(map[string]struct{}, len(rec.Bindings)+len(rec.Snapshots))
		for _, b := range rec.Bindings {
			seen[b.Name] = struct{}{}
			targets = append(targets, b.Name)
		}
		for name := range rec.Snapshots {
			if _, ok := seen[name]; !ok {
				targets = append(targets, name)
			}
		}
		slices.Sort(targets)
	}

	toRestore = make(map[string]json.RawMessage)
	for _, name := range targets {
		if raw, ok := rec.Snapshots[name]; ok && len(raw) > 0 && json.Valid(raw) {
			cp := make(json.RawMessage, len(raw))
			copy(cp, raw)
			toRestore[name] = cp
			continue
		}
		if b, ok := bindingByName[name]; ok {
			reason := b.DroppedReason
			if reason == "" {
				reason = "no snapshot available"
			}
			skipped = append(skipped, SkippedBinding{Name: name, Reason: reason})
		} else {
			skipped = append(skipped, SkippedBinding{Name: name, Reason: "binding not found in archive"})
		}
	}

	slices.SortFunc(skipped, func(a, b SkippedBinding) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return toRestore, skipped
}
