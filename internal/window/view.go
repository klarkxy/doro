package window

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"time"

	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/mode"
)

// Sentinel errors returned by structured view / form interactions.
var (
	// ErrViewUnavailable indicates show_view or ask_view was called without a
	// configured interactive view host.
	ErrViewUnavailable = errors.New("window: structured views are unavailable in this frontend")
	// ErrViewCancelled indicates the user cancelled a blocking ask_view card.
	ErrViewCancelled = errors.New("window: ask_view cancelled by user")
	// ErrViewTimeout indicates a blocking ask_view card exceeded its deadline.
	ErrViewTimeout = errors.New("window: ask_view timed out")
)

const maxViewTimeout = 24 * time.Hour

// ViewRequest carries a structured Deep View display or form payload delivered
// from shared window JS (either human JS or Agent run_code) to the host.
type ViewRequest struct {
	Submission    console.SubmissionID `json:"-"`
	SessionID     string
	VMGeneration  int
	ToolCallID    string
	ParentEventID string
	ParentTurnSeq int64
	FloorFrameID  uint64
	FromActor     string
	FloorDepth    int
	RequestID     string
	Title         string
	View          any
	Blocking      bool
	Timeout       time.Duration
}

// ViewHost handles non-blocking show_view and blocking ask_view calls from the
// shared JS window. Keeping this interface pure Go lets desktop/ own rendering
// and validation while CLI/TUI/MCP/ACP remain untouched when ViewHost is nil.
type ViewHost interface {
	ShowView(ctx context.Context, req ViewRequest) (any, error)
	AskView(ctx context.Context, req ViewRequest) (any, error)
}

// ViewPrompt is a one-shot reply handle for a blocking ask_view call on an
// asynchronous frontend. Like Prompt, it enforces submission ownership,
// cancellation precedence, and submit-once idempotency via atomic CAS.
type ViewPrompt struct {
	Request ViewRequest
	*viewPromptState
}

type viewPromptOutcome struct {
	value any
	err   error
}

type viewPromptState struct {
	owner   console.SubmissionID
	ctx     context.Context
	claimed atomic.Bool
	result  chan viewPromptOutcome
}

// Done closes when the prompt is answered, cancelled, or times out.
func (p *ViewPrompt) Done() <-chan struct{} { return p.ctx.Done() }

// Err returns the prompt context's cancellation or deadline error, if any.
func (p *ViewPrompt) Err() error {
	if p == nil || p.viewPromptState == nil {
		return context.Canceled
	}
	return p.ctx.Err()
}

// Reply delivers a validated structured JS value once, only for the
// originating submission while the prompt is still live.
func (p *ViewPrompt) Reply(from console.SubmissionID, value any) bool {
	if p == nil || p.viewPromptState == nil || from != p.owner || p.ctx.Err() != nil || !p.claimed.CompareAndSwap(false, true) {
		return false
	}
	p.result <- viewPromptOutcome{value: value}
	return true
}

// Cancel settles a live ViewPrompt with an error once (default ErrViewCancelled).
func (p *ViewPrompt) Cancel(from console.SubmissionID, err error) bool {
	if p == nil || p.viewPromptState == nil || from != p.owner || p.ctx.Err() != nil || !p.claimed.CompareAndSwap(false, true) {
		return false
	}
	if err == nil {
		err = ErrViewCancelled
	}
	p.result <- viewPromptOutcome{err: err}
	return true
}

type promptViewHost struct {
	show func(context.Context, ViewRequest) (any, error)
	asks chan<- *ViewPrompt
}

// PromptViewHost bridges show_view and ask_view to an asynchronous UI event loop.
func PromptViewHost(show func(context.Context, ViewRequest) (any, error), asks chan<- *ViewPrompt) ViewHost {
	return &promptViewHost{show: show, asks: asks}
}

func (h *promptViewHost) ShowView(ctx context.Context, req ViewRequest) (any, error) {
	if h == nil || h.show == nil {
		return nil, ErrViewUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return h.show(ctx, req)
}

func (h *promptViewHost) AskView(ctx context.Context, req ViewRequest) (any, error) {
	if h == nil || h.asks == nil {
		return nil, ErrViewUnavailable
	}
	var cancel context.CancelFunc
	if req.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}
	defer cancel()

	p := &ViewPrompt{
		Request: req,
		viewPromptState: &viewPromptState{
			owner:  req.Submission,
			ctx:    ctx,
			result: make(chan viewPromptOutcome, 1),
		},
	}
	select {
	case <-ctx.Done():
		return nil, mapViewCtxErr(ctx.Err())
	case h.asks <- p:
	}
	select {
	case <-ctx.Done():
		return nil, mapViewCtxErr(ctx.Err())
	case out := <-p.result:
		if err := ctx.Err(); err != nil {
			return nil, mapViewCtxErr(err)
		}
		if out.err != nil {
			return nil, out.err
		}
		return out.value, nil
	}
}

func mapViewCtxErr(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", ErrViewTimeout, err)
	}
	return err
}

