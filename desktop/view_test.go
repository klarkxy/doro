package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/desktop/internal/deepview"
	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/llm"
)

const viewSetup = `const days = ["周一","周二","周三","周四","周五"]; const visits = [12,19,15,30,24];`
const plotJS = `({deepui:{title:"本周访问量",view:{type:"chart",kind:"line",categories:days,series:[{name:"访问",values:visits}],unit:"次"}}})`
const viewLang = `title = "本周访问量"
root = Stack([Row([total,average]),trend])
total = Metric("总访问",sum(visit),"次")
average = Metric("日均访问",mean(visit),"次")
visit = [12,19,15,30,24]
trend = Chart("bar", ["周一","周二","周三","周四","周五"],[Series("访问",visit)],"次")`

func clickCard(t *testing.T, tt *ui.Tester, label string) {
	t.Helper()
	if err := tt.Click(label); err != nil {
		t.Fatalf("%s: %v %.800s", label, err, strings.Join(tt.Texts(), " "))
	}
	tt.Advance(250 * time.Millisecond)
}

func TestNativeDeepViewResult(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()
	runLine(t, tt, p, viewSetup)
	runLine(t, tt, p, plotJS)
	tt.Advance(time.Second)
	if !tt.HasExactText("本周访问量") {
		t.Fatalf("no native plot: %.1200s", strings.Join(tt.Texts(), " "))
	}
	capture(t, tt, "chart")
	clickCard(t, tt, "下一个数据点")
	if !tt.HasText("周一 · 访问 12 次") {
		t.Fatal(tt.Texts())
	}
	clickCard(t, tt, "查看数据")
	capture(t, tt, "chart-data")
	clickCard(t, tt, "复制为 Markdown 表格")
	if !strings.Contains(tt.Clipboard(), "| 周四 | 30 |") {
		t.Fatal(tt.Clipboard())
	}
	clickCard(t, tt, "返回图表")
	if !tt.HasText("周一 · 访问 12 次") {
		t.Fatal("selection lost")
	}
	clickCard(t, tt, "查看原文")
	if tt.HasText("查看数据") {
		t.Fatal("source switch did not work")
	}
	clickCard(t, tt, "返回视图")
	tt.SetDark(true)
	tt.Advance(time.Second)
	capture(t, tt, "chart-dark")
	tt.Resize(500, 690)
	tt.Advance(400 * time.Millisecond)
	capture(t, tt, "chart-small")
	if p.run.Peek() != nil || len(p.history) != 2 {
		t.Fatal("card executed code")
	}
}

func TestNativeDeepViewStream(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()
	// Match the active worker's document: streaming rows replace the
	// prompt and are inserted immediately before its busy indicator.
	p.rows.Set(nil)
	p.append("busy", "", "")
	feed := func(text string) {
		p.consume(console.WindowEvent{Type: console.EventTextDelta, Text: text})
		tt.Advance(250 * time.Millisecond)
	}
	feed("工作日访问情况\n\n```deepui\n")
	feed("title = \"本周访问量\"\n")
	if !tt.HasText("正在接收数据视图") {
		t.Fatal(tt.Texts())
	}
	feed(strings.SplitN(viewLang, "\n", 2)[1] + "\n")
	feed("```\n\n")
	tt.Advance(650 * time.Millisecond)
	p.list.ScrollToEnd()
	tt.Advance(250 * time.Millisecond)
	if !tt.HasText("总访问") || !tt.HasText("日均访问") {
		t.Fatalf("stream did not materialize: %.800s", strings.Join(tt.Texts(), " "))
	}
	clickCard(t, tt, "下一个数据点")
	feed("周四最高。")
	p.endStream()
	tt.Advance(450 * time.Millisecond)
	if !tt.HasText("周一 · 访问 12 次") {
		t.Fatalf("selection lost on finalization %q", tt.Texts())
	}
	capture(t, tt, "stream-chart")
	next, button := tt.Find("下一个数据点")
	after, label := tt.Find("周四最高。")
	if !button || !label || next.Y+next.H > after.Y {
		t.Fatalf("chart overlaps following text: %v vs %v", next, after)
	}
	totals, _ := tt.Find("总访问")
	avg, _ := tt.Find("日均访问")
	if totals.Y != avg.Y || totals.X >= avg.X {
		t.Fatalf("wide metric row: %v %v", totals, avg)
	}
	tt.Resize(520, 900)
	tt.Advance(400 * time.Millisecond)
	capture(t, tt, "stream-small")
	totals, _ = tt.Find("总访问")
	avg, _ = tt.Find("日均访问")
	if totals.Y >= avg.Y {
		t.Fatalf("narrow metric stack: %v %v", totals, avg)
	}
}

