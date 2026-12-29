// Package host decouples logical Sessions (L4) from physical JS runtime VMs (L5)
// and implements the Host Hot VM Pool scheduler (L3).
//
// A logical Session has a 1 : 0..1 relationship with a physical VM:
//   - StateHot:      1 live VM attached
//   - StateArchived: 0 VMs attached; logical identity, CWD, Env, history, and archive metadata preserved
//   - StateClosed:   terminal; VM closed and logical session removed from active management
package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"time"

	"github.com/klarkxy/doro/mode"
)

const (
	// DefaultMaxHotVMs is the default maximum number of simultaneously live Hot VMs
	// managed by a Host Manager. Zero disables the hot VM cap (unlimited).
	DefaultMaxHotVMs = 64

	// DefaultIdleTTL is the default foreground-inactivity duration after which an
	// idle Hot session is automatically demoted to StateArchived. Zero disables TTL.
	DefaultIdleTTL = 30 * time.Minute

	// DefaultShutdownArchiveTimeout bounds archive hooks invoked during Manager.Close
	// so a slow or stuck persistence store cannot hang host shutdown indefinitely.
	DefaultShutdownArchiveTimeout = 10 * time.Second

	// StatusSessionArchived is returned by Submit under WakeTwoBeat when a request
	// hits an Archived session: a fresh VM is attached to the logical session, the
	// submitted code is NOT executed on this turn, and the caller is notified.
	StatusSessionArchived mode.Status = "session_archived"

	// SessionNameNew is the special session name sentinel requesting Host-allocated
	// unique session naming (e.g. MCP `session: "new"` to avoid swarm collisions).
	SessionNameNew = "new"
)

// Sentinel errors returned by Manager operations.
var (
	// ErrPoolBusy indicates every Hot VM slot is in use or reserved by a
	// foreground turn, so no further idle VM can be demoted via LRU.
	// Callers may retry once an active turn finishes.
	ErrPoolBusy = errors.New("host: hot VM pool is busy")

	// ErrSessionBusy indicates the target logical session is currently executing
	// another foreground turn or exclusive lifecycle transition.
	ErrSessionBusy = errors.New("host: session is busy")

	// ErrSessionNotFound indicates no active or archived logical session exists for the key.
	ErrSessionNotFound = errors.New("host: session not found")

	// ErrSessionClosed indicates the target logical session was concurrently closed.
	ErrSessionClosed = errors.New("host: session is closed")

	// ErrInvalidSessionName indicates an empty or invalid logical session name.
	ErrInvalidSessionName = errors.New("host: invalid session name")

	// ErrHostClosed indicates the Host Manager has been closed.
	ErrHostClosed = errors.New("host: manager is closed")
)

// PoolBusyError is a structured, retryable overload error wrapping ErrPoolBusy.
type PoolBusyError struct {
	MaxHotVMs int
	HotVMs    int
	BusyVMs   int
}

func (e *PoolBusyError) Error() string {
	return fmt.Sprintf("%s (%d/%d hot VMs busy; retry after a running turn completes)", ErrPoolBusy.Error(), e.BusyVMs, e.MaxHotVMs)
}

// Unwrap returns ErrPoolBusy so errors.Is(err, ErrPoolBusy) matches.
func (e *PoolBusyError) Unwrap() error { return ErrPoolBusy }

// Retryable reports that callers may retry once a busy turn completes.
func (e *PoolBusyError) Retryable() bool { return true }

// SessionKey uniquely addresses a logical Session within a Host Manager.
// Namespace isolates sessions across workspaces or projects (empty string is the default namespace).
type SessionKey struct {
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
}

// Normalize trims surrounding whitespace from Namespace and Name and detaches
// backing string memory so short names never pin large padded buffers.
func (k SessionKey) Normalize() SessionKey {
	ns := strings.TrimSpace(k.Namespace)
	if ns != "" {
		ns = strings.Clone(ns)
	}
	name := strings.TrimSpace(k.Name)
	if name != "" {
		name = strings.Clone(name)
	}
	return SessionKey{
		Namespace: ns,
		Name:      name,
	}
}

// Validate checks that Name is non-empty after normalization.
func (k SessionKey) Validate() error {
	if strings.TrimSpace(k.Name) == "" {
		return ErrInvalidSessionName
	}
	return nil
}

// String returns a human-readable display identifier for logs and notices.
// File-backed ArchiveStore implementations should encode Namespace and Name separately
// (e.g. via hashing or length-prefixed encoding) rather than using String() as a path.
func (k SessionKey) String() string {
	n := k.Normalize()
	if n.Namespace == "" {
		return n.Name
	}
	return n.Namespace + "/" + n.Name
}