func parseViewArgs(fn string, args []any, allowTimeout bool) (title string, view any, timeout time.Duration, err error) {
	if len(args) == 0 {
		return "", nil, 0, fmt.Errorf("%w: %s requires a view specification", mode.ErrInvalidArgument, fn)
	}
	var opts map[string]any
	switch first := args[0].(type) {
	case string:
		if len(args) >= 2 {
			title = first
			view = args[1]
			if len(args) >= 3 && args[2] != nil {
				m, ok := args[2].(map[string]any)
				if !ok {
					return "", nil, 0, fmt.Errorf("%w: %s options must be an object", mode.ErrInvalidArgument, fn)
				}
				opts = m
			}
		} else {
			view = first
		}
	case map[string]any:
		if rawView, hasView := first["view"]; hasView {
			view = rawView
			if rawTitle, ok := first["title"]; ok && rawTitle != nil {
				s, ok := rawTitle.(string)
				if !ok {
					return "", nil, 0, fmt.Errorf("%w: %s title must be a string", mode.ErrInvalidArgument, fn)
				}
				title = s
			}
			opts = first
		} else if _, hasType := first["type"]; hasType {
			view = first
		} else {
			return "", nil, 0, fmt.Errorf("%w: %s expects { title?, view } or a view node", mode.ErrInvalidArgument, fn)
		}
		if len(args) >= 2 && args[1] != nil {
			m, ok := args[1].(map[string]any)
			if !ok {
				return "", nil, 0, fmt.Errorf("%w: %s options must be an object", mode.ErrInvalidArgument, fn)
			}
			if rawTitle, ok := m["title"]; ok && rawTitle != nil {
				s, ok := rawTitle.(string)
				if !ok {
					return "", nil, 0, fmt.Errorf("%w: %s title must be a string", mode.ErrInvalidArgument, fn)
				}
				if title == "" {
					title = s
				}
			}
			if opts == nil {
				opts = m
			} else {
				merged := make(map[string]any, len(opts)+len(m))
				for k, v := range opts {
					merged[k] = v
				}
				for k, v := range m {
					merged[k] = v
				}
				opts = merged
			}
		}
	default:
		return "", nil, 0, fmt.Errorf("%w: %s expects a view object, deepui-lang string, or (title, view)", mode.ErrInvalidArgument, fn)
	}
	if view == nil {
		return "", nil, 0, fmt.Errorf("%w: %s view is required", mode.ErrInvalidArgument, fn)
	}
	if allowTimeout && opts != nil {
		rawTimeout, hasMs := opts["timeoutMs"]
		if !hasMs {
			rawTimeout, hasMs = opts["timeout"]
		}
		if hasMs && rawTimeout != nil {
			ms, ok := toFiniteFloat(rawTimeout)
			if !ok || ms <= 0 || ms > float64(maxViewTimeout/time.Millisecond) {
				return "", nil, 0, fmt.Errorf("%w: %s timeoutMs must be a positive finite number of milliseconds", mode.ErrInvalidArgument, fn)
			}
			timeout = time.Duration(ms * float64(time.Millisecond))
			if timeout <= 0 {
				timeout = time.Millisecond
			}
		}
	}
	title = strings.TrimSpace(title)
	return title, view, timeout, nil
}

func toFiniteFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, !math.IsNaN(n) && !math.IsInf(n, 0)
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	default:
		return 0, false
	}
}

func (w *Window) showViewJS(ctx context.Context, args []any) (any, error) {
	if w.Closed() {
		return nil, mode.ErrClosed
	}
	if w.cfg.ViewHost == nil {
		return nil, ErrViewUnavailable
	}
	title, view, _, err := parseViewArgs("show_view", args, false)
	if err != nil {
		return nil, err
	}
	sess := w.currentSession()
	if sess == nil || sess.Closed() {
		return nil, mode.ErrClosed
	}
	submission := w.submission(ctx)
	if submission.Number != 0 {
		w.activeMu.RLock()
		if w.activeSubmitID == submission.Number && w.activeExitRequested {
			w.activeMu.RUnlock()
			return nil, mode.ErrClosed
		}
		if w.activeSubmitID != submission.Number {
			submission.Number = 0
		}
		w.activeMu.RUnlock()
	}
	fromActor := ""
	var (
		frameID       uint64
		parentTurnSeq int64
	)
	if top, ok := sess.FloorTop(); ok {
		fromActor = top.Actor
		frameID = top.FrameID
		parentTurnSeq = top.ActiveTurnSeq
	}
	depth := sess.FloorDepth()
	if depth > 0 {
		depth--
	}
	sid, vmGen := w.currentIdentity()
	if sid == "" {
		sid = sess.ID()
	}
	tool, _ := ctx.Value(toolKey{}).(toolOrigin)
	if tool.window != w.id || (tool.root != 0 && tool.root != submission.Number) {
		tool = toolOrigin{}
	}
	parentOrigin := w.currentExecOrigin(ctx)
	parentEventID := tool.eventID
	if parentEventID == "" {
		parentEventID = parentOrigin.eventID
	}
	if parentTurnSeq == 0 {
		if tool.turnSeq > 0 {
			parentTurnSeq = tool.turnSeq
		} else {
			parentTurnSeq = parentOrigin.turnSeq
		}
	}
	replyCtx := context.WithValue(ctx, submissionKey{}, nil)
	replyCtx = context.WithValue(replyCtx, toolKey{}, nil)
	replyCtx = context.WithValue(replyCtx, execOriginKey{}, nil)
	replyCtx = context.WithValue(replyCtx, agentInterruptKey{window: w.id}, nil)

	req := ViewRequest{
		Submission:    submission,
		SessionID:     sid,
		VMGeneration:  vmGen,
		ToolCallID:    tool.id,
		ParentEventID: parentEventID,
		ParentTurnSeq: parentTurnSeq,
		FloorFrameID:  frameID,
		FromActor:     fromActor,
		FloorDepth:    depth,
		RequestID:     fmt.Sprintf("view-%d-%d", w.id, w.viewSeq.Add(1)),
		Title:         title,
		View:          view,
		Blocking:      false,
	}
	return w.cfg.ViewHost.ShowView(replyCtx, req)
}