func TestDeepViewFallback(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()
	for _, src := range []string{"```deepui\nroot = Text(42)", "\n```deepui\nroot = Text(exit())\n```\n"} {
		p.consume(console.WindowEvent{Type: console.EventTextDelta, Text: src})
		p.endStream()
		tt.Advance(350 * time.Millisecond)
	}
	if tt.HasText("查看原文") || tt.HasText("正在接收数据视图") {
		t.Fatal("an incomplete fence rendered as a card")
	}
	if p.win.Record().Len() != 0 {
		t.Fatal("executed a fence")
	}
	if p.resultCard(map[string]any{"type": "chart"}) != nil {
		t.Fatal("unmarked result consumed")
	}
	redact := strings.NewReplacer("12345678", "***", "hide-me", "***").Replace
	for _, code := range []string{`root = Metric("X",12340000 + 5678)`, `root=Text("hide\u002dme")`} {
		card, err := deepview.Parse(code)
		if err != nil || card.Visible(redact) {
			t.Fatal("unsafe card", err)
		}
	}
	runLine(t, tt, p, "2+2")
	if !tt.HasExactText("4") {
		t.Fatal("unable to continue")
	}
}

func TestNativeTableOrderAndCopy(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()
	runLine(t, tt, p, `({deepui:{title:"对照",view:{type:"table",columns:[{key:"n",label:"访问"}],rows:[[12],[3],[100]],sortable:true}}})`)
	tt.Advance(350 * time.Millisecond)
	var v *cardView
	for _, r := range p.rows.Peek() {
		if r.card != nil {
			v = r.card
		}
	}
	if v == nil {
		t.Fatal("missing native table")
	}
	v.state(&v.card.View).sort.Set(ui.SortOrder{Column: "n"})
	tt.Advance(180 * time.Millisecond)
	clickCard(t, tt, "复制为 Markdown 表格")
	if !strings.HasSuffix(tt.Clipboard(), "| 3 |\n| 12 |\n| 100 |") {
		t.Fatal("wrong numeric order", tt.Clipboard())
	}
}

func TestChartFollowupDraft(t *testing.T) {
	a, tt := agentFixture(t, "mock", mockAgent())
	p := a.active()
	tt.Type("保留问题")
	switchMode(t, tt, p, false)
	runLine(t, tt, p, viewSetup)
	runLine(t, tt, p, plotJS)
	tt.Type("visits[1]")
	tt.Advance(450 * time.Millisecond)
	clickCard(t, tt, "下一个数据点")
	clickCard(t, tt, "追问数据点")
	if !p.ai.Peek() || !strings.Contains(p.draft.String(), "保留问题\n") || !strings.Contains(p.draft.String(), "访问 12 次") || p.alternate.String() != "visits[1]" || p.run.Peek() != nil {
		t.Fatal("follow-up lost the existing draft or sent it")
	}
}

func TestLocalMagpieChart(t *testing.T) {
	model := os.Getenv("DORO_GUI_TEST_MAGPIE_MODEL")
	if model == "" {
		t.Skip("opt-in local Flash interaction")
	}
	runPlotFlow(t, model, nil)
}

func TestMockChart(t *testing.T) {
	data, _ := json.Marshal(map[string]string{"code": plotJS})
	client := llm.NewMockClient(
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			call := llm.ToolCall{ID: "plot-1", Name: "run_code", Arguments: data}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "完成"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "完成", StopReason: llm.StopReasonEndTurn}, nil
		})
	runPlotFlow(t, "mock", client)
}

