//go:build !windows

package preset

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestSymlinkTargetParent(t *testing.T) {
	for _, confined := range []bool{false, true} {
		name := "unconfined"
		if confined {
			name = "confined"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, "real", "child"), 0700); err != nil {
				t.Fatal(err)
			}
			original := filepath.Join(root, "real", "note.txt")
			unrelated := filepath.Join(root, "note.txt")
			for path, content := range map[string]string{original: "original", unrelated: "unrelated"} {
				if err := os.WriteFile(path, []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			// Keep ".." literal in the link payload. The kernel follows "via"
			// into real/child before stepping up to real.
			for link, target := range map[string]string{
				"via":        "real/child",
				"relative":   "via/../note.txt",
				"real/again": "../via",
				"chained":    "via/../again/../note.txt",
				"absolute":   root + "/via/..",
				"invalid":    "note.txt/../note.txt",
				"missing":    "absent/../note.txt",
			} {
				if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
					t.Fatal(err)
				}
			}
			check := func(path, want string) {
				t.Helper()
				got, err := os.ReadFile(path)
				if err != nil || string(got) != want {
					t.Errorf("read %q = %q, %v, want %q", path, got, err, want)
				}
			}
			opts := ApplyOptions{WorkDir: root, ConfineWorkDir: confined}
			w, err := newWorkspace(opts)
			if err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			check(filepath.Join(root, "relative"), "original")
			check(filepath.Join(root, "absolute", "note.txt"), "original")
			if _, err := w.fsWrite(ctx, []any{"relative", "written"}); err != nil {
				t.Fatal(err)
			}
			check(original, "written")
			check(unrelated, "unrelated")
			read, err := w.fsRead(ctx, []any{"absolute/note.txt"})
			if err != nil || read.(map[string]any)["content"] != "written" {
				t.Fatalf("fs.read = %v, %v", read, err)
			}
			if _, err := w.fsEdit(ctx, []any{"absolute/note.txt", "written", "edited"}); err != nil {
				t.Fatal(err)
			}
			check(original, "edited")
			check(unrelated, "unrelated")
			read, err = w.fsRead(ctx, []any{"chained"})
			if err != nil || read.(map[string]any)["content"] != "edited" {
				t.Fatalf("chained fs.read = %v, %v", read, err)
			}
			if _, err := w.fsWrite(ctx, []any{"absolute/new/file", "created"}); err != nil {
				t.Fatal(err)
			}
			check(filepath.Join(root, "real", "new", "file"), "created")
			if _, err := os.Stat(filepath.Join(root, "new")); !os.IsNotExist(err) {
				t.Errorf("created a directory at the wrong location: %v", err)
			}
			for link, want := range map[string]error{"invalid": syscall.ENOTDIR, "missing": os.ErrNotExist} {
				if _, err := w.fsWrite(ctx, []any{link, "wrong"}); !errors.Is(err, want) {
					t.Errorf("write through %s: got %v, want %v", link, err, want)
				}
			}
			check(unrelated, "unrelated")

			opts.PathGuard.ProtectedPaths = []string{"via"}
			guarded, err := newWorkspace(opts)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := guarded.fsWrite(ctx, []any{"relative", "blocked"}); !errors.Is(err, ErrPathGuardDenied) {
				t.Errorf("protected intermediate link: %v", err)
			}
			check(original, "edited")
			check(unrelated, "unrelated")
		})
	}
}

func TestUnconfinedPrefixIsNotADirectory(t *testing.T) {
	file := filepath.Join(t.TempDir(), "plain")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	// Lstat on the second component sees ENOTDIR, not a missing leaf.
	path := filepath.Join(file, "child")
	if _, _, err := (&PathGuard{}).resolveLinksUnconfinedWithHops(path, path); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("non-directory prefix: got %v, want ENOTDIR", err)
	}
}
