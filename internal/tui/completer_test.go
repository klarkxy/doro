package tui

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/nyaosorg/go-readline-ny/keys"
	"github.com/nyaosorg/go-ttyadapter/auto"

	"github.com/klarkxy/doro/internal/catalog"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/mode"
)

func labelsOf(cands []catalog.CompletionCandidate) []string {
	out := make([]string, len(cands))
	for i, c := range cands {
		out[i] = c.Label
	}
	return out
}

func TestCapabilityCompleter_FullLocalAndInstalledNPM(t *testing.T) {
	ws := t.TempDir()
	res, err := hostcap.Build(context.Background(), hostcap.FullLocal(), hostcap.ApplyOptions{
		WorkDir:        ws,
		ConfineWorkDir: true,
		TrustMode:      true,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer res.Close()

	if err := res.Static.RegisterModule(mode.NativeModule{
		Name: "mcp/github",
		Discover: func() []mode.Operation {
			return []mode.Operation{{Source: "mcp", Name: "list_issues", Summary: "List issues"}}
		},
	}); err != nil {
		t.Fatal(err)
	}

	hasSession := true
	snap := catalog.BuildDiscoverySnapshot(res.Registry, catalog.DiscoveryOptions{
		InstalledPackages: []catalog.InstalledPackage{
			{Name: "globby", Version: "14.1.0", Format: "esm"},
			{Name: "zod", Version: "3.25.76", Format: "dual"},
		},
		HasSessionControls: &hasSession,
	})
	comp := CapabilityCompleter(snap)

	// Quoted ESM import completion.
	line := `import fs from "node:fs`
	start, matches := comp.CompleteInput(line, len(line))
	if line[start:] != "node:fs" {
		t.Fatalf("token = %q, want %q", line[start:], "node:fs")
	}
	if got := labelsOf(matches); !slices.Contains(got, "node:fs/promises") {
		t.Fatalf("node:fs completions = %v, want node:fs/promises", got)
	}

	// doro/ helper completion includes both edit and grep under FullLocal.
	doroMatches := labelsOf(comp.Complete("doro/"))
	if !slices.Contains(doroMatches, "doro/edit") || !slices.Contains(doroMatches, "doro/grep") {
		t.Fatalf("doro/ completions = %v, want doro/edit and doro/grep", doroMatches)
	}
	if slices.Contains(doroMatches, "doro/internal/process") {
		t.Fatalf("doro/ completions leaked reserved internal module: %v", doroMatches)
	}

	// Session, exec, npm, and MCP completions.
	if got := labelsOf(comp.Complete("session.")); !slices.Contains(got, "session.diff") || !slices.Contains(got, "session.undo") {
		t.Fatalf("session. completions = %v", got)
	}
	if got := labelsOf(comp.Complete("exec.")); !slices.Contains(got, "exec.run") || !slices.Contains(got, "exec.start") {
		t.Fatalf("exec. completions = %v", got)
	}
	if got := labelsOf(comp.Complete("glob")); !slices.Contains(got, "globby") {
		t.Fatalf("glob completions = %v, want globby", got)
	}
	if got := labelsOf(comp.Complete("mcp/")); !slices.Contains(got, "mcp/github") {
		t.Fatalf("mcp/ completions = %v, want mcp/github", got)
	}
}

func TestCapabilityCompleter_ReadOnlyAndNoneHideUnauthorized(t *testing.T) {
	ws := t.TempDir()
	ro, err := hostcap.Build(context.Background(), hostcap.ReadOnly(), hostcap.ApplyOptions{
		WorkDir:        ws,
		ConfineWorkDir: true,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build(ReadOnly): %v", err)
	}
	defer ro.Close()

	hasSession := true
	roComp := CapabilityCompleter(catalog.BuildDiscoverySnapshot(ro.Registry, catalog.DiscoveryOptions{
		HasSessionControls: &hasSession,
	}))
	roAll := labelsOf(roComp.Candidates())
	if !slices.Contains(roAll, "doro/grep") || !slices.Contains(roAll, "session.diff") || !slices.Contains(roAll, "node:fs/promises") {
		t.Fatalf("ReadOnly candidates missing expected read entries: %v", roAll)
	}
	for _, forbid := range []string{"doro/edit", "session.undo", "exec", "exec.run", "exec.start", "$"} {
		if slices.Contains(roAll, forbid) {
			t.Fatalf("ReadOnly completer leaked unauthorized item %q: %v", forbid, roAll)
		}
	}

	noneComp := CapabilityCompleter(catalog.BuildDiscoverySnapshot(nil, catalog.DiscoveryOptions{}))
	noneAll := labelsOf(noneComp.Candidates())
	for _, forbid := range []string{"node:fs/promises", "doro/edit", "doro/grep", "session.diff", "session.undo", "exec", "$", "process"} {
		if slices.Contains(noneAll, forbid) {
			t.Fatalf("None completer leaked unauthorized item %q: %v", forbid, noneAll)
		}
	}
	if !slices.Contains(noneAll, "help") || !slices.Contains(noneAll, "help.search") {
		t.Fatalf("None completer missing base help items: %v", noneAll)
	}

	// Nil snapshot must be safe.
	if got := CapabilityCompleter(nil).Complete("node:"); len(got) != 0 {
		t.Fatalf("nil completer returned %v, want empty", got)
	}
}

func TestCapabilityCompleter_UTF8RuneBoundarySafety(t *testing.T) {
	ws := t.TempDir()
	res, err := hostcap.Build(context.Background(), hostcap.ReadOnly(), hostcap.ApplyOptions{
		WorkDir:        ws,
		ConfineWorkDir: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close()
	comp := CapabilityCompleter(catalog.BuildDiscoverySnapshot(res.Registry, catalog.DiscoveryOptions{}))

	// '为' encodes as 0xE4 0xB8 0xBA; CompleteInput must never split mid-rune.
	lineNoSpace := "为node:fs"
	start, _ := comp.CompleteInput(lineNoSpace, len(lineNoSpace))
	if start != 0 || !utf8.ValidString(lineNoSpace[start:]) {
		t.Fatalf("CompleteInput(%q) split mid-rune: start=%d token=%q", lineNoSpace, start, lineNoSpace[start:])
	}

	// Space-delimited Chinese prefix resolves token "node:fs" cleanly.
	lineWithSpace := "中文 node:fs"
	start2, matches2 := comp.CompleteInput(lineWithSpace, len(lineWithSpace))
	if lineWithSpace[start2:] != "node:fs" || !slices.Contains(labelsOf(matches2), "node:fs/promises") {
		t.Fatalf("CompleteInput(%q) = (start=%d token=%q matches=%v), want node:fs/promises",
			lineWithSpace, start2, lineWithSpace[start2:], labelsOf(matches2))
	}

	// Mid-rune cursor input clamps cleanly to rune start without producing invalid UTF-8.
	start3, _ := comp.CompleteInput("为node", 2)
	if !utf8.ValidString("为node"[start3:2]) && start3 != 0 {
		t.Fatalf("mid-rune cursor produced invalid start=%d", start3)
	}
}

type mockDiscoveryBackend struct {
	snap atomic.Pointer[catalog.DiscoverySnapshot]
}

func (m *mockDiscoveryBackend) Submit(_ context.Context, _ console.SubmitRequest, _ func(console.WindowEvent) error) (console.SubmitOutcome, error) {
	return console.SubmitOutcome{}, nil
}
func (m *mockDiscoveryBackend) HardInterrupt() error                          { return nil }
func (m *mockDiscoveryBackend) DiscoverySnapshot() *catalog.DiscoverySnapshot { return m.snap.Load() }

func TestReadlineEditorTabCompletion_ProductionWiringAndDynamicRefresh(t *testing.T) {
	ws := t.TempDir()
	res, err := hostcap.Build(context.Background(), hostcap.FullLocal(), hostcap.ApplyOptions{
		WorkDir:        ws,
		ConfineWorkDir: true,
		TrustMode:      true,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer res.Close()

	hasSession := true
	provider := func() *Completer {
		return CapabilityCompleter(catalog.BuildDiscoverySnapshot(res.Registry, catalog.DiscoveryOptions{
			HasSessionControls: &hasSession,
		}))
	}

	readWithKeys := func(ed *ReadlineEditor, mode inputMode, seq ...string) string {
		t.Helper()
		p := &auto.Pilot{Text: seq}
		ed.editor.Tty = wrapPeekableTty(p)
		got, err := ed.readLine(context.Background(), "", mode, true)
		if err != nil {
			t.Fatalf("readLine(%v): %v", seq, err)
		}
		return got
	}

	var out bytes.Buffer
	ed := NewReadlineEditor(ReadlineConfig{
		Writer:            &out,
		Tty:               &auto.Pilot{},
		CompleterProvider: provider,
	})
	defer ed.Close()

	// 1. Quoted ESM import completion on Tab: `import fs from "node:fs` -> `import fs from "node:fs/promises`.
	if got := readWithKeys(ed, jsInput, `import fs from "node:fs`, keys.CtrlI, keys.Enter); got != `import fs from "node:fs/promises` {
		t.Fatalf("ESM Tab completion = %q, want %q", got, `import fs from "node:fs/promises`)
	}

	// 2. Session method completion: `session.di` -> `session.diff`, `session.un` -> `session.undo`.
	if got := readWithKeys(ed, jsInput, `session.di`, keys.CtrlI, keys.Enter); got != `session.diff` {
		t.Fatalf("session.di Tab completion = %q, want %q", got, `session.diff`)
	}
	if got := readWithKeys(ed, jsInput, `session.un`, keys.CtrlI, keys.Enter); got != `session.undo` {
		t.Fatalf("session.un Tab completion = %q, want %q", got, `session.undo`)
	}

	// 3. Multi-byte UTF-8 CJK prefix before token maps byte offset <-> cell index cleanly.
	if got := readWithKeys(ed, jsInput, `const 变量 = "node:fs/p`, keys.CtrlI, keys.Enter); got != `const 变量 = "node:fs/promises` {
		t.Fatalf("CJK prefix Tab completion = %q, want %q", got, `const 变量 = "node:fs/promises`)
	}

	// 4. Consecutive Tab cycles ambiguous matches (`doro/` -> `doro/edit` -> `doro/grep`).
	if got := readWithKeys(ed, jsInput, `doro/`, keys.CtrlI, keys.CtrlI, keys.Enter); got != `doro/grep` {
		t.Fatalf("doro/ double-Tab cycle = %q, want %q", got, `doro/grep`)
	}

	// 5. Dynamic mount update is reflected on the next Tab without recreating the editor.
	if err := res.Static.RegisterModule(mode.NativeModule{
		Name: "mcp/stripe",
		Discover: func() []mode.Operation {
			return []mode.Operation{{Source: "mcp", Name: "list_charges", Summary: "List charges"}}
		},
	}); err != nil {
		t.Fatal(err)
	}
	if got := readWithKeys(ed, jsInput, `mcp/str`, keys.CtrlI, keys.Enter); got != `mcp/stripe` {
		t.Fatalf("dynamic mount Tab completion = %q, want %q", got, `mcp/stripe`)
	}

	// 6. AI mode disables JS capability Tab completion so JS identifiers are never inserted.
	if got := readWithKeys(ed, aiInput, `session.di`, keys.CtrlI, keys.Enter); got == `session.diff` {
		t.Fatalf("AI mode Tab unexpectedly completed JS token: %q", got)
	}

	// 7. tui.New automatically wires Backend.DiscoverySnapshot() into ReadlineEditor when no explicit provider is set.
	backend := &mockDiscoveryBackend{}
	backend.snap.Store(catalog.BuildDiscoverySnapshot(res.Registry, catalog.DiscoveryOptions{
		HasSessionControls: &hasSession,
	}))
	wiredEd := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: &auto.Pilot{}})
	defer wiredEd.Close()
	_ = New(Config{Backend: backend, Editor: wiredEd})
	if got := readWithKeys(wiredEd, jsInput, `session.di`, keys.CtrlI, keys.Enter); got != `session.diff` {
		t.Fatalf("tui.New auto-wired Backend DiscoverySnapshot completion = %q, want %q", got, `session.diff`)
	}

	// 8. 0acc3dee23ce: ZWJ multi-rune cell must never corrupt the buffer by appending completion text.
	zwjLine := "x\u200dsession.di"
	if got := readWithKeys(ed, jsInput, zwjLine, keys.CtrlI, keys.Enter); strings.Contains(got, "session.disession.diff") {
		t.Fatalf("ZWJ multi-rune cell Tab corrupted line by appending completion: %q", got)
	}
}
