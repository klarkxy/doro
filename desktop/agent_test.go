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
	"github.com/klarkxy/doro/internal/console"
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
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "4"})
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "2"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "42", StopReason: llm.StopReasonEndTurn}, nil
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

const liveQuestion = "只调用一次 run_code，不要传 inputs。必须逐字执行以下一行代码（含英文标点），不要添加任何内容。拿到结果后仅回复计算结果的十进制整数，不加标点或其他内容。代码如下\n" + fixtureCall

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
	if !verifiedAnswer(p) {
		t.Fatalf("expected successful final integer reply after the approved tool; %.900s", strings.Join(tt.Texts(), " "))
	}
	reply := p.lastEnd.FinalText
	switchMode(t, tt, p, false)
	runLine(t, tt, p, "answer + 1")
	if !tt.HasExactText("43") {
		t.Fatalf("agent binding missing: %.1000s", strings.Join(tt.Texts(), " "))
	}
	capture(t, tt, "agent-window")
	t.Logf("model %s; approved fixed JS, answered delta, received %q, JS returned 43", model, reply)
}

func TestAgentWindow(t *testing.T) { runAgentFlow(t, "mock", mockAgent()) }

func TestAgentDeny(t *testing.T) {
	a, tt := agentFixture(t, "mock", mockAgent())
	p := a.active()
	switchMode(t, tt, p, false)
	runLine(t, tt, p, "const baseline=30")
	switchMode(t, tt, p, true)
	tt.Type("test")
	tt.Key(0, ui.KeyEnter)
	awaitUI(t, tt, p, func() bool { return p.waiting.Peek() != nil })
	old := p.waiting.Peek()
	if err := tt.Click("拒绝"); err != nil {
		t.Fatal(err)
	}
	old.decide(true)
	waitIdle(t, tt, p)
	for _, r := range p.rows.Peek() {
		if r.kind == "result" && r.text == "undefined" {
			continue
		}
		if r.kind == "result" || r.kind == "reply" && r.caption == "user" || r.caption == "追问" {
			t.Fatal("denied call produced effects")
		}
	}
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
	if !tt.HasText("mock-alt") || !tt.HasExactText("mock") {
		t.Fatal(fmt.Sprint(tt.Texts()))
	}
	capture(t, tt, "models")
	tt.Key(0, ui.KeyTab)
	tt.Key(0, ui.KeyEscape)
	tt.Advance(time.Second)
	tt.Type("!")
	if p.draft.String() != "value!" {
		t.Fatalf("picker focus: %q", p.draft.String())
	}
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
	if err := p.selectModel("mock-alt"); err != nil {
		t.Fatalf("queue model while active failed: %v", err)
	}
	if p.win.Doro().Status().Model != "mock" || p.pendingModel.Peek() != "mock-alt" {
		t.Fatalf("mid-run switch replaced active request: active=%q pending=%q", p.win.Doro().Status().Model, p.pendingModel.Peek())
	}
	if p.setEffort(llm.EffortHigh) == nil {
		t.Fatal("accepted unsupported effort while active")
	}
	p.stop()
	waitIdle(t, tt, p)
	if p.win.Doro().Status().Model != "mock-alt" || p.model.Peek() != "mock-alt" || p.pendingModel.Peek() != "" {
		t.Fatalf("queued model did not apply for next turn: status=%q header=%q pending=%q", p.win.Doro().Status().Model, p.model.Peek(), p.pendingModel.Peek())
	}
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
		t.Cleanup(a.close)
		p := a.active()
		if p.win.Doro() != nil || p.ai.Peek() {
			t.Fatal("expected JS only")
		}
		tt := ui.NewTester(a.view, 960, 640)
		t.Cleanup(tt.Close)
		tt.Advance(time.Second)
		if tt.HasText("never-print") || broken != tt.HasText("无法加载") {
			t.Fatalf("config message mismatch %q", tt.Texts())
		}
		runLine(t, tt, p, "21 * 2")
		if !tt.HasText("42") {
			t.Fatal(tt.Texts())
		}
	}
}