// SessionState represents the lifecycle state of a logical Session.
type SessionState string

const (
	// StateHot means the logical Session currently has 1 live physical VM attached.
	StateHot SessionState = "hot"

	// StateArchived means the physical VM has been closed and released, while the
	// logical Session identity, CWD, Env, history, and archive metadata remain preserved.
	StateArchived SessionState = "archived"

	// StateClosed is the terminal state: the physical VM is closed and the session
	// is removed from active management.
	StateClosed SessionState = "closed"
)

// ArchiveReason explains why a Hot session was demoted to Archived.
type ArchiveReason string

const (
	ArchiveReasonIdleTTL      ArchiveReason = "idle_ttl"
	ArchiveReasonLRUEviction  ArchiveReason = "lru_eviction"
	ArchiveReasonManual       ArchiveReason = "manual"
	ArchiveReasonHostShutdown ArchiveReason = "host_shutdown"
	ArchiveReasonVMClosed     ArchiveReason = "vm_closed"
)

// WakePolicy controls how Manager.Submit handles a request targeting a StateArchived session.
type WakePolicy int

const (
	// WakeDirect attaches a fresh VM to the archived logical session (incrementing
	// VMGeneration) and immediately executes the submitted code. Suitable for human
	// clients (e.g. TUI) that display an archive banner without blocking input.
	WakeDirect WakePolicy = iota

	// WakeTwoBeat attaches a fresh VM to the archived logical session (incrementing
	// VMGeneration) so the session transitions back to StateHot, but does NOT execute
	// the submitted code on this first turn. Instead Submit returns StatusSessionArchived
	// with PreviousArchive and Notice so model clients (e.g. MCP) can react before
	// executing on the next turn without extra parameters.
	//
	// If the newly woken VM is evicted again by LRU/IdleTTL before the model sends
	// Beat 2, Beat 2 still executes directly rather than looping on StatusSessionArchived.
	WakeTwoBeat
)

// TurnRecord stores lightweight public history metadata for one executed turn,
// preserved on the logical Session across VM archive/wake generations.
type TurnRecord struct {
	Turn          int           `json:"turn"`
	VMGeneration  int           `json:"vm_generation"`
	Participant   string        `json:"participant,omitempty"`
	Timestamp     time.Time     `json:"timestamp"`
	Duration      time.Duration `json:"duration"`
	Code          string        `json:"code"`
	Status        mode.Status   `json:"status"`
	HasResult     bool          `json:"has_result,omitempty"`
	ResultSummary string        `json:"result_summary,omitempty"`
	ErrorMessage  string        `json:"error_message,omitempty"`
}

// BindingSummary describes a top-level VM binding captured before archiving.
// Populated by an optional ArchiveObserver or ArchiveStore (e.g. cold persistence in #91).
type BindingSummary struct {
	Name          string `json:"name"`
	IsConst       bool   `json:"is_const,omitempty"`
	Type          string `json:"type"`
	SizeBytes     int    `json:"size_bytes,omitempty"`
	Summary       string `json:"summary,omitempty"`
	Restorable    bool   `json:"restorable,omitempty"`
	DroppedReason string `json:"dropped_reason,omitempty"`
}

// ArchiveRecord captures metadata about a session's transition from Hot to Archived.
type ArchiveRecord struct {
	ArchivedAt      time.Time                  `json:"archived_at"`
	Reason          ArchiveReason              `json:"reason"`
	VMGeneration    int                        `json:"vm_generation"`
	Bindings        []BindingSummary           `json:"bindings,omitempty"`
	Snapshots       map[string]json.RawMessage `json:"snapshots,omitempty"`
	FilteredEnvKeys []string                   `json:"filtered_env_keys,omitempty"`
	Note            string                     `json:"note,omitempty"`
	Extra           map[string]any             `json:"extra,omitempty"`
}

// PersistedFileState records the last known on-disk digest of a file mutated
// during a logical session so disk-reconciled resume (#416/#10) can detect
// external drift without auto-replaying side effects.
type PersistedFileState struct {
	Path            string `json:"path"`
	DisplayPath     string `json:"display_path,omitempty"`
	RootIndex       int    `json:"root_index,omitempty"`
	HasRootIndex    bool   `json:"has_root_index,omitempty"`
	LastWrittenHash string `json:"last_written_hash,omitempty"`
	ChangeType      string `json:"change_type,omitempty"` // "created" | "modified" | "deleted"
}

