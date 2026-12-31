package window

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/mode"
)

// DefaultMaxPublicContextBytes caps how many bytes of unseen public window
// turns are injected into a single doro.ask() prompt before older turns are
// summarized with an omission notice. Negative values disable the budget.
const DefaultMaxPublicContextBytes = 64 * 1024

// ResolvedModelProfile holds effective per-model parameters resolved on startup
// and whenever the active model changes via `doro.set({ model })`.
type ResolvedModelProfile struct {
	Model        string
	MaxTokens    int
	Effort       llm.ReasoningEffort
	Capabilities llm.Capabilities
	Compat       llm.CompatConfig
}

// DoroConfig configures the `doro` Agent participant attached to a Window.
type DoroConfig struct {
	// Name defaults to "doro". Must differ from Config.HumanActor.
	Name string
	// Client is the LLM streaming client. When nil, the window runs in pure REPL mode.
	Client llm.Client
	// Model is the initial active model name. Required unless AllowedModels is non-empty.
	Model string
	// AllowedModels is the strict allowlist of pre-configured models that
	// `doro.set({ model })` may switch between. When empty and Model != "",
	// defaults to []string{Model}.
	AllowedModels []string
	// System is the optional system prompt supplied by the host.
	System            string
	InitialHistory    []llm.Message
	MaxTokens         int
	Effort            llm.ReasoningEffort
	Capabilities      llm.Capabilities
	MaxSteps          int
	MaxToolCalls      int
	MaxDuration       time.Duration
	MaxTotalTokens    int64
	Compactor         agent.Compactor
	PermissionDecider agent.PermissionDecider

	// ResolveModel optionally re-resolves effective model capabilities, context
	// window, max tokens, effort, and compat settings on initialization and
	// whenever `doro.set({ model })` switches models.
	ResolveModel func(model string) (ResolvedModelProfile, error)

	// ToolTimeout sets the per-tool-call soft timeout for Agent `run_code` calls.
	// Zero defaults to agent.DefaultToolTimeout (30s) unless DisableToolTimeout is true.
	ToolTimeout        time.Duration
	DisableToolTimeout bool

	// MaxPublicContextBytes bounds newly seen public turns injected per ask.
	// Zero uses DefaultMaxPublicContextBytes (64 KiB); negative disables the cap.
	MaxPublicContextBytes int
}

// DoroParticipant implements the Agent side (`doro`) of the unified Participant
// contract. It maintains private LLM conversation history, tracks the last seen
// public turn sequence (`lastSeenSeq`) for append-only incremental context, and
// strictly rejects any privilege escalation in `doro.set(...)`.
type DoroParticipant struct {
	win                   *Window
	name                  string
	client                llm.Client
	system                string
	dynamicProjectPrompt  bool
	systemBeforeProject   string
	systemAfterProject    string
	toolTimeout           time.Duration
	maxPublicContextBytes int
	resolveModel          func(model string) (ResolvedModelProfile, error)
	baseCapabilities      llm.Capabilities

	mu             sync.Mutex
	primary        bool
	provider       string
	disclosure     *OnboardingDisclosure
	available      bool
	offlineReason  string
	historyMinSeq  int64
	left           atomic.Bool
	model          string
	allowedModels  []string
	allowedSet     map[string]bool
	maxTokens      int
	effort         llm.ReasoningEffort
	capabilities   llm.Capabilities
	compat         llm.CompatConfig
	maxSteps       int
	maxToolCalls   int
	maxDuration    time.Duration
	maxTotalTokens int64
	compactor      agent.Compactor
	decider        agent.PermissionDecider

	history              []llm.Message
	contextBaseline      agent.ContextBaselineSnapshot
	modelGen             uint64
	forgetGen            uint64
	compactGen           uint64
	lastSeenSeq          int64
	pendingAskWarningSeq int64
	totalSteps           int
	totalToolCalls       int
	activeLoop           atomic.Pointer[agent.Loop]
}

var _ Participant = (*DoroParticipant)(nil)

func newDoroParticipant(win *Window, cfg DoroConfig) (*DoroParticipant, error) {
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

	model := strings.TrimSpace(cfg.Model)
	// Only default AllowedModels to [Model] when AllowedModels was not supplied.
	if len(allowed) == 0 && model != "" {
		addModel(model)
	}
	if model == "" && len(allowed) > 0 {
		model = allowed[0]
	}
	if model == "" {
		return nil, fmt.Errorf("%w: Agent.Model or Agent.AllowedModels is required when Agent.Client is configured", mode.ErrInvalidArgument)
	}

	if cfg.MaxDuration < 0 {
		return nil, fmt.Errorf("%w: Agent.MaxDuration must be >= 0 (got %s)", mode.ErrInvalidArgument, cfg.MaxDuration)
	}
	if cfg.MaxTotalTokens < 0 {
		return nil, fmt.Errorf("%w: Agent.MaxTotalTokens must be >= 0 (got %d)", mode.ErrInvalidArgument, cfg.MaxTotalTokens)
	}

	toolTimeout := cfg.ToolTimeout
	if toolTimeout == 0 && !cfg.DisableToolTimeout {
		toolTimeout = agent.DefaultToolTimeout
	}
	maxCtxBytes := cfg.MaxPublicContextBytes
	if maxCtxBytes == 0 {
		maxCtxBytes = DefaultMaxPublicContextBytes
	}

	effMaxTokens := cfg.MaxTokens
	effEffort := cfg.Effort
	effCaps := resolveFallbackCapabilities(cfg.Client, model, cfg.Capabilities)
	var effCompat llm.CompatConfig
	if cfg.ResolveModel != nil {
		profile, err := cfg.ResolveModel(model)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", mode.ErrInvalidArgument, err)
		}
		norm, err := normalizeAndValidateProfile(profile)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", mode.ErrInvalidArgument, err)
		}
		effMaxTokens = norm.MaxTokens
		effEffort = norm.Effort
		effCaps = norm.Capabilities
		effCompat = norm.Compat
	} else {
		norm, err := normalizeAndValidateProfile(ResolvedModelProfile{
			Model:        model,
			MaxTokens:    effMaxTokens,
			Effort:       effEffort,
			Capabilities: effCaps,
		})
		if err != nil {
			return nil, fmt.Errorf("%w: %v", mode.ErrInvalidArgument, err)
		}
		effMaxTokens = norm.MaxTokens
		effEffort = norm.Effort
		effCaps = norm.Capabilities
	}

	d := &DoroParticipant{
		win:                   win,
		name:                  name,
		client:                cfg.Client,
		system:                cfg.System,
		toolTimeout:           toolTimeout,
		maxPublicContextBytes: maxCtxBytes,
		resolveModel:          cfg.ResolveModel,
		baseCapabilities:      cfg.Capabilities,
		primary:               true,
		available:             cfg.Client != nil,
		model:                 model,
		allowedModels:         allowed,
		allowedSet:            allowedSet,
		maxTokens:             effMaxTokens,
		effort:                effEffort,
		capabilities:          effCaps,
		compat:                effCompat,
		maxSteps:              cfg.MaxSteps,
		maxToolCalls:          cfg.MaxToolCalls,
		maxDuration:           cfg.MaxDuration,
		maxTotalTokens:        cfg.MaxTotalTokens,
		compactor:             cfg.Compactor,
		decider:               cfg.PermissionDecider,
		history:               llm.CloneMessages(cfg.InitialHistory),
	}
	d.initDynamicProjectPrompt()
	return d, nil
}

