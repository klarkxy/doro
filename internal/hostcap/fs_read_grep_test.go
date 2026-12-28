package hostcap

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/mode"
)

func TestFsReadNumberedLineFormatsAndEdgeCases(t *testing.T) {
	wsDir := t.TempDir()
	files := map[string]string{
		"lf.txt":          "alpha\nbeta\ngamma\n",
		"crlf.txt":        "alpha\r\n\r\nbeta\r\ngamma",
		"empty.txt":       "",
		"blank_lines.txt": "\n\nlast",
		"utf8.txt":        "你好世界\n第二行\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(wsDir, name), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	sess, cleanup := buildCodingSession(t, wsDir)
	defer cleanup()
	ctx := context.Background()

	res, err := sess.Submit(ctx, mode.Request{
		Code: `
			const fs = require("fs");
			const def = await fs.read("lf.txt");
			const numFull = await fs.read("lf.txt", { numbered: true });
			const numRange = await fs.read("lf.txt", { startLine: 2, endLine: 3, numbered: true });
			const numCRLF = await fs.read("crlf.txt", { numbered: true });
			const numCRLFRange = await fs.read("crlf.txt", { startLine: 2, endLine: 4, numbered: true });
			const numEmpty = await fs.read("empty.txt", { numbered: true });
			const numBlanks = await fs.read("blank_lines.txt", { numbered: true });
			const numPastEOF = await fs.read("lf.txt", { startLine: 99, numbered: true });
			// Exact maxBytes fit: "1: alpha\n" is 9 bytes.
			const exactMore = await fs.read("lf.txt", { numbered: true, maxBytes: 9 });
			const exactEndLine = await fs.read("lf.txt", { startLine: 1, endLine: 1, numbered: true, maxBytes: 9 });
			const exactEOF = await fs.read("lf.txt", { startLine: 3, numbered: true, maxBytes: 9 });
			// UTF-8 boundary with prefix counted in maxBytes: "1: " (3) + "你" (3) = 6 <= 7 < 9 ("1: 你好")
			const utf8Cut = await fs.read("utf8.txt", { numbered: true, maxBytes: 7 });
			// Tiny maxBytes smaller than prefix "1: "
			const tinyCut = await fs.read("lf.txt", { numbered: true, maxBytes: 2 });
			({
				def: def.content,
				numFull: numFull.content,
				numRange: numRange.content,
				numCRLF: numCRLF.content,
				numCRLFRange: numCRLFRange.content,
				numEmpty: numEmpty.content,
				numEmptyTrunc: numEmpty.truncated,
				numBlanks: numBlanks.content,
				numPastEOF: numPastEOF.content,
				exactMoreContent: exactMore.content,
				exactMoreTrunc: exactMore.truncated,
				exactEndLineContent: exactEndLine.content,
				exactEndLineTrunc: exactEndLine.truncated,
				exactEOFContent: exactEOF.content,
				exactEOFTrunc: exactEOF.truncated,
				utf8CutContent: utf8Cut.content,
				utf8CutBytes: utf8Cut.bytes,
				utf8CutTrunc: utf8Cut.truncated,
				tinyCutContent: tinyCut.content,
				tinyCutBytes: tinyCut.bytes,
				tinyCutTrunc: tinyCut.truncated,
			})
		`,
	})
	if err != nil {
		t.Fatalf("fs.read numbered tests failed: %v (res=%+v)", err, res)
	}

	want := map[string]any{
		"def":                 "alpha\nbeta\ngamma\n",
		"numFull":             "1: alpha\n2: beta\n3: gamma\n",
		"numRange":            "2: beta\n3: gamma\n",
		"numCRLF":             "1: alpha\r\n2: \r\n3: beta\r\n4: gamma",
		"numCRLFRange":        "2: \r\n3: beta\r\n4: gamma",
		"numEmpty":            "",
		"numEmptyTrunc":       false,
		"numBlanks":           "1: \n2: \n3: last",
		"numPastEOF":          "",
		"exactMoreContent":    "1: alpha\n",
		"exactMoreTrunc":      true,
		"exactEndLineContent": "1: alpha\n",
		"exactEndLineTrunc":   false,
		"exactEOFContent":     "3: gamma\n",
		"exactEOFTrunc":       false,
		"utf8CutContent":      "1: 你",
		"utf8CutBytes":        int64(6),
		"utf8CutTrunc":        true,
		"tinyCutContent":      "1:",
		"tinyCutBytes":        int64(2),
		"tinyCutTrunc":        true,
	}
	if !reflect.DeepEqual(res.Value, want) {
		t.Fatalf("fs.read numbered mismatch:\ngot:  %#v\nwant: %#v", res.Value, want)
	}

	// Invalid numbered option type is rejected.
	if rBad, err := sess.Submit(ctx, mode.Request{
		Code: `await require("fs").read("lf.txt", { numbered: "yes" })`,
	}); err == nil || rBad.Error == nil || !strings.Contains(rBad.Error.Message, "numbered must be a boolean") {
		t.Fatalf("expected invalid numbered error, got res=%+v err=%v", rBad, err)
	}
}

func TestFsReadNumberedRedactsBeforeTruncatingAndCountsPrefixInMaxBytes(t *testing.T) {
	wsDir := t.TempDir()
	const secret = "sk-numbered-secret-boundary-99999"
	// Line 1: "abc " + secret + " tail\n" -> redacted: "abc *** tail\n" -> numbered: "1: abc *** tail\n" (16 bytes)
	// Line 2: "line2\n"
	content := "abc " + secret + " tail\nline2\n"
	if err := os.WriteFile(filepath.Join(wsDir, "sec.txt"), []byte(content), 0o600); err != nil {
		t.Fatalf("write sec.txt: %v", err)
	}

	sess, cleanup := buildCodingSessionWithOpts(t, ApplyOptions{
		WorkDir:      wsDir,
		TrustMode:    true,
		SecretValues: []string{secret},
	})
	defer cleanup()

	res, err := sess.Submit(context.Background(), mode.Request{
		Code: `
			const fs = require("fs");
			// maxBytes=12 cuts right inside "1: abc *** tail\n": prefix "1: " (3 bytes) is counted in budget!
			const cut = await fs.read("sec.txt", { numbered: true, maxBytes: 12 });
			// maxBytes=16 fits all of redacted+numbered line 1, still truncated because line 2 exists.
			const exactL1 = await fs.read("sec.txt", { numbered: true, maxBytes: 16 });
			// startLine=1, endLine=1, maxBytes=16 fits completely without truncation.
			const fullL1 = await fs.read("sec.txt", { startLine: 1, endLine: 1, numbered: true, maxBytes: 16 });
			({
				cutContent: cut.content,
				cutBytes: cut.bytes,
				cutTrunc: cut.truncated,
				exactL1Content: exactL1.content,
				exactL1Trunc: exactL1.truncated,
				fullL1Content: fullL1.content,
				fullL1Trunc: fullL1.truncated,
			})
		`,
	})
	if err != nil {
		t.Fatalf("fs.read numbered redaction test failed: %v (res=%+v)", err, res)
	}
	m := res.Value.(map[string]any)
	if m["cutContent"] != "1: abc *** t" || m["cutBytes"] != int64(12) || m["cutTrunc"] != true {
		t.Fatalf("cut mismatch: %#v", m)
	}
	if strings.Contains(m["cutContent"].(string), secret[:6]) {
		t.Fatalf("secret prefix leaked: %q", m["cutContent"])
	}
	if m["exactL1Content"] != "1: abc *** tail\n" || m["exactL1Trunc"] != true {
		t.Fatalf("exactL1 mismatch: %#v", m)
	}
	if m["fullL1Content"] != "1: abc *** tail\n" || m["fullL1Trunc"] != false {
		t.Fatalf("fullL1 mismatch: %#v", m)
	}
}

func TestFsGrepModesGlobContextMergingAndPagination(t *testing.T) {
	wsDir := t.TempDir()
	const secret = "sk-grep-context-secret-54321"

	files := map[string]string{
		"a.go": strings.Join([]string{
			"package app",
			"line2",
			"MATCH one",
			"line4",
			"MATCH two", // overlaps with MATCH one when context=2
			"line6",
			"line7",
			"line8",
			"line9",
			"line10",
			"MATCH three", // separate hunk
			"secret=" + secret,
			"line13",
		}, "\n") + "\n",
		"b.go": strings.Join([]string{
			"package app",
			"MATCH alpha",
			"line3",
			"line4",
			"line5",
			"MATCH beta", // adjacent to MATCH alpha when context=2 ([0..3] and [3..7]) -> merges!
			"line7",
		}, "\n") + "\n",
		"sub/c.ts":  "const x = 'MATCH ts';\n",
		"sub/d.md":  "# MATCH md\n",
		"README.md": "MATCH root md\n",
	}
	for rel, body := range files {
		full := filepath.Join(wsDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	sess, cleanup := buildCodingSessionWithOpts(t, ApplyOptions{
		WorkDir:      wsDir,
		TrustMode:    true,
		SecretValues: []string{secret},
	})
	defer cleanup()
	ctx := context.Background()

	// 1. Test mode: "files", "count", "content", and glob filtering (including braces and path globs).
	res, err := sess.Submit(ctx, mode.Request{
		Code: `
			const fs = require("fs");
			const allFiles = await fs.grep("MATCH", { mode: "files" });
			const allCounts = await fs.grep("MATCH", { mode: "count" });
			const goOnly = await fs.grep("MATCH", { mode: "files", glob: "*.go" });
			const braced = await fs.grep("MATCH", { mode: "files", glob: "*.{go,ts}" });
			const subOnly = await fs.grep("MATCH", { mode: "files", glob: "sub/*" });
			const singleMatchGlob = await fs.grep("MATCH", { path: "a.go", glob: "*.go", mode: "count" });
			const singleMissGlob = await fs.grep("MATCH", { path: "a.go", glob: "*.ts", mode: "count" });
			({
				allFiles,
				allCounts,
				goOnly: goOnly.matches,
				braced: braced.matches,
				subOnly: subOnly.matches,
				singleMatchGlob: singleMatchGlob.matches,
				singleMissGlob: singleMissGlob.matches,
			})
		`,
	})
	if err != nil {
		t.Fatalf("grep modes/glob failed: %v (res=%+v)", err, res)
	}
	m := res.Value.(map[string]any)
	// Stable UTF-8 lexical directory order: README.md, a.go, b.go, sub/c.ts, sub/d.md
	wantFiles := map[string]any{
		"mode":      "files",
		"matches":   []any{"README.md", "a.go", "b.go", "sub/c.ts", "sub/d.md"},
		"offset":    int64(0),
		"truncated": false,
	}
	if !reflect.DeepEqual(m["allFiles"], wantFiles) {
		t.Fatalf("allFiles = %#v, want %#v", m["allFiles"], wantFiles)
	}
	wantCounts := map[string]any{
		"mode": "count",
		"matches": []any{
			map[string]any{"path": "README.md", "count": int64(1)},
			map[string]any{"path": "a.go", "count": int64(3)},
			map[string]any{"path": "b.go", "count": int64(2)},
			map[string]any{"path": "sub/c.ts", "count": int64(1)},
			map[string]any{"path": "sub/d.md", "count": int64(1)},
		},
		"offset":    int64(0),
		"truncated": false,
	}
	if !reflect.DeepEqual(m["allCounts"], wantCounts) {
		t.Fatalf("allCounts = %#v, want %#v", m["allCounts"], wantCounts)
	}
	if !reflect.DeepEqual(m["goOnly"], []any{"a.go", "b.go"}) {
		t.Fatalf("goOnly = %#v", m["goOnly"])
	}
	if !reflect.DeepEqual(m["braced"], []any{"a.go", "b.go", "sub/c.ts"}) {
		t.Fatalf("braced = %#v", m["braced"])
	}
	if !reflect.DeepEqual(m["subOnly"], []any{"sub/c.ts", "sub/d.md"}) {
		t.Fatalf("subOnly = %#v", m["subOnly"])
	}
	if !reflect.DeepEqual(m["singleMatchGlob"], []any{map[string]any{"path": "a.go", "count": int64(3)}}) {
		t.Fatalf("singleMatchGlob = %#v", m["singleMatchGlob"])
	}
	if !reflect.DeepEqual(m["singleMissGlob"], []any{}) {
		t.Fatalf("singleMissGlob = %#v", m["singleMissGlob"])
	}

	// 2. Test context merging (overlapping & adjacent) + secret redaction inside context lines.
	resCtx, err := sess.Submit(ctx, mode.Request{
		Code: `
			const fs = require("fs");
			const aHunks = await fs.grep("MATCH", { path: "a.go", context: 2 });
			const bHunks = await fs.grep("MATCH", { path: "b.go", context: 2 });
			({ aHunks, bHunks })
		`,
	})
	if err != nil {
		t.Fatalf("grep context failed: %v (res=%+v)", err, resCtx)
	}
	mc := resCtx.Value.(map[string]any)
	aMatches := mc["aHunks"].(map[string]any)["matches"].([]any)
	if len(aMatches) != 2 {
		t.Fatalf("expected 2 merged hunks in a.go, got %d: %#v", len(aMatches), aMatches)
	}
	h0 := aMatches[0].(map[string]any)
	if h0["startLine"] != int64(1) || h0["endLine"] != int64(7) || !reflect.DeepEqual(h0["matchLines"], []any{int64(3), int64(5)}) {
		t.Fatalf("unexpected merged hunk 0 in a.go: %#v", h0)
	}
	h1 := aMatches[1].(map[string]any)
	if h1["startLine"] != int64(9) || h1["endLine"] != int64(13) || !reflect.DeepEqual(h1["matchLines"], []any{int64(11)}) {
		t.Fatalf("unexpected hunk 1 in a.go: %#v", h1)
	}
	// Verify line 12 (a context line, NOT a match line) had the secret redacted!
	h1Lines := h1["lines"].([]any)
	if len(h1Lines) != 5 {
		t.Fatalf("expected 5 lines in hunk 1 (9..13), got %d", len(h1Lines))
	}
	line12 := h1Lines[3].(map[string]any)
	if line12["line"] != int64(12) || line12["match"] != false || line12["text"] != "secret=***" {
		t.Fatalf("context line 12 secret redaction failed: %#v", line12)
	}

	// b.go: MATCH at line 2 and line 6 with context=2 -> [1..4] and [4..7] overlap at 4 -> single merged hunk [1..7]!
	bMatches := mc["bHunks"].(map[string]any)["matches"].([]any)
	if len(bMatches) != 1 {
		t.Fatalf("expected 1 merged hunk in b.go, got %d: %#v", len(bMatches), bMatches)
	}
	bh0 := bMatches[0].(map[string]any)
	if bh0["startLine"] != int64(1) || bh0["endLine"] != int64(7) || !reflect.DeepEqual(bh0["matchLines"], []any{int64(2), int64(6)}) {
		t.Fatalf("unexpected merged hunk in b.go: %#v", bh0)
	}

	// 3. Test offset pagination & exact truncation boundary across all 3 modes.
	resPage, err := sess.Submit(ctx, mode.Request{
		Code: `
			const fs = require("fs");
			// 5 matching files total: page size 2 -> pages [0..1] (trunc), [2..3] (trunc), [4] (not trunc).
			const fp1 = await fs.grep("MATCH", { mode: "files", maxMatches: 2, offset: 0 });
			const fp2 = await fs.grep("MATCH", { mode: "files", maxMatches: 2, offset: 2 });
			const fp3 = await fs.grep("MATCH", { mode: "files", maxMatches: 2, offset: 4 });
			// Exact fit (5 files, maxMatches: 5) must report truncated: false!
			const fExact = await fs.grep("MATCH", { mode: "files", maxMatches: 5, offset: 0 });
			// Offset past end returns empty with truncated: false.
			const fPast = await fs.grep("MATCH", { mode: "files", maxMatches: 5, offset: 20 });
			// Count pagination: offset 1, maxMatches 2 -> a.go, b.go (truncated: true)
			const cp = await fs.grep("MATCH", { mode: "count", maxMatches: 2, offset: 1 });
			// Content pagination with context hunks on a.go (2 hunks total)
			const hp1 = await fs.grep("MATCH", { path: "a.go", context: 2, maxMatches: 1, offset: 0 });
			const hp2 = await fs.grep("MATCH", { path: "a.go", context: 2, maxMatches: 1, offset: 1 });
			({ fp1, fp2, fp3, fExact, fPast, cp, hp1, hp2 })
		`,
	})
	if err != nil {
		t.Fatalf("grep pagination failed: %v (res=%+v)", err, resPage)
	}
	mp := resPage.Value.(map[string]any)
	checkPage := func(name string, gotAny any, wantMatches any, wantOffset int64, wantTrunc bool, wantReason string) {
		t.Helper()
		got := gotAny.(map[string]any)
		if !reflect.DeepEqual(got["matches"], wantMatches) {
			t.Errorf("%s matches = %#v, want %#v", name, got["matches"], wantMatches)
		}
		if got["offset"] != wantOffset {
			t.Errorf("%s offset = %v, want %d", name, got["offset"], wantOffset)
		}
		if got["truncated"] != wantTrunc {
			t.Errorf("%s truncated = %v, want %v", name, got["truncated"], wantTrunc)
		}
		reason, _ := got["truncatedReason"].(string)
		if reason != wantReason {
			t.Errorf("%s truncatedReason = %q, want %q", name, reason, wantReason)
		}
	}
	checkPage("fp1", mp["fp1"], []any{"README.md", "a.go"}, 0, true, "maxMatches")
	checkPage("fp2", mp["fp2"], []any{"b.go", "sub/c.ts"}, 2, true, "maxMatches")
	checkPage("fp3", mp["fp3"], []any{"sub/d.md"}, 4, false, "")
	checkPage("fExact", mp["fExact"], []any{"README.md", "a.go", "b.go", "sub/c.ts", "sub/d.md"}, 0, false, "")
	checkPage("fPast", mp["fPast"], []any{}, 20, false, "")
	checkPage("cp", mp["cp"], []any{
		map[string]any{"path": "a.go", "count": int64(3)},
		map[string]any{"path": "b.go", "count": int64(2)},
	}, 1, true, "maxMatches")

	hp1 := mp["hp1"].(map[string]any)
	hp2 := mp["hp2"].(map[string]any)
	if hp1["truncated"] != true || hp1["truncatedReason"] != "maxMatches" || len(hp1["matches"].([]any)) != 1 {
		t.Fatalf("hp1 unexpected: %#v", hp1)
	}
	if hp2["truncated"] != false || len(hp2["matches"].([]any)) != 1 {
		t.Fatalf("hp2 unexpected: %#v", hp2)
	}
	if hp2["matches"].([]any)[0].(map[string]any)["startLine"] != int64(9) {
		t.Fatalf("hp2 should return second hunk starting at line 9, got %#v", hp2["matches"])
	}

	// 4. Invalid option validation.
	for _, tc := range []struct {
		code    string
		wantErr string
	}{
		{`await require("fs").grep("x", { context: -1 })`, "context"},
		{`await require("fs").grep("x", { context: 11 })`, "context"},
		{`await require("fs").grep("x", { context: 1.5 })`, "context"},
		{`await require("fs").grep("x", { mode: "invalid" })`, "mode"},
		{`await require("fs").grep("x", { offset: -1 })`, "offset"},
		{`await require("fs").grep("x", { noIgnore: "true" })`, "noIgnore"},
		{`await require("fs").grep("x", { glob: 123 })`, "glob"},
		{`await require("fs").grep("x", { glob: "*.go\u0000" })`, "NUL"},
	} {
		rBad, err := sess.Submit(ctx, mode.Request{Code: tc.code})
		if err == nil || rBad.Error == nil || !strings.Contains(rBad.Error.Message, tc.wantErr) {
			t.Fatalf("code %s: expected error containing %q, got res=%+v err=%v", tc.code, tc.wantErr, rBad, err)
		}
	}
}

func TestFsGrepGitignoreNestedNegationAndNoIgnoreGuardrails(t *testing.T) {
	wsDir := t.TempDir()
	files := map[string]string{
		".gitignore":               "*.log\nbuild/\ndist/*\n!dist/keep.txt\n",
		"app.go":                   "NEEDLE in app.go\n",
		"debug.log":                "NEEDLE in root debug.log\n",
		"build/out.txt":            "NEEDLE in ignored dir build\n",
		"build/keep.txt":           "NEEDLE in ignored dir build (cannot re-include)\n",
		"dist/drop.txt":            "NEEDLE in dist/drop.txt\n",
		"dist/keep.txt":            "NEEDLE in dist/keep.txt\n",
		"logs/.gitignore":          "!important.log\n",
		"logs/debug.log":           "NEEDLE in logs/debug.log\n",
		"logs/important.log":       "NEEDLE in logs/important.log\n",
		"node_modules/pkg/idx.js":  "NEEDLE in node_modules\n",
		".git/config":              "NEEDLE in .git/config\n",
		".env":                     "NEEDLE=secret_env\n",
		"certs/private.key":        "NEEDLE private key\n",
		"custom_secret/vault.yaml": "NEEDLE custom protected\n",
	}
	for rel, body := range files {
		full := filepath.Join(wsDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	sess, cleanup := buildCodingSessionWithOpts(t, ApplyOptions{
		WorkDir:        wsDir,
		ConfineWorkDir: true,
		TrustMode:      true,
		PathGuard: pathguard.PathGuardConfig{
			ProtectedPaths: []string{"custom_secret/**"},
		},
	})
	defer cleanup()
	ctx := context.Background()

	res, err := sess.Submit(ctx, mode.Request{
		Code: `
			const fs = require("fs");
			const defFiles = (await fs.grep("NEEDLE", { mode: "files" })).matches;
			const subFiles = (await fs.grep("NEEDLE", { path: "logs", mode: "files" })).matches;
			const noIgnoreFiles = (await fs.grep("NEEDLE", { mode: "files", noIgnore: true })).matches;
			({ defFiles, subFiles, noIgnoreFiles })
		`,
	})
	if err != nil {
		t.Fatalf("gitignore grep failed: %v (res=%+v)", err, res)
	}
	m := res.Value.(map[string]any)

	// Default respects root .gitignore, nested logs/.gitignore negation, and skips node_modules/.git/sensitive paths.
	wantDef := []any{"app.go", "dist/keep.txt", "logs/important.log"}
	if !reflect.DeepEqual(m["defFiles"], wantDef) {
		t.Fatalf("defFiles = %#v, want %#v", m["defFiles"], wantDef)
	}

	// Grepping subdirectory "logs" MUST still inherit ancestor root .gitignore (*.log) AND apply logs/.gitignore (!important.log)!
	wantSub := []any{"logs/important.log"}
	if !reflect.DeepEqual(m["subFiles"], wantSub) {
		t.Fatalf("subFiles = %#v, want %#v", m["subFiles"], wantSub)
	}

	// noIgnore: true includes gitignored files & node_modules, but MUST STILL block .git, .env, *.key, and custom_secret/**!
	wantNoIgnore := []any{
		"app.go",
		"build/keep.txt",
		"build/out.txt",
		"debug.log",
		"dist/drop.txt",
		"dist/keep.txt",
		"logs/debug.log",
		"logs/important.log",
		"node_modules/pkg/idx.js",
	}
	if !reflect.DeepEqual(m["noIgnoreFiles"], wantNoIgnore) {
		t.Fatalf("noIgnoreFiles = %#v, want %#v", m["noIgnoreFiles"], wantNoIgnore)
	}
}

func TestFsGrepScanFileLimitTruncation(t *testing.T) {
	wsDir := t.TempDir()
	for i := 0; i < 6; i++ {
		name := fmt.Sprintf("f%02d.txt", i)
		if err := os.WriteFile(filepath.Join(wsDir, name), []byte("no match here\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	origCap := grepMaxScannedFiles
	grepMaxScannedFiles = 4
	t.Cleanup(func() { grepMaxScannedFiles = origCap })

	sess, cleanup := buildCodingSession(t, wsDir)
	defer cleanup()
	ctx := context.Background()

	// 6 files > cap 4 -> truncated: true, truncatedReason: "maxFiles"
	rHit, err := sess.Submit(ctx, mode.Request{
		Code: `await require("fs").grep("NEVER_FOUND")`,
	})
	if err != nil {
		t.Fatalf("scan limit grep failed: %v", err)
	}
	mHit := rHit.Value.(map[string]any)
	if mHit["truncated"] != true || mHit["truncatedReason"] != "maxFiles" {
		t.Fatalf("expected truncated=true reason=maxFiles, got %#v", mHit)
	}

	// Exact fit: cap 6 for 6 files -> truncated: false!
	grepMaxScannedFiles = 6
	rExact, err := sess.Submit(ctx, mode.Request{
		Code: `await require("fs").grep("NEVER_FOUND")`,
	})
	if err != nil {
		t.Fatalf("scan exact grep failed: %v", err)
	}
	mExact := rExact.Value.(map[string]any)
	if mExact["truncated"] != false {
		t.Fatalf("expected truncated=false when file count == cap, got %#v", mExact)
	}
}

func TestFsReadAndGrepRedactMultilineSecrets(t *testing.T) {
	wsDir := t.TempDir()
	const multilineSecret = "sk-part-one-123\nsk-part-two-456"
	// Physical lines:
	// 1: header sk-part-one-123
	// 2: sk-part-two-456 footer
	// 3: normal line
	body := "header " + multilineSecret + " footer\nnormal line\n"
	if err := os.WriteFile(filepath.Join(wsDir, "multi.txt"), []byte(body), 0o600); err != nil {
		t.Fatalf("write multi.txt: %v", err)
	}

	sess, cleanup := buildCodingSessionWithOpts(t, ApplyOptions{
		WorkDir:      wsDir,
		TrustMode:    true,
		SecretValues: []string{multilineSecret},
	})
	defer cleanup()

	res, err := sess.Submit(context.Background(), mode.Request{
		Code: `
			const fs = require("fs");
			const rPlain = await fs.read("multi.txt");
			const rNum = await fs.read("multi.txt", { numbered: true });
			const rL1 = await fs.read("multi.txt", { startLine: 1, endLine: 1, numbered: true });
			const rL3 = await fs.read("multi.txt", { startLine: 3, endLine: 3, numbered: true });
			const gCtx = await fs.grep("normal", { context: 1 });
			({
				plain: rPlain.content,
				num: rNum.content,
				l1: rL1.content,
				l3: rL3.content,
				grepHunk: gCtx.matches[0],
			})
		`,
	})
	if err != nil {
		t.Fatalf("multiline secret test failed: %v (res=%+v)", err, res)
	}
	m := res.Value.(map[string]any)
	if m["plain"] != "header *** footer\nnormal line\n" {
		t.Fatalf("plain = %q", m["plain"])
	}
	// Line-range & numbered reads preserve exact physical line numbers while redacting every secret line!
	if m["num"] != "1: header ***\n2: *** footer\n3: normal line\n" {
		t.Fatalf("numbered leaked or shifted multiline secret lines: %q", m["num"])
	}
	if m["l1"] != "1: header ***\n" {
		t.Fatalf("startLine=1,endLine=1 leaked line 2: %q", m["l1"])
	}
	if m["l3"] != "3: normal line\n" {
		t.Fatalf("startLine=3,endLine=3 shifted physical line number: %q", m["l3"])
	}
	hunk := m["grepHunk"].(map[string]any)
	if hunk["startLine"] != int64(2) || hunk["endLine"] != int64(3) || !reflect.DeepEqual(hunk["matchLines"], []any{int64(3)}) {
		t.Fatalf("grep hunk shifted physical line numbers: %#v", hunk)
	}
	lines := hunk["lines"].([]any)
	if lines[0].(map[string]any)["text"] != "*** footer" || lines[1].(map[string]any)["text"] != "normal line" {
		t.Fatalf("grep context leaked multiline secret: %#v", lines)
	}
}

func TestFsGrepContextOutputCapAndSingleFileGlobConsistency(t *testing.T) {
	wsDir := t.TempDir()
	// 1. Dense matching file: every line matches; context=5 splits deterministically
	//    every grepMaxHunkLines so callers can paginate through every match cleanly.
	var dense strings.Builder
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&dense, "MATCH line %02d\n", i)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "dense.txt"), []byte(dense.String()), 0o600); err != nil {
		t.Fatalf("write dense.txt: %v", err)
	}
	// 2. Subdir file to verify single-file vs directory glob consistency & root-anchored globs.
	if err := os.MkdirAll(filepath.Join(wsDir, "sub"), 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "root.go"), []byte("MATCH root\n"), 0o600); err != nil {
		t.Fatalf("write root.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "sub", "a.go"), []byte("MATCH sub\n"), 0o600); err != nil {
		t.Fatalf("write sub/a.go: %v", err)
	}

	origHunk := grepMaxHunkLines
	origLines := grepMaxContextLines
	grepMaxHunkLines = 12
	grepMaxContextLines = 24
	t.Cleanup(func() {
		grepMaxHunkLines = origHunk
		grepMaxContextLines = origLines
	})

	sess, cleanup := buildCodingSession(t, wsDir)
	defer cleanup()
	ctx := context.Background()

	res, err := sess.Submit(ctx, mode.Request{
		Code: `
			const fs = require("fs");
			// 30 lines split into 3 deterministic hunks: [1..12], [13..24], [25..30].
			// Page 1 (offset 0, maxMatches 1) -> [1..12], truncated: true (maxMatches)
			const p1 = await fs.grep("MATCH", { path: "dense.txt", context: 5, maxMatches: 1, offset: 0 });
			// Page 2 (offset 1, maxMatches 1) -> [13..24], truncated: true (maxMatches)
			const p2 = await fs.grep("MATCH", { path: "dense.txt", context: 5, maxMatches: 1, offset: 1 });
			// Page 3 (offset 2, maxMatches 1) -> [25..30], truncated: false!
			const p3 = await fs.grep("MATCH", { path: "dense.txt", context: 5, maxMatches: 1, offset: 2 });
			// Unpaginated call hits grepMaxContextLines=24 -> 2 hunks [1..12], [13..24], truncated: true (maxOutput)
			const capAll = await fs.grep("MATCH", { path: "dense.txt", context: 5 });
			// Consistent single-file vs directory glob semantics:
			const fileMatch = await fs.grep("MATCH", { path: "sub/a.go", glob: "*.go", mode: "files" });
			const fileSubSlash = await fs.grep("MATCH", { path: "sub/a.go", glob: "sub/*.go", mode: "files" });
			const dirSubSlash = await fs.grep("MATCH", { path: "sub", glob: "sub/*.go", mode: "files" });
			// Trailing slash directory glob "sub/" matches sub/a.go
			const dirTrailSlash = await fs.grep("MATCH", { glob: "sub/", mode: "files" });
			// Root-anchored glob "/*.go" matches root.go ONLY, not sub/a.go.
			const rootAnchored = await fs.grep("MATCH", { glob: "/*.go", mode: "files" });
			({
				p1, p2, p3, capAll,
				fileMatch: fileMatch.matches,
				fileSubSlash: fileSubSlash.matches,
				dirSubSlash: dirSubSlash.matches,
				dirTrailSlash: dirTrailSlash.matches,
				rootAnchored: rootAnchored.matches,
			})
		`,
	})
	if err != nil {
		t.Fatalf("context cap / glob consistency failed: %v (res=%+v)", err, res)
	}
	m := res.Value.(map[string]any)
	p1 := m["p1"].(map[string]any)
	p2 := m["p2"].(map[string]any)
	p3 := m["p3"].(map[string]any)
	capAll := m["capAll"].(map[string]any)

	if p1["truncated"] != true || p1["truncatedReason"] != "maxMatches" || p1["matches"].([]any)[0].(map[string]any)["endLine"] != int64(12) {
		t.Fatalf("p1 mismatch: %#v", p1)
	}
	if p2["truncated"] != true || p2["truncatedReason"] != "maxMatches" || p2["matches"].([]any)[0].(map[string]any)["startLine"] != int64(13) || p2["matches"].([]any)[0].(map[string]any)["endLine"] != int64(24) {
		t.Fatalf("p2 mismatch: %#v", p2)
	}
	if p3["truncated"] != false || p3["matches"].([]any)[0].(map[string]any)["startLine"] != int64(25) || p3["matches"].([]any)[0].(map[string]any)["endLine"] != int64(30) {
		t.Fatalf("p3 mismatch: %#v", p3)
	}
	if capAll["truncated"] != true || capAll["truncatedReason"] != "maxOutput" || len(capAll["matches"].([]any)) != 2 {
		t.Fatalf("capAll mismatch: %#v", capAll)
	}
	if !reflect.DeepEqual(m["fileMatch"], []any{"sub/a.go"}) {
		t.Fatalf("fileMatch = %#v", m["fileMatch"])
	}
	if !reflect.DeepEqual(m["fileSubSlash"], []any{}) || !reflect.DeepEqual(m["dirSubSlash"], []any{}) {
		t.Fatalf("single-file and dir glob mismatch: file=%#v dir=%#v", m["fileSubSlash"], m["dirSubSlash"])
	}
	if !reflect.DeepEqual(m["dirTrailSlash"], []any{"sub/a.go"}) {
		t.Fatalf("dirTrailSlash = %#v, want [sub/a.go]", m["dirTrailSlash"])
	}
	if !reflect.DeepEqual(m["rootAnchored"], []any{"root.go"}) {
		t.Fatalf("rootAnchored = %#v, want [root.go]", m["rootAnchored"])
	}
}
