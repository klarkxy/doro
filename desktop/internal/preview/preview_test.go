package preview

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func writeTestFile(t *testing.T, p string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0644); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceContainmentAndSymlinkEscape(t *testing.T) {
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	writeTestFile(t, filepath.Join(ws, "ok.txt"), []byte("hello"))
	writeTestFile(t, filepath.Join(outside, "secret.txt"), []byte("top-secret"))

	// Relative traversal and absolute escape rejected.
	for _, bad := range []string{"../outside/secret.txt", filepath.Join(outside, "secret.txt"), "sub/../../outside/secret.txt"} {
		_, err := LoadFile(ws, bad, nil)
		if !errors.Is(err, ErrUnauthorizedPath) {
			t.Errorf("path %q: want ErrUnauthorizedPath, got %v", bad, err)
		}
		if !strings.Contains(HumanMessage(err), "无权") {
			t.Errorf("path %q: unexpected message %q", bad, HumanMessage(err))
		}
	}

	// Symlink or Windows NTFS junction escape rejected both in LoadFile and ListDir.
	linkPath := filepath.Join(ws, "escaped")
	linked := false
	if err := os.Symlink(outside, linkPath); err == nil {
		linked = true
	} else if runtime.GOOS == "windows" {
		if err := exec.Command("cmd", "/c", "mklink", "/J", linkPath, outside).Run(); err == nil {
			linked = true
		}
	}
	if linked {
		if _, err := LoadFile(ws, "escaped/secret.txt", nil); !errors.Is(err, ErrUnauthorizedPath) {
			t.Fatalf("symlink/junction escape allowed: %v", err)
		}
		listing, err := ListDir(ws, ".")
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range listing.Entries {
			if e.Name == "escaped" {
				t.Fatal("ListDir leaked escaping symlink/junction entry")
			}
		}
	}
}

func TestOversizedMissingAndBinaryFiles(t *testing.T) {
	ws := t.TempDir()
	writeTestFile(t, filepath.Join(ws, "huge.txt"), make([]byte, MaxPreviewBytes+1))
	writeTestFile(t, filepath.Join(ws, "blob.bin"), []byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0x01, 0x02})

	if _, err := LoadFile(ws, "huge.txt", nil); !errors.Is(err, ErrOversized) {
		t.Fatalf("expected ErrOversized, got %v", err)
	}
	if _, err := LoadFile(ws, "missing.txt", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	doc, err := LoadFile(ws, "blob.bin", nil)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Kind != KindBinary || doc.Binary == nil || !strings.HasPrefix(doc.Binary.HexPrefix, "89 50 4e 47 00") {
		t.Fatalf("unexpected binary preview: %+v", doc)
	}
}

func TestCSVJSONStaticHTMLAndRedaction(t *testing.T) {
	ws := t.TempDir()
	writeTestFile(t, filepath.Join(ws, "metrics.csv"), []byte("region,visits,secret\nBeijing,42,SECRET_TOKEN\nShanghai,58,ok\n"))
	writeTestFile(t, filepath.Join(ws, "rows.json"), []byte(`[{"name":"Ada","score":98},{"name":"Grace","score":99}]`))
	writeTestFile(t, filepath.Join(ws, "broken.json"), []byte(`{"bad": `))
	writeTestFile(t, filepath.Join(ws, "page.html"), []byte(`<html><body><script>alert("SECRET_TOKEN")</script></body></html>`))
	writeTestFile(t, filepath.Join(ws, "icon.svg"), []byte(`<svg onload="evil()"><circle r="5"/></svg>`))

	redact := strings.NewReplacer("SECRET_TOKEN", "[REDACTED]").Replace

	csvDoc, err := LoadFile(ws, "metrics.csv", redact)
	if err != nil {
		t.Fatal(err)
	}
	if csvDoc.Kind != KindTable || csvDoc.Table == nil || len(csvDoc.Table.Rows) != 2 {
		t.Fatalf("unexpected csv doc: %+v", csvDoc)
	}
	if strings.Contains(csvDoc.Text, "SECRET_TOKEN") || csvDoc.Table.Rows[0][2] != "[REDACTED]" {
		t.Fatalf("redaction bypassed in CSV: text=%q row=%v", csvDoc.Text, csvDoc.Table.Rows[0])
	}

	jsonDoc, err := LoadFile(ws, "rows.json", redact)
	if err != nil || jsonDoc.Kind != KindTable || jsonDoc.Table == nil || len(jsonDoc.Table.Columns) != 2 {
		t.Fatalf("unexpected json table: doc=%+v err=%v", jsonDoc, err)
	}

	brokenDoc, err := LoadFile(ws, "broken.json", redact)
	if err != nil || brokenDoc.ParseError == "" {
		t.Fatalf("expected JSON parse error captured cleanly, doc=%+v err=%v", brokenDoc, err)
	}

	for _, name := range []string{"page.html", "icon.svg"} {
		webDoc, err := LoadFile(ws, name, redact)
		if err != nil {
			t.Fatal(err)
		}
		if webDoc.Kind != KindStaticWeb || !strings.Contains(webDoc.Notice, "不执行 HTML/SVG 脚本") {
			t.Fatalf("%s must stay static read-only in v0.1: %+v", name, webDoc)
		}
		if strings.Contains(webDoc.Text, "SECRET_TOKEN") {
			t.Fatalf("redaction bypassed in %s", name)
		}
	}
}

