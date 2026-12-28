package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/window"
)

func TestCompletionContextsAndBootstrap(t *testing.T) {
	a, tt := agentFixture(t, "mock", mockAgent())
	p := a.active()
	switchMode(t, tt, p, false)
	runLine(t, tt, p, `const किताब={title:1};const child={wrong:1}; const parent={child:{right:2}}; const obj={किताब:2}; 42`)
	check := func(before, want string) {
		t.Helper()
		snap := p.snapshot.Peek()
		if snap == nil {
			t.Fatal("missing snapshot")
		}
		_, opts := completions(&snap.Inspection, before)
		if want == "" && len(opts) == 0 {
			return
		}
		for _, o := range opts {
			if o.Label == want {
				return
			}
		}
		t.Errorf("%q: want %q, got %v", before, want, opts)
	}
	for before, want := range map[string]string{
		"obj.क": "किताब", "किताब.": "title", "parent.child.": "right", "parent. child.": "", "parent./* comment */child.": "",
		"myrequire(\"f": "", "x.require(\"f": "", "// require(\"f": "", "'require(\"f": "", "/*\nrequire(\"f": "", "const m = require('f": "fs",
		"proc": "process", "process.cw": "cwd", "$.pa": "parse", "user.st": "status", "user.na": "name", "doro.na": "name", "p": "pwd", "fs.re": "read",
	} {
		check(before, want)
	}
	for _, name := range []string{"a\u200cb", "a\u200db", "a‿b", "℘name", "a·b", "किताब"} {
		if !identifier(name) {
			t.Errorf("rejected identifier %s", name)
		}
	}
	runLine(t, tt, p, `let hits=0;globalThis.fs=new Proxy({}, {ownKeys(){hits++;return []}}); delete process.cwd; Object.defineProperty($,"parse",{get(){hits++}}); 1`)
	for _, s := range []string{"fs.", "process.cw", "$.pa"} {
		check(s, "")
	}
	runLine(t, tt, p, "hits")
	if !tt.HasExactText("0") {
		t.Fatal("bootstrap inspection caused side effects")
	}
}

func TestCompletionMenuInvalidation(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()
	tt.Type("session.st")
	tt.Key(0, ui.KeyTab)
	tt.Frame()
	for range 3 {
		tt.Key(0, ui.KeyBackspace)
		tt.Frame()
	}
	if p.draft.String() != "session" {
		t.Fatal(p.draft.String())
	}
	tt.Key(0, ui.KeyEnter)
	waitIdle(t, tt, p)
	if len(p.history) != 1 || p.history[0] != "session" {
		t.Fatalf("stale menu accepted %q, history %q", p.draft.String(), p.history)
	}
	tt.Type("session.status")
	p.editors[p.draft].Select(10, 10)
	tt.Key(ui.Cmd, ui.KeySpace)
	tt.Frame()
	if tt.HasExactText("status") {
		t.Fatal("completion opened mid-identifier")
	}
}

func TestStreamedReferenceAndFirstJSInsertion(t *testing.T) {
	client := llm.NewMockClient(func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "confirmed"})
		_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
		return llm.Response{Content: "confirmed", StopReason: llm.StopReasonEndTurn}, nil
	})
	a, tt := agentFixture(t, "mock", client)
	p := a.active()
	tt.Type("hello")
	tt.Key(0, ui.KeyEnter)
	waitIdle(t, tt, p)
	view := p.snapshot.Peek()
	if view == nil || len(view.Results) != 1 || view.Results[0].Name != "_1" {
		t.Fatalf("streamed answer missing: %v", tt.Texts())
	}
	for _, r := range p.rows.Peek() {
		if r.kind == "result" {
			t.Fatal("answer was rendered twice")
		}
	}
	tt.Key(ui.Cmd, ui.KeyJ)
	tt.Advance(300 * time.Millisecond)
	if err := tt.Click("插入 _1"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(300 * time.Millisecond)
	tt.Type(" + 1")
	if p.ai.Peek() || p.draft.String() != "_1 + 1" {
		t.Fatalf("JS insertion: %q", p.draft.String())
	}
}

func TestReferenceRevealsInsertion(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()
	runLine(t, tt, p, "const sample=42;sample")
	tt.Type(strings.Repeat("// long line\n", 120))
	tt.Frame()
	tt.Key(ui.Cmd, ui.KeyHome)
	tt.Advance(200 * time.Millisecond)
	a.insertReference(p, p.snapshot.Peek(), "sample")
	tt.Advance(300 * time.Millisecond)
	st := p.editors[p.draft]
	caret, ok := st.Rect(st.Cursor())
	box := p.list.Bounds()
	y := p.field.Bounds().Y + caret.Y
	if st.Cursor() != 6 || !ok || y < box.Y-1 || y+caret.H > box.Y+box.H+1 {
		t.Fatalf("cursor %d offscreen %v y=%f list=%v", st.Cursor(), caret, y, box)
	}
}

