package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/window"
	"github.com/klarkxy/doro/mode"
)

// The signal graph belongs to the UI thread. Workers deliver immutable messages
// to that thread, always addressed to the sheet that started the evaluation.
type workspace struct {
	open                        openWindow
	panels                      *ui.Signal[[]*panel]
	panel                       *ui.Signal[*panel]
	variables                   *panel
	plugins                     *pluginHost
	dir, path                   string
	c                           *ui.Context
	current                     *ui.Signal[string]
	sheets                      *ui.Signal[[]*sheet]
	left, right                 *ui.Signal[bool]
	leftWidth, rightWidth, zoom *ui.Signal[float32]
	font                        *ui.Signal[int]
	drawer, inspector           *ui.Signal[bool]
	errorText                   *ui.Signal[string]
	picker                      *ui.Signal[bool]
	closed                      atomic.Bool
	next                        int
}

type layout struct {
	Left, Right                 bool
	LeftWidth, RightWidth, Zoom float32
	Font                        int
}

func loadLayout(path string) layout {
	defaults := layout{Left: true, LeftWidth: 244, RightWidth: 304, Zoom: 1, Font: 15}
	if path == "" {
		return defaults
	}
	data, err := os.ReadFile(path)
	l := defaults
	if err != nil || json.Unmarshal(data, &l) != nil {
		return defaults
	}
	l.LeftWidth = max(168, min(420, l.LeftWidth))
	l.RightWidth = max(200, min(500, l.RightWidth))
	l.Zoom = max(.8, min(1.4, l.Zoom))
	l.Font = max(12, min(24, l.Font))
	return l
}

func saveLayout(path string, l layout) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".layout-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(l)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

func newWorkspace(dir, path string) (*workspace, error) {
	return workspaceWith(dir, path, standalone)
}
func workspaceWith(dir, path string, open openWindow) (*workspace, error) {
	l := loadLayout(path)
	a := &workspace{dir: dir, path: path, open: open,
		panels: ui.NewSignalFunc([]*panel{}, nil), panel: ui.NewSignal[*panel](nil),
		sheets: ui.NewSignalFunc([]*sheet{}, nil), current: ui.NewSignal(""),
		left: ui.NewSignal(l.Left), right: ui.NewSignal(l.Right),
		leftWidth: ui.NewSignal(l.LeftWidth), rightWidth: ui.NewSignal(l.RightWidth),
		font: ui.NewSignal(l.Font), zoom: ui.NewSignal(l.Zoom),
		drawer: ui.NewSignal(false), inspector: ui.NewSignal(false), errorText: ui.NewSignal(""), picker: ui.NewSignal(false),
	}
	a.variables = &panel{id: "doro.variables", title: "变量与结果", glyph: "braces", render: a.inspectorView}
	if _, err := a.registerPanel(a.variables); err != nil {
		return nil, err
	}
	a.initPlugins()
	if err := a.addSheet(); err != nil {
		return nil, err
	}
	return a, nil
}

type row struct {
	id                  int
	kind, caption, text string
	generation          int
	turn                int64
	archived            string
	live                *ui.Signal[string]
	done                *ui.Signal[bool]
	closedText          string
	card                *cardView
	cards               map[int]*cardView
	reconciledText      string
	form                *formState
	filter              func(string) string
	eventID             string
	callID              string
	parentEventID       string
	turnLabel           string
	status              string
	duration            time.Duration
	startedAt           time.Time
	detached            bool
}

