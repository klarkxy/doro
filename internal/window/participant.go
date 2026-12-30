package window

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/secrets"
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
)

// ParticipantStatus is the read-only status snapshot returned by Participant.Status().
type ParticipantStatus struct {
	Name            string              `json:"name"`
	Kind            string              `json:"kind"` // "human" or "agent"
	Available       bool                `json:"available"`
	Model           string              `json:"model,omitempty"`
	AllowedModels   []string            `json:"allowed_models,omitempty"`
	Effort          llm.ReasoningEffort `json:"effort,omitempty"`
	ContextWindow   int                 `json:"context_window,omitempty"`
	Capabilities    *llm.Capabilities   `json:"capabilities,omitempty"`
	ContextMessages int                 `json:"context_messages"`
	LastSeenTurn    int64               `json:"last_seen_turn"`
	Steps           int                 `json:"steps"`
	ToolCalls       int                 `json:"tool_calls"`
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
		"available": u.asker != nil,
	}
}