func TestFreshnessDetectionAndDraftFormatting(t *testing.T) {
	ws := t.TempDir()
	f := filepath.Join(ws, "notes.md")
	writeTestFile(t, f, []byte("# v1\n"))

	doc, err := LoadFile(ws, "notes.md", nil)
	if err != nil {
		t.Fatal(err)
	}
	if CheckFreshness(ws, doc) != Fresh {
		t.Fatal("expected Fresh")
	}

	// Modify file content + advance modtime to simulate external edit.
	writeTestFile(t, f, []byte("# v2 updated\n"))
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(f, future, future)
	if CheckFreshness(ws, doc) != Changed {
		t.Fatal("expected Changed after disk edit")
	}

	_ = os.Remove(f)
	if CheckFreshness(ws, doc) != Deleted {
		t.Fatal("expected Deleted after removal")
	}

	redact := strings.NewReplacer("secret-key", "***").Replace
	draft := FormatErrorDraft("config.json", "invalid secret-key near line 2", redact)
	if strings.Contains(draft, "secret-key") || !strings.Contains(draft, "config.json") {
		t.Fatalf("bad error draft: %q", draft)
	}
}

func TestBinarySecretRedactionJSONPrecisionUTF8BoundaryAndWideCSV(t *testing.T) {
	ws := t.TempDir()
	redact := strings.NewReplacer("TOP_SECRET_99", "[REDACTED]").Replace

	// 1. Binary containing a registered secret must hide reversible hex bytes.
	writeTestFile(t, filepath.Join(ws, "leak.bin"), append([]byte("TOP_SECRET_99"), 0x00, 0x01, 0x02))
	binDoc, err := LoadFile(ws, "leak.bin", redact)
	if err != nil {
		t.Fatal(err)
	}
	if binDoc.Kind != KindBinary || binDoc.Binary == nil || !binDoc.Binary.Redacted || strings.Contains(binDoc.Binary.HexPrefix, "54 4f 50") {
		t.Fatalf("binary hex leaked secret: %+v", binDoc.Binary)
	}

	// 2. JSON large integer (> 2^53) preserved verbatim in both source and table.
	writeTestFile(t, filepath.Join(ws, "ids.json"), []byte(`[{"id":9007199254740993,"name":"Ada"}]`))
	jsonDoc, err := LoadFile(ws, "ids.json", nil)
	if err != nil || jsonDoc.Table == nil {
		t.Fatalf("json load failed: doc=%+v err=%v", jsonDoc, err)
	}
	if !strings.Contains(jsonDoc.Text, "9007199254740993") || jsonDoc.Table.Rows[0][0] != "9007199254740993" {
		t.Fatalf("JSON integer precision lost: text=%q row=%v", jsonDoc.Text, jsonDoc.Table.Rows[0])
	}

	// 3. Valid UTF-8 multibyte rune crossing byte 8192 must NOT be misclassified as binary.
	utf8Payload := strings.Repeat("a", 8191) + "中文测试\n"
	writeTestFile(t, filepath.Join(ws, "utf8.txt"), []byte(utf8Payload))
	utf8Doc, err := LoadFile(ws, "utf8.txt", nil)
	if err != nil || utf8Doc.Kind != KindText {
		t.Fatalf("valid UTF-8 misclassified as binary: doc=%+v err=%v", utf8Doc, err)
	}

	// 4. CSV row wider than header synthesizes column titles instead of silently dropping cells.
	writeTestFile(t, filepath.Join(ws, "wide.csv"), []byte("a,b\n1,2,extra3,extra4\n"))
	csvDoc, err := LoadFile(ws, "wide.csv", nil)
	if err != nil || csvDoc.Table == nil || len(csvDoc.Table.Columns) != 4 || csvDoc.Table.Rows[0][3] != "extra4" {
		t.Fatalf("wide CSV dropped extra cells: %+v err=%v", csvDoc, err)
	}

	// 5. Large line-count file under 512 KiB is clipped to MaxRenderLines, while exact MaxRenderLines + LF is NOT clipped.
	writeTestFile(t, filepath.Join(ws, "manylines.txt"), []byte(strings.Repeat("0\n", MaxRenderLines+500)))
	manyDoc, err := LoadFile(ws, "manylines.txt", nil)
	if err != nil || !manyDoc.TruncatedText || manyDoc.TotalLines <= MaxRenderLines {
		t.Fatalf("expected clipped render text: truncated=%v total=%d", manyDoc.TruncatedText, manyDoc.TotalLines)
	}
	exact400 := strings.Repeat("a\n", MaxRenderLines)
	writeTestFile(t, filepath.Join(ws, "exact400.txt"), []byte(exact400))
	exactDoc, err := LoadFile(ws, "exact400.txt", nil)
	if err != nil || exactDoc.TruncatedText || exactDoc.TotalLines != MaxRenderLines || !strings.HasSuffix(exactDoc.Text, "\n") {
		t.Fatalf("exact 400 lines with trailing LF misclassified: truncated=%v total=%d suffix=%v", exactDoc.TruncatedText, exactDoc.TotalLines, strings.HasSuffix(exactDoc.Text, "\n"))
	}

	// 6. Deeply nested JSON does not blow up memory via json.Indent.
	deepJSON := strings.Repeat("[", 200) + "1" + strings.Repeat("]", 200)
	writeTestFile(t, filepath.Join(ws, "deep.json"), []byte(deepJSON))
	deepDoc, err := LoadFile(ws, "deep.json", nil)
	if err != nil || deepDoc.ParseError != "" || deepDoc.Text != deepJSON {
		t.Fatalf("deeply nested JSON mishandled: err=%v parseErr=%q len=%d", err, deepDoc.ParseError, len(deepDoc.Text))
	}
}

