package console

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/mode"
)

// EntryKind classifies canonical projected entries shared by GUI and TUI frontends.
type EntryKind string

const (
	EntryExecution   EntryKind = "execution"
	EntryQuestion    EntryKind = "question"
	EntryAgentText   EntryKind = "agent_text"
	EntryAskPrompt   EntryKind = "ask_prompt"
	EntryAskReply    EntryKind = "ask_reply"
	EntryLog         EntryKind = "log"
	EntryRichView    EntryKind = "rich_view"
	EntryError       EntryKind = "error"
	EntryApproval    EntryKind = "approval"
	EntryNotice      EntryKind = "notice"
	EntryTurnSummary EntryKind = "turn_summary"
)

// ExecutionStatus reports the lifecycle state of a projected JS execution.
type ExecutionStatus string

const (
	ExecStatusRunning  ExecutionStatus = "running"
	ExecStatusDone     ExecutionStatus = "done"
	ExecStatusFailed   ExecutionStatus = "failed"
	ExecStatusCanceled ExecutionStatus = "canceled"
)

// IgnoreReason explains why TranscriptProjector.Apply did not create or mutate an entry.
type IgnoreReason string

const (
	IgnoreNone       IgnoreReason = ""
	IgnoreDuplicate  IgnoreReason = "duplicate"
	IgnorePostCancel IgnoreReason = "post_cancel"
	IgnoreThinking   IgnoreReason = "thinking"
	IgnoreEmpty      IgnoreReason = "empty"
)

// ApplyResult describes the outcome of projecting a single WindowEvent.
type ApplyResult struct {
	EntryID string       `json:"entry_id,omitempty"`
	Ignored bool         `json:"ignored,omitempty"`
	Reason  IgnoreReason `json:"reason,omitempty"`
	Late    bool         `json:"late,omitempty"`
	Legacy  bool         `json:"legacy,omitempty"`
}

// Attribution carries explicit provenance and causal correlation metadata for a
// projected entry. Attribution is derived strictly from event/turn/floor fields
// and never inferred from current UI focus or the last rendered row.
type Attribution struct {
	SessionID     string       `json:"session_id,omitempty"`
	VMGeneration  int          `json:"vm_generation,omitempty"`
	Submission    SubmissionID `json:"-"`
	TurnSeq       int64        `json:"turn_seq,omitempty"`
	ParentTurnSeq int64        `json:"parent_turn_seq,omitempty"`
	VMResultIndex int          `json:"vm_result_index,omitempty"`
	ShowIndex     int          `json:"show_index,omitempty"`
	EventID       string       `json:"event_id,omitempty"`
	ParentEventID string       `json:"parent_event_id,omitempty"`
	CallID        string       `json:"call_id,omitempty"`
	FloorDepth    int          `json:"floor_depth"`
	FloorFrameID  uint64       `json:"floor_frame_id,omitempty"`
	Actor         string       `json:"actor,omitempty"`
	ActorKind     ActorKind    `json:"actor_kind,omitempty"`
	Detached      bool         `json:"detached,omitempty"`
	Late          bool         `json:"late,omitempty"`
	Legacy        bool         `json:"legacy,omitempty"`
}

// SideEffectSummary captures normalized visible side effects (file mutations,
// host commands, denied actions, unknown writes, and diff paths) shared across
// GUI and TUI projections.
type SideEffectSummary struct {
	Edits           int      `json:"edits,omitempty"`
	Commands        int      `json:"commands,omitempty"`
	Denied          int      `json:"denied,omitempty"`
	HasUnknownWrite bool     `json:"has_unknown_write,omitempty"`
	MutatedPaths    []string `json:"mutated_paths,omitempty"`
	DiffPaths       []string `json:"diff_paths,omitempty"`
}

// SummarizeReceipts aggregates visible receipt counts from a TurnSummary.
func SummarizeReceipts(sum *receipts.TurnSummary) SideEffectSummary {
	var out SideEffectSummary
	if sum == nil {
		return out
	}
	out.Denied = sum.Denied
	out.HasUnknownWrite = sum.HasUnknownWrite
	for _, p := range sum.MutatedPaths {
		if p != "" && !slices.Contains(out.MutatedPaths, p) {
			out.MutatedPaths = append(out.MutatedPaths, p)
		}
	}
	for _, it := range sum.Items {
		if it.Status != receipts.StatusCompleted {
			continue
		}
		switch it.Kind {
		case receipts.KindFSWrite, receipts.KindFSEdit, receipts.KindFSRemove:
			if it.Mutating && it.Diff != nil {
				out.Edits++
			}
		case receipts.KindSessionSave:
			if it.Mutating {
				out.Edits++
			}
		case receipts.KindExecRun, receipts.KindExecStart, receipts.KindExecStop, receipts.KindExecRestart, receipts.KindMCPCall:
			out.Commands++
		}
	}
	return out
}

// SummarizeSideEffects combines receipt summaries with turn file diffs.
func SummarizeSideEffects(sum *receipts.TurnSummary, diffs []filediff.FileDiff) SideEffectSummary {
	out := SummarizeReceipts(sum)
	for _, d := range diffs {
		if d.Path != "" && !slices.Contains(out.DiffPaths, d.Path) {
			out.DiffPaths = append(out.DiffPaths, d.Path)
		}
	}
	return out
}

// Empty reports whether no visible side effects were recorded.
func (s SideEffectSummary) Empty() bool {
	return s.Edits == 0 && s.Commands == 0 && s.Denied == 0 &&
		!s.HasUnknownWrite && len(s.MutatedPaths) == 0 && len(s.DiffPaths) == 0
}

// Merge returns the union of two SideEffectSummary values without mutating either.
func (s SideEffectSummary) Merge(other SideEffectSummary) SideEffectSummary {
	out := SideEffectSummary{
		Edits:           s.Edits + other.Edits,
		Commands:        s.Commands + other.Commands,
		Denied:          s.Denied + other.Denied,
		HasUnknownWrite: s.HasUnknownWrite || other.HasUnknownWrite,
		MutatedPaths:    slices.Clone(s.MutatedPaths),
		DiffPaths:       slices.Clone(s.DiffPaths),
	}
	for _, p := range other.MutatedPaths {
		if p != "" && !slices.Contains(out.MutatedPaths, p) {
			out.MutatedPaths = append(out.MutatedPaths, p)
		}
	}
	for _, p := range other.DiffPaths {
		if p != "" && !slices.Contains(out.DiffPaths, p) {
			out.DiffPaths = append(out.DiffPaths, p)
		}
	}
	return out
}

// ProjectedExec holds the read-only execution details attached to an EntryExecution.
type ProjectedExec struct {
	Code               string                   `json:"code,omitempty"`
	Status             ExecutionStatus          `json:"status"`
	Duration           time.Duration            `json:"duration,omitempty"`
	HasResult          bool                     `json:"has_result,omitempty"`
	Result             any                      `json:"result,omitempty"`
	IsNull             bool                     `json:"is_null,omitempty"`
	IsUndefined        bool                     `json:"is_undefined,omitempty"`
	Preview            bool                     `json:"preview,omitempty"`
	Truncated          bool                     `json:"truncated,omitempty"`
	VMResultIndex      int                      `json:"vm_result_index,omitempty"`
	ShowIndex          int                      `json:"show_index,omitempty"`
	Logs               []mode.LogEntry          `json:"logs,omitempty"`
	LogsTruncated      bool                     `json:"logs_truncated,omitempty"`
	LogsDropped        int                      `json:"logs_dropped,omitempty"`
	Error              *agent.ToolError         `json:"error,omitempty"`
	SourceCode         string                   `json:"source_code,omitempty"`
	Receipts           *receipts.TurnSummary    `json:"receipts,omitempty"`
	FileDiffs          []filediff.FileDiff      `json:"file_diffs,omitempty"`
	Notices            []string                 `json:"notices,omitempty"`
	RichView           *ViewEvent               `json:"rich_view,omitempty"`
	BackgroundWarnings agent.BackgroundWarnings `json:"background_warnings,omitempty"`
	SideEffects        SideEffectSummary        `json:"side_effects,omitempty"`
}

// ProjectedApproval records a permission or per-action host approval lifecycle.
type ProjectedApproval struct {
	Kind       string                        `json:"kind"` // "permission" or "action"
	RequestID  string                        `json:"request_id,omitempty"`
	CallID     string                        `json:"call_id,omitempty"`
	Action     *approval.Action              `json:"action,omitempty"`
	Permission *agent.PermissionRequestEvent `json:"permission,omitempty"`
	Decision   string                        `json:"decision,omitempty"`
	Reason     string                        `json:"reason,omitempty"`
	Denied     bool                          `json:"denied,omitempty"`
}

// ProjectedEntry is a single frontend-agnostic logical entry in the transcript.
type ProjectedEntry struct {
	ID            string                `json:"id"`
	Order         int64                 `json:"order"`
	Kind          EntryKind             `json:"kind"`
	Attribution   Attribution           `json:"attribution"`
	SegmentID     string                `json:"segment_id,omitempty"`
	ShowSpeaker   bool                  `json:"show_speaker,omitempty"`
	Execution     *ProjectedExec        `json:"execution,omitempty"`
	Text          string                `json:"text,omitempty"`
	Streaming     bool                  `json:"streaming,omitempty"`
	Logs          []mode.LogEntry       `json:"logs,omitempty"`
	LogsTruncated bool                  `json:"logs_truncated,omitempty"`
	LogsDropped   int                   `json:"logs_dropped,omitempty"`
	Background    bool                  `json:"background,omitempty"`
	View          *ViewEvent            `json:"view,omitempty"`
	AskPrompt     *AskPromptEvent       `json:"ask_prompt,omitempty"`
	Error         *agent.ToolError      `json:"error,omitempty"`
	Canceled      bool                  `json:"canceled,omitempty"`
	Approval      *ProjectedApproval    `json:"approval,omitempty"`
	Receipts      *receipts.TurnSummary `json:"receipts,omitempty"`
	FileDiffs     []filediff.FileDiff   `json:"file_diffs,omitempty"`
	TurnEnd       *agent.TurnEndEvent   `json:"turn_end,omitempty"`
	Duration      time.Duration         `json:"duration,omitempty"`
	Timestamp     time.Time             `json:"timestamp,omitempty"`
}

// ResultBinding records a `_n` VM result binding projected from execution records.
type ResultBinding struct {
	Name          string    `json:"name"`
	VMResultIndex int       `json:"vm_result_index"`
	ShowIndex     int       `json:"show_index,omitempty"`
	TurnSeq       int64     `json:"turn_seq,omitempty"`
	EntryID       string    `json:"entry_id"`
	Actor         string    `json:"actor,omitempty"`
	ActorKind     ActorKind `json:"actor_kind,omitempty"`
	SessionID     string    `json:"session_id,omitempty"`
	VMGeneration  int       `json:"vm_generation,omitempty"`
	FloorDepth    int       `json:"floor_depth"`
	Live          bool      `json:"live"`
}

// FailureRef locates a non-canceled error entry or failed execution step.
type FailureRef struct {
	EntryID string `json:"entry_id"`
	EventID string `json:"event_id,omitempty"`
	CallID  string `json:"call_id,omitempty"`
	GroupID string `json:"group_id,omitempty"`
	Actor   string `json:"actor,omitempty"`
	TurnSeq int64  `json:"turn_seq,omitempty"`
	Message string `json:"message,omitempty"`
}

// ProjectedTranscript is an immutable snapshot of logical transcript state shared
// identically by GUI and TUI projections.
type ProjectedTranscript struct {
	ActiveSessionID    string            `json:"active_session_id,omitempty"`
	ActiveVMGeneration int               `json:"active_vm_generation,omitempty"`
	Entries            []ProjectedEntry  `json:"entries"`
	Bindings           []ResultBinding   `json:"bindings,omitempty"`
	SideEffects        SideEffectSummary `json:"side_effects,omitempty"`
	Failures           []FailureRef      `json:"failures,omitempty"`
}

