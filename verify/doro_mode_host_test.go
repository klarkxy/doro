package verify

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const (
	modeSkill       = "doro-mode"
	legacyModeSkill = "doro-code-mode"
)

// Only explicitly requested host tests launch an installed CLI. Never fall
// back to a global config, shell wrapper or an executable found on PATH.
type modeHost struct {
	t                               *testing.T
	cli, bin, home, work, templates string
	env                             []string
}

// Require a regular file and reject script launchers even when they have
// no extension. The opt-in caller remains responsible for choosing a trusted CLI.
func directHostExecutable(path string) bool {
	if !filepath.IsAbs(path) || (runtime.GOOS == "windows" && !strings.EqualFold(filepath.Ext(path), ".exe")) {
		return false
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return false
	}
	switch runtime.GOOS {
	case "windows":
		return string(magic[:2]) == "MZ"
	case "darwin":
		// Native 64-bit Mach-O or a universal binary (32/64-bit offsets).
		switch string(magic[:]) {
		case "\xcf\xfa\xed\xfe", "\xca\xfe\xba\xbe", "\xca\xfe\xba\xbf":
			return true
		}
		return false
	default:
		return string(magic[:]) == "\x7fELF"
	}
}

func TestDirectHostExecutable(t *testing.T) {
	exe, err := os.Executable()
	if err != nil || !directHostExecutable(exe) {
		t.Fatalf("current test executable: %v", err)
	}
	wrapper := filepath.Join(t.TempDir(), "wrapper.exe")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{wrapper, filepath.Dir(wrapper), filepath.Base(exe), wrapper + ".missing"} {
		if directHostExecutable(path) {
			t.Errorf("accepted %q as a direct CLI executable", path)
		}
	}
}

func newModeHost(t *testing.T, cli, flag string) *modeHost {
	t.Helper()
	if cli == "" {
		t.Skipf("opt in with -args -%s <absolute native executable>", flag)
	}
	if !directHostExecutable(cli) {
		t.Fatal("supply an absolute path to a native CLI executable")
	}
	h := &modeHost{t: t, cli: cli, bin: buildSharedDoroBinary(t), home: t.TempDir(), work: t.TempDir(),
		templates: filepath.Join(verifyRepoRoot(t), "integrations")}
	tmp := t.TempDir()
	// Do not inherit credentials, proxies, configuration paths or the user's
	// command search path. Only local management and stdio methods are used.
	h.env = []string{
		"HOME=" + h.home, "USERPROFILE=" + h.home, "CODEX_HOME=" + filepath.Join(h.home, ".codex"),
		"APPDATA=" + filepath.Join(h.home, "roaming"), "LOCALAPPDATA=" + filepath.Join(h.home, "local"),
		"XDG_CONFIG_HOME=" + filepath.Join(h.home, ".config"), "XDG_CACHE_HOME=" + filepath.Join(h.home, ".cache"),
		"XDG_DATA_HOME=" + filepath.Join(h.home, ".local", "share"),
		"TMP=" + tmp, "TEMP=" + tmp, "TMPDIR=" + tmp, "PATH=" + filepath.Dir(h.bin), "PATHEXT=.EXE",
		"HTTP_PROXY=http://127.0.0.1:1", "HTTPS_PROXY=http://127.0.0.1:1", "ALL_PROXY=http://127.0.0.1:1",
		"NO_PROXY=localhost,127.0.0.1", "CI=1", "NO_COLOR=1", "DO_NOT_TRACK=1", "GIT_CONFIG_NOSYSTEM=1",
	}
	if runtime.GOOS == "windows" {
		drive := filepath.VolumeName(h.home)
		h.env = append(h.env, "HOMEDRIVE="+drive, "HOMEPATH="+strings.TrimPrefix(h.home, drive), "WINDIR="+os.Getenv("SystemRoot"))
	}
	for _, sub := range []string{".codex", "roaming", "local"} {
		h.must(os.Mkdir(filepath.Join(h.home, sub), 0700))
	}
	t.Log(strings.TrimSpace(h.run("--version")))
	return h
}

func (h *modeHost) must(err error) {
	h.t.Helper()
	if err != nil {
		h.t.Fatal(err)
	}
}

func (h *modeHost) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, h.cli, args...)
	cmd.Dir, cmd.Env = h.work, h.env
	cmd.WaitDelay = 3 * time.Second
	return cmd
}

func (h *modeHost) run(args ...string) string {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(h.t.Context(), 30*time.Second)
	defer cancel()
	// Do not log raw CLI output, including inventories or prompt renderings.
	out, err := h.command(ctx, args...).Output()
	if err != nil {
		h.t.Fatalf("%s %s: %v", filepath.Base(h.cli), strings.Join(args, " "), err)
	}
	return string(out)
}

func (h *modeHost) read(path string) string {
	h.t.Helper()
	data, err := os.ReadFile(path)
	h.must(err)
	return string(data)
}

func (h *modeHost) write(path, content string) {
	h.t.Helper()
	h.must(os.MkdirAll(filepath.Dir(path), 0700))
	h.must(os.WriteFile(path, []byte(content), 0600))
}

// Simulate the pre-rename layout without fetching a release or depending
// on git history. Hold the Skill description, body and MCP flags constant.
func (h *modeHost) skill(id string) string {
	h.t.Helper()
	src := h.read(filepath.Join(h.templates, modeSkill, "SKILL.md"))
	return strings.Replace(src, "name: "+modeSkill, "name: "+id, 1)
}

func (h *modeHost) inventory(dst any, args ...string) {
	h.t.Helper()
	if err := json.Unmarshal([]byte(h.run(args...)), dst); err != nil {
		h.t.Fatalf("invalid JSON response from %s: %v", filepath.Base(h.cli), err)
	}
}
