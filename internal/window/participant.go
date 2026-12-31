package window

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/internal/subagent"
	"github.com/klarkxy/doro/mode"
)

// Sentinel errors returned by window participants and privilege guards.
var (
	// ErrUnattended indicates user.ask() was invoked in an unattended frontend
	// (such as `-p`, `run`, or `--json` without an interactive responder).
	ErrUnattended = errors.New("window: user.ask is unavailable in unattended mode")

	// ErrPrivilegeEscalation indicates window JS attempted to mutate a
	// host-controlled capability, trust mode, credential, or endpoint setting.
	ErrPrivilegeEscalation = errors.New("window: privilege escalation rejected")

	// ErrModelNotConfigured indicates doro.ask() or doro.set() was called when
	// no LLM model/client is configured.
	ErrModelNotConfigured = errors.New("window: no model configured")

	// ErrModelNotAllowed indicates doro.set({ model }) requested a model not in
	// the host-configured allowlist.
	ErrModelNotAllowed = errors.New("window: model is not in configured allowlist")

	// ErrSecretUnsupported indicates user.ask({ secret: true }) was requested
	// before handle-backed secret isolation (#82) is available.
	ErrSecretUnsupported = errors.New("window: user.ask({ secret: true }) is not supported until secret handles (#82) are available")

	// ErrSaveNotPermitted indicates session.save() was invoked without a
	// host-authorized path-guarded writer capability.
	ErrSaveNotPermitted = errors.New("window: session.save requires host file-write capability with path guard")

	// ErrParticipantExists indicates an invite attempted to reuse a participant
	// name that is already active in this session (name collision).
	ErrParticipantExists = errors.New("window: participant already exists")

	// ErrParticipantNotFound indicates the addressed participant does not exist
	// or has already left the session (never misrouted to another participant).
	ErrParticipantNotFound = errors.New("window: participant not found")

	// ErrParticipantUnavailable indicates the addressed participant is offline,
	// disconnected, or has no model configured (never misrouted).
	ErrParticipantUnavailable = errors.New("window: participant unavailable")

	// ErrInvalidParticipantName indicates an empty, malformed, or reserved
	// participant name.
	ErrInvalidParticipantName = errors.New("window: invalid participant name")

	// ErrCannotRemovePrimary indicates an attempt to remove the human user or
	// primary built-in participant.
	ErrCannotRemovePrimary = errors.New("window: cannot remove primary participant")
)

// HistoryScope controls which existing public turns an invited participant
// observes on its first turn via its own independent PublicRecord cursor.
// Private model contexts of other participants are NEVER copied.
type HistoryScope string

const (
	// HistoryScopeFromJoin sets the invited participant's cursor to the latest
	// appended PublicRecord turn at join time so it sees future public turns.
	HistoryScopeFromJoin HistoryScope = "from_join"
	// HistoryScopeRecent exposes up to RecentTurns existing public turns prior
	// to join (default 10, bounded by MaxPublicContextBytes), plus future turns.
	HistoryScopeRecent HistoryScope = "recent"
	// HistoryScopeAll exposes all existing public turns from turn 0 (bounded by
	// MaxPublicContextBytes), plus future turns.
	HistoryScopeAll HistoryScope = "all"
)

// DefaultRecentHistoryTurns is the default count of prior public turns exposed
// when inviting a participant with HistoryScopeRecent.
const DefaultRecentHistoryTurns = 10

// OnboardingDisclosure records the explicit security and visibility disclosure
// produced whenever a participant joins a shared window session (#455).
type OnboardingDisclosure struct {
	ParticipantName     string       `json:"participant_name"`
	JoinedAt            time.Time    `json:"joined_at"`
	JoinedAtTurnSeq     int64        `json:"joined_at_turn_seq"`
	HistoryScope        HistoryScope `json:"history_scope"`
	HistoryScopeDetail  string       `json:"history_scope_detail"`
	CursorStartSeq      int64        `json:"cursor_start_seq"`
	GrantedCapabilities []string     `json:"granted_capabilities"`
	TrustMode           bool         `json:"trust_mode"`
	TargetModel         string       `json:"target_model"`
	TargetProvider      string       `json:"target_provider"`
	SharedVMWarning     string       `json:"shared_vm_warning"`
	PrivateContextNote  string       `json:"private_context_note"`
}

// Format renders a human-readable multi-line onboarding disclosure suitable for
// TUI notices, GUI transcript rows, and audit logs.
func (d OnboardingDisclosure) Format() string {
	caps := "pure-js（无额外宿主能力）"
	if len(d.GrantedCapabilities) > 0 {
		caps = strings.Join(d.GrantedCapabilities, ", ")
	}
	if d.TrustMode {
		caps += " [trust-mode]"
	}
	provider := d.TargetProvider
	if provider == "" {
		provider = "configured-provider"
	}
	model := d.TargetModel
	if model == "" {
		model = "(未指定)"
	}
	return fmt.Sprintf(
		"已邀请会话内参与者 %s：\n"+
			"  · 可见历史范围：%s（scope=%s，游标起点 #%d）\n"+
			"  · 授予能力：%s\n"+
			"  · 模型去向：%s @ %s\n"+
			"  · %s\n"+
			"  · %s",
		d.ParticipantName,
		d.HistoryScopeDetail,
		d.HistoryScope,
		d.CursorStartSeq,
		caps,
		model,
		provider,
		d.SharedVMWarning,
		d.PrivateContextNote,
	)
}

func (d OnboardingDisclosure) toMap() map[string]any {
	return map[string]any{
		"participant_name":     d.ParticipantName,
		"joined_at":            d.JoinedAt.Format(time.RFC3339),
		"joined_at_turn_seq":   d.JoinedAtTurnSeq,
		"history_scope":        string(d.HistoryScope),
		"history_scope_detail": d.HistoryScopeDetail,
		"cursor_start_seq":     d.CursorStartSeq,
		"granted_capabilities": slices.Clone(d.GrantedCapabilities),
		"trust_mode":           d.TrustMode,
		"target_model":         d.TargetModel,
		"target_provider":      d.TargetProvider,
		"shared_vm_warning":    d.SharedVMWarning,
		"private_context_note": d.PrivateContextNote,
	}
}

// InviteParticipantOptions configures inviting a new in-session Agent
// participant sharing the Window's live VM with an independent model context.
type InviteParticipantOptions struct {
	Name                  string
	Model                 string
	Provider              string
	Client                llm.Client
	System                string
	HistoryScope          HistoryScope
	RecentTurns           int
	AllowedModels         []string
	Effort                llm.ReasoningEffort
	Capabilities          llm.Capabilities
	MaxTokens             int
	MaxSteps              int
	MaxToolCalls          int
	MaxDuration           time.Duration
	MaxTotalTokens        int64
	ToolTimeout           time.Duration
	DisableToolTimeout    bool
	MaxPublicContextBytes int
	Compactor             agent.Compactor
	PermissionDecider     agent.PermissionDecider
	ResolveModel          func(model string) (ResolvedModelProfile, error)
}

// ResolvedInviteTarget is returned by Config.InviteResolver to resolve a model
// client, provider destination label, and profile for an invited participant.
type ResolvedInviteTarget struct {
	Client            llm.Client
	Model             string
	Provider          string
	AllowedModels     []string
	System            string
	Effort            llm.ReasoningEffort
	Capabilities      llm.Capabilities
	MaxTokens         int
	Compactor         agent.Compactor
	PermissionDecider agent.PermissionDecider
	ResolveModel      func(model string) (ResolvedModelProfile, error)
}

