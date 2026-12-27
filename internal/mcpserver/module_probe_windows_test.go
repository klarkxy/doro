package mcpserver

import (
	"errors"
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

func TestProbeLocalModulesDoesNotReadScripts(t *testing.T) {
	root := t.TempDir()
	writeLocalModule(t, root, "mcp/package.json", `{"exports":{"./svc":"./entry.js"}}`)
	script := writeLocalModule(t, root, "mcp/entry.js", "throw new Error('never run')")
	f, err := os.OpenFile(script, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// Lock the first byte. Opening and statting the entry are still allowed.
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY)
	if err := windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, &windows.Overlapped{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(script); !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		t.Fatalf("expected the script body to be unreadable, got %v", err)
	}
	if got := ProbeLocalModules(discoveryLoader(t, root), []string{"mcp", "mcp/svc"}); got["mcp"] || !got["mcp/svc"] {
		t.Fatalf("expected only the exported subpath to resolve without a read: %v", got)
	}
}
