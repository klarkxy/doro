package hostcap

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/klarkxy/doro/mode"
)

func TestReadAndGrepReceiptsSurviveAggregation(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "doc"), []byte("hit\nhit\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s, cleanup := buildCodingSession(t, root)
	defer cleanup()
	complete := submitFS(t, s, `
        const fs=require("fs");
        const exact=await fs.read("doc",{maxBytes:8});
        const range=await fs.read("doc",{endLine:1,maxBytes:4});
        const hits=await fs.grep("hit",{maxMatches:2});
        return [exact.truncated,range.content,range.truncated,hits.matches.length,hits.truncated];
    `)
	if len(complete.SourceWarnings) != 0 || !reflect.DeepEqual(complete.Value, []any{false, "hit\n", false, int64(2), false}) {
		t.Fatalf("exact fit: %+v", complete)
	}
	partial := submitFS(t, s, `
        const [doc,hits] = await Promise.all([
            fs.read("doc",{maxBytes:7}),fs.grep("hit",{maxMatches:1})
        ]);
        return doc.content.length+hits.matches.length;
    `)
	if partial.Truncated || partial.Value != int64(8) || len(partial.SourceWarnings) != 2 {
		t.Fatalf("aggregate: %+v", partial)
	}
	for _, w := range partial.SourceWarnings {
		if !w.Truncated || w.Hint == "" {
			t.Fatal(w)
		}
		switch w.Source {
		case "fs.read":
			if w.Reason != "readLimit" || w.NextOffset != 0 || !strings.Contains(w.Hint, "startLine") {
				t.Fatal(w)
			}
		case "fs.grep":
			if w.Reason != "maxMatches" || w.NextOffset != 1 || !strings.Contains(w.Hint, "offset") {
				t.Fatal(w)
			}
		default:
			t.Fatal(w)
		}
	}
	tail := submitFS(t, s, `
        const last=await fs.grep("hit",{maxMatches:1,offset:hits.offset+hits.matches.length});
        const line=await fs.read("doc",{startLine:2,maxBytes:4});
        return [last.matches[0].line,last.truncated,line.content];
    `)
	if len(tail.SourceWarnings) != 0 || !reflect.DeepEqual(tail.Value, []any{int64(2), false, "hit\n"}) {
		t.Fatalf("tail: %+v", tail)
	}
	cut := submitFS(t, s, `return (await fs.read("doc",{startLine:2,maxBytes:3})).bytes`)
	if cut.Value != int64(3) || len(cut.SourceWarnings) != 1 || cut.SourceWarnings[0].Source != "fs.read" {
		t.Fatalf("line cut: %+v", cut)
	}
}

