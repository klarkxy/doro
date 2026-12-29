package host

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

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
	SessionID     string           `json:"session_id"`
	Namespace     string           `json:"namespace,omitempty"`
	Name          string           `json:"name"`
	State         SessionState     `json:"state"`
	VMID          string           `json:"vm_id,omitempty"`
	VMGeneration  int              `json:"vm_generation"`
	TurnCount     int              `json:"turn_count"`
	CWD           string           `json:"cwd,omitempty"`
	HasArchive    bool             `json:"has_archive"`
	ArchivedAt    string           `json:"archived_at,omitempty"`
	LastReconcile *ReconcileReport `json:"last_reconcile,omitempty"`

	BackgroundActivity mode.BackgroundActivity `json:"background_activity"`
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
	Notice       string       `json:"notice,omitempty"`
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

// Keep the fields comparable so Status can validate the entire logical
// snapshot, including the VM instance (custom VM IDs may be reused).
type sessionMetadata struct {
	SessionStatusView
	LastArchive  *ArchiveRecord
	historyCount int
	vm           *managedVM
	closing      bool
}

// Capture the VM and generation together. Published archive records are
// immutable. Query the captured VM only after releasing the manager lock.
func (c *SessionControl) metadata() (sessionMetadata, error) {
	c.mgr.mu.Lock()
	defer c.mgr.mu.Unlock()
	s := c.mgr.visibleSessionLocked(c.key)
	if s == nil {
		return sessionMetadata{}, ErrSessionNotFound
	}
	return sessionMetadata{
		SessionStatusView: SessionStatusView{
			SessionID:     s.id,
			Namespace:     s.key.Namespace,
			Name:          s.key.Name,
			State:         s.state,
			VMID:          s.vmIDLocked(),
			VMGeneration:  s.vmGen,
			TurnCount:     s.turnCount,
			CWD:           s.cwd,
			LastReconcile: s.lastReconcile,
		},
		LastArchive:  s.lastArchive,
		historyCount: len(s.history),
		vm:           s.vm,
		closing:      s.opKind == opClosing,
	}, nil
}

