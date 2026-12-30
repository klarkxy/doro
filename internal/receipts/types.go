// Package receipts records bounded, redacted per-turn host action receipts
// correlating run_code turns to actual filesystem, command, background-process,
// and downstream MCP operations (#419).
//
// Privacy & safety invariants:
//   - Receipts NEVER capture raw JS source code, full CLI argument lists, file
//     bodies, or credential values.
//   - Target paths, command basenames, and brief errors are scrubbed via
//     secrets.SecretScrubber (RedactOverlapping) and bounded in UTF-8 bytes.
//   - In-flight mutating operations still running when a turn is canceled or
//     timed out are finalized as StatusUnknown with HasUnknownWrite=true so
//     higher layers never silently replay side-effectful writes.
package receipts

import (
	"time"

	"github.com/klarkxy/doro/internal/secrets"
)

const (
	// DefaultMaxItems caps the number of detailed receipt entries retained per turn.
	DefaultMaxItems = 128
	// DefaultMaxJSONBytes caps the serialized JSON byte size of a TurnSummary.
	DefaultMaxJSONBytes = 16 * 1024
	// DefaultMaxMutatedPaths caps deduplicated path lists on TurnSummary.
	DefaultMaxMutatedPaths = 64
	// DefaultMaxFieldBytes caps individual redacted string fields (Target, ErrorBrief).
	DefaultMaxFieldBytes = 256
	// DefaultMaxCommandBytes caps normalized command basenames.
	DefaultMaxCommandBytes = 128
)

// Status classifies the lifecycle state of a single host operation.
type Status string

const (
	// StatusAttempted means dispatch was entered, before approval or execution started.
	StatusAttempted Status = "attempted"
	// StatusDenied means the operation was blocked by approval policy or PathGuard
	// before performing any side effect (guaranteed 0 invocations).
	StatusDenied Status = "denied"
	// StatusStarted means execution was dispatched to the host OS or downstream
	// service and has not yet produced a confirmed terminal outcome.
	StatusStarted Status = "started"
	// StatusCompleted means the operation finished without error.
	StatusCompleted Status = "completed"
	// StatusFailed means the operation returned a confirmed error.
	StatusFailed Status = "failed"
	// StatusUnknown means the turn ended (e.g. canceled or timed out) while the
	// operation was in StatusStarted, so its external outcome cannot be confirmed.
	StatusUnknown Status = "unknown"
)

// Kind identifies the category of a host operation.
type Kind string

const (
	KindFSRead      Kind = "fs.read"
	KindFSList      Kind = "fs.list"
	KindFSGrep      Kind = "fs.grep"
	KindFSGlob      Kind = "fs.glob"
	KindFSStat      Kind = "fs.stat"
	KindFSWrite     Kind = "fs.write"
	KindFSEdit      Kind = "fs.edit"
	KindFSRemove    Kind = "fs.remove"
	KindExecRun     Kind = "exec.run"
	KindExecStart   Kind = "exec.start"
	KindExecStop    Kind = "exec.stop"
	KindExecRestart Kind = "exec.restart"
	KindMCPCall     Kind = "mcp.call"
	KindSessionSave Kind = "session.save"
)

// IsMutatingDefault reports whether k may produce external side effects by default.
func (k Kind) IsMutatingDefault() bool {
	switch k {
	case KindFSWrite, KindFSEdit, KindFSRemove,
		KindExecRun, KindExecStart, KindExecStop, KindExecRestart,
		KindMCPCall, KindSessionSave:
		return true
	default:
		return false
	}
}

// DiffStat summarizes the bounded diff impact of a file mutation without
// embedding file contents or full patch bodies.
type DiffStat struct {
	ChangeType string `json:"change_type,omitempty"` // "created" | "modified" | "deleted"
	Additions  int    `json:"additions,omitempty"`
	Deletions  int    `json:"deletions,omitempty"`
	Binary     bool   `json:"binary,omitempty"`
	Reverted   bool   `json:"reverted,omitempty"`
	Version    string `json:"version,omitempty"`
	DiffID     string `json:"diff_id,omitempty"`
}

// CommandMeta records safe command execution telemetry without storing full
// command-line arguments or secrets.
type CommandMeta struct {
	Command   string `json:"command,omitempty"` // normalized basename only
	ArgCount  int    `json:"arg_count,omitempty"`
	ExitCode  *int   `json:"exit_code,omitempty"`
	ProcessID string `json:"process_id,omitempty"`
	TimedOut  bool   `json:"timed_out,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

// Receipt records one concrete host operation dispatched during a turn.
type Receipt struct {
	ID            string       `json:"id"`
	Kind          Kind         `json:"kind"`
	Status        Status       `json:"status"`
	Mutating      bool         `json:"mutating,omitempty"`
	Target        string       `json:"target,omitempty"`
	StartedAt     time.Time    `json:"started_at"`
	DurationMs    int64        `json:"duration_ms,omitempty"`
	ErrorCategory string       `json:"error_category,omitempty"`
	ErrorBrief    string       `json:"error_brief,omitempty"`
	Diff          *DiffStat    `json:"diff,omitempty"`
	Command       *CommandMeta `json:"command,omitempty"`
}

// TurnSummary is the bounded, redacted per-turn receipt rollup exposed across
// Agent Loop, Window PublicRecord, TUI, Desktop GUI, ACP, and MCP.
type TurnSummary struct {
	Total           int       `json:"total"`
	Dropped         int       `json:"dropped,omitempty"`
	Truncated       bool      `json:"truncated,omitempty"`
	Attempted       int       `json:"attempted,omitempty"`
	Started         int       `json:"started,omitempty"`
	Completed       int       `json:"completed,omitempty"`
	Failed          int       `json:"failed,omitempty"`
	Denied          int       `json:"denied,omitempty"`
	Unknown         int       `json:"unknown,omitempty"`
	HasUnknownWrite bool      `json:"has_unknown_write,omitempty"`
	MutatedPaths    []string  `json:"mutated_paths,omitempty"`
	UnknownPaths    []string  `json:"unknown_paths,omitempty"`
	Items           []Receipt `json:"items,omitempty"`
}

// Options configures a per-turn receipt Collector.
type Options struct {
	// MaxItems caps retained Receipt items (defaults to DefaultMaxItems when <= 0).
	MaxItems int
	// MaxJSONBytes caps marshaled TurnSummary size (defaults to DefaultMaxJSONBytes when <= 0).
	MaxJSONBytes int
	// MaxMutatedPaths caps MutatedPaths/UnknownPaths slices (defaults to DefaultMaxMutatedPaths when <= 0).
	MaxMutatedPaths int
	// Redactor scrubs secret values from Target, Command, and ErrorBrief.
	Redactor *secrets.SecretScrubber
	// Now overrides time.Now for deterministic tests.
	Now func() time.Time
}
