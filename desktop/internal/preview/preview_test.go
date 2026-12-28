package preview

import (
	"errors"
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
