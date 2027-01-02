//go:build !windows

package hostcap

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/klarkxy/doro/internal/pathguard"
)

func TestGlobFirstLinkLookupTooLong(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux path length limits")
	}
	// ReadDir can name this link, but only the shorter file is addressable
	// by an absolute pathname. Create both relative to a directory handle.
	dir := t.TempDir()
	for len(dir) < 3900 {
		dir = filepath.Join(dir, strings.Repeat("p", 90))
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := root.WriteFile("a.txt", nil, 0600); err != nil {
		t.Fatal(err)
	}
	name := strings.Repeat("z", 220) + ".txt"
	if err := root.Symlink("a.txt", name); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, syscall.ENAMETOOLONG) {
		t.Fatalf("expected a failed link lookup, got %v", err)
	}
	s, closeSession := buildCodingSessionWithOpts(t, ApplyOptions{WorkDir: dir, TrustMode: true})
	defer closeSession()
	res := submitFS(t, s, `
		const page = await require("fs").glob("*.txt", {maxEntries: 1});
		return page.join() === "a.txt" && !page.complete && page.truncated === null &&
			page.nextOffset === null && page.truncatedReason === "ioError";
	`)
	if res.Value != true || len(res.SourceWarnings) != 1 {
		t.Fatalf("unverified next page: %+v", res)
	}
}

func TestUnconfinedNativeLinkAndProtectedGlobPage(t *testing.T) {
	root := t.TempDir()
	// Windows prefixes are literal filename bytes here. Stripping the
	// prefix would resolve the visible link to the protected decoy.
	const native = `\\?\leaf`
	for _, name := range []string{native, "leaf", "z.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("hit"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for name, target := range map[string]string{
		"C:alias.txt": native, "b.txt": "hop.private", "hop.private": strings.Repeat("d", 300),
		"c.txt": `\\?\hidden`, `\\?\hidden`: ".env",
	} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	s, closeSession := buildCodingSessionWithOpts(t, ApplyOptions{
		WorkDir: root, TrustMode: true, PathGuard: pathguard.PathGuardConfig{ProtectedPaths: []string{filepath.Join(root, "leaf"), "*.private"}},
	})
	defer closeSession()
	out := submitFS(t, s, `
		const fs = require("fs");
		const first = await fs.glob("*.txt", {maxEntries:1});
		const last = await fs.glob("*.txt", {maxEntries:1, offset:1});
		return [first.join(), first.nextOffset, last.join(), last.complete].join("|");
	`)
	if out.Value != "C:alias.txt|1|z.txt|true" || len(out.SourceWarnings) != 1 {
		t.Fatalf("unconfined page: %+v", out)
	}
}

func TestTraversalAllowlistedTargetInspectionFailure(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "src"), 0700); err != nil {
		t.Fatal(err)
	}
	// An overlong component fails inspection even when running as root.
	target := strings.Repeat("d", 300) + "/visible"
	if _, err := os.Lstat(filepath.Join(root, target)); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Skip("filesystem permits the long component")
	}
	if err := os.Symlink(target, filepath.Join(root, "hop.private")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../hop.private", filepath.Join(root, "src", "alias")); err != nil {
		t.Fatal(err)
	}
	for _, confined := range []bool{false, true} {
		t.Run(fmt.Sprintf("confined=%t", confined), func(t *testing.T) {
			s, closeSession := buildCodingSessionWithOpts(t, ApplyOptions{
				WorkDir: root, TrustMode: true, ConfineWorkDir: confined,
				PathGuard: pathguard.PathGuardConfig{ProtectedPaths: []string{"*.private"}, AllowedPaths: []string{"visible"}},
			})
			defer closeSession()
			res := submitFS(t, s, `
				const fs = require("fs");
				const list = await fs.list("src");
				const glob = await fs.glob("src/*");
				const grep = await fs.grep("hit", {path:"src"});
				return [list, glob].every(p => !p.length && !p.complete && p.truncated === null &&
					p.nextOffset === null && p.truncatedReason === "ioError") && grep.ioError && !grep.matches.length;
			`)
			if res.Value != true || len(res.SourceWarnings) != 3 {
				t.Fatalf("inspection failure: %+v", res)
			}
		})
	}
}

