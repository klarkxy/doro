package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/window"
	"github.com/klarkxy/doro/mode"
)

// The signal graph belongs to the UI thread. Workers deliver immutable messages
// to that thread, always addressed to the sheet that started the evaluation.
type workspace struct {
	dir, path                   string
	c                           *ui.Context
	panels                      *ui.Signal[[]*panel]
	panel                       *ui.Signal[*panel]
	current                     *ui.Signal[string]
	sheets                      *ui.Signal[[]*sheet]
	left, right                 *ui.Signal[bool]
	leftWidth, rightWidth, zoom *ui.Signal[float32]
	font                        *ui.Signal[int]
	drawer, inspector           *ui.Signal[bool]
	errorText                   *ui.Signal[string]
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
	l := loadLayout(path)
	a := &workspace{dir: dir, path: path,
		panels: ui.NewSignalFunc([]*panel{}, nil), panel: ui.NewSignal[*panel](nil),
		sheets: ui.NewSignalFunc([]*sheet{}, nil), current: ui.NewSignal(""),
		left: ui.NewSignal(l.Left), right: ui.NewSignal(l.Right),
		leftWidth: ui.NewSignal(l.LeftWidth), rightWidth: ui.NewSignal(l.RightWidth),
		font: ui.NewSignal(l.Font), zoom: ui.NewSignal(l.Zoom),
		drawer: ui.NewSignal(false), inspector: ui.NewSignal(false), errorText: ui.NewSignal(""),
	}
	if err := a.addSheet(); err != nil {
		return nil, err
	}
	return a, nil
}

type row struct {
	id                  int
	kind, caption, text string
	generation          int
	archived            string
	closedText          string
}

type sheet struct {
	id         string
	title      *ui.Signal[string]
	win        *window.Window
	list       *ui.ListElement[*row, int]
	rows       *ui.Signal[[]*row]
	draft      *editor.Buffer
	field      ui.Element
	history    []string
	pos        int
	saved      string
	run        *ui.Signal[*execution]
	number     int
	editors    map[*editor.Buffer]*editor.State
	live       *ui.Signal[bool]
	generation *ui.Signal[int]
	ended      *ui.Signal[bool]
}

type execution struct {
	cancel   context.CancelFunc
	done     chan struct{}
	stopping *ui.Signal[bool]
	escalate chan struct{}
}

func (a *workspace) addSheet() error {
	w, err := window.New(window.Config{WorkDir: a.dir})
	if err != nil {
		return err
	}
	a.next++
	name := fmt.Sprintf("窗口 %d", a.next)
	s := &sheet{id: fmt.Sprint(a.next), title: ui.NewSignal(name), win: w,
		editors: make(map[*editor.Buffer]*editor.State), live: ui.NewSignal(true), rows: ui.NewSignalFunc([]*row{}, nil), draft: editor.NewBuffer(""),
		run: ui.NewSignal[*execution](nil), generation: ui.NewSignal(1), ended: ui.NewSignal(false),
	}
	s.win.Renderer().LockColorOff()
	s.draft.SetLanguage(editor.LanguageFor("prompt.js"))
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
		_ = s.win.Close()
	}
	if a.path != "" {
		if err := saveLayout(a.path, layout{a.left.Peek(), a.right.Peek(), a.leftWidth.Peek(), a.rightWidth.Peek(), a.zoom.Peek(), a.font.Peek()}); err != nil {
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
	code, cls := console.PrepareInput(s.draft.String(), false)
	if cls.Kind == console.InputEmpty {
		return
	}
	s.history = append(s.history, code)
	s.pos = len(s.history)
	s.saved = ""
	s.draft.Reset("")
	// Replace the live prompt with immutable input before starting the worker.
	rs := s.rows.Peek()
	s.rows.Set(rs[: len(rs)-1 : len(rs)-1])
	s.append("input", "user", code)
	s.append("busy", "", "")
	ctx, cancel := context.WithCancel(context.Background())
	e := &execution{cancel: cancel, done: make(chan struct{}), stopping: ui.NewSignal(false), escalate: make(chan struct{}, 1)}
	s.run.Set(e)
	if s.list != nil && s.list.Valid() {
		s.list.ScrollToEnd()
	}
	post := a.c.Post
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
				post(func() {
					if a.closed.Load() || s.run.Peek() != e || !ok {
						return
					}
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
		out, err := s.win.Submit(ctx, console.SubmitRequest{Code: code, Classification: cls}, emit)
		resolved.Store(true)
		close(finished)
		interrupts.Wait()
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
			s.finish(out, err)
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
	rs := s.rows.Peek()
	if len(rs) > 0 && rs[len(rs)-1].kind == "busy" {
		s.rows.Set(rs[: len(rs)-1 : len(rs)-1])
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		s.append("error", "错误", err.Error())
	}
	switch {
	case out.Exit:
		s.ended.Set(true)
		s.append("note", "结束", "窗口已关闭")
	case out.SessionClosed:
		s.append("note", "中断", "执行环境已关闭，下一次提交会创建新环境。")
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
	if r.expired(p) && r.archived != "" {
		return r.archived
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

func (s *sheet) consume(ev console.WindowEvent) {
	renderer := s.win.Renderer()
	write := func(kind, label, text string) {
		if text == "" {
			return
		}
		rs := s.rows.Peek()
		if len(rs) > 0 && rs[len(rs)-1].kind == "busy" {
			s.rows.Set(rs[: len(rs)-1 : len(rs)-1])
		}
		s.append(kind, label, console.StripANSI(text))
	}
	switch ev.Type {
	case console.EventToolCallResult:
		t := ev.ToolResult
		if t == nil {
			return
		}
		write("log", "日志", renderer.RenderLogs(0, t.Logs, t.LogsTruncated, t.LogsDropped, false))
		if t.HasResult {
			label := "结果"
			if ev.TurnIndex > 0 {
				label = fmt.Sprintf("_%d", ev.TurnIndex)
			}
			opts := console.ResultRenderOptions{IsUndefined: t.IsUndefined, IsNull: t.IsNull, TurnIndex: ev.TurnIndex, ShowIndex: ev.ShowIndex, Preview: t.Preview, Truncated: t.Truncated}
			text, hidden := renderer.RenderResult(t.Result, opts)
			write("result", label, text)
			if ev.TurnIndex > 0 && text != "" {
				r := s.rows.Peek()[len(s.rows.Peek())-1]
				r.generation = s.generation.Peek()
				if hidden > 0 {
					opts.TurnIndex = 0
					archived, _ := renderer.RenderResult(t.Result, opts)
					r.archived = console.StripANSI(archived)
					opts.ShowIndex = 0
					closed, _ := renderer.RenderResult(t.Result, opts)
					r.closedText = console.StripANSI(closed)
				}
			}
		}
		if e := t.Error; e != nil {
			write("error", "错误", renderer.RenderError(console.ErrorInfo{Message: e.Message, Status: e.Status, Source: ev.SourceCode, Filename: e.Filename, Line: e.Line, Column: e.Column, Stack: e.Stack}, 0))
		}
		write("note", "提示", t.DisplayNotice())
	case console.EventBackgroundLogs:
		if l := ev.BackgroundLogs; l != nil {
			write("log", "后台", renderer.RenderLogs(0, l.Entries, l.Truncated, l.Dropped, true))
		}
	case console.EventSystemNotice:
		write("note", "提示", strings.TrimSpace(ev.Notice))
	}
}
