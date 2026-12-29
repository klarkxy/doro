package pathguard

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestPathGuardBuiltinRulesWindowsAndPOSIX(t *testing.T) {
	wsDir := t.TempDir()
	homeDir := filepath.Join(t.TempDir(), "home", "alice")
	userCfgDir := filepath.Join(t.TempDir(), "appdata")
	if err := os.MkdirAll(homeDir, 0o755); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	if err := os.MkdirAll(userCfgDir, 0o755); err != nil {
		t.Fatalf("mkdir userCfg: %v", err)
	}
	if evalCfg, err := filepath.EvalSymlinks(userCfgDir); err == nil {
		userCfgDir = evalCfg
	}

	g, err := NewPathGuard([]string{wsDir}, false, PathGuardConfig{
		HomeDir:       homeDir,
		UserConfigDir: userCfgDir,
	})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}

	// Sensitive read+write targets MUST be blocked for read, write, edit, remove.
	sensitiveBlocked := []struct {
		path     string
		wantRule string
	}{
		{".env", "builtin:dotenv"},
		{"sub/.env.local", "builtin:dotenv"},
		{"deploy/.env.production", "builtin:dotenv"},
		{`sub\.ENV.SECRET`, "builtin:dotenv"},
		{"~/.ssh/id_rsa", "builtin:ssh-credentials"},
		{filepath.Join(homeDir, ".ssh", "known_hosts"), "builtin:ssh-credentials"},
		{"/home/bob/.ssh/config", "builtin:ssh-credentials"},
		{`C:\Users\bob\.ssh\id_ed25519`, "builtin:ssh-credentials"},
		{"~/.aws/credentials", "builtin:aws-credentials"},
		{filepath.Join(homeDir, ".aws", "config"), "builtin:aws-credentials"},
		{"~/.gnupg/secring.gpg", "builtin:gnupg-credentials"},
		{"~/.doro/config.json", "builtin:doro-config"},
		{filepath.Join(homeDir, ".doro", "config.json"), "builtin:doro-config"},
		{filepath.Join(userCfgDir, "doro", "config.json"), "builtin:doro-config"},
		{`C:\Users\alice\AppData\Roaming\doro\config.json`, "builtin:doro-config"},
		{"/home/alice/.config/doro/config.json", "builtin:doro-config"},
		{".doro.json", "builtin:doro-config"},
		{"sub/.doro.json", "builtin:doro-config"},
		{"nested/deep/.doro.json", "builtin:doro-config"},
		{filepath.Join(wsDir, ".doro.json"), "builtin:doro-config"},
		{`C:\proj\.DORO.JSON`, "builtin:doro-config"},
		{`C:\proj\.doro.json.`, "builtin:doro-config"},
		{"~/.doro/sessions", "builtin:doro-sessions"},
		{"~/.doro/sessions/", "builtin:doro-sessions"},
		{"~/.doro/sessions/ws_abc/main.json", "builtin:doro-sessions"},
		{filepath.Join(homeDir, ".doro", "sessions"), "builtin:doro-sessions"},
		{filepath.Join(homeDir, ".doro", "sessions", "ws_abc", "main.json"), "builtin:doro-sessions"},
		{"/home/bob/.doro/sessions/archive.json", "builtin:doro-sessions"},
		{`C:\Users\alice\.doro\sessions\ws_1\main.json`, "builtin:doro-sessions"},
		{`C:\Users\alice\.doro.\sessions.\main.json`, "builtin:doro-sessions"},
		{`C:\Users\alice\.doro\SESSIONS\main.json`, "builtin:doro-sessions"},
		{"certs/server.pem", "builtin:private-key"},
		{`certs\tls.KEY`, "builtin:private-key"},
		{"keys/id_ed25519", "builtin:private-key"},
		{"~/.netrc", "builtin:netrc"},
		{`C:\Users\alice\_netrc`, "builtin:netrc"},
	}
	for _, tc := range sensitiveBlocked {
		for _, op := range []PathOp{PathOpRead, PathOpWrite, PathOpEdit, PathOpRemove, PathOpList, PathOpGrep} {
			err := g.CheckOperation(op, tc.path, tc.path, tc.path)
			if !errors.Is(err, ErrPathGuardDenied) {
				t.Errorf("CheckOperation(%s, %q) = %v, want ErrPathGuardDenied", op, tc.path, err)
				continue
			}
			if !strings.Contains(err.Error(), tc.wantRule) {
				t.Errorf("CheckOperation(%s, %q) error = %q, want rule %q", op, tc.path, err.Error(), tc.wantRule)
			}
		}
	}
	if runtime.GOOS == "windows" {
		for _, op := range []PathOp{PathOpRead, PathOpWrite, PathOpEdit, PathOpRemove, PathOpList, PathOpGrep} {
			err := g.CheckOperation(op, `sub\.doro.json.`, `sub\.doro.json.`, `sub\.doro.json.`)
			if !errors.Is(err, ErrPathGuardDenied) || !strings.Contains(err.Error(), "builtin:doro-config") {
				t.Errorf("Windows relative trailing-dot CheckOperation(%s) = %v, want builtin:doro-config", op, err)
			}
		}
	}

	// Explicit .env / .doro.json templates and ordinary files MUST be allowed.
	allowedPaths := []string{
		".env.example",
		"config/.env.sample",
		"deploy/.env.template",
		".env.production.example",
		".env.dist",
		".doro.example.json",
		".doro.sample.json",
		".doro.template.json",
		".doro.json.example",
		"sub/.doro.json.sample",
		"sub/.doro.json.template",
		"project/sessions/data.json",
		filepath.Join(homeDir, ".doro", "notes.txt"),
		".gitignore",
		"README.md",
		"keys/id_ed25519.pub",
	}
	for _, p := range allowedPaths {
		for _, op := range []PathOp{PathOpRead, PathOpWrite, PathOpEdit, PathOpRemove} {
			if err := g.CheckOperation(op, p, p, p); err != nil {
				t.Errorf("CheckOperation(%s, %q) unexpectedly denied: %v", op, p, err)
			}
		}
	}

	// Write/delete-only protected targets (.git internals & OS system dirs).
	writeOnlyBlocked := []struct {
		path     string
		wantRule string
	}{
		{".git", "builtin:git-internals"},
		{".git/config", "builtin:git-internals"},
		{`subrepo\.git\HEAD`, "builtin:git-internals"},
		{"/repo/nested/.git/hooks/pre-commit", "builtin:git-internals"},
		{`C:\Windows\System32\drivers\etc\hosts`, "builtin:system-dir"},
		{`C:\Program Files\App\config.ini`, "builtin:system-dir"},
		{"/etc/hosts", "builtin:system-dir"},
		{"/System/Library/CoreServices/SystemVersion.plist", "builtin:system-dir"},
		{"/usr/bin/sh", "builtin:system-dir"},
	}
	for _, tc := range writeOnlyBlocked {
		// Reading non-secret files in .git or /etc is allowed by default.
		if err := g.CheckOperation(PathOpRead, tc.path, tc.path, tc.path); err != nil {
			t.Errorf("CheckOperation(read, %q) unexpectedly denied: %v", tc.path, err)
		}
		for _, op := range []PathOp{PathOpWrite, PathOpEdit, PathOpRemove} {
			err := g.CheckOperation(op, tc.path, tc.path, tc.path)
			if !errors.Is(err, ErrPathGuardDenied) || !strings.Contains(err.Error(), tc.wantRule) {
				t.Errorf("CheckOperation(%s, %q) = %v, want rule %q", op, tc.path, err, tc.wantRule)
			}
		}
	}
}

