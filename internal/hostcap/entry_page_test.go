package hostcap

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/mode"
)

type fakeDirEntry struct {
	name string
	typ  os.FileMode
}

func (e fakeDirEntry) Name() string               { return e.name }
func (e fakeDirEntry) IsDir() bool                { return e.typ.IsDir() }
func (e fakeDirEntry) Type() os.FileMode          { return e.typ }
func (e fakeDirEntry) Info() (os.FileInfo, error) { return nil, os.ErrNotExist }

func submitFS(t *testing.T, s *mode.Session, code string) mode.Result {
	t.Helper()
	res, err := s.Submit(t.Context(), mode.Request{Code: code})
	if err != nil {
		t.Fatalf("submit: %v, %+v", err, res.Error)
	}
	return res
}

func TestListDefaultBoundaryAndContinuation(t *testing.T) {
	root := t.TempDir()
	for n := 1; n <= 2000; n++ {
		if err := os.MkdirAll(filepath.Join(root, "fixture", fmt.Sprintf("%04d", n)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	s, closeSession := buildCodingSession(t, root)
	defer closeSession()
	code := `
        const fs = require("fs");
        const rows = await fs.list("fixture");
        return [Array.isArray(rows),rows.length,rows.map(x=>x.name).sort().pop(),
                "truncated" in rows,rows.truncated,rows.complete,rows.offset,rows.nextOffset,rows.maxEntries]
    `
	exact := submitFS(t, s, code)
	if len(exact.SourceWarnings) != 0 || !reflect.DeepEqual(exact.Value, []any{true, int64(2000), "2000", true, false, true, int64(0), nil, int64(2000)}) {
		t.Fatalf("exact fit: %+v", exact)
	}
	if err := os.Mkdir(filepath.Join(root, "fixture", "2001"), 0700); err != nil {
		t.Fatal(err)
	}
	partial := submitFS(t, s, code)
	if !reflect.DeepEqual(partial.Value, []any{true, int64(2000), "2000", true, true, false, int64(0), int64(2000), int64(2000)}) ||
		len(partial.SourceWarnings) != 1 || partial.Truncated {
		t.Fatalf("partial: %+v", partial)
	}
	warning := partial.SourceWarnings[0]
	if warning.Source != "fs.list" || !warning.Truncated || warning.Reason != "maxEntries" || warning.NextOffset != 2000 || warning.Hint == "" {
		t.Fatalf("warning: %+v", warning)
	}
	last := submitFS(t, s, `
        const tail=await fs.list("fixture",{offset:rows.nextOffset});
        return [rows.truncatedReason,tail.length,tail[0].name,tail[0].isDir,tail.complete,tail.truncated,tail.nextOffset];
    `)
	if len(last.SourceWarnings) != 0 || !reflect.DeepEqual(last.Value, []any{"maxEntries", int64(1), "2001", true, true, false, nil}) {
		t.Fatalf("tail: %+v", last)
	}
}

func TestListFilteredPaginationAndReadonly(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{".hidden/child", "a/b", "a/.x", "node_modules/m", ".git/objects"} {
		if err := os.MkdirAll(filepath.Join(root, rel), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	s, _, closeSession := buildReadOnlySessionWithOpts(t, ApplyOptions{WorkDir: root, ConfineWorkDir: true})
	defer closeSession()
	complete := submitFS(t, s, `
        const shallow=await fs.list(".",{maxEntries:1});
        const all=await fs.list(".",{maxEntries:2,recursive:true});
        const hidden=await fs.list(".",{recursive:true,includeHidden:true,maxEntries:5});
        const empty=await fs.list(".",{recursive:true,offset:100});
        if ([shallow,all,hidden,empty].some(r=>!r.complete || r.truncated!==false || r.nextOffset!==null)) throw Error("false positive");
        return [shallow.length,all.map(x=>x.path),hidden.map(x=>x.path),empty]
    `)
	if len(complete.SourceWarnings) != 0 || !reflect.DeepEqual(complete.Value, []any{int64(1), []any{"a", "a/b"}, []any{".hidden", ".hidden/child", "a", "a/.x", "a/b"}, []any{}}) {
		t.Fatalf("filtered: %+v", complete)
	}
	paged := submitFS(t, s, `
        const opts={recursive:true,includeHidden:true,maxEntries:2};
        const paths=[];
        do {
            const rows=await fs.list(".",opts);
            paths.push(...rows.map(x=>x.path));
            opts.offset=rows.nextOffset;
        } while (opts.offset!==null && paths.length<10);
        return paths
    `)
	if !reflect.DeepEqual(paged.Value, complete.Value.([]any)[2]) || len(paged.SourceWarnings) != 2 {
		t.Fatalf("paged: %+v", paged)
	}
}

func TestEntryPageHardLimitAndUnverifiedLookahead(t *testing.T) {
	page, err := newEntryPage(map[string]any{"maxEntries": int64(hardListMaxEntries + 1)})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < hardListMaxEntries; i++ {
		if !page.take() {
			t.Fatalf("unexpected cutoff at %d", i)
		}
		page.items = append(page.items, i)
	}
	if page.limit != hardListMaxEntries || page.result("fs.list").SourceWarning != nil {
		t.Fatal("incorrect hard limit or exact fit")
	}
	if page.take() || page.result("fs.list").SourceWarning.NextOffset != hardListMaxEntries {
		t.Fatal("missing continuation at hard limit")
	}

	page, err = newEntryPage(map[string]any{"maxEntries": int64(1)})
	if err != nil {
		t.Fatal(err)
	}
	page.items = append(page.items, "first")
	for range hardListMaxEntries {
		if !page.canProbe() {
			t.Fatal("probe stopped early")
		}
	}
	if page.canProbe() {
		t.Fatal("unbounded probe")
	}
	res := page.result("fs.list")
	if res.ArrayProperties["truncated"] != nil || res.ArrayProperties["complete"] != false || res.ArrayProperties["nextOffset"] != nil ||
		res.SourceWarning == nil || res.SourceWarning.Truncated || res.SourceWarning.Reason != "lookaheadLimit" {
		t.Fatalf("unknown: %+v", res)
	}
}

func TestEnumerationBrokenLinkCoverage(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"a.txt", "c.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for name, target := range map[string]string{"b.txt": "a.txt/.env", "d.txt": "missing/../.env"} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}
	s, closeSession := buildConfinedCodingSession(t, root)
	defer closeSession()
	res := submitFS(t, s, `
		const fs = require("fs");
		const broken = await fs.glob("{b.txt,d.txt}");
		if (broken.length || !broken.complete) throw Error("broken static target");
		const pages = [];
		for (const query of [opts => fs.list(".", opts), opts => fs.glob("*.txt", opts)]) {
			const first = await query({maxEntries: 1});
			const last = await query({maxEntries: 1, offset: first.nextOffset});
			pages.push([first[0].name ?? first[0], first.truncatedReason, first.nextOffset,
			            last[0].name ?? last[0], last.complete, last.truncated, last.nextOffset]);
		}
		return pages;
	`)
	want := []any{"a.txt", "maxEntries", int64(1), "c.txt", true, false, nil}
	if !reflect.DeepEqual(res.Value, []any{want, want}) || len(res.SourceWarnings) != 2 {
		t.Fatalf("broken links changed pagination: %+v", res)
	}
}

func TestEnumerationNativeLinkName(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("backslash is a path separator")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	const name = "b\\alias.txt"
	if err := os.Symlink("a.txt", filepath.Join(root, name)); err != nil {
		t.Fatal(err)
	}
	for _, confined := range []bool{false, true} {
		s, closeSession := buildCodingSessionWithOpts(t, ApplyOptions{WorkDir: root, TrustMode: true, ConfineWorkDir: confined})
		res := submitFS(t, s, `
			const fs = require("fs"), opts = {maxEntries: 1};
			const names = [];
			for (const query of [o => fs.list(".", o), o => fs.glob("*.txt", o)]) {
				const first = await query(opts);
				const last = await query({...opts, offset: first.nextOffset});
				names.push(first.nextOffset, last[0]?.name ?? last[0], last.complete);
			}
			return names;
		`)
		closeSession()
		if !reflect.DeepEqual(res.Value, []any{int64(1), name, true, int64(1), name, true}) || len(res.SourceWarnings) != 2 {
			t.Fatalf("confined=%t: %+v", confined, res)
		}
	}
}

func TestEnumerationProbeFailureDoesNotClaimCompleteness(t *testing.T) {
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	w, err := newWorkspace(ApplyOptions{WorkDir: root, ConfineWorkDir: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "child"), 0700); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	p := &entryPage{limit: 1, items: []any{"one"}, probes: hardListMaxEntries}
	if p.allowed(w, filepath.Join(filepath.Dir(root), "other"), entries[0]) || p.unknown != "" {
		t.Fatal("excluded path changed coverage")
	}
	// A NUL path makes Lstat fail on all supported OSes when probing a link entry.
	linkEntry := fakeDirEntry{name: "bad\x00name", typ: os.ModeSymlink}
	if p.allowed(w, filepath.Join(root, "bad\x00name"), linkEntry) || p.unknown != "ioError" {
		t.Fatalf("probe: %+v", p)
	}
	if p.canProbe() || p.result("fs.list").SourceWarning.Reason != "ioError" {
		t.Fatal("lookahead overwrote IO failure")
	}
}

func TestEnumerationOptionsAndCancellation(t *testing.T) {
	w, err := newWorkspace(ApplyOptions{WorkDir: t.TempDir(), ConfineWorkDir: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, opts := range []map[string]any{{"offset": int64(-1)}, {"offset": 1.5}, {"offset": "1"}, {"maxEntries": int64(0)}} {
		if _, err := w.fsList(t.Context(), []any{".", opts}); !errors.Is(err, mode.ErrInvalidArgument) {
			t.Errorf("%v: %v", opts, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := w.fsList(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := w.fsList(t.Context(), []any{"..", map[string]any{"offset": int64(1)}}); !errors.Is(err, pathguard.ErrPathGuardDenied) {
		t.Fatal(err)
	}
}