// ArchiveInfo returns a read-only view of the session's last archive manifest and history count.
func (c *SessionControl) ArchiveInfo() (ArchiveView, error) {
	snap, err := c.metadata()
	if err != nil {
		return ArchiveView{}, err
	}
	view := ArchiveView{
		SessionID:    snap.SessionID,
		Namespace:    snap.Namespace,
		Name:         snap.Name,
		HistoryCount: snap.historyCount,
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
	c.mgr.mu.Lock()
	defer c.mgr.mu.Unlock()
	s := c.mgr.visibleSessionLocked(c.key)
	if s == nil {
		return nil, ErrSessionNotFound
	}
	if len(s.history) == 0 {
		return []TurnRecord{}, nil
	}
	return s.historyLocked(limit), nil
}

// VM decorators may expose the underlying session through UnwrapVM.
// Bound traversal even for a malformed cycle in a custom adapter.
func (v *managedVM) backgroundActivity() mode.BackgroundActivity {
	vm := v.raw
	for range 16 {
		// An interface holding a nil pointer still satisfies method assertions.
		if value := reflect.ValueOf(vm); value.Kind() == reflect.Pointer && value.IsNil() {
			break
		}
		switch current := vm.(type) {
		case interface {
			BackgroundActivity() mode.BackgroundActivity
		}:
			return current.BackgroundActivity()
		case *ModeVM:
			if sess := current.Session(); sess != nil {
				return sess.BackgroundActivity()
			}
			return mode.BackgroundActivity{State: "unknown"}
		case vmUnwrapper:
			vm = current.UnwrapVM()
		default:
			return mode.BackgroundActivity{State: "unknown"}
		}
	}
	return mode.BackgroundActivity{State: "unknown"}
}

// PublishedIdentity is the logical identity and generation currently safe for
// window submissions. A pending reset or close invalidates live references
// even while another host call is still finishing on the old physical VM.
func (c *SessionControl) PublishedIdentity() (string, int, bool) {
	c.mgr.mu.Lock()
	defer c.mgr.mu.Unlock()
	s := c.mgr.visibleSessionLocked(c.key)
	if s == nil {
		return "", 0, false
	}
	return s.id, s.vmGen, !c.mgr.closed && s.state == StateHot && s.vm != nil && !s.closing && (s.opKind == opNone || s.opKind == opCreatingVM) && s.postTurn == postTurnNone
}

// Status returns read-only status metadata for the logical session.
func (c *SessionControl) Status() (SessionStatusView, error) {
	snap, err := c.metadata()
	if err != nil {
		return SessionStatusView{}, err
	}
	// Never invoke a custom VM under the manager lock. If the probe races
	// a transition, retry once on the new snapshot. Under sustained churn
	// keep the latest metadata but don't attribute an unverified sample.
	for range 2 {
		if snap.vm == nil {
			break
		}
		activity := snap.vm.backgroundActivity()
		next, err := c.metadata()
		if err != nil {
			return SessionStatusView{}, err
		}
		if next == snap {
			snap.BackgroundActivity = activity
			break
		}
		snap = next
	}
	// A blocked Close may still have a live VM. Hide the tombstone only
	// once detached or once the closing VM reports that it has stopped.
	if snap.State == StateHot && (snap.vm == nil || (snap.closing && snap.BackgroundActivity.State == "stopped")) {
		return SessionStatusView{}, ErrSessionNotFound
	}
	view := snap.SessionStatusView
	view.LastReconcile = snap.LastReconcile.Clone()
	if snap.vm == nil && snap.State == StateArchived {
		view.BackgroundActivity.State = "stopped"
	} else if view.BackgroundActivity.State == "" {
		view.BackgroundActivity = mode.BackgroundActivity{State: "unknown"}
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
		Notice:       snap.Notice,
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
	if snap, err := c.metadata(); err == nil {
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
	return mgr.SessionControl(key).ModuleExports(mode.InputLimits{})
}

// ModuleExports builds the session module for a VM with the given host
// boundary limits. The Go status view always includes activity.
func (ctrl *SessionControl) ModuleExports(limits mode.InputLimits) map[string]any {
	return ctrl.ModuleExportsWithCapabilities(limits, nil, nil)
}

// ModuleExportsWithCapabilities builds the session module like ModuleExports
// while attaching normalized host_caps and mounted public module names to
// session.status() (preserving help metadata and single-level depth limits).
func (ctrl *SessionControl) ModuleExportsWithCapabilities(limits mode.InputLimits, hostCaps, modules []string) map[string]any {
	hasCapMeta := hostCaps != nil || modules != nil
	normCaps := slices.Clone(hostCaps)
	if hasCapMeta && normCaps == nil {
		normCaps = []string{}
	}
	normMods := slices.Clone(modules)
	if hasCapMeta && normMods == nil {
		normMods = []string{}
	}
	return map[string]any{
		"archive": sessionModuleFunc("archive", func(_ context.Context, _ []any) (any, error) {
			view, err := ctrl.ArchiveInfo()
			if err != nil {
				return nil, err
			}
			return structToPlainMap(view)
		}),
		"restore": sessionModuleFunc("restore", func(ctx context.Context, args []any) (any, error) {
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
		"history": sessionModuleFunc("history", func(_ context.Context, args []any) (any, error) {
			limit, err := parseOptionalIntArg(args, "limit")
			if err != nil {
				return nil, err
			}
			hist, err := ctrl.History(limit)
			if err != nil {
				return nil, err
			}
			views := make([]any, len(hist))
			for i, rec := range hist {
				entry := HistoryEntryView{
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
				views[i], err = entry.plainValue()
				if err != nil {
					return nil, err
				}
			}
			return views, nil
		}),
		"status": sessionModuleFunc("status", func(_ context.Context, _ []any) (any, error) {
			st, err := ctrl.Status()
			if err != nil {
				return nil, err
			}
			out, err := structToPlainMap(st)
			if err != nil {
				return nil, err
			}
			if limits.MaxDepth == 1 {
				// Preserve the original flat status on single-level hosts.
				delete(out, "background_activity")
				delete(out, "last_reconcile")
			} else if hasCapMeta {
				out["host_caps"] = slices.Clone(normCaps)
				out["modules"] = slices.Clone(normMods)
			}
			return out, nil
		}),
		"reset": sessionModuleFunc("reset", func(ctx context.Context, _ []any) (any, error) {
			res, err := ctrl.Reset(ctx)
			if err != nil {
				return nil, err
			}
			return structToPlainMap(res)
		}),
		"close": sessionModuleFunc("close", func(ctx context.Context, _ []any) (any, error) {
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

// plainValue matches HistoryEntryView's JSON representation, including
// omitted fields and RFC 3339 nanoseconds, without marshaling and reparsing
// every row on the way to the JS runtime.
func (v HistoryEntryView) plainValue() (map[string]any, error) {
	var buf [40]byte
	ts, err := v.Timestamp.AppendText(buf[:0])
	if err != nil {
		return nil, err
	}
	row := make(map[string]any, 12)
	row["turn_seq"] = v.TurnSeq
	row["turn"] = v.Turn
	row["vm_generation"] = v.VMGeneration
	row["timestamp"] = string(ts)
	row["duration"] = int64(v.Duration)
	row["code"] = historyString(v.Code)
	row["status"] = historyString(string(v.Status))
	if v.Actor != "" {
		row["actor"] = historyString(v.Actor)
	}
	if v.Participant != "" {
		row["participant"] = historyString(v.Participant)
	}
	if v.HasResult {
		row["has_result"] = true
	}
	if v.ResultSummary != "" {
		row["result_summary"] = historyString(v.ResultSummary)
	}
	if v.ErrorMessage != "" {
		row["error_message"] = historyString(v.ErrorMessage)
	}
	return row, nil
}

func historyString(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	// encoding/json previously replaced each malformed byte with U+FFFD.
	return string([]rune(s))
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
