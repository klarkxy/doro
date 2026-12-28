package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/cli"
	"github.com/klarkxy/doro/internal/llm"
)

const fullCollabFormJS = `const formAns = await ask_view({title:"确认倍率",view:{type:"stack",children:[{type:"number",id:"factor",label:"倍率",value:2,min:1,max:10},{type:"submit",id:"ok",label:"确认"}]}}); formAns`

func runFullCollaborationFlow(t *testing.T, model string, client llm.Client) {
	t.Helper()
	root := t.TempDir()
	projA := filepath.Join(root, "project-alpha")
	projB := filepath.Join(root, "project-beta")
	home := filepath.Join(root, "home")
	layoutPath := filepath.Join(root, "state", "layout.json")
	for _, d := range []string{projA, projB, home} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	cfg := filepath.Join(home, "test.json")
	cfgData, err := json.Marshal(map[string]any{
		"protocol": "openai",
		"model":    model,
		"base_url": "http://127.0.0.1:3425/v1",
		"models":   []string{model, "mock-alt"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, cfgData, 0o600); err != nil {
		t.Fatal(err)
	}

	openWithHome := func(dir, lpath string) (*workspace, error) {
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
		}, "--config", cfg, "--workdir", dir, "--max-steps", "4", "--max-duration", "90s", "--max-tool-calls", "4", "--confine-workdir")
		return workspaceWith(dir, lpath, open)
	}

	a, err := openWithHome(projA, layoutPath)
	if err != nil {
		t.Fatal(err)
	}
	closedFirst := false
	t.Cleanup(func() {
		if !closedFirst {
			a.close()
		}
	})
	tt := ui.NewTester(a.view, 1240, 820)
	t.Cleanup(tt.Close)
	tt.Advance(300 * time.Millisecond)

	// 1) Human prepares JS data in project-alpha.
	w1 := a.active()
	if w1.ai.Peek() {
		switchMode(t, tt, w1, false)
	}
	runLine(t, tt, w1, viewSetup)

	// 2) AI analyzes shared JS data & renders Deep View chart.
	switchMode(t, tt, w1, true)
	plotPrompt := "只调用一次 run_code，不要传 inputs，必须逐字执行下面这一行代码，不能修改任何字符，拿到结果后只回复完成：\n" + plotJS
	w1.draft.Set(plotPrompt)
	tt.Frame()
	a.submit(w1)
	awaitUI(t, tt, w1, func() bool { return w1.waiting.Peek() != nil })
	req1 := w1.waiting.Peek()
	if req1.confirm == nil || strings.TrimSpace(req1.confirm.Code) != plotJS || len(req1.confirm.Inputs) != 0 {
		req1.decide(false)
		t.Fatal("refused unexpected chart tool request (code mismatch)")
	}
	req1.decide(true)
	awaitUI(t, tt, w1, func() bool { return w1.run.Peek() == nil })
	tt.Advance(600 * time.Millisecond)
	if !tt.HasExactText("本周访问量") || w1.lastEnd == nil || w1.lastEnd.StopReason != agent.StopCompleted {
		t.Fatalf("expected chart card rendered: %.900s", strings.Join(tt.Texts(), " "))
	}

	// 3) Human clicks chart data point & triggers follow-up without auto-sending or touching JS draft.
	switchMode(t, tt, w1, false)
	w1.draft.Set("visits.length")
	tt.Frame()
	clickCard(t, tt, "下一个数据点")
	clickCard(t, tt, "追问数据点")
	tt.Frame()
	if !w1.ai.Peek() || !strings.Contains(w1.draft.String(), "访问 12 次") || w1.alternate.String() != "visits.length" || w1.run.Peek() != nil {
		t.Fatalf("chart follow-up draft invariant failed: ai=%v draft=%q alt=%q", w1.ai.Peek(), w1.draft.String(), w1.alternate.String())
	}

	// 4) Human sends follow-up -> Agent invokes structured ask_view form -> Human submits form.
	formPrompt := w1.draft.String() + "\n只调用一次 run_code，不要传 inputs，必须逐字执行下面这一行代码，不能修改任何字符，拿到结果后只回复已确认：\n" + fullCollabFormJS
	w1.draft.Set(formPrompt)
	tt.Frame()
	a.submit(w1)
	awaitUI(t, tt, w1, func() bool { return w1.waiting.Peek() != nil })
	req2 := w1.waiting.Peek()
	if req2.confirm == nil || strings.TrimSpace(req2.confirm.Code) != fullCollabFormJS || len(req2.confirm.Inputs) != 0 {
		req2.decide(false)
		t.Fatal("refused unexpected form tool request (code mismatch)")
	}
	req2.decide(true)
	awaitUI(t, tt, w1, func() bool { return w1.waiting.Peek() != nil && w1.waiting.Peek().viewPrompt != nil })
	tt.Advance(250 * time.Millisecond)
	if !tt.HasText("确认倍率") {
		t.Fatalf("expected structured ask_view form rendered: %.900s", strings.Join(tt.Texts(), " "))
	}
	capture(t, tt, "e2e-collab-form")
	if err := tt.Click("确认"); err != nil {
		t.Fatalf("submit structured form: %v", err)
	}
	awaitUI(t, tt, w1, func() bool { return w1.run.Peek() == nil })
	tt.Advance(400 * time.Millisecond)
	if w1.lastEnd == nil || w1.lastEnd.StopReason != agent.StopCompleted || w1.lastEnd.Error != "" {
		t.Fatalf("form follow-up turn did not complete cleanly: %+v", w1.lastEnd)
	}

	// 5) Human consumes the real JS object returned by ask_view inside the same shared VM.
	switchMode(t, tt, w1, false)
	w1.draft.Reset("")
	runLine(t, tt, w1, `visits.reduce((a, b) => a + b, 0) * formAns.values.factor`)
	if !tt.HasExactText("200") {
		t.Fatalf("expected follow-up JS computation visits*formAns.values.factor == 200, got texts: %.1000s", strings.Join(tt.Texts(), " "))
	}

	// 6) Open second project (project-beta) and verify strict workspace/VM isolation.
	projBRec := a.ensureProject(projB, nil)
	if err := a.addSheetInProject(projBRec.ID); err != nil {
		t.Fatalf("add project-beta sheet: %v", err)
	}
	tt.Advance(250 * time.Millisecond)
	w2 := a.active()
	if w2.ai.Peek() {
		switchMode(t, tt, w2, false)
	}
	runLine(t, tt, w2, `typeof visits`)
	if !tt.HasText("undefined") {
		t.Fatalf("project-beta leaked visits variable from project-alpha: %.800s", strings.Join(tt.Texts(), " "))
	}

	// 7) Archive w1, close workspace, reopen from layout.json, and selectively restore `visits`.
	w1ID := w1.id
	if err := a.archiveSheet(w1ID); err != nil {
		t.Fatalf("archive w1: %v", err)
	}
	tt.Advance(200 * time.Millisecond)
	a.close()
	closedFirst = true

	a2, err := openWithHome(projA, layoutPath)
	if err != nil {
		t.Fatalf("reopen workspace: %v", err)
	}
	t.Cleanup(a2.close)
	tt2 := ui.NewTester(a2.view, 1240, 820)
	t.Cleanup(tt2.Close)
	tt2.Advance(300 * time.Millisecond)

	reopened := a2.sheetByID(w1ID)
	if reopened == nil {
		t.Fatalf("archived window %s missing after restart", w1ID)
	}
	a2.selectWindow(w1ID)
	tt2.Advance(250 * time.Millisecond)
	if err := a2.reopenArchivedSheet(w1ID, []string{"visits"}); err != nil {
		t.Fatalf("reopenArchivedSheet with selective restore: %v", err)
	}
	tt2.Advance(300 * time.Millisecond)
	if reopened.ai.Peek() {
		switchMode(t, tt2, reopened, false)
	}
	runLine(t, tt2, reopened, `visits.reduce((a, b) => a + b, 0)`)
	if !tt2.HasExactText("100") {
		t.Fatalf("expected restored visits sum == 100 after restart/archive recovery, got: %.800s", strings.Join(tt2.Texts(), " "))
	}
	t.Logf("Full collaboration E2E passed (model=%s): chart -> point follow-up -> ask_view form -> JS 200 -> 2-project isolation -> restart & selective restore 100", model)
}