func TestWindowsDriveRelativeNTFSStreamTrailingDotAndGlobDP(t *testing.T) {
	wsDir := t.TempDir()
	g, err := NewPathGuard([]string{wsDir}, false, PathGuardConfig{
		ProtectedPaths: []string{
			strings.Repeat("**/a/", 22) + "**/never_match",
		},
	})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}

	// 1. Drive-relative paths rejected in ResolvePath and caught in CheckOperation.
	for _, p := range []string{"C:.env", `C:.git\config`} {
		if _, _, err := g.ResolvePath(p, false); !errors.Is(err, ErrPathGuardDenied) {
			t.Errorf("ResolvePath(%q) = %v, want ErrPathGuardDenied", p, err)
		}
	}
	if err := g.CheckOperation(PathOpRead, "C:.env", "C:.env", "C:.env"); !errors.Is(err, ErrPathGuardDenied) || !strings.Contains(err.Error(), "builtin:dotenv") {
		t.Fatalf("CheckOperation(C:.env) = %v, want builtin:dotenv", err)
	}
	if err := g.CheckOperation(PathOpWrite, `C:.git\config`, `C:.git\config`, `C:.git\config`); !errors.Is(err, ErrPathGuardDenied) || !strings.Contains(err.Error(), "builtin:git-internals") {
		t.Fatalf("CheckOperation(C:.git\\config) = %v, want builtin:git-internals", err)
	}

	// 2. Windows NTFS ADS, trailing dots on sensitive files, workspace root, home dir, and OS system dirs caught.
	if _, _, err := g.ResolvePath(`C:\proj\.env::$DATA`, false); !errors.Is(err, ErrPathGuardDenied) {
		t.Fatalf("ResolvePath(NTFS ADS) = %v, want ErrPathGuardDenied", err)
	}
	for _, tc := range []struct {
		op       PathOp
		path     string
		wantRule string
	}{
		{PathOpWrite, `C:\proj\.env::$DATA`, "builtin:dotenv"},
		{PathOpWrite, `C:\proj\.env.`, "builtin:dotenv"},
		{PathOpWrite, `C:\proj\server.key.`, "builtin:private-key"},
		{PathOpWrite, `C:\proj\.git.\config`, "builtin:git-internals"},
		{PathOpWrite, `C:\Windows.\NewDir\x`, "builtin:system-dir"},
		{PathOpRemove, `C:\Program Files .\App`, "builtin:system-dir"},
	} {
		if err := g.CheckOperation(tc.op, tc.path, tc.path, tc.path); !errors.Is(err, ErrPathGuardDenied) || !strings.Contains(err.Error(), tc.wantRule) {
			t.Errorf("CheckOperation(%s, %q) = %v, want %s", tc.op, tc.path, err, tc.wantRule)
		}
	}

	// Trailing dot on workspace root or home dir MUST still be rejected by checkNotProtectedAncestor / ResolveLeafPath.
	if runtime.GOOS == "windows" {
		if _, _, err := g.ResolveLeafPath(wsDir + "."); !errors.Is(err, ErrPathGuardDenied) || !strings.Contains(err.Error(), "builtin:workspace-root") {
			t.Fatalf("ResolveLeafPath(wsDir.) = %v, want builtin:workspace-root", err)
		}
	}
	winGuard, err := NewPathGuard([]string{wsDir}, false, PathGuardConfig{
		HomeDir:        `C:\Users\alice`,
		ProtectedPaths: []string{"/opt/*/secrets/"},
	})
	if err != nil {
		t.Fatalf("NewPathGuard winGuard: %v", err)
	}
	if err := winGuard.checkNotProtectedAncestor(`C:\Users\alice.`, `C:\Users\alice.`); !errors.Is(err, ErrPathGuardDenied) || !strings.Contains(err.Error(), "builtin:home-dir") {
		t.Fatalf("checkNotProtectedAncestor(C:\\Users\\alice.) = %v, want builtin:home-dir", err)
	}
	// Wildcard absolute directory pattern must match descendants.
	if err := winGuard.CheckOperation(PathOpRead, "/opt/prod/secrets/db.yaml", "/opt/prod/secrets/db.yaml", "/opt/prod/secrets/db.yaml"); !errors.Is(err, ErrPathGuardDenied) {
		t.Fatalf("wildcard absolute dir pattern did not match: %v", err)
	}

	// 3. Repeated "**" glob pattern must complete in polynomial time (< 100ms), never hanging.
	deepPath := filepath.Join(wsDir, strings.Repeat("a/", 24)+"leaf.txt")
	start := time.Now()
	if err := g.CheckOperation(PathOpRead, deepPath, deepPath, "deep"); err != nil {
		t.Fatalf("unexpected deny on non-matching deep path: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("glob matching took too long (%v), possible backtracking regression", elapsed)
	}
}

