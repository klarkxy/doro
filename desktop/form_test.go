package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/desktop/internal/deepview"
	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/window"
)

const multiFieldFormJS = `
show_view({ title: "即时指标", view: { type: "metric", label: "当前 QPS", value: 320, unit: "req/s" } });
const ans = await ask_view({
  title: "发布参数",
  view: {
    type: "stack",
    children: [
      { type: "choice", id: "env", label: "部署环境", required: true, options: [{ label: "测试环境", value: "staging" }, { label: "生产环境", value: "prod" }], value: "staging" },
      { type: "choice", id: "flags", label: "开关", multi: true, required: true, options: [{ label: "灰度", value: "canary" }, { label: "限流", value: "limit" }] },
      { type: "number", id: "replicas", label: "副本数", value: 2, min: 1, max: 10, step: 1, unit: "个" },
      { type: "toggle", id: "confirm", label: "确认上线", required: true, value: false },
      { type: "input", id: "note", label: "变更备注", placeholder: "输入备注", required: true },
      { type: "submit", id: "go", label: "确认提交" }
    ]
  }
});
({ env: ans.values.env, flags: ans.values.flags, doubled: ans.values.replicas * 2, confirm: ans.values.confirm, note: ans.values.note })
`

func TestHumanJSFormAskViewAndShowView(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()

	// Submit JS that calls non-blocking show_view then blocking ask_view.
	p.draft.Set(multiFieldFormJS)
	a.submit(p)
	awaitUI(t, tt, p, func() bool { return p.waiting.Peek() != nil && p.waiting.Peek().viewPrompt != nil })
	tt.Advance(250 * time.Millisecond)

	// Non-blocking show_view card must already be rendered.
	if !tt.HasText("即时指标") || !tt.HasText("当前 QPS") {
		t.Fatalf("show_view did not render non-blockingly: %.900s", strings.Join(tt.Texts(), " "))
	}

	v := p.waiting.Peek()
	reqID := v.viewPrompt.Request.RequestID
	st := p.forms[reqID]
	if st == nil {
		t.Fatal("missing form state keyed by request ID")
	}

	// Submitting while invalid (missing required multi-select, toggle, note) must stay open.
	clickCard(t, tt, "确认提交")
	if p.waiting.Peek() == nil || st.status.Peek() != "" || st.fieldErrs["note"].Peek() == "" || st.fieldErrs["confirm"].Peek() == "" {
		t.Fatalf("invalid form should not submit; status=%q errs=%v", st.status.Peek(), st.formErr.Peek())
	}

	// Invalid numeric range must also fail validation.
	st.textVals["replicas"].Set("99")
	st.textVals["note"].Set("hotfix")
	st.boolVals["confirm"].Set(true)
	st.multiVals["flags"].Set([]string{"灰度"})
	tt.Advance(150 * time.Millisecond)
	clickCard(t, tt, "确认提交")
	if p.waiting.Peek() == nil || st.fieldErrs["replicas"].Peek() == "" {
		t.Fatalf("out-of-range number should fail validation")
	}

	// Fix all fields and submit once.
	st.singleVals["env"].Set("生产环境")
	st.textVals["replicas"].Set("4")
	tt.Advance(400 * time.Millisecond)
	capture(t, tt, "structured-form")
	clickCard(t, tt, "确认提交")

	// Double-click / second submit must be a no-op.
	if st.submit(p, v, "go", nil) {
		t.Fatal("second submit succeeded")
	}

	awaitUI(t, tt, p, func() bool { return p.run.Peek() == nil })
	tt.Advance(350 * time.Millisecond)

	// Validated real JS object was received and computed on (`replicas * 2 === 8`).
	if !tt.HasText("prod") || !tt.HasText("8") || !tt.HasText("hotfix") || !tt.HasText("已提交") {
		t.Fatalf("expected validated JS result and read-only submitted card: %.1200s", strings.Join(tt.Texts(), " "))
	}

	// Shared VM retained the variable `ans`.
	runLine(t, tt, p, "ans.values.replicas + 1")
	if !tt.HasExactText("5") {
		t.Fatalf("shared VM missing ans binding: %.900s", strings.Join(tt.Texts(), " "))
	}
}