// TakeoverResult summarizes the outcome of a safe human takeover request.
type TakeoverResult struct {
	WasBusy          bool                    `json:"was_busy"`
	Released         bool                    `json:"released"`
	StillBusy        bool                    `json:"still_busy"`
	PreservedVM      bool                    `json:"preserved_vm"`
	RevokedApprovals int                     `json:"revoked_approvals"`
	FloorHolders     []string                `json:"floor_holders,omitempty"`
	SideEffects      []string                `json:"side_effects,omitempty"`
	FileDiffs        []filediff.FileDiff     `json:"file_diffs,omitempty"`
	Receipts         []receipts.TurnSummary  `json:"receipts,omitempty"`
	RunningSubagents []subagent.TaskSnapshot `json:"running_subagents,omitempty"`
}

// ParticipantStatus is the read-only status snapshot returned by Participant.Status().
type ParticipantStatus struct {
	Name            string                `json:"name"`
	Kind            string                `json:"kind"` // "human" or "agent"
	Primary         bool                  `json:"primary,omitempty"`
	Active          bool                  `json:"active,omitempty"`
	Available       bool                  `json:"available"`
	OfflineReason   string                `json:"offline_reason,omitempty"`
	Model           string                `json:"model,omitempty"`
	Provider        string                `json:"provider,omitempty"`
	AllowedModels   []string              `json:"allowed_models,omitempty"`
	Effort          llm.ReasoningEffort   `json:"effort,omitempty"`
	ContextWindow   int                   `json:"context_window,omitempty"`
	Capabilities    *llm.Capabilities     `json:"capabilities,omitempty"`
	ContextMessages int                   `json:"context_messages"`
	LastSeenTurn    int64                 `json:"last_seen_turn"`
	Steps           int                   `json:"steps"`
	ToolCalls       int                   `json:"tool_calls"`
	Disclosure      *OnboardingDisclosure `json:"disclosure,omitempty"`
}

// Participant is the unified contract implemented by both the human (`user`)
// and Agent (`doro`) participants sharing a window. The single coordination
// primitive is Ask, which lends the window floor to the target participant
// via mode.Session.BorrowFloor and returns their reply.
//
// Floor precondition:
//   - UserParticipant.Ask borrows the floor from an active turn and returns
//     mode.ErrBusy if invoked when no turn is currently active.
//   - DoroParticipant.Ask borrows the floor when called inside an active turn,
//     or starts a root turn automatically when called directly from Go on an
//     idle window.
type Participant interface {
	Name() string
	Ask(ctx context.Context, msg string) (any, error)
	Status() ParticipantStatus
}

// UserAskRequest describes a `user.ask(question, opts?)` prompt delivered to
// the active frontend (TUI, ACP, `--json`, or unattended).
type UserAskRequest struct {
	Submission    console.SubmissionID `json:"-"`
	SessionID     string
	VMGeneration  int
	EventID       string
	ToolCallID    string
	ParentEventID string
	ParentTurnSeq int64
	FloorFrameID  uint64
	FromActor     string
	FromActorKind console.ActorKind
	FloorDepth    int
	Question      string
	Secret        bool
}

// UserAskReply carries the frontend's response to a `user.ask()` prompt.
// When EvaluateAsJS is true (TUI interactive mode), RawInput is classified:
// comment-only input returns CommentText as a string, while JS expressions
// execute inside the borrowed `user` floor and return their live evaluated value.
// When HasDirectValue is true (ACP / `--json`), DirectValue is returned verbatim.
type UserAskReply struct {
	RawInput        string
	CommentText     *string // optional original TUI text before JS comment wrapping
	EvaluateAsJS    bool
	DirectValue     any
	HasDirectValue  bool
	SecretProtected bool // must be true when answering a req.Secret==true request via a non-echoing protected channel
}

// UserAsker bridges `user.ask()` to the active frontend.
type UserAsker func(ctx context.Context, req UserAskRequest) (UserAskReply, error)

// UnattendedUserAsker returns a UserAsker for non-interactive frontends (`-p`, `run`)
// that immediately throws a catchable JS error.
func UnattendedUserAsker(frontend string) UserAsker {
	name := strings.TrimSpace(frontend)
	if name == "" {
		name = "unattended"
	}
	return func(_ context.Context, req UserAskRequest) (UserAskReply, error) {
		if req.Secret {
			return UserAskReply{}, fmt.Errorf("%w (%s)", secrets.ErrSecretInputUnavailable, name)
		}
		return UserAskReply{}, fmt.Errorf("%w (%s): no interactive user present to answer user.ask()", ErrUnattended, name)
	}
}

// TUIUserAsker adapts a TUI prompt callback (such as (*tui.TUI).PromptAsk) into
// a UserAsker whose comment-only replies become strings and JS expressions evaluate.
func TUIUserAsker(promptFn func(ctx context.Context, floorDepth int, question string, secret bool) (string, error)) UserAsker {
	if promptFn == nil {
		return UnattendedUserAsker("tui")
	}
	return TUIUserAskerWithRequest(func(ctx context.Context, req UserAskRequest) (string, error) {
		return promptFn(ctx, req.FloorDepth, req.Question, req.Secret)
	})
}

// TUIUserAskerWithRequest adapts a request-aware TUI prompt callback (such as
// (*tui.TUI).PromptAskFrom or (*tui.TUI).PromptAskInput) into a UserAsker.
func TUIUserAskerWithRequest(promptFn func(ctx context.Context, req UserAskRequest) (string, error)) UserAsker {
	if promptFn == nil {
		return UnattendedUserAsker("tui")
	}
	return func(ctx context.Context, req UserAskRequest) (UserAskReply, error) {
		raw, err := promptFn(ctx, req)
		if err != nil {
			return UserAskReply{}, err
		}
		return UserAskReply{RawInput: raw, EvaluateAsJS: true}, nil
	}
}

// ACPUserAsker adapts a simple ACP ask function into a UserAsker returning the
// client's string reply directly. For full ACP session/tool-call scoping
// (`SessionID`, `ToolCallID`, `ErrAskBusy`, `ErrAskBackground`), use
// ACPUserAskerWithRequest.
func ACPUserAsker(askFn func(ctx context.Context, question string, secret bool) (string, error)) UserAsker {
	if askFn == nil {
		return UnattendedUserAsker("acp")
	}
	return ACPUserAskerWithRequest(func(ctx context.Context, req UserAskRequest) (string, error) {
		return askFn(ctx, req.Question, req.Secret)
	})
}

// ACPUserAskerWithRequest adapts a session- and tool-call-aware ACP ask handler
// (receiving SessionID, ToolCallID, FromActor, FloorDepth, Question, Secret)
// into a UserAsker returning the client's string reply directly.
func ACPUserAskerWithRequest(askFn func(ctx context.Context, req UserAskRequest) (string, error)) UserAsker {
	if askFn == nil {
		return UnattendedUserAsker("acp")
	}
	return func(ctx context.Context, req UserAskRequest) (UserAskReply, error) {
		ans, err := askFn(ctx, req)
		if err != nil {
			return UserAskReply{}, err
		}
		return UserAskReply{DirectValue: ans, HasDirectValue: true}, nil
	}
}