func resolveFallbackCapabilities(client llm.Client, model string, base llm.Capabilities) llm.Capabilities {
	var adapterCaps llm.Capabilities
	if cp, ok := client.(llm.CapabilitiesProvider); ok {
		adapterCaps = cp.Capabilities(model)
	} else if pp, ok := client.(llm.ProtocolProvider); ok {
		adapterCaps = llm.DefaultCapabilities(pp.Protocol(), model)
	}
	return llm.MergeCapabilities(adapterCaps, base)
}

// History returns a deep copy of the Agent's private conversation history.
func (d *DoroParticipant) History() []llm.Message {
	d.mu.Lock()
	defer d.mu.Unlock()
	return llm.CloneMessages(d.history)
}

// Name returns the Agent participant's actor name (default "doro").
func (d *DoroParticipant) Name() string {
	return d.name
}

// Left reports whether this participant has left the session.
func (d *DoroParticipant) Left() bool {
	if d == nil {
		return true
	}
	return d.left.Load()
}

// SetAvailable updates whether this participant is currently online/reachable.
// When available is false, asks addressed to this participant fail cleanly with
// ErrParticipantUnavailable instead of misrouting to another participant.
func (d *DoroParticipant) SetAvailable(available bool, reason string) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.available = available && d.client != nil
	if d.available {
		d.offlineReason = ""
	} else {
		d.offlineReason = strings.TrimSpace(reason)
	}
	d.mu.Unlock()
}

func (d *DoroParticipant) isAvailable() bool {
	if d == nil || d.left.Load() {
		return false
	}
	d.mu.Lock()
	avail := d.available && d.client != nil
	d.mu.Unlock()
	return avail
}

func (d *DoroParticipant) offlineReasonText() string {
	if d == nil {
		return ""
	}
	d.mu.Lock()
	r := d.offlineReason
	d.mu.Unlock()
	return r
}

// Status returns read-only status metadata for `doro.status()`.
func (d *DoroParticipant) Status() ParticipantStatus {
	d.mu.Lock()
	defer d.mu.Unlock()
	allowed := slices.Clone(d.allowedModels)
	if allowed == nil {
		allowed = []string{}
	}
	capsCopy := d.capabilities
	var capsPtr *llm.Capabilities
	if !capsCopy.IsEmpty() {
		capsPtr = &capsCopy
	}
	var discPtr *OnboardingDisclosure
	if d.disclosure != nil {
		cp := *d.disclosure
		cp.GrantedCapabilities = slices.Clone(cp.GrantedCapabilities)
		discPtr = &cp
	}
	left := d.left.Load()
	return ParticipantStatus{
		Name:            d.name,
		Kind:            "agent",
		Primary:         d.primary,
		Active:          !left,
		Available:       !left && d.available && d.client != nil,
		OfflineReason:   d.offlineReason,
		Model:           d.model,
		Provider:        d.provider,
		AllowedModels:   allowed,
		Effort:          d.effort,
		ContextWindow:   d.capabilities.ContextWindow,
		Capabilities:    capsPtr,
		ContextMessages: len(d.history),
		LastSeenTurn:    d.lastSeenSeq,
		Steps:           d.totalSteps,
		ToolCalls:       d.totalToolCalls,
		Disclosure:      discPtr,
	}
}

func (d *DoroParticipant) statusMap() map[string]any {
	st := d.Status()
	out := map[string]any{
		"name":             st.Name,
		"kind":             st.Kind,
		"primary":          st.Primary,
		"active":           st.Active,
		"available":        st.Available,
		"model":            st.Model,
		"allowed_models":   st.AllowedModels,
		"context_messages": st.ContextMessages,
		"last_seen_turn":   st.LastSeenTurn,
		"steps":            st.Steps,
		"tool_calls":       st.ToolCalls,
	}
	if st.Provider != "" {
		out["provider"] = st.Provider
	}
	if st.OfflineReason != "" {
		out["offline_reason"] = st.OfflineReason
	}
	if st.ContextWindow > 0 {
		out["context_window"] = st.ContextWindow
	}
	if st.Effort != "" {
		out["effort"] = string(st.Effort)
	}
	if st.Capabilities != nil {
		out["capabilities"] = capabilitiesToMap(*st.Capabilities)
	}
	if st.Disclosure != nil {
		out["disclosure"] = st.Disclosure.toMap()
	}
	return out
}

func normalizeAndValidateProfile(p ResolvedModelProfile) (ResolvedModelProfile, error) {
	if p.MaxTokens < 0 {
		return ResolvedModelProfile{}, fmt.Errorf("max_tokens must be >= 0 (got %d)", p.MaxTokens)
	}
	if err := p.Capabilities.Validate(); err != nil {
		return ResolvedModelProfile{}, err
	}
	if err := p.Compat.Validate(); err != nil {
		return ResolvedModelProfile{}, err
	}
	eff := llm.NormalizeEffort(string(p.Effort))
	normCaps := p.Capabilities.Normalize()
	if err := llm.ValidateEffort(eff, normCaps); err != nil {
		return ResolvedModelProfile{}, err
	}
	return ResolvedModelProfile{
		Model:        strings.TrimSpace(p.Model),
		MaxTokens:    p.MaxTokens,
		Effort:       eff,
		Capabilities: normCaps,
		Compat:       p.Compat.Clone(),
	}, nil
}

