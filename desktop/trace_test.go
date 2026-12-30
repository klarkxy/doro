package main

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/llm"
)

func TestTraceGroupCollapsibleAndStableEventID(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()

	// Seed a 3-step Agent execution chain where step 2 fails.
	p.rows.Set([]*row{
		{id: 1, kind: "question", caption: "user", text: "分析三步计算并汇总"},
		{id: 2, kind: "tool", caption: "doro", text: "const a = 10; a", eventID: "call:c1", callID: "c1", status: traceStatusDone, duration: 18 * time.Millisecond, turnLabel: "_1"},
		{id: 3, kind: "result", caption: "_1", text: "10", callID: "c1", turn: 1},
		{id: 4, kind: "tool", caption: "doro", text: "throw new Error('boom-step-2')", eventID: "call:c2", callID: "c2", status: traceStatusFailed, duration: 12 * time.Millisecond},
		{id: 5, kind: "error", caption: "错误", text: "Error: boom-step-2", callID: "c2"},
		{id: 6, kind: "tool", caption: "doro", text: "const b = a + 32; b", eventID: "call:c3", callID: "c3", status: traceStatusDone, duration: 25 * time.Millisecond, turnLabel: "_3"},
		{id: 7, kind: "log", caption: "日志", text: "step3 log ok", callID: "c3"},
		{id: 8, kind: "result", caption: "_3", text: "42", callID: "c3", turn: 3},
		{id: 9, kind: "prompt"},
	})
	p.number = 9
	p.draft.Set("unsaved user draft")
	tt.Frame()

	// Pure multi-step Agent chain collapses by default to a summary row showing
	// step count, executor, failure badge, duration, and result indices.
	if !tt.HasText("执行轨迹 · 3 步") || !tt.HasText("doro ×3") || !tt.HasText("含 1 处失败") || !tt.HasText("_1, _3") {
		t.Fatalf("expected collapsed trace summary metadata, got: %q", tt.Texts())
	}
	if tt.HasText("step3 log ok") {
		t.Fatalf("expected step logs hidden while group is collapsed")
	}

	// Folding must never mutate stored raw history or user's active draft.
	rawCount := len(p.rows.Peek())
	if rawCount != 9 {
		t.Fatalf("expected 9 raw rows preserved, got %d", rawCount)
	}
	if got := p.draft.String(); got != "unsaved user draft" {
		t.Fatalf("expected active draft untouched by folding, got %q", got)
	}

	// Expand via click on summary button.
	if err := tt.Click("执行轨迹 3 步 doro ×3"); err != nil {
		t.Fatalf("expand trace group: %v", err)
	}
	tt.Frame()
	if !tt.HasText("step3 log ok") || !tt.HasText("Error: boom-step-2") || !tt.HasText("执行时间线") {
		t.Fatalf("expected expanded steps, logs, errors, and timeline, got: %q", tt.Texts())
	}

	tt.Advance(700 * time.Millisecond)
	capture(t, tt, "trace-collapsible")

	// Append new streaming/log rows & switch windows -> expand state keyed by
	// stable event ID must survive both appends and window switch!
	p.beforeTail(&row{id: 10, kind: "note", caption: "提示", text: "appended note"})
	p.number = 10
	tt.Frame()
	if !tt.HasText("step3 log ok") {
		t.Fatalf("expand state lost after row append")
	}

	tt.Key(ui.Cmd, ui.KeyN)
	tt.Frame()
	if err := tt.Click("窗口 1"); err != nil {
		t.Fatalf("switch back to window 1: %v", err)
	}
	tt.Frame()
	if !tt.HasText("step3 log ok") {
		t.Fatalf("expand state lost after window switch")
	}
	if got := p.draft.String(); got != "unsaved user draft" {
		t.Fatalf("draft mutated after expand/switch: %q", got)
	}

	// Keyboard collapse via Left arrow and re-expand via Right arrow on focused trace header.
	if err := tt.Focus("执行轨迹 3 步 doro ×3"); err != nil {
		t.Fatalf("focus trace summary: %v", err)
	}
	tt.Key(0, ui.KeyLeft)
	tt.Frame()
	if tt.HasText("执行时间线") || p.traceExpanded["group:call:c1"] {
		t.Fatalf("expected Left arrow to collapse trace group")
	}
	tt.Key(0, ui.KeyRight)
	tt.Frame()
	if !tt.HasText("执行时间线") || !p.traceExpanded["group:call:c1"] {
		t.Fatalf("expected Right arrow to expand trace group (expanded=%v)", p.traceExpanded["group:call:c1"])
	}
	// Space key toggles collapse on focused header as well.
	tt.Key(0, ui.KeySpace)
	tt.Frame()
	if p.traceExpanded["group:call:c1"] {
		t.Fatalf("expected Space to toggle trace group closed")
	}
}