func runPlotFlow(t *testing.T, model string, client llm.Client) {
	a, tt := agentFixture(t, model, client)
	p := a.active()
	switchMode(t, tt, p, false)
	runLine(t, tt, p, viewSetup)
	switchMode(t, tt, p, true)
	tt.Type("只调用一次 run_code，必须逐字执行这一行代码，不传 inputs，不能更改任何字符，然后只回答完成。\n" + plotJS)
	tt.Key(ui.Cmd, ui.KeyEnter)
	awaitUI(t, tt, p, func() bool { return p.waiting.Peek() != nil })
	req := p.waiting.Peek()
	if req.confirm == nil || strings.TrimSpace(req.confirm.Code) != plotJS || len(req.confirm.Inputs) != 0 {
		req.decide(false)
		t.Fatal("refused request different from the fixed chart expression")
	}
	req.decide(true)
	awaitUI(t, tt, p, func() bool { return p.run.Peek() == nil })
	tt.Advance(time.Second)
	if !tt.HasExactText("本周访问量") || p.lastEnd == nil || p.lastEnd.StopReason != agent.StopCompleted {
		t.Fatalf("no chart or failed reply: %.900s", strings.Join(tt.Texts(), " "))
	}
	clickCard(t, tt, "下一个数据点")
	capture(t, tt, "agent-chart")
	clickCard(t, tt, "追问数据点")
	if !strings.Contains(p.draft.String(), "访问 12 次") || p.run.Peek() != nil {
		t.Fatal("follow-up draft")
	}
	switchMode(t, tt, p, false)
	runLine(t, tt, p, "visits.reduce((a,b) => a+b)")
	if !tt.HasExactText("100") {
		t.Fatal("lost window state")
	}
	t.Log("Rendered approved chart from existing arrays, prepared a point follow-up and reused the same data in JS")
}
func TestDeepViewReview(t *testing.T) {
	const src = "root=Text(42)\n"
	if hasDeepFence("## deepui 说明") || !hasDeepFence("> ~~~deepui\n> root=Text(42)\n> ~~~") {
		t.Fatal("wrong markdown detection")
	}
	if fenceSlot("> ~~~deepui\n> root=Text(42)\n> ~~~", 1, src) != 1 || fenceSlot("- card\n\n  ~~~deepui\n  root=Text(42)\nprose\n~~~js\n2\n~~~", 3, src) != 0 {
		t.Fatal("mismatched closing fence")
	}
	if fenceSlot("简介\n\n```deepui\nroot=Text(42)\n```\n", 3, src) != 1 {
		t.Fatal("unstable slot")
	}
	card, err := deepview.Parse(`root=Chart("line",["A"],[Series("N",[1234])],"5678")`)
	if err != nil {
		t.Fatal(err)
	}
	v := newCard(card, "")
	v.redact = strings.NewReplacer("12345678", "***").Replace
	if strings.Contains(v.safe(pointText(&card.View, 0)), "12345678") {
		t.Fatal("joined point bypassed filter")
	}
	table, err := deepview.Parse(`root=Table([Col("a","甲"),Col("b","乙")],[["**text**","<b>&amp;"]])`)
	if err != nil {
		t.Fatal(err)
	}
	text := tableText(table.View, ui.SortOrder{}, ui.TableLayout{Order: []string{"b", "a"}})
	if !strings.HasPrefix(text, "| 乙 | 甲 |") || strings.Contains(text, "<b>") || strings.Contains(text, "**text**") {
		t.Fatal(text)
	}
}

