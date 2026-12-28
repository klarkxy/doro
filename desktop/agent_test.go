package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/cli"
	"github.com/klarkxy/doro/internal/llm"
)

const fixtureCall = `const answer = baseline + Number(await user.ask("delta")); answer`

func mockAgent() llm.Client {
	return llm.NewMockClient(
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			args, _ := json.Marshal(map[string]any{"code": fixtureCall})
			call := llm.ToolCall{ID: "ask-one", Name: agent.DefaultToolName, Arguments: args}
			_ = emit(llm.Event{Type: llm.EventThinkingDelta, Thinking: "internal-only"})
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "我来计算。"})
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "**计算结果** "})
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "42"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "**计算结果** 42", StopReason: llm.StopReasonEndTurn}, nil
		},
	)
}

func testAgentWorkspace(dir, home, model string, client llm.Client) (*workspace, error) {
	cfg := filepath.Join(home, "test.json")
	data, err := json.Marshal(map[string]any{"protocol": "openai", "model": model, "base_url": "http://127.0.0.1:3425/v1", "models": []string{model, "mock-alt"}})
	if err != nil {
		return nil, err
	}
	if err = os.WriteFile(cfg, data, 0600); err != nil {
		return nil, err
	}
	open := configured(func(app *cli.App) {
		app.LLMClient = client
		app.Getenv = func(k string) string {
			switch k {
			case "DORO_API_KEY":
				return "magpie-doro"
			case "APPDATA", "HOME", "USERPROFILE", "XDG_CONFIG_HOME":
				return home
			}
			return ""
		}
	}, "--config", cfg, "--workdir", dir, "--max-steps", "4", "--max-duration", "90s", "--max-tool-calls", "2", "--confine-workdir")
	return workspaceWith(dir, "", open)
}

func agentFixture(t *testing.T, model string, client llm.Client) (*workspace, *ui.Tester) {
	t.Helper()
	a, err := testAgentWorkspace(t.TempDir(), t.TempDir(), model, client)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	p := a.active()
	if p.win.Doro() == nil || p.model.Peek() != model {
		t.Fatal("agent config did not open")
	}
	tt := ui.NewTester(a.view, 1150, 810)
	t.Cleanup(tt.Close)
	tt.Advance(time.Second)
	return a, tt
}

func switchMode(t *testing.T, tt *ui.Tester, p *sheet, ai bool) {
	t.Helper()
	tt.Key(ui.Cmd, ui.KeySlash)
	tt.Frame()
	if p.ai.Peek() != ai {
		t.Fatal("mode switch failed")
	}
}

func awaitUI(t *testing.T, tt *ui.Tester, p *sheet, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(100 * time.Second)
	for !condition() && p.run.Peek() != nil && time.Now().Before(deadline) {
		tt.Frame()
		time.Sleep(10 * time.Millisecond)
	}
	tt.Frame()
	if !condition() {
		t.Fatalf("unexpected window state: %.1400s", strings.Join(tt.Texts(), " "))
	}
}

const liveQuestion = "只调用一次 run_code，不要传 inputs。必须逐字执行以下一行代码（含英文标点），不要添加任何内容。拿到结果后用中文回复计算结果。代码如下\n" + fixtureCall

func runAgentFlow(t *testing.T, model string, client llm.Client) {
	a, tt := agentFixture(t, model, client)
	p := a.active()
	switchMode(t, tt, p, false)
	runLine(t, tt, p, "const baseline = 30")
	switchMode(t, tt, p, true)
	question := liveQuestion
	if client != nil {
		question = "请使用窗口变量 baseline 和我的补充回答计算结果。"
	}
	tt.Type(question)
	tt.Key(ui.Cmd, ui.KeyEnter)
	awaitUI(t, tt, p, func() bool { return p.waiting.Peek() != nil })
	q := p.waiting.Peek()
	if q.confirm == nil || strings.TrimSpace(q.confirm.Code) != fixtureCall || len(q.confirm.Inputs) != 0 {
		t.Fatalf("unexpected tool request %q", q.detail)
	}
	capture(t, tt, "approval")
	if err := tt.Click("仅允许这次"); err != nil {
		t.Fatal(err)
	}
	awaitUI(t, tt, p, func() bool { return p.waiting.Peek() != nil && p.waiting.Peek().question != nil })
	if got := p.waiting.Peek().question.Request.Question; got != "delta" {
		t.Fatal(got)
	}
	capture(t, tt, "ask")
	tt.Type("12")
	tt.Key(ui.Cmd, ui.KeyEnter)
	awaitUI(t, tt, p, func() bool { return p.run.Peek() == nil })
	tt.Advance(600 * time.Millisecond)
	capture(t, tt, "completion")
	if tt.HasText("internal-only") {
		t.Fatal("private reasoning rendered")
	}
	var reply string
	for _, r := range p.rows.Peek() {
		if r.live != nil {
			reply += r.live.Peek()
		}
	}
	if !strings.Contains(reply, "42") {
		t.Fatalf("missing streamed reply %q, %.1000s", reply, strings.Join(tt.Texts(), " "))
	}
	switchMode(t, tt, p, false)
	runLine(t, tt, p, "answer + 1")
	if !tt.HasText("43") {
		t.Fatalf("agent binding missing: %.1000s", strings.Join(tt.Texts(), " "))
	}
	capture(t, tt, "agent-window")
	t.Logf("model %s; approved fixed JS, answered delta, received %q, JS returned 43", model, reply)
}