// ScopeKey identifies an execution scope for cancellation or staleness tracking.
type ScopeKey struct {
	Submission   SubmissionID
	SessionID    string
	VMGeneration int
	CallID       string
	TurnSeq      int64
	EventID      string
	FloorDepth   int
	FloorFrameID uint64
	Actor        string
}

// LegacyTurnInput adapts an archived or persisted turn record (such as
// window.PublicTurn or host.TurnRecord) into TranscriptProjector without
// inventing missing source attribution.
type LegacyTurnInput struct {
	SessionID          string
	VMGeneration       int
	TurnSeq            int64
	VMSeq              int64
	ParentTurnSeq      int64
	EventID            string
	ParentEventID      string
	CallID             string
	FloorDepth         int
	FloorFrameID       uint64
	Actor              string
	ActorKind          ActorKind
	IsHuman            bool
	IsCommentOnly      bool
	CommentText        string
	Code               string
	Status             mode.Status
	HasResult          bool
	Result             any
	ValueAvailable     bool
	IsNull             bool
	IsUndefined        bool
	Preview            bool
	Truncated          bool
	Logs               []mode.LogEntry
	LogsTruncated      bool
	LogsDropped        int
	BackgroundLogs     bool
	Notice             string
	ErrorMessage       string
	Error              *agent.ToolError
	Receipts           *receipts.TurnSummary
	BackgroundWarnings agent.BackgroundWarnings
	Timestamp          time.Time
}

// ViewItemKind classifies items produced by the pure read-only ProjectView layout.
type ViewItemKind string

const (
	ViewItemEntry        ViewItemKind = "entry"
	ViewItemTraceSummary ViewItemKind = "trace_summary"
	ViewItemTraceStep    ViewItemKind = "trace_step"
)

// Explicit trace-folding display budgets shared by GUI and TUI projections (#451).
// Single short Agent steps stay inline; contiguous multi-step Agent chains or a
// single Agent step exceeding these documented line budgets collapse to a
// lightweight trace summary while keeping failures, cancellations, and side
// effects visibly indexed.
const (
	// DefaultAgentTraceStepThreshold is the minimum number of contiguous
	// same-actor Agent execution steps that collapse into a trace summary.
	DefaultAgentTraceStepThreshold = 2

	// DefaultAgentSingleStepCodeFoldLines is the source-code line budget above
	// which a single Agent execution step collapses into a trace summary.
	// Reuses DefaultAgentCodeFoldLines (15) from render.go.
	DefaultAgentSingleStepCodeFoldLines = DefaultAgentCodeFoldLines

	// DefaultAgentSingleStepOutputFoldLines is the log or rendered-result line
	// budget above which a single Agent execution step collapses into a trace
	// summary. Reuses DefaultResultFoldLines (20) from render.go.
	DefaultAgentSingleStepOutputFoldLines = DefaultResultFoldLines
)

// CountDisplayLines returns the number of logical display lines in text,
// normalizing CRLF and ignoring a single trailing newline.
func CountDisplayLines(text string) int {
	if text == "" {
		return 0
	}
	norm := strings.ReplaceAll(text, "\r\n", "\n")
	norm = strings.TrimSuffix(norm, "\n")
	if norm == "" {
		return 1
	}
	return strings.Count(norm, "\n") + 1
}

// ExceedsSingleStepDisplayBudget reports whether a single Agent execution step
// exceeds the configured code or output (log/result) display line budgets.
// Zero limits fall back to DefaultAgentSingleStepCodeFoldLines /
// DefaultAgentSingleStepOutputFoldLines; negative limits disable that budget.
func ExceedsSingleStepDisplayBudget(codeLines, logLines, resultLines, codeLimit, outputLimit int) bool {
	if codeLimit == 0 {
		codeLimit = DefaultAgentSingleStepCodeFoldLines
	}
	if outputLimit == 0 {
		outputLimit = DefaultAgentSingleStepOutputFoldLines
	}
	if codeLimit > 0 && codeLines > codeLimit {
		return true
	}
	if outputLimit > 0 && (logLines > outputLimit || resultLines > outputLimit) {
		return true
	}
	return false
}

// ProjectedTraceGroup summarizes a contiguous multi-step Agent execution chain
// (or a single long Agent execution exceeding display budgets) without crossing
// speaker boundaries, questions, approvals, or Deep Views.
type ProjectedTraceGroup struct {
	GroupID         string            `json:"group_id"`
	Actor           string            `json:"actor,omitempty"`
	ActorKind       ActorKind         `json:"actor_kind,omitempty"`
	SessionID       string            `json:"session_id,omitempty"`
	VMGeneration    int               `json:"vm_generation,omitempty"`
	FloorDepth      int               `json:"floor_depth"`
	Status          ExecutionStatus   `json:"status"`
	DefaultOpen     bool              `json:"default_open"`
	TotalDuration   time.Duration     `json:"total_duration,omitempty"`
	StepIDs         []string          `json:"step_ids"`
	FailedStepIDs   []string          `json:"failed_step_ids,omitempty"`
	CanceledStepIDs []string          `json:"canceled_step_ids,omitempty"`
	ResultLabels    []string          `json:"result_labels,omitempty"`
	SideEffects     SideEffectSummary `json:"side_effects,omitempty"`
}

// ProjectedViewItem is a single item in a folded/expanded frontend document view.
type ProjectedViewItem struct {
	Key     string          `json:"key"`
	Kind    ViewItemKind    `json:"kind"`
	EntryID string          `json:"entry_id,omitempty"`
	GroupID string          `json:"group_id,omitempty"`
	Entry   *ProjectedEntry `json:"entry,omitempty"`
}

// ProjectionViewOptions configures pure, non-mutating view grouping and folding.
type ProjectionViewOptions struct {
	// AgentCollapseThreshold is the minimum number of contiguous Agent execution
	// steps required to form a collapsible trace group (<= 0 defaults to
	// DefaultAgentTraceStepThreshold = 2).
	AgentCollapseThreshold int
	// SingleStepCodeFoldLines is the code line budget above which even a single
	// Agent execution step collapses (0 -> DefaultAgentSingleStepCodeFoldLines,
	// negative disables single-step code collapse).
	SingleStepCodeFoldLines int
	// SingleStepOutputFoldLines is the log/result line budget above which even a
	// single Agent execution step collapses (0 -> DefaultAgentSingleStepOutputFoldLines,
	// negative disables single-step output collapse).
	SingleStepOutputFoldLines int
	// Expanded overrides each trace group's default open/closed state by GroupID.
	// ProjectView never mutates this map.
	Expanded map[string]bool
}

// ProjectedDocument is the read-only folded/expanded document projection derived
// from a ProjectedTranscript without mutating underlying records or values.
type ProjectedDocument struct {
	Items    []ProjectedViewItem            `json:"items"`
	Groups   map[string]ProjectedTraceGroup `json:"groups,omitempty"`
	Failures []FailureRef                   `json:"failures,omitempty"`
}

type streamKey struct {
	sessionID    string
	vmGeneration int
	submission   SubmissionID
	actor        string
	floorDepth   int
}

type turnLookupKey struct {
	sessionID    string
	vmGeneration int
	turnSeq      int64
	actor        string
	floorDepth   int
}

type seqEventKey struct {
	sessionID    string
	vmGeneration int
	submission   SubmissionID
	actor        string
	floorDepth   int
	eventType    WindowEventType
	seq          int64
}

type callLookupKey struct {
	sessionID    string
	vmGeneration int
	callID       string
	actor        string
	floorDepth   int
}

// TranscriptProjector projects WindowEvent streams and legacy turn records into
// a deterministic, frontend-agnostic logical timeline shared by GUI and TUI.
// It is strictly a projection layer: it never executes JS, mutates JS values,
// or modifies Agent model context.
type TranscriptProjector struct {
	mu                 sync.Mutex
	nextOrder          int64
	activeSessionID    string
	activeVMGeneration int
	retiredSessions    map[string]int

	entries       []*ProjectedEntry
	byID          map[string]*ProjectedEntry
	byEventID     map[string]*ProjectedEntry
	byCallKey     map[callLookupKey]*ProjectedEntry
	byCallID      map[string][]*ProjectedEntry
	byTurnKey     map[turnLookupKey]*ProjectedEntry
	byViewReqID   map[string]*ProjectedEntry
	byApprovalReq map[string]*ProjectedEntry
	activeStreams map[streamKey]*ProjectedEntry

	seenEventIDs   map[string]struct{}
	seenSeqEvents  map[seqEventKey]struct{}
	settledExecs   map[string]struct{}
	settledViews   map[string]struct{}
	settledApprs   map[string]struct{}
	canceledScopes []ScopeKey
}

// NewTranscriptProjector creates a new empty TranscriptProjector.
func NewTranscriptProjector() *TranscriptProjector {
	return &TranscriptProjector{
		retiredSessions: make(map[string]int),
		byID:            make(map[string]*ProjectedEntry),
		byEventID:       make(map[string]*ProjectedEntry),
		byCallKey:       make(map[callLookupKey]*ProjectedEntry),
		byCallID:        make(map[string][]*ProjectedEntry),
		byTurnKey:       make(map[turnLookupKey]*ProjectedEntry),
		byViewReqID:     make(map[string]*ProjectedEntry),
		byApprovalReq:   make(map[string]*ProjectedEntry),
		activeStreams:   make(map[streamKey]*ProjectedEntry),
		seenEventIDs:    make(map[string]struct{}),
		seenSeqEvents:   make(map[seqEventKey]struct{}),
		settledExecs:    make(map[string]struct{}),
		settledViews:    make(map[string]struct{}),
		settledApprs:    make(map[string]struct{}),
	}
}

// SetActiveVM updates the currently live SessionID and VMGeneration so older
// session/generation packets are recognized as late/non-live without losing
// their original attribution.
func (p *TranscriptProjector) SetActiveVM(sessionID string, generation int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if sessionID != "" && p.activeSessionID != "" && sessionID != p.activeSessionID {
		if p.retiredSessions == nil {
			p.retiredSessions = make(map[string]int)
		}
		if prev := p.retiredSessions[p.activeSessionID]; p.activeVMGeneration > prev {
			p.retiredSessions[p.activeSessionID] = p.activeVMGeneration
		}
	}
	if sessionID != "" {
		p.activeSessionID = sessionID
	}
	if generation > 0 {
		p.activeVMGeneration = generation
	}
}

// MarkCanceled records a canceled scope and transitions any still-running
// matching executions to ExecStatusCanceled without dropping their audit trail.
func (p *TranscriptProjector) MarkCanceled(scope ScopeKey) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if scope.isZero() {
		return
	}
	p.canceledScopes = append(p.canceledScopes, scope)
	for _, e := range p.entries {
		if !entryMatchesScope(e, scope) {
			continue
		}
		if e.Execution != nil && e.Execution.Status == ExecStatusRunning {
			e.Execution.Status = ExecStatusCanceled
			e.Canceled = true
		}
		if e.Streaming {
			e.Streaming = false
		}
	}
	for k, st := range p.activeStreams {
		if entryMatchesScope(st, scope) {
			st.Streaming = false
			delete(p.activeStreams, k)
		}
	}
}

func (s ScopeKey) isZero() bool {
	return s.Submission == (SubmissionID{}) &&
		s.SessionID == "" &&
		s.VMGeneration == 0 &&
		s.CallID == "" &&
		s.TurnSeq == 0 &&
		s.EventID == "" &&
		s.FloorDepth == 0 &&
		s.FloorFrameID == 0 &&
		s.Actor == ""
}

