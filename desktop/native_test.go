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
	if err := tt.Click(p.title.Peek()); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if app.active() != p || !tt.HasText("42") {
		t.Fatal("window state lost")
	}
	runLine(t, tt, p, "throw new Error('example')")
	if !tt.HasText("Error: example") {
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
	waitExecuting(t, p)
	tt.Key(ui.Cmd, ui.KeyC)
	waitIdle(t, tt, p)
	if v := p.snapshot.Peek(); v == nil || !p.matches(v) {
		t.Fatal("soft interrupt lost the live snapshot")
	}
	runLine(t, tt, p, "original * 6")
	if !tt.HasText("42") {
		t.Fatal(tt.Texts())
	}
	tt.Type("await sleep(30000)")
	tt.Key(ui.Cmd, ui.KeyEnter)
	waitExecuting(t, p)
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
	if err := tt.Click(p.title.Peek()); err != nil {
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
	tt.Type("await sleep(50); 9280 + 3")
	tt.Key(ui.Cmd, ui.KeyEnter)
	tt.Key(ui.Cmd, ui.KeyN)
	second := app.active()
	waitIdle(t, tt, first)
	if second == first || tt.HasExactText("9283") {
		t.Fatalf("background result leaked %v", tt.Texts())
	}
	if err := tt.Click(first.title.Peek()); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	if !tt.HasExactText("9283") {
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
	if len(a.panels.Peek()) != 2 {
		t.Fatal("stale removal")
	}
}

func waitExecuting(t *testing.T, p *sheet) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if session := p.win.Session(); session != nil && session.FloorDepth() > 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("expected a live JS floor")
}

func TestIMESubmitAndEditedEntry(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()
	runLine(t, tt, p, "1 + 2")
	tt.Key(0, ui.KeyUp)
	tt.Type(" + 3")
	tt.Key(0, ui.KeyDown)
	if p.draft.String() != "1 + 2 + 3" {
		t.Fatalf("draft %q", p.draft.String())
	}
	tt.Key(ui.Cmd, ui.KeyC)
	tt.Compose("nihao", 5)
	before := p.draft.String()
	if !p.editors[p.draft].Composing() || before == "" {
		t.Fatalf("not composing: %q", before)
	}
	tt.Key(ui.Cmd, ui.KeyEnter)
	if p.run.Peek() != nil || p.draft.String() != before {
		t.Fatalf("edited composing text %q", p.draft.String())
	}
	button, found := tt.Find("运行代码")
	if !found {
		t.Fatal("missing run button")
	}
	tt.ClickAt(ui.Point{X: button.X + button.W/2, Y: button.Y + button.H/2})
	if p.run.Peek() != nil || len(p.history) != 1 {
		t.Fatal("executed an unconfirmed composition")
	}
}

func TestResultsAndReset(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()
	runLine(t, tt, p, "({}).missing")
	if !tt.HasExactText("undefined") {
		t.Fatal(tt.Texts())
	}
	runLine(t, tt, p, "session.set({result_fold: 2})")
	runLine(t, tt, p, "session.reset(); ['red','green','blue','yellow'].join('\\n')")
	if !tt.HasText("session.show(") || tt.HasText("取全部") {
		t.Fatal(tt.Texts())
	}
	if err := p.win.HardInterrupt(); err != nil {
		t.Fatal(err)
	}
	runLine(t, tt, p, "40 + 2")
	if !tt.HasExactText("42") || !tt.HasExactText("已创建新的执行环境。") {
		t.Fatal(tt.Texts())
	}
}

func TestNarrowPanelAndFocus(t *testing.T) {
	a, tt := fixture(t)
	tt.Resize(620, 490)
	tt.Key(ui.Cmd, ui.KeyI)
	tt.Advance(time.Second)
	if err := tt.Click("增大代码字号"); err != nil {
		t.Fatal(err)
	}
	tt.Key(0, ui.KeyEscape)
	tt.Advance(time.Second)
	tt.Type("1+2")
	if a.active().draft.String() != "1+2" {
		t.Fatal("focus lost after closing drawer")
	}
	n := 0
	_, err := a.registerPanel(&panel{id: "count", title: "计数", glyph: "files", render: func() { n++; ui.OnCleanup(func() { n-- }); ui.Text("test") }})
	if err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if err := tt.Click("计数"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	if n != 1 {
		t.Fatalf("%d active panels", n)
	}
}

func TestSelectionAndScrollSurviveWindowSwitch(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()
	tt.Type("const x = 41")
	st := p.editors[p.draft]
	if st == nil {
		t.Fatal("missing editor")
	}
	st.Select(10, 12)
	a.font.Set(16)
	tt.Frame()
	tt.Key(ui.Cmd, ui.KeyN)
	tt.Advance(300 * time.Millisecond)
	if err := tt.Click(p.title.Peek()); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	tt.Type("42")
	if got := p.draft.String(); got != "const x = 42" {
		t.Fatalf("selection lost: %q", got)
	}
	tt.Key(ui.Cmd, ui.KeyEnter)
	waitIdle(t, tt, p)
	runLine(t, tt, p, `console.log(Array.from({length:180},(_,i)=>'entry '+i).join("\n"))`)
	p.list.ScrollBy(-900)
	tt.Frame()
	var logText string
	for _, r := range p.rows.Peek() {
		if r.kind == "log" {
			logText = r.text
		}
	}
	if logText == "" {
		t.Fatal("missing emitted log")
	}
	before, ok := tt.Find(logText)
	if !ok || p.list.AtEnd() {
		t.Fatalf("not scrolled %#v %t", before, ok)
	}
	tt.Key(ui.Cmd, ui.KeyN)
	tt.Advance(250 * time.Millisecond)
	if err := tt.Click(p.title.Peek()); err != nil {
		t.Fatal(err)
	}
	tt.Advance(250 * time.Millisecond)
	after, ok := tt.Find(logText)
	if !ok || before.Y != after.Y {
		t.Fatalf("log moved from %v to %v", before, after)
	}
}

func TestWrappedCaretBeforeHistory(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()
	runLine(t, tt, p, "21 * 2")
	text := strings.Repeat("wrapped line ", 60)
	tt.Type(text)
	tt.Frame()
	tt.Key(0, ui.KeyUp)
	if got := p.draft.String(); got != text {
		t.Fatalf("up replaced wrapped text: %q", got)
	}
	if p.editors[p.draft].Cursor() == len(text) {
		t.Fatal("caret stayed on final display row")
	}
}

func TestNavigationLimitsAndRepeat(t *testing.T) {
	a, tt := fixture(t)
	tt.Resize(900, 650)
	a.right.Set(true)
	a.leftWidth.Set(390)
	a.rightWidth.Set(210)
	tt.Frame()
	a.leftWidth.Set(400)
	tt.Frame()
	if a.leftWidth.Peek() != 400 || a.narrow() {
		t.Fatal("sidebar resize discarded user preference")
	}
	tt.Resize(840, 600)
	tt.Resize(900, 650)
	if a.leftWidth.Peek() != 400 || a.rightWidth.Peek() != 210 {
		t.Fatal("layout overwrote preferred widths")
	}
	tt.Key(ui.Cmd, ui.KeyN)
	tt.KeyRepeat(ui.Cmd, ui.KeyN)
	tt.KeyRepeat(ui.Cmd, ui.KeyN)
	if len(a.sheets.Peek()) != 2 {
		t.Fatal("repeated new window shortcut")
	}
}

func TestLongDraftKeyboardReveal(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()
	tt.Type(strings.Repeat("// long line\n", 120))
	tt.Frame()
	tt.Key(ui.Cmd, ui.KeyHome)
	tt.Type("// first")
	tt.Advance(200 * time.Millisecond)
	st := p.editors[p.draft]
	r, ok := st.Rect(st.Cursor())
	y := p.field.Bounds().Y + r.Y
	box := p.list.Bounds()
	if !ok || y < box.Y-1 || y+r.H > box.Y+box.H+1 {
		t.Fatalf("off screen: y=%f, caret=%v, list=%v", y, r, box)
	}
}

func TestRecursivePanelRemoval(t *testing.T) {
	app, tt := fixture(t)
	removeB, err := app.registerPanel(&panel{id: "b", glyph: "files", title: "B", render: func() { ui.Text("B") }})
	if err != nil {
		t.Fatal(err)
	}
	removeA, err := app.registerPanel(&panel{id: "a", glyph: "files", title: "A", render: func() { ui.OnCleanup(removeB); ui.Text("A") }})
	if err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if err := tt.Click("A"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	removeA()
	tt.Frame()
	if len(app.panels.Peek()) != 1 {
		t.Fatal("cleanup resurrected a panel")
	}
}

func TestSelectionCopiesBeforeInterrupt(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()
	runLine(t, tt, p, "12345 * 2")
	tt.Type("await sleep(30000)")
	tt.Key(0, ui.KeyEnter)
	waitExecuting(t, p)
	bounds, ok := tt.Find("24690")
	if !ok {
		t.Fatal(tt.Texts())
	}
	tt.ClickCount(ui.Point{X: bounds.X + 12, Y: bounds.Y + bounds.H/2}, 2)
	tt.Key(ui.Cmd, ui.KeyC)
	if tt.Clipboard() != "24690" || p.run.Peek() == nil || p.run.Peek().stopping.Peek() {
		t.Fatalf("copy shortcut got %q; stopped execution=%t", tt.Clipboard(), p.run.Peek() == nil || p.run.Peek().stopping.Peek())
	}
	p.stop()
	waitIdle(t, tt, p)
}