func TestTraceJumpToFailedStepAndCycle(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()

	// Two separate Agent trace groups (group 1 has 1 failure, group 2 has 1 failure)
	// plus an unrelated expanded group in between.
	rows := []*row{
		{id: 1, kind: "tool", caption: "doro", text: "step1()", eventID: "call:g1a", callID: "g1a", status: traceStatusDone},
		{id: 2, kind: "tool", caption: "doro", text: "fail1()", eventID: "call:g1b", callID: "g1b", status: traceStatusFailed},
		{id: 3, kind: "error", caption: "错误", text: "Error: first failure", callID: "g1b"},
		{id: 4, kind: "markdown", caption: "doro", live: ui.NewSignal("中间说明段落"), done: ui.NewSignal(true)},
		{id: 5, kind: "tool", caption: "doro", text: "ok1()", eventID: "call:g2a", callID: "g2a", status: traceStatusDone},
		{id: 6, kind: "tool", caption: "doro", text: "fail2()", eventID: "call:g2b", callID: "g2b", status: traceStatusFailed},
		{id: 7, kind: "error", caption: "错误", text: "Error: second failure", callID: "g2b"},
		{id: 8, kind: "prompt"},
	}
	p.rows.Set(rows)
	p.number = 8
	tt.Frame()

	if got := a.failedCount(p); got != 2 {
		t.Fatalf("expected 2 failures, got %d", got)
	}
	// Both groups start collapsed; clicking top-bar "失败步骤" (or Ctrl+E) must expand
	// ONLY the latest failing group (g2) and highlight call:g2b.
	if !a.jumpToFailedStep(p, "") {
		t.Fatal("expected jumpToFailedStep to succeed")
	}
	tt.Frame()
	if got := p.focusedFailure.Peek(); got != "call:g2b" {
		t.Fatalf("expected focusedFailure=call:g2b, got %q", got)
	}
	if !p.traceExpanded["group:call:g2a"] {
		t.Fatalf("expected g2 expanded")
	}
	if p.traceExpanded["group:call:g1a"] {
		t.Fatalf("unrelated group g1 should stay collapsed on first jump")
	}

	// Second jump cycles to earlier failure (call:g1b) and expands g1.
	if !a.jumpToFailedStep(p, "") {
		t.Fatal("expected second jumpToFailedStep to cycle")
	}
	tt.Frame()
	if got := p.focusedFailure.Peek(); got != "call:g1b" {
		t.Fatalf("expected focusedFailure=call:g1b on cycle, got %q", got)
	}
	// Test Cmd+E jump to failed step while the active prompt editor has focus!
	p.focusedFailure.Set("")
	a.bottom()
	tt.Frame()
	tt.Key(ui.Cmd, ui.KeyE)
	tt.Frame()
	if got := p.focusedFailure.Peek(); got == "" {
		t.Fatalf("expected Cmd+E to trigger jumpToFailedStep even while active prompt editor is focused")
	}
}