func TestConfinedSentinelHostRedactionAndContextCWD(t *testing.T) {
	parent := t.TempDir()
	wsA := filepath.Join(parent, "ws-a")
	wsB := filepath.Join(parent, "ws-b")
	for _, d := range []string{wsA, wsB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(wsA, "same.txt"), []byte("in-A"), 0o600); err != nil {
		t.Fatalf("write wsA/same.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsB, "same.txt"), []byte("in-B"), 0o600); err != nil {
		t.Fatalf("write wsB/same.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsB, ".env"), []byte("SECRET=1"), 0o600); err != nil {
		t.Fatalf("write wsB/.env: %v", err)
	}

	g, err := NewPathGuard([]string{wsA, wsB}, true, PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}

	// 1. Confinement rejection wraps ErrPathGuardDenied.
	if _, _, err := g.ResolvePath("../outside.txt", false); !errors.Is(err, ErrPathGuardDenied) {
		t.Fatalf("confined ResolvePath escape err = %v, want ErrPathGuardDenied", err)
	}

	// 2. Display path for wsB in confined mode does NOT leak host parent prefix.
	absB, dispB, err := g.ResolvePath(filepath.Join(wsB, ".env"), false)
	if err != nil {
		t.Fatalf("ResolvePath(wsB/.env): %v", err)
	}
	if strings.Contains(dispB, parent) {
		t.Fatalf("confined displayPath leaked host prefix %q: %q", parent, dispB)
	}
	checkErr := g.CheckOperation(PathOpRead, "../ws-b/.env", absB, dispB)
	if !errors.Is(checkErr, ErrPathGuardDenied) || strings.Contains(checkErr.Error(), parent) {
		t.Fatalf("confined CheckOperation error = %v (must wrap ErrPathGuardDenied and not leak %q)", checkErr, parent)
	}

	// 3. Per-call WithCWD isolates relative resolution and returns cwd-relative displayPath,
	// and workspace[N]/... aliases round-trip cleanly in confined mode.
	absFromA, dispFromA, err := g.ResolvePathCtx(WithCWD(context.Background(), wsA), "same.txt", false)
	if err != nil {
		t.Fatalf("ResolvePathCtx(wsA): %v", err)
	}
	absFromB, dispFromB, err := g.ResolvePathCtx(WithCWD(context.Background(), wsB), "same.txt", false)
	if err != nil {
		t.Fatalf("ResolvePathCtx(wsB): %v", err)
	}
	if absFromA == absFromB {
		t.Fatalf("WithCWD failed to isolate sessions: both resolved to %q", absFromA)
	}
	if dispFromA != "same.txt" || dispFromB != "same.txt" {
		t.Fatalf("WithCWD displayPaths = (%q, %q), want (\"same.txt\", \"same.txt\")", dispFromA, dispFromB)
	}
	absAliasB, _, err := g.ResolvePath("workspace[1]/same.txt", false)
	if err != nil || absAliasB != absFromB {
		t.Fatalf("workspace[1]/same.txt resolved to (%q, %v), want %q", absAliasB, err, absFromB)
	}

	// 4. Cleaning ".." in rawPath avoids false positive on ".git/../same.txt".
	if err := g.CheckOperation(PathOpWrite, ".git/../same.txt", filepath.Join(wsA, "same.txt"), "same.txt"); err != nil {
		t.Fatalf(".git/../same.txt should not trigger builtin:git-internals, got: %v", err)
	}

	// 5. On Windows, root-relative "\Windows\win.ini" anchors to drive root and hits builtin:system-dir.
	if runtime.GOOS == "windows" {
		gUnconfined, err := NewPathGuard([]string{wsA}, false, PathGuardConfig{})
		if err != nil {
			t.Fatalf("NewPathGuard unconfined: %v", err)
		}
		absWin, dispWin, err := gUnconfined.ResolvePath(`\Windows\win.ini`, false)
		if err != nil {
			t.Fatalf("ResolvePath(\\Windows\\win.ini): %v", err)
		}
		if err := gUnconfined.CheckOperation(PathOpWrite, `\Windows\win.ini`, absWin, dispWin); !errors.Is(err, ErrPathGuardDenied) || !strings.Contains(err.Error(), "builtin:system-dir") {
			t.Fatalf("expected builtin:system-dir for \\Windows\\win.ini, got abs=%q err=%v", absWin, err)
		}
	}
}

func TestPathGuard_MargoPR112Regressions(t *testing.T) {
	ws := t.TempDir()
	otherHome := t.TempDir()
	otherCfg := t.TempDir()

	// 1. IsSensitiveForTraversal parity with CheckOperation across UNC, tilde, and ".." paths.
	gUNC, err := NewPathGuard([]string{ws}, false, PathGuardConfig{
		HomeDir:        otherHome,
		UserConfigDir:  otherCfg,
		ProtectedPaths: []string{"//server/share/secrets/sub/", "/server/share/secrets/sub/"},
	})
	if err != nil {
		t.Fatalf("NewPathGuard UNC: %v", err)
	}
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"//server/share/secrets/sub/token.txt", true},
		{"//server/share/public/readme.txt", false},
		{"~/.ssh/id_rsa", true},
		{filepath.Join(ws, "a", "..", ".env"), true},
	} {
		gotTrav := gUNC.IsSensitiveForTraversal(tc.path)
		gotDirect := gUNC.CheckOperation(PathOpRead, tc.path, tc.path, tc.path) != nil
		if gotTrav != gotDirect || gotTrav != tc.want {
			t.Fatalf("path %q: IsSensitiveForTraversal=%v, CheckOperationBlocked=%v, want=%v", tc.path, gotTrav, gotDirect, tc.want)
		}
	}

	// 2. EqualFold parity for config.j\u017fon (U+017F long s) vs builtin:doro-config.
	gCfg, err := NewPathGuard([]string{ws}, false, PathGuardConfig{
		HomeDir:       otherHome,
		UserConfigDir: otherCfg,
	})
	if err != nil {
		t.Fatalf("NewPathGuard cfg: %v", err)
	}
	longSTarget := filepath.ToSlash(otherHome) + "/.doro/config.j\u017fon"
	if err := gCfg.CheckOperation(PathOpRead, longSTarget, longSTarget, longSTarget); err == nil {
		t.Fatalf("expected builtin:doro-config to block EqualFold variant %q", longSTarget)
	}

	// 3. Root-level .config/doro/config.json without leading segment must not be falsely blocked.
	for _, rootPath := range []string{
		"C:/.config/doro/config.json",
		"C:/appdata/roaming/doro/config.json",
		"C:/library/Application Support/doro/config.json",
	} {
		if err := gCfg.CheckOperation(PathOpRead, rootPath, rootPath, rootPath); err != nil {
			t.Fatalf("root-level path %q should not trigger builtin:doro-config: %v", rootPath, err)
		}
	}

	// 4. AllowedPaths relSegs caching must stay isolated across fold=false vs fold=true patterns.
	gFold, err := NewPathGuard([]string{ws}, false, PathGuardConfig{
		HomeDir:       otherHome,
		UserConfigDir: otherCfg,
		AllowedPaths:  []string{"nomatch/z", "C:f*/.env"},
	})
	if err != nil {
		t.Fatalf("NewPathGuard fold: %v", err)
	}
	foldTarget := gFold.PrimaryRoot() + "/C:C:foo/.env"
	if err := gFold.CheckOperation(PathOpRead, foldTarget, foldTarget, foldTarget); err == nil {
		t.Fatalf("mixed fold AllowedPaths must not allow %q past builtin:dotenv", foldTarget)
	}
}