func verifiedAnswer(p *sheet) bool {
	end := p.lastEnd
	if end == nil || end.StopReason != agent.StopCompleted || end.Error != "" || strings.TrimSpace(end.FinalText) != "42" {
		return false
	}
	foundTool, foundAnswer := false, false
	for _, r := range p.rows.Peek() {
		if r.kind == "error" {
			return false
		}
		if r.kind == "tool" && strings.TrimSpace(r.text) == fixtureCall {
			foundTool = true
		}
		if foundTool && r.kind == "result" && r.text == "42" {
			foundAnswer = true
		}
		if foundAnswer && r.live != nil && r.done.Peek() && strings.TrimSpace(r.live.Peek()) == "42" {
			return true
		}
	}
	return false
}

func TestModeSpecificHistoryPreservesUnsubmittedDraft(t *testing.T) {
	a, tt := agentFixture(t, "mock", mockAgent())
	p := a.active()
	switchMode(t, tt, p, false)
	runLine(t, tt, p, "9*7")
	tt.Type("unsubmitted")
	tt.Key(0, ui.KeyUp)
	switchMode(t, tt, p, true)
	tt.Type("question")
	switchMode(t, tt, p, false)
	tt.Key(0, ui.KeyDown)
	if p.draft.String() != "unsubmitted" {
		t.Fatalf("lost draft %q", p.draft.String())
	}
	switchMode(t, tt, p, true)
	if p.draft.String() != "question" {
		t.Fatal(p.draft.String())
	}
}

func TestConfiguredExitReleasesVM(t *testing.T) {
	a, tt := agentFixture(t, "mock", mockAgent())
	p := a.active()
	switchMode(t, tt, p, false)
	runLine(t, tt, p, "const timer=setInterval(()=>{},1000)")
	session := p.win.Session()
	runLine(t, tt, p, "exit()")
	deadline := time.Now().Add(3 * time.Second)
	for !session.Closed() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !session.Closed() || !p.ended.Peek() {
		t.Fatal("host stayed alive after exit")
	}
}

func TestPermissionDetailsAfterSwitch(t *testing.T) {
	a, tt := agentFixture(t, "mock", mockAgent())
	p := a.active()
	tt.Type("ask")
	tt.Key(0, ui.KeyEnter)
	awaitUI(t, tt, p, func() bool { return p.waiting.Peek() != nil })
	if !tt.HasText("未传入参数") || !tt.HasText("执行代码") {
		t.Fatal(tt.Texts())
	}
	tt.Key(ui.Cmd, ui.KeyN)
	tt.Frame()
	if a.active() == p {
		t.Fatal("did not switch")
	}
	if err := tt.Click(p.title.Peek()); err != nil {
		t.Fatal(err)
	}
	tt.Advance(300 * time.Millisecond)
	if err := tt.Click("仅允许这次"); err != nil {
		t.Fatal(err)
	}
	// This fixture intentionally has no baseline binding. Do not let
	// the request wait if a provider short circuits to an error.
	p.stop()
	waitIdle(t, tt, p)
}

func TestFinalNonstreamReplyShownOnce(t *testing.T) {
	client := llm.NewMockClient(func(context.Context, llm.Request, func(llm.Event) error) (llm.Response, error) {
		return llm.Response{Content: "reply-once", StopReason: llm.StopReasonEndTurn}, nil
	})
	a, tt := agentFixture(t, "mock", client)
	p := a.active()
	runLine(t, tt, p, "ask")
	count := 0
	for _, r := range p.rows.Peek() {
		if strings.Contains(r.text, "reply-once") {
			count++
		}
		if r.live != nil && strings.Contains(r.live.Peek(), "reply-once") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("reply shown %d times: %q", count, tt.Texts())
	}
}

func TestQuestionFocusAfterSwitch(t *testing.T) {
	a, tt := agentFixture(t, "mock", mockAgent())
	p := a.active()
	switchMode(t, tt, p, false)
	runLine(t, tt, p, "const baseline=30")
	switchMode(t, tt, p, true)
	tt.Type("ask")
	tt.Key(0, ui.KeyEnter)
	awaitUI(t, tt, p, func() bool { return p.waiting.Peek() != nil })
	if err := tt.Click("仅允许这次"); err != nil {
		t.Fatal(err)
	}
	awaitUI(t, tt, p, func() bool { return p.waiting.Peek() != nil && p.waiting.Peek().question != nil })
	tt.Key(ui.Cmd, ui.KeyN)
	tt.Advance(350 * time.Millisecond)
	if err := tt.Click(p.title.Peek()); err != nil {
		t.Fatal(err)
	}
	tt.Advance(350 * time.Millisecond)
	tt.Type("12")
	if p.waiting.Peek().reply.Peek() != "12" {
		t.Fatal("question not focused")
	}
	tt.Key(ui.Cmd, ui.KeyEnter)
	waitIdle(t, tt, p)
}