func TestChartDuringHistoryRecall(t *testing.T) {
	a, tt := agentFixture(t, "mock", mockAgent())
	p := a.active()
	p.history = []string{"old question"}
	p.pos = 1
	tt.Type("unsent")
	p.recall(-1)
	a.askAboutPoint(p, "point")
	if p.draft.String() != "unsent\npoint" || p.run.Peek() != nil {
		t.Fatal("draft overwritten", p.draft.String())
	}
}
func TestFenceBoundaries(t *testing.T) {
	for _, src := range []string{"- ~~~deepui\n  root=Text(42)\n  ~~~", "1. ~~~deepui\n   root=Text(42)\n   ~~~", "~~~deepui\rroot=Text(42)\r~~~"} {
		if !hasDeepFence(src) || fenceSlot(src, 1, "root=Text(42)\n") != 1 {
			t.Fatal(src)
		}
	}
	if fenceSlot("> ~~~deepui\n> root=Text(42)\n~~~\ncode\n~~~", 1, "root=Text(42)\n") != 0 {
		t.Fatal("quote was not closed")
	}
}

func TestDeepViewInlineOrderZoomTableCitationAndRemoval(t *testing.T) {
	a, tt := agentFixture(t, "mock", mockAgent())
	p := a.active()

	// Seed an AI draft and a JS draft in window 1 to verify neither is overwritten.
	tt.Type("已有问题")
	switchMode(t, tt, p, false)
	runLine(t, tt, p, viewSetup)
	runLine(t, tt, p, plotJS)
	// Also render an inline table card in chronological order after the chart.
	runLine(t, tt, p, `({deepui:{title:"服务指标表",view:{type:"table",columns:[{key:"svc",label:"服务"},{key:"qps",label:"QPS"}],rows:[["api",320],["worker",180]]}}})`)
	p.beforeTail(&row{
		id:      999,
		kind:    "markdown",
		caption: "doro",
		live:    ui.NewSignal("结论：周四访问量最高，api 服务 QPS 为 320。"),
		done:    ui.NewSignal(true),
	})
	tt.Type("visits[0] + 1")
	tt.Advance(350 * time.Millisecond)

	// 1. Chronological in-place rendering: chart -> table -> conclusion appear top-to-bottom
	//    inside the main document without forcing the right sidebar open.
	if a.right.Peek() {
		t.Fatal("Deep View must stay inline and not force the right sidebar open")
	}
	bChart, okC := tt.Find("本周访问量")
	bTable, okT := tt.Find("服务指标表")
	bConcl, okM := tt.Find("结论：周四访问量最高，api 服务 QPS 为 320。")
	if !okC || !okT || !okM {
		t.Fatalf("missing inline chronological elements: chart=%v table=%v conclusion=%v texts=%.900s", okC, okT, okM, strings.Join(tt.Texts(), " "))
	}
	if !(bChart.Y < bTable.Y && bTable.Y < bConcl.Y) {
		t.Fatalf("expected strict chronological top-to-bottom order: chart=%v table=%v conclusion=%v", bChart, bTable, bConcl)
	}

	// 2. Inline chart expand / zoom toggle increases rendered vertical span and restores cleanly.
	tt.Resize(1150, 1200)
	tt.Advance(200 * time.Millisecond)
	bTable, _ = tt.Find("服务指标表")
	beforeTableY := bTable.Y
	clickCard(t, tt, "放大图表")
	afterZoomTable, okZ := tt.Find("服务指标表")
	if !okZ || afterZoomTable.Y <= beforeTableY+100 {
		t.Fatalf("expected inline chart zoom to expand chart height: beforeY=%.1f afterY=%.1f", beforeTableY, afterZoomTable.Y)
	}
	clickCard(t, tt, "还原尺寸")
	afterRestoreTable, _ := tt.Find("服务指标表")
	if afterRestoreTable.Y >= afterZoomTable.Y-100 {
		t.Fatalf("expected inline chart restore to shrink back: zoomedY=%.1f restoredY=%.1f", afterZoomTable.Y, afterRestoreTable.Y)
	}

	// 3. Chart point follow-up attaches a removable source chip to THIS window's AI draft,
	//    does NOT auto-send, and does NOT overwrite the JS draft.
	clickCard(t, tt, "下一个数据点")
	clickCard(t, tt, "追问数据点")
	tt.Advance(200 * time.Millisecond)
	if !p.ai.Peek() || p.run.Peek() != nil {
		t.Fatalf("expected AI draft focused without auto-sending: ai=%v running=%v", p.ai.Peek(), p.run.Peek() != nil)
	}
	if p.alternate.String() != "visits[0] + 1" {
		t.Fatalf("JS draft was overwritten: %q", p.alternate.String())
	}
	if len(p.draftCitationsList()) != 1 || !tt.HasText("移除来源 周一 · 访问 12 次") && !tt.HasText("图表 · 本周访问量 · 周一 · 访问 12 次") {
		t.Fatalf("expected removable chart source chip: cites=%+v texts=%.900s", p.draftCitationsList(), strings.Join(tt.Texts(), " "))
	}

	// 4. Table row click + follow-up attaches a second removable source chip.
	clickCard(t, tt, "api")
	if !tt.HasText("已选行：服务 api，QPS 320") {
		t.Fatalf("clicking table cell did not select row: %.900s", strings.Join(tt.Texts(), " "))
	}
	clickCard(t, tt, "追问表格行")
	tt.Advance(200 * time.Millisecond)
	if len(p.draftCitationsList()) != 2 || !strings.Contains(p.draft.String(), "服务 api") {
		t.Fatalf("expected table row citation appended: cites=%+v draft=%q", p.draftCitationsList(), p.draft.String())
	}

	// 5. Removing one source chip strips ONLY that citation line while keeping user's own AI draft & other chip.
	clickCard(t, tt, "移除来源 周一 · 访问 12 次")
	if len(p.draftCitationsList()) != 1 {
		t.Fatalf("expected 1 citation remaining after removal, got %+v", p.draftCitationsList())
	}
	if !strings.Contains(p.draft.String(), "已有问题") || strings.Contains(p.draft.String(), "访问 12 次") || !strings.Contains(p.draft.String(), "服务 api") {
		t.Fatalf("removing chart citation corrupted AI draft: %q", p.draft.String())
	}
	if p.alternate.String() != "visits[0] + 1" {
		t.Fatalf("removing citation affected JS draft: %q", p.alternate.String())
	}

	// 6. Cross-window isolation: opening a second window must have zero citations or draft leakage.
	if err := a.addSheet(); err != nil {
		t.Fatal(err)
	}
	tt.Advance(250 * time.Millisecond)
	w2 := a.active()
	if w2 == p {
		t.Fatal("failed to switch to second window")
	}
	if len(w2.draftCitationsList()) != 0 || w2.draft.String() != "" {
		t.Fatalf("citations leaked to second window: cites=%+v draft=%q", w2.draftCitationsList(), w2.draft.String())
	}
}

