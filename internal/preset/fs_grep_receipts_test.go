package preset

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