func TestTraceConcurrentCausalityAndBoundedLogs(t *testing.T) {
	// Interleaved concurrent calls c1 & c2 plus detached background timer log.
	rows := []*row{
		{id: 1, kind: "tool", caption: "doro", text: "taskOne()", eventID: "call:c1", callID: "c1", status: traceStatusDone},
		{id: 2, kind: "tool", caption: "doro", text: "taskTwo()", eventID: "call:c2", callID: "c2", status: traceStatusFailed},
		{id: 3, kind: "log", caption: "日志", text: "log-from-c1", callID: "c1"},
		{id: 4, kind: "result", caption: "_1", text: "ok-c1", callID: "c1", turn: 1},
		{id: 5, kind: "error", caption: "错误", text: "err-from-c2", callID: "c2"},
		{id: 6, kind: "log", caption: "后台", text: "detached-timer-log", detached: true},
	}
	items, groups, _ := projectDocumentItems(rows, map[string]bool{"group:call:c1": true})
	// Expect: trace summary, step c1, step c2, and standalone detached background log row!
	if len(items) != 4 {
		t.Fatalf("expected 4 projected items (summary + 2 steps + 1 detached log), got %d", len(items))
	}
	g := groups["group:call:c1"]
	if g == nil || len(g.steps) != 2 {
		t.Fatalf("missing group or steps: %+v", g)
	}
	st1 := g.steps[0]
	st2 := g.steps[1]
	if st1.callID != "c1" || len(st1.outcomes) != 2 || st1.outcomes[0].text != "log-from-c1" || st1.outcomes[1].text != "ok-c1" || st1.failed() {
		t.Fatalf("c1 chronological outcomes broken: %+v", st1)
	}
	if st2.callID != "c2" || len(st2.outcomes) != 1 || st2.outcomes[0].text != "err-from-c2" || !st2.failed() {
		t.Fatalf("c2 chronological outcomes broken: %+v", st2)
	}
	if items[3].kind != docItemRow || items[3].raw.text != "detached-timer-log" {
		t.Fatalf("detached background log must not be fabricated into any step, got %+v", items[3])
	}

	// Verify chronological order of ask -> reply -> nested result -> outer result
	// and verify unattributed turn-level error is NEVER folded into a succeeded step.
	orderedRows := []*row{
		{id: 10, kind: "tool", caption: "doro", text: "const x = await user.ask('v'); x+1", eventID: "call:10:a1", callID: "a1", status: traceStatusDone},
		{id: 11, kind: "note", caption: "追问", text: "v", callID: "a1"},
		{id: 12, kind: "reply", caption: "user", text: "41", callID: "a1"},
		{id: 13, kind: "result", caption: "_1", text: "41", callID: "a1", turn: 1},
		{id: 14, kind: "result", caption: "_2", text: "42", callID: "a1", turn: 2},
		{id: 15, kind: "tool", caption: "doro", text: "2 + 2", eventID: "call:15:a2", callID: "a2", status: traceStatusDone},
		{id: 16, kind: "result", caption: "_3", text: "4", callID: "a2", turn: 3},
		{id: 17, kind: "error", caption: "错误", text: "stream aborted", detached: true},
	}
	ordItems, ordGroups, ordFailures := projectDocumentItems(orderedRows, map[string]bool{"group:call:10:a1": true})
	if len(ordItems) != 4 {
		t.Fatalf("expected summary + 2 steps + 1 standalone turn error, got %d", len(ordItems))
	}
	og := ordGroups["group:call:10:a1"]
	if og == nil || len(og.steps[0].outcomes) != 4 || og.steps[0].outcomes[0].caption != "追问" || og.steps[0].outcomes[2].text != "41" || og.steps[0].outcomes[3].text != "42" {
		t.Fatalf("expected chronological ask/reply/nested-result/outer-result preserved, got %+v", og.steps[0].outcomes)
	}
	if og.steps[1].failed() || len(ordFailures) != 1 || ordFailures[0].eventID != "row:17" {
		t.Fatalf("turn-level error must stay standalone without failing step 2, failures=%+v", ordFailures)
	}

	// Verify bounded log truncation (2,000 lines capped on preview and hard-capped on expand).
	var huge strings.Builder
	for i := range 2000 {
		fmt.Fprintf(&huge, "line-%04d: verbose output payload\n", i)
	}
	preview, total, trunc, canMore := boundLogText(huge.String(), false)
	if total != 2000 || !trunc || !canMore {
		t.Fatalf("expected 2000 lines truncated with canExpandMore=true, got total=%d trunc=%v canMore=%v", total, trunc, canMore)
	}
	if gotLines := strings.Count(preview, "\n") + 1; gotLines > traceLogPreviewLines {
		t.Fatalf("preview exceeded %d lines: %d", traceLogPreviewLines, gotLines)
	}
	expanded, total2, trunc2, canMore2 := boundLogText(huge.String(), true)
	if total2 != 2000 || !trunc2 || canMore2 {
		t.Fatalf("expected expanded view hard-capped with canExpandMore=false, got total=%d trunc=%v canMore=%v", total2, trunc2, canMore2)
	}
	if len(expanded) > traceLogHardMaxBytes || strings.Count(expanded, "\n")+1 > traceLogHardMaxLines {
		t.Fatalf("expanded log exceeded hard caps: bytes=%d lines=%d", len(expanded), strings.Count(expanded, "\n")+1)
	}
}