type sheet struct {
	id               string
	title            *ui.Signal[string]
	win              *window.Window
	snapshot         *ui.Signal[*snapshot]
	historical       *ui.Signal[*row]
	redact           func(string) string
	backend          console.WindowBackend
	release          func()
	model            *ui.Signal[string]
	modelRevision    *ui.Signal[int]
	ai               *ui.Signal[bool]
	alternate        *editor.Buffer
	otherHistory     []string
	otherPos         int
	otherSaved       string
	project          string
	cwd              *ui.Signal[string]
	lastEnd          *agent.TurnEndEvent
	answerDisplayed  bool
	comment          bool
	waiting          *ui.Signal[*interaction]
	forms            map[string]*formState
	pendingFollowups *ui.Signal[[]string]
	stream           *row
	editors          map[*editor.Buffer]*editor.State
	live             *ui.Signal[bool]
	list             *ui.ListElement[docItem, string]
	rows             *ui.Signal[[]*row]
	draft            *editor.Buffer
	field            ui.Element
	history          []string
	pos              int
	saved            string
	run              *ui.Signal[*execution]
	number           int
	generation       *ui.Signal[int]
	ended            *ui.Signal[bool]
	traceExpanded    map[string]bool
	traceRev         *ui.Signal[int]
	focusedFailure   *ui.Signal[string]
	activeExecs      map[string]*row
	activeHumanExec  *row
	cachedRows              []*row
	cachedTraceRev          int
	cachedItems             []docItem
	cachedGroups            map[string]*traceGroup
	suppressPromptAutoFocus bool
}

type execution struct {
	cancel   context.CancelFunc
	done     chan struct{}
	stopping *ui.Signal[bool]
	escalate chan struct{}
}

func (a *workspace) addSheet() error {
	a.next++
	name := fmt.Sprintf("窗口 %d", a.next)
	s := &sheet{id: fmt.Sprint(a.next), title: ui.NewSignal(name), editors: make(map[*editor.Buffer]*editor.State), live: ui.NewSignal(true),
		model: ui.NewSignal(""), modelRevision: ui.NewSignal(0), ai: ui.NewSignal(false),
		waiting: ui.NewSignal[*interaction](nil), forms: map[string]*formState{},
		pendingFollowups: ui.NewSignalFunc([]string(nil), slices.Equal), alternate: editor.NewBuffer(""),
		rows: ui.NewSignalFunc([]*row{}, nil), draft: editor.NewBuffer(""),
		run: ui.NewSignal[*execution](nil), generation: ui.NewSignal(1), ended: ui.NewSignal(false),
		traceExpanded: map[string]bool{}, traceRev: ui.NewSignal(0), focusedFailure: ui.NewSignal(""),
		activeExecs: map[string]*row{},
	}
	if err := a.open(a, s); err != nil {
		return err
	}
	if s.project == "" {
		s.project = a.dir
	}
	s.cwd = ui.NewSignal(s.project)
	s.win.Renderer().LockColorOff()
	s.snapshot = ui.NewSignal(takeSnapshot(context.Background(), s.win))
	s.historical = ui.NewSignal[*row](nil)
	s.redact = s.win.DisplayRedactor()
	if s.ai.Peek() {
		s.alternate.SetLanguage(editor.LanguageFor("prompt.js"))
	} else {
		s.draft.SetLanguage(editor.LanguageFor("prompt.js"))
	}
	s.append("prompt", "", "")
	a.sheets.Set(append(a.sheets.Peek(), s))
	a.current.Set(s.id)
	a.drawer.Set(false)
	return nil
}

func (a *workspace) active() *sheet {
	id := a.current.Get()
	for _, s := range a.sheets.Get() {
		if s.id == id {
			return s
		}
	}
	panic("active window is missing")
}

func (a *workspace) close() {
	if !a.closed.CompareAndSwap(false, true) {
		return
	}
	for _, s := range a.sheets.Peek() {
		if e := s.run.Peek(); e != nil {
			e.cancel()
			<-e.done
		}
		s.release()
	}
	l := layout{a.left.Peek(), a.right.Peek(), a.leftWidth.Peek(), a.rightWidth.Peek(), a.zoom.Peek(), a.font.Peek()}
	a.closePlugins()
	if a.path != "" {
		if err := saveLayout(a.path, l); err != nil {
			log.Printf("save layout: %v", err)
		}
	}
}

