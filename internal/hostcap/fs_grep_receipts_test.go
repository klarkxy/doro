package hostcap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/mode"
)

func TestGrepGrowthRollsBackOneFile(t *testing.T) {
	// The file grows after Stat. An early page boundary must not commit
	// matches from an oversized file or consume the next file's offset.
	prefix := "hit one\nhit two\nhit three\n"
	padding := strings.Repeat("x", 4095) + "\n"
	var blocks []io.Reader
	for n := maxGrepFileBytes + 1 - len(prefix); n > 0; n -= len(padding) {
		blocks = append(blocks, strings.NewReader(padding[:min(n, len(padding))]))
	}
	r := io.MultiReader(strings.NewReader(prefix), io.MultiReader(blocks...), strings.NewReader("hit later\n"))
	p := testGrepPage("content", 0)
	p.offset, p.maxMatches = 1, 1
	var buffers grepBuffers
	if err := p.scanReader(t.Context(), &buffers, r, 1, "growing"); err != nil {
		t.Fatal(err)
	}
	if !p.oversized || p.ioError || p.truncated || p.seenItems != 0 || len(p.matches) != 0 || p.emittedBytes != 0 {
		t.Fatalf("inconsistent scan: %+v", p)
	}
	if err := p.scanReader(t.Context(), &buffers, strings.NewReader("hit\nhit\n"), 8, "stable"); err != nil {
		t.Fatal(err)
	}
	res := p.buildResult().(mode.HostResult)
	if res.SourceWarning.Reason != "maxFileBytes" || len(p.matches) != 1 || p.matches[0].(map[string]any)["line"] != int64(2) {
		t.Fatalf("page after rollback: %+v, %+v", p, res.SourceWarning)
	}
}

func TestGrepExcludedLinksDoNotInvalidateSearch(t *testing.T) {
	root := t.TempDir()
	for file, data := range map[string]string{".gitignore": "ignored.go\n", "wanted.go": "hit\n"} {
		if err := os.WriteFile(filepath.Join(root, file), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, link := range []string{"ignored.go", "excluded.txt"} {
		if err := os.Symlink("missing", filepath.Join(root, link)); err != nil {
			t.Skipf("cannot create symbolic link: %v", err)
		}
	}
	if err := os.Symlink(".env", filepath.Join(root, "protected.go")); err != nil {
		t.Fatal(err)
	}
	s, cleanup := buildCodingSession(t, root)
	defer cleanup()
	complete := submitFS(t, s, `return (await require("fs").grep("hit",{glob:"*.go"})).matches.length`)
	if len(complete.SourceWarnings) != 0 || complete.Value != int64(1) {
		t.Fatalf("excluded links interfered: %+v", complete)
	}
	unverified := submitFS(t, s, `return (await require("fs").grep("hit",{glob:"*.go",noIgnore:true})).matches.length`)
	if len(unverified.SourceWarnings) != 1 || unverified.SourceWarnings[0].Reason != "ioError" {
		t.Fatalf("eligible link not reported: %+v", unverified)
	}
}

func TestGrepFilesChecksSizeAfterEarlyHit(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "growth")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString("hit\n" + strings.Repeat("x", 8192)); err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxGrepFileBytes + 1); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	p := testGrepPage("files", 0)
	if err := p.scanReader(t.Context(), &grepBuffers{}, f, 1, "growing"); err != nil || !p.oversized || len(p.matches) != 0 || p.seenItems != 0 {
		t.Fatalf("early hit: %+v, %v", p, err)
	}
}

func TestGrepOnlyProbesEligibleDirectories(t *testing.T) {
	for _, tc := range []struct {
		pattern, dir string
		want         bool
	}{
		{"src/sub/*.go", `src\sub`, true}, {"*.go", "other/deep", true}, {"/only.go", "other", false},
		{"src/*.go", "src", true}, {"src/*.go", "src/sub", false},
		{"src/*.go", "src/pkg.go", !os.IsPathSeparator('\\')}, {"src/*.go", "src/pkg.go/sub", false},
		{"src/**/x", "src/sub", true}, {"src/**/x", "other", false},
		{"{src,app}/*.go", "app", true}, {"docs/", "docs/sub", true},
	} {
		m, err := compileGrepGlob(tc.pattern)
		if err != nil || m == nil || m.mayDescend(tc.dir) != tc.want {
			t.Fatalf("%s %s: %v", tc.pattern, tc.dir, err)
		}
	}
}

func TestGrepKnownTextLossSurvivesAnUnverifiedFile(t *testing.T) {
	p := testGrepPage("content", 0)
	p.oversized, p.textClipped = true, true
	w := p.buildResult().(mode.HostResult).SourceWarning
	if !w.Truncated || w.Reason != "maxFileBytes" || !strings.Contains(w.Hint, "clipped") {
		t.Fatalf("combined limits: %+v", w)
	}
}

func TestGrepAccessChangeInvalidatesOffsets(t *testing.T) {
	for _, reason := range []string{"maxMatches", "maxOutput"} {
		page := testGrepPage("content", 1)
		page.offset, page.truncated, page.truncatedReason, page.ioError = 7, true, reason, true
		res := page.buildResult().(mode.HostResult)
		w := res.SourceWarning
		if !w.Truncated || w.NextOffset != 0 || !strings.Contains(w.Hint, "restart at offset 0") ||
			strings.Contains(w.Hint, "same offset") || res.Value.(map[string]any)["ioError"] != true {
			t.Fatalf("unsafe offset for %s: %+v", reason, w)
		}
	}
}