func TestListDirSymlinksAndJunctions(t *testing.T) {
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	writeTestFile(t, filepath.Join(ws, "plain.txt"), []byte("plain"))
	writeTestFile(t, filepath.Join(ws, "sub", "nested", "inner.txt"), []byte("inner"))
	writeTestFile(t, filepath.Join(ws, ".git", "HEAD"), []byte("ref: refs/heads/main\n"))
	writeTestFile(t, filepath.Join(outside, "secret.txt"), []byte("top-secret"))

	hasSymlinks := true
	trySymlink := func(target, link string) {
		t.Helper()
		if err := os.Symlink(target, link); err != nil {
			if runtime.GOOS == "windows" {
				hasSymlinks = false
				return
			}
			t.Fatalf("symlink %s -> %s: %v", link, target, err)
		}
	}

	// Escaping file and directory symlinks.
	trySymlink(filepath.Join(outside, "secret.txt"), filepath.Join(ws, "escape_file.txt"))
	trySymlink(outside, filepath.Join(ws, "escape_dir"))

	// Valid in-workspace file and directory symlinks.
	trySymlink(filepath.Join(ws, "plain.txt"), filepath.Join(ws, "in_file_link.txt"))
	trySymlink(filepath.Join(ws, "sub"), filepath.Join(ws, "in_dir_link"))

	// Chained symlinks: one contained inside ws, one escaping outside ws.
	trySymlink("in_file_link.txt", filepath.Join(ws, "chain_ok.txt"))
	trySymlink("escape_file.txt", filepath.Join(ws, "chain_escape.txt"))

	// Dangling symlink (both inside and outside).
	trySymlink(filepath.Join(ws, "does_not_exist.txt"), filepath.Join(ws, "dangling_in.txt"))
	trySymlink(filepath.Join(outside, "does_not_exist.txt"), filepath.Join(ws, "dangling_out.txt"))

	// Nested directory symlinks (one valid, one escaping).
	trySymlink(filepath.Join(ws, "plain.txt"), filepath.Join(ws, "sub", "nested", "valid_up.txt"))
	trySymlink(filepath.Join(outside, "secret.txt"), filepath.Join(ws, "sub", "nested", "escape_nested.txt"))

	// Windows NTFS junction tests (escaping and in-workspace).
	junctionChecked := false
	if runtime.GOOS == "windows" {
		escapeJunc := filepath.Join(ws, "escape_junction")
		inJunc := filepath.Join(ws, "in_junction")
		if err := exec.Command("cmd", "/c", "mklink", "/J", escapeJunc, outside).Run(); err == nil {
			if err := exec.Command("cmd", "/c", "mklink", "/J", inJunc, filepath.Join(ws, "sub")).Run(); err == nil {
				junctionChecked = true
			}
		}
	}

	rootListing, err := ListDir(ws, ".")
	if err != nil {
		t.Fatalf("ListDir root: %v", err)
	}
	byName := make(map[string]DirEntry, len(rootListing.Entries))
	for _, e := range rootListing.Entries {
		byName[e.Name] = e
	}

	if _, ok := byName[".git"]; ok {
		t.Fatal("ListDir leaked .git directory")
	}
	if e, ok := byName["plain.txt"]; !ok || e.Dir || e.Size != 5 {
		t.Fatalf("missing or wrong plain.txt entry: %+v", e)
	}
	if e, ok := byName["sub"]; !ok || !e.Dir {
		t.Fatalf("missing or wrong sub entry: %+v", e)
	}

	if hasSymlinks {
		for _, forbidden := range []string{"escape_file.txt", "escape_dir", "chain_escape.txt", "dangling_in.txt", "dangling_out.txt"} {
			if _, ok := byName[forbidden]; ok {
				t.Errorf("ListDir leaked forbidden symlink entry %q", forbidden)
			}
		}
		if e, ok := byName["in_file_link.txt"]; !ok || e.Dir || e.Size != 5 {
			t.Errorf("expected valid in-workspace file symlink, got ok=%v entry=%+v", ok, e)
		}
		if e, ok := byName["in_dir_link"]; !ok || !e.Dir {
			t.Errorf("expected valid in-workspace dir symlink, got ok=%v entry=%+v", ok, e)
		}
		if e, ok := byName["chain_ok.txt"]; !ok || e.Dir || e.Size != 5 {
			t.Errorf("expected valid chained file symlink, got ok=%v entry=%+v", ok, e)
		}

		// Verify nested directory listing also filters escaping symlinks and keeps valid ones.
		nestedListing, err := ListDir(ws, "sub/nested")
		if err != nil {
			t.Fatalf("ListDir sub/nested: %v", err)
		}
		nestedByName := make(map[string]DirEntry, len(nestedListing.Entries))
		for _, e := range nestedListing.Entries {
			nestedByName[e.Name] = e
		}
		if _, ok := nestedByName["escape_nested.txt"]; ok {
			t.Errorf("ListDir(sub/nested) leaked escaping symlink")
		}
		if e, ok := nestedByName["inner.txt"]; !ok || e.Dir || e.RelPath != "sub/nested/inner.txt" {
			t.Errorf("missing or wrong inner.txt: ok=%v entry=%+v", ok, e)
		}
		if e, ok := nestedByName["valid_up.txt"]; !ok || e.Dir || e.Size != 5 {
			t.Errorf("missing or wrong valid_up.txt: ok=%v entry=%+v", ok, e)
		}
	}

	if junctionChecked {
		if _, ok := byName["escape_junction"]; ok {
			t.Errorf("ListDir leaked escaping Windows NTFS junction")
		}
		if e, ok := byName["in_junction"]; !ok || !e.Dir {
			t.Errorf("expected valid in-workspace Windows NTFS junction, got ok=%v entry=%+v", ok, e)
		}
	}
}

func BenchmarkListDir(b *testing.B) {
	cases := []struct {
		name  string
		rel   string
		count int
	}{
		{name: "root_50", rel: ".", count: 50},
		{name: "root_200", rel: ".", count: 200},
		{name: "root_600", rel: ".", count: 600},
		{name: "nested3_50", rel: "a/b/c", count: 50},
		{name: "nested3_200", rel: "a/b/c", count: 200},
		{name: "nested3_600", rel: "a/b/c", count: 600},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			root := b.TempDir()
			targetDir := root
			if tc.rel != "." {
				targetDir = filepath.Join(root, filepath.FromSlash(tc.rel))
			}
			if err := os.MkdirAll(targetDir, 0755); err != nil {
				b.Fatal(err)
			}
			for i := range tc.count {
				name := fmt.Sprintf("file_%04d.txt", i)
				if err := os.WriteFile(filepath.Join(targetDir, name), []byte("hello"), 0644); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				listing, err := ListDir(root, tc.rel)
				if err != nil {
					b.Fatal(err)
				}
				if len(listing.Entries) == 0 {
					b.Fatal("empty listing")
				}
			}
		})
	}
}
