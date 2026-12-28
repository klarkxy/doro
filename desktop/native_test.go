package main

import (
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

func fixture(t *testing.T) (*workspace, *ui.Tester) {
	t.Helper()
	app, err := newWorkspace(filepath.Join("work", "doro"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.close)
	tt := ui.NewTester(app.view, 1100, 720)
	t.Cleanup(tt.Close)
	tt.Advance(350 * time.Millisecond)
	return app, tt
}

func capture(t *testing.T, tt *ui.Tester, name string) {
	t.Helper()
	dir := os.Getenv("DORO_GUI_TEST_IMAGES")
	if dir == "" {
		return
	}
	f, err := os.Create(filepath.Join(dir, name+".png"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err = png.Encode(f, tt.Image()); err != nil {
		t.Fatal(err)
	}
}

func waitIdle(t *testing.T, tt *ui.Tester, p *sheet) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for p.run.Peek() != nil && time.Now().Before(deadline) {
		tt.Frame()
		time.Sleep(time.Millisecond)
	}
	tt.Frame()
	if p.run.Peek() != nil {
		t.Fatal("window still busy")
	}
}

func runLine(t *testing.T, tt *ui.Tester, p *sheet, code string) {
	t.Helper()
	tt.Type(code)
	if p.draft.String() != code {
		t.Fatalf("input=%q want %q, focus=%t", p.draft.String(), code, tt.Focused("JavaScript 输入"))
	}
	n := len(p.history)
	tt.Key(ui.Cmd, ui.KeyEnter)
	waitIdle(t, tt, p)
	if len(p.history) != n+1 {
		t.Fatalf("%q not submitted", code)
	}
}

func TestNativeConsole(t *testing.T) {
	app, tt := fixture(t)
	p := app.active()
	capture(t, tt, "empty")
	runLine(t, tt, p, "const 基数 = 40")
	runLine(t, tt, p, "基数 + 2")
	capture(t, tt, "result")
	if !tt.HasText("42") {
		t.Fatalf("missing output: %q", tt.Texts())
	}
	tt.Key(0, ui.KeyUp)
	if p.draft.String() != "基数 + 2" {
		t.Fatalf("history: %q", p.draft.String())
	}
	tt.Key(0, ui.KeyDown)
	tt.Key(ui.Cmd, ui.KeyN)
	tt.Advance(300 * time.Millisecond)
	other := app.active()
	if p == other {
		t.Fatal("did not open new window")
	}
	runLine(t, tt, other, "typeof 基数")
	if !tt.HasText("undefined") {
		t.Fatalf("windows shared a binding: %q", tt.Texts())
	}
	if err := tt.Click("窗口 1"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if app.active() != p || !tt.HasText("42") {
		t.Fatal("window state lost")
	}
	runLine(t, tt, p, "throw new Error('example')")
	if !tt.HasText("example") {
		t.Fatal(tt.Texts())
	}
	runLine(t, tt, p, "基数 + 3")
	if !tt.HasText("43") {
		t.Fatal(tt.Texts())
	}
	capture(t, tt, "history")
}

func TestLayout(t *testing.T) {
	a, tt := fixture(t)
	tt.Key(ui.Cmd, ui.KeyI)
	tt.Advance(time.Second)
	if !tt.HasText("代码字号") {
		t.Fatal(tt.Texts())
	}
	capture(t, tt, "wide")
	tt.Resize(600, 510)
	tt.Key(ui.Cmd, ui.KeyB)
	tt.Advance(time.Second)
	if !a.drawer.Peek() {
		t.Fatal("no drawer")
	}
	capture(t, tt, "narrow")
	tt.Key(0, ui.KeyEscape)
	tt.Advance(time.Second)
	if a.drawer.Peek() {
		t.Fatal("drawer remained open")
	}
	path := filepath.Join(t.TempDir(), "settings", "layout.json")
	l := layout{Left: false, Right: true, LeftWidth: 225, RightWidth: 292, Font: 16, Zoom: 1}
	if err := saveLayout(path, l); err != nil {
		t.Fatal(err)
	}
	if got := loadLayout(path); got != l {
		t.Fatalf("loaded %+v", got)
	}
}

func TestLongRecord(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()
	rows := make([]*row, 10000, 10001)
	for i := range rows {
		rows[i] = &row{id: i + 2, kind: "result", caption: fmt.Sprint(i), text: strings.Repeat("row\n", i%5) + "result"}
	}
	p.rows.Set(append(rows, p.rows.Peek()[0]))
	p.number = 10001
	tt.Frame()
	if !p.list.AtEnd() || len(tt.Texts()) > 500 {
		t.Fatalf("at end=%v, %d texts", p.list.AtEnd(), len(tt.Texts()))
	}
	p.list.ScrollBy(-1500)
	tt.Frame()
	if p.list.AtEnd() {
		t.Fatal("did not scroll away")
	}
	tt.Key(ui.Cmd, ui.KeyEnd)
	tt.Advance(250 * time.Millisecond)
	capture(t, tt, "scroll-end")
	if !p.list.AtEnd() {
		t.Fatal("did not return to end")
	}
}

func TestStopThenResumeAndClose(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()
	runLine(t, tt, p, "const original=7")
	tt.Type("await sleep(30000)")
	tt.Key(0, ui.KeyEnter)
	if p.run.Peek() == nil {
		t.Fatal("not running")
	}
	tt.Key(ui.Cmd, ui.KeyC)
	waitIdle(t, tt, p)
	runLine(t, tt, p, "original * 6")
	if !tt.HasText("42") {
		t.Fatal(tt.Texts())
	}
	tt.Type("await sleep(30000)")
	tt.Key(ui.Cmd, ui.KeyEnter)
	a.close()
	tt.Frame()
	if !p.win.Closed() {
		t.Fatal("closed view kept live VM")
	}
}

func TestDraftAndLayoutChanges(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()
	tt.Type("const 名称 =")
	tt.Key(0, ui.KeyEnter)
	if p.run.Peek() != nil || !strings.Contains(p.draft.String(), "\n") {
		t.Fatalf("continuation %q", p.draft.String())
	}
	tt.Type("42")
	old := p.draft.String()
	tt.SetDark(true)
	tt.SetReduceMotion(true)
	tt.Key(ui.Cmd, ui.KeyI)
	tt.Advance(time.Second)
	if err := tt.Click("增大代码字号"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	if a.font.Peek() != 16 || p.draft.String() != old {
		t.Fatalf("lost draft after changing size %q", p.draft.String())
	}
	tt.Key(ui.Cmd, ui.KeyI)
	tt.Key(ui.Cmd, ui.KeyN)
	tt.Advance(time.Second)
	if err := tt.Click("窗口 1"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	if a.active() != p || p.draft.String() != old {
		t.Fatal("lost draft across window switch")
	}
	tt.Key(ui.Cmd, ui.KeyEnter)
	waitIdle(t, tt, p)
	runLine(t, tt, p, "名称 + 1")
	if !tt.HasText("43") {
		t.Fatal(tt.Texts())
	}
	capture(t, tt, "dark")
}

func TestBackgroundWindowOwnsResults(t *testing.T) {
	app, tt := fixture(t)
	first := app.active()
	tt.Type("await sleep(50); 9283")
	tt.Key(ui.Cmd, ui.KeyEnter)
	tt.Key(ui.Cmd, ui.KeyN)
	second := app.active()
	waitIdle(t, tt, first)
	if second == first || tt.HasText("9283") {
		t.Fatalf("background result leaked %v", tt.Texts())
	}
	if err := tt.Click("窗口 1"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	if !tt.HasText("9283") {
		t.Fatal(tt.Texts())
	}
}

func TestPanelRegistration(t *testing.T) {
	a, tt := fixture(t)
	n := 0
	panel := &panel{id: "sample", title: "示例面板", glyph: "files", render: func() { n++; ui.OnCleanup(func() { n-- }); ui.Text("sample panel") }}
	remove, err := a.registerPanel(panel)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.registerPanel(panel); err == nil {
		t.Fatal("duplicate registration accepted")
	}
	tt.Frame()
	if err := tt.Click("示例面板"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("sample panel") || n != 1 {
		t.Fatalf("active views=%d text=%v", n, tt.Texts())
	}
	remove()
	tt.Frame()
	if n != 0 || tt.HasText("sample panel") {
		t.Fatal("panel still mounted")
	}
	if _, err := a.registerPanel(panel); err != nil {
		t.Fatal(err)
	}
	remove()
	if len(a.panels.Peek()) != 1 {
		t.Fatal("stale removal")
	}
}
