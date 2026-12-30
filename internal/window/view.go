package window

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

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
	// ErrViewInteractiveUnsupported indicates ask_view was invoked in a terminal
	// or non-interactive fallback that cannot collect interactive form answers.
	ErrViewInteractiveUnsupported = errors.New("window: interactive ask_view form is unavailable in this terminal")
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

// TerminalViewHostConfig configures the terminal/TUI Deep View fallback host.
// ShowView renders readable data summaries (charts, tables, metrics, progress)
// or explicit unsupported-visual notices; AskView presents equivalent numbered
// text choices / field prompts via PromptLine (when interactive) and NEVER
// authorizes high-risk host actions or bypasses dedicated Approval handlers.
type TerminalViewHostConfig struct {
	// Renderer optionally formats Deep View fallback output with the active
	// console theme/NO_COLOR setting. When nil, a plain no-color Renderer writing
	// to Out is used.
	Renderer *console.Renderer
	// Out receives fallback output when Renderer is nil.
	Out io.Writer
	// PromptLine reads a single trimmed user input line for interactive ask_view
	// text choices/fields in TUI. When nil, ask_view renders the readable summary
	// with an explicit unsupported notice and returns ErrViewInteractiveUnsupported.
	PromptLine func(ctx context.Context, prompt string) (string, error)
}

type terminalViewHost struct {
	renderer   *console.Renderer
	promptLine func(ctx context.Context, prompt string) (string, error)
}

// NewTerminalViewHost constructs a terminal/TUI ViewHost that renders Deep View
// payloads as readable summaries and equivalent text choices, explicitly
// informing the user when a rich visual type cannot be rendered faithfully.
//
// Security boundary: ordinary Deep View forms handled here ONLY return plain
// validated JS data ({id, action, values, selected?}). They never grant host
// permissions or bypass Window's dedicated Approval/PermissionHandler channels.
func NewTerminalViewHost(cfg TerminalViewHostConfig) ViewHost {
	r := cfg.Renderer
	if r == nil {
		out := cfg.Out
		if out == nil {
			out = io.Discard
		}
		r = console.NewRenderer(out, console.RenderConfig{Color: false})
	}
	return &terminalViewHost{
		renderer:   r,
		promptLine: cfg.PromptLine,
	}
}

func (h *terminalViewHost) ShowView(ctx context.Context, req ViewRequest) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	res := h.renderer.RenderDeepView(req.Title, req.View, req.FloorDepth)
	if res.Text != "" {
		_ = h.renderer.WriteLine(res.Text)
	}
	out := map[string]any{
		"id":       req.RequestID,
		"title":    req.Title,
		"shown":    true,
		"fallback": "terminal",
	}
	if len(res.UnsupportedTypes) > 0 {
		u := make([]any, len(res.UnsupportedTypes))
		for i, s := range res.UnsupportedTypes {
			u[i] = s
		}
		out["unsupported"] = u
	}
	return out, nil
}