func TestMockFullCollaboration(t *testing.T) {
	plotArgs, _ := json.Marshal(map[string]string{"code": plotJS})
	formArgs, _ := json.Marshal(map[string]string{"code": fullCollabFormJS})
	turn := 0
	client := llm.NewMockClient(
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			turn++
			call := llm.ToolCall{ID: "e2e-plot", Name: agent.DefaultToolName, Arguments: plotArgs}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "完成"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "完成", StopReason: llm.StopReasonEndTurn}, nil
		},
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			call := llm.ToolCall{ID: "e2e-form", Name: agent.DefaultToolName, Arguments: formArgs}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "已确认"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "已确认", StopReason: llm.StopReasonEndTurn}, nil
		},
	)
	runFullCollaborationFlow(t, "mock", client)
}

func TestLocalMagpieFullCollaboration(t *testing.T) {
	model := os.Getenv("DORO_GUI_TEST_MAGPIE_MODEL")
	if model == "" {
		t.Skip("set DORO_GUI_TEST_MAGPIE_MODEL to run live Magpie full collaboration E2E")
	}
	runFullCollaborationFlow(t, model, nil)
}

func TestMixed10000(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()

	// Generate 10,000 mixed rows: code steps, multiline outputs, Markdown, Deep View tables,
	// and collapsible multi-step trace groups.
	const totalRows = 10000
	rows := make([]*row, 0, totalRows+1)
	id := 1
	tableCard := p.resultCard(map[string]any{
		"deepui": map[string]any{
			"title": "批量指标",
			"view": map[string]any{
				"type":    "table",
				"columns": []any{map[string]any{"key": "k", "label": "项"}, map[string]any{"key": "v", "label": "值"}},
				"rows":    []any{[]any{"A", 10}, []any{"B", 20}},
			},
		},
	})
	for len(rows) < totalRows {
		rem := totalRows - len(rows)
		switch (id / 5) % 4 {
		case 0:
			// Collapsible 2-step Agent trace group (4 rows).
			if rem >= 4 {
				c1 := fmt.Sprintf("m%da", id)
				c2 := fmt.Sprintf("m%db", id)
				rows = append(rows,
					&row{id: id, kind: "tool", caption: "doro", text: fmt.Sprintf("const v%d = %d; v%d", id, id, id), eventID: fmt.Sprintf("call:%d:%s", id, c1), callID: c1, status: traceStatusDone, duration: 2 * time.Millisecond},
					&row{id: id + 1, kind: "result", caption: fmt.Sprintf("_%d", id), text: fmt.Sprintf("%d\nline2", id), callID: c1},
					&row{id: id + 2, kind: "tool", caption: "doro", text: fmt.Sprintf("v%d * 2", id), eventID: fmt.Sprintf("call:%d:%s", id+2, c2), callID: c2, status: traceStatusDone, duration: 3 * time.Millisecond},
					&row{id: id + 3, kind: "result", caption: fmt.Sprintf("_%d", id+2), text: fmt.Sprintf("%d", id*2), callID: c2},
				)
				id += 4
				continue
			}
		case 1:
			// Markdown response row.
			rows = append(rows, &row{
				id:      id,
				kind:    "markdown",
				caption: "doro",
				live:    ui.NewSignal(fmt.Sprintf("### 段落 %d\n\n- 要点 A\n- 要点 B (`value=%d`)", id, id)),
				done:    ui.NewSignal(true),
			})
			id++
			continue
		case 2:
			// Deep View table card row.
			rows = append(rows, &row{
				id:      id,
				kind:    "result",
				caption: fmt.Sprintf("_%d", id),
				text:    "table",
				card:    tableCard,
			})
			id++
			continue
		}
		// Multiline JS result / log row.
		rows = append(rows, &row{
			id:      id,
			kind:    "result",
			caption: fmt.Sprintf("_%d", id),
			text:    fmt.Sprintf("multiline-entry-%d\nline-b\nline-c", id),
		})
		id++
	}
	rows = append(rows, &row{id: id, kind: "prompt"})

	runtime.GC()
	var mBefore runtime.MemStats
	runtime.ReadMemStats(&mBefore)

	var peakHeap uint64
	samplePeak := func() {
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		if ms.HeapAlloc > peakHeap {
			peakHeap = ms.HeapAlloc
		}
	}

	firstStart := time.Now()
	p.rows.Set(rows)
	p.number = id
	tt.Frame()
	firstFrame := time.Since(firstStart)
	samplePeak()

	if !p.list.AtEnd() {
		t.Fatal("expected 10,000-row list to start at end")
	}

	// Measure continuous scroll latency across 20 scroll increments.
	scrollSamples := make([]time.Duration, 0, 20)
	for range 20 {
		t0 := time.Now()
		p.list.ScrollBy(-420)
		tt.Frame()
		scrollSamples = append(scrollSamples, time.Since(t0))
		samplePeak()
	}
	slices.Sort(scrollSamples)
	n := len(scrollSamples)
	scrollMedian := (scrollSamples[n/2-1] + scrollSamples[n/2]) / 2
	p95Idx := (n*95+99)/100 - 1
	scrollP95 := scrollSamples[p95Idx]

	// Return to end and measure active prompt input latency (tt.Type already runs a frame).
	a.bottom()
	tt.Frame()
	inStart := time.Now()
	tt.Type("1 + 1")
	inputLatency := time.Since(inStart)
	samplePeak()
	if got := p.draft.String(); got != "1 + 1" {
		t.Fatalf("active prompt did not receive typed input: %q", got)
	}

	// Close tester & workspace (releasing retained UI/VM references) and measure heap release.
	tt.Close()
	a.close()
	rows = nil
	runtime.GC()
	runtime.GC()
	var mAfter runtime.MemStats
	runtime.ReadMemStats(&mAfter)

	t.Logf("TestMixed10000 (%s/%s, %s, %d CPUs): first_frame=%v scroll_median=%v scroll_p95=%v input_latency=%v heap_before=%.1fMiB heap_peak=%.1fMiB heap_after_close=%.1fMiB",
		runtime.GOOS, runtime.GOARCH, runtime.Version(), runtime.NumCPU(),
		firstFrame, scrollMedian, scrollP95, inputLatency,
		float64(mBefore.HeapAlloc)/(1<<20), float64(peakHeap)/(1<<20), float64(mAfter.HeapAlloc)/(1<<20))

	if firstFrame > 3*time.Second {
		t.Fatalf("first frame too slow: %v", firstFrame)
	}
	if scrollP95 > 250*time.Millisecond {
		t.Fatalf("scroll p95 too slow: %v", scrollP95)
	}
	if inputLatency > 250*time.Millisecond {
		t.Fatalf("input latency too slow: %v", inputLatency)
	}
}

