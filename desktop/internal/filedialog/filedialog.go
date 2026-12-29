// Package filedialog provides a native OS folder picker with zero external
// runtime dependencies and an injectable hook for headless UI tests.
package filedialog

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// ErrUnsupported reports that native OS folder picking is unavailable on the
// current platform.
var ErrUnsupported = errors.New("filedialog: native folder picker is not supported on this platform")

// Options configures a folder selection dialog invocation.
type Options struct {
	// Title overrides the dialog window title when non-empty.
	Title string
	// InitialDir suggests the initial directory shown by the picker.
	// Non-existent paths are ignored gracefully; existing files fall back to
	// their parent directory.
	InitialDir string
	// OkButtonLabel optionally customizes the confirmation button label.
	OkButtonLabel string
	// OwnerHWND optionally associates the modal dialog with a native parent
	// window handle on Windows (0 opens an unowned modal dialog).
	OwnerHWND uintptr
}

// PickFunc matches PickFolder's signature for test injection.
type PickFunc func(ctx context.Context, opts Options) (path string, cancelled bool, err error)

var (
	hookMu   sync.RWMutex
	pickHook PickFunc
)

// SetPickFolderHook installs an override used by PickFolder and Supported,
// returning a restore callback suitable for defer or t.Cleanup.
// Passing nil clears any active override and restores platform behavior.
func SetPickFolderHook(fn PickFunc) (restore func()) {
	hookMu.Lock()
	prev := pickHook
	pickHook = fn
	hookMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			hookMu.Lock()
			pickHook = prev
			hookMu.Unlock()
		})
	}
}

// Supported reports whether PickFolder can be invoked in the current
// environment (either natively supported by the OS or via an installed test
// hook).
func Supported() bool {
	hookMu.RLock()
	hasHook := pickHook != nil
	hookMu.RUnlock()
	if hasHook {
		return true
	}
	return platformSupported()
}

// PickFolder opens a native folder selection dialog and returns the selected
// filesystem directory path. If the user dismisses the dialog without choosing
// a directory, cancelled is true and err is nil.
func PickFolder(ctx context.Context, opts Options) (path string, cancelled bool, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", false, err
	}

	hookMu.RLock()
	fn := pickHook
	hookMu.RUnlock()
	if fn != nil {
		return fn(ctx, opts)
	}
	return pickFolderPlatform(ctx, opts)
}

// resolveInitialDir normalizes a candidate starting directory to an existing
// absolute directory path. Returns "" when raw is empty or does not exist.
func resolveInitialDir(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return ""
	}
	info, err := os.Stat(abs)
	if err != nil {
		return ""
	}
	if !info.IsDir() {
		parent := filepath.Dir(abs)
		pinfo, perr := os.Stat(parent)
		if perr != nil || !pinfo.IsDir() {
			return ""
		}
		return parent
	}
	return abs
}
