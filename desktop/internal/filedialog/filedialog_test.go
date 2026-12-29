package filedialog

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestSupportedMatchesPlatformWhenUnhooked(t *testing.T) {
	want := runtime.GOOS == "windows"
	if got := Supported(); got != want {
		t.Fatalf("Supported() = %v, want %v on %s", got, want, runtime.GOOS)
	}
}

func TestPickFolderHookAndRestore(t *testing.T) {
	var seen Options
	restore := SetPickFolderHook(func(_ context.Context, opts Options) (string, bool, error) {
		seen = opts
		return filepath.FromSlash("/workspace/alpha"), false, nil
	})
	t.Cleanup(restore)

	if !Supported() {
		t.Fatal("Supported() should be true while a test hook is installed")
	}

	wantOpts := Options{
		Title:         "Open Project",
		InitialDir:    t.TempDir(),
		OkButtonLabel: "Select Project",
		OwnerHWND:     0x1234,
	}
	got, cancelled, err := PickFolder(context.Background(), wantOpts)
	if err != nil {
		t.Fatalf("PickFolder: %v", err)
	}
	if cancelled {
		t.Fatal("expected cancelled=false")
	}
	if got != filepath.FromSlash("/workspace/alpha") {
		t.Fatalf("PickFolder path = %q, want %q", got, filepath.FromSlash("/workspace/alpha"))
	}
	if seen != wantOpts {
		t.Fatalf("hook saw opts %+v, want %+v", seen, wantOpts)
	}

	// Restore is idempotent and returns Supported() to platform default.
	restore()
	restore()
	if gotSupported := Supported(); gotSupported != (runtime.GOOS == "windows") {
		t.Fatalf("after restore, Supported() = %v, want %v", gotSupported, runtime.GOOS == "windows")
	}
}

func TestPickFolderHookCancelledAndError(t *testing.T) {
	t.Run("cancelled", func(t *testing.T) {
		restore := SetPickFolderHook(func(context.Context, Options) (string, bool, error) {
			return "", true, nil
		})
		defer restore()

		path, cancelled, err := PickFolder(context.Background(), Options{})
		if err != nil || !cancelled || path != "" {
			t.Fatalf("got (%q, %v, %v), want (\"\", true, nil)", path, cancelled, err)
		}
	})

	t.Run("error", func(t *testing.T) {
		wantErr := errors.New("boom")
		restore := SetPickFolderHook(func(context.Context, Options) (string, bool, error) {
			return "", false, wantErr
		})
		defer restore()

		_, cancelled, err := PickFolder(context.Background(), Options{})
		if cancelled || !errors.Is(err, wantErr) {
			t.Fatalf("got cancelled=%v err=%v, want false / %v", cancelled, err, wantErr)
		}
	})
}

func TestPickFolderRespectsCancelledContextBeforeHook(t *testing.T) {
	called := false
	restore := SetPickFolderHook(func(context.Context, Options) (string, bool, error) {
		called = true
		return "/never", false, nil
	})
	defer restore()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	path, cancelled, err := PickFolder(ctx, Options{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got path=%q cancelled=%v err=%v", path, cancelled, err)
	}
	if called {
		t.Fatal("hook must not be invoked when context is already canceled")
	}
}

func TestPickFolderUnsupportedOnNonWindows(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("non-Windows ErrUnsupported behavior")
	}
	path, cancelled, err := PickFolder(context.Background(), Options{Title: "Open"})
	if !errors.Is(err, ErrUnsupported) || cancelled || path != "" {
		t.Fatalf("got (%q, %v, %v), want (\"\", false, ErrUnsupported)", path, cancelled, err)
	}
}

func TestResolveInitialDir(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "sample.txt")
	if err := os.WriteFile(file, []byte("ok"), 0o600); err != nil {
		t.Fatalf("write sample: %v", err)
	}

	if got := resolveInitialDir(""); got != "" {
		t.Fatalf("empty input -> %q, want empty", got)
	}
	if got := resolveInitialDir(filepath.Join(dir, "does-not-exist")); got != "" {
		t.Fatalf("missing path -> %q, want empty", got)
	}
	if got := resolveInitialDir(dir); got != dir {
		t.Fatalf("existing dir -> %q, want %q", got, dir)
	}
	if got := resolveInitialDir(file); got != dir {
		t.Fatalf("existing file -> %q, want parent %q", got, dir)
	}
}
