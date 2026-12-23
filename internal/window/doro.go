package window

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/tui"
	"github.com/klarkxy/doro/mode"
)

// DoroConfig configures the `doro` Agent participant attached to a Window.
type DoroConfig struct {
	// Name defaults to "doro".
	Name string
	// Client is the LLM streaming client. When nil, the window runs in pure REPL mode.
	Client llm.Client
	// Model is the initial active model name.
	Model string
	// AllowedModels is the allowlist of pre-configured models that `doro.set({ model })`
	// may switch between. If empty and Model != "", defaults to []string{Model}.
	AllowedModels []string
	// System is the optional system prompt supplied by the host.
	System            string
	MaxTokens         int
	MaxSteps          int
	MaxToolCalls      int
	PermissionDecider agent.PermissionDecider
}

// DoroParticipant implements the Agent side (`doro`) of the unified Participant
// contract. It maintains private LLM conversation history, tracks the last seen
// public turn sequence (`lastSeenSeq`) for append-only incremental context, and
// strictly rejects any privilege escalation in `doro.set(...)`.
type DoroParticipant struct {
	win    *Window
	name   string
	client llm.Client
	system string

	mu            sync.Mutex
	model         string
	allowedModels []string
	allowedSet    map[string]bool
	maxTokens     int
	maxSteps      int
	maxToolCalls  int
	decider       agent.PermissionDecider

	history        []llm.Message
	lastSeenSeq    int64
	totalSteps     int
	totalToolCalls int
}

var _ Participant = (*DoroParticipant)(nil)

func newDoroParticipant(win *Window, cfg DoroConfig) *DoroParticipant {
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = "doro"
	}
	allowedSet := make(map[string]bool)
	var allowed []string
	addModel := func(m string) {
		m = strings.TrimSpace(m)
		if m != "" && !allowedSet[m] {
			allowedSet[m] = true
			allowed = append(allowed, m)
		}
	}
	for _, m := range cfg.AllowedModels {
		addModel(m)
	}
	if cfg.Model != "" {
		addModel(cfg.Model)
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" && len(allowed) > 0 {
		model = allowed[0]
	}

	return &DoroParticipant{
		win:           win,
		name:          name,
		client:        cfg.Client,
		system:        cfg.System,
		model:         model,
		allowedModels: allowed,
		allowedSet:    allowedSet,
		maxTokens:     cfg.MaxTokens,
		maxSteps:      cfg.MaxSteps,
		maxToolCalls:  cfg.MaxToolCalls,
		decider:       cfg.PermissionDecider,
	}
}

// Name returns the Agent participant's actor name (default "doro").
func (d *DoroParticipant) Name() string {
	return d.name
}

// Status returns read-only status metadata for `doro.status()`.
func (d *DoroParticipant) Status() ParticipantStatus {
	d.mu.Lock()
	defer d.mu.Unlock()
	return ParticipantStatus{
		Name:            d.name,
		Kind:            "agent",
		Available:       d.client != nil,
		Model:           d.model,
		AllowedModels:   slices.Clone(d.allowedModels),
		ContextMessages: len(d.history),
		LastSeenTurn:    d.lastSeenSeq,
		Steps:           d.totalSteps,
		ToolCalls:       d.totalToolCalls,
	}
}