// ResumeMetadata captures optional task-level side-effect metadata attached at
// archive time for disk-reconciled safe resume (#416/#10).
type ResumeMetadata struct {
	TouchedFiles       []PersistedFileState `json:"touched_files,omitempty"`
	HadRunningBGProcs  int                  `json:"had_running_bg_procs,omitempty"`
	HadUnknownReceipts bool                 `json:"had_unknown_receipts,omitempty"`
}

// SnapshotMetadataProvider optionally supplies ResumeMetadata when a logical
// session transitions to StateArchived (e.g. reading active filediff.Tracker,
// bgproc.Manager, and unknown-outcome receipt flags).
type SnapshotMetadataProvider func(ctx context.Context, key SessionKey, vm VM) ResumeMetadata

// ResumeMetadataProvider may optionally be implemented by a custom VM (or
// decorator VM) to supply ResumeMetadata during archive capture.
type ResumeMetadataProvider interface {
	ResumeMetadata(ctx context.Context) ResumeMetadata
}

// MaxPersistedTouchedFiles bounds the number of deduplicated PersistedFileState
// entries retained on an archive across re-archive generations.
const MaxPersistedTouchedFiles = 512

func dedupPersistedFiles(in []PersistedFileState) []PersistedFileState {
	if len(in) == 0 {
		return nil
	}
	out := make([]PersistedFileState, 0, min(len(in), MaxPersistedTouchedFiles))
	pos := make(map[string]int, len(in))
	for _, tf := range in {
		if strings.TrimSpace(tf.Path) == "" {
			continue
		}
		clean := filepath.ToSlash(filepath.Clean(tf.Path))
		key := clean
		if tf.HasRootIndex {
			key = fmt.Sprintf("root:%d:%s", tf.RootIndex, clean)
		}
		if idx, exists := pos[key]; exists {
			out[idx] = tf
		} else {
			pos[key] = len(out)
			out = append(out, tf)
		}
	}
	if len(out) > MaxPersistedTouchedFiles {
		out = append([]PersistedFileState(nil), out[len(out)-MaxPersistedTouchedFiles:]...)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func cloneResumeMetadata(in ResumeMetadata) ResumeMetadata {
	return ResumeMetadata{
		TouchedFiles:       dedupPersistedFiles(in.TouchedFiles),
		HadRunningBGProcs:  max(0, in.HadRunningBGProcs),
		HadUnknownReceipts: in.HadUnknownReceipts,
	}
}

func mergeResumeMetadata(a, b ResumeMetadata) ResumeMetadata {
	combined := make([]PersistedFileState, 0, len(a.TouchedFiles)+len(b.TouchedFiles))
	combined = append(combined, a.TouchedFiles...)
	combined = append(combined, b.TouchedFiles...)
	out := ResumeMetadata{
		TouchedFiles:       dedupPersistedFiles(combined),
		HadRunningBGProcs:  max(0, max(a.HadRunningBGProcs, b.HadRunningBGProcs)),
		HadUnknownReceipts: a.HadUnknownReceipts || b.HadUnknownReceipts,
	}
	return out
}

// PersistedSession is the serializable logical session payload exchanged with ArchiveStore.
type PersistedSession struct {
	SessionID          string               `json:"session_id"`
	Key                SessionKey           `json:"key"`
	VMGeneration       int                  `json:"vm_generation"`
	TurnCount          int                  `json:"turn_count"`
	InitialCWD         string               `json:"initial_cwd,omitempty"`
	CWD                string               `json:"cwd,omitempty"`
	Env                map[string]string    `json:"env,omitempty"`
	UnsetEnv           []string             `json:"unset_env,omitempty"`
	History            []TurnRecord         `json:"history,omitempty"`
	CreatedAt          time.Time            `json:"created_at"`
	LastActiveAt       time.Time            `json:"last_active_at"`
	Archive            ArchiveRecord        `json:"archive"`
	TouchedFiles       []PersistedFileState `json:"touched_files,omitempty"`
	HadRunningBGProcs  int                  `json:"had_running_bg_procs,omitempty"`
	HadUnknownReceipts bool                 `json:"had_unknown_receipts,omitempty"`
}

// SessionSnapshot is an immutable point-in-time view of a logical Session.
type SessionSnapshot struct {
	SessionID     string            `json:"session_id"`
	Key           SessionKey        `json:"key"`
	State         SessionState      `json:"state"`
	VMID          string            `json:"vm_id,omitempty"`
	VMGeneration  int               `json:"vm_generation"`
	TurnCount     int               `json:"turn_count"`
	Busy          bool              `json:"busy"`
	CWD           string            `json:"cwd,omitempty"`
	Env           map[string]string `json:"env,omitempty"`
	UnsetEnv      []string          `json:"unset_env,omitempty"`
	History       []TurnRecord      `json:"history,omitempty"`
	CreatedAt     time.Time         `json:"created_at"`
	LastActiveAt  time.Time         `json:"last_active_at"`
	LastArchive   *ArchiveRecord    `json:"last_archive,omitempty"`
	LastReconcile *ReconcileReport  `json:"last_reconcile,omitempty"`
	Notice        string            `json:"notice,omitempty"`
}

// Stats reports point-in-time host pool counters and configuration.
// HotVMs includes idle VMs being archived until physical close completes.
// IdleVMs counts VMs without a foreground turn, including those reserved
// for archival. Closed means admission has stopped; Close waits for drain.
type Stats struct {
	LogicalSessions     int           `json:"logical_sessions"`
	HotVMs              int           `json:"hot_vms"`
	BusyVMs             int           `json:"busy_vms"`
	IdleVMs             int           `json:"idle_vms"`
	ArchivedSessions    int           `json:"archived_sessions"`
	MaxHotVMs           int           `json:"max_hot_vms"`
	IdleTTL             time.Duration `json:"idle_ttl"`
	ActiveEphemeral     int           `json:"active_ephemeral"`
	TotalEphemeralRuns  uint64        `json:"total_ephemeral_runs"`
	TotalIdleDemotions  uint64        `json:"total_idle_demotions"`
	TotalLRUDemotions   uint64        `json:"total_lru_demotions"`
	TotalPoolBusyErrors uint64        `json:"total_pool_busy_errors"`
	Closed              bool          `json:"closed"`
}

// AcquireOptions configures Manager.Acquire when creating or waking a named session.
type AcquireOptions struct {
	// CWD sets the initial logical working directory when creating a new logical session.
	// Ignored when acquiring an already existing session.
	CWD string

	// Env sets initial logical environment overrides when creating a new logical session.
	// Ignored when acquiring an already existing session.
	Env map[string]string
}

// AcquireResult describes the outcome of Manager.Acquire.
type AcquireResult struct {
	Session         SessionSnapshot  `json:"session"`
	Created         bool             `json:"created,omitempty"`
	WokeFromArchive bool             `json:"woke_from_archive,omitempty"`
	PreviousArchive *ArchiveRecord   `json:"previous_archive,omitempty"`
	Reconcile       *ReconcileReport `json:"reconcile,omitempty"`
	Notice          string           `json:"notice,omitempty"`
}

// SubmitOptions configures a foreground turn submitted via Manager.Submit.
type SubmitOptions struct {
	// WakePolicy controls whether hitting an Archived session executes immediately
	// (WakeDirect) or wakes the VM and returns StatusSessionArchived without running
	// the submitted code (WakeTwoBeat).
	WakePolicy WakePolicy

	// Participant identifies who submitted the turn (e.g. "user", "doro", "mcp")
	// for public TurnRecord history metadata.
	Participant string

	// LogicalTurnSeq aligns the VM's _n, filenames and receipts with
	// persisted host history. TurnCount tracks the last public number,
	// including gaps from MinTurnSeq. Requests rejected before allocation
	// do not enter history. Per-generation runners leave this disabled.
	LogicalTurnSeq bool

	// OmitPreviousArchive skips the caller-owned snapshot copy when a
	// frontend only uses the wake notice. Restore and ArchiveInfo still
	// have access to the complete archive held by the manager.
	OmitPreviousArchive bool

	// CWD sets the initial logical working directory if a brand-new logical session is created.
	CWD string

	// Env sets initial logical environment overrides if a brand-new logical session is created.
	Env map[string]string
}

func (o SubmitOptions) previousArchive(rec *ArchiveRecord) *ArchiveRecord {
	if o.OmitPreviousArchive {
		return nil
	}
	return cloneArchiveRecord(rec)
}

// SubmitResult describes the outcome of Manager.Submit or Manager.RunEphemeral.
// SessionID is always the stable logical Session identity across VM generations;
// VMID identifies the VM after any scheduled reset. Result.SessionID is
// the physical VM that ran the turn.
// State reflects availability at turn cleanup. A concurrent CloseSession
// retires the session (StateClosed), while Close retains the logical session
// (StateArchived). Both set Result.SessionClosed without changing the VM's
// status, value, or original error.
type SubmitResult struct {
	SessionID       string           `json:"session_id,omitempty"`
	Key             SessionKey       `json:"key,omitempty"`
	State           SessionState     `json:"state"`
	VMID            string           `json:"vm_id,omitempty"`
	VMGeneration    int              `json:"vm_generation"`
	Turn            int              `json:"turn,omitempty"`
	Ephemeral       bool             `json:"ephemeral,omitempty"`
	WokeFromArchive bool             `json:"woke_from_archive,omitempty"`
	ResetAfterTurn  bool             `json:"reset_after_turn,omitempty"`
	CodeExecuted    bool             `json:"code_executed"`
	Notice          string           `json:"notice,omitempty"`
	PreviousArchive *ArchiveRecord   `json:"previous_archive,omitempty"`
	Reconcile       *ReconcileReport `json:"reconcile,omitempty"`
	Result          mode.Result      `json:"result"`
}

// EphemeralOptions configures Manager.RunEphemeral.
type EphemeralOptions struct {
	CWD string
	Env map[string]string
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	return maps.Clone(in)
}

func deepCloneAnyMap(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = deepCloneAny(v)
	}
	return out
}

func deepCloneAny(v any) any {
	switch val := v.(type) {
	case map[string]any:
		return deepCloneAnyMap(val)
	case map[string]string:
		return cloneStringMap(val)
	case []any:
		if val == nil {
			return nil
		}
		out := make([]any, len(val))
		for i, elem := range val {
			out[i] = deepCloneAny(elem)
		}
		return out
	case []string:
		if val == nil {
			return nil
		}
		return append([]string(nil), val...)
	default:
		return v
	}
}

func cloneSnapshotMap(in map[string]json.RawMessage) map[string]json.RawMessage {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]json.RawMessage, len(in))
	for k, v := range in {
		if v == nil {
			out[k] = nil
			continue
		}
		cp := make(json.RawMessage, len(v))
		copy(cp, v)
		out[k] = cp
	}
	return out
}