// JSONEventUserAsker emits a structured console.EventAskPrompt event (for `--json`)
// and delegates answering to responder (or rejects with ErrUnattended when nil).
//
// Note: when combining JSONEventUserAsker with a *tui.TUI responder, wrap
// (*tui.TUI).PromptAskInput (NOT PromptAsk) so EventAskPrompt is emitted once.
func JSONEventUserAsker(emit func(console.WindowEvent) error, responder UserAsker) UserAsker {
	return func(ctx context.Context, req UserAskRequest) (UserAskReply, error) {
		if emit != nil {
			if err := emit(console.WindowEvent{
				Submission:    req.Submission,
				SessionID:     req.SessionID,
				VMGeneration:  req.VMGeneration,
				EventID:       req.EventID,
				ParentEventID: req.ParentEventID,
				CallID:        req.ToolCallID,
				ParentTurnSeq: req.ParentTurnSeq,
				FloorFrameID:  req.FloorFrameID,
				Type:          console.EventAskPrompt,
				Timestamp:     time.Now().UTC(),
				Actor:         req.FromActor,
				ActorKind:     req.FromActorKind,
				FloorDepth:    req.FloorDepth,
				AskPrompt: &console.AskPromptEvent{
					FromActor: req.FromActor,
					Question:  req.Question,
					Secret:    req.Secret,
				},
			}); err != nil {
				return UserAskReply{}, err
			}
		}
		if responder == nil {
			if req.Secret {
				return UserAskReply{}, fmt.Errorf("%w (json): no protected secret responder attached", secrets.ErrSecretInputUnavailable)
			}
			return UserAskReply{}, fmt.Errorf("%w (json): no interactive responder attached", ErrUnattended)
		}
		return responder(ctx, req)
	}
}

// UserParticipant implements Participant for the human user (`user`).
// Unlike Agent participants, UserParticipant intentionally does NOT expose
// set(), new(), fork(), compact(), or forget().
type UserParticipant struct {
	win   *Window
	name  string
	asker UserAsker
}

var _ Participant = (*UserParticipant)(nil)

// Name returns the human participant's actor name (default "user").
func (u *UserParticipant) Name() string {
	if u.name == "" {
		return "user"
	}
	return u.name
}

// Ask lends the window floor back to the human participant at the next FloorDepth
// and collects an answer via the frontend's UserAsker.
// Precondition: must be called while another turn holds the floor (returns
// mode.ErrBusy when called on an idle window).
func (u *UserParticipant) Ask(ctx context.Context, question string) (any, error) {
	return u.AskWithOptions(ctx, question, false)
}

// AskWithOptions lends the window floor back to the human participant.
// When secret=true, input MUST be collected via a non-echoing protected channel
// (never echoed plaintext) and stored in the per-window Vault, returning an
// opaque SecretHandle to JS (#412). Frontends without protected secret input
// fail closed with secrets.ErrSecretInputUnavailable.
func (u *UserParticipant) AskWithOptions(ctx context.Context, question string, secret bool) (any, error) {
	return u.win.askUser(ctx, u, question, secret)
}

// Status returns read-only status metadata for the human participant.
func (u *UserParticipant) Status() ParticipantStatus {
	return ParticipantStatus{
		Name:      u.Name(),
		Kind:      "human",
		Available: u.asker != nil,
	}
}

func (u *UserParticipant) statusMap() map[string]any {
	return map[string]any{
		"name":      u.Name(),
		"kind":      "human",
		"primary":   true,
		"active":    true,
		"available": u.asker != nil,
	}
}

var reservedParticipantNames = map[string]bool{
	"session":    true,
	"user":       true,
	"globalThis": true,
	"window":     true,
	"require":    true,
	"module":     true,
	"exports":    true,
	"console":    true,
	"help":       true,
	"dir":        true,
	"sleep":      true,
	"exit":       true,
	"show_view":  true,
	"ask_view":   true,
	"Object":     true,
	"Array":      true,
	"Promise":    true,
	"Math":       true,
	"JSON":       true,
	"Error":      true,
	"Function":   true,
	"String":     true,
	"Number":     true,
	"Boolean":    true,
	"Symbol":     true,
	"Map":        true,
	"Set":        true,
	"Date":       true,
	"RegExp":     true,
	"Proxy":      true,
	"Reflect":    true,
	"Buffer":     true,
	"process":    true,
	"undefined":  true,
	"null":       true,
	"true":       true,
	"false":      true,
	"NaN":        true,
	"Infinity":   true,
	"this":       true,
	"await":      true,
	"async":      true,
	"all":        true,
}

var ignoredAtMentionTags = map[string]bool{
	"param":                    true,
	"returns":                  true,
	"return":                   true,
	"type":                     true,
	"typedef":                  true,
	"callback":                 true,
	"template":                 true,
	"deprecated":               true,
	"todo":                     true,
	"fixme":                    true,
	"note":                     true,
	"example":                  true,
	"see":                      true,
	"throws":                   true,
	"throw":                    true,
	"author":                   true,
	"link":                     true,
	"description":              true,
	"desc":                     true,
	"version":                  true,
	"license":                  true,
	"since":                    true,
	"class":                    true,
	"constructor":              true,
	"property":                 true,
	"prop":                     true,
	"override":                 true,
	"readonly":                 true,
	"namespace":                true,
	"extends":                  true,
	"augments":                 true,
	"implements":               true,
	"private":                  true,
	"public":                   true,
	"protected":                true,
	"internal":                 true,
	"memberof":                 true,
	"member":                   true,
	"default":                  true,
	"defaultvalue":             true,
	"global":                   true,
	"ignore":                   true,
	"suppress":                 true,
	"file":                     true,
	"fileoverview":             true,
	"module":                   true,
	"exports":                  true,
	"function":                 true,
	"func":                     true,
	"method":                   true,
	"var":                      true,
	"const":                    true,
	"enum":                     true,
	"interface":                true,
	"mixin":                    true,
	"mixes":                    true,
	"borrows":                  true,
	"fires":                    true,
	"emits":                    true,
	"listens":                  true,
	"event":                    true,
	"summary":                  true,
	"async":                    true,
	"generator":                true,
	"yields":                   true,
	"this":                     true,
	"abstract":                 true,
	"virtual":                  true,
	"static":                   true,
	"access":                   true,
	"alias":                    true,
	"lends":                    true,
	"requires":                 true,
	"tutorial":                 true,
	"variation":                true,
	"copyright":                true,
	"preserve":                 true,
	"ts-ignore":                true,
	"ts-expect-error":          true,
	"ts-nocheck":               true,
	"ts-check":                 true,
	"eslint-disable":           true,
	"eslint-enable":            true,
	"eslint-disable-next":      true,
	"eslint-disable-line":      true,
	"eslint-disable-next-line": true,
	"jsx":                      true,
	"jsxfrag":                  true,
	"jsxruntime":               true,
	"jsximportsource":          true,
}

// ValidateParticipantName checks that name is a safe, non-reserved JS-compatible
// participant identifier (letters/digits/underscore/hyphen, starting with a letter
// or underscore, max 48 runes, and not a reserved global or result slot like `_1`).
func ValidateParticipantName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || trimmed != name {
		return fmt.Errorf("%w: participant name must be non-empty without surrounding whitespace", ErrInvalidParticipantName)
	}
	if len(trimmed) > 48 {
		return fmt.Errorf("%w: participant name %q exceeds 48 characters", ErrInvalidParticipantName, trimmed)
	}
	if strings.HasPrefix(trimmed, "_") {
		return fmt.Errorf("%w: participant name %q cannot start with '_' (reserved for _ / _n / _error)", ErrInvalidParticipantName, trimmed)
	}
	if reservedParticipantNames[trimmed] {
		return fmt.Errorf("%w: %q is a reserved identifier", ErrInvalidParticipantName, trimmed)
	}
	for i, r := range trimmed {
		if i == 0 {
			if !unicode.IsLetter(r) {
				return fmt.Errorf("%w: participant name %q must start with a letter", ErrInvalidParticipantName, trimmed)
			}
			continue
		}
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' {
			return fmt.Errorf("%w: participant name %q contains invalid character %q", ErrInvalidParticipantName, trimmed, r)
		}
	}
	return nil
}

