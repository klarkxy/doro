//go:build !windows

package preset

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
				PathGuard: PathGuardConfig{ProtectedPaths: []string{"*.private"}},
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
			if _, err := os.Lstat(filepath.Join(root, long)); err != nil && !os.IsNotExist(err) {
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