type grepStatReader struct {
	io.Reader
	stat func() (os.FileInfo, error)
}

func (r grepStatReader) Stat() (os.FileInfo, error) { return r.stat() }

func TestGrepFilesCancelDuringFinalStat(t *testing.T) {
	info, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, statErr := range []error{nil, os.ErrPermission} {
		ctx, cancel := context.WithCancel(t.Context())
		r := grepStatReader{strings.NewReader("hit\n"), func() (os.FileInfo, error) {
			cancel()
			return info, statErr
		}}
		p := testGrepPage("files", 0)
		err := p.scanReader(ctx, &grepBuffers{}, r, 4, "found")
		cancel()
		if !errors.Is(err, context.Canceled) || p.ioError || p.oversized {
			t.Errorf("stat error=%v: scan error=%v, page=%+v", statErr, err, p)
		}
	}
}

func TestGrepBackslashOnlyFilename(t *testing.T) {
	if os.IsPathSeparator('\\') {
		t.Skip("backslash is a path separator")
	}
	root := t.TempDir()
	for _, dir := range []string{"src/pkg", "src/pkg/\\\\", "src\\pkg"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, dir, "\\"), []byte("hit\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	s, cleanup := buildConfinedCodingSession(t, root)
	defer cleanup()
	for _, pattern := range []string{"src/pkg", "/src/p?g", "{other,src}/*"} {
		m, err := compileGrepGlob(pattern)
		if err != nil || !m.Match("src/pkg/\\") {
			t.Fatalf("baseline matcher rejected %q: %v", pattern, err)
		}
		out := submitFS(t, s, fmt.Sprintf(`return (await require("fs").grep("hit",{mode:"files",glob:%q})).matches.sort().join("|")`, pattern))
		if len(out.SourceWarnings) != 0 || out.Value != `src/pkg/\|src/pkg/\\/\|src\pkg/\` {
			t.Errorf("pattern %q: %+v", pattern, out)
		}
	}
}

func TestGrepConfinedBrokenLinkCoverage(t *testing.T) {
	root := t.TempDir()
	for _, file := range []string{"blocker", "visible.go"} {
		if err := os.WriteFile(filepath.Join(root, file), []byte("hit\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// The last lookup fails with ENOTDIR on Unix. Only the second link
	// reveals which destinations are already excluded by policy.
	for _, link := range [][2]string{
		{"blocker/.env", "hidden"}, {"hidden", "alias.go"},
		{"blocker/fixture.private", "custom"}, {"custom", "custom.go"},
		{"blocker/plain", ".env"}, {".env", "middle"}, {"middle", "middle.go"},
		{"blocker/plain", "plain"}, {"plain", "unknown.txt"},
	} {
		if err := os.Symlink(filepath.FromSlash(link[0]), filepath.Join(root, link[1])); err != nil {
			t.Skipf("symlink creation: %v", err)
		}
	}
	s, cleanup := buildCodingSessionWithOpts(t, ApplyOptions{
		WorkDir: root, TrustMode: true, ConfineWorkDir: true,
		PathGuard: pathguard.PathGuardConfig{ProtectedPaths: []string{"*.private"}},
	})
	defer cleanup()
	complete := submitFS(t, s, `
		const fs = require("fs");
		const page = await fs.grep("hit", {mode:"files", glob:"*.go", noIgnore:true});
		if (page.ioError || page.truncated) throw Error("unexpected coverage loss");
		return page.matches.join();
	`)
	if len(complete.SourceWarnings) != 0 || complete.Value != "visible.go" {
		t.Fatalf("protected links: %+v", complete)
	}
	unknown := submitFS(t, s, `return (await fs.grep("hit", {glob:"*.txt"})).ioError`)
	if unknown.Value != true || len(unknown.SourceWarnings) != 1 || unknown.SourceWarnings[0].Reason != "ioError" || unknown.SourceWarnings[0].Truncated {
		t.Fatalf("unknown link: %+v", unknown)
	}
}

func TestConfinedLinkInspectionFailureWithAllowlist(t *testing.T) {
	// An overlong component gives a deterministic inspection error on
	// Unix, including when tests run as root. Do not rely on chmod.
	root := t.TempDir()
	target := filepath.Join(strings.Repeat("d", 300), "value.private")
	if _, err := os.Lstat(filepath.Join(root, target)); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Skip("filesystem permits the long component")
	}
	if err := os.Symlink(target, filepath.Join(root, "second")); err != nil {
		t.Skipf("symlink creation: %v", err)
	}
	if err := os.Symlink("second", filepath.Join(root, "first")); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, allowed := range []bool{false, true} {
		cfg := pathguard.PathGuardConfig{ProtectedPaths: []string{"*.private"}}
		if allowed {
			cfg.AllowedPaths = []string{"value.private"}
		}
		g, err := pathguard.NewPathGuard([]string{root}, true, cfg)
		if err != nil {
			t.Fatal(err)
		}
		name := filepath.Join(g.PrimaryRoot(), entries[0].Name())
		// An allowlist can change the coverage verdict, never make a
		// failed lookup readable. Direct access still reports the error.
		ok, err := g.CheckEntry(name, entries[0])
		if ok || (err != nil) != allowed {
			t.Fatalf("allowlisted=%t: readable=%t err=%v", allowed, ok, err)
		}
		if _, _, err := g.ResolvePath("first", false); !errors.Is(err, pathguard.ErrPathInspection) {
			t.Fatalf("direct access: %v", err)
		}
	}
}