func isJSIdentString(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		if i == 0 {
			if !unicode.IsLetter(r) && r != '_' && r != '$' {
				return false
			}
			continue
		}
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '$' {
			return false
		}
	}
	return true
}

func parseAtMentionCandidate(text string) (target, body string, ok bool) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "@") || len(trimmed) < 2 {
		return "", text, false
	}
	rest := trimmed[1:]
	end := 0
	for i, r := range rest {
		if unicode.IsSpace(r) {
			break
		}
		end = i + len(string(r))
	}
	if end == 0 {
		return "", text, false
	}
	candidate := rest[:end]
	// Strip optional trailing punctuation like ":" or "：" (e.g., "@gemini: check").
	candidate = strings.TrimRight(candidate, ":：,，")
	if candidate == "" {
		return "", text, false
	}
	// Only treat tokens shaped like a participant name as mentions (avoids emails or decorators).
	for i, r := range candidate {
		if i == 0 && !unicode.IsLetter(r) {
			return "", text, false
		}
		if i > 0 && !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' {
			return "", text, false
		}
	}
	msg := strings.TrimSpace(rest[end:])
	return candidate, msg, true
}

// ParseAtMention inspects a user prompt for a leading single-turn `@<name> <msg>`
// participant address (without modifying the default recipient).
// Standard JSDoc/linter tags (such as `@param`, `@returns`, `@ts-ignore`) are
// ignored so ordinary comments remain untouched.
func ParseAtMention(text string) (target, body string, hasMention bool) {
	candidate, msg, ok := parseAtMentionCandidate(text)
	if !ok || ignoredAtMentionTags[strings.ToLower(candidate)] {
		return "", text, false
	}
	return candidate, msg, true
}

func normalizeHistoryScope(scope HistoryScope) (HistoryScope, error) {
	switch HistoryScope(strings.ToLower(strings.TrimSpace(string(scope)))) {
	case "", HistoryScopeFromJoin:
		return HistoryScopeFromJoin, nil
	case HistoryScopeRecent:
		return HistoryScopeRecent, nil
	case HistoryScopeAll:
		return HistoryScopeAll, nil
	default:
		return "", fmt.Errorf("%w: unsupported history scope %q (allowed: from_join, recent, all)", mode.ErrInvalidArgument, scope)
	}
}

func inferProviderLabel(explicit string, client llm.Client, fallback string) string {
	if p := strings.TrimSpace(explicit); p != "" {
		return p
	}
	if pp, ok := client.(llm.ProtocolProvider); ok {
		if proto := strings.TrimSpace(string(pp.Protocol())); proto != "" {
			return proto
		}
	}
	if p := strings.TrimSpace(fallback); p != "" {
		return p
	}
	return "configured-provider"
}

func (w *Window) grantedCapabilitiesSnapshot() []string {
	var caps []string
	for _, c := range w.cfg.HostCaps {
		c = strings.TrimSpace(c)
		if c != "" && !slices.Contains(caps, c) {
			caps = append(caps, c)
		}
	}
	if meta, ok := w.boundaryMetadata(); ok {
		if meta.Caps.HasFSWrite() && !slices.Contains(caps, "fs") {
			caps = append(caps, "fs")
		} else if meta.Caps.HasFSRead() && !slices.Contains(caps, "fs") && !slices.Contains(caps, "fs:read") {
			caps = append(caps, "fs:read")
		}
		if meta.Caps.Exec && !slices.Contains(caps, "exec") {
			caps = append(caps, "exec")
		}
		if meta.Caps.Env && !slices.Contains(caps, "env") {
			caps = append(caps, "env")
		}
	}
	for _, m := range w.effectiveModules(nil) {
		tag := "module:" + m
		if !slices.Contains(caps, tag) {
			caps = append(caps, tag)
		}
	}
	slices.Sort(caps)
	return caps
}

