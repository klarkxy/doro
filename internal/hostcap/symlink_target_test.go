//go:build !windows

package hostcap

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/klarkxy/doro/internal/pathguard"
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
			if _, err := os.Stat(filepath.Join(root, "new")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("created a directory at the wrong location: %v", err)
			}
			for link, want := range map[string]error{"invalid": syscall.ENOTDIR, "missing": os.ErrNotExist} {
				if _, err := w.fsRead(ctx, []any{link}); !errors.Is(err, want) {
					t.Errorf("read through %s: got %v, want %v", link, err, want)
				}
				if _, err := w.fsWrite(ctx, []any{link, "wrong"}); !errors.Is(err, want) {
					t.Errorf("write through %s: got %v, want %v", link, err, want)
				}
			}
			checkSymlinkUnlink(t, w, ctx, root, "invalid")
			check(unrelated, "unrelated")

			opts.PathGuard.ProtectedPaths = []string{"via"}
			guarded, err := newWorkspace(opts)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := guarded.fsWrite(ctx, []any{"relative", "blocked"}); !errors.Is(err, pathguard.ErrPathGuardDenied) {
				t.Errorf("protected intermediate link: %v", err)
			}
			check(original, "edited")
			check(unrelated, "unrelated")
		})
	}
}

func TestSymlinkTargetSiblingWorkspace(t *testing.T) {
	parent := t.TempDir()
	a, b := filepath.Join(parent, "ws-a"), filepath.Join(parent, "ws-b")
	for _, dir := range []string{filepath.Join(a, "sub"), b, filepath.Join(parent, "outside")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(b, "b.txt"), []byte("from B"), 0600); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{
		"direct":   "../ws-b/b.txt",
		"steps":    "sub/../../ws-b/b.txt",
		"via":      "sub/../sub",
		"nested":   "via/../../ws-b/b.txt",
		"new":      "sub/../../ws-b/new.txt",
		"parent":   "sub/../..",
		"detour":   "sub/../../outside/../ws-b/b.txt",
		"out":      "../outside",
		"indirect": "out/../ws-b/b.txt",
		"after":    "sub/../../ws-b/out",
	} {
		if err := os.Symlink(target, filepath.Join(a, link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../outside", filepath.Join(b, "out")); err != nil {
		t.Fatal(err)
	}
	opts := ApplyOptions{WorkDirs: []string{a, b}, ConfineWorkDir: true}
	w, err := newWorkspace(opts)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"direct", "steps", "nested"} {
		checkSymlinkFile(t, a, name, "from B")
		if got, err := w.fsRead(t.Context(), []any{name}); err != nil || got.(map[string]any)["content"] != "from B" {
			t.Errorf("read %s: %v, %v", name, got, err)
		}
	}
	for _, name := range []string{"parent", "parent/ws-b/b.txt", "detour", "indirect", "after"} {
		if _, err := w.fsRead(t.Context(), []any{name}); !errors.Is(err, pathguard.ErrPathGuardDenied) {
			t.Errorf("read %s: expected confinement denial, got %v", name, err)
		}
	}
	opts.PathGuard.ProtectedPaths = []string{"via"}
	guarded, err := newWorkspace(opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := guarded.fsRead(t.Context(), []any{"nested"}); !errors.Is(err, pathguard.ErrPathGuardDenied) {
		t.Errorf("protected link before sibling transition: %v", err)
	}
	if err := os.Rename(b, filepath.Join(parent, "original-b")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("outside", b); err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.guard.ResolvePath("new", false); !errors.Is(err, pathguard.ErrPathGuardDenied) {
		t.Errorf("sibling root replaced by an outside link: %v", err)
	}
}

func TestUnconfinedPrefixIsNotADirectory(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "plain")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	// Lstat on the second component sees ENOTDIR, not a missing leaf.
	g, err := pathguard.NewPathGuard([]string{dir}, false, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(file, "child")
	if _, _, err := g.ResolvePath(path, false); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("non-directory prefix: got %v, want ENOTDIR", err)
	}
}

func TestSymlinkTargetSearchPermission(t *testing.T) {
	for _, confined := range []bool{false, true} {
		t.Run(fmt.Sprintf("confined=%t", confined), func(t *testing.T) {
			root := t.TempDir()
			locked := filepath.Join(root, "real", "locked")
			if err := os.MkdirAll(locked, 0700); err != nil {
				t.Fatal(err)
			}
			for _, dir := range []string{"src", "real/sub"} {
				if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{"note", "real/note", "real/sub/child", "src/a.txt"} {
				if err := os.WriteFile(filepath.Join(root, name), []byte("original"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for name, target := range map[string]string{
				"via":               "real/locked",
				"src/b.txt":         "../via/../note",
				"src/c.txt":         "../real/locked/leaf",
				"real/locked/d.txt": "../note",
				"parent":            root + "/real/locked/../sub",
			} {
				if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chmod(locked, 0600); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Chmod(locked, 0700); err != nil {
					t.Error(err)
				}
			})
			if _, err := os.Stat(filepath.Join(root, "src/b.txt")); err == nil {
				t.Skip("process can search a directory without execute permission")
			} else if !errors.Is(err, os.ErrPermission) {
				t.Fatal(err)
			}

			opts := ApplyOptions{WorkDir: root, ConfineWorkDir: confined, TrustMode: true}
			w, err := newWorkspace(opts)
			if err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			for _, op := range []struct {
				name string
				call func(context.Context, []any) (any, error)
				args []any
			}{
				{"stat", w.fsStat, []any{"src/b.txt"}},
				{"stat target", w.fsStat, []any{"src/c.txt"}},
				{"stat link", w.fsStat, []any{"real/locked/d.txt"}},
				{"edit", w.fsEdit, []any{"src/b.txt", "original", "edited"}},
				{"write", w.fsWrite, []any{"src/b.txt", "written"}},
				{"remove", w.fsRemove, []any{"parent/child"}},
			} {
				_, err := op.call(ctx, op.args)
				if !errors.Is(err, pathguard.ErrPathInspection) || !errors.Is(err, os.ErrPermission) || strings.Contains(err.Error(), root) {
					t.Errorf("%s: expected a redacted permission error, got %v", op.name, err)
				}
			}
			for _, name := range []string{"note", "real/note", "real/sub/child"} {
				checkSymlinkFile(t, root, name, "original")
			}

			s, closeSession := buildCodingSessionWithOpts(t, opts)
			defer closeSession()
			res := submitFS(t, s, `
				const fs = require("fs");
				const opts = {maxEntries: 1};
				const list = await fs.list("src", opts);
				const glob = await fs.glob("*.txt", {...opts, cwd:"src"});
				// ReadDir has a link name even when Lstat cannot inspect the link itself.
				const locked = await fs.glob("*.txt", {cwd:"real/locked"});
				return list.length === 1 && list[0].name === "a.txt" &&
					glob.length === 1 && glob[0] === "a.txt" && locked.length === 0 &&
					[list, glob, locked].every(page => !page.complete &&
						page.truncated === null && page.nextOffset === null && page.truncatedReason === "ioError");
			`)
			// Identical glob warnings are coalesced within the turn.
			if res.Value != true || len(res.SourceWarnings) != 2 {
				t.Errorf("unverified link changed page boundaries: %+v", res)
			}

			// Both plain names traverse real/locked, directly or through via.
			// Once that directory is protected, neither lookup can add a result.
			opts.PathGuard.ProtectedPaths = []string{"real/locked/"}
			protected, closeProtected := buildCodingSessionWithOpts(t, opts)
			defer closeProtected()
			complete := submitFS(t, protected, `
				const fs = require("fs");
				const opts = {maxEntries: 1};
				const list = await fs.list("src", opts);
				const wildcard = await fs.glob("src/*.txt", opts);
				const exact = await fs.glob("{src/a.txt,src/b.txt,src/c.txt,real/locked/leaf}", opts);
				return [list, wildcard, exact].every(p => p.length === 1 && p.complete &&
					p.truncated === false && p.nextOffset === null) &&
					list[0].name === "a.txt" && wildcard[0] === "src/a.txt" && exact[0] === "src/a.txt";
			`)
			if complete.Value != true || len(complete.SourceWarnings) != 0 {
				t.Errorf("protected target changed completeness: %+v", complete)
			}

			// Search permission suffices; the directory need not be readable.
			if err := os.Chmod(locked, 0100); err != nil {
				t.Fatal(err)
			}
			if _, err := w.fsWrite(ctx, []any{"src/b.txt", "allowed"}); err != nil {
				t.Fatal(err)
			}
			checkSymlinkFile(t, root, "real/note", "allowed")
			checkSymlinkFile(t, root, "note", "original")
		})
	}
}

func checkSymlinkFile(t *testing.T, root, name, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(root, name))
	if err != nil || string(got) != want {
		t.Errorf("read %s = %q, %v, want %q", name, got, err, want)
	}
}

func TestSymlinkTargetDirectorySuffix(t *testing.T) {
	for _, confined := range []bool{false, true} {
		t.Run(fmt.Sprintf("confined=%t", confined), func(t *testing.T) {
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, "real/child"), 0700); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"note", "real/note"} {
				if err := os.WriteFile(filepath.Join(root, name), []byte("original"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			// Neither joining nor cleaning a payload may erase its directory suffix.
			for name, target := range map[string]string{
				"via":     "real/child",
				"slash":   "via/../note/",
				"dot":     root + "/via/../note/.",
				"inner":   "via/../note",
				"outer":   "inner/./",
				"chain":   "slash",
				"plain":   "note/",
				"missing": "via/../new/",
				"nested":  "via/../new/sub/.",
				"valid":   "via/../child/.",
			} {
				if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
					t.Fatal(err)
				}
			}
			w, err := newWorkspace(ApplyOptions{WorkDir: root, ConfineWorkDir: confined})
			if err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			for _, name := range []string{"slash", "dot", "outer", "chain", "plain", "missing", "nested"} {
				want := error(syscall.ENOTDIR)
				if name == "missing" || name == "nested" {
					want = os.ErrNotExist
				}
				if _, err := os.Stat(filepath.Join(root, name)); !errors.Is(err, want) {
					t.Fatalf("native stat %s: %v, want %v", name, err, want)
				}
				if _, err := w.fsEdit(ctx, []any{name, "original", "edited"}); !errors.Is(err, want) {
					t.Errorf("edit %s: %v, want %v", name, err, want)
				}
				if _, err := w.fsWrite(ctx, []any{name, "written"}); !errors.Is(err, want) {
					t.Errorf("write %s: %v, want %v", name, err, want)
				}
				checkSymlinkFile(t, root, "note", "original")
				checkSymlinkFile(t, root, "real/note", "original")
				for _, path := range []string{"new", "real/new"} {
					if _, err := os.Lstat(filepath.Join(root, path)); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("unexpected creation of %s: %v", path, err)
					}
				}
			}
			// The directory constraint applies when following the link. Unlink
			// only the link itself, checking the chain before deleting its inner link.
			for _, name := range []string{"chain", "slash", "dot", "outer", "plain", "missing", "nested"} {
				checkSymlinkUnlink(t, w, ctx, root, name)
			}
			checkSymlinkFile(t, root, "note", "original")
			checkSymlinkFile(t, root, "real/note", "original")
			checkSymlinkFile(t, root, "inner", "original")
			if _, err := w.fsWrite(ctx, []any{"valid/new", "created"}); err != nil {
				t.Fatal(err)
			}
			checkSymlinkFile(t, root, "real/child/new", "created")
		})
	}
}

func TestSymlinkTargetMissingParent(t *testing.T) {
	for _, confined := range []bool{false, true} {
		t.Run(fmt.Sprintf("confined=%t", confined), func(t *testing.T) {
			parent := t.TempDir()
			root := filepath.Join(parent, "ws")
			if err := os.MkdirAll(filepath.Join(root, "sub/real"), 0700); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"ws/sub/real/child", "outside"} {
				if err := os.WriteFile(filepath.Join(parent, name), []byte("original"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for name, target := range map[string]string{
				"broken":         "missing/../real",
				"nested":         "missing/sub/../../real",
				"chained":        "broken",
				"trailing":       "missing/",
				"outside":        "../../outside",
				"escape":         "missing/../../../outside",
				"indirect":       "missing/../outside",
				"file-indirect":  "real/child/../../outside",
				"outside-suffix": "outside/.",
			} {
				if err := os.Symlink(target, filepath.Join(root, "sub", name)); err != nil {
					t.Fatal(err)
				}
			}
			w, err := newWorkspace(ApplyOptions{WorkDir: root, ConfineWorkDir: confined})
			if err != nil {
				t.Fatal(err)
			}
			ctx := pathguard.WithCWD(t.Context(), filepath.Join(root, "sub"))
			missing := map[string]any{"exists": false, "isDir": false, "size": int64(0)}
			for _, name := range []string{"chained", "broken", "nested", "trailing"} {
				child := name + "/child"
				for _, path := range []string{name, child} {
					if _, err := os.Stat(filepath.Join(root, "sub", path)); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("native stat %s: %v", path, err)
					}
					if got, err := w.fsStat(ctx, []any{path}); err != nil || !reflect.DeepEqual(got, missing) {
						t.Errorf("stat %s: got %v, %v", path, got, err)
					}
				}
				// The display path stays relative to the caller even for an absolute input.
				got, err := w.fsRemove(ctx, []any{filepath.Join(root, "sub", child)})
				if err != nil || !reflect.DeepEqual(got, map[string]any{"path": child, "removed": false}) {
					t.Errorf("remove %s: got %v, %v", child, got, err)
				}
				if _, err := w.fsWrite(ctx, []any{child, "wrong"}); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("write %s: %v", child, err)
				}
				checkSymlinkUnlink(t, w, ctx, filepath.Join(root, "sub"), name)
				checkSymlinkFile(t, root, "sub/real/child", "original")
			}
			if _, err := os.Lstat(filepath.Join(root, "sub/missing")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("created missing component: %v", err)
			}
			if confined {
				for _, name := range []string{"outside", "escape", "indirect", "file-indirect", "outside-suffix"} {
					if _, err := w.fsRemove(ctx, []any{name}); !errors.Is(err, pathguard.ErrPathGuardDenied) {
						t.Errorf("expected confinement error removing %s, got %v", name, err)
					}
					if _, err := os.Readlink(filepath.Join(root, "sub", name)); err != nil {
						t.Error(err)
					}
				}
				if _, err := w.fsStat(ctx, []any{"outside"}); !errors.Is(err, pathguard.ErrPathGuardDenied) {
					t.Errorf("stat outside: %v", err)
				}
			}
			checkSymlinkFile(t, parent, "outside", "original")
		})
	}
}

func checkSymlinkUnlink(t *testing.T, w *workspace, ctx context.Context, dir, name string) {
	t.Helper()
	got, err := w.fsRemove(ctx, []any{name})
	if err != nil || !reflect.DeepEqual(got, map[string]any{"path": name, "removed": true}) {
		t.Errorf("unlink %s: got %v, %v", name, got, err)
	}
	if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("link %s still present: %v", name, err)
	}
}