func entryMatchesScope(e *ProjectedEntry, scope ScopeKey) bool {
	if e == nil || scope.isZero() {
		return false
	}
	a := e.Attribution
	if scope.Submission != (SubmissionID{}) && a.Submission != scope.Submission {
		return false
	}
	if scope.SessionID != "" && a.SessionID != scope.SessionID {
		return false
	}
	if scope.VMGeneration > 0 && a.VMGeneration != scope.VMGeneration {
		return false
	}
	if scope.CallID != "" && a.CallID != scope.CallID {
		return false
	}
	if scope.TurnSeq > 0 && a.TurnSeq != scope.TurnSeq {
		return false
	}
	if scope.EventID != "" && a.EventID != scope.EventID && e.ID != scope.EventID {
		return false
	}
	if scope.FloorFrameID > 0 && a.FloorFrameID != scope.FloorFrameID {
		return false
	}
	if scope.FloorDepth > 0 && a.FloorDepth < scope.FloorDepth {
		return false
	}
	if scope.Actor != "" && a.Actor != scope.Actor {
		return false
	}
	return true
}

func (p *TranscriptProjector) eventMatchesCanceledLocked(attr Attribution) bool {
	for _, sc := range p.canceledScopes {
		if sc.Submission != (SubmissionID{}) && attr.Submission != sc.Submission {
			continue
		}
		if sc.SessionID != "" && attr.SessionID != sc.SessionID {
			continue
		}
		if sc.VMGeneration > 0 && attr.VMGeneration != sc.VMGeneration {
			continue
		}
		if sc.CallID != "" && attr.CallID != sc.CallID {
			continue
		}
		if sc.TurnSeq > 0 && attr.TurnSeq != sc.TurnSeq && attr.ParentTurnSeq != sc.TurnSeq {
			continue
		}
		if sc.EventID != "" && attr.EventID != sc.EventID && attr.ParentEventID != sc.EventID {
			continue
		}
		if sc.FloorFrameID > 0 && attr.FloorFrameID > 0 && attr.FloorFrameID != sc.FloorFrameID {
			continue
		}
		if sc.FloorFrameID > 0 && attr.FloorFrameID == 0 && sc.Actor == "" && sc.FloorDepth == 0 && sc.CallID == "" && sc.TurnSeq == 0 && sc.EventID == "" {
			continue
		}
		if sc.FloorDepth > 0 && attr.FloorDepth < sc.FloorDepth {
			continue
		}
		if sc.Actor != "" && attr.Actor != sc.Actor {
			continue
		}
		return true
	}
	return false
}

// Apply ingests a single WindowEvent into the shared projection.
func (p *TranscriptProjector) Apply(ev WindowEvent) ApplyResult {
	p.mu.Lock()
	defer p.mu.Unlock()

	if ev.Type == EventThinkingDelta {
		return ApplyResult{Ignored: true, Reason: IgnoreThinking}
	}

	attr := buildAttribution(ev)

	// 1. Explicit EventID deduplication.
	if attr.EventID != "" {
		dedupKey := eventDedupKey(attr.SessionID, attr.EventID)
		if _, dup := p.seenEventIDs[dedupKey]; dup {
			return ApplyResult{Ignored: true, Reason: IgnoreDuplicate}
		}
		p.seenEventIDs[dedupKey] = struct{}{}
	} else if ev.Seq > 0 && ev.Type != EventInput {
		sk := seqEventKey{
			sessionID:    attr.SessionID,
			vmGeneration: attr.VMGeneration,
			submission:   attr.Submission,
			actor:        attr.Actor,
			floorDepth:   attr.FloorDepth,
			eventType:    ev.Type,
			seq:          ev.Seq,
		}
		if _, dup := p.seenSeqEvents[sk]; dup {
			return ApplyResult{Ignored: true, Reason: IgnoreDuplicate}
		}
		p.seenSeqEvents[sk] = struct{}{}
	}

	// 2. Detect staleness relative to the active VM (never rewrite original attribution).
	// When VMGeneration cleanly advances above activeVMGeneration (VM rebuild /
	// session.reset()), promote the new VM generation (and new SessionID if allocated
	// by the rebuild) as active while retiring the previous session ID so older
	// packets remain Late=true.
	if p.isStaleLocked(attr) {
		attr.Late = true
		attr.Detached = true
	} else if !attr.Late && !attr.Detached {
		if attr.VMGeneration > p.activeVMGeneration {
			if p.activeSessionID != "" && attr.SessionID != "" && attr.SessionID != p.activeSessionID {
				if p.retiredSessions == nil {
					p.retiredSessions = make(map[string]int)
				}
				if prev := p.retiredSessions[p.activeSessionID]; p.activeVMGeneration > prev {
					p.retiredSessions[p.activeSessionID] = p.activeVMGeneration
				}
				p.activeSessionID = attr.SessionID
			}
			p.activeVMGeneration = attr.VMGeneration
		}
		if attr.SessionID != "" && p.activeSessionID == "" {
			p.activeSessionID = attr.SessionID
		}
	}

	canceled := p.eventMatchesCanceledLocked(attr)
	if canceled {
		attr.Late = true
	}

	switch ev.Type {
	case EventInput:
		return p.applyInputLocked(ev, attr, canceled)
	case EventTextDelta:
		return p.applyTextDeltaLocked(ev, attr, canceled)
	case EventToolCallStart:
		return p.applyToolCallStartLocked(ev, attr, canceled)
	case EventToolCallResult:
		return p.applyToolCallResultLocked(ev, attr, canceled)
	case EventBackgroundLogs:
		return p.applyBackgroundLogsLocked(ev, attr)
	case EventAskPrompt:
		return p.applyAskPromptLocked(ev, attr, canceled)
	case EventView:
		return p.applyViewLocked(ev, attr, canceled)
	case EventPermissionRequest:
		return p.applyPermissionRequestLocked(ev, attr, canceled)
	case EventPermissionReply:
		return p.applyPermissionReplyLocked(ev, attr)
	case EventActionApprovalRequest:
		return p.applyActionApprovalRequestLocked(ev, attr, canceled)
	case EventActionApprovalReply:
		return p.applyActionApprovalReplyLocked(ev, attr)
	case EventTurnEnd:
		return p.applyTurnEndLocked(ev, attr)
	case EventStreamRetry:
		return p.applyStreamRetryLocked(ev, attr)
	case EventLimitReminder:
		return p.applyNoticeLocked(ev, attr, formatLimitReminderNotice(ev.LimitReminder))
	case EventContextPruned:
		return p.applyNoticeLocked(ev, attr, formatContextPrunedNotice(ev.ContextPruned))
	case EventLoopGuard:
		msg := ""
		if ev.LoopGuard != nil {
			msg = ev.LoopGuard.Message
		}
		return p.applyNoticeLocked(ev, attr, msg)
	case EventSystemNotice:
		return p.applyNoticeLocked(ev, attr, strings.TrimSpace(ev.Notice))
	case EventUsage:
		return ApplyResult{Ignored: true, Reason: IgnoreEmpty}
	default:
		return ApplyResult{Ignored: true, Reason: IgnoreEmpty}
	}
}

// ApplyLegacyTurn ingests a persisted/archived turn record into the projection.
// Missing source fields degrade neutrally (Actor == "", ActorKind == ActorUnknown,
// Attribution.Legacy == true) rather than being fabricated from UI state.
func (p *TranscriptProjector) ApplyLegacyTurn(in LegacyTurnInput) ApplyResult {
	p.mu.Lock()
	defer p.mu.Unlock()

	actor := strings.TrimSpace(in.Actor)
	kind := in.ActorKind
	if kind == ActorUnknown {
		if in.IsHuman {
			kind = ActorHuman
		}
	}
	legacy := actor == "" || kind == ActorUnknown || in.SessionID == "" || in.VMGeneration == 0
	turnSeq := in.TurnSeq
	showIndex := int(turnSeq)
	vmIdx := 0
	if in.ValueAvailable && in.VMSeq > 0 {
		vmIdx = int(in.VMSeq)
	}
	attr := Attribution{
		SessionID:     in.SessionID,
		VMGeneration:  in.VMGeneration,
		TurnSeq:       turnSeq,
		ParentTurnSeq: in.ParentTurnSeq,
		VMResultIndex: vmIdx,
		ShowIndex:     showIndex,
		EventID:       in.EventID,
		ParentEventID: in.ParentEventID,
		CallID:        in.CallID,
		FloorDepth:    in.FloorDepth,
		FloorFrameID:  in.FloorFrameID,
		Actor:         actor,
		ActorKind:     kind,
		Detached:      in.BackgroundLogs,
		Legacy:        legacy,
	}
	if attr.EventID != "" {
		dk := eventDedupKey(attr.SessionID, attr.EventID)
		if _, dup := p.seenEventIDs[dk]; dup {
			return ApplyResult{Ignored: true, Reason: IgnoreDuplicate}
		}
		p.seenEventIDs[dk] = struct{}{}
	}

	if in.BackgroundLogs {
		e := p.newEntryLocked(EntryLog, attr, in.Timestamp)
		e.Background = true
		e.Logs = slices.Clone(in.Logs)
		e.LogsTruncated = in.LogsTruncated
		e.LogsDropped = in.LogsDropped
		p.insertEntryLocked(e)
		return ApplyResult{EntryID: e.ID, Legacy: legacy}
	}

	if in.IsCommentOnly && in.FloorDepth == 0 {
		qText := strings.TrimSpace(in.CommentText)
		if qText == "" {
			qText = strings.TrimSpace(ClassifyInput(in.Code).CommentText)
		}
		if qText == "" {
			qText = in.Code
		}
		e := p.newEntryLocked(EntryQuestion, attr, in.Timestamp)
		e.Text = qText
		e.Receipts = cloneTurnSummary(in.Receipts)
		p.insertEntryLocked(e)
		return ApplyResult{EntryID: e.ID, Legacy: legacy}
	}

	if in.IsCommentOnly && in.FloorDepth > 0 {
		replyText := strings.TrimSpace(in.CommentText)
		if replyText == "" {
			replyText = strings.TrimSpace(ClassifyInput(in.Code).CommentText)
		}
		e := p.newEntryLocked(EntryAskReply, attr, in.Timestamp)
		e.Text = replyText
		p.insertEntryLocked(e)
		return ApplyResult{EntryID: e.ID, Legacy: legacy}
	}

	status := statusFromMode(in.Status, in.Error, in.ErrorMessage)
	exec := &ProjectedExec{
		Code:               in.Code,
		Status:             status,
		HasResult:          in.HasResult,
		Result:             in.Result,
		IsNull:             in.IsNull,
		IsUndefined:        in.IsUndefined,
		Preview:            in.Preview,
		Truncated:          in.Truncated,
		VMResultIndex:      vmIdx,
		ShowIndex:          showIndex,
		Logs:               slices.Clone(in.Logs),
		LogsTruncated:      in.LogsTruncated,
		LogsDropped:        in.LogsDropped,
		Error:              cloneToolError(in.Error),
		SourceCode:         in.Code,
		Receipts:           cloneTurnSummary(in.Receipts),
		BackgroundWarnings: cloneBackgroundWarnings(in.BackgroundWarnings),
		SideEffects:        SummarizeReceipts(in.Receipts),
	}
	if exec.Error == nil && in.ErrorMessage != "" {
		exec.Error = &agent.ToolError{
			Status:  string(in.Status),
			Message: in.ErrorMessage,
		}
	}
	if exec.HasResult && status != ExecStatusCanceled {
		if title, payload, ok := ExtractDeepView(in.Result); ok {
			exec.RichView = &ViewEvent{
				Kind:     "result_card",
				Title:    title,
				View:     payload,
				CallID:   attr.CallID,
				Blocking: false,
			}
		}
	}
	if in.Notice != "" {
		exec.Notices = []string{in.Notice}
	}
	e := p.newEntryLocked(EntryExecution, attr, in.Timestamp)
	e.Execution = exec
	e.Canceled = status == ExecStatusCanceled
	e.Receipts = cloneTurnSummary(in.Receipts)
	p.insertEntryLocked(e)
	if exec.Status != ExecStatusRunning {
		p.settledExecs[e.ID] = struct{}{}
	}
	return ApplyResult{EntryID: e.ID, Legacy: legacy}
}