// InviteParticipant invites a new in-session Agent participant that shares the
// Window's live Session and JS VM while maintaining its own independent model
// conversation history and PublicRecord cursor.
//
// It NEVER copies another participant's private model context and NEVER clones
// the VM. It returns the new participant alongside its explicit OnboardingDisclosure.
func (w *Window) InviteParticipant(opts InviteParticipantOptions) (*DoroParticipant, OnboardingDisclosure, error) {
	if w == nil || w.Closed() {
		return nil, OnboardingDisclosure{}, mode.ErrClosed
	}
	name := strings.TrimSpace(opts.Name)
	if name != "" && name == w.user.Name() {
		return nil, OnboardingDisclosure{}, fmt.Errorf("%w: %q collides with human participant", ErrParticipantExists, name)
	}
	if err := ValidateParticipantName(name); err != nil {
		return nil, OnboardingDisclosure{}, err
	}
	scope, err := normalizeHistoryScope(opts.HistoryScope)
	if err != nil {
		return nil, OnboardingDisclosure{}, err
	}
	recentTurns := opts.RecentTurns
	if recentTurns <= 0 {
		recentTurns = DefaultRecentHistoryTurns
	}

	w.participantsMu.RLock()
	if _, exists := w.participants[name]; exists {
		w.participantsMu.RUnlock()
		return nil, OnboardingDisclosure{}, fmt.Errorf("%w: %q is already active in this session", ErrParticipantExists, name)
	}
	w.participantsMu.RUnlock()

	// Resolve client, model, provider, and policy without ever copying private history.
	resolved := ResolvedInviteTarget{
		Client:            opts.Client,
		Model:             strings.TrimSpace(opts.Model),
		Provider:          strings.TrimSpace(opts.Provider),
		AllowedModels:     slices.Clone(opts.AllowedModels),
		System:            opts.System,
		Effort:            opts.Effort,
		Capabilities:      opts.Capabilities,
		MaxTokens:         opts.MaxTokens,
		Compactor:         opts.Compactor,
		PermissionDecider: opts.PermissionDecider,
		ResolveModel:      opts.ResolveModel,
	}

	if resolved.Client == nil && w.cfg.InviteResolver != nil {
		res, rErr := w.cfg.InviteResolver(opts)
		if rErr != nil {
			return nil, OnboardingDisclosure{}, rErr
		}
		if res.Client != nil {
			resolved.Client = res.Client
		}
		if resolved.Model == "" {
			resolved.Model = strings.TrimSpace(res.Model)
		}
		if resolved.Provider == "" {
			resolved.Provider = strings.TrimSpace(res.Provider)
		}
		if len(resolved.AllowedModels) == 0 {
			resolved.AllowedModels = slices.Clone(res.AllowedModels)
		}
		if resolved.System == "" {
			resolved.System = res.System
		}
		if resolved.Effort == "" {
			resolved.Effort = res.Effort
		}
		if resolved.Capabilities.IsEmpty() {
			resolved.Capabilities = res.Capabilities
		}
		if resolved.MaxTokens == 0 {
			resolved.MaxTokens = res.MaxTokens
		}
		if resolved.Compactor == nil {
			resolved.Compactor = res.Compactor
		}
		if resolved.PermissionDecider == nil {
			resolved.PermissionDecider = res.PermissionDecider
		}
		if resolved.ResolveModel == nil {
			resolved.ResolveModel = res.ResolveModel
		}
	}

	if resolved.Client == nil {
		if w.doro == nil || w.doro.client == nil {
			return nil, OnboardingDisclosure{}, ErrModelNotConfigured
		}
		// Inherit primary client & security boundary (NEVER private history!).
		w.doro.mu.Lock()
		primaryModel := w.doro.model
		primaryAllowed := slices.Clone(w.doro.allowedModels)
		primaryAllowedSet := make(map[string]bool, len(w.doro.allowedSet))
		for k, v := range w.doro.allowedSet {
			primaryAllowedSet[k] = v
		}
		primaryEffort := w.doro.effort
		primaryCaps := w.doro.baseCapabilities
		primaryMaxTokens := w.doro.maxTokens
		primaryCompactor := w.doro.compactor
		primaryDecider := w.doro.decider
		primaryResolver := w.doro.resolveModel
		w.doro.mu.Unlock()

		resolved.Client = w.doro.client
		if resolved.Model == "" {
			resolved.Model = primaryModel
		} else if len(primaryAllowedSet) > 0 && !primaryAllowedSet[resolved.Model] {
			return nil, OnboardingDisclosure{}, fmt.Errorf("%w: %q is not in allowed models %v", ErrModelNotAllowed, resolved.Model, primaryAllowed)
		}
		if len(resolved.AllowedModels) == 0 {
			resolved.AllowedModels = primaryAllowed
		}
		if resolved.System == "" {
			resolved.System = w.doro.system
		}
		if resolved.Effort == "" {
			resolved.Effort = primaryEffort
		}
		if resolved.Capabilities.IsEmpty() {
			resolved.Capabilities = primaryCaps
		}
		if resolved.MaxTokens == 0 {
			resolved.MaxTokens = primaryMaxTokens
		}
		if resolved.Compactor == nil {
			resolved.Compactor = primaryCompactor
		}
		if resolved.PermissionDecider == nil {
			resolved.PermissionDecider = primaryDecider
		}
		if resolved.ResolveModel == nil {
			resolved.ResolveModel = primaryResolver
		}
	}

	doroCfg := DoroConfig{
		Name:                  name,
		Client:                resolved.Client,
		Model:                 resolved.Model,
		AllowedModels:         resolved.AllowedModels,
		System:                resolved.System,
		InitialHistory:        nil, // STRICT: NEVER copy another participant's private context!
		MaxTokens:             resolved.MaxTokens,
		Effort:                resolved.Effort,
		Capabilities:          resolved.Capabilities,
		MaxSteps:              opts.MaxSteps,
		MaxToolCalls:          opts.MaxToolCalls,
		MaxDuration:           opts.MaxDuration,
		MaxTotalTokens:        opts.MaxTotalTokens,
		Compactor:             resolved.Compactor,
		PermissionDecider:     resolved.PermissionDecider,
		ResolveModel:          resolved.ResolveModel,
		ToolTimeout:           opts.ToolTimeout,
		DisableToolTimeout:    opts.DisableToolTimeout,
		MaxPublicContextBytes: opts.MaxPublicContextBytes,
	}
	if w.doro != nil {
		if doroCfg.MaxSteps == 0 {
			doroCfg.MaxSteps = w.doro.maxSteps
		}
		if doroCfg.MaxToolCalls == 0 {
			doroCfg.MaxToolCalls = w.doro.maxToolCalls
		}
		if doroCfg.MaxDuration == 0 {
			doroCfg.MaxDuration = w.doro.maxDuration
		}
		if doroCfg.MaxTotalTokens == 0 {
			doroCfg.MaxTotalTokens = w.doro.maxTotalTokens
		}
		if doroCfg.ToolTimeout == 0 && !doroCfg.DisableToolTimeout {
			doroCfg.ToolTimeout = w.doro.toolTimeout
		}
		if doroCfg.MaxPublicContextBytes == 0 {
			doroCfg.MaxPublicContextBytes = w.doro.maxPublicContextBytes
		}
	}

	p, err := newDoroParticipant(w, doroCfg)
	if err != nil {
		return nil, OnboardingDisclosure{}, err
	}

	latestSeq := w.record.LatestAppendedSeq()
	cursorStart := latestSeq
	scopeDetail := fmt.Sprintf("仅可见加入后新增的公共记录（从第 #%d 轮之后开始）", latestSeq)
	switch scope {
	case HistoryScopeRecent:
		hist := w.record.History(0)
		if len(hist) <= recentTurns {
			cursorStart = 0
		} else {
			cursorStart = hist[len(hist)-recentTurns-1].TurnSeq
		}
		scopeDetail = fmt.Sprintf("可见加入前最近 %d 轮公共记录及后续新增公共记录（游标起点 #%d）", recentTurns, cursorStart)
	case HistoryScopeAll:
		cursorStart = 0
		scopeDetail = "可见当前会话全部公共记录（按上下文预算裁剪）及后续新增公共记录"
	}

	providerLabel := inferProviderLabel(resolved.Provider, resolved.Client, w.cfg.DefaultProvider)
	disclosure := OnboardingDisclosure{
		ParticipantName:     name,
		JoinedAt:            time.Now().UTC(),
		JoinedAtTurnSeq:     latestSeq,
		HistoryScope:        scope,
		HistoryScopeDetail:  scopeDetail,
		CursorStartSeq:      cursorStart,
		GrantedCapabilities: w.grantedCapabilitiesSnapshot(),
		TrustMode:           w.cfg.TrustMode,
		TargetModel:         p.Status().Model,
		TargetProvider:      providerLabel,
		SharedVMWarning:     "共享 VM 警告：会话内所有参与者共用同一个活 JavaScript VM；全局变量与 _n 结果对所有参与者可见，共享 VM 不是保密边界。",
		PrivateContextNote:  "独立上下文：不会自动复制其他参与者的私有模型上下文，也不会克隆 VM。",
	}

	p.mu.Lock()
	p.primary = false
	p.provider = providerLabel
	p.lastSeenSeq = cursorStart
	p.historyMinSeq = cursorStart
	discCopy := disclosure
	p.disclosure = &discCopy
	p.mu.Unlock()

	const (
		maxActiveParticipants     = 16
		maxParticipantDisclosures = 64
	)
	w.participantsMu.Lock()
	if w.participants == nil {
		w.participants = make(map[string]*DoroParticipant)
	}
	if _, exists := w.participants[name]; exists {
		w.participantsMu.Unlock()
		return nil, OnboardingDisclosure{}, fmt.Errorf("%w: %q is already active in this session", ErrParticipantExists, name)
	}
	if len(w.participants) >= maxActiveParticipants {
		w.participantsMu.Unlock()
		return nil, OnboardingDisclosure{}, fmt.Errorf("%w: active participant limit (%d) reached; remove a participant before inviting another", mode.ErrInvalidArgument, maxActiveParticipants)
	}
	w.participants[name] = p
	w.participantOrder = append(w.participantOrder, name)
	if w.leftParticipants != nil {
		delete(w.leftParticipants, name)
	}
	if w.defaultRecipient == "" {
		w.defaultRecipient = name
	}
	w.disclosures = append(w.disclosures, disclosure)
	if len(w.disclosures) > maxParticipantDisclosures {
		w.disclosures = w.disclosures[len(w.disclosures)-maxParticipantDisclosures:]
	}
	w.participantsMu.Unlock()

	// Mount JS global on the live VM immediately if currently idle; otherwise
	// queue it so it is mounted as soon as the floor becomes idle or before the
	// next evaluation (without waiting for a full VM rebuild) (#463).
	if isJSIdentString(name) {
		mounted := false
		if sess := w.currentSession(); sess != nil && !sess.Closed() && sess.FloorDepth() == 0 {
			if err := w.mountParticipantGlobal(sess, name); err == nil {
				mounted = true
			} else if errors.Is(err, errGlobalNameOccupied) {
				// Global name already belongs to a user/host variable; do not retry forever.
				mounted = true
			}
		}
		if !mounted {
			w.queueParticipantGlobalSync(name, true)
		}
	}

	return p, disclosure, nil
}