func (s *sheet) append(kind, caption, text string) {
	s.number++
	s.rows.Set(append(s.rows.Peek(), &row{id: s.number, kind: kind, caption: caption, text: text}))
}

func (s *sheet) recall(delta int) {
	if s.pos < len(s.history) && s.draft.String() != s.history[s.pos] {
		s.pos = len(s.history)
		s.saved = s.draft.String()
		if delta > 0 {
			return
		}
	}
	if s.pos == len(s.history) {
		s.saved = s.draft.String()
	}
	s.pos = max(0, min(len(s.history), s.pos+delta))
	text := s.saved
	if s.pos < len(s.history) {
		text = s.history[s.pos]
	}
	s.draft.Set(text)
}

func (a *workspace) submit(s *sheet) {
	if st := s.editors[s.draft]; st != nil && st.Composing() {
		return
	}
	if a.closed.Load() || s.run.Peek() != nil || s.ended.Peek() {
		return
	}
	text := s.draft.String()
	code, cls := console.PrepareInput(text, s.ai.Peek())
	if cls.Kind == console.InputEmpty {
		return
	}
	s.lastEnd = nil
	s.comment = cls.Kind == console.InputCommentOnly
	s.answerDisplayed = false
	s.history = append(s.history, text)
	s.pos = len(s.history)
	s.saved = ""
	s.draft.Reset("")
	// Replace the live prompt with immutable input before starting the worker.
	rs := s.rows.Peek()
	if len(rs) > 0 && rs[len(rs)-1].kind == "prompt" {
		s.rows.Set(rs[: len(rs)-1 : len(rs)-1])
	}
	if s.ai.Peek() {
		s.append("question", "user", text)
		s.activeHumanExec = nil
	} else {
		s.number++
		r := &row{
			id:        s.number,
			kind:      "input",
			caption:   "user",
			text:      code,
			eventID:   fmt.Sprintf("exec:%d", s.number),
			status:    traceStatusRunning,
			startedAt: time.Now(),
		}
		s.activeHumanExec = r
		s.rows.Set(append(s.rows.Peek(), r))
	}
	s.append("busy", "", "")
	ctx, cancel := context.WithCancel(context.Background())
	e := &execution{cancel: cancel, done: make(chan struct{}), stopping: ui.NewSignal(false), escalate: make(chan struct{}, 1)}
	s.run.Set(e)
	if s.list != nil && s.list.Valid() {
		s.list.ScrollToEnd()
	}
	post := a.c.Post
	previous := s.snapshot.Peek()
	go func() {
		defer close(e.done)
		var target atomic.Pointer[mode.Session]
		var resolved atomic.Bool
		var interrupts sync.WaitGroup
		interrupts.Add(1)
		finished := make(chan struct{})
		go func() {
			defer interrupts.Done()
			select {
			case <-finished:
				return
			case <-ctx.Done():
			}
			timer := time.NewTimer(mode.DefaultInterruptGrace)
			defer timer.Stop()
			select {
			case <-finished:
				return
			case <-timer.C:
			case <-e.escalate:
			}
			if original := target.Load(); original != nil && resolved.CompareAndSwap(false, true) {
				_ = original.Close()
			}
		}()
		emit := func(ev console.WindowEvent) error {
			if a.closed.Load() {
				return context.Canceled
			}
			if ev.Type == console.EventInput && ev.FloorDepth == 0 {
				// Freeze the actual session before executing any user code.
				// A late escalation can only close this VM, never its replacement.
				target.Store(s.win.Session())
				identity, ok := s.win.LiveVM()
				redact := s.win.DisplayRedactor()
				post(func() {
					if a.closed.Load() || s.run.Peek() != e || !ok {
						return
					}
					s.redact = redact
					if identity.Generation != s.generation.Peek() {
						s.noteRebuild(identity.Generation)
					}
					s.live.Set(true)
				})
				return nil
			}
			if ev.Type == console.EventThinkingDelta {
				return nil
			}
			post(func() {
				if !a.closed.Load() && s.run.Peek() == e {
					s.consume(ev)
				}
			})
			return nil
		}
		out, err := s.backend.Submit(ctx, console.SubmitRequest{Code: code, Classification: cls}, emit)
		resolved.Store(true)
		close(finished)
		interrupts.Wait()
		var captured *snapshot
		if !out.SessionClosed && !out.ResetPending && !out.Exit && !a.closed.Load() {
			// A comment that never entered the VM must not wait for a
			// background callback, or revive a previous VM's references.
			if cls.Kind == console.InputCommentOnly && out.Execution.SessionID == "" {
				if previous != nil && previous.Current(s.win) {
					captured = previous
				}
			} else if ctx.Err() == nil {
				captured = takeSnapshot(ctx, s.win)
			} else if _, alive := s.win.LiveVM(); alive && !a.closed.Load() {
				// A soft interruption can leave a live, partially changed VM.
				// Capture it under a fresh bounded deadline, never reuse old data.
				captured = takeSnapshot(context.WithoutCancel(ctx), s.win)
			}
		}
		if !out.Exit {
			if _, ok := s.win.LiveVM(); !ok {
				out.SessionClosed = true
			}
		}
		cancel()
		if a.closed.Load() {
			return
		}
		post(func() {
			if a.closed.Load() || s.run.Peek() != e {
				return
			}
			if captured != nil && !captured.Current(s.win) {
				captured = nil
				if id, ok := s.win.LiveVM(); ok {
					out.SessionID, out.VMGeneration = id.SessionID, id.Generation
				} else {
					out.SessionClosed = true
				}
			}
			if out.SessionClosed || out.Exit || out.ResetPending {
				captured = nil
			}
			s.snapshot.Set(captured)
			s.finish(out, err)
			if !out.Exit {
				a.flushPendingFollowups(s)
			}
		})
	}()
}

