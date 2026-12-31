package subagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

// TaskStatus represents the lifecycle state of an independent subagent task.
type TaskStatus string

const (
	StatusQueued    TaskStatus = "queued"
	StatusRunning   TaskStatus = "running"
	StatusCompleted TaskStatus = "completed"
	StatusFailed    TaskStatus = "failed"
	StatusCanceled  TaskStatus = "canceled"
	StatusTimeout   TaskStatus = "timeout"
)

// IsTerminal reports whether s is a final state that will not change again.
func (s TaskStatus) IsTerminal() bool {
	switch s {
	case StatusCompleted, StatusFailed, StatusCanceled, StatusTimeout:
		return true
	default:
		return false
	}
}

// TranscriptEntry records one chronological log, step, tool call, text chunk,
// or outcome inside a subagent's independent sub-window transcript.
type TranscriptEntry struct {
	Seq       int64     `json:"seq"`
	Timestamp time.Time `json:"timestamp"`
	Kind      string    `json:"kind"` // "start", "log", "code", "result", "assistant", "error", "cancel", "end"
	Actor     string    `json:"actor,omitempty"`
	Text      string    `json:"text"`
	Status    string    `json:"status,omitempty"`
	Duration  int64     `json:"duration_ms,omitempty"`
}

// TaskError is a structured, JSON-serializable terminal error for a task.
type TaskError struct {
	Code    ErrorCode `json:"code"`
	Message string    `json:"message"`
}

// TaskSnapshot is an immutable, serializable view of a subagent task's state.
type TaskSnapshot struct {
	ID                string         `json:"id"`
	Title             string         `json:"title"`
	Dispatcher        string         `json:"dispatcher,omitempty"`
	ParentSessionID   string         `json:"parent_session_id,omitempty"`
	ChildSessionID    string         `json:"child_session_id,omitempty"`
	Mode              CapabilityMode `json:"mode"`
	ReadOnly          bool           `json:"readonly"`
	Status            TaskStatus     `json:"status"`
	Model             string         `json:"model,omitempty"`
	CreatedAt         time.Time      `json:"created_at"`
	StartedAt         time.Time      `json:"started_at,omitempty"`
	EndedAt           time.Time      `json:"ended_at,omitempty"`
	DurationMs        int64          `json:"duration_ms"`
	Steps             int            `json:"steps"`
	ToolCalls         int            `json:"tool_calls"`
	TranscriptCount   int            `json:"transcript_count"`
	TranscriptDropped int64          `json:"transcript_dropped,omitempty"`
	HasResult         bool           `json:"has_result"`
	ResultPreview     string         `json:"result_preview,omitempty"`
	Error             *TaskError     `json:"error,omitempty"`
	Archived          bool           `json:"archived,omitempty"`
}

// TaskResult is the explicit bounded retrieval payload returned by Wait/Result.
type TaskResult struct {
	ID         string     `json:"id"`
	Title      string     `json:"title"`
	Status     TaskStatus `json:"status"`
	OK         bool       `json:"ok"`
	ReadOnly   bool       `json:"readonly"`
	HasResult  bool       `json:"has_result"`
	Value      any        `json:"value,omitempty"`
	ValueBytes int        `json:"value_bytes,omitempty"`
	Truncated  bool       `json:"truncated,omitempty"`
	Error      *TaskError `json:"error,omitempty"`
	DurationMs int64      `json:"duration_ms"`
	Steps      int        `json:"steps"`
	ToolCalls  int        `json:"tool_calls"`
}

// TaskEvent is emitted asynchronously to host UI observers (GUI/TUI) so they
// can update lightweight task entries without touching the parent VM.
type TaskEvent struct {
	Kind     string       `json:"kind"` // "spawned", "updated", "completed", "failed", "canceled", "timeout", "opened"
	Snapshot TaskSnapshot `json:"snapshot"`
}

// ArchivedTaskRecord is a strictly read-only, serializable snapshot persisted
// when a window is archived. Reopening an archived window displays this record
// as static metadata and NEVER re-dispatches execution.
type ArchivedTaskRecord struct {
	Snapshot    TaskSnapshot      `json:"snapshot"`
	Transcript  []TranscriptEntry `json:"transcript,omitempty"`
	HasResult   bool              `json:"has_result,omitempty"`
	ResultValue any               `json:"result_value,omitempty"`
	ArchivedAt  time.Time         `json:"archived_at"`
}

// SpawnRequest specifies explicit serializable parameters for a subagent task.
type SpawnRequest struct {
	Title             string         `json:"title,omitempty"`
	Code              string         `json:"code,omitempty"`
	Prompt            string         `json:"prompt,omitempty"`
	Model             string         `json:"model,omitempty"`
	Dispatcher        string         `json:"dispatcher,omitempty"`
	Inputs            map[string]any `json:"inputs,omitempty"`
	Mode              CapabilityMode `json:"mode,omitempty"`
	RequestedCaps     []string       `json:"capabilities,omitempty"`
	WritePaths        []string       `json:"write_paths,omitempty"`
	IsolatedWorkspace bool           `json:"isolated_workspace,omitempty"`
	Timeout           time.Duration  `json:"timeout,omitempty"`
	MaxSteps          int            `json:"max_steps,omitempty"`
	MaxToolCalls      int            `json:"max_tool_calls,omitempty"`
	MaxResultBytes    int            `json:"max_result_bytes,omitempty"`
}

// ChildSessionParams describes the sanitized, isolated runtime configuration
// passed to ManagerConfig.ChildSessionFactory.
type ChildSessionParams struct {
	TaskID               string
	Title                string
	ReadOnly             bool
	HostCaps             hostcap.HostCaps
	Approval             *approval.Engine
	WriteGuard           *approval.WriteGuard
	AllowedWritePaths    []string
	IsolatedWorkspaceDir string
	Env                  []string
	MaxResultBytes       int
	MaxLogBytes          int
	MaxInputBytes        int
	MaxInputDepth        int
	OnLog                func(mode.LogEntry)
}

// ChildSessionFactory constructs an isolated *mode.Session (and optional
// cleanup callback) for a single subagent task. The returned session MUST NOT
// share VM state with the parent, and custom factories MUST wrap their module
// registry with DenySubagentRegistry so "subagent" can never be required
// recursively (Manager enforces DenySubagentRegistry automatically on the
// default factory path).
type ChildSessionFactory func(ctx context.Context, params ChildSessionParams) (*mode.Session, func() error, error)

// ModelResolver resolves an LLM client + model profile for prompt-based
// subagent tasks.
type ModelResolver func(requestedModel string) (client llm.Client, model string, systemPrompt string, err error)

// ManagerConfig configures a per-window Subagent Manager.
type ManagerConfig struct {
	ParentSessionID    string
	Dispatcher         string
	ParentHostCaps     hostcap.HostCaps
	ParentApprovalMode approval.Mode
	Budget             Budget

	// WritePolicy governs write capability requests (defaults to ReadOnlyWritePolicy).
	WritePolicy WritePolicy
	// ApprovalBridge forwards dispatch-time subagent approval prompts to the host (#457).
	ApprovalBridge ApprovalBridge
	// WriteGuard coordinates same-file writes between parent and concurrent subagents (#457).
	// When nil, Manager constructs a dedicated per-manager WriteGuard.
	WriteGuard *approval.WriteGuard
	// ApprovalCoordinator tracks pending cross-task approval tickets atomically (#457).
	// When nil, Manager constructs a dedicated per-manager ApprovalCoordinator.
	ApprovalCoordinator *ApprovalCoordinator
	// VMGeneration optionally returns the parent window's live VM generation
	// for strict cross-task approval binding (defaults to 1).
	VMGeneration func() int
	// WorkDir optionally provides the parent workspace root for canonicalizing
	// relative target paths during cross-task approval verification.
	WorkDir string
	// OnApprovalEvent optionally receives cross-task approval lifecycle events.
	OnApprovalEvent func(ApprovalEvent)

	// Scrubber redacts outputs and rejects secret literals crossing VM boundaries.
	Scrubber *secrets.SecretScrubber
	// ScrubberFunc optionally returns the live per-generation SecretScrubber
	// (e.g. from the active WindowState vault so runtime user.ask({secret:true})
	// values are immediately rejected and redacted across subagent boundaries).
	ScrubberFunc func() *secrets.SecretScrubber

	// Nesting protection: IsSubagent=true unconditionally forbids spawning.
	// AllowNested mirrors host --allow-nested; Getenv defaults to os.Getenv.
	IsSubagent   bool
	AllowNested  bool
	NestingDepth int
	Getenv       func(string) string
	BaseEnv      []string

	// ChildSessionFactory optionally constructs custom read-only child *mode.Session
	// instances (for example, mounting read-only fs in a workspace). When nil,
	// Manager creates a clean zero-module *mode.Session with strict budgets.
	ChildSessionFactory ChildSessionFactory
	// ChildModules optionally supplies a base read-only ModuleRegistry mounted
	// into default child sessions (always wrapped with subagentDenyRegistry so
	// "subagent" can never be required recursively).
	ChildModules mode.ModuleRegistry

	// ModelResolver optionally supplies an LLM client for prompt-based subagent
	// tasks. When nil, prompt-based tasks return ErrNoModelConfigured while
	// JS code-based subagent tasks work out of the box.
	ModelResolver ModelResolver

	// OnTaskEvent is invoked asynchronously whenever task state changes.
	// Must never mutate parent JS VM state or steal user focus.
	OnTaskEvent func(TaskEvent)
	// OnOpenTask is invoked when JS calls subagent.open(id) so GUI/TUI can
	// open or reveal the task's sub-window transcript view.
	OnOpenTask func(TaskSnapshot)
}

