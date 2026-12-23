// Package window implements the #79 window-first participant and global object
// layer (`session`, `doro`, `user`, `ask`), public shared turn record,
// incremental folding-aligned Agent context, and comment-only `doro.ask` sugar.
package window

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/klarkxy/doro/internal/tui"
)

var (
	// ErrUnattended indicates user.ask() was invoked in a non-interactive/unattended
	// frontend (such as `doro -p` or `doro run`) where no human can answer.
	ErrUnattended = errors.New("window: user.ask() unavailable in unattended mode")

	// ErrPrivilegeEscalation indicates a JS call attempted to mutate a forbidden
	// security/capability setting (such as trust, api_key, endpoint, or presets).
	ErrPrivilegeEscalation = errors.New("window: privilege escalation denied")

	// ErrModelNotConfigured indicates doro.ask() or doro.set() was called without a configured model.
	ErrModelNotConfigured = errors.New("window: model is not configured")

	// ErrModelNotAllowed indicates doro.set({ model }) requested a model outside the pre-configured allowlist.
	ErrModelNotAllowed = errors.New("window: requested model is not in the configured allowlist")
)

// ParticipantStatus is the read-only status snapshot returned by Participant.Status().
type ParticipantStatus struct {
	Name            string         `json:"name"`
	Kind            string         `json:"kind"` // "human" or "agent"
	Available       bool           `json:"available"`
	Model           string         `json:"model,omitempty"`
	AllowedModels   []string       `json:"allowed_models,omitempty"`
	ContextMessages int            `json:"context_messages,omitempty"`
	LastSeenTurn    int64          `json:"last_seen_turn,omitempty"`
	Steps           int            `json:"steps,omitempty"`
	ToolCalls       int            `json:"tool_calls,omitempty"`
	Extra           map[string]any `json:"extra,omitempty"`
}

// Participant is the unified interface implemented by both human (`user`) and
// Agent (`doro`, and future subagents) participants sharing a JS window.
type Participant interface {
	Name() string
	Ask(ctx context.Context, question string) (any, error)
	Status() ParticipantStatus
}

// UserAskRequest describes a nested `user.ask(question, opts?)` prompt delegated
// to the active frontend (TUI, ACP, --json, or unattended -p/run).
type UserAskRequest struct {
	FromActor  string
	FloorDepth int
	Question   string
	Secret     bool
}

// UserAskReply carries the frontend's response to a UserAskRequest.
//
// Frontends either:
//   - Set EvaluateAsJS=true with RawInput (TUI): comment-only input returns the
//     comment text as a string, while JS expressions evaluate in the borrowed
//     `user` floor frame and return the resulting JS value; OR
//   - Set HasDirectValue=true with DirectValue (ACP / --json / programmatic):
//     returns DirectValue directly without JS evaluation.
type UserAskReply struct {
	RawInput       string
	EvaluateAsJS   bool
	DirectValue    any
	HasDirectValue bool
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
	return func(_ context.Context, _ UserAskRequest) (UserAskReply, error) {
		return UserAskReply{}, fmt.Errorf("%w (%s): no interactive user present to answer user.ask()", ErrUnattended, name)
	}
}

// TUIUserAsker adapts a TUI prompt callback (such as (*tui.TUI).PromptAsk) into
// a UserAsker whose comment-only replies become strings and JS expressions evaluate.
func TUIUserAsker(promptFn func(ctx context.Context, floorDepth int, question string, secret bool) (string, error)) UserAsker {
	if promptFn == nil {
		return UnattendedUserAsker("tui")
	}
	return func(ctx context.Context, req UserAskRequest) (UserAskReply, error) {
		raw, err := promptFn(ctx, req.FloorDepth, req.Question, req.Secret)
		if err != nil {
			return UserAskReply{}, err
		}
		if req.Secret {
			return UserAskReply{DirectValue: raw, HasDirectValue: true}, nil
		}
		return UserAskReply{RawInput: raw, EvaluateAsJS: true}, nil
	}
}

// ACPUserAsker adapts an ACP elicitation ask function (such as (*acp.Server).AskUser)
// into a UserAsker returning the client's string reply directly.
func ACPUserAsker(askFn func(ctx context.Context, question string, secret bool) (string, error)) UserAsker {
	if askFn == nil {
		return UnattendedUserAsker("acp")
	}
	return func(ctx context.Context, req UserAskRequest) (UserAskReply, error) {
		ans, err := askFn(ctx, req.Question, req.Secret)
		if err != nil {
			return UserAskReply{}, err
		}
		return UserAskReply{DirectValue: ans, HasDirectValue: true}, nil
	}
}

// JSONEventUserAsker emits a structured tui.EventAskPrompt event (for `--json`)
// and delegates answering to responder (or rejects with ErrUnattended when nil).
func JSONEventUserAsker(emit func(tui.WindowEvent) error, responder UserAsker) UserAsker {
	return func(ctx context.Context, req UserAskRequest) (UserAskReply, error) {
		if emit != nil {
			if err := emit(tui.WindowEvent{
				Type:       tui.EventAskPrompt,
				Actor:      req.FromActor,
				FloorDepth: req.FloorDepth,
				AskPrompt: &tui.AskPromptEvent{
					FromActor: req.FromActor,
					Question:  req.Question,
					Secret:    req.Secret,
				},
			}); err != nil {
				return UserAskReply{}, err
			}
		}
		if responder == nil {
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
func (u *UserParticipant) Ask(ctx context.Context, question string) (any, error) {
	return u.AskWithOptions(ctx, question, false)
}

// AskWithOptions lends the window floor back to the human participant, passing
// the optional secret flag through to the frontend UserAsker.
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