func (p *TranscriptProjector) isStaleLocked(attr Attribution) bool {
	if p.activeVMGeneration > 0 && attr.VMGeneration > 0 && attr.VMGeneration < p.activeVMGeneration {
		return true
	}
	if attr.SessionID != "" && p.retiredSessions != nil {
		if retiredGen, wasRetired := p.retiredSessions[attr.SessionID]; wasRetired {
			if attr.VMGeneration == 0 || attr.VMGeneration <= retiredGen || attr.VMGeneration <= p.activeVMGeneration {
				return true
			}
		}
	}
	if p.activeSessionID != "" && attr.SessionID != "" && attr.SessionID != p.activeSessionID {
		// Allow clean forward transition when VMGeneration strictly advances
		// (session.reset() / HardInterrupt VM rebuild allocates a fresh mode.Session).
		if !(p.activeVMGeneration > 0 && attr.VMGeneration > p.activeVMGeneration) {
			return true
		}
	}
	return false
}

func (p *TranscriptProjector) applyInputLocked(ev WindowEvent, attr Attribution, canceled bool) ApplyResult {
	if canceled {
		return ApplyResult{Ignored: true, Reason: IgnorePostCancel, Late: true, Legacy: attr.Legacy}
	}
	cls := ClassifyInput(ev.Code)
	isComment := ev.IsCommentOnly || cls.Kind == InputCommentOnly

	// Duplicate guard by explicit turn key if already projected.
	if attr.TurnSeq > 0 {
		tk := makeTurnLookupKey(attr)
		if existing, ok := p.byTurnKey[tk]; ok {
			// Reconcile out-of-order: if an earlier result created a placeholder
			// execution without Code, backfill Code without creating a duplicate.
			if existing.Execution != nil && existing.Execution.Code == "" && !isComment {
				existing.Execution.Code = ev.Code
				existing.Execution.SourceCode = ev.Code
				if attr.EventID != "" {
					p.byEventID[eventDedupKey(attr.SessionID, attr.EventID)] = existing
				}
				return ApplyResult{EntryID: existing.ID, Late: attr.Late, Legacy: attr.Legacy}
			}
			return ApplyResult{EntryID: existing.ID, Ignored: true, Reason: IgnoreDuplicate}
		}
	}

	if isComment {
		text := strings.TrimSpace(cls.CommentText)
		if text == "" {
			text = strings.TrimSpace(ev.Code)
		}
		kind := EntryQuestion
		if attr.FloorDepth > 0 {
			kind = EntryAskReply
		}
		e := p.newEntryLocked(kind, attr, ev.Timestamp)
		e.Text = text
		p.insertEntryLocked(e)
		return ApplyResult{EntryID: e.ID, Late: attr.Late, Legacy: attr.Legacy}
	}

	e := p.newEntryLocked(EntryExecution, attr, ev.Timestamp)
	e.Execution = &ProjectedExec{
		Code:       ev.Code,
		SourceCode: ev.Code,
		Status:     ExecStatusRunning,
		ShowIndex:  attr.ShowIndex,
	}
	p.insertEntryLocked(e)
	return ApplyResult{EntryID: e.ID, Late: attr.Late, Legacy: attr.Legacy}
}

func (p *TranscriptProjector) applyTextDeltaLocked(ev WindowEvent, attr Attribution, canceled bool) ApplyResult {
	if ev.Text == "" {
		return ApplyResult{Ignored: true, Reason: IgnoreEmpty}
	}
	if canceled {
		return ApplyResult{Ignored: true, Reason: IgnorePostCancel, Late: true, Legacy: attr.Legacy}
	}
	sk := streamKey{
		sessionID:    attr.SessionID,
		vmGeneration: attr.VMGeneration,
		submission:   attr.Submission,
		actor:        attr.Actor,
		floorDepth:   attr.FloorDepth,
	}
	// Late or detached packets never merge into an existing live stream.
	if !attr.Late && !attr.Detached {
		if st := p.activeStreams[sk]; st != nil && st.Streaming {
			// Only append if the active stream is still the tail for this speaker/depth
			// (no other actor or nested turn intervened).
			if len(p.entries) > 0 && p.entries[len(p.entries)-1] == st {
				st.Text += ev.Text
				return ApplyResult{EntryID: st.ID, Late: attr.Late, Legacy: attr.Legacy}
			}
			st.Streaming = false
			delete(p.activeStreams, sk)
		}
	}

	e := p.newEntryLocked(EntryAgentText, attr, ev.Timestamp)
	e.Text = ev.Text
	e.Streaming = !attr.Late && !attr.Detached
	p.insertEntryLocked(e)
	if e.Streaming {
		p.activeStreams[sk] = e
	}
	return ApplyResult{EntryID: e.ID, Late: attr.Late, Legacy: attr.Legacy}
}

func (p *TranscriptProjector) closeStreamLocked(attr Attribution) {
	sk := streamKey{
		sessionID:    attr.SessionID,
		vmGeneration: attr.VMGeneration,
		submission:   attr.Submission,
		actor:        attr.Actor,
		floorDepth:   attr.FloorDepth,
	}
	if st := p.activeStreams[sk]; st != nil {
		st.Streaming = false
		delete(p.activeStreams, sk)
	}
}

func (p *TranscriptProjector) applyToolCallStartLocked(ev WindowEvent, attr Attribution, canceled bool) ApplyResult {
	if canceled {
		return ApplyResult{Ignored: true, Reason: IgnorePostCancel, Late: true, Legacy: attr.Legacy}
	}
	p.closeStreamLocked(attr)
	code := ev.Code
	if code == "" && ev.ToolCall != nil {
		code = ev.ToolCall.Code
	}
	if attr.CallID != "" {
		if existing := p.findExecutionByCallLocked(attr); existing != nil {
			// Out-of-order: result arrived before start -> backfill code & eventID
			// without duplicating or overwriting settled status/result.
			if existing.Execution != nil && existing.Execution.Code == "" && code != "" {
				existing.Execution.Code = code
				if existing.Execution.SourceCode == "" {
					existing.Execution.SourceCode = code
				}
				if attr.EventID != "" {
					if existing.Attribution.EventID == "" {
						existing.Attribution.EventID = attr.EventID
					}
					p.byEventID[eventDedupKey(attr.SessionID, attr.EventID)] = existing
				}
				if existing.Timestamp.IsZero() && !ev.Timestamp.IsZero() {
					existing.Timestamp = ev.Timestamp
				}
				return ApplyResult{EntryID: existing.ID, Late: attr.Late, Legacy: attr.Legacy}
			}
			// Duplicate start for an already tracked CallID.
			return ApplyResult{EntryID: existing.ID, Ignored: true, Reason: IgnoreDuplicate}
		}
	}
	e := p.newEntryLocked(EntryExecution, attr, ev.Timestamp)
	e.Execution = &ProjectedExec{
		Code:       code,
		SourceCode: code,
		Status:     ExecStatusRunning,
		ShowIndex:  attr.ShowIndex,
	}
	p.insertEntryLocked(e)
	return ApplyResult{EntryID: e.ID, Late: attr.Late, Legacy: attr.Legacy}
}

func (p *TranscriptProjector) applyToolCallResultLocked(ev WindowEvent, attr Attribution, canceled bool) ApplyResult {
	p.closeStreamLocked(attr)
	tr := ev.ToolResult
	if tr == nil {
		return ApplyResult{Ignored: true, Reason: IgnoreEmpty}
	}

	target := p.resolveResultOwnerLocked(attr)

	// If the owner is a root comment-only EntryQuestion (e.g. `// ...` rewritten
	// to `await doro.ask(...)`), attach receipts/diffs/logs/errors/unstreamed result
	// without fabricating a duplicate human JS execution entry.
	if target != nil && target.Kind == EntryQuestion {
		sum := pickReceipts(ev)
		if sum != nil && sum.Total > 0 {
			target.Receipts = cloneTurnSummary(sum)
		}
		if len(ev.FileDiffs) > 0 {
			target.FileDiffs = slices.Clone(ev.FileDiffs)
		}
		if len(tr.Logs) > 0 || tr.LogsTruncated {
			target.Logs = append(target.Logs, tr.Logs...)
			target.LogsTruncated = target.LogsTruncated || tr.LogsTruncated
			target.LogsDropped += tr.LogsDropped
		}
		if tr.Error != nil {
			errEntry := p.newEntryLocked(EntryError, attr, ev.Timestamp)
			errEntry.Error = cloneToolError(tr.Error)
			errEntry.Canceled = canceled || isCanceledError(tr.Error)
			p.insertEntryLocked(errEntry)
			return ApplyResult{EntryID: errEntry.ID, Late: attr.Late, Legacy: attr.Legacy}
		}
		if notice := tr.DisplayNotice(); notice != "" {
			nAttr := attr
			nAttr.Detached = true
			nEntry := p.newEntryLocked(EntryNotice, nAttr, ev.Timestamp)
			nEntry.Text = notice
			p.insertEntryLocked(nEntry)
		}
		if tr.HasResult && !tr.IsUndefined && attr.VMResultIndex > 0 && !attr.Late && !tr.SessionClosed && !tr.SessionRebuilt {
			target.Attribution.VMResultIndex = attr.VMResultIndex
		}
		return ApplyResult{EntryID: target.ID, Late: attr.Late, Legacy: attr.Legacy}
	}

	if target != nil && target.Execution != nil {
		if _, settled := p.settledExecs[target.ID]; settled {
			return ApplyResult{EntryID: target.ID, Ignored: true, Reason: IgnoreDuplicate}
		}
		applyResultToExec(target, ev, attr, canceled || target.Execution.Status == ExecStatusCanceled)
		p.settledExecs[target.ID] = struct{}{}
		return ApplyResult{EntryID: target.ID, Late: attr.Late, Legacy: attr.Legacy}
	}

	// No matching started execution found.
	// If post-cancel with no drained audit data, suppress completely.
	hasAudit := len(tr.Logs) > 0 || tr.LogsTruncated || tr.LogsDropped > 0 ||
		(pickReceipts(ev) != nil && pickReceipts(ev).Total > 0) ||
		len(ev.FileDiffs) > 0 || tr.DisplayNotice() != "" || tr.HasBackgroundWarnings()
	if canceled && !hasAudit {
		return ApplyResult{Ignored: true, Reason: IgnorePostCancel, Late: true, Legacy: attr.Legacy}
	}

	// Out-of-order result (arrived before start) or standalone/legacy result.
	// Never attach to an unrelated previous execution!
	e := p.newEntryLocked(EntryExecution, attr, ev.Timestamp)
	e.Execution = &ProjectedExec{
		Code:       ev.SourceCode,
		SourceCode: ev.SourceCode,
		Status:     ExecStatusRunning,
		ShowIndex:  attr.ShowIndex,
	}
	if canceled {
		e.Attribution.Detached = true
		e.Attribution.Late = true
	}
	applyResultToExec(e, ev, attr, canceled)
	p.insertEntryLocked(e)
	p.settledExecs[e.ID] = struct{}{}
	return ApplyResult{EntryID: e.ID, Late: e.Attribution.Late, Legacy: e.Attribution.Legacy}
}