func TestScrollAnchorPreservedUnderStreamingAndTraceToggle(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()

	rows := make([]*row, 0, 50)
	rows = append(rows,
		&row{id: 1, kind: "tool", caption: "doro", text: "a()", eventID: "call:s1", callID: "s1", status: traceStatusDone},
		&row{id: 2, kind: "tool", caption: "doro", text: "b()", eventID: "call:s2", callID: "s2", status: traceStatusDone},
	)
	for i := 3; i <= 45; i++ {
		rows = append(rows, &row{
			id:      i,
			kind:    "note",
			caption: "记录",
			text:    fmt.Sprintf("history-entry-%02d\nsecond line\nthird line", i),
		})
	}
	rows = append(rows, &row{id: 46, kind: "prompt"})
	p.rows.Set(rows)
	p.number = 46
	tt.Frame()

	// At bottom initially: floating "回到活动提示符" button must NOT be shown.
	if !p.list.AtEnd() {
		t.Fatal("expected list to start at end")
	}
	if tt.HasText("回到活动提示符") {
		t.Fatal("jump button should be hidden when already at end")
	}

	// Scroll up away from the bottom.
	p.list.ScrollBy(-1200)
	tt.Frame()
	if p.list.AtEnd() {
		t.Fatal("expected list scrolled away from end")
	}
	if !tt.HasText("回到活动提示符") {
		t.Fatalf("expected floating jump button when scrolled up: %q", tt.Texts())
	}

	// Streaming output arrives while user is scrolled up -> must NOT steal scroll position.
	p.beforeTail(&row{id: 47, kind: "markdown", caption: "doro", live: ui.NewSignal("streaming chunk 1"), done: ui.NewSignal(false)})
	p.number = 47
	tt.Frame()
	if p.list.AtEnd() {
		t.Fatal("streaming output stole user scroll position")
	}

	// Toggling a trace group open/closed calls HoldPlace() -> must NOT jump to bottom.
	p.toggleTraceOpen("group:call:s1", true)
	tt.Frame()
	if p.list.AtEnd() {
		t.Fatal("expanding trace group stole user scroll position")
	}

	// Clicking "回到活动提示符" returns cleanly to bottom and hides the floating button.
	if err := tt.Click("回到活动提示符"); err != nil {
		t.Fatalf("click jump-to-prompt: %v", err)
	}
	tt.Frame()
	if !p.list.AtEnd() {
		t.Fatal("expected list at end after clicking 回到活动提示符")
	}
	if tt.HasText("回到活动提示符") {
		t.Fatal("jump button should hide once back at end")
	}
}

func TestDocumentCopyReadingOrderAndHistoryRefill(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()

	runLine(t, tt, p, "const alpha = 7; alpha")
	runLine(t, tt, p, "alpha * 6")

	// Readable transcript text is in strict reading order without button chrome.
	gotText := extractReadableDocumentText(p.rows.Peek(), p)
	for _, want := range []string{"const alpha = 7; alpha", "7", "alpha * 6", "42"} {
		if !strings.Contains(gotText, want) {
			t.Fatalf("readable transcript missing %q: %q", want, gotText)
		}
	}
	for _, chrome := range []string{"复制到提示符", "复制输出", "检查历史结果", "运行代码", "回到活动提示符"} {
		if strings.Contains(gotText, chrome) {
			t.Fatalf("readable transcript mixed in UI chrome %q: %q", chrome, gotText)
		}
	}

	// Real MyGo Selectable() Cmd+A + Cmd+C must copy pure reading-order content
	// without mixing in step headers, language labels, or button chrome.
	bounds, ok := tt.Find("42")
	if !ok {
		t.Fatalf("missing selectable output '42': %q", tt.Texts())
	}
	tt.ClickCount(ui.Point{X: bounds.X + 4, Y: bounds.Y + bounds.H/2}, 1)
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Key(ui.Cmd, ui.KeyC)
	tt.Frame()
	clip := tt.Clipboard()
	if clip == "" {
		t.Fatal("expected non-empty clipboard after Cmd+A + Cmd+C")
	}
	idx1 := strings.Index(clip, "const alpha = 7; alpha")
	idx2 := strings.Index(clip, "alpha * 6")
	idx3 := strings.Index(clip, "42")
	if idx1 < 0 || idx2 < 0 || idx3 < 0 || !(idx1 < idx2 && idx2 < idx3) {
		t.Fatalf("clipboard missing content or out of reading order: %q", clip)
	}
	for _, chrome := range []string{"复制到提示符", "复制输出", "复制代码", "检查历史结果", "javascript", "步骤 1", "执行时间线"} {
		if strings.Contains(clip, chrome) {
			t.Fatalf("clipboard selection mixed in UI chrome %q: %q", chrome, clip)
		}
	}

	// History "编辑回填": preserves historical row, fills new draft, and re-running appends a new turn.
	beforeRows := len(p.rows.Peek())
	var firstInput *row
	for _, r := range p.rows.Peek() {
		if r.kind == "input" {
			firstInput = r
			break
		}
	}
	if firstInput == nil {
		t.Fatal("missing first input row")
	}
	a.copyRowToDraft(p, firstInput)
	tt.Frame()
	if got := p.draft.String(); got != firstInput.text {
		t.Fatalf("expected refilled draft %q, got %q", firstInput.text, got)
	}
	a.submit(p)
	waitIdle(t, tt, p)
	if len(p.rows.Peek()) <= beforeRows {
		t.Fatalf("re-running refilled draft should append new rows, before=%d after=%d", beforeRows, len(p.rows.Peek()))
	}
	if firstInput.text != "const alpha = 7; alpha" {
		t.Fatalf("historical row was mutated: %q", firstInput.text)
	}
}