func (s *sheet) stop() {
	if e := s.run.Peek(); e != nil {
		if !e.stopping.Peek() {
			e.stopping.Set(true)
			e.cancel()
			return
		}
		select {
		case e.escalate <- struct{}{}:
		default:
		}
	}
}

func (s *sheet) finish(out console.SubmitOutcome, err error) {
	stopping := s.run.Peek().stopping.Peek()
	if out.SessionClosed || out.ResetPending || out.Exit {
		s.live.Set(false)
	}
	s.run.Set(nil)
	s.waiting.Set(nil)
	s.endStream()
	if !out.Exit {
		s.refreshStatus()
	}
	rs := s.rows.Peek()
	if len(rs) > 0 && rs[len(rs)-1].kind == "busy" {
		s.rows.Set(rs[: len(rs)-1 : len(rs)-1])
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		s.append("error", "错误", err.Error())
	}
	// Finalize any still-running execution step metadata without mutating history.
	finalStatus := traceStatusDone
	if stopping || errors.Is(err, context.Canceled) {
		finalStatus = traceStatusCanceled
	} else if err != nil {
		finalStatus = traceStatusFailed
	}
	now := time.Now()
	for id, st := range s.activeExecs {
		if st.status == traceStatusRunning {
			st.status = finalStatus
			if st.duration == 0 && !st.startedAt.IsZero() {
				st.duration = max(time.Since(st.startedAt), time.Millisecond)
			}
		}
		delete(s.activeExecs, id)
	}
	if st := s.activeHumanExec; st != nil {
		if st.status == traceStatusRunning {
			st.status = finalStatus
			if st.duration == 0 && !st.startedAt.IsZero() {
				st.duration = max(now.Sub(st.startedAt), time.Millisecond)
			}
		}
		s.activeHumanExec = nil
	}
	if s.traceRev != nil {
		s.traceRev.Update(func(n int) int { return n + 1 })
	}
	switch {
	case out.Exit:
		s.ended.Set(true)
		s.append("note", "结束", "窗口已关闭")
		// Events posted by the worker were consumed before finish. Shutdown
		// can also join this idempotent release without a round trip to UI.
		go s.release()
	case out.SessionClosed:
		s.append("note", "中断", "执行环境已关闭，下一次提交会创建新环境。")
	case out.ResetPending:
		s.append("note", "重置", "宿主已安排重置，请勿继续引用旧结果。")
	case out.VMGeneration > s.generation.Peek():
		s.append("note", "重置", "已切换到新的执行环境。")
	case stopping:
		s.append("note", "停止", "已请求停止，部分操作可能已经生效。")
	}
	if out.VMGeneration > 0 {
		s.generation.Set(out.VMGeneration)
	}
	if !out.Exit {
		s.append("prompt", "", "")
	}
}

