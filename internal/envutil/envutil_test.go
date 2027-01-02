package envutil

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestWindowsDottedDirectoryDoesNotShadowPathExtExecutable(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows PATHEXT resolution test")
	}

	dir := t.TempDir()
	dottedDir := filepath.Join(dir, "tool.v1")
	if err := os.Mkdir(dottedDir, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	exePath := filepath.Join(dir, "tool.v1.exe")
	if err := os.WriteFile(exePath, []byte("fake"), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	env := []string{
		"PATH=" + dir,
		"PATHEXT=.EXE;.CMD",
	}
	getenv := func(k string) (string, bool) {
		return LookupEnvInSlice(env, k)
	}

	// Bare PATH lookup must continue probing PATHEXT and resolve tool.v1.exe.
	got, code := LookupCommand("tool.v1", dir, getenv)
	if !strings.EqualFold(got, exePath) || code != "" {
		t.Fatalf("LookupCommand(bare tool.v1) = (%q, %q), want (%q, \"\")", got, code, exePath)
	}

	// Explicit path lookup must also probe PATHEXT past the dotted directory.
	gotRel, codeRel := LookupCommand(`.\tool.v1`, dir, getenv)
	if !strings.EqualFold(gotRel, exePath) || codeRel != "" {
		t.Fatalf("LookupCommand(.\\tool.v1) = (%q, %q), want (%q, \"\")", gotRel, codeRel, exePath)
	}

	// When no PATHEXT executable matches, an explicit dotted directory still reports EACCES.
	onlyDir := filepath.Join(dir, "only.dir")
	if err := os.Mkdir(onlyDir, 0o755); err != nil {
		t.Fatalf("Mkdir only.dir: %v", err)
	}
	gotDir, codeDir := LookupCommand(onlyDir, dir, getenv)
	if gotDir != "" || codeDir != "EACCES" {
		t.Fatalf("LookupCommand(only.dir) = (%q, %q), want (\"\", \"EACCES\")", gotDir, codeDir)
	}
}

func TestDefaultAndPreserveNestedChildEnv(t *testing.T) {
	base := []string{"FOO=bar", "DORO_NESTED=1", "DORO_NESTING_DEPTH=2"}
	next := DefaultNestedChildEnv(base)
	if v, ok := LookupEnvInSlice(next, "DORO_NESTED"); !ok || v != "1" {
		t.Fatalf("DORO_NESTED = (%q, %v), want (\"1\", true)", v, ok)
	}
	if v, ok := LookupEnvInSlice(next, "DORO_NESTING_DEPTH"); !ok || v != "3" {
		t.Fatalf("DORO_NESTING_DEPTH = (%q, %v), want (\"3\", true)", v, ok)
	}

	merged := []string{"FOO=baz", "DORO_NESTED=0", "DORO_NESTING_DEPTH=0"}
	preserved := PreserveInheritedNestingEnv(merged, base)
	if v, ok := LookupEnvInSlice(preserved, "DORO_NESTED"); !ok || v != "1" {
		t.Fatalf("preserved DORO_NESTED = (%q, %v), want (\"1\", true)", v, ok)
	}
	if v, ok := LookupEnvInSlice(preserved, "DORO_NESTING_DEPTH"); !ok || v != "2" {
		t.Fatalf("preserved DORO_NESTING_DEPTH = (%q, %v), want (\"2\", true)", v, ok)
	}
	if v, ok := LookupEnvInSlice(preserved, "FOO"); !ok || v != "baz" {
		t.Fatalf("preserved FOO = (%q, %v), want (\"baz\", true)", v, ok)
	}

	if exts := WindowsPathExts(""); !slices.Equal(exts, []string{".COM", ".EXE", ".BAT", ".CMD"}) {
		t.Fatalf("WindowsPathExts(\"\") = %v", exts)
	}
}
