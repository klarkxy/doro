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
	for src, want := range map[string]string{"fs.re": "read", "中文.字": "字段", "session.st": "status", "require(\"f": "fs", "rea": "reads", "_": "_"} {
		_, opts := completions(&snap.Inspection, src, p.resultNames())
		ok := false
		for _, o := range opts {
			if o.Label == want {
				ok = true
				if src == "fs.re" && !strings.Contains(o.Detail, "fs.read") {
					t.Fatalf("missing signature %+v", o)
				}
			}
		}
		if !ok {
			t.Errorf("%q lacking %s, got %+v", src, want, opts)
		}
	}
	for _, src := range []string{"obj.", "getData().", "中文[reads++].", "fs.read('file')."} {
		if _, opts := completions(&snap.Inspection, src, nil); len(opts) > 0 {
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