func applyResultToExec(e *ProjectedEntry, ev WindowEvent, attr Attribution, canceled bool) {
	tr := ev.ToolResult
	ex := e.Execution
	if attr.TurnSeq > 0 && e.Attribution.TurnSeq == 0 {
		e.Attribution.TurnSeq = attr.TurnSeq
	}
	if attr.ShowIndex > 0 {
		e.Attribution.ShowIndex = attr.ShowIndex
		ex.ShowIndex = attr.ShowIndex
	}
	if attr.VMGeneration > 0 && e.Attribution.VMGeneration == 0 {
		e.Attribution.VMGeneration = attr.VMGeneration
	}
	if attr.SessionID != "" && e.Attribution.SessionID == "" {
		e.Attribution.SessionID = attr.SessionID
	}
	if attr.Late {
		e.Attribution.Late = true
	}
	if ev.Duration > 0 {
		ex.Duration = ev.Duration
	} else if !e.Timestamp.IsZero() && !ev.Timestamp.IsZero() && ev.Timestamp.After(e.Timestamp) {
		ex.Duration = ev.Timestamp.Sub(e.Timestamp)
	}
	if ev.SourceCode != "" && ex.SourceCode == "" {
		ex.SourceCode = ev.SourceCode
		if ex.Code == "" {
			ex.Code = ev.SourceCode
		}
	}
	if len(tr.Logs) > 0 {
		ex.Logs = append(ex.Logs, tr.Logs...)
	}
	ex.LogsTruncated = ex.LogsTruncated || tr.LogsTruncated
	ex.LogsDropped += tr.LogsDropped

	isCanceled := canceled || isCanceledError(tr.Error) || strings.EqualFold(tr.Status, string(mode.StatusCanceled)) || strings.EqualFold(tr.Status, string(mode.StatusInterrupted))
	switch {
	case isCanceled:
		ex.Status = ExecStatusCanceled
		e.Canceled = true
	case tr.IsError || tr.Error != nil:
		ex.Status = ExecStatusFailed
	default:
		ex.Status = ExecStatusDone
	}

	if tr.Error != nil {
		ex.Error = cloneToolError(tr.Error)
	}
	if tr.HasResult && !isCanceled {
		ex.HasResult = true
		ex.Result = tr.Result // never mutate original value
		ex.IsNull = tr.IsNull
		ex.IsUndefined = tr.IsUndefined
		ex.Preview = tr.Preview
		ex.Truncated = tr.Truncated
		if attr.VMResultIndex > 0 && !attr.Late && !tr.SessionClosed && !tr.SessionRebuilt {
			ex.VMResultIndex = attr.VMResultIndex
			e.Attribution.VMResultIndex = attr.VMResultIndex
		}
	}
	if ev.View != nil {
		ex.RichView = cloneViewEvent(ev.View)
	} else if ex.HasResult && !isCanceled {
		if title, payload, ok := ExtractDeepView(tr.Result); ok {
			ex.RichView = &ViewEvent{
				Kind:     "result_card",
				Title:    title,
				View:     payload,
				CallID:   attr.CallID,
				Blocking: false,
			}
		}
	}
	if notice := tr.DisplayNotice(); notice != "" {
		ex.Notices = append(ex.Notices, notice)
	}
	if tr.HasBackgroundWarnings() {
		ex.BackgroundWarnings = cloneBackgroundWarnings(tr.BackgroundWarnings)
	}
	sum := pickReceipts(ev)
	if sum != nil && sum.Total > 0 {
		ex.Receipts = cloneTurnSummary(sum)
		e.Receipts = cloneTurnSummary(sum)
	}
	if len(ev.FileDiffs) > 0 {
		ex.FileDiffs = slices.Clone(ev.FileDiffs)
		e.FileDiffs = slices.Clone(ev.FileDiffs)
	}
	ex.SideEffects = SummarizeSideEffects(ex.Receipts, ex.FileDiffs)
}

func (p *TranscriptProjector) applyBackgroundLogsLocked(ev WindowEvent, attr Attribution) ApplyResult {
	if ev.BackgroundLogs == nil || (len(ev.BackgroundLogs.Entries) == 0 && !ev.BackgroundLogs.Truncated && ev.BackgroundLogs.Dropped == 0) {
		return ApplyResult{Ignored: true, Reason: IgnoreEmpty}
	}
	attr.Detached = true
	e := p.newEntryLocked(EntryLog, attr, ev.Timestamp)
	e.Background = true
	e.Logs = slices.Clone(ev.BackgroundLogs.Entries)
	e.LogsTruncated = ev.BackgroundLogs.Truncated
	e.LogsDropped = ev.BackgroundLogs.Dropped
	p.insertEntryLocked(e)
	return ApplyResult{EntryID: e.ID, Late: attr.Late, Legacy: attr.Legacy}
}

func (p *TranscriptProjector) applyAskPromptLocked(ev WindowEvent, attr Attribution, canceled bool) ApplyResult {
	if ev.AskPrompt == nil {
		return ApplyResult{Ignored: true, Reason: IgnoreEmpty}
	}
	if canceled {
		return ApplyResult{Ignored: true, Reason: IgnorePostCancel, Late: true, Legacy: attr.Legacy}
	}
	p.closeStreamLocked(attr)
	ap := *ev.AskPrompt
	if attr.Actor == "" && ap.FromActor != "" {
		attr.Actor = strings.TrimSpace(ap.FromActor)
	}
	e := p.newEntryLocked(EntryAskPrompt, attr, ev.Timestamp)
	e.AskPrompt = &ap
	e.Text = ap.Question
	p.insertEntryLocked(e)
	return ApplyResult{EntryID: e.ID, Late: attr.Late, Legacy: attr.Legacy}
}

func (p *TranscriptProjector) applyViewLocked(ev WindowEvent, attr Attribution, canceled bool) ApplyResult {
	if ev.View == nil {
		return ApplyResult{Ignored: true, Reason: IgnoreEmpty}
	}
	reqID := ev.View.RequestID
	if reqID != "" {
		if existing, ok := p.byViewReqID[reqID]; ok {
			if _, settled := p.settledViews[reqID]; settled {
				return ApplyResult{EntryID: existing.ID, Ignored: true, Reason: IgnoreDuplicate}
			}
			// Verify actor/session compatibility before updating in place.
			if compatibleScope(existing.Attribution, attr) {
				vCopy := cloneViewEvent(ev.View)
				if canceled && (vCopy.Status == "" || vCopy.Status == "waiting") {
					vCopy.Status = "cancelled"
				}
				existing.View = vCopy
				if vCopy.Summary != "" {
					existing.Text = vCopy.Summary
				}
				if isSettledViewStatus(vCopy.Status) {
					p.settledViews[reqID] = struct{}{}
				}
				return ApplyResult{EntryID: existing.ID, Late: attr.Late, Legacy: attr.Legacy}
			}
		}
	}
	if canceled && ev.View.Status != "cancelled" && ev.View.Status != "timed_out" && ev.View.Status != "readonly" {
		return ApplyResult{Ignored: true, Reason: IgnorePostCancel, Late: true, Legacy: attr.Legacy}
	}
	p.closeStreamLocked(attr)
	vCopy := cloneViewEvent(ev.View)
	e := p.newEntryLocked(EntryRichView, attr, ev.Timestamp)
	e.View = vCopy
	if vCopy.Summary != "" {
		e.Text = vCopy.Summary
	} else {
		e.Text = vCopy.Title
	}
	p.insertEntryLocked(e)
	if reqID != "" {
		p.byViewReqID[reqID] = e
		if isSettledViewStatus(vCopy.Status) {
			p.settledViews[reqID] = struct{}{}
		}
	}
	return ApplyResult{EntryID: e.ID, Late: attr.Late, Legacy: attr.Legacy}
}

func (p *TranscriptProjector) applyPermissionRequestLocked(ev WindowEvent, attr Attribution, canceled bool) ApplyResult {
	if ev.PermissionRequest == nil {
		return ApplyResult{Ignored: true, Reason: IgnoreEmpty}
	}
	if canceled {
		return ApplyResult{Ignored: true, Reason: IgnorePostCancel, Late: true, Legacy: attr.Legacy}
	}
	reqID := ev.PermissionRequest.RequestID
	if reqID != "" {
		if existing, ok := p.byApprovalReq["perm:"+reqID]; ok {
			return ApplyResult{EntryID: existing.ID, Ignored: true, Reason: IgnoreDuplicate}
		}
	}
	p.closeStreamLocked(attr)
	pr := *ev.PermissionRequest
	e := p.newEntryLocked(EntryApproval, attr, ev.Timestamp)
	e.Approval = &ProjectedApproval{
		Kind:       "permission",
		RequestID:  pr.RequestID,
		CallID:     pr.CallID,
		Permission: &pr,
	}
	p.insertEntryLocked(e)
	if reqID != "" {
		p.byApprovalReq["perm:"+reqID] = e
	}
	return ApplyResult{EntryID: e.ID, Late: attr.Late, Legacy: attr.Legacy}
}

func (p *TranscriptProjector) applyPermissionReplyLocked(ev WindowEvent, attr Attribution) ApplyResult {
	if ev.PermissionReply == nil {
		return ApplyResult{Ignored: true, Reason: IgnoreEmpty}
	}
	pr := ev.PermissionReply
	key := ""
	if pr.RequestID != "" {
		key = "perm:" + pr.RequestID
		if _, settled := p.settledApprs[key]; settled {
			return ApplyResult{Ignored: true, Reason: IgnoreDuplicate}
		}
		p.settledApprs[key] = struct{}{}
	}
	// If denied, mark the matching running execution canceled cleanly.
	if pr.Decision == agent.PermissionDeny && attr.CallID != "" {
		if target := p.findExecutionByCallLocked(attr); target != nil && target.Execution != nil && target.Execution.Status == ExecStatusRunning {
			target.Execution.Status = ExecStatusCanceled
			target.Canceled = true
		}
	}
	if key != "" {
		if existing, ok := p.byApprovalReq[key]; ok && existing.Approval != nil {
			existing.Approval.Decision = string(pr.Decision)
			existing.Approval.Reason = pr.Reason
			existing.Approval.Denied = pr.Decision == agent.PermissionDeny
			return ApplyResult{EntryID: existing.ID, Late: attr.Late, Legacy: attr.Legacy}
		}
	}
	e := p.newEntryLocked(EntryApproval, attr, ev.Timestamp)
	e.Approval = &ProjectedApproval{
		Kind:      "permission",
		RequestID: pr.RequestID,
		CallID:    pr.CallID,
		Decision:  string(pr.Decision),
		Reason:    pr.Reason,
		Denied:    pr.Decision == agent.PermissionDeny,
	}
	p.insertEntryLocked(e)
	if key != "" {
		p.byApprovalReq[key] = e
	}
	return ApplyResult{EntryID: e.ID, Late: attr.Late, Legacy: attr.Legacy}
}

func (p *TranscriptProjector) applyActionApprovalRequestLocked(ev WindowEvent, attr Attribution, canceled bool) ApplyResult {
	if ev.ActionApprovalRequest == nil {
		return ApplyResult{Ignored: true, Reason: IgnoreEmpty}
	}
	if canceled {
		return ApplyResult{Ignored: true, Reason: IgnorePostCancel, Late: true, Legacy: attr.Legacy}
	}
	reqID := ev.ActionApprovalRequest.Action.RequestID
	if reqID != "" {
		if existing, ok := p.byApprovalReq["act:"+reqID]; ok {
			return ApplyResult{EntryID: existing.ID, Ignored: true, Reason: IgnoreDuplicate}
		}
	}
	p.closeStreamLocked(attr)
	act := ev.ActionApprovalRequest.Action
	act.SecretEnvNames = slices.Clone(act.SecretEnvNames)
	e := p.newEntryLocked(EntryApproval, attr, ev.Timestamp)
	e.Approval = &ProjectedApproval{
		Kind:      "action",
		RequestID: act.RequestID,
		CallID:    attr.CallID,
		Action:    &act,
	}
	p.insertEntryLocked(e)
	if reqID != "" {
		p.byApprovalReq["act:"+reqID] = e
	}
	return ApplyResult{EntryID: e.ID, Late: attr.Late, Legacy: attr.Legacy}
}