// LeaveParticipant removes an invited participant from the session.
// It NEVER silently reroutes DefaultRecipient to another participant; if the
// leaving participant was the default recipient, DefaultRecipient remains set
// to that name so subsequent submissions fail clearly with a warning instead
// of misrouting!
func (w *Window) LeaveParticipant(name string) error {
	if w == nil || w.Closed() {
		return mode.ErrClosed
	}
	target := strings.TrimSpace(name)
	if target == "" {
		return fmt.Errorf("%w: participant name is required", ErrInvalidParticipantName)
	}
	if target == w.user.Name() {
		return fmt.Errorf("%w: human participant %q cannot leave the session", ErrCannotRemovePrimary, target)
	}

	w.participantsMu.RLock()
	p, ok := w.participants[target]
	w.participantsMu.RUnlock()
	if !ok || p == nil {
		return fmt.Errorf("%w: %q", ErrParticipantNotFound, target)
	}
	if p.primary {
		return fmt.Errorf("%w: primary participant %q cannot be removed", ErrCannotRemovePrimary, target)
	}

	// Refuse removing a participant while it actively holds a frame on the floor stack.
	if sess := w.currentSession(); sess != nil && !sess.Closed() {
		for _, frame := range sess.FloorStack() {
			if frame.Actor == target {
				return fmt.Errorf("%w: participant %q currently holds the floor; stop/takeover before leaving", mode.ErrBusy, target)
			}
		}
	}

	p.left.Store(true)

	w.participantsMu.Lock()
	delete(w.participants, target)
	w.participantOrder = slices.DeleteFunc(w.participantOrder, func(n string) bool { return n == target })
	if w.leftParticipants == nil {
		w.leftParticipants = make(map[string]bool)
	}
	w.leftParticipants[target] = true
	w.participantsMu.Unlock()

	if isJSIdentString(target) {
		unmounted := false
		if sess := w.currentSession(); sess != nil && !sess.Closed() && sess.FloorDepth() == 0 {
			if err := w.unmountParticipantGlobal(sess, target); err == nil {
				unmounted = true
			}
		}
		if !unmounted {
			w.queueParticipantGlobalSync(target, false)
		}
	}
	return nil
}

// Participant looks up an active Agent participant by name (including primary doro).
func (w *Window) Participant(name string) (*DoroParticipant, bool) {
	if w == nil {
		return nil, false
	}
	target := strings.TrimSpace(name)
	w.participantsMu.RLock()
	p, ok := w.participants[target]
	w.participantsMu.RUnlock()
	if !ok || p == nil || p.left.Load() {
		return nil, false
	}
	return p, true
}

// Participants returns read-only status snapshots for all active participants
// (the human user followed by active Agent participants in join order).
func (w *Window) Participants() []ParticipantStatus {
	if w == nil {
		return nil
	}
	out := []ParticipantStatus{w.user.Status()}
	out[0].Primary = true
	out[0].Active = true

	w.participantsMu.RLock()
	order := slices.Clone(w.participantOrder)
	parts := make([]*DoroParticipant, 0, len(order))
	for _, name := range order {
		if p := w.participants[name]; p != nil && !p.left.Load() {
			parts = append(parts, p)
		}
	}
	w.participantsMu.RUnlock()

	for _, p := range parts {
		out = append(out, p.Status())
	}
	return out
}

// AvailableRecipients returns active Agent participant names in join order.
func (w *Window) AvailableRecipients() []string {
	if w == nil {
		return nil
	}
	w.participantsMu.RLock()
	defer w.participantsMu.RUnlock()
	out := make([]string, 0, len(w.participantOrder))
	for _, name := range w.participantOrder {
		if p := w.participants[name]; p != nil && !p.left.Load() && p.isAvailable() {
			out = append(out, name)
		}
	}
	return out
}

// DefaultRecipient returns the current default AI recipient name (defaults to
// primary doro's name, or "doro" when none is set).
func (w *Window) DefaultRecipient() string {
	if w == nil {
		return console.DefaultAgentRecipient
	}
	w.participantsMu.RLock()
	rec := w.defaultRecipient
	w.participantsMu.RUnlock()
	if rec != "" {
		return rec
	}
	if w.doro != nil {
		return w.doro.Name()
	}
	return console.DefaultAgentRecipient
}

// SetDefaultRecipient switches the default AI recipient after validating that
// target is an active, available Agent participant. Invalid/offline/left targets
// return an error without changing DefaultRecipient.
func (w *Window) SetDefaultRecipient(name string) error {
	if w == nil || w.Closed() {
		return mode.ErrClosed
	}
	target := strings.TrimSpace(name)
	ok, reason := w.ValidateRecipient(target)
	if !ok {
		return fmt.Errorf("%w: %q (%s)", ErrParticipantUnavailable, target, reason)
	}
	w.participantsMu.Lock()
	w.defaultRecipient = target
	w.participantsMu.Unlock()
	return nil
}

// ValidateRecipient checks whether name is currently an active, online Agent
// participant. It returns a descriptive Chinese reason when unavailable so TUI
// and GUI can warn clearly without silently rerouting.
func (w *Window) ValidateRecipient(name string) (bool, string) {
	if w == nil {
		return false, "窗口未就绪"
	}
	target := strings.TrimSpace(name)
	if target == "" {
		return false, "未指定收件人"
	}
	if target == w.user.Name() {
		return false, "不能向人类参与者提问"
	}
	w.participantsMu.RLock()
	p, ok := w.participants[target]
	wasLeft := w.leftParticipants[target]
	hasAnyAgent := len(w.participants) > 0
	w.participantsMu.RUnlock()
	if !ok || p == nil {
		if wasLeft {
			return false, "已退出会话"
		}
		if !hasAnyAgent && w.doro == nil {
			return false, "未配置模型"
		}
		return false, "未邀请该参与者"
	}
	if p.left.Load() {
		return false, "已退出会话"
	}
	if !p.isAvailable() {
		reason := p.offlineReasonText()
		if reason == "" {
			reason = "已离线或模型未配置"
		}
		return false, reason
	}
	return true, ""
}

// SetParticipantOnline toggles an Agent participant's availability state
// (used to handle or simulate participant disconnect/offline without misrouting).
func (w *Window) SetParticipantOnline(name string, online bool, reason string) error {
	p, ok := w.Participant(name)
	if !ok {
		return fmt.Errorf("%w: %q", ErrParticipantNotFound, name)
	}
	p.SetAvailable(online, reason)
	return nil
}

// HasInvitedParticipants reports whether at least one non-primary invited
// participant is currently active in this Window.
func (w *Window) HasInvitedParticipants() bool {
	if w == nil {
		return false
	}
	w.participantsMu.RLock()
	defer w.participantsMu.RUnlock()
	for _, p := range w.participants {
		if p != nil && !p.primary && !p.left.Load() {
			return true
		}
	}
	return false
}