func TestAgentAskViewAndFollowupComputation(t *testing.T) {
	agentCode := `const cfg = await ask_view({ title: "选择倍增参数", view: { type: "stack", children: [{ type: "number", id: "n", label: "数量", value: 3, min: 1, max: 20 }, { type: "submit", id: "ok", label: "继续计算" }] } }); globalThis.computed = cfg.values.n * 7; globalThis.computed`
	args, _ := json.Marshal(map[string]any{"code": agentCode})
	client := llm.NewMockClient(
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			call := llm.ToolCall{ID: "agent-form-1", Name: agent.DefaultToolName, Arguments: args}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "计算完成：42"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "计算完成：42", StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	a, tt := agentFixture(t, "mock", client)
	p := a.active()
	tt.Type("请用表单向我确认参数并计算")
	tt.Key(ui.Cmd, ui.KeyEnter)

	// Approve run_code first.
	awaitUI(t, tt, p, func() bool { return p.waiting.Peek() != nil && p.waiting.Peek().confirm != nil })
	clickCard(t, tt, "仅允许这次")

	// Wait for Agent's ask_view form.
	awaitUI(t, tt, p, func() bool { return p.waiting.Peek() != nil && p.waiting.Peek().viewPrompt != nil })
	v := p.waiting.Peek()
	st := p.forms[v.viewPrompt.Request.RequestID]
	st.textVals["n"].Set("6")
	tt.Advance(150 * time.Millisecond)
	clickCard(t, tt, "继续计算")

	awaitUI(t, tt, p, func() bool { return p.run.Peek() == nil })
	tt.Advance(400 * time.Millisecond)

	if !tt.HasText("计算完成：42") {
		t.Fatalf("agent did not finish with computed answer: %.1000s", strings.Join(tt.Texts(), " "))
	}
	switchMode(t, tt, p, false)
	runLine(t, tt, p, "computed + 1")
	if !tt.HasExactText("43") {
		t.Fatalf("shared VM lost computed value: %.900s", strings.Join(tt.Texts(), " "))
	}
}

func TestFormDraftPreservedAcrossVirtualizationStreamingAndWindowSwitch(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()

	p.draft.Set(`await ask_view({ title: "长表单", view: { type: "stack", children: [{ type: "input", id: "title", label: "标题", required: true }, { type: "toggle", id: "urgent", label: "紧急", value: false }, { type: "submit", id: "send", label: "发送" }] } })`)
	a.submit(p)
	awaitUI(t, tt, p, func() bool { return p.waiting.Peek() != nil && p.waiting.Peek().viewPrompt != nil })

	v := p.waiting.Peek()
	reqID := v.viewPrompt.Request.RequestID
	st := p.forms[reqID]
	st.textVals["title"].Set("未提交草稿内容")
	st.boolVals["urgent"].Set(true)
	tt.Advance(150 * time.Millisecond)

	// Simulate streaming reflow + virtual-list recycling by inserting 120 rows before busy and scrolling to top.
	for i := 0; i < 120; i++ {
		p.number++
		p.beforeBusy(&row{id: p.number, kind: "log", caption: "日志", text: "streaming log line"})
	}
	tt.Advance(200 * time.Millisecond)
	p.list.ScrollTo(0, s.Start)
	tt.Advance(250 * time.Millisecond)

	// Switch to a new window and back.
	tt.Key(ui.Cmd, ui.KeyN)
	tt.Advance(250 * time.Millisecond)
	if a.active() == p {
		t.Fatal("failed to open second window")
	}
	clickCard(t, tt, p.title.Peek())
	p.list.ScrollToEnd()
	tt.Advance(300 * time.Millisecond)

	// Uncommitted values must survive virtualization, reflow, and window switch.
	if st.textVals["title"].Peek() != "未提交草稿内容" || !st.boolVals["urgent"].Peek() {
		t.Fatalf("uncommitted widget values lost: title=%q urgent=%v", st.textVals["title"].Peek(), st.boolVals["urgent"].Peek())
	}

	// Submit once cleanly.
	clickCard(t, tt, "发送")
	awaitUI(t, tt, p, func() bool { return p.run.Peek() == nil })
	tt.Advance(300 * time.Millisecond)
	if !tt.HasText("未提交草稿内容") || !tt.HasText("已提交") {
		t.Fatalf("preserved draft did not submit cleanly: %.900s", strings.Join(tt.Texts(), " "))
	}
}

func TestFormIMECompositionDistinguishedFromSubmit(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()

	p.draft.Set(`await ask_view({ title: "中文输入", view: { type: "stack", children: [{ type: "input", id: "name", label: "名称", required: true }, { type: "submit", id: "ok", label: "确定" }] } })`)
	a.submit(p)
	awaitUI(t, tt, p, func() bool { return p.waiting.Peek() != nil && p.waiting.Peek().viewPrompt != nil })
	tt.Advance(250 * time.Millisecond)

	// Start IME composition inside the focused form field and press Enter.
	tt.Compose("zhongwen", 8)
	tt.Frame()
	v := p.waiting.Peek()
	st := p.forms[v.viewPrompt.Request.RequestID]
	if !st.anyComposing() {
		t.Fatal("expected form text input to be composing")
	}
	tt.Key(0, ui.KeyEnter)
	tt.Advance(200 * time.Millisecond)
	if p.waiting.Peek() == nil || st.status.Peek() != "" {
		t.Fatal("Enter during IME composition prematurely submitted the form")
	}
	// Clicking submit button programmatically while composing must also be guarded.
	if st.submit(p, v, "ok", nil) {
		t.Fatal("submit succeeded while IME composing")
	}

	// Finish composition (commit text) then press Enter -> form submits cleanly.
	tt.Compose("", 0)
	tt.Type("中文名称")
	tt.Frame()
	if st.anyComposing() {
		t.Fatal("expected composition to have ended")
	}
	tt.Key(0, ui.KeyEnter)
	awaitUI(t, tt, p, func() bool { return p.run.Peek() == nil })
	tt.Advance(300 * time.Millisecond)
	if !tt.HasText("中文名称") || !tt.HasText("已提交") {
		t.Fatalf("form did not submit after IME commit: %.900s", strings.Join(tt.Texts(), " "))
	}
}

func TestFormCancelTimeoutHistoryReadOnlyAndPermissionIsolation(t *testing.T) {
	a, tt := agentFixture(t, "mock", mockAgent())
	p := a.active()
	switchMode(t, tt, p, false)

	// 1. Cancel path.
	p.draft.Set(`let cancelErr = ""; try { await ask_view({ title: "取消卡片", view: { type: "options", id: "opt", options: [{ label: "A" }, { label: "B" }] } }); } catch (e) { cancelErr = String(e); } cancelErr`)
	a.submit(p)
	awaitUI(t, tt, p, func() bool { return p.waiting.Peek() != nil && p.waiting.Peek().viewPrompt != nil })
	oldView := p.waiting.Peek()
	clickCard(t, tt, "取消")
	awaitUI(t, tt, p, func() bool { return p.run.Peek() == nil })
	tt.Advance(300 * time.Millisecond)
	if !tt.HasText("已取消") || !tt.HasText("cancelled") {
		t.Fatalf("cancel card did not settle cleanly: %.900s", strings.Join(tt.Texts(), " "))
	}

	// 2. Timeout path.
	p.draft.Set(`let timeoutErr = ""; try { await ask_view({ title: "超时卡片", view: { type: "submit", id: "s", label: "确认" }, timeoutMs: 250 }); } catch (e) { timeoutErr = String(e); } timeoutErr`)
	a.submit(p)
	awaitUI(t, tt, p, func() bool { return p.waiting.Peek() != nil && p.waiting.Peek().viewPrompt != nil })
	timedOutView := p.waiting.Peek()
	awaitUI(t, tt, p, func() bool { return p.run.Peek() == nil })
	tt.Advance(350 * time.Millisecond)
	if !tt.HasText("已超时") || !tt.HasText("timed out") {
		t.Fatalf("timeout card did not settle cleanly: %.900s", strings.Join(tt.Texts(), " "))
	}
	if timedOutView.submitView(map[string]any{"late": true}) {
		t.Fatal("late submit succeeded on timed out card")
	}

	// 3. Old cancelled card cannot answer a brand-new ask_view request.
	p.draft.Set(`await ask_view({ title: "新请求", view: { type: "options", id: "pick", options: [{ label: "同意方案" }] } })`)
	a.submit(p)
	awaitUI(t, tt, p, func() bool { return p.waiting.Peek() != nil && p.waiting.Peek().viewPrompt != nil })
	if oldView.submitView(map[string]any{"action": "pick", "selected": []string{"同意方案"}}) {
		t.Fatal("old card answered a new request")
	}
	clickCard(t, tt, "同意方案")
	awaitUI(t, tt, p, func() bool { return p.run.Peek() == nil })
	tt.Advance(300 * time.Millisecond)

	// 4. Historical / restarted read-only card cannot answer permission approval.
	roCard, err := deepview.ParseValue("历史表单", map[string]any{"type": "submit", "id": "ok", "label": "提交"})
	if err != nil {
		t.Fatal(err)
	}
	roState := newReadOnlyFormState("restarted-req-1", roCard, "readonly", "旧会话记录", nil)
	p.number++
	p.beforeBusy(&row{id: p.number, kind: "form", caption: "表单", text: roCard.AccessibleText(), form: roState})
	tt.Advance(200 * time.Millisecond)
	if !tt.HasText("历史只读") {
		t.Fatalf("restarted read-only form card did not render: %.900s", strings.Join(tt.Texts(), " "))
	}

	switchMode(t, tt, p, true)
	tt.Type("run agent")
	tt.Key(0, ui.KeyEnter)
	awaitUI(t, tt, p, func() bool { return p.waiting.Peek() != nil && p.waiting.Peek().confirm != nil })
	perm := p.waiting.Peek()
	if perm.submitView(map[string]any{"action": "ok"}) || oldView.submitView(map[string]any{"action": "ok"}) || roState.submit(p, perm, "ok", nil) {
		t.Fatal("form submission bypassed permission approval")
	}
	clickCard(t, tt, "拒绝")
	waitIdle(t, tt, p)
}

func TestChartFollowupPreservedWhileBusyAndComposing(t *testing.T) {
	a, tt := agentFixture(t, "mock", mockAgent())
	p := a.active()

	// Seed existing AI draft and JS draft, plus render a chart.
	tt.Type("已有AI问题")
	switchMode(t, tt, p, false)
	runLine(t, tt, p, viewSetup)
	runLine(t, tt, p, plotJS)
	tt.Advance(300 * time.Millisecond)
	tt.Type("visits[2]")
	tt.Advance(150 * time.Millisecond)

	// Select a point on the chart while an execution holds the input turn.
	clickCard(t, tt, "下一个数据点")
	p.draft.Set(`await ask_view({ title: "占用输入权", view: { type: "submit", id: "done", label: "完成" } })`)
	// Preserve user's JS draft separately to test that JS draft isn't clobbered after turn returns.
	a.submit(p)
	awaitUI(t, tt, p, func() bool { return p.waiting.Peek() != nil && p.waiting.Peek().viewPrompt != nil })
	// Restore unsent JS draft into buffer while running (simulating a user who kept JS draft).
	p.draft.Set("visits[2]")

	// Click "追问数据点" while input turn is held by running execution.
	clickCard(t, tt, "追问数据点")
	tt.Advance(200 * time.Millisecond)
	if len(p.pendingFollowups.Peek()) != 1 || !tt.HasText("已暂存追问草稿") {
		t.Fatalf("pending follow-up not queued while busy: queued=%v texts=%.900s", p.pendingFollowups.Peek(), strings.Join(tt.Texts(), " "))
	}
	if p.ai.Peek() || p.draft.String() != "visits[2]" {
		t.Fatalf("busy follow-up mutated JS mode/draft prematurely: ai=%v draft=%q", p.ai.Peek(), p.draft.String())
	}

	// Finish the blocking turn -> pending follow-up must flush cleanly into AI draft without auto-sending and without overwriting JS draft.
	clickCard(t, tt, "完成")
	awaitUI(t, tt, p, func() bool { return p.run.Peek() == nil })
	tt.Advance(350 * time.Millisecond)

	if len(p.pendingFollowups.Peek()) != 0 {
		t.Fatalf("pending follow-ups not flushed: %v", p.pendingFollowups.Peek())
	}
	if !p.ai.Peek() || !strings.Contains(p.draft.String(), "已有AI问题\n") || !strings.Contains(p.draft.String(), "访问 12 次") {
		t.Fatalf("AI draft missing flushed follow-up: ai=%v draft=%q", p.ai.Peek(), p.draft.String())
	}
	if p.alternate.String() != "visits[2]" || p.run.Peek() != nil {
		t.Fatalf("JS draft overwritten or auto-sent: js=%q running=%v", p.alternate.String(), p.run.Peek() != nil)
	}

	// Clicking follow-up while IME composing must queue cleanly instead of dropping, and flush automatically when composition ends (no extra typing needed).
	switchMode(t, tt, p, false)
	tt.Compose("ce", 2)
	tt.Frame()
	clickCard(t, tt, "追问数据点")
	if len(p.pendingFollowups.Peek()) != 1 {
		t.Fatalf("follow-up during IME composition was dropped: %v", p.pendingFollowups.Peek())
	}
	tt.Compose("", 0)
	tt.Advance(250 * time.Millisecond)
	if len(p.pendingFollowups.Peek()) != 0 || !p.ai.Peek() {
		t.Fatalf("queued IME follow-up did not flush after composition ended: queued=%v ai=%v", p.pendingFollowups.Peek(), p.ai.Peek())
	}
}

func TestDeepViewMargo390DefectsFixed(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()

	// 1. Redaction leak in raw view & fallback code block.
	redact := strings.NewReplacer("TOP_SECRET_999", "[REDACTED]").Replace
	p.redact = redact
	p.rows.Set(nil)
	p.append("busy", "", "")

	// Comment secret in valid card -> "查看原文" must redact it.
	r1 := &row{id: 201, kind: "markdown", caption: "doro", filter: redact, live: ui.NewSignal("```deepui\n# TOP_SECRET_999\nroot = Text(42)\n```\n"), done: ui.NewSignal(true)}
	p.beforeBusy(r1)
	// Secret inside node -> card rejected -> fallback code block must also redact it!
	r2 := &row{id: 202, kind: "markdown", caption: "doro", filter: redact, live: ui.NewSignal("```deepui\nroot = Text(\"TOP_SECRET_999\")\n```\n"), done: ui.NewSignal(true)}
	p.beforeBusy(r2)
	tt.Advance(350 * time.Millisecond)
	if tt.HasText("TOP_SECRET_999") {
		t.Fatalf("fallback code block leaked secret: %.900s", strings.Join(tt.Texts(), " "))
	}
	clickCard(t, tt, "查看原文")
	if tt.HasText("TOP_SECRET_999") || !tt.HasText("[REDACTED]") {
		t.Fatalf("raw view leaked secret: %.900s", strings.Join(tt.Texts(), " "))
	}

	// 2. Stream-to-final prepend preserves interactive card state without aliasing duplicates.
	chartBlock := "```deepui\nroot = Chart(\"bar\", [\"一\", \"二\"], [Series(\"数\", [10, 20])], \"100股\")\n```\n"
	r3 := &row{id: 203, kind: "markdown", caption: "doro", live: ui.NewSignal(chartBlock), done: ui.NewSignal(false)}
	p.rows.Set([]*row{r3})
	tt.Advance(300 * time.Millisecond)
	clickCard(t, tt, "下一个数据点")
	if !tt.HasText("一 · 数 10 100股") {
		t.Fatalf("digit-leading unit concatenated or selection missing: %.900s", strings.Join(tt.Texts(), " "))
	}
	if tt.HasText("10100股") {
		t.Fatal("digit-leading unit concatenated into 10100股")
	}
	// Prepend an identical block on finalization -> original card keeps point=0, new card starts fresh at -1 (no alias!).
	r3.live.Set("前置说明\n\n" + chartBlock + "\n" + chartBlock)
	r3.done.Set(true)
	tt.Advance(350 * time.Millisecond)
	if len(r3.cards) != 2 || r3.cards[1] == r3.cards[2] {
		t.Fatalf("duplicate cards aliased or lost: %#v", r3.cards)
	}
	p1 := r3.cards[1].state(&r3.cards[1].card.View).point.Peek()
	p2 := r3.cards[2].state(&r3.cards[2].card.View).point.Peek()
	if !((p1 == 0 && p2 == -1) || (p1 == -1 && p2 == 0)) {
		t.Fatalf("expected distinct point states (0, -1), got (%d, %d)", p1, p2)
	}

	// 3. Unclosed list fence must NOT match outer column-0 fence; nested list+quote fence must parse.
	if fenceSlot("- ~~~deepui\n  root=Text(42)\n~~~\n", 1, "root=Text(42)\n") != 0 {
		t.Fatal("outer column-0 fence falsely closed indented list fence")
	}
	if fenceSlot("- > ~~~deepui\n  > root=Text(42)\n  > ~~~\n", 1, "root=Text(42)\n") != 1 {
		t.Fatal("nested list+blockquote fence failed to match")
	}

	// 4. Tabs + table pagination preserve local state across reflow and dark mode.
	tabSrc := `title = "分页与标签"
root = Tabs([Stack([Table([Col("k","项"),Col("v","值")], [["A",1],["B",2],["C",3]], {pageSize:2})], {label:"数据表"}), Stack([Progress("完成度", 80)], {label:"进度条"})])`
	r4 := &row{id: 204, kind: "markdown", caption: "doro", live: ui.NewSignal("```deepui\n" + tabSrc + "\n```\n"), done: ui.NewSignal(true)}
	p.rows.Set([]*row{r4})
	tt.Advance(300 * time.Millisecond)
	if !tt.HasText("1 / 2") {
		t.Fatalf("table pagination missing: %.900s", strings.Join(tt.Texts(), " "))
	}
	clickCard(t, tt, "下一页")
	if !tt.HasText("2 / 2") {
		t.Fatalf("table page did not advance: %.900s", strings.Join(tt.Texts(), " "))
	}
	clickCard(t, tt, "进度条")
	if !tt.HasExactText("80%") {
		t.Fatalf("tab switch failed: %.900s", strings.Join(tt.Texts(), " "))
	}
	tt.SetDark(true)
	tt.Advance(300 * time.Millisecond)
	if !tt.HasExactText("80%") {
		t.Fatal("tab selection lost on theme switch")
	}
}

func TestVerifierAuditRegressions(t *testing.T) {
	// 1. Optional number left blank submits cleanly in UI.
	a, tt := fixture(t)
	p := a.active()
	p.draft.Set(`const ans = await ask_view({ title: "可选数值", view: { type: "stack", children: [{ type: "number", id: "opt", label: "可选数量", min: 1, max: 10 }, { type: "submit", id: "ok", label: "提交" }] } }); ans.values.opt === null`)
	a.submit(p)
	awaitUI(t, tt, p, func() bool { return p.waiting.Peek() != nil && p.waiting.Peek().viewPrompt != nil })
	clickCard(t, tt, "提交")
	awaitUI(t, tt, p, func() bool { return p.run.Peek() == nil })
	tt.Advance(250 * time.Millisecond)
	if !tt.HasExactText("true") {
		t.Fatalf("blank optional number did not submit cleanly: %.900s", strings.Join(tt.Texts(), " "))
	}

	// 2. Dropped ask_view (when sheet is idle / not running) cancels promptly instead of hanging.
	asks := make(chan *window.ViewPrompt, 1)
	host := window.PromptViewHost(nil, asks)
	done := make(chan error, 1)
	go func() {
		_, err := host.AskView(context.Background(), window.ViewRequest{
			RequestID: "drop-1",
			Title:     "dropped",
			View:      map[string]any{"type": "submit", "id": "ok"},
			Blocking:  true,
		})
		done <- err
	}()
	q := <-asks
	a.askView(p, q)
	tt.Advance(150 * time.Millisecond)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected cancelled error for dropped ask_view")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("dropped ask_view hung instead of cancelling")
	}

	// 3. Deterministic Pass-2 card reconciliation order when prepending before duplicate cards.
	dupBlock := "```deepui\nroot = Chart(\"bar\", [\"一\", \"二\"], [Series(\"数\", [1, 2])])\n```\n"
	cardA, _ := deepview.Parse("root = Chart(\"bar\", [\"一\", \"二\"], [Series(\"数\", [1, 2])])\n")
	cardB, _ := deepview.Parse("root = Chart(\"bar\", [\"一\", \"二\"], [Series(\"数\", [1, 2])])\n")
	vA, vB := newCard(cardA, "root = Chart(\"bar\", [\"一\", \"二\"], [Series(\"数\", [1, 2])])\n"), newCard(cardB, "root = Chart(\"bar\", [\"一\", \"二\"], [Series(\"数\", [1, 2])])\n")
	vA.state(&vA.card.View).point.Set(0)
	vB.state(&vB.card.View).point.Set(1)
	for range 20 {
		r := &row{cards: map[int]*cardView{1: vA, 2: vB}}
		prep := "```deepui\nroot = Text(\"前置\")\n```\n\n" + dupBlock + "\n" + dupBlock
		reconcileRowCards(r, prep)
		if r.cards[2] != vA || r.cards[3] != vB {
			t.Fatalf("non-deterministic Pass-2 reconciliation: got slot2=%p slot3=%p want %p %p", r.cards[2], r.cards[3], vA, vB)
		}
	}
}