func (h *terminalViewHost) AskView(ctx context.Context, req ViewRequest) (any, error) {
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}
	if err := ctx.Err(); err != nil {
		return nil, mapViewCtxErr(err)
	}

	res := h.renderer.RenderDeepView(req.Title, req.View, req.FloorDepth)
	if res.Text != "" {
		_ = h.renderer.WriteLine(res.Text)
	}
	_ = h.renderer.WriteLine(h.renderer.RenderSystemNotice(req.FloorDepth, "普通交互表单仅用于收集数据，不会授予系统或高风险操作权限。"))

	if h.promptLine == nil {
		_ = h.renderer.WriteLine(h.renderer.RenderSystemNotice(req.FloorDepth, "当前终端为非交互模式，无法提交交互表单，请在交互式终端或桌面端中完成选择。"))
		return nil, ErrViewInteractiveUnsupported
	}

	root, ok := decodeTerminalViewRoot(req.View)
	if !ok {
		_ = h.renderer.WriteLine(h.renderer.RenderSystemNotice(req.FloorDepth, "终端无法解析该表单结构，请在桌面端查看。"))
		return nil, ErrViewInteractiveUnsupported
	}
	if err := validateTerminalViewSpec(req.View, root); err != nil {
		_ = h.renderer.WriteLine(h.renderer.RenderSystemNotice(req.FloorDepth, fmt.Sprintf("表单定义未通过安全与约束校验：%v", err)))
		return nil, err
	}

	inputs, answers := collectTerminalFormNodes(root)
	if len(answers) == 0 {
		_ = h.renderer.WriteLine(h.renderer.RenderSystemNotice(req.FloorDepth, "该视图不包含可提交的选项或提交控件。"))
		return nil, ErrViewInteractiveUnsupported
	}

	values := make(map[string]any, len(inputs))
	for _, in := range inputs {
		val, err := h.promptTerminalInput(ctx, in)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, ErrViewCancelled
			}
			return nil, mapViewCtxErr(err)
		}
		id, _ := in["id"].(string)
		values[id] = val
	}

	target := answers[0]
	for _, a := range answers {
		if t, _ := a["type"].(string); t == "options" {
			target = a
			break
		}
	}
	actionID, _ := target["id"].(string)
	if !isDeclaredTerminalAnswerID(answers, actionID) {
		return nil, fmt.Errorf("%w: unknown answer action %q", mode.ErrInvalidArgument, actionID)
	}
	out := map[string]any{
		"id":     req.RequestID,
		"action": actionID,
		"values": values,
	}

	if t, _ := target["type"].(string); t == "options" {
		selected, err := h.promptTerminalOptions(ctx, target)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, ErrViewCancelled
			}
			return nil, mapViewCtxErr(err)
		}
		selAny := make([]any, len(selected))
		for i, s := range selected {
			selAny[i] = s
		}
		out["selected"] = selAny
		if len(selected) == 1 {
			out["value"] = selected[0]
		}
	} else {
		label, _ := target["label"].(string)
		if strings.TrimSpace(label) == "" {
			label = "提交"
		}
		line, err := h.promptLine(ctx, fmt.Sprintf("输入 Enter 确认「%s」，或输入 .cancel / q 取消: ", label))
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, ErrViewCancelled
			}
			return nil, mapViewCtxErr(err)
		}
		if isExplicitTerminalCancel(line) || isTerminalCancel(line) {
			return nil, ErrViewCancelled
		}
	}
	return out, nil
}

const (
	terminalViewMaxBytes   = 32 << 10
	terminalViewMaxNodes   = 64
	terminalViewMaxDepth   = 8
	terminalViewMaxOptions = 12
	terminalViewMaxText    = 2000
)

func isTerminalSafeID(s string) bool {
	if len(s) == 0 || len(s) > 80 {
		return false
	}
	switch s {
	case "true", "false", "__proto__", "constructor", "prototype":
		return false
	}
	for i, r := range s {
		if i == 0 {
			if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_') {
				return false
			}
		} else {
			if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_') {
				return false
			}
		}
	}
	return true
}

func terminalTextSafe(s string, multiline bool, maxRunes int) bool {
	if !utf8.ValidString(s) {
		return false
	}
	if strings.ContainsAny(s, "\x00\x1b") {
		return false
	}
	if !multiline && strings.ContainsAny(s, "\r\n") {
		return false
	}
	if maxRunes > 0 && utf8.RuneCountInString(s) > maxRunes {
		return false
	}
	return true
}

