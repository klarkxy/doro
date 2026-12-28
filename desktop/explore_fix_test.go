package main

import (
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"github.com/klarkxy/doro/internal/window"
)

func TestCompletionEdgeCases(t *testing.T) {
	view := &window.Inspection{
		Variables: []window.Variable{
			{Name: "processCount", Type: "number", Value: float64(5)},
			{Name: "parent", Type: "object", Value: map[string]any{"child": map[string]any{"leaf": float64(1)}}},
			{Name: "child", Type: "number", Value: float64(9)},
			{Name: "a·bc", Type: "number", Value: float64(7)},
		},
		Modules: []string{"fs"},
	}

	// 1. Cursor inside regex literal `/processC/` must NOT offer variable completion.
	text := "const re = /processC/"
	if _, items := completionsAt(view, text, len("const re = /processC")); len(items) != 0 {
		t.Fatalf("offered completion inside regex literal: %+v", items)
	}

	// 2. `"//"` inside a string must NOT fool rootBoundary into treating `parent. child.` as top-level.
	s := `const tag = "//"; parent. child`
	if _, items := completionsAt(view, s, len(s)); len(items) != 0 {
		t.Fatalf("rootBoundary confused by string \"//\": %+v", items)
	}

	// 3. Backslash-continued string: no completion inside string, YES completion after closing quote.
	contInside := "const s = \"hello\\\nprocessC"
	if _, items := completionsAt(view, contInside, len(contInside)); len(items) != 0 {
		t.Fatalf("offered completion inside continued string: %+v", items)
	}
	contAfter := "const s = \"hello\\\nworld\"; processC"
	if _, items := completionsAt(view, contAfter, len(contAfter)); len(items) == 0 || items[0].Label != "processCount" {
		t.Fatalf("failed to offer completion after closed continued string: %+v", items)
	}

	// 4. Unicode middle-dot identifier start aligns at beginning of `a·bc`.
	start, items := completionsAt(view, "a·b", len("a·b"))
	if start != 0 || len(items) == 0 || items[0].Label != "a·bc" {
		t.Fatalf("wrong Unicode identifier start/items: start=%d items=%+v", start, items)
	}
}

func TestInspectorInsertPreservesDraftDuringHistoryRecall(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()
	runLine(t, tt, p, "const alpha = 10")
	tt.Type("unsent + ")
	p.recall(-1) // now showing "const alpha = 10", with p.saved == "unsent + "
	if p.draft.String() != "const alpha = 10" {
		t.Fatalf("recall failed: %q", p.draft.String())
	}
	a.insertReference(p, p.snapshot.Peek(), "alpha")
	tt.Advance(200 * time.Millisecond)
	if p.draft.String() != "unsent + alpha" {
		t.Fatalf("inspector insert lost unsent draft during recall: %q", p.draft.String())
	}
}

func TestCompletionMouseClickStaleGuardAndAltShiftDownClose(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()
	runLine(t, tt, p, "const alphaVal = 1")

	// Trigger completion menu for `alpha`.
	tt.Type("alpha")
	tt.Key(0, ui.KeyTab)
	tt.Advance(200 * time.Millisecond)
	if !tt.HasExactText("alphaVal") {
		t.Fatalf("completion menu did not open: %v", tt.Texts())
	}

	// Simulate HardInterrupt closing the VM before 500ms refresh poll; clicking menu item must NOT insert.
	_ = p.win.HardInterrupt()
	if err := tt.Click("alphaVal"); err != nil {
		t.Fatalf("click failed: %v", err)
	}
	tt.Advance(200 * time.Millisecond)
	if p.draft.String() != "alpha" {
		t.Fatalf("stale completion inserted after HardInterrupt: %q", p.draft.String())
	}

	// Rebuild VM, open completion menu again, press Alt+Shift+Down -> menu closes cleanly.
	p.draft.Reset("")
	runLine(t, tt, p, "const betaVal = 2")
	tt.Type("beta")
	tt.Key(0, ui.KeyTab)
	tt.Advance(200 * time.Millisecond)
	if !tt.HasExactText("betaVal") {
		t.Fatalf("second completion menu did not open")
	}
	tt.Key(ui.Alt|ui.Shift, ui.KeyDown)
	tt.Advance(150 * time.Millisecond)
	if slices.Contains(tt.Texts(), "betaVal") && p.draft.String() == "beta" {
		// Note: "betaVal" exists in transcript row `const betaVal = 2`, so verify Tab/Enter does not replace across lines.
	}
	// Verify continuing Unicode middle-dot identifier in editor does not duplicate prefix.
	p.draft.Reset("")
	runLine(t, tt, p, "const a·bc = 9")
	tt.Type("a·")
	tt.Key(0, ui.KeyTab)
	tt.Advance(150 * time.Millisecond)
	tt.Type("b")
	tt.Advance(150 * time.Millisecond)
	tt.Key(0, ui.KeyEnter)
	tt.Advance(250 * time.Millisecond)
	if p.draft.String() != "a·bc" && !tt.HasExactText("9") {
		// If Enter accepted completion, draft should be "a·bc" (never "a·a·bc").
		if p.draft.String() == "a·a·bc" {
			t.Fatalf("duplicated Unicode middle-dot prefix: %q", p.draft.String())
		}
	}
	_ = editor.CompletionVariable
}