func (r *row) expired(p *sheet) bool {
	return r.generation != 0 && (!p.live.Get() || p.generation.Get() != r.generation)
}

func (r *row) display(p *sheet) string {
	if r.closedText != "" && p.ended.Get() {
		return r.closedText
	}
	if r.archived != "" {
		if r.expired(p) {
			return r.archived
		}
		view := p.snapshot.Get()
		if view == nil || !slices.ContainsFunc(view.Results, func(ref window.ResultReference) bool { return ref.Turn == r.turn && ref.Name == r.caption }) {
			return r.archived
		}
	}
	return r.text
}

func (s *sheet) noteRebuild(generation int) {
	s.generation.Set(generation)
	rs := s.rows.Peek()
	if len(rs) == 0 {
		return
	}
	s.number++
	i := len(rs) - 1
	if i > 0 && rs[i].kind == "busy" {
		i--
	}
	note := &row{id: s.number, kind: "note", caption: "重建", text: "已创建新的执行环境。"}
	next := append(rs[:i:i], note)
	s.rows.Set(append(next, rs[i:]...))
}

func (s *sheet) refreshStatus() {
	if s.ended.Peek() {
		return
	}
	if view := s.snapshot.Peek(); view != nil && s.run.Peek() == nil && !view.Current(s.win) {
		s.snapshot.Set(nil)
		id, ok := s.win.LiveVM()
		s.live.Set(ok)
		if ok {
			s.generation.Set(id.Generation)
		}
	}
	if dir := s.win.WorkDir(); dir != "" {
		s.cwd.Set(dir)
	}
	if d := s.win.Doro(); d != nil {
		model := d.Status().Model
		if model != s.model.Peek() {
			s.model.Set(model)
			s.modelRevision.Update(func(n int) int { return n + 1 })
		}
	}
}

func (s *sheet) endStream() {
	if s.stream != nil {
		s.stream.done.Set(true)
		s.stream = nil
	}
}

// Apply the originating VM's policy after formatting, before retaining
// any presentation string for the transcript, inspector or clipboard.
func (s *sheet) resultText(text string) string {
	text = strings.ReplaceAll(console.StripANSI(text), "\x1b", "\\x1b")
	if s.redact != nil {
		return s.redact(text)
	}
	return text
}