func (p *TranscriptProjector) applyActionApprovalReplyLocked(ev WindowEvent, attr Attribution) ApplyResult {
	if ev.ActionApprovalReply == nil {
		return ApplyResult{Ignored: true, Reason: IgnoreEmpty}
	}
	ar := ev.ActionApprovalReply
	key := ""
	if ar.RequestID != "" {
		key = "act:" + ar.RequestID
		if _, settled := p.settledApprs[key]; settled {
			return ApplyResult{Ignored: true, Reason: IgnoreDuplicate}
		}
		p.settledApprs[key] = struct{}{}
	}
	if key != "" {
		if existing, ok := p.byApprovalReq[key]; ok && existing.Approval != nil {
			existing.Approval.Decision = string(ar.Decision)
			existing.Approval.Reason = ar.Reason
			existing.Approval.Denied = ar.Decision == approval.DenyOnce
			return ApplyResult{EntryID: existing.ID, Late: attr.Late, Legacy: attr.Legacy}
		}
	}
	e := p.newEntryLocked(EntryApproval, attr, ev.Timestamp)
	e.Approval = &ProjectedApproval{
		Kind:      "action",
		RequestID: ar.RequestID,
		CallID:    attr.CallID,
		Decision:  string(ar.Decision),
		Reason:    ar.Reason,
		Denied:    ar.Decision == approval.DenyOnce,
	}
	p.insertEntryLocked(e)
	if key != "" {
		p.byApprovalReq[key] = e
	}
	return ApplyResult{EntryID: e.ID, Late: attr.Late, Legacy: attr.Legacy}
}

func (p *TranscriptProjector) applyStreamRetryLocked(ev WindowEvent, attr Attribution) ApplyResult {
	if ev.StreamRetry == nil {
		return ApplyResult{Ignored: true, Reason: IgnoreEmpty}
	}
	if ev.StreamRetry.HadPartialOutput {
		sk := streamKey{
			sessionID:    attr.SessionID,
			vmGeneration: attr.VMGeneration,
			submission:   attr.Submission,
			actor:        attr.Actor,
			floorDepth:   attr.FloorDepth,
		}
		if st := p.activeStreams[sk]; st != nil {
			st.Streaming = false
			delete(p.activeStreams, sk)
		}
	}
	msg := fmt.Sprintf("retrying stream (%d/%d): %s", ev.StreamRetry.Attempt, ev.StreamRetry.MaxRetries, ev.StreamRetry.Error)
	attr.Detached = true
	return p.applyNoticeLocked(ev, attr, msg)
}

func (p *TranscriptProjector) applyTurnEndLocked(ev WindowEvent, attr Attribution) ApplyResult {
	te := ev.TurnEnd
	if te == nil {
		return ApplyResult{Ignored: true, Reason: IgnoreEmpty}
	}
	sk := streamKey{
		sessionID:    attr.SessionID,
		vmGeneration: attr.VMGeneration,
		submission:   attr.Submission,
		actor:        attr.Actor,
		floorDepth:   attr.FloorDepth,
	}
	activeStream := p.activeStreams[sk]
	if activeStream != nil {
		if te.FinalText != "" && te.StopReason == agent.StopCompleted && te.Error == "" && activeStream.Text != te.FinalText {
			activeStream.Text = te.FinalText
		}
		activeStream.Streaming = false
		delete(p.activeStreams, sk)
	} else if te.FinalText != "" && !attr.Late {
		txtEntry := p.newEntryLocked(EntryAgentText, attr, ev.Timestamp)
		txtEntry.Text = te.FinalText
		p.insertEntryLocked(txtEntry)
	}

	if te.StopReason == agent.StopCanceled {
		// Record a tightly scoped cancellation for this turn (scoped by
		// CallID/TurnSeq/FloorFrameID/FloorDepth/Actor) so late follow-ups for
		// the canceled turn cannot restart it, while an outer surviving turn
		// in the same Submission (e.g. human JS catching an inner doro.ask cancel)
		// still records its normal result and `_n` binding.
		sc := ScopeKey{
			Submission:   attr.Submission,
			SessionID:    attr.SessionID,
			VMGeneration: attr.VMGeneration,
			CallID:       attr.CallID,
			TurnSeq:      attr.TurnSeq,
			FloorDepth:   attr.FloorDepth,
			FloorFrameID: attr.FloorFrameID,
			Actor:        attr.Actor,
		}
		if sc.CallID != "" || sc.TurnSeq > 0 || sc.FloorFrameID > 0 || sc.FloorDepth > 0 || sc.Actor != "" {
			p.canceledScopes = append(p.canceledScopes, sc)
		}
	}

	if te.Error != "" {
		errAttr := attr
		errAttr.Detached = true
		errEntry := p.newEntryLocked(EntryError, errAttr, ev.Timestamp)
		errEntry.Error = &agent.ToolError{
			Status:  string(te.StopReason),
			Message: te.Error,
		}
		errEntry.Canceled = te.StopReason == agent.StopCanceled
		p.insertEntryLocked(errEntry)
	}
	if te.Notice != "" {
		nAttr := attr
		nAttr.Detached = true
		nEntry := p.newEntryLocked(EntryNotice, nAttr, ev.Timestamp)
		nEntry.Text = te.Notice
		p.insertEntryLocked(nEntry)
	}

	teCopy := cloneTurnEnd(te)
	sumEntry := p.newEntryLocked(EntryTurnSummary, attr, ev.Timestamp)
	sumEntry.TurnEnd = teCopy
	sumEntry.Duration = ev.Duration
	sumEntry.Canceled = te.StopReason == agent.StopCanceled
	if ev.Receipts != nil && ev.Receipts.Total > 0 {
		sumEntry.Receipts = cloneTurnSummary(ev.Receipts)
	}
	if len(ev.FileDiffs) > 0 {
		sumEntry.FileDiffs = slices.Clone(ev.FileDiffs)
	}
	p.insertEntryLocked(sumEntry)
	return ApplyResult{EntryID: sumEntry.ID, Late: attr.Late, Legacy: attr.Legacy}
}

func (p *TranscriptProjector) applyNoticeLocked(ev WindowEvent, attr Attribution, msg string) ApplyResult {
	if strings.TrimSpace(msg) == "" {
		return ApplyResult{Ignored: true, Reason: IgnoreEmpty}
	}
	attr.Detached = true
	e := p.newEntryLocked(EntryNotice, attr, ev.Timestamp)
	e.Text = msg
	p.insertEntryLocked(e)
	return ApplyResult{EntryID: e.ID, Late: attr.Late, Legacy: attr.Legacy}
}

func (p *TranscriptProjector) resolveResultOwnerLocked(attr Attribution) *ProjectedEntry {
	// 1. Exact ParentEventID lookup (strictly verifying actor/session/gen compatibility).
	if attr.ParentEventID != "" {
		if cand := p.byEventID[eventDedupKey(attr.SessionID, attr.ParentEventID)]; cand != nil {
			if compatibleResultOwner(cand.Attribution, attr) {
				return cand
			}
		}
		if cand := p.byEventID[attr.ParentEventID]; cand != nil {
			if compatibleResultOwner(cand.Attribution, attr) {
				return cand
			}
		}
	}
	// 2. Exact CallID lookup scoped by SessionID/VMGeneration/Actor/FloorDepth.
	if attr.CallID != "" {
		if cand := p.findExecutionByCallLocked(attr); cand != nil {
			return cand
		}
	}
	// 3. Exact TurnSeq lookup scoped by SessionID/VMGeneration/Actor/FloorDepth.
	if attr.TurnSeq > 0 {
		tk := makeTurnLookupKey(attr)
		if cand := p.byTurnKey[tk]; cand != nil && compatibleResultOwner(cand.Attribution, attr) {
			return cand
		}
	}
	return nil
}

func (p *TranscriptProjector) findExecutionByCallLocked(attr Attribution) *ProjectedEntry {
	if attr.CallID == "" {
		return nil
	}
	ck := callLookupKey{
		sessionID:    attr.SessionID,
		vmGeneration: attr.VMGeneration,
		callID:       attr.CallID,
		actor:        attr.Actor,
		floorDepth:   attr.FloorDepth,
	}
	if cand := p.byCallKey[ck]; cand != nil {
		return cand
	}
	// Fallback when one side omitted SessionID or VMGeneration (e.g. legacy/mixed events),
	// still strictly requiring compatible Actor, FloorDepth, SessionID, and VMGeneration.
	cands := p.byCallID[attr.CallID]
	for i := len(cands) - 1; i >= 0; i-- {
		if compatibleResultOwner(cands[i].Attribution, attr) {
			return cands[i]
		}
	}
	return nil
}

func compatibleScope(owner, incoming Attribution) bool {
	if owner.SessionID != "" && incoming.SessionID != "" && owner.SessionID != incoming.SessionID {
		return false
	}
	if owner.VMGeneration > 0 && incoming.VMGeneration > 0 && owner.VMGeneration != incoming.VMGeneration {
		return false
	}
	if owner.Actor != "" && incoming.Actor != "" && owner.Actor != incoming.Actor {
		return false
	}
	return true
}

func compatibleResultOwner(owner, incoming Attribution) bool {
	if !compatibleScope(owner, incoming) {
		return false
	}
	if owner.FloorDepth != incoming.FloorDepth {
		return false
	}
	// Never attach an attributed event to a legacy unknown-actor entry or vice versa
	// unless explicit ParentEventID or CallID matched.
	if (owner.Actor == "") != (incoming.Actor == "") {
		if incoming.ParentEventID == "" && incoming.CallID == "" {
			return false
		}
	}
	return true
}

func (p *TranscriptProjector) newEntryLocked(kind EntryKind, attr Attribution, ts time.Time) *ProjectedEntry {
	p.nextOrder++
	id := attr.EventID
	if id == "" || p.byID[id] != nil {
		if attr.CallID != "" && kind == EntryExecution {
			cand := fmt.Sprintf("call:%s:%d", attr.CallID, p.nextOrder)
			id = cand
		} else {
			id = fmt.Sprintf("entry:%d", p.nextOrder)
		}
	}
	return &ProjectedEntry{
		ID:          id,
		Order:       p.nextOrder,
		Kind:        kind,
		Attribution: attr,
		Timestamp:   ts,
	}
}

func (p *TranscriptProjector) insertEntryLocked(e *ProjectedEntry) {
	p.entries = append(p.entries, e)
	p.byID[e.ID] = e
	if e.Attribution.EventID != "" {
		p.byEventID[eventDedupKey(e.Attribution.SessionID, e.Attribution.EventID)] = e
		if e.Attribution.SessionID != "" {
			// Also allow lookup when a child omits SessionID on legacy events.
			if _, exists := p.byEventID[e.Attribution.EventID]; !exists {
				p.byEventID[e.Attribution.EventID] = e
			}
		}
	}
	if e.Kind == EntryExecution && e.Attribution.CallID != "" {
		ck := callLookupKey{
			sessionID:    e.Attribution.SessionID,
			vmGeneration: e.Attribution.VMGeneration,
			callID:       e.Attribution.CallID,
			actor:        e.Attribution.Actor,
			floorDepth:   e.Attribution.FloorDepth,
		}
		p.byCallKey[ck] = e
		p.byCallID[e.Attribution.CallID] = append(p.byCallID[e.Attribution.CallID], e)
	}
	if (e.Kind == EntryExecution || e.Kind == EntryQuestion || e.Kind == EntryAskReply) && e.Attribution.TurnSeq > 0 {
		tk := makeTurnLookupKey(e.Attribution)
		p.byTurnKey[tk] = e
	}
}