func TestSafeAIClassificationAndIMEGuard(t *testing.T) {
	var seenPrompt string
	client := llm.NewMockClient(
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			if len(req.Messages) > 0 {
				seenPrompt = req.Messages[len(req.Messages)-1].TextContent()
			}
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "收到安全文本"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "收到安全文本", StopReason: llm.StopReasonEndTurn}, nil
		},
	)
	a, tt := agentFixture(t, "mock", client)
	p := a.active()
	if !p.ai.Peek() {
		switchMode(t, tt, p, true)
	}

	// AI text containing */ and Unicode line/paragraph separators must NEVER execute as JS.
	tricky := "解释一下 */ 符号\u2028和段落分隔\u2029globalThis.__pwned = 1"
	p.draft.Set(tricky)
	tt.Frame()
	a.submit(p)
	waitIdle(t, tt, p)

	if !strings.Contains(seenPrompt, "*/") {
		t.Fatalf("expected AI text routed to model safely, saw prompt=%q", seenPrompt)
	}
	// Verify JS VM was never executed with __pwned.
	switchMode(t, tt, p, false)
	runLine(t, tt, p, "typeof globalThis.__pwned")
	if !tt.HasText("undefined") {
		t.Fatalf("AI text with */ and Unicode newlines executed as JS! texts=%q", tt.Texts())
	}

	// IME composition guard: Enter while composing must NOT submit!
	st := p.editors[p.draft]
	if st == nil {
		t.Fatal("missing active editor state")
	}
	p.draft.Set("1 + 1")
	tt.Compose("zhongwen", 8)
	tt.Frame()
	if !st.Composing() {
		t.Fatal("expected active editor to be composing")
	}
	rowsBefore := len(p.rows.Peek())
	a.submit(p)
	tt.Frame()
	if len(p.rows.Peek()) != rowsBefore || p.run.Peek() != nil {
		t.Fatalf("submit fired during IME composition!")
	}
	tt.Compose("", 0)
	tt.Frame()
	// Multiline Shift+Enter + Ctrl+Z undo verification via editor buffer.
	p.draft.Set("const line1 = 1")
	st.Select(p.draft.Len(), p.draft.Len())
	st.Insert("\nconst line2 = 2")
	if !strings.Contains(p.draft.String(), "\n") {
		t.Fatalf("expected multiline draft, got %q", p.draft.String())
	}
	tt.Key(ui.Cmd, ui.KeyZ)
	tt.Frame()
	if p.draft.String() != "const line1 = 1" {
		t.Fatalf("expected undo to restore line1, got %q", p.draft.String())
	}
}

