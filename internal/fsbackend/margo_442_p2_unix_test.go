//go:build !windows

package fsbackend

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/hostcap/capstate"
	"github.com/klarkxy/doro/mode"
)

func TestMargo442P2_UnixFIFOAndUnreadableDirRegressions(t *testing.T) {
	ws := t.TempDir()
	fifoPath := filepath.Join(ws, "events.pipe")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ws, "ok.txt"), []byte("TODO ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	b, _ := newTestBackend(t, []string{ws}, true, capstate.FSReadWrite, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// 1. feaba64ab074: ReadFileSync on FIFO fails closed without blocking.
	if _, err := b.ReadFileSync(ctx, "events.pipe", ReadFileOptions{}); err == nil {
		t.Fatal("expected ReadFileSync on FIFO to fail")
	}

	// 2. 883f602ac133: WriteFileSync on FIFO fails closed without blocking.
	if err := b.WriteFileSync(ctx, "events.pipe", []byte("x"), WriteFileOptions{}); err == nil {
		t.Fatal("expected WriteFileSync on FIFO to fail")
	}

	// 3. fc1d237548e9: Grep on directory skips FIFO and finds ok.txt without blocking; direct FIFO grep errors.
	gres, err := b.Grep(ctx, "TODO", GrepOptions{Path: "."})
	if err != nil {
		t.Fatalf("Grep dir with FIFO failed: %v", err)
	}
	if len(gres.Matches) != 1 {
		t.Fatalf("expected 1 grep match in ok.txt, got %+v", gres)
	}
	if _, err := b.Grep(ctx, "TODO", GrepOptions{Path: "events.pipe"}); err == nil {
		t.Fatal("expected direct Grep on FIFO to fail")
	}

	// 4. 0a953a8dfce9, 07eb7cddbba7, 64419bb142ae: unreadable dir/file regressions (skip if running as root).
	if os.Geteuid() == 0 {
		return
	}
	privDir := filepath.Join(ws, "private")
	if err := os.MkdirAll(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(privDir, "secret.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(privDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(privDir, 0o700) })

	if _, err := b.Readdir(ctx, ".", ReaddirOptions{Recursive: true}); err == nil {
		t.Fatal("recursive Readdir silently succeeded with unreadable subdir")
	}
	if _, err := b.Glob(ctx, []string{"private/**/*.txt"}, GlobOptions{}); err == nil {
		t.Fatal("Glob silently returned empty success on unreadable root")
	}

	// 64419bb142ae: a.txt unreadable + b.txt/c.txt readable + limit: 1 -> NextOffset == 0.
	gdir := filepath.Join(ws, "gpage")
	if err := os.MkdirAll(gdir, 0o755); err != nil {
		t.Fatal(err)
	}
	aFile := filepath.Join(gdir, "a.txt")
	if err := os.WriteFile(aFile, []byte("TODO a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gdir, "b.txt"), []byte("TODO b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gdir, "c.txt"), []byte("TODO c\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(aFile, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(aFile, 0o600) })

	static := mode.NewStaticRegistry(nil)
	if err := RegisterDoroHelperWrappers(static, b.fsAccess); err != nil {
		t.Fatalf("RegisterDoroHelperWrappers: %v", err)
	}
	reg := NewPrivateBridgeOverlay(static, b, false, true)
	sess, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	res, err := sess.Submit(ctx, mode.Request{
		Code: `const { grep } = require("doro/grep"); await grep("TODO", { path: "gpage", limit: 1 })`,
	})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("doro/grep failed: err=%v res=%+v", err, res)
	}
	if len(res.SourceWarnings) == 0 {
		t.Fatalf("expected SourceWarning when IOError is true, got %+v", res)
	}
	for _, sw := range res.SourceWarnings {
		if sw.NextOffset != 0 {
			t.Fatalf("expected NextOffset=0 when IOError is true, got %+v", sw)
		}
	}
}
