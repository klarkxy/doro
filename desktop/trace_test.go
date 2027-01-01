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
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/receipts"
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

	// Pure multi-step Agent chain collapses by default to a lightweight summary row showing
	// step count, executor, failure indicator + jump, duration, and result indices.
	if !tt.HasText("执行了 3 步 JavaScript") || !tt.HasText("doro ×3") || !tt.HasText("✗ 1 处失败") || !tt.HasText("查看错误") || !tt.HasText("_1, _3") {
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
	if err := tt.Click("执行了 3 步 JavaScript doro ×3"); err != nil {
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
	if err := tt.Focus("执行了 3 步 JavaScript doro ×3"); err != nil {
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

func TestPermissionDenyInvalidatesCachedTracePrefix(t *testing.T) {
	a, _ := fixture(t)
	p := a.active()

	p.popTailKind("prompt")
	p.append("question", "user", "run two steps and deny second")
	p.append("busy", "", "")

	// Step 1 starts and completes.
	p.consume(console.WindowEvent{
		Type:      console.EventToolCallStart,
		Actor:     "doro",
		Code:      "step1()",
		Timestamp: time.Now().Add(-50 * time.Millisecond),
		ToolCall:  &agent.ToolCallStartEvent{CallID: "deny-c1"},
	})
	p.consume(console.WindowEvent{
		Type: console.EventToolCallResult,
		ToolResult: &agent.ToolCallResultEvent{
			CallID:    "deny-c1",
			HasResult: true,
			Result:    "ok",
		},
		Duration: 10 * time.Millisecond,
	})

	// Step 2 starts and remains running while waiting on permission.
	p.consume(console.WindowEvent{
		Type:      console.EventToolCallStart,
		Actor:     "doro",
		Code:      "step2()",
		Timestamp: time.Now().Add(-25 * time.Millisecond),
		ToolCall:  &agent.ToolCallStartEvent{CallID: "deny-c2"},
	})

	// Append a non-exec boundary row so the 2-step trace group moves into the
	// cached prefix strictly before tailRowStart.
	p.consume(console.WindowEvent{
		Type:   console.EventSystemNotice,
		Notice: "span boundary",
	})

	p.projectedItems()
	assertProjectionMatchesFresh(t, p, "before permission deny")

	var groupID string
	for id := range p.cachedGroups {
		groupID = id
		break
	}
	if groupID == "" {
		t.Fatal("expected a cached trace group before permission deny")
	}
	if p.tailRowStart <= 0 || p.tailRowStart >= len(p.rows.Peek()) {
		t.Fatalf("expected tailRowStart inside rows after trace group, got tailRowStart=%d len=%d", p.tailRowStart, len(p.rows.Peek()))
	}
	beforeGroup := p.cachedGroups[groupID]
	if beforeGroup.status != traceStatusRunning {
		t.Fatalf("expected cached group status %q before deny, got %q", traceStatusRunning, beforeGroup.status)
	}
	if len(beforeGroup.canceledIndices) != 0 {
		t.Fatalf("expected 0 canceled steps before deny, got %d", len(beforeGroup.canceledIndices))
	}

	revBefore := p.traceRev.Peek()

	// Deny permission for the running step in the cached prefix.
	p.consume(console.WindowEvent{
		Type: console.EventPermissionReply,
		PermissionReply: &agent.PermissionReplyEvent{
			CallID:   "deny-c2",
			Decision: agent.PermissionDeny,
		},
	})

	if p.traceRev.Peek() <= revBefore {
		t.Fatalf("expected traceRev to increment on PermissionDeny (before=%d, after=%d)", revBefore, p.traceRev.Peek())
	}

	p.projectedItems()
	assertProjectionMatchesFresh(t, p, "after permission deny on cached prefix")

	afterGroup := p.cachedGroups[groupID]
	if afterGroup == nil {
		t.Fatalf("expected trace group %q after permission deny", groupID)
	}
	if afterGroup.status != traceStatusCanceled {
		t.Fatalf("expected group status %q after deny, got %q", traceStatusCanceled, afterGroup.status)
	}
	if len(afterGroup.canceledIndices) != 1 {
		t.Fatalf("expected 1 canceled step after deny, got %d", len(afterGroup.canceledIndices))
	}
	if len(afterGroup.steps) < 2 {
		t.Fatalf("expected at least 2 steps in trace group, got %d", len(afterGroup.steps))
	}
	if afterGroup.steps[1].status != traceStatusCanceled {
		t.Fatalf("expected step 2 status %q after deny, got %q", traceStatusCanceled, afterGroup.steps[1].status)
	}
	if afterGroup.steps[1].duration <= 0 {
		t.Fatalf("expected step 2 duration > 0 after deny, got %v", afterGroup.steps[1].duration)
	}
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

func TestLightweightJSThreeAdditionsHeightAndNoCardChrome(t *testing.T) {
	a, err := newWorkspace(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	// Match #7 baseline client area (1144x741), default font 15, dark theme, pure JS mode.
	tt := ui.NewTester(a.view, 1144, 741)
	t.Cleanup(tt.Close)
	tt.SetDark(true)
	tt.Advance(250 * time.Millisecond)

	p := a.active()
	if got := a.font.Peek(); got != 15 {
		t.Fatalf("expected default font 15, got %d", got)
	}

	runLine(t, tt, p, "1+2")
	runLine(t, tt, p, "3+4")
	runLine(t, tt, p, "5+6")
	tt.Advance(200 * time.Millisecond)

	// 1. Projection contract: ZERO trace groups / trace cards for human JS!
	items, groups, failures := projectDocumentItems(p.rows.Peek(), p.traceExpanded)
	if len(groups) != 0 {
		t.Fatalf("human JS must never auto-group into trace cards, got %d groups", len(groups))
	}
	if len(failures) != 0 {
		t.Fatalf("expected 0 failures for 3 additions, got %d", len(failures))
	}
	for _, it := range items {
		if it.kind != docItemRow {
			t.Fatalf("human JS projected non-row item kind=%v key=%q", it.kind, it.key)
		}
	}

	// 2. Each expression appears ONLY ONCE and is immediately followed by its result.
	//    Zero permanent card/toolbar/status/duration/_n chrome when idle.
	texts := tt.Texts()
	countExact := func(target string) int {
		n := 0
		for _, s := range texts {
			if s == target {
				n++
			}
		}
		return n
	}
	for _, expr := range []string{"1+2", "3+4", "5+6"} {
		// Note: window auto-title may mirror the first expression "1+2" in the header/sidebar,
		// so verify occurrences inside the transcript region via Find + row counts below,
		// and verify no duplicate expression inside the document rows.
		if expr != "1+2" && countExact(expr) != 1 {
			t.Fatalf("expected expression %q to appear exactly once, got %d in %q", expr, countExact(expr), texts)
		}
	}
	for _, forbidden := range []string{"执行轨迹", "步骤 1", "步骤 2", "步骤 3", "javascript", "已完成"} {
		if tt.HasText(forbidden) {
			t.Fatalf("idle lightweight JS transcript leaked forbidden chrome %q in %q", forbidden, texts)
		}
	}
	// Verify idle transcript renders NO visible text nodes for _1/_2/_3, duration, or toolbar text
	// (and historical rows do not repeat "user  JS ›"; the single active prompt belongs to #450).
	userJSCount := 0
	for _, info := range tt.AccessAll() {
		if strings.Contains(info.Name, "user  JS") {
			userJSCount++
		}
		if info.Role == ui.RoleButton {
			continue
		}
		for _, forbidden := range []string{"_1", "_2", "_3", "复制代码", "已完成", "步骤 1", "javascript"} {
			if info.Name == forbidden {
				t.Fatalf("idle transcript rendered forbidden visible text %q (role=%v)", info.Name, info.Role)
			}
		}
	}
	if userJSCount > 1 {
		t.Fatalf("historical JS rows must not render permanent 'user  JS', saw %d occurrences", userJSCount)
	}

	// 3. Measure exact vertical span of the 3-addition history at 1144x741 font 15.
	//    Locate the last "1+2" (inside document, after header/sidebar title) via 3/3+4/7/5+6/11 bounds.
	r3, ok3 := tt.Find("3")
	rExpr2, okE2 := tt.Find("3+4")
	r7, ok7 := tt.Find("7")
	rExpr3, okE3 := tt.Find("5+6")
	r11, ok11 := tt.Find("11")
	if !ok3 || !okE2 || !ok7 || !okE3 || !ok11 {
		t.Fatalf("missing rendered addition rows: 3=%v 3+4=%v 7=%v 5+6=%v 11=%v texts=%q", ok3, okE2, ok7, okE3, ok11, texts)
	}
	if !(r3.Y < rExpr2.Y && rExpr2.Y < r7.Y && r7.Y < rExpr3.Y && rExpr3.Y < r11.Y) {
		t.Fatalf("rows not in strict top-to-bottom order: 3=%v 3+4=%v 7=%v 5+6=%v 11=%v", r3, rExpr2, r7, rExpr3, r11)
	}
	// Each turn spans (rExpr3.Y - rExpr2.Y) including inter-row spacing; 3 full turns =
	// top of turn 1 (rExpr2.Y - turnStep) to bottom of turn 3 (r11.Y + r11.H + 2px bottom pad).
	turnStep := rExpr3.Y - rExpr2.Y
	turn1Top := rExpr2.Y - turnStep
	totalHistoryHeight := (r11.Y + r11.H + 2) - turn1Top
	t.Logf("3-addition layout at 1144x741 font=15: turnStep=%.1fpx lineH=%.1fpx totalHistoryHeight=%.1fpx (target <=180px)",
		turnStep, r11.H, totalHistoryHeight)
	if totalHistoryHeight > 180 {
		t.Fatalf("3-addition history height %.1fpx exceeds <=180px target!", totalHistoryHeight)
	}
	capture(t, tt, "repl02-three-additions-dark")

	// 4. Cross-line text selection & copy (Cmd+A + Cmd+C) and extractReadableDocumentText
	//    must contain exact reading order with ZERO UI control labels.
	readable := extractReadableDocumentText(p.rows.Peek(), p)
	wantReadable := "1+2\n3\n3+4\n7\n5+6\n11"
	if readable != wantReadable {
		t.Fatalf("extractReadableDocumentText = %q, want %q", readable, wantReadable)
	}
	tt.ClickCount(ui.Point{X: r11.X + 2, Y: r11.Y + r11.H/2}, 1)
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Key(ui.Cmd, ui.KeyC)
	tt.Frame()
	clip := tt.Clipboard()
	for _, token := range []string{"1+2", "3", "3+4", "7", "5+6", "11"} {
		if !strings.Contains(clip, token) {
			t.Fatalf("clipboard missing %q: %q", token, clip)
		}
	}
	for _, chrome := range []string{"复制代码", "复制到提示符", "复制输出", "检查历史结果", "查看执行详情", "已完成", "步骤 1", "javascript", "user  JS", "_1", "›"} {
		if strings.Contains(clip, chrome) {
			t.Fatalf("clipboard leaked UI chrome %q: %q", chrome, clip)
		}
	}

	// 5. Font scaling up (15 -> 24) must expand row heights dynamically without clipping or overlap.
	a.font.Set(24)
	tt.Advance(200 * time.Millisecond)
	rExpr2Big, okE2Big := tt.Find("3+4")
	r7Big, ok7Big := tt.Find("7")
	rExpr3Big, okE3Big := tt.Find("5+6")
	r11Big, ok11Big := tt.Find("11")
	if !okE2Big || !ok7Big || !okE3Big || !ok11Big {
		t.Fatalf("missing rows after scaling font to 24")
	}
	if r11Big.H <= r11.H || r11Big.H < 24 {
		t.Fatalf("font 24 row height did not grow cleanly (possible clipping): font15=%.1f font24=%.1f", r11.H, r11Big.H)
	}
	if rExpr2Big.Y+rExpr2Big.H > r7Big.Y+1 || r7Big.Y+r7Big.H > rExpr3Big.Y+1 || rExpr3Big.Y+rExpr3Big.H > r11Big.Y+1 {
		t.Fatalf("rows overlapped at font=24: 3+4=%v 7=%v 5+6=%v 11=%v", rExpr2Big, r7Big, rExpr3Big, r11Big)
	}
}

func TestLightweightJSHoverContextMenuAndInspector(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()

	// Run a first line to claim auto-title so "20 + 22" appears uniquely in the transcript.
	runLine(t, tt, p, "1 + 1")
	runLine(t, tt, p, "20 + 22")
	tt.Advance(150 * time.Millisecond)

	// Idle state: no permanent _2 or duration text in transcript.
	if tt.HasExactText("_2") {
		t.Fatalf("expected _2 hidden when idle, got %q", tt.Texts())
	}

	// Record bounds before hover to verify hover overlay takes ZERO extra vertical height.
	beforeExpr, okE := tt.Find("20 + 22")
	beforeRes, okR := tt.Find("42")
	if !okE || !okR {
		t.Fatalf("missing expression or result row: %q", tt.Texts())
	}

	// Hovering expression row reveals _2 metadata without changing row height or shifting result Y.
	if err := tt.Hover("20 + 22"); err != nil {
		t.Fatalf("hover expression: %v", err)
	}
	tt.Frame()
	if !tt.HasExactText("_2") {
		t.Fatalf("expected _2 metadata visible on hover, got %q", tt.Texts())
	}
	capture(t, tt, "repl02-hover-overlay")
	afterExpr, _ := tt.Find("20 + 22")
	afterRes, _ := tt.Find("42")
	if afterExpr.H != beforeExpr.H || afterRes.Y != beforeRes.Y {
		t.Fatalf("hover overlay shifted vertical layout: before=(expr=%v res=%v) after=(expr=%v res=%v)", beforeExpr, beforeRes, afterExpr, afterRes)
	}

	// Right-click context menu on expression row exposes copy, draft backfill, inspect, and _2 metadata.
	if err := tt.RightClick("20 + 22"); err != nil {
		t.Fatalf("right-click expression: %v", err)
	}
	tt.Frame()
	menuItems := tt.Menu()
	for _, want := range []string{"复制代码", "回填到提示符", "检查结果 _2", "引用结果 _2"} {
		found := false
		for _, item := range menuItems {
			if item == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expression context menu missing %q, got %v", want, menuItems)
		}
	}
	if err := tt.ChooseMenuItem("回填到提示符"); err != nil {
		t.Fatalf("choose 回填到提示符: %v", err)
	}
	tt.Frame()
	if got := p.draft.String(); got != "20 + 22" {
		t.Fatalf("context menu backfill failed: draft=%q", got)
	}
	p.draft.Reset("")
	tt.Frame()

	// Right-click context menu on result row opens Inspector with historical output + backfill.
	if err := tt.RightClick("42"); err != nil {
		t.Fatalf("right-click result: %v", err)
	}
	tt.Frame()
	if err := tt.ChooseMenuItem("在检查器中查看"); err != nil {
		t.Fatalf("choose 在检查器中查看: %v", err)
	}
	tt.Advance(200 * time.Millisecond)
	if !tt.HasText("历史输出 _2") || !tt.HasText("回填到提示符") || !tt.HasText("插入历史编号") {
		t.Fatalf("inspector missing expected lightweight JS details: %q", tt.Texts())
	}
}

func TestLightweightJSMultilineErrorsCancelAndLongLogs(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()

	// 1. Multi-line JS code with aligned continuation glyph (·) and clean copy.
	multi := "const x = 10\nconst y = 32\nx + y"
	runLine(t, tt, p, multi)
	if !tt.HasExactText("42") {
		t.Fatalf("expected multiline result 42, got %q", tt.Texts())
	}
	if !tt.HasExactText("·") {
		t.Fatalf("expected continuation glyph · for multiline JS, got %q", tt.Texts())
	}
	b42, ok := tt.Find("42")
	if !ok {
		t.Fatal("missing 42 bounds")
	}
	tt.ClickCount(ui.Point{X: b42.X + 2, Y: b42.Y + b42.H/2}, 1)
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Key(ui.Cmd, ui.KeyC)
	tt.Frame()
	clip := tt.Clipboard()
	if !strings.Contains(clip, "const x = 10") || !strings.Contains(clip, "const y = 32") || !strings.Contains(clip, "x + y") {
		t.Fatalf("multiline copy lost lines: %q", clip)
	}
	if strings.Contains(clip, "·") || strings.Contains(clip, "›") {
		t.Fatalf("multiline copy included gutter glyphs: %q", clip)
	}

	// 2. Inline error is immediately visible and indexed by failedCount / jumpToFailedStep.
	a.focus()
	tt.Frame()
	runLine(t, tt, p, `throw new Error("inline-repl-boom")`)
	if !tt.HasText("inline-repl-boom") {
		t.Fatalf("expected inline error visible immediately, got %q", tt.Texts())
	}
	if got := a.failedCount(p); got != 1 {
		t.Fatalf("expected failedCount=1 for standalone JS error, got %d", got)
	}
	if !a.jumpToFailedStep(p, "") {
		t.Fatal("expected jumpToFailedStep to locate standalone JS error")
	}
	tt.Frame()
	if !strings.HasPrefix(p.focusedFailure.Peek(), "row:") {
		t.Fatalf("expected focusedFailure on standalone row:*, got %q", p.focusedFailure.Peek())
	}

	// 3. Canceled human JS row renders visibly inline and is NOT counted as a failure.
	p.beforeTail(&row{id: 901, kind: "error", caption: "错误", text: "执行已取消", canceled: true})
	tt.Frame()
	if !tt.HasText("执行已取消") {
		t.Fatalf("expected canceled message visible inline, got %q", tt.Texts())
	}
	if got := a.failedCount(p); got != 1 {
		t.Fatalf("canceled row must not increment failedCount, got %d", got)
	}

	// 4. Long logs render bounded inline with expand action.
	var logBuf strings.Builder
	for i := range 400 {
		fmt.Fprintf(&logBuf, "log-line-%03d\n", i)
	}
	p.beforeTail(&row{id: 902, kind: "log", caption: "日志", text: logBuf.String()})
	tt.Frame()
	if !tt.HasText("长日志已折叠（共 400 行）") {
		t.Fatalf("expected bounded long log notice, got %q", tt.Texts())
	}
	if err := tt.Click("展开更多日志"); err != nil {
		t.Fatalf("click expand long log: %v", err)
	}
	tt.Frame()
	if !tt.HasText("log-line-399") {
		t.Fatalf("expected expanded long log to include final line, got %q", tt.Texts())
	}

	// 5. Mixed human JS + multi-step Agent tool chain + Agent Deep View card:
	//    Human JS stays standalone; Agent multi-step chain groups; Agent card breaks group.
	card := p.resultCard(map[string]any{
		"deepui": map[string]any{
			"title": "内联图表",
			"view": map[string]any{
				"type": "metric", "label": "总数", "value": "10",
			},
		},
	})
	mixed := []*row{
		{id: 1, kind: "input", caption: "user", text: "1+2", eventID: "exec:1", status: traceStatusDone},
		{id: 2, kind: "result", caption: "_1", text: "3", parentEventID: "exec:1", turn: 1},
		{id: 3, kind: "input", caption: "user", text: "3+4", eventID: "exec:3", status: traceStatusDone},
		{id: 4, kind: "result", caption: "_2", text: "7", parentEventID: "exec:3", turn: 2},
		{id: 5, kind: "tool", caption: "doro", text: "stepA()", eventID: "call:a", callID: "a", status: traceStatusDone},
		{id: 6, kind: "result", caption: "_3", text: "A", callID: "a", turn: 3},
		{id: 7, kind: "tool", caption: "doro", text: "stepB()", eventID: "call:b", callID: "b", status: traceStatusDone},
		{id: 8, kind: "result", caption: "_4", text: "B", callID: "b", turn: 4},
		{id: 9, kind: "tool", caption: "doro", text: "renderCard()", eventID: "call:c", callID: "c", status: traceStatusDone},
		{id: 10, kind: "result", caption: "_5", text: "card", callID: "c", turn: 5, card: card},
	}
	items, groups, _ := projectDocumentItems(mixed, nil)
	if len(groups) != 1 {
		t.Fatalf("expected exactly 1 Agent trace group (excluding human JS and Deep View step), got %d", len(groups))
	}
	if groups["group:call:a"] == nil || len(groups["group:call:a"].steps) != 2 {
		t.Fatalf("expected group:call:a with 2 non-card Agent steps, got %+v", groups)
	}
	// First 4 items must be the 4 human JS raw rows; item 4 is the Agent trace summary; items 5-6 are the Deep View step rows.
	if len(items) != 7 || items[0].kind != docItemRow || items[3].kind != docItemRow || items[4].kind != docItemTraceSummary || items[5].kind != docItemRow || items[6].kind != docItemRow {
		t.Fatalf("unexpected mixed projection layout: %+v", items)
	}
}

func TestTraceDisplayBudgetsAndStrictNonMergingBoundaries(t *testing.T) {
	makeLines := func(n int) string {
		lines := make([]string, n)
		for i := range n {
			lines[i] = fmt.Sprintf("const v%d = %d", i, i)
		}
		return strings.Join(lines, "\n")
	}

	// 1. Single short Agent JS step at exact display budget (15 code lines, 20 log lines, 20 result lines)
	//    MUST stay inline (zero trace group!).
	atBudget := []*row{
		{id: 1, kind: "tool", caption: "doro", text: makeLines(traceSingleStepCodeFoldLines), eventID: "call:ok1", callID: "ok1", status: traceStatusDone},
		{id: 2, kind: "log", caption: "日志", text: makeLines(traceSingleStepOutFoldLines), callID: "ok1"},
		{id: 3, kind: "result", caption: "_1", text: makeLines(traceSingleStepOutFoldLines), callID: "ok1", turn: 1},
	}
	itemsAt, groupsAt, _ := projectDocumentItems(atBudget, nil)
	if len(groupsAt) != 0 || len(itemsAt) != 3 {
		t.Fatalf("single short Agent step at exact budget must render inline: groups=%d items=%d", len(groupsAt), len(itemsAt))
	}

	// 2. Single long Agent JS step exceeding code budget (16 lines) -> collapses to 1-step summary!
	overCode := []*row{
		{id: 1, kind: "tool", caption: "doro", text: makeLines(traceSingleStepCodeFoldLines + 1), eventID: "call:lc1", callID: "lc1", status: traceStatusDone},
		{id: 2, kind: "result", caption: "_1", text: "ok", callID: "lc1", turn: 1},
	}
	itemsLC, groupsLC, _ := projectDocumentItems(overCode, nil)
	if len(groupsLC) != 1 || len(itemsLC) != 1 || itemsLC[0].kind != docItemTraceSummary {
		t.Fatalf("single Agent step with %d code lines must collapse: groups=%d items=%+v", traceSingleStepCodeFoldLines+1, len(groupsLC), itemsLC)
	}

	// 3. Single long Agent JS step exceeding output budget (21 log lines or 21 result lines) -> collapses!
	overOut := []*row{
		{id: 1, kind: "tool", caption: "doro", text: "dump()", eventID: "call:lo1", callID: "lo1", status: traceStatusDone},
		{id: 2, kind: "result", caption: "_1", text: makeLines(traceSingleStepOutFoldLines + 1), callID: "lo1", turn: 1},
	}
	itemsLO, groupsLO, _ := projectDocumentItems(overOut, nil)
	if len(groupsLO) != 1 || len(itemsLO) != 1 || itemsLO[0].kind != docItemTraceSummary {
		t.Fatalf("single Agent step with %d result lines must collapse: groups=%d items=%+v", traceSingleStepOutFoldLines+1, len(groupsLO), itemsLO)
	}

	// 4. Strict non-merging boundaries:
	//    - Different authors (doro vs gemini)
	//    - Different VM generation
	//    - User question
	//    - Approval note ("授权") & approval form ("form")
	//    - Deep View row ("view")
	rows := []*row{
		// doro step 1 followed by gemini step 2 -> different authors MUST NOT merge!
		{id: 1, kind: "tool", caption: "doro", text: "a()", eventID: "call:b1", callID: "b1", sessionID: "s1", vmGeneration: 1, floorDepth: 1, status: traceStatusDone},
		{id: 2, kind: "tool", caption: "gemini", text: "b()", eventID: "call:b2", callID: "b2", sessionID: "s1", vmGeneration: 1, floorDepth: 1, status: traceStatusDone},
		// Approval note separates gemini b2 from gemini b3 -> MUST NOT merge!
		{id: 3, kind: "note", caption: "授权", text: "已拒绝该宿主操作。", callID: "b2"},
		{id: 4, kind: "tool", caption: "gemini", text: "c()", eventID: "call:b3", callID: "b3", sessionID: "s1", vmGeneration: 1, floorDepth: 1, status: traceStatusDone},
		// Approval form separates b3 from b4 -> MUST NOT merge!
		{id: 5, kind: "form", caption: "表单", text: "确认写入"},
		{id: 6, kind: "tool", caption: "gemini", text: "d()", eventID: "call:b4", callID: "b4", sessionID: "s1", vmGeneration: 1, floorDepth: 1, status: traceStatusDone},
		// User question separates b4 from b5 -> MUST NOT merge!
		{id: 7, kind: "question", caption: "user", text: "继续吗？"},
		{id: 8, kind: "tool", caption: "gemini", text: "e()", eventID: "call:b5", callID: "b5", sessionID: "s1", vmGeneration: 1, floorDepth: 1, status: traceStatusDone},
		// Deep View row separates b5 from b6 -> MUST NOT merge!
		{id: 9, kind: "view", caption: "视图", text: "chart"},
		{id: 10, kind: "tool", caption: "gemini", text: "f()", eventID: "call:b6", callID: "b6", sessionID: "s1", vmGeneration: 1, floorDepth: 1, status: traceStatusDone},
		// VM generation bump separates b6 (gen 1) from b7 (gen 2) -> MUST NOT merge!
		{id: 11, kind: "tool", caption: "gemini", text: "g()", eventID: "call:b7", callID: "b7", sessionID: "s1", vmGeneration: 2, floorDepth: 1, status: traceStatusDone},
	}
	itemsBound, groupsBound, _ := projectDocumentItems(rows, nil)
	if len(groupsBound) != 0 {
		t.Fatalf("expected 0 merged groups across author/approval/question/view/VM boundaries, got %d: %+v", len(groupsBound), groupsBound)
	}
	if len(itemsBound) != len(rows) {
		t.Fatalf("expected all %d rows to stay standalone, got %d", len(rows), len(itemsBound))
	}
}

func TestTraceCollapsedImpactsJumpToDiffAndErrorPreservesFocusAndContext(t *testing.T) {
	var modelCalls int
	client := llm.NewMockClient(
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			modelCalls++
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "ok"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "ok", StopReason: llm.StopReasonEndTurn}, nil
		},
	)
	a, tt := agentFixture(t, "mock", client)
	p := a.active()
	switchMode(t, tt, p, false)

	diffs := []filediff.FileDiff{
		{ID: "d1", Path: "src/app.go", ChangeType: "modified", Additions: 5, Deletions: 2, Unified: "--- a/src/app.go\n+++ b/src/app.go\n@@ -1 +1 @@\n-old\n+new\n", CanUndo: true},
		{ID: "d2", Path: "src/old.go", ChangeType: "deleted", Additions: 0, Deletions: 10, Unified: "--- a/src/old.go\n+++ /dev/null\n", CanUndo: true},
	}
	step1Receipts := &receipts.TurnSummary{
		Total:        2,
		Completed:    2,
		MutatedPaths: []string{"src/app.go", "src/old.go"},
		Items: []receipts.Receipt{
			{ID: "r1", Kind: receipts.KindFSEdit, Status: receipts.StatusCompleted, Mutating: true, Target: "src/app.go", Diff: &receipts.DiffStat{ChangeType: "modified", Additions: 5, Deletions: 2}},
			{ID: "r2", Kind: receipts.KindFSRemove, Status: receipts.StatusCompleted, Mutating: true, Target: "src/old.go", Diff: &receipts.DiffStat{ChangeType: "deleted", Deletions: 10}},
		},
	}

	p.rows.Set([]*row{
		{id: 1, kind: "tool", caption: "doro", text: "editFiles()", eventID: "call:m1", callID: "m1", status: traceStatusDone, duration: 20 * time.Millisecond, turnLabel: "_1", receipts: step1Receipts, fileDiffs: diffs},
		{id: 2, kind: "result", caption: "_1", text: "[truncated]\npreview-only-long-output", callID: "m1", turn: 1},
		{id: 3, kind: "tool", caption: "doro", text: "canceledTask()", eventID: "call:m2", callID: "m2", status: traceStatusCanceled, duration: 5 * time.Millisecond},
		{id: 4, kind: "error", caption: "错误", text: "执行已取消", callID: "m2", canceled: true},
		{id: 5, kind: "tool", caption: "doro", text: "runTests()", eventID: "call:m3", callID: "m3", status: traceStatusFailed, duration: 30 * time.Millisecond},
		{id: 6, kind: "error", caption: "错误", text: "Error: 2 tests failed in calc_test.go", callID: "m3"},
		{id: 7, kind: "prompt"},
	})
	p.number = 7
	tt.Frame()

	// Focus active prompt editor, set draft text, and place cursor mid-draft (offset 7).
	a.focus()
	p.draft.Set("keep my cursor here")
	st := p.editors[p.draft]
	if st == nil {
		t.Fatal("missing active prompt editor state")
	}
	st.Select(7, 7)
	tt.Frame()
	if !st.Focused() || st.Cursor() != 7 {
		t.Fatalf("expected active editor focused at cursor 7, got focused=%v cursor=%d", st.Focused(), st.Cursor())
	}

	// 1. Even while collapsed, file writes/deletes, cancellations, and failures MUST stay visibly surfaced!
	for _, want := range []string{
		"执行了 3 步 JavaScript",
		"✓ 变更了 2 个文件（含 1 删除）",
		"查看变更",
		"⊘ 1 步已取消",
		"✗ 1 处失败",
		"查看错误",
	} {
		if !tt.HasText(want) {
			t.Fatalf("collapsed trace summary missing visible impact %q, got: %q", want, tt.Texts())
		}
	}

	// 2. Expanding & collapsing trace group MUST preserve active editor focus, cursor position, draft,
	//    and MUST NOT execute JS or call the model!
	turnsBefore := p.win.Record().Len()
	if err := tt.Click("执行了 3 步 JavaScript doro ×3"); err != nil {
		t.Fatalf("expand trace group: %v", err)
	}
	tt.Frame()
	if !st.Focused() || st.Cursor() != 7 || p.draft.String() != "keep my cursor here" {
		t.Fatalf("expanding trace lost editor focus/cursor/draft: focused=%v cursor=%d draft=%q", st.Focused(), st.Cursor(), p.draft.String())
	}
	// Long truncated result inside expanded step 1 must show clear `_1` retrieval hint!
	if !tt.HasText("长结果可用 _1 取完整值，或 session.show(1) 回看") {
		t.Fatalf("expected _1 retrieval hint on truncated result in expanded trace step, got: %q", tt.Texts())
	}

	// Collapse back -> still preserves focus & cursor & zero execution!
	if err := tt.Click("执行了 3 步 JavaScript doro ×3"); err != nil {
		t.Fatalf("collapse trace group: %v", err)
	}
	tt.Frame()
	if !st.Focused() || st.Cursor() != 7 || p.draft.String() != "keep my cursor here" {
		t.Fatalf("collapsing trace lost editor focus/cursor/draft: focused=%v cursor=%d draft=%q", st.Focused(), st.Cursor(), p.draft.String())
	}
	if p.win.Record().Len() != turnsBefore || modelCalls != 0 {
		t.Fatalf("trace toggle executed code or called model: turns=%d->%d modelCalls=%d", turnsBefore, p.win.Record().Len(), modelCalls)
	}

	// 3. Clicking "查看错误" expands the group and jumps directly to the failed step!
	if err := tt.Click("查看错误"); err != nil {
		t.Fatalf("click 查看错误: %v", err)
	}
	tt.Frame()
	if got := p.focusedFailure.Peek(); got != "call:m3" {
		t.Fatalf("expected focusedFailure=call:m3 after clicking 查看错误, got %q", got)
	}
	if !p.traceExpanded["group:call:m1"] || !tt.HasText("Error: 2 tests failed in calc_test.go") {
		t.Fatalf("clicking 查看错误 did not expand and reveal failed step: %q", tt.Texts())
	}

	// 4. Clicking "查看变更" opens the diff panel directly on src/app.go without altering user draft!
	if err := tt.Click("查看变更 变更了 2 个文件（含 1 删除）"); err != nil {
		t.Fatalf("click 查看变更: %v", err)
	}
	tt.Advance(200 * time.Millisecond)
	if !a.right.Peek() || a.panel.Peek() != a.preview.panel {
		t.Fatalf("clicking 查看变更 did not open diff panel: right=%v panel=%v", a.right.Peek(), a.panel.Peek())
	}
	if !tt.HasText("src/app.go") || !tt.HasText("本次变更（2 个文件）") {
		t.Fatalf("diff panel did not display traced file changes: %q", tt.Texts())
	}
	if p.draft.String() != "keep my cursor here" || p.win.Record().Len() != turnsBefore || modelCalls != 0 {
		t.Fatalf("jumping to diff mutated draft or re-ran code: draft=%q turns=%d modelCalls=%d", p.draft.String(), p.win.Record().Len(), modelCalls)
	}
}