func (s *sheet) consume(ev console.WindowEvent) {
	if ev.Type == console.EventTextDelta && ev.Text != "" {
		if s.stream == nil {
			s.number++
			s.stream = &row{id: s.number, kind: "markdown", caption: "doro", filter: s.redact, live: ui.NewSignal(""), done: ui.NewSignal(false)}
			s.beforeBusy(s.stream)
		}
		s.stream.live.Set(s.stream.live.Peek() + ev.Text)
		return
	}
	renderer := s.win.Renderer()
	write := func(kind, label, text string) *row {
		if text == "" {
			return nil
		}
		s.endStream()
		s.number++
		if kind != "tool" && kind != "reply" {
			text = console.StripANSI(text)
		}
		r := &row{id: s.number, kind: kind, caption: label, text: text}
		s.beforeBusy(r)
		return r
	}
	switch ev.Type {
	case console.EventToolCallStart:
		r := write("tool", "doro", ev.Code)
		if r != nil {
			r.startedAt = ev.Timestamp
			if r.startedAt.IsZero() {
				r.startedAt = time.Now()
			}
			r.status = traceStatusRunning
			r.eventID = fmt.Sprintf("exec:%d", r.id)
			if ev.ToolCall != nil && ev.ToolCall.CallID != "" {
				r.callID = ev.ToolCall.CallID
				r.eventID = "call:" + ev.ToolCall.CallID
				if s.activeExecs == nil {
					s.activeExecs = map[string]*row{}
				}
				s.activeExecs[r.callID] = r
			}
		}
	case console.EventInput:
		if ev.FloorDepth > 0 {
			r := write("reply", "user", ev.Code)
			if r != nil && s.activeHumanExec != nil && len(s.activeExecs) == 0 {
				r.parentEventID = s.activeHumanExec.eventID
			}
		}
	case console.EventStreamRetry:
		if ev.StreamRetry != nil && ev.StreamRetry.HadPartialOutput {
			write("note", "重试", "上一段输出未完成，正在重试。")
		}
	case console.EventTurnEnd:
		if end := ev.TurnEnd; end != nil {
			s.lastEnd = end
			s.answerDisplayed = end.FinalText != "" && end.StopReason == agent.StopCompleted && end.Error == ""
			if s.stream != nil && s.answerDisplayed && s.stream.live.Peek() != end.FinalText {
				s.stream.live.Set(end.FinalText)
			}
			if s.stream == nil && end.FinalText != "" {
				if hasDeepFence(end.FinalText) {
					s.number++
					s.beforeBusy(&row{id: s.number, kind: "markdown", caption: "doro", filter: s.redact, live: ui.NewSignal(end.FinalText), done: ui.NewSignal(true)})
				} else {
					write("reply", "doro", end.FinalText)
				}
			}
			s.endStream()
			if end.Error != "" {
				write("error", "错误", end.Error)
			}
			write("note", "提示", end.Notice)
		}
	case console.EventAskPrompt:
		if ev.AskPrompt != nil {
			r := write("note", "追问", ev.AskPrompt.Question)
			if r != nil && s.activeHumanExec != nil && len(s.activeExecs) == 0 {
				r.parentEventID = s.activeHumanExec.eventID
			}
		}
	case console.EventPermissionReply:
		if ev.PermissionReply != nil && ev.PermissionReply.Decision == agent.PermissionDeny {
			r := write("note", "授权", "已拒绝这次执行。")
			if r != nil && ev.PermissionReply.CallID != "" {
				r.callID = ev.PermissionReply.CallID
				if st := s.activeExecs[r.callID]; st != nil {
					st.status = traceStatusCanceled
					delete(s.activeExecs, r.callID)
				}
			}
		}
	case console.EventToolCallResult:
		t := ev.ToolResult
		if t == nil {
			return
		}
		var owner *row
		callID := t.CallID
		parentEventID := ""
		if callID != "" && s.activeExecs != nil {
			owner = s.activeExecs[callID]
			delete(s.activeExecs, callID)
		} else if ev.FloorDepth == 0 && ev.Actor == "user" && s.activeHumanExec != nil {
			owner = s.activeHumanExec
			parentEventID = owner.eventID
		}
		dur := ev.Duration
		if dur <= 0 && owner != nil && !owner.startedAt.IsZero() {
			if !ev.Timestamp.IsZero() && ev.Timestamp.After(owner.startedAt) {
				dur = ev.Timestamp.Sub(owner.startedAt)
			} else {
				dur = time.Since(owner.startedAt)
			}
		}
		if owner != nil {
			if dur > 0 {
				owner.duration = dur
			}
			if t.IsError || t.Error != nil {
				owner.status = traceStatusFailed
			} else if owner.status == traceStatusRunning {
				owner.status = traceStatusDone
			}
			if ev.TurnIndex > 0 {
				owner.turnLabel = fmt.Sprintf("_%d", ev.TurnIndex)
			}
			if ev.ShowIndex > 0 {
				owner.turn = int64(ev.ShowIndex)
			}
		}
		attachMeta := func(r *row) *row {
			if r == nil {
				return nil
			}
			r.callID = callID
			r.parentEventID = parentEventID
			r.duration = dur
			return r
		}
		attachMeta(write("log", "日志", renderer.RenderLogs(0, t.Logs, t.LogsTruncated, t.LogsDropped, false)))
		duplicate := s.comment && s.answerDisplayed && ev.FloorDepth == 0 && ev.Actor == "user" && s.lastEnd != nil && !t.IsError && t.Error == nil
		if t.HasResult && !duplicate {
			label := "结果"
			if ev.TurnIndex > 0 {
				label = fmt.Sprintf("_%d", ev.TurnIndex)
			}
			opts := console.ResultRenderOptions{IsUndefined: t.IsUndefined, IsNull: t.IsNull, TurnIndex: ev.TurnIndex, ShowIndex: ev.ShowIndex, Preview: t.Preview, Truncated: t.Truncated}
			text, hidden := renderer.RenderResult(t.Result, opts)
			r := attachMeta(write("result", label, s.resultText(text)))
			if r != nil && !t.Preview && !t.Truncated && !t.IsError && t.Error == nil {
				r.card = s.resultCard(t.Result)
			}
			if r != nil && (ev.TurnIndex > 0 || ev.ShowIndex > 0) {
				r.turn = int64(ev.ShowIndex)
				if ev.TurnIndex > 0 {
					r.generation = s.generation.Peek()
				}
				if hidden > 0 {
					if ev.TurnIndex > 0 {
						opts.TurnIndex = 0
						archived, _ := renderer.RenderResult(t.Result, opts)
						r.archived = s.resultText(archived)
					}
					opts.ShowIndex = 0
					closed, _ := renderer.RenderResult(t.Result, opts)
					r.closedText = s.resultText(closed)
				}
			}
		}
		if e := t.Error; e != nil {
			attachMeta(write("error", "错误", renderer.RenderError(console.ErrorInfo{Message: e.Message, Status: e.Status, Source: ev.SourceCode, Filename: e.Filename, Line: e.Line, Column: e.Column, Stack: e.Stack}, 0)))
		}
		attachMeta(write("note", "提示", t.DisplayNotice()))
	case console.EventBackgroundLogs:
		if l := ev.BackgroundLogs; l != nil {
			// Detached background logs carry no causal CallID and must never be
			// folded into an unrelated execution step.
			if r := write("log", "后台", renderer.RenderLogs(0, l.Entries, l.Truncated, l.Dropped, true)); r != nil {
				r.detached = true
			}
		}
	case console.EventSystemNotice:
		write("note", "提示", strings.TrimSpace(ev.Notice))
	}
}
func (s *sheet) beforeBusy(r *row) {
	rows := s.rows.Peek()
	if len(rows) > 0 && rows[len(rows)-1].kind == "busy" {
		tail := rows[len(rows)-1]
		s.rows.Set(append(rows[:len(rows)-1:len(rows)-1], r, tail))
	} else {
		s.rows.Set(append(rows, r))
	}
}

// beforeTail keeps trailing active rows (busy indicator or active prompt) at
// the end when asynchronous show_view or settled form rows arrive.
func (s *sheet) beforeTail(r *row) {
	rows := s.rows.Peek()
	if len(rows) > 0 && (rows[len(rows)-1].kind == "busy" || rows[len(rows)-1].kind == "prompt") {
		tail := rows[len(rows)-1]
		s.rows.Set(append(rows[:len(rows)-1:len(rows)-1], r, tail))
	} else {
		s.rows.Set(append(rows, r))
	}
}