func TestThemeAndLayoutShowcase(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "metrics.csv"), []byte("day,visits\nMon,12\nTue,19\nWed,15\nThu,30\nFri,24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := newWorkspace(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	tt := ui.NewTester(a.view, 1280, 800)
	t.Cleanup(tt.Close)
	tt.Advance(250 * time.Millisecond)
	p := a.active()

	// Seed a rich workspace with trace group + Deep View chart + preview file.
	runLine(t, tt, p, viewSetup)
	runLine(t, tt, p, plotJS)
	tt.Advance(500 * time.Millisecond)

	// Open right read-only preview panel and load metrics.csv table before wide screenshots.
	if err := tt.Click("预览"); err != nil {
		t.Fatalf("open read-only preview panel: %v", err)
	}
	tt.Advance(300 * time.Millisecond)
	if err := tt.Click("预览文件 metrics.csv"); err != nil {
		t.Fatalf("open metrics.csv preview: %v", err)
	}
	tt.Advance(300 * time.Millisecond)
	if !tt.HasText("共 5 行 · 2 列") {
		t.Fatalf("expected metrics.csv 5x2 table preview rendered: %.800s", strings.Join(tt.Texts(), " "))
	}
	tt.Resize(1280, 800)
	tt.Advance(300 * time.Millisecond)
	capture(t, tt, "e2e-wide-light")

	// Dark theme + reduced motion verification.
	tt.SetDark(true)
	tt.SetReduceMotion(true)
	tt.Advance(400 * time.Millisecond)
	capture(t, tt, "e2e-wide-dark")

	// Narrow drawer layout verification.
	tt.SetDark(false)
	tt.Resize(620, 540)
	tt.Advance(250 * time.Millisecond)
	tt.Key(ui.Cmd, ui.KeyB)
	tt.Advance(400 * time.Millisecond)
	if !a.drawer.Peek() {
		t.Fatal("expected narrow left drawer to open")
	}
	capture(t, tt, "e2e-narrow-drawer")
}
