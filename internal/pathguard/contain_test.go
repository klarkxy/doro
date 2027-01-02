package pathguard

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestResolveRoot(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	if err := os.MkdirAll(realDir, 0755); err != nil {
		t.Fatal(err)
	}
	canonicalRealDir, err := filepath.EvalSymlinks(realDir)
	if err != nil {
		t.Fatal(err)
	}

	filePath := filepath.Join(base, "not-a-dir.txt")
	if err := os.WriteFile(filePath, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}

	t.Run("empty and whitespace", func(t *testing.T) {
		for _, in := range []string{"", "   ", "\t\n"} {
			_, err := ResolveRoot(in)
			var re *RootError
			if !errors.As(err, &re) || re.Stage != RootStageEmpty {
				t.Fatalf("ResolveRoot(%q) err=%v, want RootError with stage %q", in, err, RootStageEmpty)
			}
			if re.Unwrap() != nil {
				t.Fatalf("ResolveRoot(%q) unexpected cause: %v", in, re.Unwrap())
			}
		}
	})

	t.Run("missing path", func(t *testing.T) {
		missing := filepath.Join(base, "does-not-exist")
		_, err := ResolveRoot(missing)
		var re *RootError
		if !errors.As(err, &re) || re.Stage != RootStageEvalSymlinks {
			t.Fatalf("ResolveRoot(missing) err=%v, want RootError with stage %q", err, RootStageEvalSymlinks)
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("ResolveRoot(missing) should unwrap to os.ErrNotExist, got %v", err)
		}
	})

	t.Run("file not directory", func(t *testing.T) {
		_, err := ResolveRoot(filePath)
		var re *RootError
		if !errors.As(err, &re) || re.Stage != RootStageNotDir {
			t.Fatalf("ResolveRoot(file) err=%v, want RootError with stage %q", err, RootStageNotDir)
		}
		if re.Unwrap() != nil {
			t.Fatalf("ResolveRoot(file) unexpected cause: %v", re.Unwrap())
		}
	})

	t.Run("valid directory", func(t *testing.T) {
		got, err := ResolveRoot(realDir)
		if err != nil {
			t.Fatalf("ResolveRoot(realDir) failed: %v", err)
		}
		if got != canonicalRealDir {
			t.Fatalf("ResolveRoot(realDir) = %q, want %q", got, canonicalRealDir)
		}
	})

	t.Run("symlinked directory resolves to canonical path", func(t *testing.T) {
		linkDir := filepath.Join(base, "link-root")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		got, err := ResolveRoot(linkDir)
		if err != nil {
			t.Fatalf("ResolveRoot(linkDir) failed: %v", err)
		}
		if got != canonicalRealDir {
			t.Fatalf("ResolveRoot(linkDir) = %q, want %q", got, canonicalRealDir)
		}
	})
}