func cloneArchiveMetadata(in *ArchiveRecord) *ArchiveRecord {
	if in == nil {
		return nil
	}
	cp := *in
	cp.Snapshots = nil
	if len(in.Bindings) > 0 {
		cp.Bindings = append([]BindingSummary(nil), in.Bindings...)
	}
	if len(in.FilteredEnvKeys) > 0 {
		cp.FilteredEnvKeys = append([]string(nil), in.FilteredEnvKeys...)
	}
	cp.Extra = deepCloneAnyMap(in.Extra)
	return &cp
}

func cloneArchiveRecord(in *ArchiveRecord) *ArchiveRecord {
	if in == nil {
		return nil
	}
	cp := *in
	if len(in.Bindings) > 0 {
		cp.Bindings = append([]BindingSummary(nil), in.Bindings...)
	}
	cp.Snapshots = cloneSnapshotMap(in.Snapshots)
	if len(in.FilteredEnvKeys) > 0 {
		cp.FilteredEnvKeys = append([]string(nil), in.FilteredEnvKeys...)
	}
	cp.Extra = deepCloneAnyMap(in.Extra)
	return &cp
}

func mergeArchiveRecord(base ArchiveRecord, enriched *ArchiveRecord) ArchiveRecord {
	if enriched == nil {
		return base
	}
	merged := *cloneArchiveRecord(enriched)
	if merged.ArchivedAt.IsZero() {
		merged.ArchivedAt = base.ArchivedAt
	}
	if merged.Reason == "" {
		merged.Reason = base.Reason
	}
	if merged.VMGeneration == 0 {
		merged.VMGeneration = base.VMGeneration
	}
	if merged.Note == "" {
		merged.Note = base.Note
	}
	if len(merged.Bindings) == 0 && len(base.Bindings) > 0 {
		merged.Bindings = append([]BindingSummary(nil), base.Bindings...)
	}
	if len(base.Snapshots) > 0 {
		combined := cloneSnapshotMap(base.Snapshots)
		for k, v := range merged.Snapshots {
			// merged already owns these bytes, including overlapping keys.
			combined[k] = v
		}
		merged.Snapshots = combined
	}
	if len(merged.FilteredEnvKeys) == 0 && len(base.FilteredEnvKeys) > 0 {
		merged.FilteredEnvKeys = append([]string(nil), base.FilteredEnvKeys...)
	}
	if len(base.Extra) > 0 {
		combined := deepCloneAnyMap(base.Extra)
		for k, v := range merged.Extra {
			combined[k] = v
		}
		merged.Extra = combined
	}
	return merged
}

func trimAndCloneHistory(in []TurnRecord, maxEntries int) []TurnRecord {
	if len(in) == 0 {
		return nil
	}
	if maxEntries > 0 && len(in) > maxEntries {
		in = in[len(in)-maxEntries:]
	}
	return append([]TurnRecord(nil), in...)
}