func TestGrepUnverifiedCoverageAndClippedText(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"a", "b", "large"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("hit"+strings.Repeat("z", maxGrepLineChars)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Truncate(filepath.Join(root, "large"), maxGrepFileBytes+1); err != nil {
		t.Fatal(err)
	}
	s, _, cleanup := buildReadOnlySessionWithOpts(t, ApplyOptions{WorkDir: root})
	defer cleanup()
	check := func(code, reason string, known bool) {
		t.Helper()
		res := submitFS(t, s, code)
		if res.Truncated || len(res.SourceWarnings) != 1 {
			t.Fatalf("result: %+v", res)
		}
		w := res.SourceWarnings[0]
		if w.Source != "fs.grep" || w.Reason != reason || w.Truncated != known || w.NextOffset != 0 || w.Hint == "" {
			t.Fatal(w)
		}
	}
	check(`return (await fs.grep("hit",{path:"large"})).matches.length`, "maxFileBytes", false)
	check(`const long=await fs.grep("hit",{path:"a"});
        if(long.truncated || !long.textTruncated) throw Error("line preview alone should not request another page");
        return long.matches.length`, "maxLineBytes", true)
	uncut := submitFS(t, s, `return (await fs.grep("hit",{path:"a",mode:"count"})).matches[0].count`)
	if uncut.Value != int64(1) || len(uncut.SourceWarnings) > 0 {
		t.Fatal(uncut)
	}
	savedFiles, savedOutput := grepMaxScannedFiles, grepMaxOutputBytes
	t.Cleanup(func() { grepMaxScannedFiles, grepMaxOutputBytes = savedFiles, savedOutput })
	grepMaxScannedFiles = 1
	check(`return (await fs.grep("missing")).matches.length`, "maxFiles", false)
	grepMaxOutputBytes = 100
	check(`return (await fs.grep("hit",{path:"a",context:1})).matches.length`, "maxOutput", true)
}

func TestGrepPartialHunkRetry(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "hits"), []byte(strings.Repeat("hit\n", 8)), 0600); err != nil {
		t.Fatal(err)
	}
	oldHunk, oldLines := grepMaxHunkLines, grepMaxContextLines
	t.Cleanup(func() { grepMaxHunkLines, grepMaxContextLines = oldHunk, oldLines })
	grepMaxHunkLines, grepMaxContextLines = 2, 3
	s, cleanup := buildCodingSession(t, root)
	defer cleanup()

	// Offset 1 skips [1,2]. The output cap then cuts [5,6] in half.
	partial := submitFS(t, s, `
        const fs=require("fs"), opts={context:1,offset:1};
        const cut=await fs.grep("hit",opts);
        return cut.matches.flatMap(h=>h.matchLines);
    `)
	if !reflect.DeepEqual(partial.Value, []any{int64(3), int64(4), int64(5)}) || len(partial.SourceWarnings) != 1 {
		t.Fatalf("partial hunk: %+v", partial)
	}
	w := partial.SourceWarnings[0]
	if !w.Truncated || w.Reason != "maxOutput" || w.NextOffset != 0 {
		t.Fatalf("unsafe continuation: %+v", w)
	}
	for _, part := range []string{"Discard this page", "same offset (1)", "smaller maxMatches", "unchanged context", "restart at offset 0", "replace earlier pages"} {
		if !strings.Contains(w.Hint, part) {
			t.Errorf("missing %q in %q", part, w.Hint)
		}
	}

	retried := submitFS(t, s, `
        const recovered=[];
        for (let offset=opts.offset;offset<4;offset++) {
            const page=await fs.grep("hit",{...opts,offset,maxMatches:1});
            recovered.push(...page.matches[0].matchLines);
        }
        const fresh=await fs.grep("hit",{context:0,offset:0});
        return [recovered.join(),fresh.matches.map(m=>m.line).join()];
    `)
	if !reflect.DeepEqual(retried.Value, []any{"3,4,5,6,7,8", "1,2,3,4,5,6,7,8"}) {
		t.Fatalf("retry lost matches: %+v", retried)
	}
}

func TestGrepClipOnlyEmittedLines(t *testing.T) {
	root := t.TempDir()
	long := "hit" + strings.Repeat("z", maxGrepLineChars)
	if err := os.WriteFile(filepath.Join(root, "hits"), []byte("hit\n"+long+"\nhit\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s, cleanup := buildCodingSession(t, root)
	defer cleanup()
	for _, offset := range []int{0, 1} {
		res := submitFS(t, s, fmt.Sprintf(`
            const page=await require("fs").grep("hit",{offset:%d,maxMatches:1});
            return !!page.textTruncated;
        `, offset))
		if res.Value != (offset == 1) || len(res.SourceWarnings) != 1 {
			t.Fatalf("clipping at %d: %+v", offset, res)
		}
		w := res.SourceWarnings[0]
		if w.Reason != "maxMatches" || w.NextOffset != offset+1 || strings.Contains(w.Hint, "fs.read") != (offset == 1) {
			t.Fatalf("combined limits: %+v", w)
		}
	}

	oldOutput := grepMaxOutputBytes
	t.Cleanup(func() { grepMaxOutputBytes = oldOutput })
	grepMaxOutputBytes = 100
	plain := submitFS(t, s, `return (await require("fs").grep("hit")).matches.length`)
	if plain.Value != int64(1) || len(plain.SourceWarnings) != 1 || plain.SourceWarnings[0].Reason != "maxOutput" ||
		plain.SourceWarnings[0].NextOffset != 1 || strings.Contains(plain.SourceWarnings[0].Hint, "clipped") {
		t.Fatalf("whole-item continuation: %+v", plain)
	}
}

func TestGrepReaderFailureIsNotVerifiedEmpty(t *testing.T) {
	page := testGrepPage("content", 0)
	broken := iotest.ErrReader(errors.New("unreadable"))
	if err := page.scanReader(t.Context(), &grepBuffers{}, broken, 1, "fixture"); err != nil {
		t.Fatal(err)
	}
	res := page.buildResult().(mode.HostResult)
	if res.SourceWarning == nil || res.SourceWarning.Truncated || res.SourceWarning.Reason != "ioError" {
		t.Fatalf("unverified: %+v", res)
	}
}