func (w *Window) askViewJS(ctx context.Context, args []any) (any, error) {
	if w.Closed() {
		return nil, mode.ErrClosed
	}
	if w.cfg.ViewHost == nil {
		return nil, ErrViewUnavailable
	}
	title, view, timeout, err := parseViewArgs("ask_view", args, true)
	if err != nil {
		return nil, err
	}
	sess := w.currentSession()
	if sess == nil || sess.Closed() {
		return nil, mode.ErrClosed
	}
	fromActor := ""
	if top, ok := sess.FloorTop(); ok {
		fromActor = top.Actor
	}
	sid, vmGen := w.currentIdentity()
	if sid == "" {
		sid = sess.ID()
	}

	target := "__doro_view__"
	if fromActor == target {
		target = "__doro_view_alt__"
	}
	return sess.BorrowFloor(ctx, mode.BorrowOptions{TargetActor: target}, func(floorCtx context.Context) (any, error) {
		depth := sess.FloorDepth() - 1
		if depth < 1 {
			depth = 1
		}
		var (
			frameID       uint64
			parentTurnSeq int64
		)
		if top, ok := sess.FloorTop(); ok {
			frameID = top.FrameID
			parentTurnSeq = top.ParentTurnSeq
		}
		submission := w.submission(floorCtx)
		tool, _ := floorCtx.Value(toolKey{}).(toolOrigin)
		if tool.done != nil {
			select {
			case <-tool.done:
				tool = toolOrigin{}
			default:
			}
		}
		if tool.window != w.id || (tool.root != 0 && tool.root != submission.Number) {
			tool = toolOrigin{}
		}
		parentOrigin := w.currentExecOrigin(floorCtx)
		parentEventID := tool.eventID
		if parentEventID == "" {
			parentEventID = parentOrigin.eventID
		}
		if parentTurnSeq == 0 {
			if tool.turnSeq > 0 {
				parentTurnSeq = tool.turnSeq
			} else {
				parentTurnSeq = parentOrigin.turnSeq
			}
		}
		if submission.Number != 0 {
			w.activeMu.RLock()
			if w.activeSubmitID == submission.Number && w.activeExitRequested {
				w.activeMu.RUnlock()
				return nil, mode.ErrClosed
			}
			if w.activeSubmitID != submission.Number {
				submission.Number = 0
				if w.activeExitRequested {
					tool = toolOrigin{}
				}
			}
			w.activeMu.RUnlock()
		}
		if err := floorCtx.Err(); err != nil {
			return nil, err
		}
		replyCtx := context.WithValue(floorCtx, submissionKey{}, nil)
		replyCtx = context.WithValue(replyCtx, toolKey{}, nil)
		replyCtx = context.WithValue(replyCtx, execOriginKey{}, nil)
		replyCtx = context.WithValue(replyCtx, agentInterruptKey{window: w.id}, nil)

		req := ViewRequest{
			Submission:    submission,
			SessionID:     sid,
			VMGeneration:  vmGen,
			ToolCallID:    tool.id,
			ParentEventID: parentEventID,
			ParentTurnSeq: parentTurnSeq,
			FloorFrameID:  frameID,
			FromActor:     fromActor,
			FloorDepth:    depth,
			RequestID:     fmt.Sprintf("ask-%d-%d", w.id, w.viewSeq.Add(1)),
			Title:         title,
			View:          view,
			Blocking:      true,
			Timeout:       timeout,
		}
		val, err := w.cfg.ViewHost.AskView(replyCtx, req)
		if err != nil {
			return nil, err
		}
		if floorCtx.Err() != nil {
			return nil, floorCtx.Err()
		}
		if submission.Number != 0 {
			w.activeMu.RLock()
			same := w.activeSubmitID == submission.Number
			w.activeMu.RUnlock()
			if !same {
				return nil, context.Canceled
			}
		}
		return val, nil
	})
}
