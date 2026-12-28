package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"

	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/cli"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/window"
)

type openWindow func(*workspace, *sheet) error

func standalone(a *workspace, p *sheet) error {
	w, err := window.New(window.Config{WorkDir: a.dir})
	if err != nil {
		return err
	}
	p.win = w
	p.backend = w
	p.release = sync.OnceFunc(func() { _ = w.Close() })
	return nil
}

// A separate CLI host per sheet shares the same configuration validation,
// bootstrap, path guards, model policy, tool timeout and VM reset machinery
// as the terminal client. The desktop owns prompts and interrupt delivery.
func configured(setup func(*cli.App), args ...string) openWindow {
	return func(a *workspace, p *sheet) error {
		app := cli.NewApp("", strings.NewReader(""), io.Discard, io.Discard)
		app.WorkDir = a.dir
		app.AgentInterrupt = make(chan struct{})
		if setup != nil {
			setup(app)
		}
		start := make(chan struct{})
		release := make(chan struct{})
		done := make(chan struct{})
		ask := make(chan *window.Prompt)
		app.PermissionDecider = agent.PermissionDeciderFunc(func(ctx context.Context, req agent.PermissionRequest) (agent.PermissionReply, error) {
			return a.permission(ctx, p, req)
		})
		app.Frontend = &cli.WindowFrontend{
			Ask: window.PromptAsker(ask),
			Run: func(_ context.Context, w *window.Window, backend console.WindowBackend) error {
				p.win, p.backend = w, backend
				p.project = w.WorkDir()
				close(start)
				for {
					select {
					case <-release:
						return nil
					case req := <-ask:
						a.ask(p, req)
					}
				}
			},
		}
		go func() {
			defer close(done)
			app.Run(append([]string{"--no-setup", "--confirm", "--append-system-prompt", viewPrompt}, args...))
		}()
		select {
		case <-done:
			// A configuration error must not leave a half-mounted workspace
			// or echo the offending value (which may be a credential).
			if cli.DetectNesting(app.Getenv).Nested {
				p.append("note", "嵌套", "在 doro 子进程中已停用嵌套 Agent。当前只运行本地 JS。")
			} else {
				p.append("note", "配置", "无法加载 doro 配置。当前只运行本地 JS，未挂载外部模块。可用 doro doctor 检查配置。")
			}
			return standalone(a, p)
		case <-start:
			p.release = sync.OnceFunc(func() { close(release); <-done })
			if d := p.win.Doro(); d != nil {
				p.model.Set(d.Status().Model)
				p.ai.Set(true)
			}
			return nil
		}
	}
}

type interaction struct {
	reply    *ui.Signal[string]
	asJS     *ui.Signal[bool]
	question *window.Prompt
	confirm  *agent.PermissionRequest
	detail   string
	inputs   string
	field    ui.Element
	done     <-chan struct{}
	decision chan bool
	once     sync.Once
}

func (a *workspace) present(p *sheet, v *interaction) {
	if a.closed.Load() {
		return
	}
	a.c.Post(func() {
		if a.closed.Load() || p.run.Peek() == nil {
			return
		}
		select {
		case <-v.done:
			return
		default:
		}
		if v.question != nil {
			p.consume(console.WindowEvent{Type: console.EventAskPrompt, AskPrompt: &console.AskPromptEvent{Question: v.question.Request.Question}})
		}
		p.waiting.Set(v)
		if p.list != nil && p.list.AtEnd() {
			p.list.ScrollToEnd()
		}
	})
}

func (a *workspace) dismiss(p *sheet, v *interaction) {
	if a.closed.Load() {
		return
	}
	a.c.Post(func() {
		if !a.closed.Load() && p.waiting.Peek() == v {
			p.waiting.Set(nil)
		}
	})
}
func (a *workspace) ask(p *sheet, q *window.Prompt) {
	v := &interaction{question: q, done: q.Done()}
	a.present(p, v)
	go func() { <-v.done; a.dismiss(p, v) }()
}

func (a *workspace) permission(ctx context.Context, p *sheet, req agent.PermissionRequest) (agent.PermissionReply, error) {
	deny := agent.PermissionReply{Decision: agent.PermissionDeny, Reason: "declined"}
	if a.closed.Load() {
		return deny, context.Canceled
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	v := &interaction{confirm: &req, decision: make(chan bool, 1), done: ctx.Done(), detail: req.Code}
	if len(req.Inputs) > 0 {
		data, err := json.MarshalIndent(req.Inputs, "", "  ")
		if err != nil {
			return deny, err
		}
		v.inputs = string(data)
	}
	a.present(p, v)
	defer a.dismiss(p, v)
	select {
	case <-ctx.Done():
		return deny, ctx.Err()
	case allowed := <-v.decision:
		if ctx.Err() != nil {
			return deny, ctx.Err()
		}
		if !allowed {
			return deny, nil
		}
		return agent.PermissionReply{Decision: agent.PermissionAllow, Reason: "approved once"}, nil
	}
}

func (v *interaction) decide(allow bool) {
	if v.confirm == nil {
		return
	}
	v.once.Do(func() {
		select {
		case <-v.done:
		case v.decision <- allow:
		}
	})
}

// Only an explicit user answer resumes a question. The JS/AI prompt mode
// never determines a permission decision.
func (v *interaction) answer(text string, asJS bool) bool {
	if v.question == nil || (!asJS && strings.TrimSpace(text) == "") {
		return false
	}
	code, cls := console.PrepareInput(text, !asJS)
	reply := window.UserAskReply{EvaluateAsJS: true, RawInput: code}
	if cls.Kind == console.InputCommentOnly {
		reply.CommentText = &cls.CommentText
	}
	return v.question.Reply(v.question.Request.Submission, reply)
}

func (p *sheet) selectModel(name string) error {
	if p.run.Peek() != nil || p.ended.Peek() {
		return errors.New("请等当前执行结束后再切换模型")
	}
	d := p.win.Doro()
	if d == nil {
		return window.ErrModelNotConfigured
	}
	if _, err := d.Set(map[string]any{"model": name}); err != nil {
		return errors.New("切换模型失败，请检查模型配置")
	}
	p.model.Set(d.Status().Model)
	p.modelRevision.Update(func(n int) int { return n + 1 })
	return nil
}
func (p *sheet) setEffort(e llm.ReasoningEffort) error {
	if p.run.Peek() != nil || p.ended.Peek() {
		return errors.New("请等当前执行结束后再调整推理强度")
	}
	d := p.win.Doro()
	if d == nil {
		return window.ErrModelNotConfigured
	}
	if err := d.SetReasoningEffort(e); err != nil {
		return errors.New("当前模型不支持这个推理强度")
	}
	p.modelRevision.Update(func(n int) int { return n + 1 })
	return nil
}

func (p *sheet) toggleMode() {
	if p.win.Doro() == nil || p.run.Peek() != nil || p.ended.Peek() {
		return
	}
	if st := p.editors[p.draft]; st != nil && st.Composing() {
		return
	}
	p.saved, p.otherSaved = p.otherSaved, p.saved
	p.pos, p.otherPos = p.otherPos, p.pos
	p.draft, p.alternate = p.alternate, p.draft
	p.history, p.otherHistory = p.otherHistory, p.history
	flip(p.ai)
}
