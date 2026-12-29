//go:build unix

package host_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/mode"
)

func TestArchiveBoundary_UnixTrailingSpaceSymlinkTargetAndRestore(t *testing.T) {
	root := t.TempDir()
	trimmedDir := filepath.Join(root, "data")
	spaceDir := filepath.Join(root, "data ")
	aliasDir := filepath.Join(root, "alias")
	for _, d := range []string{trimmedDir, spaceDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(spaceDir, aliasDir); err != nil {
		t.Fatal(err)
	}

	bTrimmed := host.ArchiveBoundary{WorkDirs: []string{trimmedDir}}
	bSpace := host.ArchiveBoundary{WorkDirs: []string{spaceDir}}
	bAlias := host.ArchiveBoundary{WorkDirs: []string{aliasDir}}

	for name, b := range map[string]host.ArchiveBoundary{"trimmed": bTrimmed, "space": bSpace, "alias": bAlias} {
		n1 := b.Normalize()
		n2 := n1.Normalize()
		if !reflect.DeepEqual(n1, n2) {
			t.Fatalf("%s: Normalize() not idempotent:\npass1=%+v\npass2=%+v", name, n1, n2)
		}
	}

	sTrimmed := host.DeriveArchiveScope("", bTrimmed)
	sSpace := host.DeriveArchiveScope("", bSpace)
	sAlias := host.DeriveArchiveScope("", bAlias)
	if sAlias.PhysicalNamespace == sTrimmed.PhysicalNamespace || sAlias.BoundaryID == sTrimmed.BoundaryID {
		t.Fatalf("symlink to trailing-space target collided with trimmed path: alias=%+v trimmed=%+v", sAlias, sTrimmed)
	}
	if sSpace.PhysicalNamespace == sTrimmed.PhysicalNamespace {
		t.Fatalf("trailing-space dir collided with trimmed dir: space=%+v trimmed=%+v", sSpace, sTrimmed)
	}
	if sAlias.PhysicalNamespace != sSpace.PhysicalNamespace {
		t.Fatalf("symlink to trailing-space target did not match direct trailing-space dir: alias=%+v space=%+v", sAlias, sSpace)
	}

	// #407-T7: validateRestoredDirectory must preserve trailing-space CWD rather than switching to trimmed sibling.
	ctx := context.Background()
	ws := host.ResolveWorkspaceDir(root)
	spaceSub := host.ResolveWorkspaceDir(spaceDir)
	pg, err := pathguard.NewPathGuard([]string{ws}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	scope := host.DeriveArchiveScope("", host.ArchiveBoundary{WorkDirs: []string{ws}, HostCaps: hostcap.ReadOnly(), ConfineWorkDir: true})
	key := host.SessionKey{Namespace: scope.PhysicalNamespace, Name: "space-cwd"}
	var gotSpec host.VMSpec
	mgr, err := host.NewManager(host.Config{
		DisableReaper: true,
		DefaultCWD:    ws,
		ArchiveStore: &crossScopeStore{returned: &host.PersistedSession{
			SessionID:    "sess_space_cwd",
			Key:          key,
			VMGeneration: 1,
			InitialCWD:   spaceSub,
			CWD:          spaceSub,
			Archive:      host.ArchiveRecord{ArchivedAt: time.Now(), Reason: host.ArchiveReasonManual, VMGeneration: 1},
		}},
		VMFactory: func(ctx context.Context, spec host.VMSpec) (host.VM, error) {
			gotSpec = spec
			return host.ModeVMFactory(mode.Options{})(ctx, spec)
		},
		RestorePolicy: &host.RestorePolicy{
			ExpectedNamespace: scope.PhysicalNamespace,
			PathGuard:         pg,
			FallbackCWD:       ws,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	res, err := mgr.Submit(ctx, key, mode.Request{Code: "1"}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat})
	if err != nil {
		t.Fatalf("Submit wake failed: %v", err)
	}
	if !res.WokeFromArchive || res.Result.Status != host.StatusSessionArchived {
		t.Fatalf("expected archive wake, got %+v", res)
	}
	if gotSpec.CWD != spaceSub {
		t.Fatalf("restored CWD = %q, want trailing-space directory %q", gotSpec.CWD, spaceSub)
	}
}

func TestCountScopeArchives_UnixUnreadableFilePropagatesError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses permission bits")
	}
	dir := t.TempDir()
	ws := t.TempDir()
	store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	scope := host.DeriveArchiveScope("", host.ArchiveBoundary{WorkDirs: []string{ws}})
	if _, err := store.Save(context.Background(), host.PersistedSession{
		SessionID: "sess_unreadable",
		Key:       host.SessionKey{Namespace: scope.PhysicalNamespace, Name: "main"},
		Archive:   host.ArchiveRecord{ArchivedAt: time.Now(), Reason: host.ArchiveReasonManual, VMGeneration: 1},
	}, nil); err != nil {
		t.Fatal(err)
	}
	scopeDir := host.ArchiveScopeDir(dir, scope.PhysicalNamespace)
	entries, err := os.ReadDir(scopeDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 archive entry, got %d (%v)", len(entries), err)
	}
	archiveFile := filepath.Join(scopeDir, entries[0].Name())
	if err := os.Chmod(archiveFile, 0o000); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(archiveFile, 0o600)
	if st, err := os.Stat(archiveFile); err != nil {
		t.Fatal(err)
	} else if st.Mode().Perm() != 0o000 {
		t.Skip("filesystem does not preserve Unix permission bits")
	}

	if _, _, err := host.CountScopeArchives(dir, scope.PhysicalNamespace, 0, time.Now()); err == nil {
		t.Fatalf("CountScopeArchives silently ignored unreadable archive file")
	}
}