func capabilitiesToMap(c llm.Capabilities) map[string]any {
	c = c.Normalize()
	m := map[string]any{}
	if c.Reasoning.IsKnown() {
		m["reasoning"] = string(c.Reasoning)
	}
	if c.PromptCaching.IsKnown() {
		m["prompt_caching"] = string(c.PromptCaching)
	}
	if c.ToolCall.IsKnown() {
		m["tool_call"] = string(c.ToolCall)
	}
	if c.StructuredOutput.IsKnown() {
		m["structured_output"] = string(c.StructuredOutput)
	}
	if c.ContextWindow > 0 {
		m["context_window"] = c.ContextWindow
	}
	if c.MaxOutputTokens > 0 {
		m["max_output_tokens"] = c.MaxOutputTokens
	}
	return m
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

	var nextModel string
	hasModel := false
	for k, v := range opts {
		switch k {
		case "model":
			s, ok := v.(string)
			if !ok || strings.TrimSpace(s) == "" {
				return nil, fmt.Errorf("%w: doro.set({ model }) requires a non-empty string", mode.ErrInvalidArgument)
			}
			nextModel = strings.TrimSpace(s)
			hasModel = true
		case "trust", "trust_mode", "api_key", "apiKey", "key", "endpoint", "base_url", "baseURL", "host_caps", "presets", "capabilities", "modules", "workdir", "workdirs":
			return nil, fmt.Errorf("%w: doro.set() cannot modify %q (security/capability and credential settings are immutable inside the window)", ErrPrivilegeEscalation, k)
		default:
			return nil, fmt.Errorf("%w: doro.set() does not accept %q (only \"model\" is permitted)", ErrPrivilegeEscalation, k)
		}
	}

	d.mu.Lock()
	if hasModel && !d.allowedSet[nextModel] {
		allowed := slices.Clone(d.allowedModels)
		d.mu.Unlock()
		return nil, fmt.Errorf("%w: %q is not in allowed models %v", ErrModelNotAllowed, nextModel, allowed)
	}
	var myGen uint64
	if hasModel {
		d.modelGen++
		myGen = d.modelGen
	}
	resolver := d.resolveModel
	client := d.client
	baseCaps := d.baseCapabilities
	curEffort := d.effort
	d.mu.Unlock()

	// Invoke any external ResolveModel callback outside d.mu so callbacks that
	// inspect participant status/history never deadlock.
	var (
		resolvedProfile ResolvedModelProfile
		hasResolved     bool
		fallbackCaps    llm.Capabilities
	)
	if hasModel {
		if resolver != nil {
			profile, err := resolver(nextModel)
			if err != nil {
				return nil, fmt.Errorf("%w: switch model to %q: %v", mode.ErrInvalidArgument, nextModel, err)
			}
			norm, err := normalizeAndValidateProfile(profile)
			if err != nil {
				return nil, fmt.Errorf("%w: switch model to %q: %v", mode.ErrInvalidArgument, nextModel, err)
			}
			resolvedProfile = norm
			hasResolved = true
		} else {
			fallbackCaps = resolveFallbackCapabilities(client, nextModel, baseCaps).Normalize()
			if err := fallbackCaps.Validate(); err != nil {
				return nil, fmt.Errorf("%w: switch model to %q: %v", mode.ErrInvalidArgument, nextModel, err)
			}
			if err := llm.ValidateEffort(curEffort, fallbackCaps); err != nil {
				return nil, fmt.Errorf("%w: switch model to %q: %v", mode.ErrInvalidArgument, nextModel, err)
			}
		}
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	// Only commit if no newer concurrent Set call superseded this generation.
	if hasModel && d.modelGen == myGen {
		if hasResolved {
			d.model = nextModel
			d.maxTokens = resolvedProfile.MaxTokens
			d.effort = resolvedProfile.Effort
			d.capabilities = resolvedProfile.Capabilities
			d.compat = resolvedProfile.Compat
			d.contextBaseline = agent.ContextBaselineSnapshot{}
		} else {
			if err := llm.ValidateEffort(d.effort, fallbackCaps); err != nil {
				return nil, fmt.Errorf("%w: switch model to %q: %v", mode.ErrInvalidArgument, nextModel, err)
			}
			d.model = nextModel
			d.capabilities = fallbackCaps
			d.contextBaseline = agent.ContextBaselineSnapshot{}
		}
	}
	res := map[string]any{
		"model":          d.model,
		"allowed_models": slices.Clone(d.allowedModels),
	}
	if d.capabilities.ContextWindow > 0 {
		res["context_window"] = d.capabilities.ContextWindow
	}
	if d.effort != "" {
		res["effort"] = string(d.effort)
	}
	if !d.capabilities.IsEmpty() {
		res["capabilities"] = capabilitiesToMap(d.capabilities)
	}
	return res, nil
}

func (d *DoroParticipant) effectiveCompactor(base agent.Compactor) agent.Compactor {
	if base == nil {
		return nil
	}
	switch c := base.(type) {
	case *agent.DevCompactor:
		cp := *c
		if cp.State == nil {
			cp.State = d.win.TaskStateProvider()
		}
		if cp.Redact == nil {
			cp.Redact = d.win.redactFunc()
		}
		return &cp
	case *agent.ThinkingPruner:
		return &agent.DevCompactor{
			Thinking: c,
			State:    d.win.TaskStateProvider(),
			Redact:   d.win.redactFunc(),
		}
	default:
		return base
	}
}

func (d *DoroParticipant) forcedDevCompactor(base agent.Compactor, caps llm.Capabilities, maxTokens int, proto llm.Protocol) *agent.DevCompactor {
	var dc agent.DevCompactor
	switch c := base.(type) {
	case *agent.DevCompactor:
		if c != nil {
			dc = *c
		}
	case *agent.ThinkingPruner:
		dc.Thinking = c
	}
	if dc.State == nil {
		dc.State = d.win.TaskStateProvider()
	}
	if dc.Redact == nil {
		dc.Redact = d.win.redactFunc()
	}
	if dc.ContextWindow <= 0 && caps.ContextWindow > 0 {
		dc.ContextWindow = caps.ContextWindow
	}
	if dc.ReservedOutputTokens <= 0 {
		if maxTokens > 0 {
			dc.ReservedOutputTokens = maxTokens
		} else if caps.MaxOutputTokens > 0 {
			dc.ReservedOutputTokens = caps.MaxOutputTokens
		}
	}
	if !llm.IsConcreteProtocol(dc.Protocol) && llm.IsConcreteProtocol(proto) {
		dc.Protocol = proto
	}
	if dc.KeepRecent <= 0 {
		// Manual doro.compact() targets compacting typical short/medium windows
		// (e.g., 6-8 messages) down to a concise checkpoint + recent turns.
		dc.KeepRecent = 4
	}
	return &dc
}

// Compact triggers history compaction via Loop.RequestCompact() when invoked
// inside an active Agent turn (lock-free, no deadlock), or immediately executes
// DevCompactor.CompactForced with the Window's live TaskStateProvider between
// turns (#416).
func (d *DoroParticipant) Compact() map[string]any {
	if lp := d.activeLoop.Load(); lp != nil {
		lp.RequestCompact()
		d.mu.Lock()
		before := len(d.history)
		d.mu.Unlock()
		return map[string]any{
			"before":    before,
			"after":     before,
			"requested": true,
			"in_turn":   true,
		}
	}

	d.mu.Lock()
	before := len(d.history)
	hist := llm.CloneMessages(d.history)
	baseComp := d.compactor
	caps := d.capabilities
	maxTokens := d.maxTokens
	client := d.client
	startForgetGen := d.forgetGen
	d.mu.Unlock()

	if before == 0 {
		return map[string]any{
			"before":    0,
			"after":     0,
			"compacted": false,
		}
	}

	var proto llm.Protocol
	if pp, ok := client.(llm.ProtocolProvider); ok {
		proto = pp.Protocol()
	}
	forced := d.forcedDevCompactor(baseComp, caps, maxTokens, proto)
	compacted, err := forced.CompactForced(context.Background(), hist)
	if err != nil {
		return map[string]any{
			"before":    before,
			"after":     before,
			"compacted": false,
			"error":     err.Error(),
		}
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.forgetGen != startForgetGen {
		return map[string]any{
			"before":    before,
			"after":     len(d.history),
			"compacted": false,
		}
	}
	d.history = compacted
	d.contextBaseline = agent.ContextBaselineSnapshot{}
	d.compactGen++
	after := len(d.history)
	return map[string]any{
		"before":    before,
		"after":     after,
		"compacted": true,
	}
}

// Forget clears the Agent's private conversation history and advances lastSeenSeq
// to the latest appended public turn so future asks start cleanly.
func (d *DoroParticipant) Forget() map[string]any {
	d.mu.Lock()
	before := len(d.history)
	d.history = nil
	d.contextBaseline = agent.ContextBaselineSnapshot{}
	d.forgetGen++
	d.pendingAskWarningSeq = 0
	d.lastSeenSeq = d.win.record.LatestAppendedSeq()
	lastSeen := d.lastSeenSeq
	d.mu.Unlock()
	return map[string]any{
		"cleared_messages": before,
		"last_seen_turn":   lastSeen,
	}
}

// markSeen advances lastSeenSeq monotonically so originating ask turns already
// answered by doro are not replayed as new unseen public turns.
func (d *DoroParticipant) markSeen(seq int64, hasWarnings bool) {
	d.mu.Lock()
	// An outer ask finishes after the inner loop commits. Its reserved
	// sequence can already be behind lastSeenSeq. Only the receipt is new.
	if hasWarnings {
		d.pendingAskWarningSeq = seq
	}
	if seq > d.lastSeenSeq {
		d.lastSeenSeq = seq
	}
	d.mu.Unlock()
}

// Ask lends the window floor to `doro` via mode.Session.BorrowFloor, appends any
// newly seen public turns (folded identically to the screen) to `doro`'s context,
// executes the Agent loop inside the shared window, and returns `doro`'s final text.
//
// When called directly from Go on an idle window (FloorDepth == 0), Ask starts
// a root turn via Window.Submit so the floor stack is initialized properly.
func (d *DoroParticipant) Ask(ctx context.Context, question string) (any, error) {
	if d == nil || d.left.Load() {
		return nil, ErrParticipantNotFound
	}
	if d.client == nil {
		return nil, ErrModelNotConfigured
	}
	if !d.isAvailable() {
		reason := d.offlineReasonText()
		if reason != "" {
			return nil, fmt.Errorf("%w: %s (%s)", ErrParticipantUnavailable, d.name, reason)
		}
		return nil, fmt.Errorf("%w: %s", ErrParticipantUnavailable, d.name)
	}
	if strings.TrimSpace(question) == "" {
		return nil, fmt.Errorf("%w: %s.ask(msg) requires a non-empty prompt string", mode.ErrInvalidArgument, d.name)
	}

	if d.win.Closed() {
		return nil, mode.ErrClosed
	}

	sess := d.win.currentSession()
	// Route through root Window.Submit when idle OR when the underlying VM needs
	// rebuild after HardInterrupt; capture the exact untruncated FinalText via
	// Window's Go-side hook so >64 KiB replies never suffer mode.Result Preview truncation.
	if sess == nil || sess.Closed() || sess.FloorDepth() == 0 {
		var (
			gotVal any
			gotErr error
		)
		var submitReq console.SubmitRequest
		if d == d.win.doro {
			quoted, err := json.Marshal(question)
			if err != nil {
				return nil, err
			}
			submitReq = console.SubmitRequest{
				Actor:      d.win.user.Name(),
				Code:       fmt.Sprintf("await doro.ask(%s)", string(quoted)),
				FloorDepth: 0,
			}
		} else {
			rawMention := "@" + d.name + " " + question
			code, cls := console.PrepareInput(rawMention, true)
			submitReq = console.SubmitRequest{
				Actor:          d.win.user.Name(),
				Code:           code,
				Classification: cls,
				FloorDepth:     0,
			}
		}
		_, submitErr := d.win.Submit(ctx, submitReq, func(ev console.WindowEvent) error {
			if ev.Type == console.EventToolCallResult && ev.ToolResult != nil && ev.Actor == d.win.user.Name() && ev.FloorDepth == 0 {
				if ev.ToolResult.IsError && ev.ToolResult.Error != nil {
					gotErr = fmt.Errorf("%s", ev.ToolResult.Error.Message)
				} else if ev.ToolResult.HasResult {
					gotVal = ev.ToolResult.Result
				}
			}
			return nil
		})
		if submitErr != nil {
			return nil, submitErr
		}
		if gotErr != nil {
			return nil, gotErr
		}
		if fullText, ok := d.win.lastDirectReplyFor(d.name); ok {
			return fullText, nil
		}
		return gotVal, nil
	}

	return d.win.borrowForAgent(ctx, d, question)
}

func (d *DoroParticipant) runOnBorrowedFloor(
	floorCtx context.Context,
	sess *mode.Session,
	floorDepth int,
	question string,
	emit func(console.WindowEvent) error,
) (string, error) {
	if d.left.Load() {
		return "", ErrParticipantNotFound
	}
	if !d.isAvailable() {
		reason := d.offlineReasonText()
		if reason != "" {
			return "", fmt.Errorf("%w: %s (%s)", ErrParticipantUnavailable, d.name, reason)
		}
		return "", fmt.Errorf("%w: %s", ErrParticipantUnavailable, d.name)
	}

	d.mu.Lock()
	model := d.model
	maxTokens := d.maxTokens
	effort := d.effort
	maxSteps := d.maxSteps
	maxToolCalls := d.maxToolCalls
	maxDuration := d.maxDuration
	maxTotalTokens := d.maxTotalTokens
	compactor := d.compactor
	decider := d.decider
	caps := d.capabilities
	compat := d.compat.Clone()
	prevHistory := llm.CloneMessages(d.history)
	prevBaseline := d.contextBaseline
	startForgetGen := d.forgetGen
	startCompactGen := d.compactGen
	seenSeq := d.lastSeenSeq
	if d.historyMinSeq > seenSeq {
		seenSeq = d.historyMinSeq
	}
	pendingSeq := d.pendingAskWarningSeq
	d.mu.Unlock()

	// Gather ONLY newly added public turns since lastSeenSeq (append-only for cache friendliness).
	newPublicTurns := d.win.record.Since(seenSeq)
	maxObservedSeq := seenSeq
	if len(newPublicTurns) > 0 {
		maxObservedSeq = newPublicTurns[len(newPublicTurns)-1].TurnSeq
	}

	if pendingSeq != 0 {
		if t, ok := d.win.record.Get(pendingSeq); ok {
			receipt := PublicTurn{TurnSeq: pendingSeq, BackgroundWarnings: t.BackgroundWarnings}
			newPublicTurns = append([]PublicTurn{receipt}, newPublicTurns...)
		}
	}

	var userMsgBuilder strings.Builder
	budget := d.maxPublicContextBytes
	if budget < 0 {
		budget = 0
	}
	if summary := d.win.record.FormatTurnsForAgentWithBudget(newPublicTurns, budget); summary != "" {
		userMsgBuilder.WriteString(summary)
		userMsgBuilder.WriteString("\n\n")
	}
	userMsgBuilder.WriteString(question)

	sessID, vmGen := d.win.currentIdentity()
	if sessID == "" && sess != nil {
		sessID = sess.ID()
	}
	parentOrigin := d.win.currentExecOrigin(floorCtx)
	var (
		frameID       uint64
		parentTurnSeq int64
	)
	if top, ok := sess.FloorTop(); ok {
		frameID = top.FrameID
		parentTurnSeq = top.ParentTurnSeq
	}
	if parentTurnSeq == 0 {
		parentTurnSeq = parentOrigin.turnSeq
	}
	subID := d.win.submission(floorCtx).Number
	if subID != 0 && d.win.isSubmissionTakenOver(subID) {
		return "", context.Canceled
	}

	runner := &windowFloorRunner{
		win:           d.win,
		participant:   d,
		subID:         subID,
		sess:          sess,
		actor:         d.name,
		floorDepth:    floorDepth,
		sessionID:     sessID,
		vmGen:         vmGen,
		frameID:       frameID,
		parentEventID: parentOrigin.eventID,
		parentTurnSeq: parentTurnSeq,
		emit:          emit,
	}

	var initBaseline *agent.ContextBaselineSnapshot
	if prevBaseline.Valid {
		cp := prevBaseline
		initBaseline = &cp
	}

	liveSystem := d.effectiveSystemPrompt(floorCtx)
	loop, err := agent.NewLoop(agent.Config{
		Client: d.client,
		Runner: runner,
		Model:  model,
		System: liveSystem,
		SystemPromptProvider: func(stepCtx context.Context) string {
			if stepCtx == nil {
				stepCtx = floorCtx
			}
			return d.effectiveSystemPrompt(stepCtx)
		},
		MaxTokens:         maxTokens,
		Effort:            effort,
		Capabilities:      caps,
		Compat:            compat,
		ToolTimeout:       d.toolTimeout,
		Budget:            agent.Budget{MaxSteps: maxSteps, MaxToolCalls: maxToolCalls, MaxDuration: maxDuration, MaxTotalTokens: maxTotalTokens},
		Compactor:         d.effectiveCompactor(compactor),
		PermissionDecider: d.win.wrapSubmissionPermissionDecider(subID, decider),
		InitialHistory:    prevHistory,
		InitialBaseline:   initBaseline,
	})
	if err != nil {
		return "", err
	}

	agentEmit := func(ev agent.Event) error {
		if d.left.Load() {
			return ErrParticipantNotFound
		}
		switch ev.Type {
		case agent.EventToolCallStart:
			if ev.ToolCall != nil {
				runner.recordCallStart(ev.ToolCall.CallID, ev.ToolCall.Code)
				if runner.eventIDForCall(ev.ToolCall.CallID) == "" {
					runner.recordCallEventID(ev.ToolCall.CallID, d.win.nextEventID(subID))
				}
			}
		case agent.EventToolCallResult:
			if ev.ToolResult != nil {
				if _, exists := runner.turnSeqForCall(ev.ToolResult.CallID); !exists {
					// Tool call was skipped before Execute (permission denied, unknown tool,
					// or invalid arguments) yet rendered to screen -> record it in PublicRecord.
					code := runner.codeForCall(ev.ToolResult.CallID)
					turn := PublicTurn{
						SessionID:      sessID,
						VMGeneration:   vmGen,
						EventID:        runner.eventIDForCall(ev.ToolResult.CallID),
						ParentEventID:  parentOrigin.eventID,
						CallID:         ev.ToolResult.CallID,
						ParentTurnSeq:  parentTurnSeq,
						FloorFrameID:   frameID,
						Actor:          d.name,
						ActorKind:      console.ActorAgent,
						FloorDepth:     floorDepth,
						Code:           code,
						IsHuman:        false,
						Status:         mode.Status(ev.ToolResult.Status),
						HasResult:      ev.ToolResult.HasResult,
						Result:         ev.ToolResult.Result,
						ValueAvailable: false,
						IsNull:         ev.ToolResult.IsNull,
						IsUndefined:    ev.ToolResult.IsUndefined,
						Preview:        ev.ToolResult.Preview,
						Truncated:      ev.ToolResult.Truncated,
						Logs:           ev.ToolResult.Logs,
						LogsTruncated:  ev.ToolResult.LogsTruncated,
						LogsDropped:    ev.ToolResult.LogsDropped,
						Error:          ev.ToolResult.Error,
					}
					if ev.ToolResult.Error != nil {
						turn.ErrorMessage = ev.ToolResult.Error.Message
					}
					seq := d.win.record.Append(turn)
					runner.recordTurnSeq(ev.ToolResult.CallID, seq)
				}
			}
		case agent.EventBackgroundLogs:
			if ev.BackgroundLogs != nil && (len(ev.BackgroundLogs.Entries) > 0 || ev.BackgroundLogs.Truncated || ev.BackgroundLogs.Dropped > 0) {
				d.win.record.Append(PublicTurn{
					SessionID:      sessID,
					VMGeneration:   vmGen,
					ParentTurnSeq:  parentTurnSeq,
					FloorFrameID:   frameID,
					Actor:          d.name,
					ActorKind:      console.ActorAgent,
					FloorDepth:     floorDepth,
					IsHuman:        false,
					Status:         mode.StatusCompleted,
					Logs:           ev.BackgroundLogs.Entries,
					LogsTruncated:  ev.BackgroundLogs.Truncated,
					LogsDropped:    ev.BackgroundLogs.Dropped,
					BackgroundLogs: true,
				})
			}
		}

		if emit == nil {
			return nil
		}
		we := console.FromAgentEvent(d.name, floorDepth, ev)
		we.SessionID = sessID
		if we.VMGeneration == 0 {
			we.VMGeneration = vmGen
		}
		we.FloorFrameID = frameID
		we.ParentTurnSeq = parentTurnSeq
		switch ev.Type {
		case agent.EventToolCallStart:
			if ev.ToolCall != nil {
				we.EventID = runner.eventIDForCall(ev.ToolCall.CallID)
			}
			we.ParentEventID = parentOrigin.eventID
		case agent.EventToolCallResult:
			if ev.ToolResult != nil {
				we.ParentEventID = runner.eventIDForCall(ev.ToolResult.CallID)
				if seq, ok := runner.turnSeqForCall(ev.ToolResult.CallID); ok {
					we.TurnSeq = seq
					we.ShowIndex = int(seq)
					// The nested reply was already displayed. Keep the combined
					// receipt on the original event for the model only.
					if ev.ToolResult.HasBackgroundWarnings() {
						if turn, ok := d.win.record.Get(seq); ok {
							display := *ev.ToolResult
							display.BackgroundWarnings = turn.BackgroundWarnings
							we.ToolResult = &display
						}
					}
				}
				if vmSeq, ok := runner.vmSeqForCall(ev.ToolResult.CallID); ok {
					if runner.valueBoundForCall(ev.ToolResult.CallID) {
						we.TurnIndex = int(vmSeq)
					}
				}
				if diffs := runner.diffsForCall(ev.ToolResult.CallID); len(diffs) > 0 {
					we.FileDiffs = diffs
				}
			}
		case agent.EventPermissionRequest:
			if ev.PermissionRequest != nil {
				we.ParentEventID = runner.eventIDForCall(ev.PermissionRequest.CallID)
			}
		case agent.EventPermissionReply:
			if ev.PermissionReply != nil {
				we.ParentEventID = runner.eventIDForCall(ev.PermissionReply.CallID)
			}
		case agent.EventBackgroundLogs:
			if we.CallID == "" {
				we.Detached = true
			}
		default:
			we.ParentEventID = parentOrigin.eventID
		}
		return emit(we)
	}

	d.activeLoop.Store(loop)
	defer d.activeLoop.Store(nil)
	runFloorCtx := d.win.withTurnActionApproval(floorCtx, d.name, floorDepth, emit)
	res, runErr := loop.RunTurn(runFloorCtx, agent.TurnInput{UserMessage: userMsgBuilder.String()}, agentEmit)

	// Detect early exit before agent.Loop.finish committed history (e.g., emit callback error).
	// In that case, do NOT overwrite d.history or advance lastSeenSeq so unseen turns are not lost.
	historyCommitted := res.StopReason != ""

	d.mu.Lock()
	d.totalSteps += res.Steps
	d.totalToolCalls += res.ToolCalls
	if historyCommitted {
		if d.pendingAskWarningSeq == pendingSeq {
			d.pendingAskWarningSeq = 0
		}
		loopHist := loop.History()
		switch {
		case d.forgetGen != startForgetGen:
			// Mid-ask doro.forget() explicitly cleared private history; do not overwrite it,
			// and advance lastSeenSeq past the forget turn itself so it is not replayed.
			latestSeq := d.win.record.LatestAppendedSeq()
			if maxObservedSeq > latestSeq {
				latestSeq = maxObservedSeq
			}
			if latestSeq > d.lastSeenSeq {
				d.lastSeenSeq = latestSeq
			}
		case d.compactGen != startCompactGen:
			// Mid-ask doro.compact() trimmed older messages; preserve compacted prefix
			// and append only the new messages generated during this turn.
			if len(loopHist) > len(prevHistory) {
				d.history = append(d.history, loopHist[len(prevHistory):]...)
			}
			latestSeq := d.win.record.LatestAppendedSeq()
			if maxObservedSeq > latestSeq {
				latestSeq = maxObservedSeq
			}
			if latestSeq > d.lastSeenSeq {
				d.lastSeenSeq = latestSeq
			}
		default:
			d.history = loopHist
			d.contextBaseline = loop.ContextBaseline()
			latestSeq := d.win.record.LatestAppendedSeq()
			if maxObservedSeq > latestSeq {
				latestSeq = maxObservedSeq
			}
			if latestSeq > d.lastSeenSeq {
				d.lastSeenSeq = latestSeq
			}
		}
	}
	d.mu.Unlock()

	if historyCommitted {
		d.win.markActiveTurnParticipant(d.name)
	}

	if runErr != nil {
		return "", runErr
	}
	if res.StopReason != agent.StopCompleted {
		if res.Err != nil {
			if res.Error != "" {
				return "", fmt.Errorf("%s stopped (%s): %s: %w", d.name, res.StopReason, res.Error, res.Err)
			}
			return "", fmt.Errorf("%s stopped (%s): %w", d.name, res.StopReason, res.Err)
		}
		if res.Error != "" {
			return "", fmt.Errorf("%s stopped (%s): %s", d.name, res.StopReason, res.Error)
		}
		return "", fmt.Errorf("%s stopped (%s)", d.name, res.StopReason)
	}
	d.win.setLastDirectReply(d.name, res.FinalText)
	return res.FinalText, nil
}

// windowFloorRunner executes `run_code` calls from agent.Loop directly inside
// the borrowed floor frame of a fixed *mode.Session, recording every turn in
// PublicRecord and binding `_n` / `_`.
type windowFloorRunner struct {
	win           *Window
	participant   *DoroParticipant
	subID         uint64
	sess          *mode.Session
	actor         string
	floorDepth    int
	sessionID     string
	vmGen         int
	frameID       uint64
	parentEventID string
	parentTurnSeq int64
	emit          func(console.WindowEvent) error

	mu           sync.Mutex
	callEventID  map[string]string
	callTurnSeq  map[string]int64
	callVMSeq    map[string]int64
	callCode     map[string]string
	callValBound map[string]bool
	callDiffs    map[string][]filediff.FileDiff
}

func (r *windowFloorRunner) recordCallEventID(callID, eventID string) {
	if callID == "" || eventID == "" {
		return
	}
	r.mu.Lock()
	if r.callEventID == nil {
		r.callEventID = make(map[string]string)
	}
	r.callEventID[callID] = eventID
	r.mu.Unlock()
}

func (r *windowFloorRunner) eventIDForCall(callID string) string {
	if callID == "" {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.callEventID == nil {
		return ""
	}
	return r.callEventID[callID]
}

func (r *windowFloorRunner) diffsForCall(callID string) []filediff.FileDiff {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.callDiffs == nil {
		return nil
	}
	return slices.Clone(r.callDiffs[callID])
}

func (r *windowFloorRunner) Closed() bool {
	exited, _ := r.win.activeTurnExit()
	return exited || r.win.Closed() || r.sess == nil || r.sess.Closed()
}

func (r *windowFloorRunner) recordCallStart(callID, code string) {
	if callID == "" {
		return
	}
	r.mu.Lock()
	if r.callCode == nil {
		r.callCode = make(map[string]string)
	}
	r.callCode[callID] = code
	r.mu.Unlock()
}

func (r *windowFloorRunner) codeForCall(callID string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.callCode == nil {
		return ""
	}
	return r.callCode[callID]
}

func (r *windowFloorRunner) recordTurnSeq(callID string, seq int64) {
	if callID == "" {
		return
	}
	r.mu.Lock()
	if r.callTurnSeq == nil {
		r.callTurnSeq = make(map[string]int64)
	}
	r.callTurnSeq[callID] = seq
	r.mu.Unlock()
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

func (r *windowFloorRunner) vmSeqForCall(callID string) (int64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.callVMSeq == nil {
		return 0, false
	}
	seq, ok := r.callVMSeq[callID]
	return seq, ok
}

func (r *windowFloorRunner) valueBoundForCall(callID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.callValBound == nil {
		return false
	}
	return r.callValBound[callID]
}

func (r *windowFloorRunner) Execute(ctx context.Context, req agent.ExecRequest) (agent.ExecResult, error) {
	if r.participant != nil && r.participant.left.Load() {
		return agent.ExecResult{
			Status: string(mode.StatusCanceled),
			Error: &agent.ToolError{
				Status:  string(mode.StatusCanceled),
				Message: ErrParticipantNotFound.Error(),
			},
		}, ErrParticipantNotFound
	}
	if r.subID != 0 && r.win.isSubmissionTakenOver(r.subID) {
		return agent.ExecResult{
			Status: string(mode.StatusInterrupted),
			Error: &agent.ToolError{
				Status:  string(mode.StatusInterrupted),
				Message: "interrupted by human takeover",
			},
		}, context.Canceled
	}
	sess := r.sess
	if r.Closed() {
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

	// Refuse additional run_code steps once session.reset() or session.close()
	// has been scheduled on this VM so Agent stops cleanly before the VM recycles.
	if pending := r.win.pendingActionForSession(sess); pending != "" {
		msg := fmt.Sprintf("session.%s() is already scheduled for this turn; finish your reply so the action can take effect", pending)
		return agent.ExecResult{
			Status: string(mode.StatusRuntimeError),
			Error: &agent.ToolError{
				Status:  string(mode.StatusRuntimeError),
				Code:    "session_action_pending",
				Message: msg,
			},
		}, fmt.Errorf("window: %s", msg)
	}

	execDone := make(chan struct{})
	defer close(execDone)
	seq := r.win.record.NextSeq()
	callEvID := r.eventIDForCall(req.CallID)
	ctx = context.WithValue(ctx, toolKey{}, toolOrigin{
		window:    r.win.id,
		id:        req.CallID,
		eventID:   callEvID,
		turnSeq:   seq,
		sessionID: r.sessionID,
		vmGen:     r.vmGen,
		done:      execDone,
	})
	ctx = context.WithValue(ctx, execOriginKey{}, execOrigin{
		window:    r.win.id,
		eventID:   callEvID,
		turnSeq:   seq,
		sessionID: r.sessionID,
		vmGen:     r.vmGen,
		actor:     r.actor,
		actorKind: console.ActorAgent,
	})

	runCtx := r.win.withTurnActionApproval(ctx, r.actor, r.floorDepth, r.emit)
	runCtx, rCol := r.win.startChildTurnReceipts(runCtx)
	beforeDiffs := r.win.snapshotDiffVersions(runCtx)
	toolRunCtx := withTurnDiffSnapshot(runCtx, beforeDiffs)
	res, err := sess.Submit(toolRunCtx, mode.Request{
		MinTurnSeq: seq,
		Actor:      r.actor,
		Code:       req.Code,
		Inputs:     req.Inputs,
		Timeout:    req.Timeout,
	})
	var turnReceipts *receipts.TurnSummary
	if rCol != nil {
		canceledOrTimedOut := runCtx.Err() != nil || res.Status == mode.StatusCanceled || res.Status == mode.StatusTimeout || res.Status == mode.StatusInterrupted
		sum := rCol.Finalize(canceledOrTimedOut)
		if sum.Total > 0 {
			turnReceipts = &sum
			r.win.markUnknownReceipt(sum.HasUnknownWrite)
		}
	}
	turnDiffs := r.win.collectTurnDiffs(runCtx, beforeDiffs)
	if len(turnDiffs) > 0 && req.CallID != "" {
		r.mu.Lock()
		if r.callDiffs == nil {
			r.callDiffs = make(map[string][]filediff.FileDiff)
		}
		r.callDiffs[req.CallID] = turnDiffs
		r.mu.Unlock()
	}
	if res.ExitRequested {
		r.win.recordExitRequest(res.ExitCode)
		exitErr := &agent.ToolError{
			Status:  string(mode.StatusClosed),
			Code:    "exit_requested",
			Message: fmt.Sprintf("exit(%d) requested", res.ExitCode),
		}
		seq = r.win.record.Append(PublicTurn{
			BackgroundWarnings: agent.BackgroundWarningsFrom(res),

			TurnSeq:       seq,
			VMSeq:         res.TurnSeq,
			Actor:         r.actor,
			FloorDepth:    r.floorDepth,
			Code:          req.Code,
			IsHuman:       false,
			Status:        mode.StatusClosed,
			Logs:          res.Logs,
			LogsTruncated: res.LogsTruncated,
			LogsDropped:   res.LogsDropped,
			Error:         exitErr,
			ErrorMessage:  exitErr.Message,
			Receipts:      turnReceipts,
			Notice:        res.AppendSourceNotice(""),
		})
		r.mu.Lock()
		if r.callTurnSeq == nil {
			r.callTurnSeq = make(map[string]int64)
		}
		r.callTurnSeq[req.CallID] = seq
		r.mu.Unlock()
		return agent.ExecResult{
			SessionID:               res.SessionID,
			VMGeneration:            r.win.currentVMGeneration(),
			Status:                  string(mode.StatusClosed),
			Logs:                    res.Logs,
			LogsTruncated:           res.LogsTruncated,
			LogsDropped:             res.LogsDropped,
			BackgroundLogs:          res.BackgroundLogs,
			BackgroundLogsTruncated: res.BackgroundLogsTruncated,
			BackgroundLogsDropped:   res.BackgroundLogsDropped,
			BackgroundWarnings:      r.win.record.toolWarnings(seq),
			Receipts:                cloneTurnSummary(turnReceipts),
			StatePartial:            res.StatePartial,
			SessionClosed:           true,
			Error:                   exitErr,
			SourceTruncated:         len(res.SourceWarnings) > 0,
			Notice:                  res.AppendSourceNotice(""),
		}, mode.ErrClosed
	}

	// mode natively binds `_` and `_<res.TurnSeq>` to the live untruncated JS value
	// for every completed turn with a result (including Preview / Map / >64 KiB),
	// EXCEPT when a post-turn session.reset() or session.close() was scheduled
	// (which blocks subsequent run_code steps and destroys the VM at root turn end).
	pendingAct := r.win.pendingActionForSession(sess)
	valueBound := res.HasResult && !res.IsUndefined && !res.SessionClosed && res.Error == nil && err == nil && hasNumberedResult(res) && pendingAct == ""

	turnIndex := res.TurnSeq
	if res.HasResult && !res.IsUndefined && !valueBound {
		turnIndex = 0
	}
	vmGen := r.win.currentVMGeneration()
	sessClosed := res.SessionClosed || sess.Closed()
	sessRebuilt := false
	var notice string
	switch pendingAct {
	case "reset":
		turnIndex = 0
		vmGen = 0
		sessRebuilt = true
		notice = "session.reset() is scheduled after this turn; previous variables will be cleared and further run_code calls are disabled until reset completes."
	case "close":
		turnIndex = 0
		sessClosed = true
		notice = "session.close() is scheduled after this turn; the window will close and further run_code calls are disabled."
	}

	out := agent.ExecResultFromMode(res, vmGen, sessClosed)
	if out.Error == nil && err != nil {
		out.Error = &agent.ToolError{
			Status:  string(res.Status),
			Message: err.Error(),
		}
	}

	turn := PublicTurn{
		BackgroundWarnings: out.BackgroundWarnings,

		SessionID:      r.sessionID,
		VMGeneration:   r.vmGen,
		EventID:        callEvID,
		ParentEventID:  r.parentEventID,
		CallID:         req.CallID,
		TurnSeq:        seq,
		VMSeq:          res.TurnSeq,
		ParentTurnSeq:  r.parentTurnSeq,
		FloorFrameID:   r.frameID,
		Actor:          r.actor,
		ActorKind:      console.ActorAgent,
		FloorDepth:     r.floorDepth,
		Code:           req.Code,
		IsHuman:        false,
		Status:         res.Status,
		HasResult:      res.HasResult,
		Result:         res.Value,
		ValueAvailable: valueBound,
		IsNull:         res.IsNull,
		IsUndefined:    res.IsUndefined,
		Preview:        res.Preview,
		Truncated:      res.Truncated,
		Logs:           res.Logs,
		LogsTruncated:  res.LogsTruncated,
		LogsDropped:    res.LogsDropped,
		Error:          out.Error,
		Receipts:       turnReceipts,
		Notice:         res.AppendSourceNotice(""),
	}
	if out.Error != nil {
		turn.ErrorMessage = out.Error.Message
	}
	seq = r.win.record.appendVM(sess.ID(), turn)

	r.mu.Lock()
	if r.callTurnSeq == nil {
		r.callTurnSeq = make(map[string]int64)
	}
	if r.callVMSeq == nil {
		r.callVMSeq = make(map[string]int64)
	}
	if r.callValBound == nil {
		r.callValBound = make(map[string]bool)
	}
	r.callTurnSeq[req.CallID] = seq
	r.callVMSeq[req.CallID] = res.TurnSeq
	r.callValBound[req.CallID] = valueBound
	r.mu.Unlock()

	out.Index = turnIndex
	out.BackgroundWarnings = r.win.record.toolWarnings(seq)
	out.Receipts = cloneTurnSummary(turnReceipts)
	out.SessionRebuilt = sessRebuilt
	out.Notice = notice
	out.ApplySourceWarnings(res)
	return out, err
}