// Snapshot returns an immutable, deep-cloned ProjectedTranscript with speaker
// segments, `_n` bindings, side effects, and failure targets computed
// deterministically from explicit attribution.
func (p *TranscriptProjector) Snapshot() ProjectedTranscript {
	p.mu.Lock()
	defer p.mu.Unlock()

	entries := make([]ProjectedEntry, len(p.entries))
	for i, e := range p.entries {
		entries[i] = cloneProjectedEntry(*e)
	}

	assignSpeakerSegments(entries)

	var (
		bindings    []ResultBinding
		failures    []FailureRef
		sideEffects SideEffectSummary
	)
	for _, e := range entries {
		if e.Execution != nil {
			sideEffects = sideEffects.Merge(e.Execution.SideEffects)
			if e.Execution.VMResultIndex > 0 && e.Execution.HasResult && e.Execution.Status != ExecStatusCanceled {
				live := !e.Attribution.Late &&
					(p.activeSessionID == "" || e.Attribution.SessionID == "" || e.Attribution.SessionID == p.activeSessionID) &&
					(p.activeVMGeneration == 0 || e.Attribution.VMGeneration == 0 || e.Attribution.VMGeneration == p.activeVMGeneration)
				bindings = append(bindings, ResultBinding{
					Name:          fmt.Sprintf("_%d", e.Execution.VMResultIndex),
					VMResultIndex: e.Execution.VMResultIndex,
					ShowIndex:     e.Execution.ShowIndex,
					TurnSeq:       e.Attribution.TurnSeq,
					EntryID:       e.ID,
					Actor:         e.Attribution.Actor,
					ActorKind:     e.Attribution.ActorKind,
					SessionID:     e.Attribution.SessionID,
					VMGeneration:  e.Attribution.VMGeneration,
					FloorDepth:    e.Attribution.FloorDepth,
					Live:          live,
				})
			}
			if e.Execution.Status == ExecStatusFailed && !e.Canceled {
				msg := ""
				if e.Execution.Error != nil {
					msg = e.Execution.Error.Message
				}
				failures = append(failures, FailureRef{
					EntryID: e.ID,
					EventID: e.Attribution.EventID,
					CallID:  e.Attribution.CallID,
					Actor:   e.Attribution.Actor,
					TurnSeq: e.Attribution.TurnSeq,
					Message: msg,
				})
			}
		} else {
			se := SummarizeSideEffects(e.Receipts, e.FileDiffs)
			if !se.Empty() {
				sideEffects = sideEffects.Merge(se)
			}
			if e.Kind == EntryError && !e.Canceled {
				msg := ""
				if e.Error != nil {
					msg = e.Error.Message
				}
				failures = append(failures, FailureRef{
					EntryID: e.ID,
					EventID: e.Attribution.EventID,
					CallID:  e.Attribution.CallID,
					Actor:   e.Attribution.Actor,
					TurnSeq: e.Attribution.TurnSeq,
					Message: msg,
				})
			}
		}
	}

	return ProjectedTranscript{
		ActiveSessionID:    p.activeSessionID,
		ActiveVMGeneration: p.activeVMGeneration,
		Entries:            entries,
		Bindings:           bindings,
		SideEffects:        sideEffects,
		Failures:           failures,
	}
}

// assignSpeakerSegments assigns deterministic SegmentID and ShowSpeaker markers
// across entries so consecutive utterances by the same Agent share one signature,
// while actor changes, floor-depth transitions (nested asks / returns), VM/session
// switches, detached background logs, and late async packets always re-label their source.
func assignSpeakerSegments(entries []ProjectedEntry) {
	type segState struct {
		valid        bool
		id           string
		actor        string
		actorKind    ActorKind
		sessionID    string
		vmGeneration int
		floorDepth   int
	}
	var cur segState
	segNum := 0
	for i := range entries {
		e := &entries[i]
		a := e.Attribution

		// Turn summaries and system notices break speaker continuity without claiming a speaker header.
		if e.Kind == EntryTurnSummary || (e.Kind == EntryNotice && a.ActorKind == ActorSystem) {
			cur.valid = false
			continue
		}

		// Legacy entries missing actor degrade neutrally and break prior speaker continuity.
		if a.Actor == "" {
			e.ShowSpeaker = false
			e.SegmentID = ""
			cur.valid = false
			continue
		}

		// Detached or late packets ALWAYS stand in their own labeled segment and break continuity.
		if a.Detached || a.Late {
			segNum++
			e.SegmentID = fmt.Sprintf("seg:%d", segNum)
			e.ShowSpeaker = true
			cur.valid = false
			continue
		}

		sameRun := cur.valid &&
			cur.actor == a.Actor &&
			cur.actorKind == a.ActorKind &&
			cur.sessionID == a.SessionID &&
			cur.vmGeneration == a.VMGeneration &&
			cur.floorDepth == a.FloorDepth

		if sameRun {
			e.SegmentID = cur.id
			e.ShowSpeaker = false
		} else {
			segNum++
			segID := fmt.Sprintf("seg:%d", segNum)
			e.SegmentID = segID
			// Show explicit speaker signature for Agent runs and nested/late entries;
			// root human prompts use lightweight prompt markers (`›` / `?`) rather than a speaker banner.
			e.ShowSpeaker = a.ActorKind != ActorHuman || a.FloorDepth > 0
			cur = segState{
				valid:        true,
				id:           segID,
				actor:        a.Actor,
				actorKind:    a.ActorKind,
				sessionID:    a.SessionID,
				vmGeneration: a.VMGeneration,
				floorDepth:   a.FloorDepth,
			}
		}
	}
}

// ProjectView derives a read-only folded/expanded document layout from a
// ProjectedTranscript without mutating the transcript, original result values,
// or opts.Expanded.
//
// Grouping rules (shared by GUI #449/#451 and TUI #450/#451):
//   - Human JS executions are never wrapped into collapsed trace cards.
//   - Contiguous Agent execution steps from the same actor, session, VM
//     generation, and floor depth (not crossing questions, approvals, or
//     Deep View rich outputs) form a collapsible ProjectedTraceGroup once the
//     run reaches AgentCollapseThreshold (default 2).
//   - Failed steps and visible side effects remain explicitly indexed even when
//     a trace group is collapsed.
func ProjectView(tr ProjectedTranscript, opts ProjectionViewOptions) ProjectedDocument {
	threshold := opts.AgentCollapseThreshold
	if threshold <= 0 {
		threshold = DefaultAgentTraceStepThreshold
	}

	doc := ProjectedDocument{
		Items:  make([]ProjectedViewItem, 0, len(tr.Entries)),
		Groups: make(map[string]ProjectedTraceGroup),
	}

	i := 0
	for i < len(tr.Entries) {
		e := tr.Entries[i]
		if !isGroupableAgentExec(e) {
			cp := cloneProjectedEntry(e)
			doc.Items = append(doc.Items, ProjectedViewItem{
				Key:     "entry:" + cp.ID,
				Kind:    ViewItemEntry,
				EntryID: cp.ID,
				Entry:   &cp,
			})
			if f, ok := failureForEntry(cp, ""); ok {
				doc.Failures = append(doc.Failures, f)
			}
			i++
			continue
		}

		// Collect maximal contiguous run of groupable Agent executions with identical
		// actor, session, VM generation, and floor depth (never crossing Deep View).
		start := i
		first := e.Attribution
		for i < len(tr.Entries) {
			cur := tr.Entries[i]
			if !isGroupableAgentExec(cur) {
				break
			}
			if cur.Attribution.Actor != first.Actor ||
				cur.Attribution.SessionID != first.SessionID ||
				cur.Attribution.VMGeneration != first.VMGeneration ||
				cur.Attribution.FloorDepth != first.FloorDepth {
				break
			}
			i++
		}
		run := tr.Entries[start:i]
		shouldCollapse := len(run) >= threshold ||
			(len(run) == 1 && entryExceedsSingleStepBudget(run[0], opts.SingleStepCodeFoldLines, opts.SingleStepOutputFoldLines))
		if !shouldCollapse {
			for _, st := range run {
				cp := cloneProjectedEntry(st)
				doc.Items = append(doc.Items, ProjectedViewItem{
					Key:     "entry:" + cp.ID,
					Kind:    ViewItemEntry,
					EntryID: cp.ID,
					Entry:   &cp,
				})
				if f, ok := failureForEntry(cp, ""); ok {
					doc.Failures = append(doc.Failures, f)
				}
			}
			continue
		}

		group := buildTraceGroup(run)
		doc.Groups[group.GroupID] = group
		doc.Items = append(doc.Items, ProjectedViewItem{
			Key:     "trace:" + group.GroupID,
			Kind:    ViewItemTraceSummary,
			GroupID: group.GroupID,
		})
		open := group.DefaultOpen
		if opts.Expanded != nil {
			if override, ok := opts.Expanded[group.GroupID]; ok {
				open = override
			}
		}
		for _, st := range run {
			if f, ok := failureForEntry(st, group.GroupID); ok {
				doc.Failures = append(doc.Failures, f)
			}
			if open {
				cp := cloneProjectedEntry(st)
				doc.Items = append(doc.Items, ProjectedViewItem{
					Key:     "step:" + cp.ID,
					Kind:    ViewItemTraceStep,
					EntryID: cp.ID,
					GroupID: group.GroupID,
					Entry:   &cp,
				})
			}
		}
	}

	return doc
}

func entryExceedsSingleStepBudget(e ProjectedEntry, codeLimit, outputLimit int) bool {
	if e.Execution == nil || e.Execution.RichView != nil {
		return false
	}
	ex := e.Execution
	codeLines := CountDisplayLines(ex.Code)
	logLines := 0
	for _, lg := range ex.Logs {
		logLines += CountDisplayLines(lg.Message)
	}
	if ex.LogsTruncated && ex.LogsDropped > 0 {
		logLines += ex.LogsDropped
	}
	resultLines := projectedResultLineCount(ex)
	if ex.Truncated && outputLimit >= 0 {
		effOut := outputLimit
		if effOut == 0 {
			effOut = DefaultAgentSingleStepOutputFoldLines
		}
		if resultLines <= effOut {
			resultLines = effOut + 1
		}
	}
	return ExceedsSingleStepDisplayBudget(codeLines, logLines, resultLines, codeLimit, outputLimit)
}

func projectedResultLineCount(ex *ProjectedExec) int {
	if ex == nil || !ex.HasResult || ex.IsUndefined || ex.IsNull || ex.Result == nil {
		return 0
	}
	if s, ok := ex.Result.(string); ok {
		return CountDisplayLines(s)
	}
	if sr, ok := ExtractShellResult(ex.Result); ok {
		return CountDisplayLines(sr.Stdout) + CountDisplayLines(sr.Stderr)
	}
	r := NewRenderer(io.Discard, RenderConfig{Color: false, ResultFoldLines: -1})
	rendered, _ := r.RenderResult(ex.Result, ResultRenderOptions{
		Unfolded:  true,
		Preview:   ex.Preview,
		Truncated: ex.Truncated,
	})
	return CountDisplayLines(rendered)
}

func isGroupableAgentExec(e ProjectedEntry) bool {
	if e.Kind != EntryExecution || e.Execution == nil {
		return false
	}
	if e.Attribution.ActorKind != ActorAgent || e.Attribution.Actor == "" {
		return false
	}
	if e.Attribution.Detached || e.Attribution.Late || e.Attribution.Legacy {
		return false
	}
	// Never collapse across Deep View rich outputs (#451/#452).
	if e.Execution.RichView != nil {
		return false
	}
	return true
}