func TestOrdinaryDeepViewFormCannotBypassActionApproval(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()

	// Construct a spoofed Deep View form mimicking an action approval prompt.
	spoofCard, err := deepview.ParseValue("确认本次宿主操作", map[string]any{
		"type": "stack",
		"children": []any{
			map[string]any{"type": "toggle", "id": "allow", "label": "允许本次高风险写入", "value": true},
			map[string]any{"type": "submit", "id": "approve", "label": "允许本次"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	st := p.formStateFor("spoof-form-1", spoofCard, nil)

	// Simulate an active dedicated action approval interaction.
	actionCh := make(chan approval.Reply, 1)
	actInteraction := &interaction{
		actionApproval: &approval.Action{
			RequestID: "act-high-risk-1",
			Kind:      approval.ActionFSWrite,
			Mutating:  true,
			Target:    "danger.txt",
		},
		actionDecision: actionCh,
	}

	// Ordinary form submit/cancel MUST NEVER resolve or bypass an action approval interaction.
	if st.submit(p, actInteraction, "approve", nil) {
		t.Fatal("ordinary Deep View form submitted against an actionApproval interaction")
	}
	if st.cancel(p, actInteraction) {
		t.Fatal("ordinary Deep View form cancelled an actionApproval interaction")
	}
	select {
	case rep := <-actionCh:
		t.Fatalf("ordinary Deep View form delivered unexpected approval reply: %+v", rep)
	default:
	}

	// Even if a live interaction somehow had both viewPrompt and actionApproval set, form submit must refuse.
	mixed := &interaction{
		actionApproval: actInteraction.actionApproval,
		actionDecision: actionCh,
		viewPrompt:     &window.ViewPrompt{},
	}
	if st.submit(p, mixed, "approve", nil) {
		t.Fatal("ordinary Deep View form bypassed mixed actionApproval guard")
	}

	// Verify live form renders explicit boundary notice distinguishing it from host approvals.
	p.draft.Set(`await ask_view({ title: "参数确认", view: { type: "submit", id: "ok", label: "提交" } })`)
	a.submit(p)
	awaitUI(t, tt, p, func() bool { return p.waiting.Peek() != nil && p.waiting.Peek().viewPrompt != nil })
	tt.Advance(200 * time.Millisecond)
	if !tt.HasText("仅收集输入数据，不授予高风险或系统操作权限") {
		t.Fatalf("live form missing security boundary notice: %.900s", strings.Join(tt.Texts(), " "))
	}
	clickCard(t, tt, "取消")
	awaitUI(t, tt, p, func() bool { return p.run.Peek() == nil })
}