func TestDeepViewSnapshotDistinctFromLiveVMSameNameVariable(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()

	// VM generation 1: define `visits` and render a chart snapshot.
	runLine(t, tt, p, viewSetup)
	runLine(t, tt, p, plotJS)
	tt.Advance(300 * time.Millisecond)

	// Reset VM (generation 1 -> 2) and redefine `visits` with completely different values.
	runLine(t, tt, p, `session.reset()`)
	runLine(t, tt, p, `const visits = [999, 888, 777, 666, 555]; visits[0]`)
	tt.Advance(350 * time.Millisecond)
	if !tt.HasExactText("999") {
		t.Fatalf("expected live VM visits[0] == 999, texts=%.900s", strings.Join(tt.Texts(), " "))
	}

	// Old chart MUST clearly display historical snapshot badge and retain its captured value (12),
	// NEVER accidentally reading the newly defined live VM variable `visits` (999).
	if !tt.HasText("历史快照 · VM 代次 1") {
		t.Fatalf("expected historical snapshot badge distinguishing old chart from live VM: %.1000s", strings.Join(tt.Texts(), " "))
	}
	clickCard(t, tt, "下一个数据点")
	if !tt.HasText("周一 · 访问 12 次") {
		t.Fatalf("old chart failed to retain frozen snapshot value 12: %.1000s", strings.Join(tt.Texts(), " "))
	}
	if tt.HasText("周一 · 访问 999 次") {
		t.Fatal("old chart mistakenly bound to newly defined live VM variable visits!")
	}
}