// WasInvitedParticipant reports whether name previously joined and left this Window.
func (w *Window) WasInvitedParticipant(name string) bool {
	if w == nil {
		return false
	}
	w.participantsMu.RLock()
	defer w.participantsMu.RUnlock()
	return w.leftParticipants[strings.TrimSpace(name)]
}

// OnboardingDisclosures returns a snapshot of all recorded participant
// onboarding disclosures for this session.
func (w *Window) OnboardingDisclosures() []OnboardingDisclosure {
	if w == nil {
		return nil
	}
	w.participantsMu.RLock()
	defer w.participantsMu.RUnlock()
	out := make([]OnboardingDisclosure, len(w.disclosures))
	for i, d := range w.disclosures {
		d.GrantedCapabilities = slices.Clone(d.GrantedCapabilities)
		out[i] = d
	}
	return out
}

func (w *Window) activeInvitedNames() []string {
	w.participantsMu.RLock()
	defer w.participantsMu.RUnlock()
	out := []string{}
	for _, name := range w.participantOrder {
		if p := w.participants[name]; p != nil && !p.primary && !p.left.Load() {
			out = append(out, name)
		}
	}
	return out
}

func (w *Window) inviteParticipantFromJS(args []any) (any, error) {
	var opts InviteParticipantOptions
	if len(args) >= 1 && args[0] != nil {
		m, ok := args[0].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: doro.new(opts) argument must be an object", mode.ErrInvalidArgument)
		}
		for k, v := range m {
			switch k {
			case "name":
				s, ok := v.(string)
				if !ok || strings.TrimSpace(s) == "" {
					return nil, fmt.Errorf("%w: doro.new({ name }) requires a non-empty string", mode.ErrInvalidArgument)
				}
				opts.Name = strings.TrimSpace(s)
			case "model":
				s, ok := v.(string)
				if !ok || strings.TrimSpace(s) == "" {
					return nil, fmt.Errorf("%w: doro.new({ model }) requires a non-empty string", mode.ErrInvalidArgument)
				}
				opts.Model = strings.TrimSpace(s)
			case "provider":
				s, ok := v.(string)
				if !ok {
					return nil, fmt.Errorf("%w: doro.new({ provider }) requires a string", mode.ErrInvalidArgument)
				}
				opts.Provider = strings.TrimSpace(s)
			case "history_scope":
				s, ok := v.(string)
				if !ok {
					return nil, fmt.Errorf("%w: doro.new({ history_scope }) requires a string", mode.ErrInvalidArgument)
				}
				opts.HistoryScope = HistoryScope(strings.TrimSpace(s))
			case "recent_turns":
				n, ok := toIntArg(v)
				if !ok || n <= 0 {
					return nil, fmt.Errorf("%w: doro.new({ recent_turns }) requires a positive integer", mode.ErrInvalidArgument)
				}
				opts.RecentTurns = n
			case "trust", "trust_mode", "api_key", "apiKey", "key", "endpoint", "base_url", "baseURL", "host_caps", "presets", "capabilities", "modules", "workdir", "workdirs", "system":
				return nil, fmt.Errorf("%w: doro.new() cannot set %q (security, capability, credential, and host prompt settings are host-controlled)", ErrPrivilegeEscalation, k)
			default:
				return nil, fmt.Errorf("%w: doro.new() does not accept %q", ErrPrivilegeEscalation, k)
			}
		}
	}
	if opts.Name == "" {
		base := "agent"
		if opts.Model != "" {
			var b strings.Builder
			for _, r := range opts.Model {
				if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
					b.WriteRune(r)
				} else if r == '-' || r == '.' || r == ':' || r == '/' {
					b.WriteByte('_')
				}
			}
			if s := strings.TrimLeft(b.String(), "_0123456789"); s != "" {
				// Truncate by rune (never mid-UTF-8-byte) and keep byte length well
				// below ValidateParticipantName's 48-byte limit so suffixes always fit (#463).
				runes := []rune(s)
				if len(runes) > 24 {
					runes = runes[:24]
				}
				s = string(runes)
				for len(s) > 36 && len(runes) > 1 {
					runes = runes[:len(runes)-1]
					s = string(runes)
				}
				if ValidateParticipantName(s) == nil {
					base = s
				}
			}
		}
		candidate := base
		for idx := 2; idx <= 10000; idx++ {
			if _, exists := w.Participant(candidate); !exists && ValidateParticipantName(candidate) == nil {
				opts.Name = candidate
				break
			}
			candidate = fmt.Sprintf("%s_%d", base, idx)
		}
		if opts.Name == "" {
			return nil, fmt.Errorf("%w: unable to auto-generate a valid participant name", mode.ErrInvalidArgument)
		}
	}
	p, disclosure, err := w.InviteParticipant(opts)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"name":       p.Name(),
		"js_global":  isJSIdentString(p.Name()),
		"disclosure": disclosure.toMap(),
	}, nil
}

func (w *Window) participantHostFuncs() map[string]any {
	return map[string]any{
		"__doro_p_invite": mode.NewSyncFunc("doro.new", func(_ context.Context, args []any) (any, error) {
			return w.inviteParticipantFromJS(args)
		}),
		"__doro_p_leave": mode.NewSyncFunc("doro.leave", func(_ context.Context, args []any) (any, error) {
			if len(args) < 1 {
				return nil, fmt.Errorf("%w: doro.leave(name) requires a participant name", mode.ErrInvalidArgument)
			}
			name, ok := args[0].(string)
			if !ok || strings.TrimSpace(name) == "" {
				return nil, fmt.Errorf("%w: doro.leave(name) requires a non-empty string", mode.ErrInvalidArgument)
			}
			if err := w.LeaveParticipant(name); err != nil {
				return nil, err
			}
			return map[string]any{"left": strings.TrimSpace(name)}, nil
		}),
		"__doro_p_list": mode.NewSyncFunc("doro.participants", func(_ context.Context, _ []any) (any, error) {
			list := w.Participants()
			out := make([]any, 0, len(list))
			for _, st := range list {
				if m, err := structToPlainMap(st); err == nil {
					out = append(out, m)
				}
			}
			return out, nil
		}),
		"__doro_p_ask": mode.NewFunc("participant.ask", func(ctx context.Context, args []any) (any, error) {
			if len(args) < 2 {
				return nil, fmt.Errorf("%w: participant.ask(msg) requires a prompt string", mode.ErrInvalidArgument)
			}
			name, ok := args[0].(string)
			if !ok || strings.TrimSpace(name) == "" {
				return nil, fmt.Errorf("%w: invalid participant name", ErrInvalidParticipantName)
			}
			msg, ok := args[1].(string)
			if !ok {
				return nil, fmt.Errorf("%w: %s.ask(msg) prompt must be a string", mode.ErrInvalidArgument, name)
			}
			p, exists := w.Participant(name)
			if !exists {
				return nil, fmt.Errorf("%w: %q", ErrParticipantNotFound, name)
			}
			return p.Ask(ctx, msg)
		}),
		"__doro_p_set": mode.NewSyncFunc("participant.set", func(_ context.Context, args []any) (any, error) {
			if len(args) < 2 {
				return nil, fmt.Errorf("%w: participant.set(opts) requires an options object", mode.ErrInvalidArgument)
			}
			name, _ := args[0].(string)
			opts, ok := args[1].(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%w: %s.set(opts) argument must be an object", mode.ErrInvalidArgument, name)
			}
			p, exists := w.Participant(name)
			if !exists {
				return nil, fmt.Errorf("%w: %q", ErrParticipantNotFound, name)
			}
			return p.Set(opts)
		}),
		"__doro_p_status": mode.NewSyncFunc("participant.status", func(_ context.Context, args []any) (any, error) {
			if len(args) < 1 {
				return nil, fmt.Errorf("%w: participant.status requires a name", mode.ErrInvalidArgument)
			}
			name, _ := args[0].(string)
			p, exists := w.Participant(name)
			if !exists {
				return nil, fmt.Errorf("%w: %q", ErrParticipantNotFound, name)
			}
			return p.statusMap(), nil
		}),
		"__doro_p_compact": mode.NewSyncFunc("participant.compact", func(_ context.Context, args []any) (any, error) {
			if len(args) < 1 {
				return nil, fmt.Errorf("%w: participant.compact requires a name", mode.ErrInvalidArgument)
			}
			name, _ := args[0].(string)
			p, exists := w.Participant(name)
			if !exists {
				return nil, fmt.Errorf("%w: %q", ErrParticipantNotFound, name)
			}
			return p.Compact(), nil
		}),
		"__doro_p_forget": mode.NewSyncFunc("participant.forget", func(_ context.Context, args []any) (any, error) {
			if len(args) < 1 {
				return nil, fmt.Errorf("%w: participant.forget requires a name", mode.ErrInvalidArgument)
			}
			name, _ := args[0].(string)
			p, exists := w.Participant(name)
			if !exists {
				return nil, fmt.Errorf("%w: %q", ErrParticipantNotFound, name)
			}
			return p.Forget(), nil
		}),
	}
}