func TestAgentWindow(t *testing.T) { runAgentFlow(t, "mock", mockAgent()) }

func TestAgentDeny(t *testing.T) {
	a, tt := agentFixture(t, "mock", mockAgent())
	p := a.active()
	tt.Type("test")
	tt.Key(0, ui.KeyEnter)
	awaitUI(t, tt, p, func() bool { return p.waiting.Peek() != nil })
	old := p.waiting.Peek()
	if err := tt.Click("拒绝"); err != nil {
		t.Fatal(err)
	}
	old.decide(true)
	waitIdle(t, tt, p)
	switchMode(t, tt, p, false)
	runLine(t, tt, p, "typeof answer")
	if !tt.HasText("undefined") {
		t.Fatal(tt.Texts())
	}
}

func TestDraftToggle(t *testing.T) {
	a, tt := agentFixture(t, "mock", mockAgent())
	p := a.active()
	tt.Type("Hello")
	switchMode(t, tt, p, false)
	tt.Type("value")
	switchMode(t, tt, p, true)
	if p.draft.String() != "Hello" {
		t.Fatal("lost AI draft")
	}
	switchMode(t, tt, p, false)
	if p.draft.String() != "value" {
		t.Fatal("lost JS draft")
	}
	if err := p.selectModel("forbidden"); err == nil {
		t.Fatal("accepted unknown model")
	}
	if err := p.selectModel("mock-alt"); err != nil || p.model.Peek() != "mock-alt" {
		t.Fatal("model switch", err)
	}
	tt.Frame()
	if err := tt.Click("选择模型"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	if !tt.HasText("mock-alt") {
		t.Fatal(fmt.Sprint(tt.Texts()))
	}
	capture(t, tt, "models")
}

// This opt-in end-to-end exercise only approves one exact synthetic program.
// No real credentials, existing project files or saved conversations are used.
func TestLocalMagpie(t *testing.T) {
	model := os.Getenv("DORO_GUI_TEST_MAGPIE_MODEL")
	if model == "" {
		t.Skip("set DORO_GUI_TEST_MAGPIE_MODEL to opt into a real Magpie request")
	}
	runAgentFlow(t, model, nil)
}

func TestPromptApprovalLifecycle(t *testing.T) {
	a, tt := agentFixture(t, "mock", mockAgent())
	p := a.active()
	tt.Type("ask")
	tt.Key(0, ui.KeyEnter)
	awaitUI(t, tt, p, func() bool { return p.waiting.Peek() != nil })
	confirm := p.waiting.Peek()
	if confirm.confirm == nil || confirm.answer("yes", false) {
		t.Fatal("a text reply could authorize code")
	}
	if p.selectModel("mock-alt") == nil || p.setEffort(llm.EffortHigh) == nil {
		t.Fatal("changed model while active")
	}
	p.stop()
	waitIdle(t, tt, p)
	confirm.decide(true)
	if p.waiting.Peek() != nil {
		t.Fatal("stale approval")
	}
	switchMode(t, tt, p, false)
	runLine(t, tt, p, "typeof answer")
	if !tt.HasText("undefined") {
		t.Fatal("unapproved JS ran")
	}
}

func TestNoModelAndBrokenConfig(t *testing.T) {
	for _, broken := range []bool{false, true} {
		dir, home := t.TempDir(), t.TempDir()
		var args []string
		if broken {
			path := filepath.Join(home, "config.json")
			if err := os.WriteFile(path, []byte(`{"api_key":"never-print",broken}`), 0600); err != nil {
				t.Fatal(err)
			}
			args = []string{"--config", path}
		}
		a, err := workspaceWith(dir, "", configured(func(app *cli.App) {
			app.Getenv = func(key string) string {
				switch key {
				case "HOME", "APPDATA", "USERPROFILE", "XDG_CONFIG_HOME":
					return home
				}
				return ""
			}
		}, args...))
		if err != nil {
			t.Fatal(err)
		}
		p := a.active()
		if p.win.Doro() != nil || p.ai.Peek() {
			t.Fatal("expected JS only")
		}
		tt := ui.NewTester(a.view, 960, 640)
		tt.Advance(time.Second)
		if tt.HasText("never-print") || broken != tt.HasText("无法加载") {
			t.Fatalf("config message mismatch %q", tt.Texts())
		}
		runLine(t, tt, p, "21 * 2")
		if !tt.HasText("42") {
			t.Fatal(tt.Texts())
		}
		a.close()
		tt.Close()
	}
}