type taskEntry struct {
	mu              sync.RWMutex
	id              string
	title           string
	dispatcher      string
	parentSessionID string
	childSessionID  string
	mode            CapabilityMode
	readOnly        bool
	model           string
	status          TaskStatus
	createdAt       time.Time
	startedAt       time.Time
	endedAt         time.Time
	steps           int
	toolCalls       int
	transcript      []TranscriptEntry
	nextEntrySeq    int64
	maxTranscript   int

	hasResult     bool
	resultValue   any
	resultBytes   int
	resultPreview string
	truncated     bool
	taskErr       *TaskError

	cancel         context.CancelFunc
	done           chan struct{}
	doneOnce       sync.Once
	activeReleased atomic.Bool
}

func (t *taskEntry) appendTranscriptLocked(kind, actor, text, status string, durMs int64, scrubber *secrets.SecretScrubber) {
	if scrubber != nil {
		text = scrubber.Redact(text)
	}
	if len(text) > 4096 {
		text = text[:4096] + "… [truncated]"
	}
	t.nextEntrySeq++
	entry := TranscriptEntry{
		Seq:       t.nextEntrySeq,
		Timestamp: time.Now(),
		Kind:      kind,
		Actor:     actor,
		Text:      text,
		Status:    status,
		Duration:  durMs,
	}
	if t.maxTranscript > 0 && len(t.transcript) >= t.maxTranscript {
		if len(t.transcript) == 1 {
			t.transcript[0] = entry
			return
		}
		// Preserve initial start entry at index 0 and drop oldest non-start entry at index 1.
		copy(t.transcript[1:], t.transcript[2:])
		t.transcript[len(t.transcript)-1] = entry
		return
	}
	t.transcript = append(t.transcript, entry)
}

func (t *taskEntry) snapshotLocked() TaskSnapshot {
	var durMs int64
	if !t.startedAt.IsZero() {
		end := t.endedAt
		if end.IsZero() {
			end = time.Now()
		}
		durMs = end.Sub(t.startedAt).Milliseconds()
	}
	var errCopy *TaskError
	if t.taskErr != nil {
		cp := *t.taskErr
		errCopy = &cp
	}
	var dropped int64
	if t.nextEntrySeq > int64(len(t.transcript)) {
		dropped = t.nextEntrySeq - int64(len(t.transcript))
	}
	return TaskSnapshot{
		ID:                t.id,
		Title:             t.title,
		Dispatcher:        t.dispatcher,
		ParentSessionID:   t.parentSessionID,
		ChildSessionID:    t.childSessionID,
		Mode:              t.mode,
		ReadOnly:          t.readOnly,
		Status:            t.status,
		Model:             t.model,
		CreatedAt:         t.createdAt,
		StartedAt:         t.startedAt,
		EndedAt:           t.endedAt,
		DurationMs:        durMs,
		Steps:             t.steps,
		ToolCalls:         t.toolCalls,
		TranscriptCount:   len(t.transcript),
		TranscriptDropped: dropped,
		HasResult:         t.hasResult,
		ResultPreview:     t.resultPreview,
		Error:             errCopy,
	}
}

// Manager coordinates independent subagents for a single GUI or TUI host window.
type Manager struct {
	cfg        ManagerConfig
	budget     Budget
	policy     WritePolicy
	writeGuard *approval.WriteGuard
	approvals  *ApprovalCoordinator

	rootCtx    context.Context
	rootCancel context.CancelFunc

	mu         sync.RWMutex
	tasks      map[string]*taskEntry
	order      []string
	active     int
	closed     bool
	archived   []ArchivedTaskRecord
	nextTaskID atomic.Uint64
	wg         sync.WaitGroup
	closeOnce  sync.Once
}

// NewManager creates an isolated subagent Manager bound to a GUI/TUI window.
func NewManager(cfg ManagerConfig) *Manager {
	budget := cfg.Budget.Normalize()
	policy := cfg.WritePolicy
	if policy == nil {
		policy = ReadOnlyWritePolicy{}
	}
	wg := cfg.WriteGuard
	if wg == nil {
		wg = approval.NewWriteGuard()
	}
	coord := cfg.ApprovalCoordinator
	if coord == nil {
		coord = NewApprovalCoordinator(cfg.OnApprovalEvent)
	}
	if strings.TrimSpace(cfg.Dispatcher) == "" {
		cfg.Dispatcher = "user"
	}
	rootCtx, rootCancel := context.WithCancel(context.Background())
	return &Manager{
		cfg:        cfg,
		budget:     budget,
		policy:     policy,
		writeGuard: wg,
		approvals:  coord,
		rootCtx:    rootCtx,
		rootCancel: rootCancel,
		tasks:      make(map[string]*taskEntry),
	}
}

// WriteGuard returns the host-level file write conflict coordinator used by this Manager.
func (m *Manager) WriteGuard() *approval.WriteGuard {
	if m == nil {
		return nil
	}
	return m.writeGuard
}

// ApprovalCoordinator returns the atomic cross-task approval coordinator.
func (m *Manager) ApprovalCoordinator() *ApprovalCoordinator {
	if m == nil {
		return nil
	}
	return m.approvals
}

// PendingApprovals returns immutable snapshots of currently pending cross-task approvals.
func (m *Manager) PendingApprovals() []TaskApprovalRequest {
	if m == nil || m.approvals == nil {
		return nil
	}
	return m.approvals.Pending()
}

// RevokePendingApprovals atomically revokes all pending cross-task approvals
// (e.g. during human takeover or shutdown) and returns how many were revoked.
func (m *Manager) RevokePendingApprovals(reason string) int {
	if m == nil || m.approvals == nil {
		return 0
	}
	return m.approvals.RevokeAll(reason)
}

// RunningTasks returns immutable snapshots of currently active (non-terminal) subagents.
func (m *Manager) RunningTasks() []TaskSnapshot {
	if m == nil {
		return nil
	}
	var out []TaskSnapshot
	for _, snap := range m.List() {
		if !snap.Archived && !snap.Status.IsTerminal() {
			out = append(out, snap)
		}
	}
	return out
}

func (m *Manager) activeScrubber() *secrets.SecretScrubber {
	if m == nil {
		return nil
	}
	if m.cfg.ScrubberFunc != nil {
		if sc := m.cfg.ScrubberFunc(); sc != nil {
			return sc
		}
	}
	return m.cfg.Scrubber
}

func (m *Manager) releaseTaskSlot(task *taskEntry) {
	if m == nil || task == nil {
		return
	}
	if task.activeReleased.CompareAndSwap(false, true) {
		m.mu.Lock()
		if m.active > 0 {
			m.active--
		}
		m.mu.Unlock()
	}
	task.doneOnce.Do(func() {
		close(task.done)
	})
}

func (m *Manager) currentVMGeneration() int {
	if m != nil && m.cfg.VMGeneration != nil {
		if g := m.cfg.VMGeneration(); g > 0 {
			return g
		}
	}
	return 1
}

// AllowsScopedWrites reports whether this Manager is configured with a
// write-capable policy (such as ScopedWritePolicy) rather than ReadOnlyWritePolicy.
func (m *Manager) AllowsScopedWrites() bool {
	if m == nil || m.policy == nil {
		return false
	}
	if _, ro := m.policy.(ReadOnlyWritePolicy); ro {
		return false
	}
	return m.cfg.ParentHostCaps.HasFSWrite()
}

// Budget returns the normalized effective budget for this Manager.
func (m *Manager) Budget() Budget {
	if m == nil {
		return DefaultBudget()
	}
	return m.budget
}

// Closed reports whether Close has been invoked.
func (m *Manager) Closed() bool {
	if m == nil {
		return true
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.closed
}

// Close cancels all active subagents, revokes pending cross-task approvals,
// tears down independent child VMs, and waits for all worker goroutines to exit cleanly.
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.closeOnce.Do(func() {
		if m.approvals != nil {
			m.approvals.RevokeAll("subagent manager closed")
		}
		m.mu.Lock()
		m.closed = true
		cancels := make([]context.CancelFunc, 0, len(m.tasks))
		for _, task := range m.tasks {
			task.mu.RLock()
			if task.cancel != nil {
				cancels = append(cancels, task.cancel)
			}
			task.mu.RUnlock()
		}
		m.mu.Unlock()

		for _, cancel := range cancels {
			cancel()
		}
		m.rootCancel()
		m.wg.Wait()
	})
	return nil
}

