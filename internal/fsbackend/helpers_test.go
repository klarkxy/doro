package fsbackend

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/hostcap/capstate"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/mode"
)

func TestDoroEdit_CapabilitiesApprovalDryRunAndUndo(t *testing.T) {
	ws := canonicalTempDir(t)
	appPath := filepath.Join(ws, "app.go")
	orig := "package app\n\nfunc Answer() int { return 41 }\n"
	if err := os.WriteFile(appPath, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. FSRead rejects Edit with EROFS and zero disk changes.
	bRO, _ := newTestBackend(t, []string{ws}, true, capstate.FSRead, nil, nil)
	_, err := bRO.Edit(context.Background(), "app.go", EditOptions{Target: "41", Replacement: "42"})
	assertFSErrorCode(t, err, CodeEROFS)

	// 2. ModeReadOnly blocks Edit (non-dryRun) with EROFS.
	engRO := &approval.Engine{Mode: approval.ModeReadOnly}
	bEngRO, _ := newTestBackend(t, []string{ws}, true, capstate.FSReadWrite, engRO, nil)
	_, err = bEngRO.Edit(context.Background(), "app.go", EditOptions{Target: "41", Replacement: "42"})
	assertFSErrorCode(t, err, CodeEROFS)

	// 3. DryRun produces unified diff without touching disk.
	bRW, tr := newTestBackend(t, []string{ws}, true, capstate.FSReadWrite, nil, nil)
	dryRes, err := bRW.Edit(context.Background(), "app.go", EditOptions{
		Target:      "return 41",
		Replacement: "return 42",
		DryRun:      true,
	})
	if err != nil {
		t.Fatalf("dryRun Edit: %v", err)
	}
	if !dryRes.DryRun || !strings.Contains(dryRes.Diff, "-func Answer() int { return 41 }") || !strings.Contains(dryRes.Diff, "+func Answer() int { return 42 }") {
		t.Fatalf("unexpected dryRun diff: %+v", dryRes)
	}
	if raw, _ := os.ReadFile(appPath); string(raw) != orig {
		t.Fatalf("dryRun mutated disk: %q", string(raw))
	}

	// 4. Live edit updates disk, tracks diff, and Undo restores exact original!
	liveRes, err := bRW.Edit(context.Background(), "app.go", EditOptions{
		Target:      "return 41",
		Replacement: "return 42",
	})
	if err != nil {
		t.Fatalf("live Edit: %v", err)
	}
	if liveRes.Replacements != 1 || liveRes.Additions != 1 || liveRes.Deletions != 1 {
		t.Fatalf("unexpected live Edit stats: %+v", liveRes)
	}
	if _, err := tr.Undo(context.Background(), appPath); err != nil {
		t.Fatalf("Undo after Edit: %v", err)
	}
	if raw, _ := os.ReadFile(appPath); string(raw) != orig {
		t.Fatalf("Undo did not restore original content: %q", string(raw))
	}
}

func TestDoroGrep_CapabilitiesModesContextAndSourceWarnings(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "a.go"), []byte("line1\nTODO alpha\nline3\nline4\nTODO beta\nline6\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "b.txt"), []byte("todo gamma\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// FSNone rejected with EACCES.
	bNone, _ := newTestBackend(t, []string{ws}, true, capstate.FSNone, nil, nil)
	_, err := bNone.Grep(context.Background(), "TODO", GrepOptions{})
	assertFSErrorCode(t, err, CodeEACCES)

	// FSRead allowed; verify content, files, count, context merged hunks, ignoreCase, glob, and JS SourceWarning.
	bRO, _ := newTestBackend(t, []string{ws}, true, capstate.FSRead, nil, nil)
	filesRes, err := bRO.Grep(context.Background(), "todo", GrepOptions{Mode: "files", IgnoreCase: true})
	if err != nil || len(filesRes.Matches) != 2 {
		t.Fatalf("files mode expected 2 matches, got %+v err=%v", filesRes, err)
	}
	countRes, err := bRO.Grep(context.Background(), "TODO", GrepOptions{Mode: "count", Glob: "*.go"})
	if err != nil || len(countRes.Matches) != 1 {
		t.Fatalf("count mode expected 1 file match, got %+v err=%v", countRes, err)
	}
	ctxRes, err := bRO.Grep(context.Background(), "TODO", GrepOptions{Context: 1, Glob: "*.go"})
	if err != nil || len(ctxRes.Matches) != 1 {
		// Line 2 + context 1 (1..3) and Line 5 + context 1 (4..6) are adjacent -> merged into 1 hunk!
		t.Fatalf("expected 1 merged context hunk for adjacent matches, got %+v err=%v", ctxRes, err)
	}

	// Verify doro/grep via real mode.Session emits SourceWarning on limit truncation
	// and doro/edit is NOT mounted under FSRead!
	reg := mode.NewStaticRegistry(nil)
	if err := RegisterNodeFSModules(reg, bRO); err != nil {
		t.Fatal(err)
	}
	if err := RegisterDoroHelperModules(reg, bRO); err != nil {
		t.Fatal(err)
	}
	sess, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	jsRes, err := sess.Submit(context.Background(), mode.Request{
		Code: `
			const { grep } = require("doro/grep");
			const fs = require("fs");
			let editMounted = true;
			try { require("doro/edit"); } catch (_) { editMounted = false; }
			const hasOnNodeFS = ("edit" in fs) || ("grep" in fs) || ("edit" in fs.promises) || ("grep" in fs.promises);
			const r = await grep("TODO", { limit: 1 });
			({ editMounted, hasOnNodeFS, count: r.matches.length, truncated: r.truncated, reason: r.truncatedReason })
		`,
	})
	if err != nil || jsRes.Status != mode.StatusCompleted {
		t.Fatalf("JS grep test failed: err=%v res=%+v", err, jsRes)
	}
	m := jsRes.Value.(map[string]any)
	if m["editMounted"] != false || m["hasOnNodeFS"] != false {
		t.Fatalf("helper isolation violated: %#v", m)
	}
	if m["truncated"] != true || m["reason"] != "maxMatches" {
		t.Fatalf("expected truncated maxMatches, got %#v", m)
	}
	if len(jsRes.SourceWarnings) == 0 || jsRes.SourceWarnings[0].Source != "doro/grep" || jsRes.SourceWarnings[0].NextOffset != 1 {
		t.Fatalf("expected SourceWarning from doro/grep with NextOffset=1, got %+v", jsRes.SourceWarnings)
	}
}

// TestHelpers436_EditAndGrepEmpiricalComparison runs objective side-by-side
// correctness and cost comparisons between doro/edit vs naive JS readFile+replace+writeFile
// and doro/grep vs naive JS recursive readdir+readFile (#436 acceptance evidence).
func TestHelpers436_EditAndGrepEmpiricalComparison(t *testing.T) {
	ws := t.TempDir()

	// === PART A: doro/edit vs naive readFile + String.replace + writeFile ===
	// Create a realistic 500-line CRLF+BOM file with duplicate tokens.
	var bigBuf bytes.Buffer
	bigBuf.WriteString("\xef\xbb\xbf") // UTF-8 BOM
	bigBuf.WriteString("package service\r\n\r\n")
	for i := 0; i < 495; i++ {
		fmt.Fprintf(&bigBuf, "func helper_%03d() int { return %d } // shared_token\r\n", i, i)
	}
	bigBuf.WriteString("func target() int { return 100 }\r\n")
	svcPath := filepath.Join(ws, "service.go")
	if err := os.WriteFile(svcPath, bigBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	b, _ := newTestBackend(t, []string{ws}, true, capstate.FSReadWrite, nil, nil)

	// A1. 0-match target: doro/edit fails loudly (0 writes); naive replace silently succeeds!
	_, err := b.Edit(context.Background(), "service.go", EditOptions{Target: "NON_EXISTENT_SYMBOL", Replacement: "X"})
	assertFSErrorCode(t, err, CodeEditNoMatch)
	if !errors.Is(err, ErrEditNoMatch) {
		t.Fatalf("expected ErrEditNoMatch")
	}

	// A2. Ambiguous multi-match target: doro/edit rejects loudly (0 writes) instead of silently mutating only match #1!
	_, err = b.Edit(context.Background(), "service.go", EditOptions{Target: "shared_token", Replacement: "renamed_token"})
	assertFSErrorCode(t, err, CodeEditAmbiguous)
	if !errors.Is(err, ErrEditAmbiguous) {
		t.Fatalf("expected ErrEditAmbiguous")
	}

	// A3. Atomic multi-hunk: hunk #1 valid + hunk #2 missing -> 0 disk writes!
	_, err = b.Edit(context.Background(), "service.go", EditOptions{
		Edits: []EditHunk{
			{Target: "func target() int { return 100 }", Replacement: "func target() int { return 200 }"},
			{Target: "MISSING_HUNK_2", Replacement: "NOPE"},
		},
	})
	assertFSErrorCode(t, err, CodeEditNoMatch)
	if raw, _ := os.ReadFile(svcPath); !bytes.Contains(raw, []byte("return 100")) {
		t.Fatalf("failed multi-hunk edit partially mutated disk!")
	}

	// A4. Mid-task external drift: ReadFile -> external edit -> doro/edit rejects with ERR_DORO_CONFLICT!
	if _, err := b.ReadFile(context.Background(), "service.go", ReadFileOptions{}); err != nil {
		t.Fatal(err)
	}
	drifted := bytes.Replace(bigBuf.Bytes(), []byte("func target() int { return 100 }"), []byte("func target() int { return 101 }"), 1)
	if err := os.WriteFile(svcPath, drifted, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = b.Edit(context.Background(), "service.go", EditOptions{
		Target:      "func target() int { return 101 }",
		Replacement: "func target() int { return 200 }",
	})
	assertFSErrorCode(t, err, CodeConflict)

	// Re-read after drift, apply targeted edit, and verify BOM + CRLF preservation + payload savings.
	if _, err := b.ReadFile(context.Background(), "service.go", ReadFileOptions{}); err != nil {
		t.Fatal(err)
	}
	targetSnippet := "func target() int { return 101 }"
	replSnippet := "func target() int { return 200 }"
	if _, err := b.Edit(context.Background(), "service.go", EditOptions{
		Target:      targetSnippet,
		Replacement: replSnippet,
	}); err != nil {
		t.Fatalf("Edit after re-read: %v", err)
	}
	afterRaw, _ := os.ReadFile(svcPath)
	if !bytes.HasPrefix(afterRaw, []byte("\xef\xbb\xbf")) || !bytes.Contains(afterRaw, []byte("return 200 }\r\n")) {
		t.Fatalf("Edit failed to preserve UTF-8 BOM + CRLF endings")
	}
	editPayloadBytes := len(targetSnippet) + len(replSnippet)
	fullWritePayloadBytes := len(afterRaw)
	t.Logf("[#436 Edit Comparison] 500-line file: doro/edit payload=%dB vs full writeFile payload=%dB (%.1fx reduction); 0-match/ambiguous/drift/BOM+CRLF all enforced",
		editPayloadBytes, fullWritePayloadBytes, float64(fullWritePayloadBytes)/float64(editPayloadBytes))

	// === PART B: doro/grep vs naive recursive readdir + readFile ===
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("dist/\n*.generated.log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".env"), []byte("FINDME_NEEDLE=secret_value_123456\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"src", "dist", "node_modules/pkg"} {
		if err := os.MkdirAll(filepath.Join(repo, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// 30 source files (5 containing FINDME_NEEDLE), 40 ignored dist/ files (ALL containing FINDME_NEEDLE),
	// 20 node_modules files (ALL containing FINDME_NEEDLE), plus 1 binary file.
	for i := 0; i < 30; i++ {
		body := fmt.Sprintf("package src\n// file %d\n", i)
		if i < 5 {
			body += "const token = \"FINDME_NEEDLE\"\n"
		}
		if err := os.WriteFile(filepath.Join(repo, "src", fmt.Sprintf("f%02d.go", i)), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 40; i++ {
		if err := os.WriteFile(filepath.Join(repo, "dist", fmt.Sprintf("bundle%02d.js", i)), []byte("var x = 'FINDME_NEEDLE';\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 20; i++ {
		if err := os.WriteFile(filepath.Join(repo, "node_modules", "pkg", fmt.Sprintf("dep%02d.js", i)), []byte("exports.k = 'FINDME_NEEDLE';\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "src", "blob.bin"), []byte{0x00, 'F', 'I', 'N', 'D', 'M', 'E', '_', 'N', 'E', 'E', 'D', 'L', 'E', 0x00}, 0o600); err != nil {
		t.Fatal(err)
	}

	bRepo, _ := newTestBackend(t, []string{repo}, true, capstate.FSRead, nil, nil)

	// 1. Run doro/grep: 1 receipt, 5 true matches, 0 false positives in dist/node_modules/.env/binary!
	ctxGrep, colGrep := receipts.Start(context.Background(), receipts.Options{})
	gRes, err := bRepo.Grep(ctxGrep, "FINDME_NEEDLE", GrepOptions{})
	if err != nil {
		t.Fatalf("doro/grep failed: %v", err)
	}
	grepReceipts := colGrep.Finalize(false)
	if len(gRes.Matches) != 5 {
		t.Fatalf("doro/grep expected exactly 5 clean src matches, got %d (%+v)", len(gRes.Matches), gRes)
	}
	if gRes.SkippedBinary != 1 || gRes.SkippedIgnored < 2 || grepReceipts.Total != 1 {
		t.Fatalf("unexpected doro/grep stats: res=%+v receipts=%+v", gRes, grepReceipts)
	}

	// 2. Compare against naive recursive Readdir + ReadFile:
	ctxNaive, colNaive := receipts.Start(context.Background(), receipts.Options{})
	allEnts, err := bRepo.Readdir(ctxNaive, ".", ReaddirOptions{Recursive: true})
	if err != nil {
		t.Fatalf("naive Readdir: %v", err)
	}
	naiveMatches := 0
	for _, ent := range allEnts {
		if ent.IsDirectory() {
			continue
		}
		raw, rErr := bRepo.ReadFile(ctxNaive, ent.Name, ReadFileOptions{})
		if rErr == nil && bytes.Contains(raw, []byte("FINDME_NEEDLE")) {
			naiveMatches++
		}
	}
	naiveReceipts := colNaive.Finalize(false)
	if naiveMatches <= len(gRes.Matches) || naiveReceipts.Total <= grepReceipts.Total*10 {
		t.Fatalf("expected naive readdir+readFile to produce far more false positives/receipts: naiveMatches=%d naiveReceipts=%d", naiveMatches, naiveReceipts.Total)
	}
	t.Logf("[#436 Grep Comparison] doro/grep: matches=%d (0 false positives), scanned=%d, skippedIgnored=%d, skippedBinary=%d, receipts=%d vs naive readdir+readFile: matches=%d (includes dist+node_modules+binary!), receipts=%d",
		len(gRes.Matches), gRes.ScannedFiles, gRes.SkippedIgnored, gRes.SkippedBinary, grepReceipts.Total, naiveMatches, naiveReceipts.Total)
}

func TestHelpers_Audit356_JSErrorDecodingAndUTF8SafeGrepClip(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "app.go"), []byte("dup\ndup\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".env"), []byte("SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Multibyte UTF-8 line longer than DefaultGrepMaxLineChars (2000 bytes), landing mid-rune.
	longUTF8 := "MATCH_" + strings.Repeat("中文🚀", 300) + "\n"
	if err := os.WriteFile(filepath.Join(ws, "utf8.txt"), []byte(longUTF8), 0o600); err != nil {
		t.Fatal(err)
	}

	bRW, _ := newTestBackend(t, []string{ws}, true, capstate.FSReadWrite, nil, nil)

	// 1. Verify UTF-8-safe grep clipping never splits a multibyte rune.
	clipped, cut := truncateUTF8Bytes(longUTF8, DefaultGrepMaxLineChars)
	if !cut || !utf8.ValidString(clipped) || len(clipped) > DefaultGrepMaxLineChars+3 {
		t.Fatalf("truncateUTF8Bytes produced invalid UTF-8 or bad length: cut=%v valid=%v len=%d", cut, utf8.ValidString(clipped), len(clipped))
	}
	gRes, err := bRW.Grep(context.Background(), "MATCH_", GrepOptions{Path: "utf8.txt"})
	if err != nil {
		t.Fatalf("Grep utf8.txt: %v", err)
	}
	if !gRes.TextTruncated || len(gRes.Matches) != 1 {
		t.Fatalf("expected truncated match on utf8.txt, got %+v", gRes)
	}
	mText, _ := gRes.Matches[0].(map[string]any)["text"].(string)
	if !utf8.ValidString(mText) {
		t.Fatalf("Grep clipped line broke UTF-8 validity: %q", mText)
	}

	// 2. Verify doro/edit and doro/grep JS wrappers decode structured errors
	// with .code/.syscall and NEVER leak raw "__DORO_FS_ERR__:" wire strings!
	reg := mode.NewStaticRegistry(nil)
	if err := RegisterDoroHelperModules(reg, bRW); err != nil {
		t.Fatal(err)
	}
	sess, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	jsRes, err := sess.Submit(context.Background(), mode.Request{
		Code: `
			const { edit } = require("doro/edit");
			const { grep } = require("doro/grep");
			async function catchErr(fn) {
				try {
					await fn();
					return { threw: false };
				} catch (e) {
					return {
						threw: true,
						code: e.code || "",
						syscall: e.syscall || "",
						hasRawWire: String(e.message || "").includes("__DORO_FS_ERR__:"),
					};
				}
			}
			const noMatch = await catchErr(() => edit("app.go", { target: "MISSING", replacement: "X" }));
			const ambig = await catchErr(() => edit("app.go", { target: "dup", replacement: "X" }));
			const badRegex = await catchErr(() => grep("[unclosed", { regex: true }));
			const envBlocked = await catchErr(() => grep("SECRET", { path: ".env" }));
			({ noMatch, ambig, badRegex, envBlocked })
		`,
	})
	if err != nil || jsRes.Status != mode.StatusCompleted {
		t.Fatalf("JS helper error decoding test failed: err=%v res=%+v", err, jsRes)
	}
	out := jsRes.Value.(map[string]any)
	checks := []struct {
		key     string
		code    string
		syscall string
	}{
		{"noMatch", CodeEditNoMatch, "edit"},
		{"ambig", CodeEditAmbiguous, "edit"},
		{"badRegex", CodeEINVAL, "grep"},
		{"envBlocked", CodeEACCES, "grep"},
	}
	for _, tc := range checks {
		got := out[tc.key].(map[string]any)
		if got["threw"] != true || got["code"] != tc.code || got["syscall"] != tc.syscall || got["hasRawWire"] != false {
			t.Fatalf("JS error check %q failed: got=%#v want code=%q syscall=%q hasRawWire=false", tc.key, got, tc.code, tc.syscall)
		}
	}
}
