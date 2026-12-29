//go:build windows

package host_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/host"
	"golang.org/x/sys/windows"
)

func TestCountScopeArchives_WindowsUnreadableFilePropagatesError(t *testing.T) {
	dir := t.TempDir()
	ws := t.TempDir()
	store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	scope := host.DeriveArchiveScope("", host.ArchiveBoundary{WorkDirs: []string{ws}})
	if _, err := store.Save(context.Background(), host.PersistedSession{
		SessionID: "sess_locked",
		Key:       host.SessionKey{Namespace: scope.PhysicalNamespace, Name: "main"},
		Archive:   host.ArchiveRecord{ArchivedAt: time.Now(), Reason: host.ArchiveReasonManual, VMGeneration: 1},
	}, nil); err != nil {
		t.Fatal(err)
	}

	scopeDir := host.ArchiveScopeDir(dir, scope.PhysicalNamespace)
	entries, err := os.ReadDir(scopeDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 archive file, got %d (%v)", len(entries), err)
	}
	archiveFile := filepath.Join(scopeDir, entries[0].Name())

	// Lock the archive file exclusively (dwShareMode = 0) so os.ReadFile fails
	// with a non-ErrNotExist sharing violation.
	namePtr, err := windows.UTF16PtrFromString(archiveFile)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(namePtr, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("CreateFile exclusive lock: %v", err)
	}
	defer windows.CloseHandle(h)

	if _, _, err := host.CountScopeArchives(dir, scope.PhysicalNamespace, 0, time.Now()); err == nil {
		t.Fatalf("CountScopeArchives silently ignored unreadable/locked archive file")
	}
}
