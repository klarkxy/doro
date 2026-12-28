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