func TestTraversalLinkCoverageWithParentSteps(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"real/child", "src", "other"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for path, body := range map[string]string{
		"src/a.go": "hit", "real/note": "hit", "note": "unrelated",
		"other/a.go": "hit", "other/c.go": "hit",
	} {
		if err := os.WriteFile(filepath.Join(root, path), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Keep .. in link payloads. The two routes to real/note differ only
	// in the intermediate guard. A literal backslash is a native filename byte.
	for name, target := range map[string]string{
		"via": "real/child", "via.private": "real/child",
		"src/b.go":        "../via.private/../note",
		"src/c.go":        "../absent/../.env",
		"src/d.go":        "../note/../hidden.private",
		"src/d\\alias.go": "../via.private/../note",
		"src/e.go":        "../via/../note",
		"other/b.go":      "../absent/../note",
		"other/b2.go":     "../note/leaf",
	} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	// A component that's too long leaves coverage unknown even for root.
	long := strings.Repeat("d", 300)
	if err := os.Symlink(long, filepath.Join(root, "probe")); err != nil {
		t.Fatal(err)
	}
	for _, confined := range []bool{false, true} {
		t.Run(fmt.Sprintf("confined=%t", confined), func(t *testing.T) {
			s, closeSession := buildCodingSessionWithOpts(t, ApplyOptions{
				WorkDir: root, TrustMode: true, ConfineWorkDir: confined,
				PathGuard: pathguard.PathGuardConfig{ProtectedPaths: []string{"*.private"}},
			})
			defer closeSession()
			res := submitFS(t, s, `
				const fs = require("fs");
				const names = [];
				for (const offset of [0, 1]) {
					const opts = {offset, maxEntries:1};
					const list = await fs.list("src", opts);
					const glob = await fs.glob("*.go", {...opts, cwd:"src"});
					const grep = await fs.grep("hit", {path:"src", mode:"files", maxMatches:1, offset});
					for (const page of [list, glob]) {
						if (page.length !== 1 || page.complete !== (offset === 1) ||
						    page.nextOffset !== (offset ? null : 1)) throw Error("bad page boundary");
					}
					if (grep.ioError || grep.truncated !== (offset === 0)) throw Error("bad grep coverage");
					names.push(list[0].name, glob[0], grep.matches.join());
				}
				return names.join("|");
			`)
			if res.Value != "a.go|a.go|src/a.go|e.go|e.go|src/e.go" || len(res.SourceWarnings) != 3 {
				t.Fatalf("pages: %+v", res)
			}
			for _, w := range res.SourceWarnings {
				if !w.Truncated || w.NextOffset != 1 {
					t.Errorf("continuation: %+v", w)
				}
			}

			// An unprotected broken link still invalidates grep offsets.
			// Enumeration can rule out this unreachable target without reading it.
			unknown := submitFS(t, s, `
				const filtered = await fs.glob("other/*.go");
				if (!filtered.complete || filtered.join() !== "other/a.go,other/c.go") throw Error("glob");
				return (await fs.grep("hit",{path:"other", maxMatches:1})).ioError;
			`)
			if unknown.Value != true || len(unknown.SourceWarnings) != 1 ||
				unknown.SourceWarnings[0].Source != "fs.grep" || unknown.SourceWarnings[0].NextOffset != 0 {
				t.Fatalf("unknown coverage: %+v", unknown)
			}
			if _, err := os.Lstat(filepath.Join(root, long)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				probe := submitFS(t, s, `
					const page = await fs.glob("prob*");
					return !page.length && !page.complete && page.truncated === null && page.nextOffset === null;
				`)
				if probe.Value != true || len(probe.SourceWarnings) != 1 || probe.SourceWarnings[0].Reason != "ioError" {
					t.Fatalf("inconclusive probe: %+v", probe)
				}
			}
		})
	}
}