// Set updates strictly safe, non-privileged Agent settings (`{ model }`).
// Attempting to modify trust, capabilities, presets, api_key, endpoint, or any
// unknown key is strictly refused with ErrPrivilegeEscalation.
func (d *DoroParticipant) Set(opts map[string]any) (map[string]any, error) {
	if d.client == nil {
		return nil, ErrModelNotConfigured
	}
	if len(opts) == 0 {
		return nil, fmt.Errorf("%w: doro.set(opts) requires at least one allowed option (model)", mode.ErrInvalidArgument)
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	var nextModel string
	hasModel := false
	for k, v := range opts {
		switch k {
		case "model":
			s, ok := v.(string)
			if !ok || strings.TrimSpace(s) == "" {
				return nil, fmt.Errorf("%w: doro.set({ model }) requires a non-empty string", mode.ErrInvalidArgument)
			}
			s = strings.TrimSpace(s)
			if !d.allowedSet[s] {
				return nil, fmt.Errorf("%w: %q is not in allowed models %v", ErrModelNotAllowed, s, d.allowedModels)
			}
			nextModel = s
			hasModel = true
		case "trust", "trust_mode", "api_key", "apiKey", "key", "endpoint", "base_url", "baseURL", "presets", "capabilities", "modules", "workdir", "workdirs":
			return nil, fmt.Errorf("%w: doro.set() cannot modify %q (security/capability and credential settings are immutable inside the window)", ErrPrivilegeEscalation, k)
		default:
			return nil, fmt.Errorf("%w: doro.set() does not accept %q (only \"model\" is permitted)", ErrPrivilegeEscalation, k)
		}
	}

	if hasModel {
		d.model = nextModel
	}
	return map[string]any{
		"model":          d.model,
		"allowed_models": slices.Clone(d.allowedModels),
	}, nil
}

// Compact trims older messages in the Agent's private conversation history while
// preserving the most recent turns (keeping tool_call / tool_result pairs valid).
func (d *DoroParticipant) Compact() map[string]any {
	d.mu.Lock()
	defer d.mu.Unlock()

	before := len(d.history)
	if before > 4 {
		// Keep a valid suffix starting at a RoleUser message so tool_call/tool_result pairs stay intact.
		cut := before - 4
		for cut < before && d.history[cut].Role != llm.RoleUser {
			cut++
		}
		if cut >= before {
			// Fallback: scan backward from before-4 to find the latest RoleUser boundary after index 0.
			for i := before - 5; i > 0; i-- {
				if d.history[i].Role == llm.RoleUser {
					cut = i
					break
				}
			}
		}
		if cut > 0 && cut < before {
			d.history = slices.Clone(d.history[cut:])
		}
	}
	return map[string]any{
		"before": before,
		"after":  len(d.history),
	}
}

// Forget clears the Agent's private conversation history and advances lastSeenSeq
// to the current public record head so future asks start cleanly.
func (d *DoroParticipant) Forget() map[string]any {
	d.mu.Lock()
	before := len(d.history)
	d.history = nil
	d.lastSeenSeq = d.win.record.LastSeq()
	d.mu.Unlock()
	return map[string]any{
		"cleared_messages": before,
		"last_seen_turn":   d.lastSeenSeq,
	}
}

// resetForSessionReset clears private history and resets lastSeenSeq to 0 on session.reset().
func (d *DoroParticipant) resetForSessionReset() {
	d.mu.Lock()
	d.history = nil
	d.lastSeenSeq = 0
	d.mu.Unlock()
}

// markSeen advances lastSeenSeq monotonically so originating comment turns
// already answered by doro are not replayed as new unseen public turns.
func (d *DoroParticipant) markSeen(seq int64) {
	d.mu.Lock()
	if seq > d.lastSeenSeq {
		d.lastSeenSeq = seq
	}
	d.mu.Unlock()
}

// Ask lends the window floor to `doro` via mode.Session.BorrowFloor, appends any
// newly seen public turns (folded identically to the screen) to `doro`'s context,
// executes the Agent loop inside the shared window, and returns `doro`'s final text.
func (d *DoroParticipant) Ask(ctx context.Context, prompt string) (any, error) {
	if d.client == nil {
		return nil, ErrModelNotConfigured
	}
	question := strings.TrimSpace(prompt)
	if question == "" {
		return nil, fmt.Errorf("%w: doro.ask(msg) requires a non-empty prompt string", mode.ErrInvalidArgument)
	}

	return d.win.borrowForAgent(ctx, d, question)
}

func (d *DoroParticipant) runOnBorrowedFloor(floorCtx context.Context, floorDepth int, question string, emit func(tui.WindowEvent) error) (string, error) {
	d.mu.Lock()
	model := d.model
	maxTokens := d.maxTokens
	maxSteps := d.maxSteps
	maxToolCalls := d.maxToolCalls
	decider := d.decider
	prevHistory := slices.Clone(d.history)
	seenSeq := d.lastSeenSeq
	d.mu.Unlock()

	// Gather ONLY newly added public turns since lastSeenSeq (append-only for cache friendliness).
	// Exclude turns that are solely the current ask invocation itself if not yet appended.
	newPublicTurns := d.win.record.Since(seenSeq)
	maxObservedSeq := seenSeq
	if len(newPublicTurns) > 0 {
		maxObservedSeq = newPublicTurns[len(newPublicTurns)-1].TurnSeq
	}

	var userMsgBuilder strings.Builder
	if summary := d.win.record.FormatTurnsForAgent(newPublicTurns); summary != "" {
		userMsgBuilder.WriteString(summary)
		userMsgBuilder.WriteString("\n\n")
	}
	userMsgBuilder.WriteString(question)

	runner := &windowFloorRunner{
		win:        d.win,
		actor:      d.name,
		floorDepth: floorDepth,
	}

	loop, err := agent.NewLoop(agent.Config{
		Client:            d.client,
		Runner:            runner,
		Model:             model,
		System:            d.system,
		MaxTokens:         maxTokens,
		Budget:            agent.Budget{MaxSteps: maxSteps, MaxToolCalls: maxToolCalls},
		PermissionDecider: decider,
		InitialHistory:    prevHistory,
	})
	if err != nil {
		return "", err
	}

	var agentEmit func(agent.Event) error
	if emit != nil {
		agentEmit = func(ev agent.Event) error {
			we := tui.FromAgentEvent(d.name, floorDepth, ev)
			if ev.Type == agent.EventToolCallResult && ev.ToolResult != nil {
				if seq, ok := runner.turnSeqForCall(ev.ToolResult.CallID); ok {
					we.TurnIndex = int(seq)
				}
			}
			return emit(we)
		}
	}

	res, runErr := loop.RunTurn(floorCtx, agent.TurnInput{UserMessage: userMsgBuilder.String()}, agentEmit)

	// Advance lastSeenSeq to cover both pre-turn public turns and any turns executed
	// during this ask so the next ask only sees newly added turns after this point.
	latestSeq := d.win.record.LastSeq()
	if maxObservedSeq > latestSeq {
		latestSeq = maxObservedSeq
	}

	d.mu.Lock()
	d.history = loop.History()
	d.lastSeenSeq = latestSeq
	d.totalSteps += res.Steps
	d.totalToolCalls += res.ToolCalls
	d.mu.Unlock()

	if runErr != nil {
		return "", runErr
	}
	if res.StopReason != agent.StopCompleted && res.FinalText == "" {
		if res.Error != "" {
			return "", fmt.Errorf("doro stopped (%s): %s", res.StopReason, res.Error)
		}
		return "", fmt.Errorf("doro stopped (%s)", res.StopReason)
	}
	return res.FinalText, nil
}

// windowFloorRunner executes `run_code` calls from agent.Loop directly inside
// the borrowed floor frame of *Window, recording every turn in PublicRecord and
// storing `_n` so both human and Agent can inspect folded results.
type windowFloorRunner struct {
	win        *Window
	actor      string
	floorDepth int

	mu          sync.Mutex
	callTurnSeq map[string]int64
}

func (r *windowFloorRunner) Closed() bool {
	return r.win.Closed()
}

func (r *windowFloorRunner) turnSeqForCall(callID string) (int64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.callTurnSeq == nil {
		return 0, false
	}
	seq, ok := r.callTurnSeq[callID]
	return seq, ok
}

func (r *windowFloorRunner) Execute(ctx context.Context, req agent.ExecRequest) (agent.ExecResult, error) {
	sess := r.win.currentSession()
	if sess == nil || sess.Closed() {
		return agent.ExecResult{
			Status:            agent.StatusCapabilityMissing,
			SessionClosed:     true,
			CapabilityMissing: true,
			Error: &agent.ToolError{
				Status:  agent.StatusCapabilityMissing,
				Code:    "no_session",
				Message: "no runtime window is attached",
			},
		}, agent.ErrCapabilityMissing
	}

	res, err := sess.Submit(ctx, mode.Request{
		Actor:   r.actor,
		Code:    req.Code,
		Inputs:  req.Inputs,
		Timeout: req.Timeout,
	})

	turn := PublicTurn{
		Actor:       r.actor,
		FloorDepth:  r.floorDepth,
		Code:        req.Code,
		IsHuman:     false,
		Status:      res.Status,
		HasResult:   res.HasResult,
		Result:      res.Value,
		IsNull:      res.IsNull,
		IsUndefined: res.IsUndefined,
		Preview:     res.Preview,
		Truncated:   res.Truncated,
		Logs:        res.Logs,
	}
	if res.Error != nil {
		turn.ErrorMessage = res.Error.Message
	} else if err != nil {
		turn.ErrorMessage = err.Error()
	}
	seq := r.win.record.Append(turn)

	r.mu.Lock()
	if r.callTurnSeq == nil {
		r.callTurnSeq = make(map[string]int64)
	}
	r.callTurnSeq[req.CallID] = seq
	r.mu.Unlock()

	if res.HasResult && !res.IsUndefined && !res.Preview && !res.SessionClosed {
		r.win.storeTurnResultBinding(ctx, r.actor, seq, res.Value)
	}

	out := agent.ExecResult{
		SessionID:               res.SessionID,
		Status:                  string(res.Status),
		HasResult:               res.HasResult,
		Value:                   res.Value,
		Preview:                 res.Preview,
		Truncated:               res.Truncated,
		IsNull:                  res.IsNull,
		IsUndefined:             res.IsUndefined,
		Logs:                    res.Logs,
		LogsTruncated:           res.LogsTruncated,
		LogsDropped:             res.LogsDropped,
		BackgroundLogs:          res.BackgroundLogs,
		BackgroundLogsTruncated: res.BackgroundLogsTruncated,
		BackgroundLogsDropped:   res.BackgroundLogsDropped,
		StatePartial:            res.StatePartial,
		SessionClosed:           res.SessionClosed || sess.Closed(),
	}
	if res.Error != nil {
		out.Error = &agent.ToolError{
			Status:   string(res.Error.Status),
			Message:  res.Error.Message,
			Filename: res.Error.Filename,
			Line:     res.Error.Line,
			Column:   res.Error.Column,
			Stack:    res.Error.Stack,
		}
	}
	if err != nil && out.Error == nil {
		out.Error = &agent.ToolError{
			Status:  out.Status,
			Message: err.Error(),
		}
	}
	return out, err
}