type fakeDirEntry struct {
	name string
	typ  fs.FileMode
}

func (e fakeDirEntry) Name() string               { return e.name }
func (e fakeDirEntry) IsDir() bool                { return e.typ.IsDir() }
func (e fakeDirEntry) Type() fs.FileMode          { return e.typ }
func (e fakeDirEntry) Info() (fs.FileInfo, error) { return nil, fs.ErrInvalid }

func findDirEntry(t *testing.T, dir, name string) fs.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", dir, err)
	}
	for _, e := range entries {
		if e.Name() == name {
			return e
		}
	}
	t.Fatalf("entry %q not found in %q", name, dir)
	return nil
}

func TestPathGuardEntryAllowed(t *testing.T) {
	parent := t.TempDir()
	wsDir := filepath.Join(parent, "workspace")
	nestedDir := filepath.Join(wsDir, "sub", "nested")
	outsideDir := filepath.Join(parent, "outside")
	for _, d := range []string{nestedDir, outsideDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %q: %v", d, err)
		}
	}

	gConfined, err := NewPathGuard([]string{wsDir}, true, PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard(confined): %v", err)
	}
	gUnconfined, err := NewPathGuard([]string{wsDir}, false, PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard(unconfined): %v", err)
	}

	root := gConfined.PrimaryRoot()
	canonSub := filepath.Join(root, "sub")
	canonNested := filepath.Join(canonSub, "nested")
	canonOutside := filepath.Join(filepath.Dir(root), "outside")

	// 1. Regular subdirectories inside root pass without triggering link resolution.
	subEntry := findDirEntry(t, root, "sub")
	nestedEntry := findDirEntry(t, canonSub, "nested")
	if !gConfined.EntryAllowed(canonSub, subEntry) {
		t.Fatalf("confined EntryAllowed rejected regular subdir %q", canonSub)
	}
	if !gConfined.EntryAllowed(canonNested, nestedEntry) {
		t.Fatalf("confined EntryAllowed rejected nested regular subdir %q", canonNested)
	}
	if !gUnconfined.EntryAllowed(canonNested, nestedEntry) {
		t.Fatalf("unconfined EntryAllowed rejected nested regular subdir %q", canonNested)
	}
	// A NUL-containing regular dir path under root still passes because regular dirs skip Lstat.
	badProbePath := filepath.Join(root, "bad\x00name")
	if !gConfined.EntryAllowed(badProbePath, fakeDirEntry{name: "bad\x00name", typ: fs.ModeDir}) {
		t.Fatalf("expected regular dir entry to skip filesystem link resolution")
	}

	// 2. Regular directory outside root is rejected when confined, allowed when unconfined.
	outsideEntry := findDirEntry(t, filepath.Dir(root), "outside")
	if gConfined.EntryAllowed(canonOutside, outsideEntry) {
		t.Fatalf("confined EntryAllowed allowed outside dir %q", canonOutside)
	}
	if !gUnconfined.EntryAllowed(canonOutside, outsideEntry) {
		t.Fatalf("unconfined EntryAllowed rejected outside dir %q", canonOutside)
	}

	// 3. Symlinks: in-root allowed, escaping rejected when confined.
	inRootLink := filepath.Join(root, "link-in-root")
	escapeLink := filepath.Join(root, "link-escape")
	if err := os.Symlink(canonNested, inRootLink); err == nil {
		if err := os.Symlink(canonOutside, escapeLink); err != nil {
			t.Fatalf("symlink escape: %v", err)
		}
		inRootEntry := findDirEntry(t, root, "link-in-root")
		escapeEntry := findDirEntry(t, root, "link-escape")

		if !gConfined.EntryAllowed(inRootLink, inRootEntry) {
			t.Fatalf("confined EntryAllowed rejected in-root symlink %q", inRootLink)
		}
		if gConfined.EntryAllowed(escapeLink, escapeEntry) {
			t.Fatalf("confined EntryAllowed allowed escaping symlink %q", escapeLink)
		}
		if !gUnconfined.EntryAllowed(escapeLink, escapeEntry) {
			t.Fatalf("unconfined EntryAllowed rejected non-sensitive symlink %q", escapeLink)
		}

		// 4. Irregular reparse point mode (used for Windows NTFS junctions) always
		// triggers link resolution: escaping returns false, in-root returns true.
		if gConfined.EntryAllowed(escapeLink, fakeDirEntry{name: "link-escape", typ: fs.ModeIrregular}) {
			t.Fatalf("confined EntryAllowed allowed escaping ModeIrregular entry")
		}
		if !gConfined.EntryAllowed(inRootLink, fakeDirEntry{name: "link-in-root", typ: fs.ModeIrregular}) {
			t.Fatalf("confined EntryAllowed rejected in-root ModeIrregular entry")
		}
	}

	// Even without symlink privileges, verify ModeIrregular probes the filesystem and rejects unresolvable entries.
	if gConfined.EntryAllowed(badProbePath, fakeDirEntry{name: "bad\x00name", typ: fs.ModeIrregular}) {
		t.Fatalf("confined EntryAllowed allowed unresolvable ModeIrregular entry")
	}

	// 5. Real Windows NTFS directory junctions via mklink /J.
	if runtime.GOOS == "windows" {
		inRootJunction := filepath.Join(root, "junction-in-root")
		escapeJunction := filepath.Join(root, "junction-escape")
		if out, err := exec.Command("cmd", "/C", "mklink", "/J", inRootJunction, canonNested).CombinedOutput(); err != nil {
			t.Skipf("mklink /J in-root failed: %v (%s)", err, string(out))
		}
		if out, err := exec.Command("cmd", "/C", "mklink", "/J", escapeJunction, canonOutside).CombinedOutput(); err != nil {
			t.Skipf("mklink /J escape failed: %v (%s)", err, string(out))
		}
		inRootJEntry := findDirEntry(t, root, "junction-in-root")
		escapeJEntry := findDirEntry(t, root, "junction-escape")
		if !gConfined.EntryAllowed(inRootJunction, inRootJEntry) {
			t.Fatalf("confined EntryAllowed rejected in-root NTFS junction")
		}
		if gConfined.EntryAllowed(escapeJunction, escapeJEntry) {
			t.Fatalf("confined EntryAllowed allowed escaping NTFS junction")
		}
	}
}

