package tui

import (
	"context"
	"slices"
	"testing"
	"unicode/utf8"

	"github.com/klarkxy/doro/internal/catalog"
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

	snap := catalog.BuildDiscoverySnapshot(res.Registry, catalog.DiscoveryOptions{
		InstalledPackages: []catalog.InstalledPackage{
			{Name: "globby", Version: "14.1.0", Format: "esm"},
			{Name: "zod", Version: "3.25.76", Format: "dual"},
		},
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

	roComp := CapabilityCompleter(catalog.BuildDiscoverySnapshot(ro.Registry, catalog.DiscoveryOptions{}))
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