func buildTraceGroup(steps []ProjectedEntry) ProjectedTraceGroup {
	first := steps[0]
	g := ProjectedTraceGroup{
		GroupID:      "group:" + first.ID,
		Actor:        first.Attribution.Actor,
		ActorKind:    first.Attribution.ActorKind,
		SessionID:    first.Attribution.SessionID,
		VMGeneration: first.Attribution.VMGeneration,
		FloorDepth:   first.Attribution.FloorDepth,
		StepIDs:      make([]string, 0, len(steps)),
	}
	var anyRunning, anyFailed, anyCanceled bool
	for _, st := range steps {
		g.StepIDs = append(g.StepIDs, st.ID)
		if st.Execution == nil {
			continue
		}
		g.TotalDuration += st.Execution.Duration
		g.SideEffects = g.SideEffects.Merge(st.Execution.SideEffects)
		if st.Execution.VMResultIndex > 0 {
			g.ResultLabels = append(g.ResultLabels, fmt.Sprintf("_%d", st.Execution.VMResultIndex))
		}
		switch st.Execution.Status {
		case ExecStatusRunning:
			anyRunning = true
		case ExecStatusFailed:
			anyFailed = true
			g.FailedStepIDs = append(g.FailedStepIDs, st.ID)
		case ExecStatusCanceled:
			anyCanceled = true
			g.CanceledStepIDs = append(g.CanceledStepIDs, st.ID)
		}
	}
	switch {
	case anyRunning:
		g.Status = ExecStatusRunning
	case anyFailed:
		g.Status = ExecStatusFailed
	case anyCanceled:
		g.Status = ExecStatusCanceled
	default:
		g.Status = ExecStatusDone
	}
	// Multi-step pure Agent chains default to collapsed (summary stays visible with
	// failure and side-effect indicators); callers expand via ProjectionViewOptions.Expanded.
	g.DefaultOpen = false
	return g
}

func failureForEntry(e ProjectedEntry, groupID string) (FailureRef, bool) {
	if e.Canceled {
		return FailureRef{}, false
	}
	if e.Execution != nil && e.Execution.Status == ExecStatusFailed {
		msg := ""
		if e.Execution.Error != nil {
			msg = e.Execution.Error.Message
		}
		return FailureRef{
			EntryID: e.ID,
			EventID: e.Attribution.EventID,
			CallID:  e.Attribution.CallID,
			GroupID: groupID,
			Actor:   e.Attribution.Actor,
			TurnSeq: e.Attribution.TurnSeq,
			Message: msg,
		}, true
	}
	if e.Kind == EntryError {
		msg := ""
		if e.Error != nil {
			msg = e.Error.Message
		}
		return FailureRef{
			EntryID: e.ID,
			EventID: e.Attribution.EventID,
			CallID:  e.Attribution.CallID,
			GroupID: groupID,
			Actor:   e.Attribution.Actor,
			TurnSeq: e.Attribution.TurnSeq,
			Message: msg,
		}, true
	}
	return FailureRef{}, false
}

func buildAttribution(ev WindowEvent) Attribution {
	actor := strings.TrimSpace(ev.Actor)
	kind := ev.ActorKind
	if kind == ActorUnknown {
		switch {
		case ev.IsHuman:
			kind = ActorHuman
		case ev.Type == EventSystemNotice || ev.Type == EventLimitReminder || ev.Type == EventContextPruned || ev.Type == EventLoopGuard || ev.Type == EventStreamRetry:
			if actor == "" {
				kind = ActorSystem
			}
		}
	}
	callID := ev.CallID
	if callID == "" {
		switch {
		case ev.ToolCall != nil && ev.ToolCall.CallID != "":
			callID = ev.ToolCall.CallID
		case ev.ToolResult != nil && ev.ToolResult.CallID != "":
			callID = ev.ToolResult.CallID
		case ev.BackgroundLogs != nil && ev.BackgroundLogs.CallID != "":
			callID = ev.BackgroundLogs.CallID
		case ev.PermissionRequest != nil && ev.PermissionRequest.CallID != "":
			callID = ev.PermissionRequest.CallID
		case ev.PermissionReply != nil && ev.PermissionReply.CallID != "":
			callID = ev.PermissionReply.CallID
		case ev.View != nil && ev.View.CallID != "":
			callID = ev.View.CallID
		case ev.LoopGuard != nil && ev.LoopGuard.CallID != "":
			callID = ev.LoopGuard.CallID
		}
	}
	vmGen := ev.VMGeneration
	if vmGen == 0 && ev.ToolResult != nil && ev.ToolResult.VMGeneration > 0 {
		vmGen = ev.ToolResult.VMGeneration
	}
	turnSeq := ev.TurnSeq
	if turnSeq == 0 && ev.ShowIndex > 0 {
		turnSeq = int64(ev.ShowIndex)
	}
	showIdx := ev.ShowIndex
	if showIdx == 0 && turnSeq > 0 {
		showIdx = int(turnSeq)
	}
	legacy := (actor == "" && kind == ActorUnknown) || (ev.SessionID == "" && vmGen == 0 && ev.EventID == "")
	return Attribution{
		SessionID:     ev.SessionID,
		VMGeneration:  vmGen,
		Submission:    ev.Submission,
		TurnSeq:       turnSeq,
		ParentTurnSeq: ev.ParentTurnSeq,
		VMResultIndex: ev.TurnIndex,
		ShowIndex:     showIdx,
		EventID:       ev.EventID,
		ParentEventID: ev.ParentEventID,
		CallID:        callID,
		FloorDepth:    ev.FloorDepth,
		FloorFrameID:  ev.FloorFrameID,
		Actor:         actor,
		ActorKind:     kind,
		Detached:      ev.Detached,
		Legacy:        legacy,
	}
}

func eventDedupKey(sessionID, eventID string) string {
	if sessionID == "" {
		return eventID
	}
	return sessionID + "\x00" + eventID
}

func makeTurnLookupKey(a Attribution) turnLookupKey {
	return turnLookupKey{
		sessionID:    a.SessionID,
		vmGeneration: a.VMGeneration,
		turnSeq:      a.TurnSeq,
		actor:        a.Actor,
		floorDepth:   a.FloorDepth,
	}
}

func pickReceipts(ev WindowEvent) *receipts.TurnSummary {
	if ev.Receipts != nil {
		return ev.Receipts
	}
	if ev.ToolResult != nil && ev.ToolResult.Receipts != nil {
		return ev.ToolResult.Receipts
	}
	return nil
}

func isCanceledError(e *agent.ToolError) bool {
	if e == nil {
		return false
	}
	st := strings.ToLower(strings.TrimSpace(e.Status))
	return st == "canceled" || st == "cancelled" || st == "interrupted"
}

func statusFromMode(st mode.Status, err *agent.ToolError, errMsg string) ExecutionStatus {
	switch st {
	case mode.StatusCanceled, mode.StatusInterrupted:
		return ExecStatusCanceled
	case mode.StatusSyntaxError, mode.StatusRuntimeError, mode.StatusInvalidInput, mode.StatusTimeout, mode.StatusClosed, mode.StatusBusy:
		return ExecStatusFailed
	}
	if err != nil {
		if isCanceledError(err) {
			return ExecStatusCanceled
		}
		return ExecStatusFailed
	}
	if errMsg != "" {
		return ExecStatusFailed
	}
	return ExecStatusDone
}

func isSettledViewStatus(status string) bool {
	switch status {
	case "submitted", "cancelled", "timed_out", "readonly":
		return true
	default:
		return false
	}
}

func formatLimitReminderNotice(lr *agent.LimitReminderEvent) string {
	if lr == nil {
		return ""
	}
	if lr.Message != "" {
		return lr.Message
	}
	if lr.MaxSteps > 0 {
		return fmt.Sprintf("step %d/%d", lr.Step, lr.MaxSteps)
	}
	return ""
}

func formatContextPrunedNotice(cp *agent.ContextPrunedEvent) string {
	if cp == nil {
		return ""
	}
	return fmt.Sprintf("pruned %d historical thinking block(s) (source=%s)", cp.RemovedBlocks, cp.Source)
}

func cloneProjectedEntry(e ProjectedEntry) ProjectedEntry {
	if e.Execution != nil {
		ex := *e.Execution
		ex.Logs = slices.Clone(ex.Logs)
		ex.Error = cloneToolError(ex.Error)
		ex.Receipts = cloneTurnSummary(ex.Receipts)
		ex.FileDiffs = slices.Clone(ex.FileDiffs)
		ex.Notices = slices.Clone(ex.Notices)
		ex.RichView = cloneViewEvent(ex.RichView)
		ex.BackgroundWarnings = cloneBackgroundWarnings(ex.BackgroundWarnings)
		ex.SideEffects.MutatedPaths = slices.Clone(ex.SideEffects.MutatedPaths)
		ex.SideEffects.DiffPaths = slices.Clone(ex.SideEffects.DiffPaths)
		e.Execution = &ex
	}
	e.Logs = slices.Clone(e.Logs)
	e.View = cloneViewEvent(e.View)
	if e.AskPrompt != nil {
		ap := *e.AskPrompt
		e.AskPrompt = &ap
	}
	e.Error = cloneToolError(e.Error)
	if e.Approval != nil {
		ap := *e.Approval
		if ap.Action != nil {
			act := *ap.Action
			act.SecretEnvNames = slices.Clone(act.SecretEnvNames)
			ap.Action = &act
		}
		if ap.Permission != nil {
			pr := *ap.Permission
			ap.Permission = &pr
		}
		e.Approval = &ap
	}
	e.Receipts = cloneTurnSummary(e.Receipts)
	e.FileDiffs = slices.Clone(e.FileDiffs)
	e.TurnEnd = cloneTurnEnd(e.TurnEnd)
	return e
}

func cloneToolError(e *agent.ToolError) *agent.ToolError {
	if e == nil {
		return nil
	}
	cp := *e
	cp.Stack = slices.Clone(e.Stack)
	return &cp
}

func cloneViewEvent(v *ViewEvent) *ViewEvent {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func cloneTurnEnd(te *agent.TurnEndEvent) *agent.TurnEndEvent {
	if te == nil {
		return nil
	}
	cp := *te
	if te.Usage != nil {
		u := *te.Usage
		cp.Usage = &u
	}
	if te.UsageCoverage != nil {
		uc := *te.UsageCoverage
		cp.UsageCoverage = &uc
	}
	return &cp
}

func cloneBackgroundWarnings(bw agent.BackgroundWarnings) agent.BackgroundWarnings {
	return agent.BackgroundWarnings{
		BackgroundSourceWarnings:        slices.Clone(bw.BackgroundSourceWarnings),
		BackgroundSourceWarningsDropped: bw.BackgroundSourceWarningsDropped,
	}
}

func cloneTurnSummary(sum *receipts.TurnSummary) *receipts.TurnSummary {
	if sum == nil {
		return nil
	}
	cp := *sum
	cp.MutatedPaths = slices.Clone(sum.MutatedPaths)
	cp.UnknownPaths = slices.Clone(sum.UnknownPaths)
	if len(sum.Items) > 0 {
		cp.Items = make([]receipts.Receipt, len(sum.Items))
		for i, it := range sum.Items {
			rec := it
			if it.Diff != nil {
				d := *it.Diff
				rec.Diff = &d
			}
			if it.Command != nil {
				c := *it.Command
				if it.Command.ExitCode != nil {
					ec := *it.Command.ExitCode
					c.ExitCode = &ec
				}
				rec.Command = &c
			}
			cp.Items[i] = rec
		}
	}
	return &cp
}
