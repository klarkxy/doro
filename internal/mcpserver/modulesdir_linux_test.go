package mcpserver

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTemporaryModuleMountsReleasePins(t *testing.T) {
	dir := t.TempDir()
	target, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Count only descriptors for our private directory. A closed flag alone
	// would hide a leaked pin from the cross-platform loader tests.
	checkPins := func(want int) {
		t.Helper()
		fds, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Skipf("cannot inspect open descriptors: %v", err)
		}
		got := 0
		for _, fd := range fds {
			info, err := os.Stat(filepath.Join("/proc/self/fd", fd.Name()))
			if err == nil && os.SameFile(target, info) {
				got++
			}
		}
		if got != want {
			t.Fatalf("open module directory handles = %d, want %d", got, want)
		}
	}

	srv, err := New(Config{TrustMode: true, ModulesDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	checkPins(1)
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	checkPins(0)
}