func validateTerminalViewSpec(raw any, root map[string]any) error {
	if enc, err := json.Marshal(raw); err != nil {
		return fmt.Errorf("%w: invalid view payload", mode.ErrInvalidArgument)
	} else if len(enc) > terminalViewMaxBytes {
		return fmt.Errorf("%w: view exceeds %d byte limit", mode.ErrInvalidArgument, terminalViewMaxBytes)
	}
	nodes := 0
	ids := make(map[string]bool)
	var walk func(n map[string]any, depth int) error
	walk = func(n map[string]any, depth int) error {
		if n == nil {
			return fmt.Errorf("%w: nil view node", mode.ErrInvalidArgument)
		}
		if depth > terminalViewMaxDepth {
			return fmt.Errorf("%w: view depth exceeds %d", mode.ErrInvalidArgument, terminalViewMaxDepth)
		}
		nodes++
		if nodes > terminalViewMaxNodes {
			return fmt.Errorf("%w: view node count exceeds %d", mode.ErrInvalidArgument, terminalViewMaxNodes)
		}
		t := strings.ToLower(strings.TrimSpace(stringField(n, "type")))
		if idRaw, hasID := n["id"]; hasID && idRaw != nil {
			id, ok := idRaw.(string)
			if !ok || !isTerminalSafeID(id) {
				return fmt.Errorf("%w: invalid node id %v", mode.ErrInvalidArgument, idRaw)
			}
			if ids[id] {
				return fmt.Errorf("%w: duplicate node id %q", mode.ErrInvalidArgument, id)
			}
			ids[id] = true
		}
		switch t {
		case "input":
			id, _ := n["id"].(string)
			if !isTerminalSafeID(id) {
				return fmt.Errorf("%w: input node requires valid id", mode.ErrInvalidArgument)
			}
			if rawML, ok := n["maxLength"]; ok && rawML != nil {
				ml, okF := toFiniteFloat(rawML)
				if !okF || ml < 0 || ml > terminalViewMaxText {
					return fmt.Errorf("%w: invalid maxLength for %s", mode.ErrInvalidArgument, id)
				}
			}
		case "number", "slider":
			id, _ := n["id"].(string)
			if !isTerminalSafeID(id) {
				return fmt.Errorf("%w: %s node requires valid id", mode.ErrInvalidArgument, t)
			}
			var hasMin, hasMax bool
			var minV, maxV float64
			if rawMin, ok := n["min"]; ok && rawMin != nil {
				v, okF := toFiniteFloat(rawMin)
				if !okF {
					return fmt.Errorf("%w: invalid min for %s", mode.ErrInvalidArgument, id)
				}
				hasMin, minV = true, v
			}
			if rawMax, ok := n["max"]; ok && rawMax != nil {
				v, okF := toFiniteFloat(rawMax)
				if !okF {
					return fmt.Errorf("%w: invalid max for %s", mode.ErrInvalidArgument, id)
				}
				hasMax, maxV = true, v
			}
			if hasMin && hasMax && minV > maxV {
				return fmt.Errorf("%w: min > max for %s", mode.ErrInvalidArgument, id)
			}
		case "toggle":
			if id, _ := n["id"].(string); !isTerminalSafeID(id) {
				return fmt.Errorf("%w: toggle node requires valid id", mode.ErrInvalidArgument)
			}
		case "choice", "options":
			id, _ := n["id"].(string)
			if !isTerminalSafeID(id) {
				return fmt.Errorf("%w: %s node requires valid id", mode.ErrInvalidArgument, t)
			}
			opts := extractTerminalOptions(n["options"])
			if len(opts) == 0 || len(opts) > terminalViewMaxOptions {
				return fmt.Errorf("%w: %s requires 1..%d options", mode.ErrInvalidArgument, id, terminalViewMaxOptions)
			}
			seenLabels := make(map[string]bool, len(opts))
			for _, opt := range opts {
				if opt.label == "" || !terminalTextSafe(opt.label, false, 144) || seenLabels[opt.label] {
					return fmt.Errorf("%w: invalid or duplicate option label %q in %s", mode.ErrInvalidArgument, opt.label, id)
				}
				seenLabels[opt.label] = true
			}
		case "submit":
			if id, _ := n["id"].(string); !isTerminalSafeID(id) {
				return fmt.Errorf("%w: submit node requires valid id", mode.ErrInvalidArgument)
			}
		case "stack", "row", "tabs":
			if children, ok := n["children"].([]any); ok {
				for _, ch := range children {
					m, okM := ch.(map[string]any)
					if !okM {
						return fmt.Errorf("%w: invalid child node", mode.ErrInvalidArgument)
					}
					if err := walk(m, depth+1); err != nil {
						return err
					}
				}
			} else if children, ok := n["children"].([]map[string]any); ok {
				for _, m := range children {
					if err := walk(m, depth+1); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	return walk(root, 0)
}

func isDeclaredTerminalAnswerID(answers []map[string]any, id string) bool {
	if id == "" {
		return false
	}
	for _, a := range answers {
		if aid, _ := a["id"].(string); aid == id {
			return true
		}
	}
	return false
}

func decodeTerminalViewRoot(raw any) (map[string]any, bool) {
	switch v := raw.(type) {
	case map[string]any:
		if inner, ok := v["view"].(map[string]any); ok {
			return inner, true
		}
		if _, hasType := v["type"].(string); hasType {
			return v, true
		}
	case string:
		trimmed := strings.TrimSpace(v)
		if strings.HasPrefix(trimmed, "{") {
			var decoded map[string]any
			if err := json.Unmarshal([]byte(trimmed), &decoded); err == nil {
				if inner, ok := decoded["view"].(map[string]any); ok {
					return inner, true
				}
				if _, hasType := decoded["type"].(string); hasType {
					return decoded, true
				}
			}
		}
	}
	return nil, false
}

func collectTerminalFormNodes(root map[string]any) (inputs []map[string]any, answers []map[string]any) {
	var walk func(n map[string]any, depth int)
	walk = func(n map[string]any, depth int) {
		if n == nil || depth > 8 {
			return
		}
		t, _ := n["type"].(string)
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "choice", "input", "number", "slider", "toggle":
			if id, _ := n["id"].(string); id != "" {
				inputs = append(inputs, n)
			}
		case "options", "submit":
			if id, _ := n["id"].(string); id != "" {
				answers = append(answers, n)
			}
		case "stack", "row", "tabs":
			if children, ok := n["children"].([]any); ok {
				for _, ch := range children {
					if m, ok := ch.(map[string]any); ok {
						walk(m, depth+1)
					}
				}
			} else if children, ok := n["children"].([]map[string]any); ok {
				for _, m := range children {
					walk(m, depth+1)
				}
			}
		}
	}
	walk(root, 0)
	return inputs, answers
}

func isExplicitTerminalCancel(s string) bool {
	return strings.EqualFold(strings.TrimSpace(s), ".cancel")
}

func isTerminalCancel(s string) bool {
	low := strings.ToLower(strings.TrimSpace(s))
	return low == ".cancel" || low == "q" || low == "cancel" || low == "取消"
}

func (h *terminalViewHost) promptTerminalInput(ctx context.Context, n map[string]any) (any, error) {
	t := strings.ToLower(strings.TrimSpace(stringField(n, "type")))
	label := stringField(n, "label")
	if label == "" {
		label = stringField(n, "id")
	}
	required, _ := n["required"].(bool)
	switch t {
	case "toggle":
		defVal, _ := n["value"].(bool)
		defHint := "y/N"
		if defVal {
			defHint = "Y/n"
		}
		line, err := h.promptLine(ctx, fmt.Sprintf("%s [%s] (输入 .cancel / q 取消): ", label, defHint))
		if err != nil {
			return nil, err
		}
		if isExplicitTerminalCancel(line) || isTerminalCancel(line) {
			return nil, ErrViewCancelled
		}
		trim := strings.ToLower(strings.TrimSpace(line))
		if trim == "" {
			return defVal, nil
		}
		switch trim {
		case "y", "yes", "true", "1", "是":
			return true, nil
		case "n", "no", "false", "0", "否":
			return false, nil
		default:
			return nil, fmt.Errorf("%w: invalid toggle value %q for %s", mode.ErrInvalidArgument, trim, label)
		}

	case "number", "slider":
		line, err := h.promptLine(ctx, fmt.Sprintf("%s (数字, 输入 .cancel / q 取消): ", label))
		if err != nil {
			return nil, err
		}
		if isExplicitTerminalCancel(line) || isTerminalCancel(line) {
			return nil, ErrViewCancelled
		}
		trim := strings.TrimSpace(line)
		var f float64
		var hasVal bool
		if trim == "" {
			if defF, ok := toFiniteFloat(n["value"]); ok {
				f, hasVal = defF, true
			} else if !required && t == "number" {
				return nil, nil
			} else {
				return nil, fmt.Errorf("%w: required number %s is empty", mode.ErrInvalidArgument, label)
			}
		} else {
			parsed, err := strconv.ParseFloat(trim, 64)
			if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
				return nil, fmt.Errorf("%w: invalid number for %s", mode.ErrInvalidArgument, label)
			}
			f, hasVal = parsed, true
		}
		if hasVal {
			if minV, ok := toFiniteFloat(n["min"]); ok && f < minV {
				return nil, fmt.Errorf("%w: %s value %v is below min %v", mode.ErrInvalidArgument, label, f, minV)
			}
			if maxV, ok := toFiniteFloat(n["max"]); ok && f > maxV {
				return nil, fmt.Errorf("%w: %s value %v exceeds max %v", mode.ErrInvalidArgument, label, f, maxV)
			}
		}
		return f, nil

	case "choice":
		opts := extractTerminalOptions(n["options"])
		allowCustom, _ := n["allowCustom"].(bool)
		cancelHint := "输入 .cancel 取消"
		if !allowCustom {
			cancelHint = "输入 .cancel / q 取消"
		}
		line, err := h.promptLine(ctx, fmt.Sprintf("%s (输入编号 1-%d 或标签, %s): ", label, len(opts), cancelHint))
		if err != nil {
			return nil, err
		}
		trim := strings.TrimSpace(line)
		if trim == "" {
			if def, ok := n["value"]; ok && def != nil {
				return def, nil
			}
			if required {
				return nil, fmt.Errorf("%w: required choice %s is empty", mode.ErrInvalidArgument, label)
			}
			if len(opts) > 0 {
				return opts[0].value, nil
			}
			return "", nil
		}
		// Match declared option indices/labels/values BEFORE checking cancel tokens
		// so options literally named "q" / "cancel" / "取消" remain selectable.
		if idx, err := strconv.Atoi(trim); err == nil && idx >= 1 && idx <= len(opts) {
			return opts[idx-1].value, nil
		}
		for _, opt := range opts {
			if strings.EqualFold(trim, opt.label) || strings.EqualFold(trim, fmt.Sprint(opt.value)) {
				return opt.value, nil
			}
		}
		if isExplicitTerminalCancel(trim) || (!allowCustom && isTerminalCancel(trim)) {
			return nil, ErrViewCancelled
		}
		if allowCustom {
			if !terminalTextSafe(trim, false, terminalViewMaxText) {
				return nil, fmt.Errorf("%w: invalid characters or length for %s", mode.ErrInvalidArgument, label)
			}
			return trim, nil
		}
		return nil, fmt.Errorf("%w: invalid choice %q for %s", mode.ErrInvalidArgument, trim, label)

	default: // "input"
		multiline, _ := n["multiline"].(bool)
		maxLen := terminalViewMaxText
		if rawML, ok := toFiniteFloat(n["maxLength"]); ok && int(rawML) > 0 && int(rawML) < maxLen {
			maxLen = int(rawML)
		}
		line, err := h.promptLine(ctx, fmt.Sprintf("%s (输入 .cancel 取消): ", label))
		if err != nil {
			return nil, err
		}
		// Free-text inputs ONLY cancel on explicit `.cancel` (or EOF), never on
		// ordinary text values such as "q", "cancel", or "取消".
		if isExplicitTerminalCancel(line) {
			return nil, ErrViewCancelled
		}
		val := line
		if strings.TrimSpace(val) == "" {
			if def, ok := n["value"].(string); ok && def != "" {
				val = def
			}
		}
		if required && strings.TrimSpace(val) == "" {
			return nil, fmt.Errorf("%w: required field %s is empty", mode.ErrInvalidArgument, label)
		}
		if !terminalTextSafe(val, multiline, maxLen) {
			return nil, fmt.Errorf("%w: %s violates text or maxLength (%d) constraint", mode.ErrInvalidArgument, label, maxLen)
		}
		return val, nil
	}
}

type terminalOpt struct {
	label string
	value any
}

func extractTerminalOptions(raw any) []terminalOpt {
	var items []map[string]any
	switch v := raw.(type) {
	case []map[string]any:
		items = v
	case []any:
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				items = append(items, m)
			}
		}
	}
	out := make([]terminalOpt, 0, len(items))
	for _, m := range items {
		lbl := stringField(m, "label")
		val := m["value"]
		if val == nil {
			val = lbl
		}
		out = append(out, terminalOpt{label: lbl, value: val})
	}
	return out
}