func TestPathGuardNestedWorkdirOrderIndependence(t *testing.T) {
	mainDir := t.TempDir()
	repoDir := t.TempDir()
	nestedDir := filepath.Join(repoDir, "nested")
	deepDir := filepath.Join(nestedDir, "deep")
	privateDir := filepath.Join(nestedDir, "plugins", "private")
	writableDir := filepath.Join(nestedDir, "plugins", "writable")
	deepSecretDir := filepath.Join(deepDir, "vault")
	for _, d := range []string{mainDir, repoDir, nestedDir, deepDir, privateDir, writableDir, deepSecretDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	privateFile := filepath.Join(privateDir, "secret.txt")
	writableFile := filepath.Join(writableDir, "cfg.yaml")
	deepSecretFile := filepath.Join(deepSecretDir, "token.txt")
	publicFile := filepath.Join(nestedDir, "public.txt")
	for _, f := range []string{privateFile, writableFile, deepSecretFile, publicFile} {
		if err := os.WriteFile(f, []byte("ok"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// EvalSymlinks to match canonical roots stored by PathGuard.
	eval := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return p
	}
	mainCanon := eval(mainDir)
	privateFile = eval(privateFile)
	writableFile = eval(writableFile)
	deepSecretFile = eval(deepSecretFile)
	publicFile = eval(publicFile)

	// 1. Swapping nested secondary workdirs must never weaken protected_paths or protected_write_paths.
	cfg := PathGuardConfig{
		ProtectedPaths:      []string{"plugins/private", "nested/deep/vault"},
		ProtectedWritePaths: []string{"plugins/writable"},
	}
	orders := [][]string{
		{mainDir, repoDir, nestedDir, deepDir},
		{mainDir, nestedDir, repoDir, deepDir},
		{mainDir, deepDir, nestedDir, repoDir},
		{mainDir, repoDir, deepDir, nestedDir},
	}
	for i, dirs := range orders {
		g, err := NewPathGuard(dirs, true, cfg)
		if err != nil {
			t.Fatalf("order %d NewPathGuard: %v", i, err)
		}
		if canonicalPathKey(g.PrimaryRoot()) != canonicalPathKey(mainCanon) {
			t.Fatalf("order %d PrimaryRoot = %q, want %q", i, g.PrimaryRoot(), mainCanon)
		}
		for _, op := range []PathOp{PathOpRead, PathOpWrite, PathOpEdit, PathOpRemove, PathOpList, PathOpGrep} {
			if err := g.CheckOperation(op, privateFile, privateFile, "secret.txt"); !errors.Is(err, ErrPathGuardDenied) {
				t.Fatalf("order %d op=%s privateFile: want ErrPathGuardDenied, got %v", i, op, err)
			}
			if err := g.CheckOperation(op, deepSecretFile, deepSecretFile, "token.txt"); !errors.Is(err, ErrPathGuardDenied) {
				t.Fatalf("order %d op=%s deepSecretFile: want ErrPathGuardDenied, got %v", i, op, err)
			}
		}
		if !g.IsSensitiveForTraversal(privateFile) {
			t.Fatalf("order %d IsSensitiveForTraversal(privateFile) = false, want true", i)
		}
		if !g.IsSensitiveForTraversal(deepSecretFile) {
			t.Fatalf("order %d IsSensitiveForTraversal(deepSecretFile) = false, want true", i)
		}
		// Write-only protected path: read allowed, write/edit/remove denied in every order.
		if err := g.CheckOperation(PathOpRead, writableFile, writableFile, "cfg.yaml"); err != nil {
			t.Fatalf("order %d read writableFile: unexpected error %v", i, err)
		}
		for _, op := range []PathOp{PathOpWrite, PathOpEdit, PathOpRemove} {
			if err := g.CheckOperation(op, writableFile, writableFile, "cfg.yaml"); !errors.Is(err, ErrPathGuardDenied) {
				t.Fatalf("order %d op=%s writableFile: want ErrPathGuardDenied, got %v", i, op, err)
			}
		}
		// Hop passing through nested protected path must be denied in every order.
		if err := g.CheckOperationWithHops(PathOpRead, publicFile, publicFile, "public.txt", []string{privateFile}); !errors.Is(err, ErrPathGuardDenied) {
			t.Fatalf("order %d protected hop: want ErrPathGuardDenied, got %v", i, err)
		}
		// Ordinary public file remains allowed in every order.
		if err := g.CheckOperation(PathOpWrite, publicFile, publicFile, "public.txt"); err != nil {
			t.Fatalf("order %d write publicFile: unexpected error %v", i, err)
		}
	}

	// 2. Allowlist interaction: same-workspace exception still overrides, while an
	//    outer-workspace allowlist never weakens inner-workspace protection in any order.
	sameWSAllowCfg := PathGuardConfig{
		ProtectedPaths: []string{"plugins/private"},
		AllowedPaths:   []string{"plugins/private"},
	}
	outerOnlyAllowCfg := PathGuardConfig{
		ProtectedPaths: []string{"plugins/private"},
		AllowedPaths:   []string{"nested/plugins/private"},
	}
	for _, dirs := range [][]string{{mainDir, repoDir, nestedDir}, {mainDir, nestedDir, repoDir}} {
		gAllow, err := NewPathGuard(dirs, true, sameWSAllowCfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := gAllow.CheckOperation(PathOpRead, privateFile, privateFile, "secret.txt"); err != nil {
			t.Fatalf("same-workspace allowlist %v: unexpected error %v", dirs, err)
		}

		gDeny, err := NewPathGuard(dirs, true, outerOnlyAllowCfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := gDeny.CheckOperation(PathOpRead, privateFile, privateFile, "secret.txt"); !errors.Is(err, ErrPathGuardDenied) {
			t.Fatalf("outer-only allowlist %v weakened nested protection: got %v", dirs, err)
		}
	}
}

func TestPathGuard_ManyNestedSubWorkDirsLinearMemoryAndFastCheck(t *testing.T) {
	parent := t.TempDir()
	const subCount = 250
	dirs := make([]string, 0, subCount+1)
	dirs = append(dirs, parent)
	for i := range subCount {
		sub := filepath.Join(parent, fmt.Sprintf("sub-%03d", i))
		if err := os.MkdirAll(filepath.Join(sub, "vault"), 0o755); err != nil {
			t.Fatal(err)
		}
		dirs = append(dirs, sub)
	}
	g, err := NewPathGuard(dirs, true, PathGuardConfig{
		ProtectedPaths: []string{"vault/**"},
	})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}
	if len(g.normRoots) != subCount+1 {
		t.Fatalf("len(normRoots) = %d, want %d", len(g.normRoots), subCount+1)
	}
	if len(g.nestedRoots) != subCount {
		t.Fatalf("len(nestedRoots) = %d, want %d", len(g.nestedRoots), subCount)
	}
	target := filepath.Join(dirs[subCount], "vault", "secret.txt")
	if err := g.CheckOperation(PathOpRead, target, target, "secret.txt"); !errors.Is(err, ErrPathGuardDenied) {
		t.Fatalf("expected nested vault file to be denied, got %v", err)
	}
	pub := filepath.Join(dirs[subCount], "public.txt")
	if err := g.CheckOperation(PathOpRead, pub, pub, "public.txt"); err != nil {
		t.Fatalf("expected public file to be allowed, got %v", err)
	}
}

func TestResolveImplicitGuardDirsMatchesNewPathGuard(t *testing.T) {
	ws := t.TempDir()
	customHome := t.TempDir()
	customCfg := t.TempDir()
	cfg := PathGuardConfig{
		HomeDir:       customHome,
		UserConfigDir: customCfg,
	}
	gotHome, gotCfg := ResolveImplicitGuardDirs(cfg)
	g, err := NewPathGuard([]string{ws}, true, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if gotHome != g.HomeDir() || gotCfg != g.UserConfigDir() {
		t.Fatalf("ResolveImplicitGuardDirs = (%q, %q), PathGuard = (%q, %q)", gotHome, gotCfg, g.HomeDir(), g.UserConfigDir())
	}
	if gotHome == "" || gotCfg == "" {
		t.Fatalf("expected non-empty resolved implicit dirs: home=%q cfg=%q", gotHome, gotCfg)
	}
}

func TestPathGuard_ResolveNativePathPreservesUnixBackslash(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("backslash is the native path separator on Windows")
	}
	base := t.TempDir()
	backslashDir := filepath.Join(base, `proj\demo`)
	nestedDir := filepath.Join(base, "proj", "demo")
	for _, d := range []string{backslashDir, nestedDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	realBackslash, err := filepath.EvalSymlinks(backslashDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, confined := range []bool{false, true} {
		g, err := NewPathGuard([]string{backslashDir}, confined, PathGuardConfig{})
		if err != nil {
			t.Fatalf("NewPathGuard(confined=%t): %v", confined, err)
		}
		abs, _, _, err := g.ResolveNativePath(realBackslash, true)
		if err != nil {
			t.Fatalf("ResolveNativePath(confined=%t): %v", confined, err)
		}
		if abs != realBackslash {
			t.Fatalf("ResolveNativePath(confined=%t) = %q, want literal %q", confined, abs, realBackslash)
		}
	}
}