func (w *Window) queueParticipantGlobalSync(name string, mount bool) {
	if w == nil || !isJSIdentString(name) {
		return
	}
	w.participantsMu.Lock()
	if w.pendingMountGlobals == nil {
		w.pendingMountGlobals = make(map[string]bool)
	}
	w.pendingMountGlobals[name] = mount
	w.participantsMu.Unlock()
}

func (w *Window) hasPendingParticipantGlobals() bool {
	if w == nil {
		return false
	}
	w.participantsMu.RLock()
	n := len(w.pendingMountGlobals)
	w.participantsMu.RUnlock()
	return n > 0
}

func (w *Window) syncPendingParticipantGlobals(sess *mode.Session) {
	if w == nil || sess == nil || sess.Closed() || sess.FloorDepth() != 0 {
		return
	}
	w.participantsMu.Lock()
	if len(w.pendingMountGlobals) == 0 {
		w.participantsMu.Unlock()
		return
	}
	pending := w.pendingMountGlobals
	w.pendingMountGlobals = nil
	w.participantsMu.Unlock()

	for name, shouldMount := range pending {
		_, active := w.Participant(name)
		if shouldMount && active {
			if err := w.mountParticipantGlobal(sess, name); err != nil && !errors.Is(err, errGlobalNameOccupied) {
				w.queueParticipantGlobalSync(name, true)
			}
		} else if !shouldMount && !active {
			if err := w.unmountParticipantGlobal(sess, name); err != nil {
				w.queueParticipantGlobalSync(name, false)
			}
		}
	}
}

var errGlobalNameOccupied = errors.New("window: globalThis property already exists")

func (w *Window) mountParticipantGlobal(sess *mode.Session, name string) error {
	if sess == nil || sess.Closed() || !isJSIdentString(name) {
		return nil
	}
	quoted, err := json.Marshal(name)
	if err != nil {
		return err
	}
	inputs := w.participantHostFuncs()
	code := fmt.Sprintf(`(() => {
  const n = %s;
  const _pAsk = inputs.__doro_p_ask;
  const _pSet = inputs.__doro_p_set;
  const _pStatus = inputs.__doro_p_status;
  const _pCompact = inputs.__doro_p_compact;
  const _pForget = inputs.__doro_p_forget;
  if (Object.prototype.hasOwnProperty.call(globalThis, n)) {
    const cur = globalThis[n];
    if (cur && typeof cur === "object" && cur.name === n && typeof cur.ask === "function") {
      return true;
    }
    return false;
  }
  const handle = Object.freeze({
    name: n,
    js_global: true,
    ask: (msg) => _pAsk(n, msg),
    set: (opts) => _pSet(n, opts),
    status: () => _pStatus(n),
    compact: () => _pCompact(n),
    forget: () => _pForget(n),
  });
  Object.defineProperty(globalThis, n, {
    value: handle,
    writable: false,
    enumerable: true,
    configurable: true,
  });
  return true;
})();`, string(quoted))
	res, err := sess.Submit(context.Background(), mode.Request{
		Internal: true,
		Code:     code,
		Inputs:   inputs,
	})
	if err != nil {
		return err
	}
	if mounted, ok := res.Value.(bool); ok && !mounted {
		return fmt.Errorf("%w: %q", errGlobalNameOccupied, name)
	}
	return nil
}

// InviteParticipantSummary invites a participant using primitive arguments
// (duck-typed by internal/tui without creating a package import cycle) and
// returns the formatted OnboardingDisclosure text.
func (w *Window) InviteParticipantSummary(name, model, provider, scope string, recentTurns int) (string, error) {
	_, disc, err := w.InviteParticipant(InviteParticipantOptions{
		Name:         name,
		Model:        model,
		Provider:     provider,
		HistoryScope: HistoryScope(scope),
		RecentTurns:  recentTurns,
	})
	if err != nil {
		return "", err
	}
	return disc.Format(), nil
}

// ParticipantsSummary formats the active session participant roster for
// append-only TUI display (`.participants`).
func (w *Window) ParticipantsSummary() string {
	parts := w.Participants()
	defRec := w.DefaultRecipient()
	var b strings.Builder
	b.WriteString("当前会话参与者（共享同一活 JS VM，模型上下文各自独立）：")
	for _, st := range parts {
		b.WriteByte('\n')
		marker := "  "
		if st.Kind == "agent" && st.Name == defRec {
			marker = "* "
		}
		state := "在线"
		if !st.Available {
			state = "不可用"
			if st.OfflineReason != "" {
				state += "（" + st.OfflineReason + "）"
			}
		}
		if st.Kind == "human" {
			fmt.Fprintf(&b, "%s%s [human] · %s", marker, st.Name, state)
			continue
		}
		role := "invited"
		if st.Primary {
			role = "primary"
		}
		modelInfo := st.Model
		if st.Provider != "" {
			modelInfo += " @ " + st.Provider
		}
		scopeNote := ""
		if st.Disclosure != nil {
			scopeNote = fmt.Sprintf(" · scope=%s", st.Disclosure.HistoryScope)
		}
		fmt.Fprintf(&b, "%s%s [agent/%s] · %s · %s · ctx=%d · cursor=#%d%s",
			marker, st.Name, role, state, modelInfo, st.ContextMessages, st.LastSeenTurn, scopeNote)
	}
	return b.String()
}

func (w *Window) unmountParticipantGlobal(sess *mode.Session, name string) error {
	if sess == nil || sess.Closed() || !isJSIdentString(name) {
		return nil
	}
	quoted, err := json.Marshal(name)
	if err != nil {
		return err
	}
	code := fmt.Sprintf(`(() => {
  const n = %s;
  const d = Object.getOwnPropertyDescriptor(globalThis, n);
  if (d && d.configurable && d.value && typeof d.value === "object" && d.value.name === n && typeof d.value.ask === "function") {
    delete globalThis[n];
  }
})();`, string(quoted))
	_, err = sess.Submit(context.Background(), mode.Request{
		Internal: true,
		Code:     code,
	})
	return err
}
