//go:build unix

package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/host"
)

func TestDoctorWorkspaceCleanBeforeSymlinks(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target", "child")
	if err := os.MkdirAll(target, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "target", "present"), 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	raw := link + "/../present"
	if _, err := os.Stat(raw); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	r := &doctorReport{out: &out}
	r.workdirs("workdir", []string{raw})
	requireDoctorOutput(t, out.String(), "FAIL  workdir")
}

func TestDoctorScopePermissions(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can bypass permission bits")
	}
	root := t.TempDir()
	scope := host.ArchiveScopeDir(root, doctorTestScope().PhysicalNamespace)
	if err := os.Chmod(root, 0300); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(root, 0700) }()
	if st, err := os.Stat(root); err != nil {
		t.Fatal(err)
	} else if st.Mode().Perm() != 0300 {
		t.Skip("filesystem does not preserve Unix permission bits")
	}
	checkDoctorStorage(t, root, 0) // parent can create, cannot list
	if err := os.Mkdir(scope, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0100); err != nil {
		t.Fatal(err)
	}
	checkDoctorStorage(t, root, 0) // only traversal needed above existing scope
	if err := os.Chmod(scope, 0300); err != nil {
		t.Fatal(err)
	}
	checkDoctorStorage(t, root, 1) // cannot look up existing sessions
	if err := os.Chmod(scope, 0500); err != nil {
		t.Fatal(err)
	}
	checkDoctorStorage(t, root, 1)

	// Unreadable archive .json file inside a writable scope dir must fail storage
	// without leaking the file path (#407-T10).
	if err := os.Chmod(scope, 0700); err != nil {
		t.Fatal(err)
	}
	archiveFile := filepath.Join(scope, "0123456789abcdef0123456789abcdef.json")
	if err := os.WriteFile(archiveFile, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(archiveFile, 0000); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(archiveFile, 0600) }()
	checkDoctorStorage(t, root, 1)
}

func TestDoctorMCP_UnixNonTraversableWorkdirSkipsStorageCount(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can bypass permission bits")
	}
	ws := t.TempDir()
	archDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, ".doro.json"), []byte(`{"guardrails":{"protected_paths":["vault/**"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ws, 0o600); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(ws, 0o700) }()
	if st, err := os.Stat(ws); err != nil {
		t.Fatal(err)
	} else if st.Mode().Perm() != 0o600 {
		t.Skip("filesystem does not preserve Unix permission bits")
	}

	app, out, stderr := doctorFixture(t)
	if code := app.Run([]string{"doctor", "--workdir", ws, "--archive-dir", archDir, "--cap", "fs:read"}); code != 1 {
		t.Fatalf("expected exit 1 for non-traversable workdir, got %d (out=%s stderr=%s)", code, out.String(), stderr.String())
	}
	report := out.String()
	requireDoctorOutput(t, report, "FAIL  mcp workdir", "SKIP  storage")
	if strings.Contains(report, "PASS  storage") {
		t.Fatalf("doctor emitted bogus PASS storage when workdir lost execute bit:\n%s", report)
	}
}
