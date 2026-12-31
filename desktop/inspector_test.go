package main

import (
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/doro/internal/window"
)

func TestJSCompletionKeys(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()
	runLine(t, tt, p, `const students = [{name:"Ada", age:36}]; students.length`)
	if p.snapshot.Peek() == nil {
		t.Fatal("no snapshot")
	}
	tt.Type("students[0].na")
	tt.Key(0, ui.KeyTab)
	tt.Advance(200 * time.Millisecond)
	capture(t, tt, "completion-menu")
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if p.run.Peek() != nil || p.draft.String() != "students[0].name" {
		t.Fatalf("accepted? %q, %q", p.draft.String(), tt.Texts())
	}
	tt.Key(0, ui.KeyEnter)
	waitIdle(t, tt, p)
	if !tt.HasText("Ada") {
		t.Fatal(tt.Texts())
	}
	tt.Type("session.st")
	tt.Key(0, ui.KeyTab)
	tt.Advance(300 * time.Millisecond)
	if !tt.HasText("session.status") {
		t.Fatal(tt.Texts())
	}
	tt.Key(0, ui.KeyTab)
	tt.Frame()
	if p.draft.String() != "session.status" {
		t.Fatal(p.draft.String())
	}
}

func TestNativeInspection(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()
	runLine(t, tt, p, `const sample = {name:"Beijing", count:42}; sample.count`)
	runLine(t, tt, p, `const records = Array.from({length: 105}, (_,i)=>({id:i})); records.length`)
	tt.Key(ui.Cmd, ui.KeyJ)
	tt.Advance(400 * time.Millisecond)
	capture(t, tt, "inspector")
	if !tt.HasText("查看 sample") {
		t.Fatalf("panel: %q", tt.Texts())
	}
	if err := tt.Click("查看 sample"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(400 * time.Millisecond)
	capture(t, tt, "preview")
	if !tt.HasText("Beijing") {
		t.Fatalf("tree: %q", tt.Texts())
	}
	if err := tt.Click("插入变量"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if p.draft.String() != "sample" {
		t.Fatalf("draft %q", p.draft.String())
	}
	if err := tt.Click("返回变量列表"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if err := tt.Click("查看 records"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(300 * time.Millisecond)
	if err := tt.Click("下一页"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(300 * time.Millisecond)
	capture(t, tt, "page-two")
	if !tt.HasText("41–80 / 105") {
		t.Fatal(tt.Texts())
	}
}

func TestLookupNeverExecutesAndUsesPublicMetadata(t *testing.T) {
	a, tt := agentFixture(t, "mock", mockAgent())
	p := a.active()
	switchMode(t, tt, p, false)
	runLine(t, tt, p, `let reads=0; const obj={get danger(){reads++;return 7}}; const 中文={字段:42}; 42`)
	snap := p.snapshot.Peek()
	if snap == nil {
		t.Fatal("missing snapshot")
	}
	for src, want := range map[string]string{"exec.ru": "run", "中文.字": "字段", "session.st": "status", "require(\"f": "fs", "rea": "reads", "_": "_"} {
		_, opts := completions(&snap.Inspection, src)
		ok := false
		for _, o := range opts {
			if o.Label == want {
				ok = true
				if src == "exec.ru" && !strings.Contains(o.Detail, "exec.run") {
					t.Fatalf("missing signature %+v", o)
				}
			}
		}
		if !ok {
			t.Errorf("%q lacking %s, got %+v", src, want, opts)
		}
	}
	for _, src := range []string{"obj.", "getData().", "中文[reads++].", "fs.read('file')."} {
		if _, opts := completions(&snap.Inspection, src); len(opts) > 0 {
			t.Fatalf("%q unsafe completion %v", src, opts)
		}
	}
	runLine(t, tt, p, "reads")
	if !tt.HasExactText("0") {
		t.Fatal("reading a value evaluated a getter")
	}
	runLine(t, tt, p, "session.reset()")
	a.insertReference(p, snap, "中文")
	if p.draft.String() != "" || p.matches(snap) {
		t.Fatal("expired binding still usable")
	}
}

func TestPages(t *testing.T) {
	v, from, to, n := valuePage(make([]any, 105), 2)
	if len(v.(map[string]any)) != 25 || from != 80 || to != 105 || n != 105 {
		t.Fatal("wrong last page")
	}
	if _, ok := findVariable(&window.Inspection{}, "x"); ok {
		t.Fatal("empty catalog")
	}
}

func TestDesktopInspectorGetterPreviewZeroSideEffects(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()

	runLine(t, tt, p, `let getterCalls = 0; const dangerous = { get boom() { getterCalls++; return "triggered"; } }; const nested = { ok: 1, sub: { get trap() { getterCalls++; return 2; } } }; const proxied = new Proxy({}, { get() { getterCalls++; return 1; }, ownKeys() { getterCalls++; return []; } }); 123`)

	// Open the Inspector panel and inspect each getter/proxy variable.
	tt.Key(ui.Cmd, ui.KeyJ)
	tt.Advance(400 * time.Millisecond)

	for _, name := range []string{"dangerous", "nested", "proxied"} {
		if err := tt.Click("查看 " + name); err != nil {
			t.Fatalf("click inspect %s: %v (texts=%q)", name, err, tt.Texts())
		}
		tt.Advance(250 * time.Millisecond)
		if !tt.HasText("仅显示类型。该值超出预览范围，或无法安全读取。") {
			t.Fatalf("expected safe unavailable preview notice for %s, got: %q", name, tt.Texts())
		}
		if err := tt.Click("返回变量列表"); err != nil {
			t.Fatalf("return from %s detail: %v", name, err)
		}
		tt.Frame()
	}

	// Verify ZERO getter or proxy traps were invoked in the live VM.
	a.focus()
	tt.Frame()
	runLine(t, tt, p, `getterCalls`)
	if !tt.HasExactText("0") {
		t.Fatalf("desktop inspector triggered JS getter side effect! texts=%q", tt.Texts())
	}
}

func TestDesktopInspectorHistoryDetailLogsDurationBackfillAndHint(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()

	// Run a JS expression that logs output and returns a long (>20-line) result.
	runLine(t, tt, p, `console.log("inspect-log-line-1"); console.log("inspect-log-line-2"); Array.from({length: 28}, (_, i) => "row-" + i).join("\n")`)
	tt.Advance(200 * time.Millisecond)

	var inputRow, resultRow *row
	for _, r := range p.rows.Peek() {
		if r.kind == "input" {
			inputRow = r
		}
		if r.kind == "result" {
			resultRow = r
		}
	}
	if inputRow == nil || resultRow == nil {
		t.Fatalf("expected input and result rows, got input=%v result=%v", inputRow, resultRow)
	}

	// Open Inspector directly on the execution row.
	p.historical.Set(inputRow)
	a.showInspector()
	tt.Advance(300 * time.Millisecond)

	// Inspector must preserve _1 binding, duration, logs, copy buttons, backfill, and _1 retrieval hint!
	for _, want := range []string{
		"执行详情 _1",
		"编号 _1",
		"耗时",
		"inspect-log-line-1",
		"inspect-log-line-2",
		"复制代码",
		"复制输出",
		"复制日志",
		"回填到提示符",
		"插入 _1",
		"完整结果可通过 _1 或 session.show(1) 取回",
	} {
		if !tt.HasText(want) {
			t.Fatalf("inspector historyDetail missing %q, got: %q", want, tt.Texts())
		}
	}

	// Backfill copies code into draft without mutating history or auto-submitting.
	rowsBefore := len(p.rows.Peek())
	if err := tt.Click("回填代码到提示符"); err != nil {
		t.Fatalf("click backfill: %v", err)
	}
	tt.Frame()
	if !strings.Contains(p.draft.String(), "inspect-log-line-1") {
		t.Fatalf("expected draft refilled with code, got %q", p.draft.String())
	}
	if p.run.Peek() != nil || len(p.rows.Peek()) != rowsBefore {
		t.Fatalf("backfill must not auto-submit or mutate history")
	}
}