func (h *terminalViewHost) promptTerminalOptions(ctx context.Context, n map[string]any) ([]string, error) {
	opts := extractTerminalOptions(n["options"])
	multi, _ := n["multi"].(bool)
	allowCustom, _ := n["allowCustom"].(bool)
	cancelHint := "输入 .cancel / q 取消"
	if allowCustom {
		cancelHint = "输入 .cancel 取消"
	}
	prompt := fmt.Sprintf("请选择编号 1-%d (%s): ", len(opts), cancelHint)
	if multi {
		prompt = fmt.Sprintf("请选择编号 1-%d，多个用逗号分隔 (%s): ", len(opts), cancelHint)
	}
	line, err := h.promptLine(ctx, prompt)
	if err != nil {
		return nil, err
	}
	trimmedLine := strings.TrimSpace(line)
	if isExplicitTerminalCancel(trimmedLine) {
		return nil, ErrViewCancelled
	}
	if !multi {
		// Check exact option match first so an option labeled "q"/"cancel"/"取消" can be chosen.
		if idx, err := strconv.Atoi(trimmedLine); err == nil && idx >= 1 && idx <= len(opts) {
			return []string{opts[idx-1].label}, nil
		}
		for _, opt := range opts {
			if strings.EqualFold(trimmedLine, opt.label) {
				return []string{opt.label}, nil
			}
		}
		if !allowCustom && isTerminalCancel(trimmedLine) {
			return nil, ErrViewCancelled
		}
		if trimmedLine == "" {
			return nil, fmt.Errorf("%w: no option selected", mode.ErrInvalidArgument)
		}
		if allowCustom {
			if !terminalTextSafe(trimmedLine, false, terminalViewMaxText) {
				return nil, fmt.Errorf("%w: invalid custom option", mode.ErrInvalidArgument)
			}
			return []string{trimmedLine}, nil
		}
		return nil, fmt.Errorf("%w: invalid option %q", mode.ErrInvalidArgument, trimmedLine)
	}

	parts := strings.Split(line, ",")
	var selected []string
	seen := make(map[string]bool)
	for _, rawPart := range parts {
		tok := strings.TrimSpace(rawPart)
		if tok == "" {
			continue
		}
		if idx, err := strconv.Atoi(tok); err == nil && idx >= 1 && idx <= len(opts) {
			lbl := opts[idx-1].label
			if !seen[lbl] {
				seen[lbl] = true
				selected = append(selected, lbl)
			}
			continue
		}
		matched := false
		for _, opt := range opts {
			if strings.EqualFold(tok, opt.label) {
				if !seen[opt.label] {
					seen[opt.label] = true
					selected = append(selected, opt.label)
				}
				matched = true
				break
			}
		}
		if !matched {
			if len(parts) == 1 && !allowCustom && isTerminalCancel(tok) {
				return nil, ErrViewCancelled
			}
			if allowCustom {
				if !terminalTextSafe(tok, false, terminalViewMaxText) {
					return nil, fmt.Errorf("%w: invalid custom option", mode.ErrInvalidArgument)
				}
				if !seen[tok] {
					seen[tok] = true
					selected = append(selected, tok)
				}
			} else {
				return nil, fmt.Errorf("%w: invalid option %q", mode.ErrInvalidArgument, tok)
			}
		}
	}
	if len(selected) == 0 {
		return nil, fmt.Errorf("%w: no option selected", mode.ErrInvalidArgument)
	}
	return selected, nil
}

func stringField(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return strings.TrimSpace(s)
}
