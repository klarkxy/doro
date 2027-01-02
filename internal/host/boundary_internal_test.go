package host

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/klarkxy/doro/internal/pathguard"
)

func TestValidateRestoredDirectory_DefenseInDepthAndTrailingSpace(t *testing.T) {
	ws := ResolveWorkspaceDir(t.TempDir())
	protectedDir := filepath.Join(ws, "secrets")
	publicAlias := filepath.Join(ws, "public-link")
	if err := os.MkdirAll(protectedDir, 0o755); err != nil {
		t.Fatal(err)
	}

	pg, err := pathguard.NewPathGuard([]string{ws}, true, pathguard.PathGuardConfig{
		ProtectedPaths: []string{"secrets/**"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Alias pointing to protectedDir must be rejected.
	linked := false
	if err := os.Symlink(protectedDir, publicAlias); err == nil {
		linked = true
	} else if runtime.GOOS == "windows" {
		if _, jErr := exec.Command("cmd", "/C", "mklink", "/J", publicAlias, protectedDir).CombinedOutput(); jErr == nil {
			linked = true
		}
	}
	if linked {
		if resolved, _, ok := validateRestoredDirectory(pg, publicAlias); ok {
			t.Fatalf("validateRestoredDirectory unexpectedly allowed alias to protected dir: %q", resolved)
		}
	}

	// Verify whitespace-only candidate is rejected while non-empty valid dir succeeds.
	if _, _, ok := validateRestoredDirectory(pg, "   "); ok {
		t.Fatalf("expected whitespace-only candidate to be rejected")
	}
	if resolved, reason, ok := validateRestoredDirectory(pg, ws); !ok || resolved != ws {
		t.Fatalf("expected valid workspace root %q, got resolved=%q reason=%q ok=%t", ws, resolved, reason, ok)
	}
}

func TestValidateRestoredDirectory_WrappedErrNotExist(t *testing.T) {
	ws := ResolveWorkspaceDir(t.TempDir())
	pg, err := pathguard.NewPathGuard([]string{ws}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}

	// Build an uncleaned path with a missing segment followed by ".." so
	// PathGuard.ResolveNativePath returns fmt.Errorf("...: %w", fs.ErrNotExist).
	sep := string(filepath.Separator)
	candidate := ws + sep + "missing" + sep + ".." + sep + "sub"

	resolved, reason, ok := validateRestoredDirectory(pg, candidate)
	if ok || resolved != "" {
		t.Fatalf("expected invalid directory for %q, got resolved=%q reason=%q ok=%t", candidate, resolved, reason, ok)
	}
	if reason != "directory no longer exists" {
		t.Fatalf("validateRestoredDirectory(%q) reason = %q, want %q", candidate, reason, "directory no longer exists")
	}
}

func TestArchiveBoundary_CanonicalDigestNormalizedPreservesTrailingSpace(t *testing.T) {
	// Directly verify canonicalDigestNormalized hashes already-normalized paths
	// without re-running Normalize() or stripping trailing spaces on any OS.
	bTrim := ArchiveBoundary{
		Version:        ArchiveBoundaryVersion,
		WorkDirs:       []string{"/srv/data"},
		PrimaryWorkDir: "/srv/data",
	}
	bSpace := ArchiveBoundary{
		Version:        ArchiveBoundaryVersion,
		WorkDirs:       []string{"/srv/data "},
		PrimaryWorkDir: "/srv/data ",
	}
	if bTrim.canonicalDigestNormalized() == bSpace.canonicalDigestNormalized() {
		t.Fatalf("canonicalDigestNormalized collapsed trailing-space path with trimmed path")
	}
}
