package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/mode"
)

// DefaultToolName is the sole execution tool name exposed to the model unless
// overridden by the host.
const DefaultToolName = "run_code"

// DefaultToolTimeout is the default per-tool JS execution timeout for Agent frontends (30s).
const DefaultToolTimeout = 30 * time.Second

// defaultToolDescription factually describes the doro mode execution window
// without prescribing coding style or referencing unmounted capabilities.
const defaultToolDescription = "Evaluate JavaScript in a persistent window. Top-level const/let/function/class bindings persist across calls and may be redeclared. Return a JSON value via return or a trailing non-assignment expression; console.log writes to logs; optional inputs passes structured JSON for this call."

var singleToolInputSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"code": {
			"type": "string",
			"description": "JavaScript source code to evaluate in the persistent window."
		},
		"inputs": {
			"type": ["object", "null"],
			"description": "Optional structured JSON object exposed to the script as per-turn inputs."
		}
	},
	"required": ["code"],
	"additionalProperties": false
}`)

// Config configures a single isolated Agent Loop instance.
type Config struct {
	// Client streams model responses (required).
	Client llm.Client
	// Runner executes code in the runtime window (e.g. NewSessionRunner(sess) or a mock).
	// May be nil for chat-only loops; if the model invokes the tool with a nil Runner,
	// the loop returns a verifiable capability_missing error without crashing.
	Runner Runner
	// ToolName overrides the single tool name exposed to the model (default "run_code").
	ToolName string
	// ToolDescription optionally overrides the factual single-tool description.
	ToolDescription string
	// Model optionally overrides the model name passed in llm.Request.
	Model string
	// Protocol optionally specifies the active wire protocol for usage/cache
	// accounting when Client does not implement llm.ProtocolProvider.
	Protocol llm.Protocol
	// System is the optional system prompt supplied by the host. Empty is valid
	// (zero-module, no-coding-prompt conversation works out of the box).
	System string
	// SystemPromptProvider optionally computes a fresh system prompt before each
	// model step inside RunTurn (for example, refreshing cascading project rules
	// after a mid-turn cd()). Ignored when TurnInput.System explicitly overrides
	// the turn's system prompt.
	SystemPromptProvider func(context.Context) string
	// MaxTokens optionally sets per-step max output tokens on llm.Request.
	MaxTokens int
	// Effort optionally sets the unified reasoning effort level on llm.Request.
	Effort llm.ReasoningEffort
	// OutputSchema optionally constrains and validates the model's final answer
	// against a compiled local JSON Schema, with at most one tool-disabled repair turn.
	OutputSchema *llm.OutputSchema
	// Capabilities optionally overrides model capabilities (such as ContextWindow
	// and MaxOutputTokens) on top of Client.(llm.CapabilitiesProvider).
	Capabilities llm.Capabilities
	// Compat optionally supplies wire compatibility flags (such as
	// PreserveTurnReasoning) used by protocol-aware thinking pruning.
	Compat llm.CompatConfig
	// Temperature optionally sets sampling temperature on llm.Request.
	Temperature *float64
	// StopSequences optionally sets stop sequences on llm.Request.
	StopSequences []string
	// Budget bounds steps, tool calls, tokens, and wall-clock duration per RunTurn.
	Budget Budget
	// StreamRetry configures bounded exponential backoff retries for transient
	// model streaming and transport errors. Zero value enables defaults (max 3 retries).
	StreamRetry StreamRetryPolicy
	// ToolTimeout optionally bounds each individual Runner.Execute call.
	ToolTimeout time.Duration
	// Compactor optionally compacts history before each LLM call.
	// Embedders (e.g. Dorothy) may inject their own retention/Segment policy here.
	Compactor Compactor
	// PermissionDecider optionally gates every tool call with a single-use approval.
	// A single loop run never caches approvals or grants future call permissions.
	PermissionDecider PermissionDecider
	// OnPermissionDeny controls whether a denied tool call stops the turn
	// (DenyStopTurn, default) or feeds the denial back to the model (DenyFeedbackToModel).
	OnPermissionDeny DenyAction
	// InitialHistory optionally seeds the loop's conversation history (deep-copied).
	InitialHistory []llm.Message
	// InitialBaseline optionally restores a prior provider input-token baseline
	// when a host reconstructs a Loop between turns on the same history.
	InitialBaseline *ContextBaselineSnapshot
}

// TurnInput supplies per-turn input and optional embedder history override.
type TurnInput struct {
	// UserMessage, when non-empty, is appended as a RoleUser message before running.
	UserMessage string
	// History, when ReplaceHistory is true (or non-nil), replaces the loop's
	// working history for this turn (deep-copied) so embedders can manage
	// conversation handoff externally.
	History        []llm.Message
	ReplaceHistory bool
	// Budget, when non-nil, replaces Config.Budget for this turn (zero fields
	// inside the replacement Budget mean unlimited).
	Budget *Budget
	// System optionally overrides Config.System for this turn when non-nil.
	System *string
}

// TurnResult summarizes the outcome of a single RunTurn call.
type TurnResult struct {
	StopReason    StopReason      `json:"stop_reason"`
	Outcome       OutcomeCategory `json:"outcome,omitempty"`
	ErrorCategory OutcomeCategory `json:"error_category,omitempty"`
	FinalText     string          `json:"final_text,omitempty"`
	Model         string          `json:"model,omitempty"`
	Steps         int             `json:"steps"`
	ToolCalls     int             `json:"tool_calls"`
	DurationMs    int64           `json:"duration_ms"`
	SessionClosed bool            `json:"session_closed,omitempty"`
	Notice        string          `json:"notice,omitempty"`
	Error         string          `json:"error,omitempty"`
	Err           error           `json:"-"`
	Usage         llm.Usage       `json:"usage,omitempty"`
	UsageCoverage *UsageCoverage  `json:"usage_coverage,omitempty"`
	History       []llm.Message   `json:"history,omitempty"`
}

// CompactResult reports the outcome of an explicit Loop.CompactNow call.
type CompactResult struct {
	MessagesBefore int  `json:"messages_before"`
	MessagesAfter  int  `json:"messages_after"`
	CharsBefore    int  `json:"chars_before"`
	CharsAfter     int  `json:"chars_after"`
	Compacted      bool `json:"compacted"`
}

// Loop is a stateful, isolated single-tool Agent Loop shared by CLI, ACP, and
// host embedders. Parallel Loop instances share zero mutable state.
type Loop struct {
	cfg Config
	now func() time.Time

	compactRequested atomic.Bool

	mu           sync.Mutex
	history      []llm.Message
	lastBaseline contextBaseline
}

func (l *Loop) nowTime() time.Time {
	if l != nil && l.now != nil {
		return l.now()
	}
	return time.Now()
}

// NewLoop validates cfg and creates an isolated Loop instance.
func NewLoop(cfg Config) (*Loop, error) {
	if cfg.Client == nil {
		return nil, errors.New("agent: Config.Client is required")
	}
	if cfg.Budget.MaxSteps < 0 {
		return nil, fmt.Errorf("agent: invalid Budget.MaxSteps %d", cfg.Budget.MaxSteps)
	}
	if cfg.Budget.MaxToolCalls < 0 {
		return nil, fmt.Errorf("agent: invalid Budget.MaxToolCalls %d", cfg.Budget.MaxToolCalls)
	}
	if cfg.Budget.MaxTotalTokens < 0 {
		return nil, fmt.Errorf("agent: invalid Budget.MaxTotalTokens %d", cfg.Budget.MaxTotalTokens)
	}
	if cfg.Budget.MaxDuration < 0 {
		return nil, fmt.Errorf("agent: invalid Budget.MaxDuration %s", cfg.Budget.MaxDuration)
	}
	if cfg.ToolTimeout < 0 {
		return nil, fmt.Errorf("agent: invalid ToolTimeout %s", cfg.ToolTimeout)
	}
	if err := cfg.StreamRetry.validate(); err != nil {
		return nil, err
	}
	if err := cfg.Effort.Validate(); err != nil {
		return nil, fmt.Errorf("agent: %w", err)
	}
	if err := cfg.Capabilities.Validate(); err != nil {
		return nil, fmt.Errorf("agent: %w", err)
	}
	if err := cfg.Compat.Validate(); err != nil {
		return nil, fmt.Errorf("agent: %w", err)
	}
	if err := cfg.OutputSchema.ValidateCompiled(); err != nil {
		return nil, fmt.Errorf("agent: %w", err)
	}
	if tp, ok := cfg.Compactor.(*ThinkingPruner); ok {
		if tp == nil {
			// Normalize typed-nil *ThinkingPruner to untyped nil so RunTurn never panics.
			cfg.Compactor = nil
		} else if err := tp.Validate(); err != nil {
			return nil, err
		}
	}
	if dc, ok := cfg.Compactor.(*DevCompactor); ok {
		if dc == nil {
			cfg.Compactor = nil
		} else if err := dc.Validate(); err != nil {
			return nil, err
		}
	}

	copied := cfg
	copied.Capabilities = cfg.Capabilities.Normalize()
	copied.Compat = cfg.Compat.Clone()
	copied.OutputSchema = cfg.OutputSchema.Clone()
	copied.InitialBaseline = nil
	copied.ToolName = strings.TrimSpace(cfg.ToolName)
	if copied.ToolName == "" {
		copied.ToolName = DefaultToolName
	}
	copied.ToolDescription = strings.TrimSpace(cfg.ToolDescription)
	if copied.ToolDescription == "" {
		copied.ToolDescription = defaultToolDescription
	}
	if cfg.Temperature != nil {
		t := *cfg.Temperature
		copied.Temperature = &t
	}
	if len(cfg.StopSequences) > 0 {
		copied.StopSequences = append([]string(nil), cfg.StopSequences...)
	}
	copied.InitialHistory = nil

	var initBaseline contextBaseline
	if cfg.InitialBaseline != nil {
		initBaseline = baselineFromSnapshot(*cfg.InitialBaseline)
	}

	return &Loop{
		cfg:          copied,
		history:      cloneMessages(cfg.InitialHistory),
		lastBaseline: initBaseline,
	}, nil
}

// ToolDefinition returns the single llm.ToolDef exposed by this Loop.
func (l *Loop) ToolDefinition() llm.ToolDef {
	return llm.ToolDef{
		Name:        l.cfg.ToolName,
		Description: l.cfg.ToolDescription,
		Parameters:  append(json.RawMessage(nil), singleToolInputSchema...),
	}
}

// History returns a deep copy of the loop's conversation history.
func (l *Loop) History() []llm.Message {
	l.mu.Lock()
	defer l.mu.Unlock()
	return cloneMessages(l.history)
}

// SetHistory replaces the loop's conversation history with a deep copy of msgs
// for embedder takeover and handoff.
func (l *Loop) SetHistory(msgs []llm.Message) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.history = cloneMessages(msgs)
	l.lastBaseline.reset()
}

// ContextBaseline returns a snapshot of the latest provider-anchored input
// token baseline for hosts that reconstruct a Loop across turns.
func (l *Loop) ContextBaseline() ContextBaselineSnapshot {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lastBaseline.snapshot()
}

// RequestCompact schedules a forced history compaction before the next LLM step
// of an active or upcoming turn. Lock-free and safe to invoke from inside a
// running JS tool call (e.g. `doro.compact()`) without deadlocking RunTurn.
func (l *Loop) RequestCompact() {
	if l == nil {
		return
	}
	l.compactRequested.Store(true)
}

func (l *Loop) resolveCapabilitiesLocked(model string) llm.Capabilities {
	effectiveModel := model
	if effectiveModel == "" {
		effectiveModel = l.cfg.Model
	}
	var clientCaps llm.Capabilities
	if cp, ok := l.cfg.Client.(llm.CapabilitiesProvider); ok {
		clientCaps = cp.Capabilities(effectiveModel)
	}
	return clientCaps.Merge(l.cfg.Capabilities)
}

func (l *Loop) resolveProtocolLocked() llm.Protocol {
	proto := llm.NormalizeProtocol(l.cfg.Protocol)
	if !llm.IsConcreteProtocol(proto) {
		if pp, ok := l.cfg.Client.(llm.ProtocolProvider); ok {
			proto = pp.Protocol()
		}
	}
	return proto
}

// effectiveDevCompactor clones base (or creates a default DevCompactor) and
// inherits ContextWindow, ReservedOutputTokens, and Protocol from Loop's
// resolved capabilities when not explicitly pinned on base.
func (l *Loop) effectiveDevCompactor(base *DevCompactor, caps llm.Capabilities, proto llm.Protocol) *DevCompactor {
	var eff DevCompactor
	if base != nil {
		eff = *base
	}
	if eff.ContextWindow <= 0 {
		if eff.Thinking != nil && eff.Thinking.cfg.ContextWindow > 0 {
			eff.ContextWindow = eff.Thinking.cfg.ContextWindow
		} else if caps.ContextWindow > 0 {
			eff.ContextWindow = caps.ContextWindow
		}
	}
	if !llm.IsConcreteProtocol(eff.Protocol) {
		if eff.Thinking != nil && llm.IsConcreteProtocol(eff.Thinking.cfg.Protocol) {
			eff.Protocol = eff.Thinking.cfg.Protocol
		} else if llm.IsConcreteProtocol(proto) {
			eff.Protocol = proto
		}
	}
	if eff.ReservedOutputTokens <= 0 {
		if eff.Thinking != nil && eff.Thinking.cfg.ReservedOutputTokens > 0 {
			eff.ReservedOutputTokens = eff.Thinking.cfg.ReservedOutputTokens
		} else if eff.ContextWindow > 0 {
			eff.ReservedOutputTokens = resolveReservedOutputTokens(eff.Protocol, eff.ContextWindow, 0, l.cfg.MaxTokens, caps.MaxOutputTokens)
		} else if l.cfg.MaxTokens > 0 {
			eff.ReservedOutputTokens = l.cfg.MaxTokens
		} else if caps.MaxOutputTokens > 0 {
			eff.ReservedOutputTokens = caps.MaxOutputTokens
		}
	}
	return &eff
}

// CompactNow immediately runs forced compaction on the Loop's stored
// conversation history (for between-turn commands such as TUI/GUI `/compact` or
// host-triggered compaction). Always enforces ValidateMessagePairs before
// committing and resets the context baseline when history changes.
func (l *Loop) CompactNow(ctx context.Context) (CompactResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return CompactResult{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	l.compactRequested.Store(false)
	beforeMsgs := len(l.history)
	beforeChars := countMessagesChars(l.history)
	if beforeMsgs == 0 {
		return CompactResult{}, nil
	}

	caps := l.resolveCapabilitiesLocked("")
	proto := l.resolveProtocolLocked()

	var (
		compacted []llm.Message
		err       error
	)
	switch comp := l.cfg.Compactor.(type) {
	case *DevCompactor:
		eff := l.effectiveDevCompactor(comp, caps, proto)
		compacted, err = eff.CompactForced(ctx, cloneMessages(l.history))
	case *ThinkingPruner:
		eff := l.effectiveDevCompactor(&DevCompactor{Thinking: comp}, caps, proto)
		compacted, err = eff.CompactForced(ctx, cloneMessages(l.history))
	case nil:
		eff := l.effectiveDevCompactor(nil, caps, proto)
		compacted, err = eff.CompactForced(ctx, cloneMessages(l.history))
	default:
		compacted, err = comp.Compact(ctx, cloneMessages(l.history))
	}
	if err != nil {
		return CompactResult{}, fmt.Errorf("agent: explicit history compaction failed: %w", err)
	}
	if err := ValidateMessagePairs(compacted); err != nil {
		return CompactResult{}, fmt.Errorf("agent: explicit compaction violated tool_use/tool_result pairing: %w", err)
	}

	afterMsgs := len(compacted)
	afterChars := countMessagesChars(compacted)
	changed := afterMsgs != beforeMsgs || afterChars != beforeChars
	l.history = compacted
	if changed {
		l.lastBaseline.reset()
	}
	return CompactResult{
		MessagesBefore: beforeMsgs,
		MessagesAfter:  afterMsgs,
		CharsBefore:    beforeChars,
		CharsAfter:     afterChars,
		Compacted:      changed,
	}, nil
}

// RunTurn executes one user turn (potentially spanning multiple model <-> tool
// feedback steps) and emits ACP-shaped events via emit.
func (l *Loop) RunTurn(ctx context.Context, input TurnInput, emit func(Event) error) (TurnResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	budget := l.cfg.Budget
	if input.Budget != nil {
		if input.Budget.MaxSteps < 0 || input.Budget.MaxToolCalls < 0 || input.Budget.MaxTotalTokens < 0 || input.Budget.MaxDuration < 0 {
			return TurnResult{}, errors.New("agent: TurnInput.Budget fields must be >= 0")
		}
		budget = *input.Budget
	}
	systemPrompt := l.cfg.System
	if input.System != nil {
		systemPrompt = *input.System
	}

	working := cloneMessages(l.history)
	baseline := l.lastBaseline
	if input.ReplaceHistory || input.History != nil {
		working = cloneMessages(input.History)
		baseline.reset()
	}
	if baseline.valid && baseline.model != "" && l.cfg.Model != "" && baseline.model != l.cfg.Model {
		baseline.reset()
	}
	appendedUserMsg := false
	if input.UserMessage != "" {
		working = append(working, llm.TextMessage(llm.RoleUser, input.UserMessage))
		appendedUserMsg = true
	}

	turnStart := l.nowTime()

	turnCtx := ctx
	var cancelTurn context.CancelFunc
	var turnDeadline time.Time
	if budget.MaxDuration > 0 {
		turnDeadline = turnStart.Add(budget.MaxDuration)
		turnCtx, cancelTurn = context.WithTimeout(ctx, budget.MaxDuration)
		defer cancelTurn()
	}

	clientProto := llm.NormalizeProtocol(l.cfg.Protocol)
	if !llm.IsConcreteProtocol(clientProto) {
		if pp, ok := l.cfg.Client.(llm.ProtocolProvider); ok {
			clientProto = pp.Protocol()
		}
	}

	var (
		seq             int64
		steps           int
		toolCalls       int
		actualModel     string
		lastText        string
		usageAcc        = usageAccumulator{protocol: clientProto}
		permCounter     int
		guard           = newLoopGuard()
		repairAttempted bool
		pendingRepair   bool
		repairPrompt    string
	)

	send := func(ev Event) error {
		seq++
		ev.Seq = seq
		ev.Timestamp = time.Now().UTC()
		if emit == nil {
			return nil
		}
		return emit(ev)
	}

	runnerClosed := func() bool {
		if l.cfg.Runner == nil {
			return false
		}
		return l.cfg.Runner.Closed()
	}

	finish := func(stop StopReason, finalText string, sessClosed bool, notice string, errMsg string, cause error) (TurnResult, error) {
		l.history = cloneMessages(working)
		l.lastBaseline = baseline
		u := usageAcc.Snapshot()
		var usagePtr *llm.Usage
		if !u.IsEmpty() {
			uc := u.Clone()
			usagePtr = &uc
		}
		cov := usageAcc.Coverage()
		var covCopy *UsageCoverage
		if cov != nil {
			c := *cov
			covCopy = &c
		}
		durationMs := l.nowTime().Sub(turnStart).Milliseconds()
		if durationMs < 0 {
			durationMs = 0
		}
		outcome := OutcomeForTurn(stop, cause)
		var errCat OutcomeCategory
		if outcome != OutcomeCompleted {
			errCat = outcome
		}
		res := TurnResult{
			StopReason:    stop,
			Outcome:       outcome,
			ErrorCategory: errCat,
			FinalText:     finalText,
			Model:         actualModel,
			Steps:         steps,
			ToolCalls:     toolCalls,
			DurationMs:    durationMs,
			SessionClosed: sessClosed,
			Notice:        notice,
			Error:         errMsg,
			Err:           cause,
			Usage:         u,
			UsageCoverage: cov,
			History:       cloneMessages(working),
		}
		if err := send(Event{
			Type: EventTurnEnd,
			Step: steps,
			TurnEnd: &TurnEndEvent{
				StopReason:    stop,
				Outcome:       outcome,
				ErrorCategory: errCat,
				FinalText:     finalText,
				Model:         actualModel,
				Steps:         steps,
				ToolCalls:     toolCalls,
				DurationMs:    durationMs,
				SessionClosed: sessClosed,
				Notice:        notice,
				Error:         errMsg,
				Usage:         usagePtr,
				UsageCoverage: covCopy,
			},
		}); err != nil {
			return res, err
		}
		return res, nil
	}

	maxSteps := budget.effectiveMaxSteps()
	toolDef := l.ToolDefinition()

	resolveCapabilities := func() llm.Capabilities {
		effectiveModel := actualModel
		if effectiveModel == "" {
			effectiveModel = l.cfg.Model
		}
		var clientCaps llm.Capabilities
		if cp, ok := l.cfg.Client.(llm.CapabilitiesProvider); ok {
			clientCaps = cp.Capabilities(effectiveModel)
		}
		return clientCaps.Merge(l.cfg.Capabilities)
	}

	resolvePrunePolicy := func(tp *ThinkingPruner) llm.ReasoningPrunePolicy {
		if tp != nil && tp.cfg.Policy != nil {
			return *tp.cfg.Policy
		}
		effectiveModel := actualModel
		if effectiveModel == "" {
			effectiveModel = l.cfg.Model
		}
		if pp, ok := l.cfg.Client.(llm.ReasoningPrunePolicyProvider); ok {
			pol := pp.ReasoningPrunePolicy(effectiveModel)
			if l.cfg.Compat.PreserveTurnReasoning != nil {
				pol.PreserveTurnReasoning = *l.cfg.Compat.PreserveTurnReasoning
			}
			return pol
		}
		proto := clientProto
		if !llm.IsConcreteProtocol(proto) && tp != nil {
			proto = tp.cfg.Protocol
		}
		return llm.DefaultReasoningPrunePolicyForModel(proto, effectiveModel, l.cfg.Compat)
	}

	for {
		// Check cancellation / wall-clock budget before starting a new step.
		if err := turnCtx.Err(); err != nil {
			if ctx.Err() != nil {
				return finish(StopCanceled, lastText, runnerClosed(), "", "turn canceled", ctx.Err())
			}
			return finish(StopBudgetExhausted, lastText, runnerClosed(), "", "duration budget exhausted", err)
		}
		var (
			remainingDuration time.Duration
			timeLimitFromCtx  bool
		)
		if budget.MaxDuration > 0 {
			remainingDuration = turnDeadline.Sub(l.nowTime())
			if remainingDuration <= 0 {
				return finish(StopBudgetExhausted, lastText, runnerClosed(), "", "duration budget exhausted", context.DeadlineExceeded)
			}
			// If the outer ctx carries an even earlier deadline, tighten the
			// reminder's remaining duration so time_limit convergence reflects
			// actual available wall time before hard cancellation.
			if ctxDeadline, ok := ctx.Deadline(); ok {
				ctxRem := ctxDeadline.Sub(l.nowTime())
				if ctxRem <= 0 {
					return finish(StopCanceled, lastText, runnerClosed(), "", "turn canceled", context.DeadlineExceeded)
				}
				if ctxRem < remainingDuration {
					remainingDuration = ctxRem
					timeLimitFromCtx = true
				}
			}
		}

		if maxSteps > 0 && steps >= maxSteps {
			return finish(StopMaxTurns, lastText, runnerClosed(), "", fmt.Sprintf("max steps (%d) reached", maxSteps), nil)
		}
		if budget.MaxTotalTokens > 0 && usageAcc.BudgetedTokens() >= budget.MaxTotalTokens {
			return finish(StopBudgetExhausted, lastText, runnerClosed(), "", fmt.Sprintf("token budget (%d) exhausted", budget.MaxTotalTokens), nil)
		}

		upcomingStep := steps + 1
		if input.System == nil && l.cfg.SystemPromptProvider != nil {
			nextPrompt := l.cfg.SystemPromptProvider(turnCtx)
			if steps > 0 && nextPrompt != systemPrompt {
				baseline.reset()
			}
			systemPrompt = nextPrompt
		}
		inRepairStep := pendingRepair
		pendingRepair = false
		reqTools := []llm.ToolDef{toolDef}
		toolsDisabled := false
		if inRepairStep {
			reqTools = nil
			toolsDisabled = true
		}
		var limitTriggers []LimitReminderEvent

		if stepReminderEv, ok := buildLimitReminder(upcomingStep, maxSteps); ok {
			if !inRepairStep || stepReminderEv.ToolsDisabled {
				limitTriggers = append(limitTriggers, stepReminderEv)
				if stepReminderEv.ToolsDisabled {
					reqTools = nil
					toolsDisabled = true
				}
			}
		}
		if timeReminderEv, ok := buildTimeLimitReminder(upcomingStep, budget.MaxDuration, remainingDuration); ok {
			if !inRepairStep || timeReminderEv.ToolsDisabled {
				limitTriggers = append(limitTriggers, timeReminderEv)
				if timeReminderEv.ToolsDisabled {
					reqTools = nil
					toolsDisabled = true
				}
			}
		}
		var hasTokenReminder bool
		if tokenReminderEv, ok := buildTokenLimitReminder(upcomingStep, budget.MaxTotalTokens, usageAcc.BudgetedTokens(), usageAcc.Coverage()); ok {
			hasTokenReminder = true
			if !inRepairStep || tokenReminderEv.ToolsDisabled {
				limitTriggers = append(limitTriggers, tokenReminderEv)
				if tokenReminderEv.ToolsDisabled {
					reqTools = nil
					toolsDisabled = true
				}
			}
		}

		caps := resolveCapabilities()
		effectiveCtxWindow := caps.ContextWindow
		clampProto := clientProto
		if tp, ok := l.cfg.Compactor.(*ThinkingPruner); ok && tp != nil {
			if tp.cfg.ContextWindow > 0 {
				effectiveCtxWindow = tp.cfg.ContextWindow
			}
			if !llm.IsConcreteProtocol(clampProto) {
				clampProto = tp.cfg.Protocol
			}
		} else if dc, ok := l.cfg.Compactor.(*DevCompactor); ok && dc != nil {
			if dc.ContextWindow > 0 {
				effectiveCtxWindow = dc.ContextWindow
			} else if dc.Thinking != nil && dc.Thinking.cfg.ContextWindow > 0 {
				effectiveCtxWindow = dc.Thinking.cfg.ContextWindow
			}
			if !llm.IsConcreteProtocol(clampProto) {
				if llm.IsConcreteProtocol(dc.Protocol) {
					clampProto = dc.Protocol
				} else if dc.Thinking != nil {
					clampProto = dc.Thinking.cfg.Protocol
				}
			}
		}

		forceCompactStep := l.compactRequested.Swap(false)

		// Optional history compaction before each LLM call.
		// Built-in ThinkingPruner uses context occupancy estimation and protocol
		// retention constraints; DevCompactor composes ThinkingPruner with
		// deterministic task-state compaction; custom Compactors override completely.
		if tp, ok := l.cfg.Compactor.(*ThinkingPruner); ok {
			if forceCompactStep {
				eff := l.effectiveDevCompactor(&DevCompactor{Thinking: tp}, caps, clampProto)
				beforeChars := countMessagesChars(working)
				compacted, err := eff.CompactForced(turnCtx, cloneMessages(working))
				if err != nil {
					if ctx.Err() != nil {
						return finish(StopCanceled, lastText, runnerClosed(), "", "turn canceled during compaction", ctx.Err())
					}
					if turnCtx.Err() != nil {
						return finish(StopBudgetExhausted, lastText, runnerClosed(), "", "duration budget exhausted during compaction", turnCtx.Err())
					}
					return TurnResult{}, fmt.Errorf("agent: history compaction failed: %w", err)
				}
				if err := ValidateMessagePairs(compacted); err != nil {
					return TurnResult{}, fmt.Errorf("agent: compactor violated tool_use/tool_result pairing: %w", err)
				}
				if len(compacted) != len(working) || countMessagesChars(compacted) != beforeChars {
					baseline.reset()
				}
				working = compacted
			} else if tp != nil {
				estProto := clientProto
				if !llm.IsConcreteProtocol(estProto) {
					estProto = tp.cfg.Protocol
				}
				estSystem := systemPrompt
				if inRepairStep && repairPrompt != "" {
					estSystem = estSystem + "\n\n" + repairPrompt
				}
				est := estimateContextOccupancy(
					&baseline,
					working,
					estSystem,
					reqTools,
					estProto,
					effectiveCtxWindow,
					tp.cfg.ReservedOutputTokens,
					l.cfg.MaxTokens,
					caps.MaxOutputTokens,
				)
				baseMsgCount := 0
				if baseline.valid {
					baseMsgCount = baseline.msgCount
				}
				pruneRes := tp.evaluateAndPrune(working, est, resolvePrunePolicy(tp), baseMsgCount)
				if pruneRes.Pruned {
					if err := ValidateMessagePairs(pruneRes.Messages); err != nil {
						return TurnResult{}, fmt.Errorf("agent: thinking pruner violated tool_use/tool_result pairing: %w", err)
					}
					working = pruneRes.Messages
					baseline.recordPrunedBaselineChars(pruneRes.RemovedBaselineChar)

					prunedEv := ContextPrunedEvent{
						Step:            upcomingStep,
						RemovedBlocks:   pruneRes.RemovedBlocks,
						ContextWindow:   pruneRes.EstimateBefore.ContextWindow,
						AvailableWindow: pruneRes.EstimateBefore.AvailableWindow,
						Source:          pruneRes.EstimateBefore.Source,
						Confidence:      pruneRes.EstimateBefore.Confidence,
					}
					if pruneRes.EstimateBefore.Reliable {
						before := pruneRes.EstimateBefore.EstimatedTokens
						after := pruneRes.EstimateAfter.EstimatedTokens
						prunedEv.EstimatedTokensBefore = &before
						prunedEv.EstimatedTokensAfter = &after
					}
					if err := send(Event{
						Type:          EventContextPruned,
						Step:          upcomingStep,
						ContextPruned: &prunedEv,
					}); err != nil {
						return TurnResult{}, err
					}
				}
				if pruneRes.ExceedsWindow {
					// If no model call has been sent yet this turn, do not persist the
					// unsent user prompt into history so subsequent retries stay clean.
					if steps == 0 && appendedUserMsg && len(working) > 0 {
						working = working[:len(working)-1]
					}
					errMsg := fmt.Sprintf(
						"context window limit exceeded (estimated %d tokens > available %d of %d)",
						pruneRes.EstimateAfter.EstimatedTokens,
						pruneRes.EstimateAfter.AvailableWindow,
						pruneRes.EstimateAfter.ContextWindow,
					)
					return finish(StopBudgetExhausted, lastText, runnerClosed(), "", errMsg, ErrContextLimitExceeded)
				}
				if pruneRes.WarnContextLimit {
					limitTriggers = append(limitTriggers, buildContextLimitReminder(upcomingStep, pruneRes.EstimateAfter, pruneRes.Pruned))
				}
			}
		} else if dc, ok := l.cfg.Compactor.(*DevCompactor); ok && dc != nil {
			effDC := l.effectiveDevCompactor(dc, caps, clampProto)
			estProto := clientProto
			if !llm.IsConcreteProtocol(estProto) {
				estProto = effDC.Protocol
			}
			estSystem := systemPrompt
			if inRepairStep && repairPrompt != "" {
				estSystem = estSystem + "\n\n" + repairPrompt
			}
			explicitReserved := dc.ReservedOutputTokens
			if explicitReserved <= 0 && dc.Thinking != nil {
				explicitReserved = dc.Thinking.cfg.ReservedOutputTokens
			}

			est := estimateContextOccupancy(
				&baseline,
				working,
				estSystem,
				reqTools,
				estProto,
				effectiveCtxWindow,
				explicitReserved,
				l.cfg.MaxTokens,
				caps.MaxOutputTokens,
			)

			// Stage 1: Protocol-aware historical thinking pruning with baseline
			// tracking and EventContextPruned emission (strict superset of ThinkingPruner).
			var pruneRes prunePassResult
			prunedThinking := false
			if dc.Thinking != nil {
				baseMsgCount := 0
				if baseline.valid {
					baseMsgCount = baseline.msgCount
				}
				pruneRes = dc.Thinking.evaluateAndPrune(working, est, resolvePrunePolicy(dc.Thinking), baseMsgCount)
				if pruneRes.Pruned {
					if err := ValidateMessagePairs(pruneRes.Messages); err != nil {
						return TurnResult{}, fmt.Errorf("agent: thinking pruner violated tool_use/tool_result pairing: %w", err)
					}
					working = pruneRes.Messages
					baseline.recordPrunedBaselineChars(pruneRes.RemovedBaselineChar)
					prunedThinking = true

					prunedEv := ContextPrunedEvent{
						Step:            upcomingStep,
						RemovedBlocks:   pruneRes.RemovedBlocks,
						ContextWindow:   pruneRes.EstimateBefore.ContextWindow,
						AvailableWindow: pruneRes.EstimateBefore.AvailableWindow,
						Source:          pruneRes.EstimateBefore.Source,
						Confidence:      pruneRes.EstimateBefore.Confidence,
					}
					if pruneRes.EstimateBefore.Reliable {
						before := pruneRes.EstimateBefore.EstimatedTokens
						after := pruneRes.EstimateAfter.EstimatedTokens
						prunedEv.EstimatedTokensBefore = &before
						prunedEv.EstimatedTokensAfter = &after
					}
					if err := send(Event{
						Type:          EventContextPruned,
						Step:          upcomingStep,
						ContextPruned: &prunedEv,
					}); err != nil {
						return TurnResult{}, err
					}
				}
				est = pruneRes.EstimateAfter
			}

			// Stage 2 & 3: Deterministic task-state content compaction when forced,
			// message/char limits are exceeded, occupancy >= CompactThreshold, or
			// post-prune estimate still exceeds available context window.
			compactThresh := effDC.CompactThreshold
			if compactThresh == 0 {
				compactThresh = DefaultCompactThreshold
			}
			shouldCompact := forceCompactStep ||
				(effDC.MaxMessages > 0 && len(working) > effDC.MaxMessages) ||
				(effDC.MaxChars > 0 && countMessagesChars(working) > effDC.MaxChars) ||
				pruneRes.ExceedsWindow ||
				(est.ContextWindow > 0 && (est.AvailableWindow <= 0 || est.Ratio >= compactThresh))

			contentChanged := false
			if shouldCompact {
				if err := turnCtx.Err(); err != nil {
					if ctx.Err() != nil {
						return finish(StopCanceled, lastText, runnerClosed(), "", "turn canceled during compaction", ctx.Err())
					}
					return finish(StopBudgetExhausted, lastText, runnerClosed(), "", "duration budget exhausted during compaction", turnCtx.Err())
				}
				if err := effDC.Validate(); err != nil {
					return TurnResult{}, fmt.Errorf("agent: history compaction failed: %w", err)
				}
				beforeChars := countMessagesChars(working)
				compacted, err := effDC.compactContent(cloneMessages(working), forceCompactStep)
				if err != nil {
					if ctx.Err() != nil {
						return finish(StopCanceled, lastText, runnerClosed(), "", "turn canceled during compaction", ctx.Err())
					}
					if turnCtx.Err() != nil {
						return finish(StopBudgetExhausted, lastText, runnerClosed(), "", "duration budget exhausted during compaction", turnCtx.Err())
					}
					return TurnResult{}, fmt.Errorf("agent: history compaction failed: %w", err)
				}
				if err := ValidateMessagePairs(compacted); err != nil {
					return TurnResult{}, fmt.Errorf("agent: compactor violated tool_use/tool_result pairing: %w", err)
				}
				if len(compacted) != len(working) || countMessagesChars(compacted) != beforeChars {
					working = compacted
					contentChanged = true
					baseline.reset()
					est = estimateContextOccupancy(
						&baseline,
						working,
						estSystem,
						reqTools,
						estProto,
						effectiveCtxWindow,
						explicitReserved,
						l.cfg.MaxTokens,
						caps.MaxOutputTokens,
					)
				}
			}

			// Stage 4: Post-compaction context-window limit enforcement and
			// convergence warning (parity with ThinkingPruner).
			if est.ContextWindow > 0 {
				exceedsWindow := est.AvailableWindow <= 0 || (est.Reliable && est.EstimatedTokens > int64(est.AvailableWindow))
				if exceedsWindow {
					if steps == 0 && appendedUserMsg && len(working) > 0 {
						working = working[:len(working)-1]
					}
					errMsg := fmt.Sprintf(
						"context window limit exceeded (estimated %d tokens > available %d of %d)",
						est.EstimatedTokens,
						est.AvailableWindow,
						est.ContextWindow,
					)
					return finish(StopBudgetExhausted, lastText, runnerClosed(), "", errMsg, ErrContextLimitExceeded)
				}
				warnThresh := DefaultWarnThreshold
				if dc.Thinking != nil {
					if norm, err := dc.Thinking.cfg.normalized(); err == nil {
						warnThresh = norm.WarnThreshold
					}
				}
				if est.Ratio >= warnThresh {
					limitTriggers = append(limitTriggers, buildContextLimitReminder(upcomingStep, est, prunedThinking || contentChanged))
				}
			}
		} else if l.cfg.Compactor != nil || forceCompactStep {
			beforeChars := countMessagesChars(working)
			var (
				compacted []llm.Message
				err       error
			)
			if l.cfg.Compactor != nil {
				compacted, err = l.cfg.Compactor.Compact(turnCtx, cloneMessages(working))
			} else {
				eff := l.effectiveDevCompactor(nil, caps, clampProto)
				compacted, err = eff.CompactForced(turnCtx, cloneMessages(working))
			}
			if err != nil {
				if ctx.Err() != nil {
					return finish(StopCanceled, lastText, runnerClosed(), "", "turn canceled during compaction", ctx.Err())
				}
				if turnCtx.Err() != nil {
					return finish(StopBudgetExhausted, lastText, runnerClosed(), "", "duration budget exhausted during compaction", turnCtx.Err())
				}
				return TurnResult{}, fmt.Errorf("agent: history compaction failed: %w", err)
			}
			if err := ValidateMessagePairs(compacted); err != nil {
				return TurnResult{}, fmt.Errorf("agent: compactor violated tool_use/tool_result pairing: %w", err)
			}
			if len(compacted) != len(working) || countMessagesChars(compacted) != beforeChars {
				baseline.reset()
			}
			working = compacted
		}

		steps++
		stepNum := steps

		baseReqMessages := cloneMessages(working)

		mergedReminder, hasMergedReminder := mergeLimitReminders(stepNum, limitTriggers)
		if hasMergedReminder {
			if mergedReminder.ToolsDisabled {
				reqTools = nil
				toolsDisabled = true
			}
			msgText := mergedReminder.Message
			if inRepairStep && repairPrompt != "" {
				msgText = msgText + "\n\n" + repairPrompt
			}
			baseReqMessages = append(baseReqMessages, llm.TextMessage(llm.RoleUser, msgText))
			if err := send(Event{
				Type:          EventLimitReminder,
				Step:          stepNum,
				LimitReminder: &mergedReminder,
			}); err != nil {
				return TurnResult{}, err
			}
		} else if inRepairStep && repairPrompt != "" {
			baseReqMessages = append(baseReqMessages, llm.TextMessage(llm.RoleUser, repairPrompt))
		}

		sentBaseMsgCount := len(working)
		sentOverheadChars := overheadCharSize(systemPrompt, reqTools)

		var (
			resp         llm.Response
			streamErr    error
			partialText  strings.Builder
			sawStepUsage bool
			attemptUsage llm.Usage
		)

		maxRetries := l.cfg.StreamRetry.effectiveMaxRetries()
		for attempt := 0; ; attempt++ {
			if err := turnCtx.Err(); err != nil {
				if attempt > 0 {
					usageAcc.RecordInterruptedStep(llm.Usage{})
				}
				if ctx.Err() != nil {
					return finish(StopCanceled, partialText.String(), runnerClosed(), "", "turn canceled before model stream attempt", ctx.Err())
				}
				return finish(StopBudgetExhausted, partialText.String(), runnerClosed(), "", "duration budget exhausted before model stream attempt", err)
			}

			partialText.Reset()
			sawStepUsage = false
			attemptUsage = llm.Usage{}
			var (
				emitErr          error
				hadPartialOutput bool
			)

			sendStream := func(ev Event) error {
				if err := send(ev); err != nil {
					emitErr = err
					return err
				}
				return nil
			}

			attemptMaxTokens := l.cfg.MaxTokens
			if budget.MaxTotalTokens > 0 {
				used := usageAcc.BudgetedTokens()
				rem := budget.MaxTotalTokens - used
				inConv := hasTokenReminder || isInTokenConvergenceWindow(budget.MaxTotalTokens, used)
				attemptMaxTokens = clampStepMaxTokens(
					l.cfg.MaxTokens,
					rem,
					caps.MaxOutputTokens,
					effectiveCtxWindow,
					clampProto,
					l.cfg.Effort,
					inConv,
				)
			}

			req := llm.Request{
				Model:         l.cfg.Model,
				System:        systemPrompt,
				Messages:      cloneMessages(baseReqMessages),
				Tools:         reqTools,
				MaxTokens:     attemptMaxTokens,
				Effort:        l.cfg.Effort,
				OutputSchema:  l.cfg.OutputSchema,
				Temperature:   l.cfg.Temperature,
				StopSequences: l.cfg.StopSequences,
			}

			resp, streamErr = l.cfg.Client.Stream(turnCtx, req, func(ev llm.Event) error {
				switch ev.Type {
				case llm.EventTextDelta:
					if ev.Text != "" {
						hadPartialOutput = true
					}
					partialText.WriteString(ev.Text)
					return sendStream(Event{
						Type: EventTextDelta,
						Step: stepNum,
						Text: ev.Text,
					})
				case llm.EventThinkingDelta:
					if ev.Thinking != "" {
						hadPartialOutput = true
					}
					return sendStream(Event{
						Type:     EventThinkingDelta,
						Step:     stepNum,
						Thinking: ev.Thinking,
					})
				case llm.EventUsage:
					if ev.Model != "" {
						actualModel = ev.Model
					}
					if ev.Usage != nil && !ev.Usage.IsEmpty() {
						attemptUsage.Merge(*ev.Usage)
						sawStepUsage = true
						return sendStream(Event{
							Type: EventUsage,
							Step: stepNum,
							Usage: &UsageEvent{
								Model: actualModel,
								Usage: ev.Usage.Clone(),
							},
						})
					}
				}
				return nil
			})

			if streamErr == nil {
				if err := turnCtx.Err(); err != nil {
					// Preserve any provider-reported usage even if the turn context
					// expired or was canceled right as the stream completed.
					if !resp.Usage.IsEmpty() {
						usageAcc.RecordStep(resp.Usage)
					} else {
						usageAcc.RecordInterruptedStep(attemptUsage)
					}
					if ctx.Err() != nil {
						return finish(StopCanceled, partialText.String(), runnerClosed(), "", "model stream canceled", ctx.Err())
					}
					return finish(StopBudgetExhausted, partialText.String(), runnerClosed(), "", "duration budget exhausted during model stream", err)
				}
				break
			}

			if emitErr != nil {
				return TurnResult{}, emitErr
			}

			// Preserve any real provider-reported usage emitted before the stream failed
			// in cumulative/budget totals without clobbering LastRequest occupancy.
			if !attemptUsage.IsEmpty() {
				usageAcc.AddAttempt(attemptUsage)
			} else if !resp.Usage.IsEmpty() {
				usageAcc.AddAttempt(resp.Usage)
			}

			// Ctrl+C during model streaming: cancel this turn ONLY, preserving the JS window & variables!
			if ctx.Err() != nil || turnCtx.Err() != nil || llm.ErrorKindOf(streamErr) == llm.ErrKindCanceled {
				usageAcc.RecordInterruptedStep(llm.Usage{})
				if ctx.Err() == nil && turnCtx.Err() != nil {
					return finish(StopBudgetExhausted, partialText.String(), runnerClosed(), "", "duration budget exhausted during model stream", turnCtx.Err())
				}
				return finish(StopCanceled, partialText.String(), runnerClosed(), "", "model stream canceled", streamErr)
			}

			if attempt >= maxRetries || !llm.IsRetryableError(streamErr) {
				usageAcc.RecordInterruptedStep(llm.Usage{})
				return finish(StopStreamError, partialText.String(), runnerClosed(), "", streamErr.Error(), streamErr)
			}

			if budget.MaxTotalTokens > 0 && usageAcc.BudgetedTokens() >= budget.MaxTotalTokens {
				usageAcc.RecordInterruptedStep(llm.Usage{})
				return finish(StopBudgetExhausted, partialText.String(), runnerClosed(), "", fmt.Sprintf("token budget (%d) exhausted", budget.MaxTotalTokens), nil)
			}

			retryNum := attempt + 1
			delay := l.cfg.StreamRetry.backoffDelay(retryNum, streamErr)
			if err := send(Event{
				Type: EventStreamRetry,
				Step: stepNum,
				StreamRetry: &StreamRetryEvent{
					Attempt:          retryNum,
					MaxRetries:       maxRetries,
					DelayMs:          delay.Milliseconds(),
					ErrorKind:        llm.ErrorKindOf(streamErr),
					Error:            streamErr.Error(),
					HadPartialOutput: hadPartialOutput,
				},
			}); err != nil {
				return TurnResult{}, err
			}

			if sleepErr := l.cfg.StreamRetry.sleep(turnCtx, delay); sleepErr != nil {
				usageAcc.RecordInterruptedStep(llm.Usage{})
				if ctx.Err() != nil {
					return finish(StopCanceled, partialText.String(), runnerClosed(), "", "canceled during stream retry backoff", ctx.Err())
				}
				if turnCtx.Err() != nil {
					return finish(StopBudgetExhausted, partialText.String(), runnerClosed(), "", "duration budget exhausted during stream retry backoff", turnCtx.Err())
				}
				return finish(StopStreamError, partialText.String(), runnerClosed(), "", sleepErr.Error(), sleepErr)
			}
		}

		if resp.Model != "" {
			actualModel = resp.Model
		}
		stepUsage := resp.Usage
		if stepUsage.IsEmpty() && !attemptUsage.IsEmpty() {
			stepUsage = attemptUsage
		}
		usageAcc.RecordStep(stepUsage)
		if inTok := stepUsage.ContextInputTokens(clientProto); inTok != nil && *inTok > 0 {
			// Record configured request model alias (not provider snapshot ID) so
			// aliases like "claude-sonnet-4" do not spuriously reset the baseline.
			baseline.record(l.cfg.Model, *inTok, sentBaseMsgCount, sentOverheadChars)
		} else {
			baseline.reset()
		}
		if !stepUsage.IsEmpty() {
			if !sawStepUsage {
				if err := send(Event{
					Type: EventUsage,
					Step: stepNum,
					Usage: &UsageEvent{
						Model: actualModel,
						Usage: stepUsage.Clone(),
					},
				}); err != nil {
					return TurnResult{}, err
				}
			}
		}
		assistantMsg := resp.Message()
		lastText = assistantMsg.TextContent()
		if inRepairStep && len(working) > 0 && working[len(working)-1].Role == llm.RoleAssistant && !working[len(working)-1].HasToolCalls() {
			// Replace the failed draft assistant message so persisted history keeps
			// valid alternating roles without storing the ephemeral repair prompt.
			working[len(working)-1] = assistantMsg
			baseline.reset()
		} else {
			working = append(working, assistantMsg)
		}

		validateFinalOutput := func(candidateText, notice string) (done bool, res TurnResult, err error) {
			if l.cfg.OutputSchema == nil {
				r, fErr := finish(StopCompleted, candidateText, runnerClosed(), notice, "", nil)
				return true, r, fErr
			}
			valErr := l.cfg.OutputSchema.ValidateJSON(candidateText)
			if valErr == nil {
				r, fErr := finish(StopCompleted, candidateText, runnerClosed(), notice, "", nil)
				return true, r, fErr
			}
			attemptNum := 1
			if repairAttempted {
				attemptNum = 2
			}
			candidateRepairPrompt := buildOutputRepairPrompt(l.cfg.OutputSchema, valErr)
			canRepair, skipReason := checkOutputRepairEligibility(
				ctx,
				turnCtx,
				repairAttempted,
				steps,
				maxSteps,
				budget,
				usageAcc.BudgetedTokens(),
				turnDeadline,
				l.nowTime(),
			)
			// Pre-check context window headroom before committing will_repair=true so
			// insufficient context window skips repair cleanly with outcome="output_invalid"
			// rather than emitting will_repair=true followed by context_limit.
			if canRepair {
				if tp, ok := l.cfg.Compactor.(*ThinkingPruner); ok && tp != nil {
					estProto := clientProto
					if !llm.IsConcreteProtocol(estProto) {
						estProto = tp.cfg.Protocol
					}
					nextEst := estimateContextOccupancy(
						&baseline,
						working,
						systemPrompt+"\n\n"+candidateRepairPrompt,
						nil,
						estProto,
						effectiveCtxWindow,
						tp.cfg.ReservedOutputTokens,
						l.cfg.MaxTokens,
						caps.MaxOutputTokens,
					)
					baseMsgCount := 0
					if baseline.valid {
						baseMsgCount = baseline.msgCount
					}
					dryPrune := tp.evaluateAndPrune(cloneMessages(working), nextEst, resolvePrunePolicy(tp), baseMsgCount)
					if dryPrune.ExceedsWindow {
						canRepair = false
						skipReason = "context_budget_exhausted"
					}
				}
			}
			if sendErr := send(Event{
				Type: EventOutputValidationFailed,
				Step: stepNum,
				OutputValidationFailed: &OutputValidationFailedEvent{
					Attempt:    attemptNum,
					Error:      valErr.Error(),
					WillRepair: canRepair,
					SkipReason: skipReason,
				},
			}); sendErr != nil {
				return true, TurnResult{}, sendErr
			}
			if canRepair {
				repairAttempted = true
				pendingRepair = true
				repairPrompt = candidateRepairPrompt
				return false, TurnResult{}, nil
			}
			cause := fmt.Errorf("%w: %v", ErrOutputValidationFailed, valErr)
			r, fErr := finish(StopCompleted, candidateText, runnerClosed(), notice, valErr.Error(), cause)
			return true, r, fErr
		}

		respToolCalls := assistantMsg.ToolCalls()
		// No tool calls -> natural completion (or single tool-disabled schema repair).
		if len(respToolCalls) == 0 {
			if done, res, err := validateFinalOutput(lastText, ""); done {
				return res, err
			}
			continue
		}

		// Final wrap-up or repair step disallows further tool execution even if a model
		// emits tool calls despite tools being omitted from the request.
		if toolsDisabled {
			stopReason, stopDetail := finalStepStopOutcome(mergedReminder, maxSteps, budget, timeLimitFromCtx)
			if inRepairStep {
				stopDetail = "output schema repair step disallowed tool execution"
			}
			for _, tc := range respToolCalls {
				payload := marshalToolFeedback(ToolCallResultEvent{
					CallID:   tc.ID,
					ToolName: tc.Name,
					Status:   StatusBudgetExhausted,
					IsError:  true,
					Error: &ToolError{
						Status:  StatusBudgetExhausted,
						Message: stopDetail + "; tool execution disabled on final step",
					},
				}, nil, "")
				working = append(working, llm.ToolResultMessage(tc.ID, tc.Name, payload, true))
			}
			wrapUpNotice := "final wrap-up step disallowed further tool execution"
			if inRepairStep {
				wrapUpNotice = "output schema repair step disallowed tool execution"
			}
			if inRepairStep || strings.TrimSpace(lastText) != "" {
				if done, res, err := validateFinalOutput(lastText, wrapUpNotice); done {
					return res, err
				}
				continue
			}
			return finish(stopReason, lastText, runnerClosed(), wrapUpNotice, stopDetail, nil)
		}

		// Execute each validated tool call sequentially in this persistent window.
		for idx, tc := range respToolCalls {
			appendSkippedRemaining := func(from int, status, reason string) {
				for k := from; k < len(respToolCalls); k++ {
					rem := respToolCalls[k]
					payload := marshalToolFeedback(ToolCallResultEvent{
						CallID:   rem.ID,
						ToolName: rem.Name,
						Status:   status,
						IsError:  true,
						Error: &ToolError{
							Status:  status,
							Message: reason,
						},
					}, nil, "")
					working = append(working, llm.ToolResultMessage(rem.ID, rem.Name, payload, true))
				}
			}

			// Enforce MaxToolCalls budget without leaving unpaired tool_use in history.
			if budget.MaxToolCalls > 0 && toolCalls >= budget.MaxToolCalls {
				appendSkippedRemaining(idx, StatusBudgetExhausted, fmt.Sprintf("tool call budget (%d) exhausted", budget.MaxToolCalls))
				return finish(StopBudgetExhausted, lastText, runnerClosed(), "", fmt.Sprintf("tool call budget (%d) exhausted", budget.MaxToolCalls), nil)
			}

			// Reject unknown tools cleanly as a verifiable capability_missing failure.
			if tc.Name != l.cfg.ToolName {
				if err := send(Event{
					Type: EventToolCallStart,
					Step: stepNum,
					ToolCall: &ToolCallStartEvent{
						CallID:       tc.ID,
						ToolName:     tc.Name,
						RawArguments: append(json.RawMessage(nil), tc.Arguments...),
					},
				}); err != nil {
					return TurnResult{}, err
				}
				resEv := ToolCallResultEvent{
					CallID:   tc.ID,
					ToolName: tc.Name,
					Status:   StatusCapabilityMissing,
					IsError:  true,
					Error: &ToolError{
						Status:  StatusCapabilityMissing,
						Code:    "unknown_tool",
						Message: fmt.Sprintf("tool %q is not available; only %q is exposed", tc.Name, l.cfg.ToolName),
					},
				}
				if err := send(Event{
					Type:       EventToolCallResult,
					Step:       stepNum,
					ToolResult: &resEv,
				}); err != nil {
					return TurnResult{}, err
				}
				var guardMsg string
				if guardEv, triggered := guard.Observe(tc.Name, tc.ID, false, "", nil, resEv, nil); triggered {
					guardMsg = guardEv.Message
					if err := send(Event{
						Type:      EventLoopGuard,
						Step:      stepNum,
						LoopGuard: guardEv,
					}); err != nil {
						return TurnResult{}, err
					}
				}
				working = append(working, llm.ToolResultMessage(tc.ID, tc.Name, marshalToolFeedback(resEv, nil, guardMsg), true))
				continue
			}

			// Parse single-tool arguments {code, inputs}.
			parsedArgs, parseErr := parseRunCodeArguments(tc.Arguments)
			if parseErr != nil {
				if err := send(Event{
					Type: EventToolCallStart,
					Step: stepNum,
					ToolCall: &ToolCallStartEvent{
						CallID:       tc.ID,
						ToolName:     tc.Name,
						RawArguments: append(json.RawMessage(nil), tc.Arguments...),
					},
				}); err != nil {
					return TurnResult{}, err
				}
				resEv := ToolCallResultEvent{
					CallID:   tc.ID,
					ToolName: tc.Name,
					Status:   StatusInvalidArguments,
					IsError:  true,
					Error: &ToolError{
						Status:  StatusInvalidArguments,
						Code:    "invalid_arguments",
						Message: parseErr.Error(),
					},
				}
				if err := send(Event{
					Type:       EventToolCallResult,
					Step:       stepNum,
					ToolResult: &resEv,
				}); err != nil {
					return TurnResult{}, err
				}
				var guardMsg string
				if guardEv, triggered := guard.Observe(tc.Name, tc.ID, false, "", nil, resEv, nil); triggered {
					guardMsg = guardEv.Message
					if err := send(Event{
						Type:      EventLoopGuard,
						Step:      stepNum,
						LoopGuard: guardEv,
					}); err != nil {
						return TurnResult{}, err
					}
				}
				working = append(working, llm.ToolResultMessage(tc.ID, tc.Name, marshalToolFeedback(resEv, nil, guardMsg), true))
				continue
			}

			if err := send(Event{
				Type: EventToolCallStart,
				Step: stepNum,
				ToolCall: &ToolCallStartEvent{
					CallID:       tc.ID,
					ToolName:     tc.Name,
					Code:         parsedArgs.Code,
					Inputs:       parsedArgs.Inputs,
					RawArguments: append(json.RawMessage(nil), tc.Arguments...),
				},
			}); err != nil {
				return TurnResult{}, err
			}

			// Single-use permission check (when configured). A single loop run NEVER
			// caches or self-grants future permissions across calls.
			if l.cfg.PermissionDecider != nil {
				permCounter++
				reqID := fmt.Sprintf("perm-%d-%d", stepNum, permCounter)
				permReq := PermissionRequest{
					RequestID:  reqID,
					CallID:     tc.ID,
					ToolName:   tc.Name,
					Capability: tc.Name,
					Code:       parsedArgs.Code,
					Inputs:     parsedArgs.Inputs,
				}
				if err := send(Event{
					Type: EventPermissionRequest,
					Step: stepNum,
					PermissionRequest: &PermissionRequestEvent{
						RequestID:  permReq.RequestID,
						CallID:     permReq.CallID,
						ToolName:   permReq.ToolName,
						Capability: permReq.Capability,
						Code:       permReq.Code,
						Inputs:     permReq.Inputs,
					},
				}); err != nil {
					return TurnResult{}, err
				}

				reply, decErr := l.cfg.PermissionDecider.Decide(turnCtx, permReq)
				if turnCtx.Err() != nil {
					// Canceled while waiting for permission (JS has NOT started -> window preserved!).
					appendSkippedRemaining(idx, string(mode.StatusCanceled), "canceled while awaiting permission")
					if ctx.Err() != nil {
						return finish(StopCanceled, lastText, runnerClosed(), "", "canceled while awaiting permission", ctx.Err())
					}
					return finish(StopBudgetExhausted, lastText, runnerClosed(), "", "duration budget exhausted while awaiting permission", turnCtx.Err())
				}

				allowed := decErr == nil && reply.Decision == PermissionAllow
				reason := strings.TrimSpace(reply.Reason)
				if decErr != nil {
					if reason == "" {
						reason = decErr.Error()
					}
				}
				decision := PermissionDeny
				if allowed {
					decision = PermissionAllow
				}
				if err := send(Event{
					Type: EventPermissionReply,
					Step: stepNum,
					PermissionReply: &PermissionReplyEvent{
						RequestID: reqID,
						CallID:    tc.ID,
						Decision:  decision,
						Reason:    reason,
						Scope:     PermissionScopeOnce,
					},
				}); err != nil {
					return TurnResult{}, err
				}

				if !allowed {
					if reason == "" {
						reason = "permission denied by host"
					}
					resEv := ToolCallResultEvent{
						CallID:   tc.ID,
						ToolName: tc.Name,
						Status:   StatusPermissionDenied,
						IsError:  true,
						Error: &ToolError{
							Status:  StatusPermissionDenied,
							Code:    "permission_denied",
							Message: reason,
						},
					}
					if err := send(Event{
						Type:       EventToolCallResult,
						Step:       stepNum,
						ToolResult: &resEv,
					}); err != nil {
						return TurnResult{}, err
					}
					var guardMsg string
					if l.cfg.OnPermissionDeny != DenyStopTurn {
						if guardEv, triggered := guard.Observe(tc.Name, tc.ID, false, "", nil, resEv, nil); triggered {
							guardMsg = guardEv.Message
							if err := send(Event{
								Type:      EventLoopGuard,
								Step:      stepNum,
								LoopGuard: guardEv,
							}); err != nil {
								return TurnResult{}, err
							}
						}
					}
					working = append(working, llm.ToolResultMessage(tc.ID, tc.Name, marshalToolFeedback(resEv, nil, guardMsg), true))
					if l.cfg.OnPermissionDeny == DenyStopTurn {
						appendSkippedRemaining(idx+1, StatusPermissionDenied, "skipped after permission denial")
						return finish(StopPermissionDenied, lastText, runnerClosed(), "", reason, decErr)
					}
					continue
				}
			}

			// Missing execution window -> verifiable capability_missing failure.
			if l.cfg.Runner == nil {
				resEv := ToolCallResultEvent{
					CallID:   tc.ID,
					ToolName: tc.Name,
					Status:   StatusCapabilityMissing,
					IsError:  true,
					Error: &ToolError{
						Status:  StatusCapabilityMissing,
						Code:    "no_runner",
						Message: "no execution window is configured for this loop",
					},
				}
				if err := send(Event{
					Type:       EventToolCallResult,
					Step:       stepNum,
					ToolResult: &resEv,
				}); err != nil {
					return TurnResult{}, err
				}
				var guardMsg string
				if guardEv, triggered := guard.Observe(tc.Name, tc.ID, false, "", nil, resEv, nil); triggered {
					guardMsg = guardEv.Message
					if err := send(Event{
						Type:      EventLoopGuard,
						Step:      stepNum,
						LoopGuard: guardEv,
					}); err != nil {
						return TurnResult{}, err
					}
				}
				working = append(working, llm.ToolResultMessage(tc.ID, tc.Name, marshalToolFeedback(resEv, nil, guardMsg), true))
				continue
			}

			toolCalls++
			execRes, execErr := l.cfg.Runner.Execute(turnCtx, ExecRequest{
				CallID:   tc.ID,
				ToolName: tc.Name,
				Code:     parsedArgs.Code,
				Inputs:   parsedArgs.Inputs,
				Timeout:  l.cfg.ToolTimeout,
			})

			// Emit background_logs if any were buffered before/during this execution.
			var bgEv *BackgroundLogsEvent
			if len(execRes.BackgroundLogs) > 0 || execRes.BackgroundLogsTruncated || execRes.BackgroundLogsDropped > 0 {
				bgEv = &BackgroundLogsEvent{
					CallID:    tc.ID,
					Entries:   execRes.BackgroundLogs,
					Truncated: execRes.BackgroundLogsTruncated,
					Dropped:   execRes.BackgroundLogsDropped,
				}
				if err := send(Event{
					Type:           EventBackgroundLogs,
					Step:           stepNum,
					BackgroundLogs: bgEv,
				}); err != nil {
					return TurnResult{}, err
				}
			}

			// 1. Unconfirmed write / lost receipt -> NEVER replay; hand control back for verification!
			if execRes.Unconfirmed || errors.Is(execErr, ErrUnconfirmedWrite) {
				errObj := execRes.Error
				if errObj == nil {
					msg := "write operation lost receipt; external state must be verified before retrying"
					if execErr != nil {
						msg = execErr.Error()
					}
					errObj = &ToolError{
						Status:  StatusUnconfirmedWrite,
						Code:    "unconfirmed_write",
						Message: msg,
					}
				}
				notice := execRes.Notice
				if notice == "" {
					notice = "Execution outcome is unconfirmed after write dispatch; automatic replay was suppressed. Verify external state before continuing."
				}
				notice = appendNotice(notice, unknownWriteFeedbackNotice(execRes.Receipts))
				resEv := ToolCallResultEvent{
					BackgroundWarnings: execRes.BackgroundWarnings,

					CallID:         tc.ID,
					ToolName:       tc.Name,
					Index:          execRes.Index,
					VMGeneration:   execRes.VMGeneration,
					Status:         StatusUnconfirmedWrite,
					IsError:        true,
					Logs:           execRes.Logs,
					LogsTruncated:  execRes.LogsTruncated,
					LogsDropped:    execRes.LogsDropped,
					Error:          errObj,
					SessionClosed:  execRes.SessionClosed || runnerClosed(),
					SessionRebuilt: execRes.SessionRebuilt,
					Notice:         notice,
					Unconfirmed:    true,
					Receipts:       cloneTurnSummary(execRes.Receipts),
				}
				if err := send(Event{
					Type:       EventToolCallResult,
					Step:       stepNum,
					ToolResult: &resEv,
				}); err != nil {
					return TurnResult{}, err
				}
				working = append(working, llm.ToolResultMessage(tc.ID, tc.Name, marshalToolFeedback(resEv, bgEv, ""), true))
				appendSkippedRemaining(idx+1, StatusUnconfirmedWrite, "skipped: prior tool call requires external verification")
				return finish(StopPendingVerification, lastText, resEv.SessionClosed, notice, errObj.Message, execErr)
			}

			// 2. Ctrl+C / cancel during JS execution -> soft interrupt (window survives unless stuck past grace).
			isCanceled := turnCtx.Err() != nil ||
				execRes.Status == string(mode.StatusCanceled) ||
				execRes.Status == string(mode.StatusInterrupted) ||
				errors.Is(execErr, mode.ErrCanceled) ||
				(errors.Is(execErr, mode.ErrInterrupted) && !errors.Is(execErr, mode.ErrTimeout))
			if isCanceled {
				status := execRes.Status
				if status == "" || status == StatusCompleted || status == string(mode.StatusClosed) {
					status = string(mode.StatusCanceled)
				}
				sessClosed := execRes.SessionClosed || runnerClosed()
				notice := execRes.Notice
				if notice == "" || execRes.sourceNoticeOnly {
					if sessClosed {
						notice = appendNotice("Execution interrupted; the JS window was destroyed and previous variables were lost.", notice)
					} else {
						notice = appendNotice("Execution interrupted mid-turn; the JS window and variables were preserved, though partial state may have changed.", notice)
					}
				}
				notice = appendNotice(notice, unknownWriteFeedbackNotice(execRes.Receipts))
				errObj := execRes.Error
				if errObj == nil {
					msg := "execution canceled"
					if execErr != nil {
						msg = execErr.Error()
					} else if turnCtx.Err() != nil {
						msg = turnCtx.Err().Error()
					}
					errObj = &ToolError{
						Status:  status,
						Message: msg,
					}
				}
				resEv := ToolCallResultEvent{
					BackgroundWarnings: execRes.BackgroundWarnings,

					CallID:         tc.ID,
					ToolName:       tc.Name,
					Index:          execRes.Index,
					VMGeneration:   execRes.VMGeneration,
					Status:         status,
					IsError:        true,
					Logs:           execRes.Logs,
					LogsTruncated:  execRes.LogsTruncated,
					LogsDropped:    execRes.LogsDropped,
					Error:          errObj,
					StatePartial:   execRes.StatePartial,
					SessionClosed:  sessClosed,
					SessionRebuilt: execRes.SessionRebuilt,
					Notice:         notice,
					Receipts:       cloneTurnSummary(execRes.Receipts),
				}
				if err := send(Event{
					Type:       EventToolCallResult,
					Step:       stepNum,
					ToolResult: &resEv,
				}); err != nil {
					return TurnResult{}, err
				}
				working = append(working, llm.ToolResultMessage(tc.ID, tc.Name, marshalToolFeedback(resEv, bgEv, ""), true))
				appendSkippedRemaining(idx+1, status, "skipped after execution cancellation")

				if ctx.Err() == nil && turnCtx.Err() != nil {
					return finish(StopBudgetExhausted, lastText, sessClosed, notice, "duration budget exhausted during tool execution", turnCtx.Err())
				}
				cause := ctx.Err()
				if cause == nil {
					cause = execErr
				}
				return finish(StopCanceled, lastText, sessClosed, notice, errObj.Message, cause)
			}

			// 3. Normal execution outcome (completed, runtime/syntax error, timeout, capability_missing).
			status := execRes.Status
			if execRes.CapabilityMissing || errors.Is(execErr, ErrCapabilityMissing) {
				status = StatusCapabilityMissing
			}
			if status == "" {
				if execErr != nil {
					status = string(mode.StatusRuntimeError)
				} else {
					status = StatusCompleted
				}
			}
			isError := execErr != nil || status != StatusCompleted
			errObj := execRes.Error
			if isError && errObj == nil {
				msg := status
				if execErr != nil {
					msg = execErr.Error()
				}
				errObj = &ToolError{
					Status:  status,
					Message: msg,
				}
			}

			resEv := ToolCallResultEvent{
				BackgroundWarnings: execRes.BackgroundWarnings,

				CallID:         tc.ID,
				ToolName:       tc.Name,
				Index:          execRes.Index,
				VMGeneration:   execRes.VMGeneration,
				Status:         status,
				IsError:        isError,
				HasResult:      execRes.HasResult,
				Result:         execRes.Value,
				Preview:        execRes.Preview,
				Truncated:      execRes.Truncated,
				IsNull:         execRes.IsNull,
				IsUndefined:    execRes.IsUndefined,
				Logs:           execRes.Logs,
				LogsTruncated:  execRes.LogsTruncated,
				LogsDropped:    execRes.LogsDropped,
				Error:          errObj,
				StatePartial:   execRes.StatePartial,
				SessionClosed:  execRes.SessionClosed || runnerClosed(),
				SessionRebuilt: execRes.SessionRebuilt,
				Notice:         execRes.Notice,
				Receipts:       cloneTurnSummary(execRes.Receipts),
			}
			resEv.Notice = appendNotice(resEv.Notice, unknownWriteFeedbackNotice(execRes.Receipts))
			resEv.Notice = appendNotice(resEv.Notice, buildResultTruncationHint(resEv, execRes.SourceTruncated))
			if err := send(Event{
				Type:       EventToolCallResult,
				Step:       stepNum,
				ToolResult: &resEv,
			}); err != nil {
				return TurnResult{}, err
			}
			var guardMsg string
			if guardEv, triggered := guard.Observe(tc.Name, tc.ID, true, parsedArgs.Code, parsedArgs.Inputs, resEv, bgEv); triggered {
				guardMsg = guardEv.Message
				if err := send(Event{
					Type:      EventLoopGuard,
					Step:      stepNum,
					LoopGuard: guardEv,
				}); err != nil {
					return TurnResult{}, err
				}
			}
			working = append(working, llm.ToolResultMessage(tc.ID, tc.Name, marshalToolFeedback(resEv, bgEv, guardMsg), isError))
		}
	}
}

type runCodeArgs struct {
	Code   string
	Inputs map[string]any
}

func parseRunCodeArguments(raw json.RawMessage) (runCodeArgs, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return runCodeArgs{}, errors.New("tool arguments must be a JSON object with required field \"code\"")
	}
	var wire struct {
		Code   *string         `json:"code"`
		Inputs json.RawMessage `json:"inputs"`
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&wire); err != nil {
		return runCodeArgs{}, fmt.Errorf("invalid tool arguments: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return runCodeArgs{}, errors.New("invalid tool arguments: trailing JSON tokens")
	}
	if wire.Code == nil {
		return runCodeArgs{}, errors.New("invalid tool arguments: missing required string field \"code\"")
	}
	var inputs map[string]any
	if len(bytes.TrimSpace(wire.Inputs)) > 0 && string(bytes.TrimSpace(wire.Inputs)) != "null" {
		if err := json.Unmarshal(wire.Inputs, &inputs); err != nil {
			return runCodeArgs{}, fmt.Errorf("invalid tool arguments: \"inputs\" must be a JSON object or null: %w", err)
		}
	}
	return runCodeArgs{
		Code:   *wire.Code,
		Inputs: inputs,
	}, nil
}

type toolFeedbackPayload struct {
	BackgroundWarnings
	Index                   int64                 `json:"index,omitempty"`
	VMGeneration            int                   `json:"vm_generation,omitempty"`
	Status                  string                `json:"status"`
	HasResult               bool                  `json:"has_result"`
	Result                  any                   `json:"result,omitempty"`
	Preview                 bool                  `json:"preview,omitempty"`
	Truncated               bool                  `json:"truncated,omitempty"`
	IsNull                  bool                  `json:"is_null,omitempty"`
	IsUndefined             bool                  `json:"is_undefined,omitempty"`
	Logs                    []mode.LogEntry       `json:"logs,omitempty"`
	LogsTruncated           bool                  `json:"logs_truncated,omitempty"`
	LogsDropped             int                   `json:"logs_dropped,omitempty"`
	BackgroundLogs          []mode.LogEntry       `json:"background_logs,omitempty"`
	BackgroundLogsTruncated bool                  `json:"background_logs_truncated,omitempty"`
	BackgroundLogsDropped   int                   `json:"background_logs_dropped,omitempty"`
	Error                   *ToolError            `json:"error,omitempty"`
	StatePartial            bool                  `json:"state_partial,omitempty"`
	SessionClosed           bool                  `json:"session_closed,omitempty"`
	SessionRebuilt          bool                  `json:"session_rebuilt,omitempty"`
	Notice                  string                `json:"notice,omitempty"`
	Unconfirmed             bool                  `json:"unconfirmed,omitempty"`
	Receipts                *receipts.TurnSummary `json:"receipts,omitempty"`
}

func cloneTurnSummary(in *receipts.TurnSummary) *receipts.TurnSummary {
	if in == nil {
		return nil
	}
	cp := *in
	if len(in.MutatedPaths) > 0 {
		cp.MutatedPaths = append([]string(nil), in.MutatedPaths...)
	}
	if len(in.UnknownPaths) > 0 {
		cp.UnknownPaths = append([]string(nil), in.UnknownPaths...)
	}
	if len(in.Items) > 0 {
		cp.Items = make([]receipts.Receipt, len(in.Items))
		for i, item := range in.Items {
			rc := item
			if item.Diff != nil {
				d := *item.Diff
				rc.Diff = &d
			}
			if item.Command != nil {
				cm := *item.Command
				if item.Command.ExitCode != nil {
					ec := *item.Command.ExitCode
					cm.ExitCode = &ec
				}
				rc.Command = &cm
			}
			cp.Items[i] = rc
		}
	}
	return &cp
}

func unknownWriteFeedbackNotice(r *receipts.TurnSummary) string {
	if r == nil || !r.HasUnknownWrite {
		return ""
	}
	if len(r.UnknownPaths) > 0 {
		shown := r.UnknownPaths
		suffix := ""
		if len(shown) > 8 {
			suffix = fmt.Sprintf(" (+%d more)", len(shown)-8)
			shown = shown[:8]
		}
		return fmt.Sprintf(
			"WARNING: One or more mutating host operations had an unknown outcome after interruption/timeout (targets: %s%s). Inspect current on-disk/external state before retrying any mutating action; do NOT blindly replay writes or commands.",
			strings.Join(shown, ", "),
			suffix,
		)
	}
	return "WARNING: One or more mutating host operations had an unknown outcome after interruption/timeout. Inspect current on-disk/external state before retrying any mutating action; do NOT blindly replay writes or commands."
}

func marshalToolFeedback(ev ToolCallResultEvent, bg *BackgroundLogsEvent, extraNotice string) string {
	p := toolFeedbackPayload{
		BackgroundWarnings: ev.BackgroundWarnings,

		Index:          ev.Index,
		VMGeneration:   ev.VMGeneration,
		Status:         ev.Status,
		HasResult:      ev.HasResult,
		Result:         ev.Result,
		Preview:        ev.Preview,
		Truncated:      ev.Truncated,
		IsNull:         ev.IsNull,
		IsUndefined:    ev.IsUndefined,
		Logs:           ev.Logs,
		LogsTruncated:  ev.LogsTruncated,
		LogsDropped:    ev.LogsDropped,
		Error:          ev.Error,
		StatePartial:   ev.StatePartial,
		SessionClosed:  ev.SessionClosed,
		SessionRebuilt: ev.SessionRebuilt,
		Notice:         appendNotice(ev.Notice, extraNotice),
		Unconfirmed:    ev.Unconfirmed,
		Receipts:       ev.Receipts,
	}
	if bg != nil {
		p.BackgroundLogs = bg.Entries
		p.BackgroundLogsTruncated = bg.Truncated
		p.BackgroundLogsDropped = bg.Dropped
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return fmt.Sprintf(`{"status":%q}`, ev.Status)
	}
	return string(raw)
}