func TestNoOpReusesInspection(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()
	runLine(t, tt, p, "const value=36; value")
	old := p.snapshot.Peek()
	runLine(t, tt, p, "//")
	if p.snapshot.Peek() != old || old == nil {
		t.Fatal("no-op comment triggered a VM read")
	}
}

func TestMiddleOfModule(t *testing.T) {
	view := window.Inspection{Modules: []string{"fs"}}
	if _, opts := completionsAt(&view, "require(\"fs\")", 10); len(opts) != 0 {
		t.Fatal("middle of module", opts)
	}
	if _, opts := completionsAt(&view, "require(\"f\")", 10); len(opts) != 1 {
		t.Fatal("module prefix", opts)
	}
}

func TestHistoricResultSurvivesReset(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()
	runLine(t, tt, p, "21*2")
	if err := tt.Click("检查历史结果 _1"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(250 * time.Millisecond)
	if !tt.HasText("历史输出 _1") || !tt.HasText("插入历史编号") {
		t.Fatal(tt.Texts())
	}
	if err := tt.Click("插入历史编号"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(250 * time.Millisecond)
	if p.draft.String() != "_1" {
		t.Fatal("live history reference missing")
	}
	tt.Key(ui.Cmd, ui.KeyC)
	tt.Frame()
	runLine(t, tt, p, "session.reset()")
	if !tt.HasText("当前快照没有这个编号") || !tt.HasText("历史输出 _1") || tt.HasText("插入历史编号") {
		t.Fatal(tt.Texts())
	}
}
func TestCompletionIgnoresAmbiguousContexts(t *testing.T) {
	view := window.Inspection{Variables: []window.Variable{{Name: "child", Value: map[string]any{"wrong": 1}}, {Name: "process"}}}
	for _, before := range []string{"obj. proc", "obj./* comment */proc", "parent. // note\nchild.", "const x = \"first\\\nproc"} {
		if _, got := completions(&view, before); len(got) != 0 {
			t.Errorf("%q: unexpected %v", before, got)
		}
	}
	if _, got := completions(&view, "// note\nproc"); len(got) == 0 {
		t.Fatal("lost ordinary completion after comment")
	}
	if _, got := completionsAt(&view, `proc\u0065ss`, 4); len(got) != 0 {
		t.Fatal("offered candidate before escaped suffix")
	}
}

func TestCompletionPasteAndComposition(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()
	tt.Type("session.st")
	tt.Key(0, ui.KeyTab)
	tt.Advance(200 * time.Millisecond)
	tt.SetClipboard("atus(); const x = 42; x")
	tt.Key(ui.Cmd, ui.KeyV)
	tt.Frame()
	tt.Key(0, ui.KeyEnter)
	waitIdle(t, tt, p)
	if len(p.history) != 1 || p.history[0] != "session.status(); const x = 42; x" {
		t.Fatalf("pasted statement lost: %q", p.draft.String())
	}
	tt.Key(ui.Cmd, ui.KeyJ)
	tt.Advance(200 * time.Millisecond)
	tt.Compose("nihao", 5)
	if err := tt.Click("插入 _1"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !p.editors[p.draft].Composing() || strings.Contains(p.draft.String(), "_1") {
		t.Fatal("inspector interrupted composition")
	}
}

func TestReviewResultRedactionAndExpiry(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()
	p.redact = strings.NewReplacer("12345678", "***").Replace
	for _, text := range []string{"12345678", "\x1b[32m12345678\x1b[0m"} {
		if strings.Contains(p.resultText(text), "12345678") {
			t.Fatal("sensitive history")
		}
	}
	runLine(t, tt, p, "const sample=42;sample")
	if err := p.win.HardInterrupt(); err != nil {
		t.Fatal(err)
	}
	a.openInspector()
	tt.Advance(300 * time.Millisecond)
	if p.snapshot.Peek() != nil || p.live.Peek() || tt.HasText("查看 sample") {
		t.Fatal("stale snapshot after interrupt")
	}
}
func TestCompletionFiltersGeneratedMetadata(t *testing.T) {
	view := window.Inspection{Variables: []window.Variable{{Name: "profile", Value: map[string]any{"items": []any{1, 2, 3}}}}}
	redact := strings.NewReplacer("profile.items.map", "***", "Array(3)", "***").Replace
	for _, src := range []string{"profile.it", "profile.items.ma"} {
		at, items := completions(&view, src)
		for _, it := range displayCandidates(src[:at], items, redact) {
			if it.Label == "map" || it.Detail == "Array(3)" {
				t.Fatal("sensitive synthetic metadata")
			}
		}
	}
}