func TestProviderDisablesEffort(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()
	path := filepath.Join(home, "cfg.json")
	conf := []byte(`{"protocol":"openai","model":"dummy-reasoning","base_url":"http://127.0.0.1:3425/v1","capabilities":{"reasoning":true},"compat":{"reasoning_effort_field":"none"}}`)
	if err := os.WriteFile(path, conf, 0600); err != nil {
		t.Fatal(err)
	}
	a, err := workspaceWith(dir, "", configured(func(c *cli.App) {
		c.Getenv = func(key string) string {
			if key == "DORO_API_KEY" {
				return "test-only"
			}
			return ""
		}
	}, "--config", path, "--workdir", dir))
	if err != nil {
		t.Fatal(err)
	}
	defer a.close()
	p := a.active()
	if p.win.Doro() == nil {
		t.Fatal("config not applied")
	}
	if p.win.Doro().CanSetReasoningEffort() || p.setEffort(llm.EffortHigh) == nil {
		t.Fatal("the transport cannot send effort")
	}
}

func TestInactiveHistoryRetainsToolSource(t *testing.T) {
	a, tt := agentFixture(t, "mock", mockAgent())
	p := a.active()
	src := "'\x1b[31mred\x1b[0m'.length"
	old := p.rows.Peek()[0]
	p.rows.Set([]*row{{id: 10, kind: "tool", caption: "doro", text: src}, old})
	tt.Frame()
	if err := tt.Click("复制到提示符"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(300 * time.Millisecond)
	tt.Type(" + 1")
	if p.ai.Peek() || p.draft.String() != src+" + 1" {
		t.Fatalf("wrong copied tool source %q", p.draft.String())
	}
}

func TestReplyAndFocusWithModelPicker(t *testing.T) {
	a, tt := agentFixture(t, "mock", mockAgent())
	p := a.active()
	tt.Compose("nihao", 5)
	if !p.editors[p.draft].Composing() {
		t.Fatal("IME composition did not start")
	}
	if err := tt.Click("切换 AI 和 JS"); err != nil {
		t.Fatal(err)
	}
	if !p.ai.Peek() {
		t.Fatal("mode changed while composing")
	}
}

func TestResolvedFinalText(t *testing.T) {
	a, _ := fixture(t)
	p := a.active()
	p.comment = true
	p.consume(console.WindowEvent{Type: console.EventTextDelta, Text: "42答案是"})
	p.consume(console.WindowEvent{Type: console.EventTurnEnd, TurnEnd: &agent.TurnEndEvent{FinalText: "答案是42", StopReason: agent.StopCompleted}})
	rows := p.rows.Peek()
	if rows[len(rows)-1].live.Peek() != "答案是42" {
		t.Fatal("retained out-of-order tokens")
	}
	p.consume(console.WindowEvent{Type: console.EventToolCallResult, Actor: "user", ToolResult: &agent.ToolCallResultEvent{HasResult: true, Preview: true, Truncated: true, Result: "答案…"}})
	if len(p.rows.Peek()) != len(rows) {
		t.Fatal("duplicated outer result preview")
	}
}

func TestBackgroundModelChange(t *testing.T) {
	a, tt := agentFixture(t, "mock", mockAgent())
	p := a.active()
	switchMode(t, tt, p, false)
	runLine(t, tt, p, "setTimeout(()=> doro.set({model:'mock-alt'}),100); void 0")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && p.model.Peek() != "mock-alt" {
		time.Sleep(10 * time.Millisecond)
		tt.Advance(550 * time.Millisecond)
	}
	if p.model.Peek() != "mock-alt" {
		t.Fatal("header did not follow model")
	}
}

func TestEffortBudget(t *testing.T) {
	caps := llm.Capabilities{Reasoning: llm.CapabilitySupported}
	const model = "claude-sonnet-4-5-20250929"
	if llm.ValidateEffortBudget(llm.ProtocolAnthropic, model, llm.EffortHigh, caps, 1024) == nil {
		t.Fatal("infeasible effort")
	}
	if err := llm.ValidateEffortBudget(llm.ProtocolAnthropic, model, llm.EffortDefault, caps, 1024); err != nil {
		t.Fatal(err)
	}
}
