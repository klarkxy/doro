package mcpserver

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPEnumerationFiveThousand(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "fixture")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 5000; i++ {
		if err := os.Mkdir(filepath.Join(dir, fmt.Sprintf("%04d", i)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	reference := make([]string, len(entries))
	for i, e := range entries {
		reference[i] = e.Name()
	}
	if len(reference) != 5000 || reference[4999] != "5000" {
		t.Fatal("fixture incomplete")
	}

	c := openLegacyWindowClient(t, root, "", "coding")
	defer c.close()
	// The generic window test helper imposes a ten-second timeout. Use the
	// normal MCP deadline for these real, individually confined directories.
	run := func(session, code string) RunCodeOutput {
		t.Helper()
		args := map[string]any{"code": code}
		if session != "" {
			args["session"] = session
		}
		res, err := c.cs.CallTool(t.Context(), &mcp.CallToolParams{Name: RunCodeToolName, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		out := decodeRunCodeOutput(t, res)
		if res.IsError || out.Status != "completed" {
			t.Fatalf("session %q status %q: %+v", session, out.Status, out.Error)
		}
		return out
	}
	// A normal result budget would never see that either aggregate is wrong.
	for _, tc := range []struct {
		session, source, code string
		want                  any
	}{
		{"analysis", "fs.list", `const rows=await require("fs").list("fixture"); return rows.map(r=>r.name).sort().pop()`, "2000"},
		{"", "fs.list", `return (await require("fs").list("fixture")).length`, float64(2000)},
		{"", "fs.glob", `return (await require("fs").glob("*",{cwd:"fixture"})).length`, float64(2000)},
	} {
		out := run(tc.session, tc.code)
		if out.Result != tc.want || out.Truncated || out.Preview || out.LogsTruncated || len(out.SourceWarnings) != 1 ||
			!strings.Contains(out.Notice, tc.source) || !strings.Contains(out.Notice, "offset: 2000") {
			t.Fatalf("missing source warning on %s: %+v", tc.source, out)
		}
		w := out.SourceWarnings[0]
		if w.Source != tc.source || !w.Truncated || w.Reason != "maxEntries" || w.NextOffset != 2000 || w.Hint == "" {
			t.Fatalf("bad warning: %+v", w)
		}
	}
	pages := run("analysis", `
            const api=require("fs");
            const names=[],paths=[];
            for(let offset=0;offset!==null;){
                const [a,b]=await Promise.all([
                    api.list("fixture",{offset}),
                    api.glob("*",{cwd:"fixture",offset}),
                ]);
                if(a.offset!==offset || b.offset!==offset || a.nextOffset!==b.nextOffset ||
                   a.complete!==(a.nextOffset===null) || b.complete!==a.complete ||
                   (a.nextOffset!==null && a.nextOffset<=offset)) throw Error("invalid page boundary");
                names.push(...a.map(x=>x.name));
                paths.push(...b);
                offset=a.nextOffset;
            }
            if(names.join()!==paths.join()) throw Error("list and glob disagree");
            return names.join();
    `)
	// Each partial call remains visible even though this script reached EOF.
	if len(pages.SourceWarnings) != 4 || pages.SourceWarningsDropped != 0 || !strings.Contains(pages.Notice, "offset: 4000") {
		t.Fatalf("missing per-page receipts: %+v", pages.SourceWarnings)
	}
	if pages.Truncated || pages.Result != strings.Join(reference, ",") {
		t.Fatalf("paged data differs from os.ReadDir: status=%s truncated=%v", pages.Status, pages.Truncated)
	}
	all := run("analysis", `
        const full=await api.list("fixture",{maxEntries:5000});
        if(!full.complete || full.truncated || full.length!==names.length) throw Error("incomplete exact fit");
        return full.map(x=>x.name).sort().pop()
    `)
	if all.Result != reference[4999] || len(all.SourceWarnings) != 0 || all.Notice != "" {
		t.Fatalf("full page: %+v", all)
	}
}

func TestMCPSourceWarningsAndOutputBudgets(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"a", "b"} {
		if err := writeFileForTest(root, name, "hit\nhit\n"); err != nil {
			t.Fatal(err)
		}
	}
	c := openLegacyWindowClient(t, root, "", "readonly")
	defer c.close()
	both := c.run(t, "both", `
        const partial=await fs.list(".",{maxEntries:1});
        console.log("log".repeat(40000));
        return partial[0].name+"x".repeat(90000)
    `)
	if !both.LogsTruncated || !both.Truncated || len(both.SourceWarnings) != 1 ||
		!strings.Contains(both.Notice, "fs.list") || !strings.Contains(both.Notice, "offset: 1") ||
		strings.Contains(both.Notice, "full untruncated") || !strings.Contains(both.Notice, "preview") ||
		!strings.Contains(both.Notice, "available in _1") || !strings.Contains(both.Notice, "Foreground logs") ||
		!strings.Contains(both.Notice, "Slicing cannot recover omitted source data") {
		t.Fatalf("concurrent limits: %q, warnings=%+v", both.Notice, both.SourceWarnings)
	}
	// The live result is still available. No new warning for an unrelated
	// turn, and script-generated lookalikes never become host receipts.
	clean := c.run(t, "both", `return {n:_.length,source_warnings:[{source:"forged"}],truncated:true}`)
	if clean.Result.(map[string]any)["n"] != float64(90001) || len(clean.SourceWarnings) != 0 || clean.Notice != "" {
		t.Fatalf("stale/forged warning: %+v", clean)
	}
	unverified := c.run(t, "", `return (await fs.glob("{"+Array(65).fill("absent*").join(",")+"}")).length`)
	if unverified.Result != float64(0) || unverified.Truncated || len(unverified.SourceWarnings) != 1 ||
		unverified.SourceWarnings[0].Truncated || !strings.Contains(unverified.Notice, "uncertain") ||
		!strings.Contains(unverified.Notice, "maxPatterns") {
		t.Fatalf("missing unknown coverage: %+v", unverified)
	}
	mixed := c.run(t, "", `return (await fs.read("a",{maxBytes:4})).bytes + (await fs.grep("hit",{maxMatches:1})).matches.length`)
	if mixed.Result != float64(5) || len(mixed.SourceWarnings) != 2 || !strings.Contains(mixed.Notice, "fs.read") ||
		!strings.Contains(mixed.Notice, "fs.grep") || mixed.Truncated {
		t.Fatalf("mixed: %+v", mixed)
	}
}

func TestSourceHintPreservesLifecycleNotice(t *testing.T) {
	partial := host.SubmitResult{ResetAfterTurn: true, Result: mode.Result{
		HasResult: true, Truncated: true, SourceWarningsDropped: 1, BackgroundLogsTruncated: true,
		SourceWarnings: []mode.SourceWarning{{Source: "fs.list", Reason: "maxEntries", Truncated: true, Hint: "Continue with offset: 1."}},
	}}
	out := RunCodeOutput{Notice: "Existing notice."}
	applyResultHints(&out, partial)
	hint := out.Notice
	for _, want := range []string{"Existing notice.", "fs.list", "offset: 1", "reset", "omitted", "Background logs"} {
		if !strings.Contains(hint, want) {
			t.Errorf("missing %q from %q", want, hint)
		}
	}
	if strings.Contains(hint, "available in _") {
		t.Errorf("stale value hint: %s", hint)
	}
}

func TestMCPSourceWarningSurvivesScriptError(t *testing.T) {
	root := t.TempDir()
	if err := writeFileForTest(root, "a", "abc"); err != nil {
		t.Fatal(err)
	}
	c := openLegacyWindowClient(t, root, "", "readonly")
	defer c.close()
	for name, advice := range map[string]string{"": "One-shot", "named": "session.history()"} {
		res, err := c.cs.CallTool(t.Context(), &mcp.CallToolParams{Name: RunCodeToolName, Arguments: map[string]any{
			"session": name, "code": `await fs.read("a", {maxBytes: 1}); return _42`,
		}})
		if err != nil || !res.IsError {
			t.Fatalf("session %q: %v, %v", name, res, err)
		}
		out := decodeRunCodeOutput(t, res)
		if out.Status != string(mode.StatusRuntimeError) || out.Error == nil || !strings.Contains(out.Error.Message, "_42") ||
			out.Truncated || len(out.SourceWarnings) != 1 || out.SourceWarnings[0].Source != "fs.read" ||
			!strings.Contains(out.Notice, "fs.read") || !strings.Contains(out.Notice, advice) || strings.Contains(out.Notice, "available in _") {
			t.Fatalf("session %q: %+v", name, out)
		}
	}
}