// Spawn validates req, checks nesting/read-only/concurrency/budget policies,
// creates an independent task scope, and launches the subagent in a background
// goroutine with its own Session and VM.
func (m *Manager) Spawn(ctx context.Context, req SpawnRequest) (TaskSnapshot, error) {
	if m == nil {
		return TaskSnapshot{}, newError(CodeManagerClosed, ErrManagerClosed, "", "subagent manager is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if m.cfg.IsSubagent {
		return TaskSnapshot{}, newError(CodeRecursionForbidden, ErrRecursionForbidden, "", "subagent cannot recursively spawn another subagent")
	}
	nesting := DetectNesting(m.cfg.Getenv)
	if (nesting.Nested || m.cfg.NestingDepth > 0) && !m.cfg.AllowNested {
		return TaskSnapshot{}, newError(
			CodeNestingForbidden,
			ErrNestingForbidden,
			"",
			fmt.Sprintf("detected %s=1 (%s=%d); subagent dispatch cannot bypass recursion guard", EnvNested, EnvNestingDepth, max(nesting.Depth, m.cfg.NestingDepth)),
		)
	}

	code := strings.TrimSpace(req.Code)
	prompt := strings.TrimSpace(req.Prompt)
	if code == "" && prompt == "" {
		return TaskSnapshot{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", "spawn requires non-empty code or prompt")
	}
	if code != "" && prompt != "" {
		return TaskSnapshot{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", "spawn accepts either code or prompt, not both")
	}
	if prompt != "" && m.cfg.ModelResolver == nil {
		return TaskSnapshot{}, newError(CodeNoModelConfigured, ErrNoModelConfigured, "", "no LLM model is configured for prompt-based subagent tasks")
	}

	for _, capName := range req.RequestedCaps {
		if isForbiddenCapabilityName(capName) {
			return TaskSnapshot{}, newError(CodeRecursionForbidden, ErrRecursionForbidden, "", fmt.Sprintf("capability %q cannot be granted to a subagent", capName))
		}
	}

	modeReq := req.Mode
	if modeReq == "" {
		modeReq = CapabilityReadOnly
	}
	if modeReq != CapabilityReadOnly && modeReq != CapabilityWrite {
		return TaskSnapshot{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", fmt.Sprintf("invalid mode %q (expected %q or %q)", modeReq, CapabilityReadOnly, CapabilityWrite))
	}

	// Validate and deeply clone explicit inputs (pure JSON only, no secrets/handles).
	scrubber := m.activeScrubber()
	var sanitizedInputs map[string]any
	if len(req.Inputs) > 0 {
		v, _, err := SanitizeTransferValue(req.Inputs, m.budget.MaxInputDepth, m.budget.MaxInputBytes, scrubber, "inputs")
		if err != nil {
			return TaskSnapshot{}, err
		}
		sanitizedInputs, _ = v.(map[string]any)
	}
	if containsRegisteredSecret(code, scrubber) || containsRegisteredSecret(prompt, scrubber) {
		return TaskSnapshot{}, newError(CodeSecretRejected, ErrSecretRejected, "", "task code or prompt contains a registered secret value")
	}

	// Validate requested per-task budgets against hard manager ceilings.
	effTimeout := m.budget.MaxDuration
	if req.Timeout < 0 {
		return TaskSnapshot{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", "timeout must be non-negative")
	}
	if req.Timeout > 0 {
		if req.Timeout > m.budget.MaxDuration {
			return TaskSnapshot{}, newError(CodeEscalationDenied, ErrEscalationDenied, "", fmt.Sprintf("requested timeout %s exceeds max budget %s", req.Timeout, m.budget.MaxDuration))
		}
		effTimeout = req.Timeout
	}

	effMaxSteps := m.budget.MaxSteps
	if req.MaxSteps < 0 {
		return TaskSnapshot{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", "maxSteps must be non-negative")
	}
	if req.MaxSteps > 0 {
		if req.MaxSteps > m.budget.MaxSteps {
			return TaskSnapshot{}, newError(CodeEscalationDenied, ErrEscalationDenied, "", fmt.Sprintf("requested maxSteps %d exceeds max budget %d", req.MaxSteps, m.budget.MaxSteps))
		}
		effMaxSteps = req.MaxSteps
	}

	effMaxToolCalls := m.budget.MaxToolCalls
	if req.MaxToolCalls < 0 {
		return TaskSnapshot{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", "maxToolCalls must be non-negative")
	}
	if req.MaxToolCalls > 0 {
		if req.MaxToolCalls > m.budget.MaxToolCalls {
			return TaskSnapshot{}, newError(CodeEscalationDenied, ErrEscalationDenied, "", fmt.Sprintf("requested maxToolCalls %d exceeds max budget %d", req.MaxToolCalls, m.budget.MaxToolCalls))
		}
		effMaxToolCalls = req.MaxToolCalls
	}

	effMaxResultBytes := m.budget.MaxResultBytes
	if req.MaxResultBytes < 0 {
		return TaskSnapshot{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", "maxResultBytes must be non-negative")
	}
	if req.MaxResultBytes > 0 {
		if req.MaxResultBytes > m.budget.MaxResultBytes {
			return TaskSnapshot{}, newError(CodeEscalationDenied, ErrEscalationDenied, "", fmt.Sprintf("requested maxResultBytes %d exceeds max budget %d", req.MaxResultBytes, m.budget.MaxResultBytes))
		}
		effMaxResultBytes = req.MaxResultBytes
	}

	taskID := fmt.Sprintf("sub-%d", m.nextTaskID.Add(1))
	dispatcher := strings.TrimSpace(req.Dispatcher)
	if dispatcher == "" {
		dispatcher = m.cfg.Dispatcher
	}

	// Evaluate WritePolicy (Phase 1 default rejects any write/mutating request).
	wpDecision, err := m.policy.EvaluateWrite(ctx, WritePolicyRequest{
		TaskID:            taskID,
		ParentSessionID:   m.cfg.ParentSessionID,
		Dispatcher:        dispatcher,
		RequestedMode:     modeReq,
		RequestedCaps:     slices.Clone(req.RequestedCaps),
		WritePaths:        slices.Clone(req.WritePaths),
		IsolatedWorkspace: req.IsolatedWorkspace,
	})
	if err != nil {
		var se *Error
		if errors.As(err, &se) {
			return TaskSnapshot{}, se
		}
		return TaskSnapshot{}, newError(CodeReadOnlyViolation, errors.Join(ErrReadOnlyViolation, err), taskID, err.Error())
	}
	if !wpDecision.Allowed {
		reason := strings.TrimSpace(wpDecision.Reason)
		if reason == "" {
			reason = "write capability denied by host write policy"
		}
		return TaskSnapshot{}, newError(CodeReadOnlyViolation, ErrReadOnlyViolation, taskID, reason)
	}
	readOnly := modeReq == CapabilityReadOnly && len(wpDecision.AllowedWritePaths) == 0 && wpDecision.IsolatedWorkspaceDir == ""
	if !readOnly {
		if m.cfg.ParentApprovalMode == approval.ModeReadOnly {
			return TaskSnapshot{}, newError(CodeEscalationDenied, ErrEscalationDenied, taskID, "parent window approval policy is readonly; write subagents are forbidden")
		}
		modeReq = CapabilityWrite
	}

	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = deriveTaskTitle(code, prompt, taskID)
	}
	if scrubber != nil {
		title = scrubber.Redact(title)
	}

	// Reserve concurrency slot atomically.
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return TaskSnapshot{}, newError(CodeManagerClosed, ErrManagerClosed, "", "subagent manager is closed")
	}
	if m.active >= m.budget.MaxConcurrent {
		m.mu.Unlock()
		return TaskSnapshot{}, newError(
			CodeConcurrencyLimit,
			ErrConcurrencyLimit,
			"",
			fmt.Sprintf("maximum concurrent subagents (%d) already running", m.budget.MaxConcurrent),
		)
	}
	taskCtx, taskCancel := context.WithTimeout(m.rootCtx, effTimeout)
	now := time.Now()
	task := &taskEntry{
		id:              taskID,
		title:           title,
		dispatcher:      dispatcher,
		parentSessionID: m.cfg.ParentSessionID,
		mode:            modeReq,
		readOnly:        readOnly,
		model:           strings.TrimSpace(req.Model),
		status:          StatusRunning,
		createdAt:       now,
		startedAt:       now,
		maxTranscript:   m.budget.MaxTranscriptItems,
		cancel:          taskCancel,
		done:            make(chan struct{}),
	}
	task.appendTranscriptLocked("start", dispatcher, fmt.Sprintf("task %s started (%s)", taskID, modeReq), string(StatusRunning), 0, scrubber)
	snap := task.snapshotLocked()

	m.tasks[taskID] = task
	m.order = append(m.order, taskID)
	m.active++
	m.pruneRetainedLocked()
	m.wg.Add(1)
	m.mu.Unlock()

	m.emitEvent(TaskEvent{Kind: "spawned", Snapshot: snap})

	go m.runTask(taskCtx, task, runParams{
		code:                 code,
		prompt:               prompt,
		model:                strings.TrimSpace(req.Model),
		inputs:               sanitizedInputs,
		readOnly:             readOnly,
		approvalReq:          wpDecision.ApprovalRequired,
		allowedWritePaths:    slices.Clone(wpDecision.AllowedWritePaths),
		isolatedWorkspaceDir: wpDecision.IsolatedWorkspaceDir,
		timeout:              effTimeout,
		maxSteps:             effMaxSteps,
		maxToolCalls:         effMaxToolCalls,
		maxResultBytes:       effMaxResultBytes,
	})

	return snap, nil
}

type runParams struct {
	code                 string
	prompt               string
	model                string
	inputs               map[string]any
	readOnly             bool
	approvalReq          bool
	allowedWritePaths    []string
	isolatedWorkspaceDir string
	timeout              time.Duration
	maxSteps             int
	maxToolCalls         int
	maxResultBytes       int
}

func (m *Manager) runTask(ctx context.Context, task *taskEntry, p runParams) {
	defer func() {
		if m.approvals != nil {
			m.approvals.RevokeTask(task.id, "task ended")
		}
		if m.writeGuard != nil {
			m.writeGuard.ForgetOwner(task.id)
		}
		task.mu.Lock()
		if task.cancel != nil {
			task.cancel()
		}
		task.mu.Unlock()

		m.releaseTaskSlot(task)
		m.wg.Done()
	}()

	childApproval := m.buildChildApprovalEngine(task, p.readOnly, p.approvalReq, p.allowedWritePaths, p.isolatedWorkspaceDir)
	childCaps := ClampHostCapsForSubagent(m.cfg.ParentHostCaps, !p.readOnly)
	childEnv := ChildNestingEnv(m.cfg.BaseEnv, max(m.cfg.NestingDepth, DetectNesting(m.cfg.Getenv).Depth))

	onLog := func(entry mode.LogEntry) {
		task.mu.Lock()
		task.appendTranscriptLocked("log", "console", fmt.Sprintf("[%s] %s", entry.Level, entry.Message), "", 0, m.activeScrubber())
		task.mu.Unlock()
	}

	childParams := ChildSessionParams{
		TaskID:               task.id,
		Title:                task.title,
		ReadOnly:             p.readOnly,
		HostCaps:             childCaps,
		Approval:             childApproval,
		WriteGuard:           m.writeGuard,
		AllowedWritePaths:    slices.Clone(p.allowedWritePaths),
		IsolatedWorkspaceDir: p.isolatedWorkspaceDir,
		Env:                  childEnv,
		MaxResultBytes:       p.maxResultBytes,
		MaxLogBytes:          m.budget.MaxLogBytes,
		MaxInputBytes:        m.budget.MaxInputBytes,
		MaxInputDepth:        m.budget.MaxInputDepth,
		OnLog:                onLog,
	}

	if !p.readOnly && strings.TrimSpace(p.isolatedWorkspaceDir) != "" {
		if mkErr := os.MkdirAll(p.isolatedWorkspaceDir, 0o700); mkErr != nil {
			m.finishTaskWithError(ctx, task, mkErr)
			return
		}
	}

	sess, cleanup, err := m.openChildSession(ctx, childParams)
	if err != nil {
		m.finishTaskWithError(ctx, task, err)
		return
	}
	defer func() {
		_ = sess.Close()
		if cleanup != nil {
			_ = cleanup()
		}
	}()

	task.mu.Lock()
	task.childSessionID = sess.ID()
	task.mu.Unlock()

	// Ensure context cancellation immediately interrupts any unresponsive child VM.
	stopWatch := context.AfterFunc(ctx, func() {
		sess.InterruptAll()
	})
	defer stopWatch()

	if p.code != "" {
		m.executeCodeTask(ctx, task, sess, p)
		return
	}
	m.executePromptTask(ctx, task, sess, p)
}

func (m *Manager) buildChildApprovalEngine(task *taskEntry, readOnly, approvalRequired bool, allowedWritePaths []string, isolatedWorkspaceDir string) *approval.Engine {
	parentMode := m.cfg.ParentApprovalMode
	eng := &approval.Engine{
		Mode:     approval.ModeReadOnly,
		Redactor: m.cfg.Scrubber,
	}
	if readOnly && parentMode != approval.ModeAll {
		return eng
	}
	if readOnly {
		// Parent requires ModeAll (approve every host action including reads):
		// never weaken parent's approval strictness, while still blocking any
		// mutating action in a read-only subagent.
		eng.Mode = approval.ModeAll
	} else {
		switch parentMode {
		case approval.ModeReadOnly:
			eng.Mode = approval.ModeReadOnly
			return eng
		case approval.ModeAll:
			eng.Mode = approval.ModeAll
		default:
			eng.Mode = approval.ModeMutating
		}
	}
	if m.cfg.ApprovalBridge == nil {
		// Fail closed explicitly when no host approval channel is connected
		// (NEVER auto-approve writes or ModeAll actions!).
		eng.Decider = approval.DeciderFunc(func(_ context.Context, act approval.Action) (approval.Reply, error) {
			return approval.Reply{
				Decision: approval.DenyOnce,
				Reason:   ErrNoApprovalChannel.Error(),
			}, newError(CodeNoApprovalChannel, errors.Join(ErrNoApprovalChannel, approval.ErrNoChannel), task.id, fmt.Sprintf("cannot approve %s on %q: no host approval channel connected", act.Kind, act.Target))
		})
		return eng
	}
	_ = approvalRequired // Defense in depth: subagent writes always pass through host approval & binding verification.

	bridge := m.cfg.ApprovalBridge
	taskID := task.id
	taskTitle := task.title
	parentSessID := m.cfg.ParentSessionID
	dispatcher := task.dispatcher
	normAllowed := normalizeAllowedScope(allowedWritePaths)
	baseWorkDir := strings.TrimSpace(isolatedWorkspaceDir)
	if baseWorkDir == "" {
		baseWorkDir = strings.TrimSpace(m.cfg.WorkDir)
	}
	impactScope := formatSubagentImpactScope(normAllowed, isolatedWorkspaceDir)
	if readOnly {
		impactScope = "read-only (parent --approval all)"
	}

	eng.Decider = approval.DeciderFunc(func(ctx context.Context, act approval.Action) (approval.Reply, error) {
		if readOnly && act.Mutating {
			msg := fmt.Sprintf("mutating action %s on %q is forbidden in read-only subagent", act.Kind, act.Target)
			return approval.Reply{Decision: approval.DenyOnce, Reason: msg}, newError(CodeReadOnlyViolation, errors.Join(ErrReadOnlyViolation, approval.ErrDenied), taskID, msg)
		}
		// Reject late tool calls after manager close, cancel, or task termination.
		if m.Closed() || ctx.Err() != nil {
			return approval.Reply{Decision: approval.DenyOnce, Reason: "task canceled"}, newError(CodeApprovalRevoked, errors.Join(ErrApprovalRevoked, approval.ErrApprovalRevoked), taskID, "late tool call rejected after cancellation")
		}
		task.mu.RLock()
		st := task.status
		task.mu.RUnlock()
		if st.IsTerminal() {
			return approval.Reply{Decision: approval.DenyOnce, Reason: "task already finished"}, newError(CodeApprovalRevoked, errors.Join(ErrApprovalRevoked, approval.ErrApprovalRevoked), taskID, fmt.Sprintf("late tool call rejected: task %s is already %s", taskID, st))
		}

		// Resolve ALL canonical target paths & enforce allowed write scope BEFORE prompting.
		// For mutating actions (including multi-path actions like rename), EVERY affected
		// canonical path must be present and inside normAllowed (#463).
		var allPaths []string
		addPath := func(raw string) {
			p := strings.TrimSpace(raw)
			if p == "" {
				return
			}
			p = filepath.Clean(p)
			if !slices.Contains(allPaths, p) {
				allPaths = append(allPaths, p)
			}
		}
		addPath(act.ResolvedPath)
		for _, extra := range act.ResolvedPaths {
			addPath(extra)
		}
		resolvedPath := ""
		if len(allPaths) > 0 {
			resolvedPath = allPaths[0]
		}
		if act.Mutating {
			if len(allPaths) == 0 {
				msg := fmt.Sprintf("mutating action %s on %q is missing canonical ResolvedPath", act.Kind, act.Target)
				return approval.Reply{Decision: approval.DenyOnce, Reason: msg}, newError(CodeEscalationDenied, errors.Join(ErrEscalationDenied, approval.ErrDenied), taskID, msg)
			}
			if len(normAllowed) > 0 {
				for _, cp := range allPaths {
					if !IsPathWithinAllowedScope(cp, normAllowed) {
						msg := fmt.Sprintf("target %q is outside subagent allowed write scope", act.Target)
						return approval.Reply{Decision: approval.DenyOnce, Reason: msg}, newError(CodeEscalationDenied, errors.Join(ErrEscalationDenied, approval.ErrDenied), taskID, msg)
					}
				}
			}
		} else if resolvedPath == "" && strings.TrimSpace(act.Target) != "" {
			if filepath.IsAbs(act.Target) {
				resolvedPath = filepath.Clean(act.Target)
			} else if baseWorkDir != "" {
				resolvedPath = filepath.Clean(filepath.Join(baseWorkDir, act.Target))
			} else {
				resolvedPath = canonicalScopePath(act.Target)
			}
		}

		// Capture immutable FilePrecondition on disk for EVERY affected path BEFORE prompting.
		var precond *FilePrecondition
		var preconds []FilePrecondition
		precondDigest := ""
		if len(allPaths) > 0 && act.Mutating {
			var digests []string
			for _, cp := range allPaths {
				captured, pErr := CaptureFilePrecondition(cp, normAllowed)
				if pErr != nil {
					return approval.Reply{Decision: approval.DenyOnce, Reason: pErr.Error()}, newError(CodeStaleApproval, errors.Join(ErrStaleApproval, pErr), taskID, fmt.Sprintf("failed to capture file precondition: %v", pErr))
				}
				preconds = append(preconds, captured)
				digests = append(digests, captured.Digest())
			}
			first := preconds[0]
			precond = &first
			precondDigest = strings.Join(digests, "|")
		}

		vmGen := m.currentVMGeneration()
		argsHash := strings.TrimSpace(act.ArgsHash)
		if argsHash == "" {
			argsHash = approval.CanonicalArgsHash(act.Kind, act.Target, act.Detail, precondDigest)
		}
		// Always allocate a coordinator-owned globally unique RequestID per
		// (taskID, seq) rather than trusting child-local engine IDs like "act_1" (#463).
		reqID := m.approvals.NextRequestID(taskID)

		enrichedAct := act
		enrichedAct.RequestID = reqID
		enrichedAct.TaskID = taskID
		enrichedAct.TaskTitle = taskTitle
		enrichedAct.Dispatcher = dispatcher
		enrichedAct.ImpactScope = impactScope
		enrichedAct.VMGeneration = vmGen
		enrichedAct.ArgsHash = argsHash
		enrichedAct.Precondition = precondDigest
		enrichedAct.ResolvedPath = resolvedPath

		req := TaskApprovalRequest{
			RequestID:        reqID,
			TaskID:           taskID,
			TaskTitle:        taskTitle,
			ParentSessionID:  parentSessID,
			Dispatcher:       dispatcher,
			VMGeneration:     vmGen,
			Action:           enrichedAct,
			TargetPath:       act.Target,
			ResolvedPath:     resolvedPath,
			ImpactScope:      impactScope,
			ArgsHash:         argsHash,
			Precondition:     precondDigest,
			AllowedScope:     slices.Clone(normAllowed),
			FilePrecondition: precond,
		}
		binding := ApprovalBinding{
			TaskID:             taskID,
			TaskTitle:          taskTitle,
			RequestID:          reqID,
			ParentSessionID:    parentSessID,
			Dispatcher:         dispatcher,
			VMGeneration:       vmGen,
			ActionKind:         act.Kind,
			TargetPath:         act.Target,
			ResolvedPath:       resolvedPath,
			ImpactScope:        impactScope,
			ArgsHash:           argsHash,
			PreconditionDigest: precondDigest,
			AllowedScope:       slices.Clone(normAllowed),
		}

		ticket := m.approvals.Open(req, binding)
		task.mu.Lock()
		task.appendTranscriptLocked("approval", dispatcher, fmt.Sprintf("request %s: %s -> %s (%s)", reqID, act.Kind, act.Target, impactScope), "pending", 0, m.cfg.Scrubber)
		task.mu.Unlock()

		// Bridge runs under a child context canceled immediately if ticket is revoked.
		callCtx, cancelCall := context.WithCancel(ctx)
		defer cancelCall()
		go func() {
			select {
			case <-ticket.Done():
				cancelCall()
			case <-callCtx.Done():
			}
		}()

		var bridgeErr error
		var bridgeErrMu sync.Mutex
		go func() {
			rep, err := bridge.DecideTaskAction(callCtx, req)
			if err != nil {
				bridgeErrMu.Lock()
				bridgeErr = err
				bridgeErrMu.Unlock()
				ticket.Revoke(err.Error())
				return
			}
			_, _ = ticket.Resolve(rep, &binding)
		}()

		finalState, reply, waitErr := ticket.Wait(ctx)
		if waitErr != nil {
			bridgeErrMu.Lock()
			bErr := bridgeErr
			bridgeErrMu.Unlock()
			if errors.Is(waitErr, ErrApprovalRevoked) || errors.Is(waitErr, ErrStaleApproval) {
				task.mu.Lock()
				task.appendTranscriptLocked("approval", "host", fmt.Sprintf("request %s %s: %s", reqID, finalState, waitErr.Error()), string(finalState), 0, m.cfg.Scrubber)
				task.mu.Unlock()
				return approval.Reply{Decision: approval.DenyOnce, Reason: waitErr.Error()}, waitErr
			}
			if bErr != nil {
				return approval.Reply{Decision: approval.DenyOnce, Reason: bErr.Error()}, bErr
			}
			return approval.Reply{Decision: approval.DenyOnce, Reason: waitErr.Error()}, waitErr
		}

		if finalState != ApprovalApproved || reply.Decision != approval.AllowOnce {
			task.mu.Lock()
			task.appendTranscriptLocked("approval", "host", fmt.Sprintf("request %s denied: %s", reqID, reply.Reason), string(finalState), 0, m.cfg.Scrubber)
			task.mu.Unlock()
			return reply, nil
		}

		// Post-approval strict re-verification: reject stale/revoked approvals BEFORE executing!
		if m.Closed() || ctx.Err() != nil {
			reason := "approval invalidated by cancellation"
			ticket.MarkStale(reason)
			return approval.Reply{Decision: approval.DenyOnce, Reason: reason}, newError(CodeApprovalRevoked, errors.Join(ErrApprovalRevoked, approval.ErrApprovalRevoked), taskID, reason)
		}
		task.mu.RLock()
		curStatus := task.status
		task.mu.RUnlock()
		if curStatus.IsTerminal() {
			reason := fmt.Sprintf("approval invalidated: task %s is already %s", taskID, curStatus)
			ticket.MarkStale(reason)
			return approval.Reply{Decision: approval.DenyOnce, Reason: reason}, newError(CodeApprovalRevoked, errors.Join(ErrApprovalRevoked, approval.ErrApprovalRevoked), taskID, reason)
		}
		if curGen := m.currentVMGeneration(); curGen != vmGen {
			reason := fmt.Sprintf("stale approval: parent VM generation changed (%d -> %d)", vmGen, curGen)
			ticket.MarkStale(reason)
			return approval.Reply{Decision: approval.DenyOnce, Reason: reason}, newError(CodeStaleApproval, errors.Join(ErrStaleApproval, approval.ErrStaleApproval), taskID, reason)
		}
		for i := range preconds {
			pc := &preconds[i]
			if vErr := pc.Verify(allPaths[i], normAllowed); vErr != nil {
				ticket.MarkStale(vErr.Error())
				task.mu.Lock()
				task.appendTranscriptLocked("approval", "host", fmt.Sprintf("request %s rejected stale: %s", reqID, vErr.Error()), string(ApprovalRejectedStale), 0, m.activeScrubber())
				task.mu.Unlock()
				return approval.Reply{Decision: approval.DenyOnce, Reason: vErr.Error()}, vErr
			}
			// Also check host-level WriteGuard for concurrent writers or newer committed versions
			// and atomically record the approved version as this task's read baseline so any
			// concurrent write committing before BeginWrite triggers *WriteConflictError (#463).
			if m.writeGuard != nil && act.Mutating {
				if cErr := m.writeGuard.RecordApprovedBaseline(taskID, pc.CanonicalPath, act.Target, pc.VersionToken); cErr != nil {
					ticket.MarkStale(cErr.Error())
					task.mu.Lock()
					task.appendTranscriptLocked("approval", "host", fmt.Sprintf("request %s write conflict: %s", reqID, cErr.Error()), "conflict", 0, m.activeScrubber())
					task.mu.Unlock()
					return approval.Reply{Decision: approval.DenyOnce, Reason: cErr.Error()}, newError(CodeWriteConflict, errors.Join(ErrWriteConflict, cErr), taskID, cErr.Error())
				}
			}
		}

		task.mu.Lock()
		task.appendTranscriptLocked("approval", "host", fmt.Sprintf("request %s approved once", reqID), string(ApprovalApproved), 0, m.cfg.Scrubber)
		task.mu.Unlock()
		return reply, nil
	})
	return eng
}

func formatSubagentImpactScope(allowed []string, isolatedDir string) string {
	if strings.TrimSpace(isolatedDir) != "" {
		return "isolated workspace (" + filepath.Base(isolatedDir) + ")"
	}
	if len(allowed) == 0 {
		return "workspace write"
	}
	names := make([]string, 0, min(len(allowed), 3))
	for i := 0; i < len(allowed) && i < 3; i++ {
		names = append(names, filepath.Base(allowed[i]))
	}
	if len(allowed) > 3 {
		return fmt.Sprintf("scoped paths [%s +%d more]", strings.Join(names, ", "), len(allowed)-3)
	}
	return fmt.Sprintf("scoped paths [%s]", strings.Join(names, ", "))
}

func (m *Manager) openChildSession(ctx context.Context, params ChildSessionParams) (*mode.Session, func() error, error) {
	if m.cfg.ChildSessionFactory != nil {
		return m.cfg.ChildSessionFactory(ctx, params)
	}
	opts := mode.Options{
		Modules:        DenySubagentRegistry(m.cfg.ChildModules),
		MaxResultBytes: params.MaxResultBytes,
		MaxLogBytes:    params.MaxLogBytes,
		InputLimits: mode.InputLimits{
			MaxDepth: params.MaxInputDepth,
			MaxBytes: params.MaxInputBytes,
		},
		OnConsole: func(ev mode.ConsoleEvent) {
			if params.OnLog != nil {
				params.OnLog(ev.Entry)
			}
		},
		WithHostContext: func(hCtx context.Context) context.Context {
			if params.Approval != nil {
				hCtx = approval.WithEngine(hCtx, params.Approval)
			}
			if params.WriteGuard != nil {
				hCtx = approval.WithWriteGuard(hCtx, params.WriteGuard, params.TaskID)
			}
			return hCtx
		},
	}
	if m.cfg.Scrubber != nil || m.cfg.ScrubberFunc != nil {
		opts.Redact = func(s string) string {
			if sc := m.activeScrubber(); sc != nil {
				return sc.Redact(s)
			}
			return s
		}
	}
	sess, err := mode.New(opts)
	if err != nil {
		return nil, nil, err
	}
	return sess, nil, nil
}

func (m *Manager) executeCodeTask(ctx context.Context, task *taskEntry, sess *mode.Session, p runParams) {
	task.mu.Lock()
	task.steps = 1
	task.toolCalls = 1
	task.appendTranscriptLocked("code", task.dispatcher, p.code, "running", 0, m.cfg.Scrubber)
	task.mu.Unlock()

	start := time.Now()
	res, err := sess.Submit(ctx, mode.Request{
		Code:    p.code,
		Inputs:  maps.Clone(p.inputs),
		Timeout: p.timeout,
	})
	durMs := time.Since(start).Milliseconds()

	if err != nil || res.Status != mode.StatusCompleted {
		m.finishFromModeFailure(ctx, task, res, err, durMs)
		return
	}

	if res.HasResult && !res.IsUndefined {
		sanitized, sizeBytes, sErr := SanitizeTransferValue(res.Value, m.budget.MaxResultDepth, p.maxResultBytes, m.activeScrubber(), "result")
		if sErr != nil {
			m.finishTaskWithError(ctx, task, sErr)
			return
		}
		m.finishTaskSuccess(task, true, sanitized, sizeBytes, res.Truncated || res.Preview, durMs)
		return
	}
	m.finishTaskSuccess(task, false, nil, 0, false, durMs)
}

func (m *Manager) executePromptTask(ctx context.Context, task *taskEntry, sess *mode.Session, p runParams) {
	client, resolvedModel, sysPrompt, err := m.cfg.ModelResolver(p.model)
	if err != nil || client == nil {
		if err == nil {
			err = ErrNoModelConfigured
		}
		m.finishTaskWithError(ctx, task, newError(CodeNoModelConfigured, err, task.id, err.Error()))
		return
	}

	task.mu.Lock()
	task.model = resolvedModel
	task.appendTranscriptLocked("prompt", task.dispatcher, p.prompt, "running", 0, m.cfg.Scrubber)
	task.mu.Unlock()

	// Seed explicit serializable inputs into the child VM as a frozen `task_inputs` global
	// if provided, without polluting anything in the parent VM.
	if len(p.inputs) > 0 {
		if _, seedErr := sess.Submit(ctx, mode.Request{
			Code:    "globalThis.task_inputs = Object.freeze(inputs);",
			Inputs:  maps.Clone(p.inputs),
			Timeout: min(5*time.Second, p.timeout),
		}); seedErr != nil {
			m.finishTaskWithError(ctx, task, seedErr)
			return
		}
	}

	runner := agent.NewSessionRunner(sess)
	if m.cfg.Scrubber != nil {
		runner.SetReceiptRedactor(m.cfg.Scrubber)
	}

	loop, err := agent.NewLoop(agent.Config{
		Client:      client,
		Runner:      runner,
		ToolName:    agent.DefaultToolName, // Strictly single `run_code` tool!
		Model:       resolvedModel,
		System:      sysPrompt,
		ToolTimeout: min(m.budget.ToolTimeout, p.timeout),
		Budget: agent.Budget{
			MaxSteps:     p.maxSteps,
			MaxToolCalls: p.maxToolCalls,
			MaxDuration:  p.timeout,
		},
	})
	if err != nil {
		m.finishTaskWithError(ctx, task, err)
		return
	}

	start := time.Now()
	turnRes, runErr := loop.RunTurn(ctx, agent.TurnInput{UserMessage: p.prompt}, func(ev agent.Event) error {
		task.mu.Lock()
		defer task.mu.Unlock()
		switch ev.Type {
		case agent.EventToolCallStart:
			if ev.ToolCall != nil {
				task.toolCalls++
				task.appendTranscriptLocked("code", "subagent", ev.ToolCall.Code, "running", 0, m.cfg.Scrubber)
			}
		case agent.EventToolCallResult:
			if ev.ToolResult != nil {
				var txt string
				if ev.ToolResult.Error != nil {
					txt = ev.ToolResult.Error.Message
				} else if s, ok := ev.ToolResult.Result.(string); ok {
					txt = s
				} else {
					txt = formatResultPreview(ev.ToolResult.Result, m.cfg.Scrubber)
				}
				task.appendTranscriptLocked("result", "subagent", txt, ev.ToolResult.Status, 0, m.cfg.Scrubber)
			}
		case agent.EventTurnEnd:
			if ev.TurnEnd != nil {
				task.steps = ev.TurnEnd.Steps
				task.toolCalls = ev.TurnEnd.ToolCalls
			}
		}
		return nil
	})
	durMs := time.Since(start).Milliseconds()

	task.mu.Lock()
	if turnRes.Steps > task.steps {
		task.steps = turnRes.Steps
	}
	if turnRes.ToolCalls > task.toolCalls {
		task.toolCalls = turnRes.ToolCalls
	}
	if strings.TrimSpace(turnRes.FinalText) != "" {
		task.appendTranscriptLocked("assistant", "subagent", turnRes.FinalText, string(turnRes.StopReason), durMs, m.cfg.Scrubber)
	}
	task.mu.Unlock()

	if runErr != nil || (turnRes.StopReason != agent.StopCompleted && turnRes.StopReason != "") {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			m.finishTaskTerminal(task, StatusTimeout, CodeTaskTimeout, "subagent exceeded duration budget", durMs)
			return
		}
		if errors.Is(ctx.Err(), context.Canceled) || turnRes.StopReason == agent.StopCanceled {
			m.finishTaskTerminal(task, StatusCanceled, CodeTaskCanceled, "subagent canceled", durMs)
			return
		}
		if turnRes.StopReason == agent.StopBudgetExhausted || turnRes.StopReason == agent.StopMaxTurns {
			msg := turnRes.Error
			if msg == "" {
				msg = fmt.Sprintf("subagent exceeded budget (%s)", turnRes.StopReason)
			}
			m.finishTaskTerminal(task, StatusFailed, CodeBudgetExceeded, msg, durMs)
			return
		}
		msg := turnRes.Error
		if msg == "" && runErr != nil {
			msg = runErr.Error()
		}
		if msg == "" {
			msg = fmt.Sprintf("subagent stopped with reason %s", turnRes.StopReason)
		}
		m.finishTaskTerminal(task, StatusFailed, CodeTaskFailed, msg, durMs)
		return
	}

	payload := map[string]any{
		"text":       turnRes.FinalText,
		"model":      resolvedModel,
		"steps":      turnRes.Steps,
		"tool_calls": turnRes.ToolCalls,
	}
	sanitized, sizeBytes, sErr := SanitizeTransferValue(payload, m.budget.MaxResultDepth, p.maxResultBytes, m.activeScrubber(), "result")
	if sErr != nil {
		m.finishTaskWithError(ctx, task, sErr)
		return
	}
	m.finishTaskSuccess(task, true, sanitized, sizeBytes, false, durMs)
}

func (m *Manager) finishFromModeFailure(ctx context.Context, task *taskEntry, res mode.Result, err error, durMs int64) {
	switch {
	case res.Status == mode.StatusTimeout || errors.Is(err, mode.ErrTimeout) || errors.Is(ctx.Err(), context.DeadlineExceeded):
		msg := "subagent execution timed out"
		if res.Error != nil && res.Error.Message != "" {
			msg = res.Error.Message
		}
		m.finishTaskTerminal(task, StatusTimeout, CodeTaskTimeout, msg, durMs)
	case res.Status == mode.StatusCanceled || res.Status == mode.StatusInterrupted || errors.Is(err, mode.ErrCanceled) || errors.Is(err, mode.ErrInterrupted) || errors.Is(ctx.Err(), context.Canceled):
		m.finishTaskTerminal(task, StatusCanceled, CodeTaskCanceled, "subagent canceled", durMs)
	default:
		msg := "subagent execution failed"
		if res.Error != nil && res.Error.Message != "" {
			msg = res.Error.Message
		} else if err != nil {
			msg = err.Error()
		}
		m.finishTaskTerminal(task, StatusFailed, CodeTaskFailed, msg, durMs)
	}
}

func (m *Manager) finishTaskWithError(ctx context.Context, task *taskEntry, err error) {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		m.finishTaskTerminal(task, StatusTimeout, CodeTaskTimeout, err.Error(), 0)
		return
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		m.finishTaskTerminal(task, StatusCanceled, CodeTaskCanceled, "subagent canceled", 0)
		return
	}
	code := CodeTaskFailed
	var se *Error
	if errors.As(err, &se) && se.Code != "" {
		code = se.Code
	}
	m.finishTaskTerminal(task, StatusFailed, code, err.Error(), 0)
}

func (m *Manager) finishTaskSuccess(task *taskEntry, hasResult bool, val any, sizeBytes int, truncated bool, durMs int64) {
	sc := m.activeScrubber()
	preview := formatResultPreview(val, sc)
	task.mu.Lock()
	if task.status.IsTerminal() {
		task.mu.Unlock()
		return
	}
	task.status = StatusCompleted
	task.endedAt = time.Now()
	task.hasResult = hasResult
	task.resultValue = val
	task.resultBytes = sizeBytes
	task.resultPreview = preview
	task.truncated = truncated
	task.appendTranscriptLocked("end", "subagent", preview, string(StatusCompleted), durMs, sc)
	snap := task.snapshotLocked()
	task.mu.Unlock()

	m.emitEvent(TaskEvent{Kind: "completed", Snapshot: snap})
}

func (m *Manager) finishTaskTerminal(task *taskEntry, st TaskStatus, code ErrorCode, msg string, durMs int64) {
	sc := m.activeScrubber()
	if sc != nil {
		msg = sc.Redact(msg)
	}
	task.mu.Lock()
	if task.status.IsTerminal() {
		task.mu.Unlock()
		return
	}
	task.status = st
	task.endedAt = time.Now()
	task.taskErr = &TaskError{Code: code, Message: msg}
	kind := "error"
	evKind := "failed"
	switch st {
	case StatusCanceled:
		kind = "cancel"
		evKind = "canceled"
	case StatusTimeout:
		evKind = "timeout"
	}
	task.appendTranscriptLocked(kind, "subagent", msg, string(st), durMs, sc)
	snap := task.snapshotLocked()
	task.mu.Unlock()

	m.emitEvent(TaskEvent{Kind: evKind, Snapshot: snap})
}

// List returns immutable snapshots of all tracked tasks (newest first or
// creation order) plus any read-only archived tasks.
func (m *Manager) List() []TaskSnapshot {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	order := slices.Clone(m.order)
	tasks := make([]*taskEntry, 0, len(order))
	for _, id := range order {
		if t, ok := m.tasks[id]; ok {
			tasks = append(tasks, t)
		}
	}
	archived := slices.Clone(m.archived)
	m.mu.RUnlock()

	out := make([]TaskSnapshot, 0, len(tasks)+len(archived))
	for _, t := range tasks {
		t.mu.RLock()
		out = append(out, t.snapshotLocked())
		t.mu.RUnlock()
	}
	for _, ar := range archived {
		cp := ar.Snapshot
		cp.Archived = true
		out = append(out, cp)
	}
	return out
}

// Status returns the current immutable snapshot for task id.
func (m *Manager) Status(id string) (TaskSnapshot, error) {
	if m == nil {
		return TaskSnapshot{}, newError(CodeManagerClosed, ErrManagerClosed, id, "subagent manager is nil")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return TaskSnapshot{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", "task id is required")
	}
	if t, ok := m.lookupTask(id); ok {
		t.mu.RLock()
		snap := t.snapshotLocked()
		t.mu.RUnlock()
		return snap, nil
	}
	if ar, ok := m.lookupArchived(id); ok {
		cp := ar.Snapshot
		cp.Archived = true
		return cp, nil
	}
	return TaskSnapshot{}, newError(CodeTaskNotFound, ErrTaskNotFound, id, fmt.Sprintf("unknown subagent task %q", id))
}

// Transcript returns a bounded slice of independent transcript entries for id.
func (m *Manager) Transcript(id string, offset, limit int) (entries []TranscriptEntry, total int, snap TaskSnapshot, err error) {
	if m == nil {
		return nil, 0, TaskSnapshot{}, newError(CodeManagerClosed, ErrManagerClosed, id, "subagent manager is nil")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, 0, TaskSnapshot{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", "task id is required")
	}
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 || limit > m.budget.MaxTranscriptItems {
		limit = m.budget.MaxTranscriptItems
	}

	var all []TranscriptEntry
	var trueTotal int
	if t, ok := m.lookupTask(id); ok {
		t.mu.RLock()
		snap = t.snapshotLocked()
		all = slices.Clone(t.transcript)
		trueTotal = int(max(int64(len(all)), t.nextEntrySeq))
		t.mu.RUnlock()
	} else if ar, ok := m.lookupArchived(id); ok {
		snap = ar.Snapshot
		snap.Archived = true
		all = slices.Clone(ar.Transcript)
		trueTotal = len(all)
		if ar.Snapshot.TranscriptDropped > 0 {
			trueTotal = len(all) + int(ar.Snapshot.TranscriptDropped)
		}
	} else {
		return nil, 0, TaskSnapshot{}, newError(CodeTaskNotFound, ErrTaskNotFound, id, fmt.Sprintf("unknown subagent task %q", id))
	}

	total = trueTotal
	if offset >= len(all) {
		return []TranscriptEntry{}, total, snap, nil
	}
	end := min(len(all), offset+limit)
	return all[offset:end], total, snap, nil
}

// Open notifies the host UI (GUI/TUI) to reveal task id's sub-window transcript
// view and returns its current snapshot.
func (m *Manager) Open(id string) (TaskSnapshot, bool, error) {
	snap, err := m.Status(id)
	if err != nil {
		return TaskSnapshot{}, false, err
	}
	opened := false
	if m.cfg.OnOpenTask != nil {
		m.cfg.OnOpenTask(snap)
		opened = true
	}
	m.emitEvent(TaskEvent{Kind: "opened", Snapshot: snap})
	return snap, opened, nil
}

// Wait blocks until task id reaches a terminal state, timeout expires, or ctx
// cancels. It returns the bounded, explicit TaskResult without mutating any
// parent VM variable outside the calling turn's return value.
func (m *Manager) Wait(ctx context.Context, id string, timeout time.Duration) (TaskResult, error) {
	if m == nil {
		return TaskResult{}, newError(CodeManagerClosed, ErrManagerClosed, id, "subagent manager is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return TaskResult{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", "task id is required")
	}
	t, ok := m.lookupTask(id)
	if !ok {
		if ar, okAr := m.lookupArchived(id); okAr {
			return m.archivedTaskResult(ar), nil
		}
		return TaskResult{}, newError(CodeTaskNotFound, ErrTaskNotFound, id, fmt.Sprintf("unknown subagent task %q", id))
	}

	var timerCh <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		timerCh = timer.C
	}

	select {
	case <-t.done:
		return m.buildTaskResult(t)
	case <-timerCh:
		return TaskResult{}, newError(CodeWaitTimeout, ErrWaitTimeout, id, fmt.Sprintf("wait timed out after %s while task %q is still running", timeout, id))
	case <-ctx.Done():
		return TaskResult{}, ctx.Err()
	}
}

// Result explicitly retrieves the bounded terminal result of task id without
// blocking. If the task is still running, returns ErrTaskNotReady.
func (m *Manager) Result(id string) (TaskResult, error) {
	if m == nil {
		return TaskResult{}, newError(CodeManagerClosed, ErrManagerClosed, id, "subagent manager is nil")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return TaskResult{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", "task id is required")
	}
	t, ok := m.lookupTask(id)
	if !ok {
		if ar, okAr := m.lookupArchived(id); okAr {
			return m.archivedTaskResult(ar), nil
		}
		return TaskResult{}, newError(CodeTaskNotFound, ErrTaskNotFound, id, fmt.Sprintf("unknown subagent task %q", id))
	}
	t.mu.RLock()
	st := t.status
	t.mu.RUnlock()
	if !st.IsTerminal() {
		return TaskResult{}, newError(CodeTaskNotReady, ErrTaskNotReady, id, fmt.Sprintf("task %q is still %s; await subagent.wait(%q) first", id, st, id))
	}
	return m.buildTaskResult(t)
}

func (m *Manager) archivedTaskResult(ar ArchivedTaskRecord) TaskResult {
	var val any
	hasRes := ar.HasResult
	if hasRes && ar.ResultValue != nil {
		if cloned, _, err := SanitizeTransferValue(ar.ResultValue, m.budget.MaxResultDepth, m.budget.MaxResultBytes, m.activeScrubber(), "result"); err == nil {
			val = cloned
		} else {
			hasRes = false
		}
	}
	return TaskResult{
		ID:         ar.Snapshot.ID,
		Title:      ar.Snapshot.Title,
		Status:     ar.Snapshot.Status,
		OK:         ar.Snapshot.Status == StatusCompleted,
		ReadOnly:   ar.Snapshot.ReadOnly,
		HasResult:  hasRes,
		Value:      val,
		Error:      ar.Snapshot.Error,
		DurationMs: ar.Snapshot.DurationMs,
		Steps:      ar.Snapshot.Steps,
		ToolCalls:  ar.Snapshot.ToolCalls,
	}
}

func (m *Manager) buildTaskResult(t *taskEntry) (TaskResult, error) {
	t.mu.RLock()
	snap := t.snapshotLocked()
	hasResult := t.hasResult
	rawVal := t.resultValue
	valBytes := t.resultBytes
	truncated := t.truncated
	t.mu.RUnlock()

	var clonedVal any
	if hasResult && rawVal != nil {
		c, _, err := SanitizeTransferValue(rawVal, m.budget.MaxResultDepth, m.budget.MaxResultBytes, m.activeScrubber(), "result")
		if err != nil {
			return TaskResult{}, err
		}
		clonedVal = c
	}

	return TaskResult{
		ID:         snap.ID,
		Title:      snap.Title,
		Status:     snap.Status,
		OK:         snap.Status == StatusCompleted,
		ReadOnly:   snap.ReadOnly,
		HasResult:  hasResult,
		Value:      clonedVal,
		ValueBytes: valBytes,
		Truncated:  truncated,
		Error:      snap.Error,
		DurationMs: snap.DurationMs,
		Steps:      snap.Steps,
		ToolCalls:  snap.ToolCalls,
	}, nil
}

// Cancel cancels task id's independent cancel scope without affecting sibling
// subagents or the parent VM.
func (m *Manager) Cancel(id, reason string) (previous TaskStatus, current TaskStatus, canceled bool, err error) {
	if m == nil {
		return "", "", false, newError(CodeManagerClosed, ErrManagerClosed, id, "subagent manager is nil")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return "", "", false, newError(CodeInvalidArgument, ErrInvalidArgument, "", "task id is required")
	}
	t, ok := m.lookupTask(id)
	if !ok {
		if ar, okAr := m.lookupArchived(id); okAr {
			return ar.Snapshot.Status, ar.Snapshot.Status, false, nil
		}
		return "", "", false, newError(CodeTaskNotFound, ErrTaskNotFound, id, fmt.Sprintf("unknown subagent task %q", id))
	}

	t.mu.Lock()
	previous = t.status
	if previous.IsTerminal() {
		current = previous
		t.mu.Unlock()
		return previous, current, false, nil
	}
	cancelFn := t.cancel
	msg := strings.TrimSpace(reason)
	if msg == "" {
		msg = "canceled by caller"
	}
	if m.cfg.Scrubber != nil {
		msg = m.cfg.Scrubber.Redact(msg)
	}
	t.status = StatusCanceled
	t.endedAt = time.Now()
	t.taskErr = &TaskError{Code: CodeTaskCanceled, Message: msg}
	t.appendTranscriptLocked("cancel", "host", msg, string(StatusCanceled), 0, m.cfg.Scrubber)
	snap := t.snapshotLocked()
	t.mu.Unlock()

	if m.approvals != nil {
		m.approvals.RevokeTask(id, msg)
	}
	if cancelFn != nil {
		cancelFn()
	}
	// Immediately unblock Wait callers and release the concurrency slot on terminal Cancel (#463).
	m.releaseTaskSlot(t)
	m.emitEvent(TaskEvent{Kind: "canceled", Snapshot: snap})
	return previous, StatusCanceled, true, nil
}

// ExportArchivedTasks captures bounded, strictly read-only snapshots of tracked
// tasks for persistence/archive replay. Live running tasks are recorded as
// canceled/interrupted in the exported archive snapshot and NEVER re-dispatched.
func (m *Manager) ExportArchivedTasks() []ArchivedTaskRecord {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	order := slices.Clone(m.order)
	tasks := make([]*taskEntry, 0, len(order))
	for _, id := range order {
		if t, ok := m.tasks[id]; ok {
			tasks = append(tasks, t)
		}
	}
	existingArchived := slices.Clone(m.archived)
	m.mu.RUnlock()

	now := time.Now()
	out := make([]ArchivedTaskRecord, 0, len(existingArchived)+len(tasks))
	for _, ar := range existingArchived {
		ar.Snapshot.Archived = true
		out = append(out, ar)
	}
	sc := m.activeScrubber()
	for _, t := range tasks {
		t.mu.RLock()
		snap := t.snapshotLocked()
		if !snap.Status.IsTerminal() {
			snap.Status = StatusCanceled
			snap.Error = &TaskError{Code: CodeTaskCanceled, Message: "archived before completion (read-only snapshot)"}
		}
		snap.Archived = true
		tr := slices.Clone(t.transcript)
		if len(tr) > 32 {
			tr = tr[len(tr)-32:]
		}
		hasRes := t.hasResult && snap.Status == StatusCompleted
		rawVal := t.resultValue
		t.mu.RUnlock()

		var archivedVal any
		if hasRes && rawVal != nil {
			if cloned, _, err := SanitizeTransferValue(rawVal, m.budget.MaxResultDepth, m.budget.MaxResultBytes, sc, "result"); err == nil {
				archivedVal = cloned
			} else {
				hasRes = false
			}
		}
		out = append(out, ArchivedTaskRecord{
			Snapshot:    snap,
			Transcript:  tr,
			HasResult:   hasRes,
			ResultValue: archivedVal,
			ArchivedAt:  now,
		})
	}
	if len(out) > m.budget.MaxTasksRetained {
		out = out[len(out)-m.budget.MaxTasksRetained:]
	}
	return out
}

// SeedFromArchived advances m's monotonic task ID counter past any archived
// `sub-<N>` IDs so newly spawned tasks after reopening an archived window never
// collide with historical read-only archived task rows (#463).
func (m *Manager) SeedFromArchived(records []ArchivedTaskRecord) {
	if m == nil || len(records) == 0 {
		return
	}
	var maxID uint64
	for _, r := range records {
		if raw, ok := strings.CutPrefix(strings.TrimSpace(r.Snapshot.ID), "sub-"); ok {
			if n, err := strconv.ParseUint(raw, 10, 64); err == nil && n > maxID {
				maxID = n
			}
		}
	}
	if maxID == 0 {
		return
	}
	for {
		cur := m.nextTaskID.Load()
		if cur >= maxID {
			return
		}
		if m.nextTaskID.CompareAndSwap(cur, maxID) {
			return
		}
	}
}

// LoadArchivedTasks attaches read-only archived task snapshots for display and
// inspection ONLY. It NEVER spawns goroutines, VMs, or re-dispatches tasks.
func (m *Manager) LoadArchivedTasks(records []ArchivedTaskRecord) {
	if m == nil || len(records) == 0 {
		return
	}
	m.SeedFromArchived(records)
	sanitized := make([]ArchivedTaskRecord, 0, len(records))
	for _, r := range records {
		cp := r
		cp.Snapshot.Archived = true
		if !cp.Snapshot.Status.IsTerminal() {
			cp.Snapshot.Status = StatusCanceled
		}
		cp.Transcript = slices.Clone(r.Transcript)
		sanitized = append(sanitized, cp)
	}
	m.mu.Lock()
	m.archived = append(m.archived, sanitized...)
	if len(m.archived) > m.budget.MaxTasksRetained {
		m.archived = m.archived[len(m.archived)-m.budget.MaxTasksRetained:]
	}
	m.mu.Unlock()
}

func (m *Manager) lookupTask(id string) (*taskEntry, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	t, ok := m.tasks[id]
	return t, ok
}

func (m *Manager) lookupArchived(id string) (ArchivedTaskRecord, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, ar := range m.archived {
		if ar.Snapshot.ID == id {
			return ar, true
		}
	}
	return ArchivedTaskRecord{}, false
}

func (m *Manager) pruneRetainedLocked() {
	if len(m.order) <= m.budget.MaxTasksRetained {
		return
	}
	keep := make([]string, 0, len(m.order))
	excess := len(m.order) - m.budget.MaxTasksRetained
	for _, id := range m.order {
		if excess > 0 {
			if t, ok := m.tasks[id]; ok {
				t.mu.RLock()
				term := t.status.IsTerminal()
				t.mu.RUnlock()
				if term {
					delete(m.tasks, id)
					excess--
					continue
				}
			}
		}
		keep = append(keep, id)
	}
	m.order = keep
}

func (m *Manager) emitEvent(ev TaskEvent) {
	if m.cfg.OnTaskEvent != nil {
		m.cfg.OnTaskEvent(ev)
	}
}

func deriveTaskTitle(code, prompt, fallback string) string {
	src := prompt
	if src == "" {
		src = code
	}
	line, _, _ := strings.Cut(strings.TrimSpace(src), "\n")
	line = strings.TrimSpace(line)
	if line == "" {
		return fallback
	}
	runes := []rune(line)
	if len(runes) > 48 {
		return string(runes[:48]) + "…"
	}
	return line
}

func formatResultPreview(val any, scrubber *secrets.SecretScrubber) string {
	if val == nil {
		return ""
	}
	raw, err := json.Marshal(val)
	if err != nil {
		return ""
	}
	s := string(raw)
	if scrubber != nil {
		s = scrubber.Redact(s)
	}
	if len(s) > 256 {
		return s[:256] + "…"
	}
	return s
}
