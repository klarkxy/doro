package acp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/klarkxy/doro/mode"
)

var (
	// ErrAskUnsupported indicates the connected ACP client does not advertise
	// form elicitation support (or no connection is active) to handle user.ask().
	ErrAskUnsupported = errors.New("acp: client does not support form elicitation for user.ask()")

	// ErrAskDeclined indicates the user declined the user.ask() prompt.
	ErrAskDeclined = errors.New("acp: user declined prompt")

	// ErrAskCanceled indicates the user.ask() prompt was canceled.
	ErrAskCanceled = errors.New("acp: user.ask() canceled")

	// ErrAskSecretUnsupported indicates secret input was requested, which is deferred to #82.
	ErrAskSecretUnsupported = errors.New("acp: user.ask({ secret: true }) is not supported in v0.1 (planned for #82)")

	// ErrAskInvalidResponse indicates the ACP client accepted elicitation without a valid string "answer" field.
	ErrAskInvalidResponse = errors.New("acp: client elicitation response missing required string field \"answer\"")

	// ErrAskBusy indicates another user.ask() prompt is already in flight for this session.
	ErrAskBusy = errors.New("acp: concurrent user.ask() calls are not allowed in the same session")

	// ErrAskBackground indicates user.ask() was invoked outside an active foreground turn (e.g. background timer).
	ErrAskBackground = errors.New("acp: user.ask() cannot be called from a background callback outside an active turn")
)

// AskRequest represents an agent-to-user question originating from `user.ask(question, opts?)`.
type AskRequest struct {
	SessionID  string
	ToolCallID string
	Question   string
	// Secret reserves the option slot for #82 password/secret handles; rejected in v0.1.
	Secret bool
}

// AskHandler handles `user.ask()` invocations. When nil on Server Config, the server
// maps `user.ask()` to ACP `elicitation/create` (form mode) over the active connection.
type AskHandler func(ctx context.Context, req AskRequest) (string, error)

// AskUser delegates a `user.ask()` question to the configured AskHandler or to
// the connected ACP client via standard ACP `elicitation/create` (form mode).
func (s *Server) AskUser(ctx context.Context, req AskRequest) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("%w: %v", ErrAskCanceled, err)
	}
	if req.Secret {
		return "", ErrAskSecretUnsupported
	}
	question := strings.TrimSpace(req.Question)
	if question == "" {
		question = "Input requested by doro"
	}
	req.Question = question

	if s.cfg.AskHandler != nil {
		return s.cfg.AskHandler(ctx, req)
	}

	s.mu.RLock()
	conn := s.conn
	caps := s.clientCaps
	s.mu.RUnlock()

	if conn == nil || caps.Elicitation == nil || caps.Elicitation.Form == nil {
		return "", ErrAskUnsupported
	}

	scope := &acpsdk.ElicitationSessionScope{
		SessionId: acpsdk.SessionId(req.SessionID),
	}
	if req.ToolCallID != "" {
		tcID := acpsdk.ToolCallId(req.ToolCallID)
		scope.ToolCallId = &tcID
	}

	title := "Answer"
	desc := "Reply to doro"
	elicitReq := acpsdk.CreateElicitationRequest{
		Form: &acpsdk.CreateElicitationForm{
			Mode:    "form",
			Message: question,
			Session: scope,
			RequestedSchema: acpsdk.ElicitationSchema{
				Type:     acpsdk.ElicitationSchemaTypeObject,
				Required: []string{"answer"},
				Properties: map[string]acpsdk.ElicitationPropertySchema{
					"answer": {
						String: &acpsdk.ElicitationPropertySchemaString{
							Title:       &title,
							Description: &desc,
						},
					},
				},
			},
		},
	}

	resp, err := conn.CreateElicitation(ctx, elicitReq)
	if err != nil {
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			return "", fmt.Errorf("%w: %v", ErrAskCanceled, err)
		}
		return "", fmt.Errorf("acp: elicitation/create failed: %w", err)
	}

	switch {
	case resp.Accept != nil:
		return extractElicitationAnswer(resp.Accept.Content)
	case resp.Decline != nil:
		return "", ErrAskDeclined
	case resp.Cancel != nil:
		return "", ErrAskCanceled
	default:
		return "", ErrAskDeclined
	}
}

func extractElicitationAnswer(content map[string]acpsdk.ElicitationContentValue) (string, error) {
	v, ok := content["answer"]
	if !ok || v.String == nil {
		return "", ErrAskInvalidResponse
	}
	return string(*v.String), nil
}

// acpUserGlobalBootstrapJS binds globalThis.user to the frozen require("user")
// participant object so `await user.ask(...)`, `user.name`, and `user.status()`
// work directly without a manual require("user") call.
const acpUserGlobalBootstrapJS = `"use strict";
(function () {
  const u = require("user");
  globalThis.user = Object.freeze({
    name: u.name,
    ask: u.ask,
    status: u.status,
  });
})();
`

func (s *Server) userAskAvailable() bool {
	if s.cfg.AskHandler != nil {
		return true
	}
	s.mu.RLock()
	conn := s.conn
	caps := s.clientCaps
	s.mu.RUnlock()
	return conn != nil && caps.Elicitation != nil && caps.Elicitation.Form != nil
}