func TestDeferred7SetTimeoutInvalidationAndShowIndexHistory(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()

	// 1) Create _1 and schedule a background setTimeout that deletes _1 before insertReference runs.
	runLine(t, tt, p, `setTimeout(() => { delete globalThis._1; }, 15); 12345`)
	staleSnap := p.snapshot.Peek()
	if staleSnap == nil {
		t.Fatal("missing snapshot")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		fresh := takeSnapshot(context.Background(), p.win)
		stillHas := false
		if fresh != nil {
			for _, ref := range fresh.Results {
				if ref.Name == "_1" {
					stillHas = true
					break
				}
			}
		}
		if !stillHas {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	a.insertReference(p, staleSnap, "_1")
	tt.Frame()
	if got := p.draft.String(); got != "" {
		t.Fatalf("expected stale _1 deleted by setTimeout NOT to be inserted, got draft %q", got)
	}

	// 2) Lock _2 as non-configurable -> TurnIndex == 0 but ShowIndex > 0 must still record r.turn > 0
	//    and expose the historical result inspect button.
	p.consume(console.WindowEvent{
		Type:      console.EventToolCallResult,
		Actor:     "user",
		TurnIndex: 0,
		ShowIndex: 7,
		ToolResult: &agent.ToolCallResultEvent{
			HasResult: true,
			Result:    "archived-only-value",
		},
	})
	tt.Frame()
	var foundRow *row
	for _, r := range p.rows.Peek() {
		if r.kind == "result" && r.turn == 7 {
			foundRow = r
			break
		}
	}
	if foundRow == nil {
		t.Fatalf("expected result row with r.turn == 7 when TurnIndex==0 && ShowIndex==7")
	}
	if err := tt.Click("检查历史结果 结果"); err != nil {
		t.Fatalf("expected historical inspect button for ShowIndex>0 row: %v (texts=%q)", err, tt.Texts())
	}
	tt.Frame()
	if p.historical.Peek() != foundRow {
		t.Fatal("expected historical inspector opened on ShowIndex>0 row")
	}
}

func TestTrace10000RowsProjectionAndRendering(t *testing.T) {
	// Build 10,000 mixed rows including multi-step collapsible trace groups.
	rows := make([]*row, 0, 10001)
	id := 1
	for i := range 2500 {
		cid1 := fmt.Sprintf("c%da", i)
		cid2 := fmt.Sprintf("c%db", i)
		rows = append(rows,
			&row{id: id, kind: "tool", caption: "doro", text: fmt.Sprintf("step(%d)", i), eventID: "call:" + cid1, callID: cid1, status: traceStatusDone, duration: 2 * time.Millisecond},
			&row{id: id + 1, kind: "result", caption: fmt.Sprintf("_%d", i*2+1), text: "ok", callID: cid1},
			&row{id: id + 2, kind: "tool", caption: "doro", text: fmt.Sprintf("verify(%d)", i), eventID: "call:" + cid2, callID: cid2, status: traceStatusDone, duration: 3 * time.Millisecond},
			&row{id: id + 3, kind: "markdown", caption: "doro", live: ui.NewSignal("summary"), done: ui.NewSignal(true)},
		)
		id += 4
	}
	rows = append(rows, &row{id: id, kind: "prompt"})

	start := time.Now()
	items, _, _ := projectDocumentItems(rows, nil)
	elapsed := time.Since(start)
	if len(items) == 0 {
		t.Fatal("empty projection")
	}
	if elapsed > 250*time.Millisecond {
		t.Fatalf("10k-row projection too slow: %v", elapsed)
	}

	// Verify MyGo virtual list mounts & renders 10k mixed rows smoothly (timing
	// starts BEFORE p.rows.Set so synchronous reactive updates are included).
	a, tt := fixture(t)
	p := a.active()
	frameStart := time.Now()
	p.rows.Set(rows)
	p.number = id
	tt.Frame()
	if frameDur := time.Since(frameStart); frameDur > 2*time.Second {
		t.Fatalf("10k-row load + first frame too slow: %v", frameDur)
	}
}

func assertProjectionMatchesFresh(t *testing.T, p *sheet, step string) {
	t.Helper()
	gotItems := p.projectedItems()
	gotGroups := p.cachedGroups
	gotFailures := p.cachedFailures

	wantItems, wantGroups, wantFailures := projectDocumentItems(p.rows.Peek(), p.traceExpanded)
	if !reflect.DeepEqual(gotItems, wantItems) {
		t.Fatalf("%s: projectedItems mismatch:\ngot  (%d): %+v\nwant (%d): %+v", step, len(gotItems), gotItems, len(wantItems), wantItems)
	}
	if !reflect.DeepEqual(gotGroups, wantGroups) {
		t.Fatalf("%s: cachedGroups mismatch:\ngot  (%d keys): %+v\nwant (%d keys): %+v", step, len(gotGroups), gotGroups, len(wantGroups), wantGroups)
	}
	if len(gotFailures) != len(wantFailures) || (len(gotFailures) > 0 && !reflect.DeepEqual(gotFailures, wantFailures)) {
		t.Fatalf("%s: cachedFailures mismatch:\ngot:  %+v\nwant: %+v", step, gotFailures, wantFailures)
	}
}

func TestIncrementalProjectionEquivalence(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()
	nextID := p.number
	newRow := func(r *row) *row {
		nextID++
		r.id = nextID
		p.number = nextID
		return r
	}

	assertProjectionMatchesFresh(t, p, "initial")

	// Start a turn via real submit so prompt pop + input + busy are exercised.
	p.draft.Set("1 + 1")
	a.submit(p)
	assertProjectionMatchesFresh(t, p, "after submit")
	waitIdle(t, tt, p)
	assertProjectionMatchesFresh(t, p, "after finish")

	// Simulate an active run with busy tail and mixed beforeBusy / beforeTail mutations.
	p.popTailKind("prompt")
	assertProjectionMatchesFresh(t, p, "pop prompt")
	p.append("question", "user", "run multi-step tools")
	assertProjectionMatchesFresh(t, p, "append question")
	p.append("busy", "", "")
	assertProjectionMatchesFresh(t, p, "append busy")

	// Single tool step (renders raw) -> outcome -> second tool step (collapses into traceGroup)
	// -> failure outcome -> third tool step -> detached log (breaks span) -> markdown.
	p.beforeBusy(newRow(&row{kind: "tool", caption: "doro", text: "step1()", eventID: "call:eq1", callID: "eq1", status: traceStatusRunning}))
	assertProjectionMatchesFresh(t, p, "beforeBusy tool1")

	p.beforeBusy(newRow(&row{kind: "result", caption: "_1", text: "ok1", callID: "eq1", turn: 1}))
	assertProjectionMatchesFresh(t, p, "beforeBusy result1")

	p.beforeBusy(newRow(&row{kind: "tool", caption: "doro", text: "step2()", eventID: "call:eq2", callID: "eq2", status: traceStatusFailed}))
	assertProjectionMatchesFresh(t, p, "beforeBusy tool2 (group collapse)")

	// Batch two beforeBusy mutations before projecting.
	p.beforeBusy(newRow(&row{kind: "error", caption: "错误", text: "boom", callID: "eq2"}))
	p.beforeBusy(newRow(&row{kind: "tool", caption: "doro", text: "step3()", eventID: "call:eq3", callID: "eq3", status: traceStatusDone}))
	assertProjectionMatchesFresh(t, p, "batched beforeBusy error+tool3")

	// Asynchronous view row via beforeTail breaks the trace span.
	p.beforeTail(newRow(&row{kind: "view", caption: "视图", text: "async view"}))
	assertProjectionMatchesFresh(t, p, "beforeTail view")

	// Another standalone error and markdown row.
	p.beforeBusy(newRow(&row{kind: "error", caption: "错误", text: "turn err", detached: true}))
	assertProjectionMatchesFresh(t, p, "beforeBusy detached error")
	p.beforeBusy(newRow(&row{kind: "markdown", caption: "doro", live: ui.NewSignal("done"), done: ui.NewSignal(true)}))
	assertProjectionMatchesFresh(t, p, "beforeBusy markdown")

	// Toggle trace group open/closed (traceRev bump -> full rebuild).
	p.toggleTraceOpen("group:call:eq1", true)
	assertProjectionMatchesFresh(t, p, "toggleTraceOpen true")
	p.toggleTraceOpen("group:call:eq1", false)
	assertProjectionMatchesFresh(t, p, "toggleTraceOpen false")

	// Jump to failed step uses projectedItems cache cleanly.
	if !a.jumpToFailedStep(p, "") {
		t.Fatal("expected jumpToFailedStep to locate failure")
	}
	assertProjectionMatchesFresh(t, p, "after jumpToFailedStep")

	// Environment rebuild (noteRebuild -> full rebuild fallback).
	p.noteRebuild(2)
	assertProjectionMatchesFresh(t, p, "after noteRebuild")

	// Simulate finish (pop busy, append prompt) and insertNoteBeforePrompt.
	p.run.Set(&execution{done: make(chan struct{}), stopping: ui.NewSignal(false)})
	p.finish(console.SubmitOutcome{}, nil)
	assertProjectionMatchesFresh(t, p, "after explicit finish")

	p.insertNoteBeforePrompt("恢复", "restored note")
	assertProjectionMatchesFresh(t, p, "after insertNoteBeforePrompt")

	p.beforeTail(newRow(&row{kind: "form", caption: "表单", text: "settled form"}))
	assertProjectionMatchesFresh(t, p, "after beforeTail form before prompt")

	// Direct p.rows.Set replacement (must fall back to full rebuild).
	directRows := []*row{
		newRow(&row{kind: "tool", caption: "doro", text: "d1()", eventID: "call:d1", callID: "d1", status: traceStatusDone}),
		newRow(&row{kind: "tool", caption: "doro", text: "d2()", eventID: "call:d2", callID: "d2", status: traceStatusFailed}),
		newRow(&row{kind: "error", caption: "错误", text: "d2 err", callID: "d2"}),
		newRow(&row{kind: "busy"}),
	}
	p.rows.Set(directRows)
	assertProjectionMatchesFresh(t, p, "after direct rows.Set")

	// Direct p.rows.Set followed immediately by beforeBusy (without intermediate projectedItems).
	otherDirect := []*row{
		newRow(&row{kind: "note", caption: "提示", text: "replaced"}),
		newRow(&row{kind: "busy"}),
	}
	p.rows.Set(otherDirect)
	p.beforeBusy(newRow(&row{kind: "tool", caption: "doro", text: "afterReplace()", eventID: "call:ar1", callID: "ar1", status: traceStatusDone}))
	assertProjectionMatchesFresh(t, p, "direct rows.Set + beforeBusy")

	// Direct in-place overwrite of the trailing element followed by p.rows.Set(rows)
	// must invalidate the cache and rebuild instead of returning a stale slice.
	inPlace := p.rows.Peek()
	inPlace[len(inPlace)-1] = newRow(&row{kind: "error", caption: "错误", text: "in-place tail overwrite"})
	p.rows.Set(inPlace)
	assertProjectionMatchesFresh(t, p, "after direct in-place tail overwrite")

	// Direct truncation via p.rows.Set.
	cur := p.rows.Peek()
	p.rows.Set(cur[:1])
	assertProjectionMatchesFresh(t, p, "after direct truncation")

	// Direct nil clear via p.rows.Set(nil).
	p.rows.Set(nil)
	assertProjectionMatchesFresh(t, p, "after direct rows.Set(nil)")
}

func TestTailInsertionAmortizedReallocation(t *testing.T) {
	const count = 1000
	const maxReallocs = 25 // O(log N) growth; capacity clamping would cause ~1000 reallocations.

	checkReallocs := func(name, tailKind string, insert func(p *sheet, id int)) {
		t.Helper()
		p := newSheetShell("realloc-"+name, nil, "realloc", titleDefault, stateHot)
		p.rows.Set([]*row{{id: 1, kind: tailKind}})
		p.number = 1

		var prevPtr **row
		reallocs := 0
		for i := range count {
			insert(p, i+2)
			rs := p.rows.Peek()
			if len(rs) != i+2 {
				t.Fatalf("%s: expected len %d, got %d", name, i+2, len(rs))
			}
			if rs[len(rs)-1].kind != tailKind {
				t.Fatalf("%s: trailing row kind changed to %q", name, rs[len(rs)-1].kind)
			}
			if prevPtr != nil && &rs[0] != prevPtr {
				reallocs++
			}
			prevPtr = &rs[0]
		}
		if reallocs > maxReallocs {
			t.Fatalf("%s: expected O(log N) (<= %d) backing-array reallocations for %d inserts, got %d", name, maxReallocs, count, reallocs)
		}
	}

	checkReallocs("beforeBusy", "busy", func(p *sheet, id int) {
		p.beforeBusy(&row{id: id, kind: "log", caption: "日志", text: "line"})
	})
	checkReallocs("beforeTail", "prompt", func(p *sheet, id int) {
		p.beforeTail(&row{id: id, kind: "note", caption: "提示", text: "note"})
	})
	checkReallocs("insertNoteBeforePrompt", "prompt", func(p *sheet, _ int) {
		p.insertNoteBeforePrompt("恢复", "restored")
	})

	// Verify popping the trailing indicator preserves spare capacity and clears the popped slot for GC.
	p := newSheetShell("pop-gc", nil, "pop", titleDefault, stateHot)
	backing := make([]*row, 3, 16)
	backing[0] = &row{id: 1, kind: "note", text: "a"}
	backing[1] = &row{id: 2, kind: "note", text: "b"}
	backing[2] = &row{id: 3, kind: "prompt"}
	p.rows.Set(backing)
	p.popTailKind("prompt")
	after := p.rows.Peek()
	if len(after) != 2 {
		t.Fatalf("expected len 2 after popTailKind, got %d", len(after))
	}
	if cap(after) != 16 {
		t.Fatalf("expected popTailKind to preserve capacity 16, got %d", cap(after))
	}
	if backing[2] != nil {
		t.Fatalf("expected popped pointer slot to be cleared to nil for GC")
	}
}