func TestIsAbsoluteOrDrivePath(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{path: "/etc/passwd", want: true},
		{path: `\Windows\System32`, want: true},
		{path: `\\server\share\file.txt`, want: true},
		{path: `C:\Users\alice`, want: true},
		{path: `c:/Users/alice`, want: true},
		{path: `C:relative-on-drive`, want: true},
		{path: `z:foo`, want: true},
		{path: `Z:`, want: true},
		{path: ``, want: false},
		{path: `.`, want: false},
		{path: `./sub/file.txt`, want: false},
		{path: `sub/file.txt`, want: false},
		{path: `../outside`, want: false},
		// On Windows, filepath.VolumeName treats any "<char>:" prefix (not only A-Z)
		// as a volume name; on non-Windows hosts only ASCII drive letters [A-Za-z]: are flagged.
		{path: `1:not-a-drive`, want: runtime.GOOS == "windows"},
		{path: `ab:not-a-drive`, want: false},
	}
	for _, tc := range cases {
		if got := IsAbsoluteOrDrivePath(tc.path); got != tc.want {
			t.Errorf("IsAbsoluteOrDrivePath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestWithinDir(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	sibling := root + "2"

	cases := []struct {
		name   string
		root   string
		target string
		want   bool
	}{
		{name: "same dir", root: root, target: root, want: true},
		{name: "direct child", root: root, target: filepath.Join(root, "a.txt"), want: true},
		{name: "nested child", root: root, target: filepath.Join(root, "a", "b", "c.txt"), want: true},
		{name: "parent dir", root: root, target: filepath.Dir(root), want: false},
		{name: "sibling with matching prefix", root: root, target: sibling, want: false},
		{name: "child of sibling with matching prefix", root: root, target: filepath.Join(sibling, "a.txt"), want: false},
		{name: "relative escape", root: root, target: filepath.Join(root, "..", "outside"), want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := WithinDir(tc.root, tc.target); got != tc.want {
				t.Errorf("WithinDir(%q, %q) = %v, want %v", tc.root, tc.target, got, tc.want)
			}
		})
	}
}

func TestWalkContainedBasicAndSymlinks(t *testing.T) {
	base := t.TempDir()
	rootRaw := filepath.Join(base, "root")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(filepath.Join(rootRaw, "sub", "deep"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootRaw, "sub", "deep", "ok.txt"), []byte("ok"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0644); err != nil {
		t.Fatal(err)
	}

	realRoot, err := ResolveRoot(rootRaw)
	if err != nil {
		t.Fatal(err)
	}

	// "." and "" return realRoot.
	for _, p := range []string{"", "."} {
		got, err := WalkContained(realRoot, p)
		if err != nil || got != realRoot {
			t.Fatalf("WalkContained(%q) = (%q, %v), want (%q, nil)", p, got, err, realRoot)
		}
	}

	// Normal nested file and non-existent leaf under valid dir.
	wantOK := filepath.Join(realRoot, "sub", "deep", "ok.txt")
	if got, err := WalkContained(realRoot, "sub/deep/ok.txt"); err != nil || got != wantOK {
		t.Fatalf("WalkContained(sub/deep/ok.txt) = (%q, %v), want (%q, nil)", got, err, wantOK)
	}
	wantNew := filepath.Join(realRoot, "sub", "new.txt")
	if got, err := WalkContained(realRoot, "sub/new.txt"); err != nil || got != wantNew {
		t.Fatalf("WalkContained(sub/new.txt) = (%q, %v), want (%q, nil)", got, err, wantNew)
	}

	// Symlink staying inside root (relative and absolute).
	relInsideLink := filepath.Join(realRoot, "rel-inside")
	if err := os.Symlink(filepath.Join("sub", "deep"), relInsideLink); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if got, err := WalkContained(realRoot, "rel-inside/ok.txt"); err != nil || got != wantOK {
		t.Fatalf("relative inside symlink = (%q, %v), want (%q, nil)", got, err, wantOK)
	}

	absInsideLink := filepath.Join(realRoot, "abs-inside")
	if err := os.Symlink(filepath.Join(realRoot, "sub", "deep"), absInsideLink); err != nil {
		t.Fatal(err)
	}
	if got, err := WalkContained(realRoot, "abs-inside/ok.txt"); err != nil || got != wantOK {
		t.Fatalf("absolute inside symlink = (%q, %v), want (%q, nil)", got, err, wantOK)
	}

	// Relative symlink using ".." that still stays inside realRoot.
	dotDotInsideLink := filepath.Join(realRoot, "sub", "back-to-ok")
	if err := os.Symlink(filepath.Join("..", "sub", "deep", "ok.txt"), dotDotInsideLink); err != nil {
		t.Fatal(err)
	}
	if got, err := WalkContained(realRoot, "sub/back-to-ok"); err != nil || got != wantOK {
		t.Fatalf("relative .. inside symlink = (%q, %v), want (%q, nil)", got, err, wantOK)
	}

	// Relative and absolute symlinks escaping root must be rejected.
	relEscape := filepath.Join(realRoot, "rel-escape")
	if err := os.Symlink(filepath.Join("..", "outside"), relEscape); err != nil {
		t.Fatal(err)
	}
	if _, err := WalkContained(realRoot, "rel-escape/secret.txt"); !errors.Is(err, ErrPathEscapesRoot) {
		t.Fatalf("relative escape symlink: got err=%v, want ErrPathEscapesRoot", err)
	}

	absEscape := filepath.Join(realRoot, "abs-escape")
	if err := os.Symlink(outside, absEscape); err != nil {
		t.Fatal(err)
	}
	if _, err := WalkContained(realRoot, "abs-escape/secret.txt"); !errors.Is(err, ErrPathEscapesRoot) {
		t.Fatalf("absolute escape symlink: got err=%v, want ErrPathEscapesRoot", err)
	}
}

func TestWalkContainedHopLimit(t *testing.T) {
	rootRaw := t.TempDir()
	realRoot, err := ResolveRoot(rootRaw)
	if err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(realRoot, "leaf.txt")
	if err := os.WriteFile(targetFile, []byte("leaf"), 0644); err != nil {
		t.Fatal(err)
	}

	// Build a chain of 41 symlinks: hop41 -> hop40 -> ... -> hop1 -> leaf.txt.
	prev := "leaf.txt"
	for i := 1; i <= maxWorkspaceLinkHops+1; i++ {
		name := fmt.Sprintf("hop%d", i)
		if err := os.Symlink(prev, filepath.Join(realRoot, name)); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		prev = name
	}

	// Exactly maxWorkspaceLinkHops (40) hops succeeds.
	got, err := WalkContained(realRoot, fmt.Sprintf("hop%d", maxWorkspaceLinkHops))
	if err != nil {
		t.Fatalf("chain of %d hops failed: %v", maxWorkspaceLinkHops, err)
	}
	if got != targetFile {
		t.Fatalf("chain of %d hops = %q, want %q", maxWorkspaceLinkHops, got, targetFile)
	}

	// maxWorkspaceLinkHops+1 (41) hops fails with ErrTooManyLinkHops.
	if _, err := WalkContained(realRoot, fmt.Sprintf("hop%d", maxWorkspaceLinkHops+1)); !errors.Is(err, ErrTooManyLinkHops) {
		t.Fatalf("chain of %d hops: got err=%v, want ErrTooManyLinkHops", maxWorkspaceLinkHops+1, err)
	}

	// Symlink cycle also hits ErrTooManyLinkHops.
	if err := os.Symlink("cycle-b", filepath.Join(realRoot, "cycle-a")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("cycle-a", filepath.Join(realRoot, "cycle-b")); err != nil {
		t.Fatal(err)
	}
	if _, err := WalkContained(realRoot, "cycle-a"); !errors.Is(err, ErrTooManyLinkHops) {
		t.Fatalf("symlink cycle: got err=%v, want ErrTooManyLinkHops", err)
	}
}

func TestWalkContainedJunctionPrefixStripping(t *testing.T) {
	if runtime.GOOS == "windows" {
		// On Windows, symlinks containing literal `\??\` cannot be created directly via os.Symlink;
		// real NTFS junctions are already exercised by plugins_test.go and preview_test.go.
		t.Skip("synthetic \\??\\ symlink target test is POSIX-only")
	}

	base := t.TempDir()
	rootRaw := filepath.Join(base, "root")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(filepath.Join(rootRaw, "inside"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0755); err != nil {
		t.Fatal(err)
	}
	insideFile := filepath.Join(rootRaw, "inside", "data.txt")
	if err := os.WriteFile(insideFile, []byte("ok"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("no"), 0644); err != nil {
		t.Fatal(err)
	}

	realRoot, err := ResolveRoot(rootRaw)
	if err != nil {
		t.Fatal(err)
	}
	realInsideDir := filepath.Join(realRoot, "inside")
	realOutsideDir, err := ResolveRoot(outside)
	if err != nil {
		t.Fatal(err)
	}

	// Link target prefixed with `\??\` pointing inside realRoot should be stripped and resolved.
	junctionInside := filepath.Join(realRoot, "j-inside")
	if err := os.Symlink(`\??\`+realInsideDir, junctionInside); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	want := filepath.Join(realInsideDir, "data.txt")
	if got, err := WalkContained(realRoot, "j-inside/data.txt"); err != nil || got != want {
		t.Fatalf("junction-prefixed inside link = (%q, %v), want (%q, nil)", got, err, want)
	}

	// Link target prefixed with `\??\` pointing outside realRoot must be rejected.
	junctionOutside := filepath.Join(realRoot, "j-outside")
	if err := os.Symlink(`\??\`+realOutsideDir, junctionOutside); err != nil {
		t.Fatal(err)
	}
	if _, err := WalkContained(realRoot, "j-outside/secret.txt"); !errors.Is(err, ErrPathEscapesRoot) {
		t.Fatalf("junction-prefixed outside link: got err=%v, want ErrPathEscapesRoot", err)
	}

	// Link target prefixed with `\??\` and a Windows drive letter must also be rejected.
	junctionDrive := filepath.Join(realRoot, "j-drive")
	if err := os.Symlink(`\??\C:\Windows\System32`, junctionDrive); err != nil {
		t.Fatal(err)
	}
	if _, err := WalkContained(realRoot, "j-drive/cmd.exe"); !errors.Is(err, ErrPathEscapesRoot) {
		t.Fatalf("junction-prefixed drive link: got err=%v, want ErrPathEscapesRoot", err)
	}
}