// UserModuleExports returns native exports for `require("user")` bound to an
// ACP session, mapping `await user.ask(question, opts?)` to Server.AskUser.
// Custom HostManager/VMFactory embedders may mount these exports directly.
func (s *Server) UserModuleExports(sessionID string) map[string]any {
	return map[string]any{
		"name": "user",
		"status": mode.NewSyncFunc("user.status", func(_ context.Context, _ []any) (any, error) {
			return map[string]any{
				"name":      "user",
				"kind":      "human",
				"available": s.userAskAvailable(),
			}, nil
		}),
		"ask": mode.NewFunc("user.ask", func(ctx context.Context, args []any) (any, error) {
			if len(args) < 1 {
				return nil, fmt.Errorf("%w: user.ask(question, opts?) requires a question string", mode.ErrInvalidArgument)
			}
			question, ok := args[0].(string)
			if !ok {
				return nil, fmt.Errorf("%w: user.ask question must be a string", mode.ErrInvalidArgument)
			}
			secret := false
			if len(args) >= 2 && args[1] != nil {
				opts, ok := args[1].(map[string]any)
				if !ok {
					return nil, fmt.Errorf("%w: user.ask options must be an object", mode.ErrInvalidArgument)
				}
				if rawSecret, exists := opts["secret"]; exists {
					b, ok := rawSecret.(bool)
					if !ok {
						return nil, fmt.Errorf("%w: user.ask options.secret must be a boolean", mode.ErrInvalidArgument)
					}
					secret = b
				}
			}
			callID, release, err := s.beginSessionAsk(sessionID)
			if err != nil {
				return nil, err
			}
			defer release()

			return s.AskUser(ctx, AskRequest{
				SessionID:  sessionID,
				ToolCallID: callID,
				Question:   question,
				Secret:     secret,
			})
		}),
	}
}

const userModuleDescription = "ACP user participant (user.name, user.status(), async user.ask(question, opts?))"

// overlayRegistry overlays a single native module (e.g. "user") on top of an
// optional base mode.ModuleRegistry without mutating the base registry.
type overlayRegistry struct {
	base    mode.ModuleRegistry
	name    string
	exports map[string]any
}

func newOverlayRegistry(base mode.ModuleRegistry, name string, exports map[string]any) mode.ModuleRegistry {
	return &overlayRegistry{
		base:    base,
		name:    name,
		exports: exports,
	}
}

func (o *overlayRegistry) LookupNative(name string) (*mode.NativeModule, bool) {
	if o.base != nil {
		if mod, ok := o.base.LookupNative(name); ok {
			return mod, true
		}
	}
	if name == o.name {
		return &mode.NativeModule{
			Name:        o.name,
			Description: userModuleDescription,
			Exports:     o.exports,
		}, true
	}
	return nil, false
}

func (o *overlayRegistry) UnwrapModuleSources() mode.ModuleRegistry { return o.base }

func (o *overlayRegistry) LoadSourceWithOrigin(virtualPath string) ([]byte, string, error) {
	return mode.LoadSourceWithOrigin(o.base, virtualPath)
}

func (o *overlayRegistry) LoadSource(virtualPath string) ([]byte, error) {
	if o.base != nil {
		return o.base.LoadSource(virtualPath)
	}
	return nil, mode.ErrModuleNotFound
}

func (o *overlayRegistry) ListNative() []string {
	var names []string
	if o.base != nil {
		names = append(names, o.base.ListNative()...)
	}
	if !slices.Contains(names, o.name) {
		names = append(names, o.name)
	}
	slices.Sort(names)
	return names
}

func (o *overlayRegistry) ListAvailable() []mode.ModuleInfo {
	seen := make(map[string]mode.ModuleInfo)
	if o.base != nil {
		if al, ok := o.base.(mode.AvailableLister); ok {
			for _, info := range al.ListAvailable() {
				if info.Name == "" {
					continue
				}
				seen[info.Name] = info
			}
		} else {
			for _, name := range o.base.ListNative() {
				if name == "" {
					continue
				}
				desc := ""
				if nm, ok := o.base.LookupNative(name); ok && nm != nil {
					desc = nm.Description
				}
				seen[name] = mode.ModuleInfo{Name: name, Kind: "native", Description: desc}
			}
		}
	}
	// LookupNative gives the base module precedence. Keep its public
	// description (or its omission from ListAvailable) in that case.
	if seen[o.name].Kind != "native" {
		var native bool
		if o.base != nil {
			_, native = o.base.LookupNative(o.name)
		}
		if native {
			delete(seen, o.name)
		} else {
			seen[o.name] = mode.ModuleInfo{Name: o.name, Kind: "native", Description: userModuleDescription}
		}
	}
	out := make([]mode.ModuleInfo, 0, len(seen))
	for _, info := range seen {
		out = append(out, info)
	}
	slices.SortFunc(out, func(a, b mode.ModuleInfo) int {
		return strings.Compare(a.Name, b.Name)
	})
	return out
}
