package hostcap

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/mode"
)

func TestGlobPageAfterExpansionFilteringAndDedup(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"a.txt", "b.txt", "c.txt", ".hidden.txt", "sub/d.txt", ".env", "node_modules/e.txt", ".git/f.txt"} {
		path := filepath.Join(root, "fixture", name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	s, cleanup := buildConfinedCodingSession(t, root)
	defer cleanup()
	res := submitFS(t, s, `
        const fs=require("fs"), glob=fs.glob;
        const opts={cwd:"fixture",maxEntries:3};
        const exact=await fs.glob("{*.txt,a.txt,*.txt,.env}",opts);
        if (!Array.isArray(exact) || !exact.complete || exact.truncated!==false ||
             exact.nextOffset!==null || Object.keys(exact).length!==3) throw Error("not exact");
        const hidden=await glob("**/*.txt",{...opts,maxEntries:5,includeHidden:true});
        const none=await glob("absent*");
        return [exact,hidden,none,hidden.complete,none.truncated];
    `)
	if len(res.SourceWarnings) != 0 || !reflect.DeepEqual(res.Value, []any{
		[]any{"a.txt", "b.txt", "c.txt"}, []any{".hidden.txt", "a.txt", "b.txt", "c.txt", "sub/d.txt"}, []any{}, true, false,
	}) {
		t.Fatalf("exact/empty: %+v", res)
	}

	// Finding the fourth unique result requires reading past three duplicates
	// in the final expansion. A per-pattern limit would lose sub/d.txt.
	partial := submitFS(t, s, `
        const pattern="{*.txt,a.txt,**/*.txt}";
        const first=await glob(pattern,opts);
        if (!first.truncated || first.complete || first.truncatedReason!=="maxEntries") throw Error("missing marker");
        return first.length;
    `)
	if partial.Value != int64(3) || partial.Truncated || len(partial.SourceWarnings) != 1 ||
		partial.SourceWarnings[0].Source != "fs.glob" || partial.SourceWarnings[0].NextOffset != 3 {
		t.Fatalf("partial: %+v", partial)
	}
	tail := submitFS(t, s, `
        const last=await fs.glob(pattern,{...opts,offset:first.nextOffset});
        return [[...first,...last],last.offset,last.complete,last.nextOffset];
    `)
	if len(tail.SourceWarnings) != 0 || !reflect.DeepEqual(tail.Value, []any{[]any{"a.txt", "b.txt", "c.txt", "sub/d.txt"}, int64(3), true, nil}) {
		t.Fatalf("tail: %+v", tail)
	}

	// The first expansion finds c before the wildcard supplies a and b.
	// Sorting the first page must not move b across the offset boundary.
	ordered := submitFS(t, s, `
        const order="{c.txt,*.txt}";
        const page=await glob(order,{...opts,maxEntries:2});
        const rest=await glob(order,{...opts,maxEntries:2,offset:page.nextOffset});
        return [page,rest,rest.complete];
    `)
	if !reflect.DeepEqual(ordered.Value, []any{[]any{"a.txt", "c.txt"}, []any{"b.txt"}, true}) {
		t.Fatalf("discovery order: %+v", ordered)
	}
}

func TestGlobExpansionCoverageAndDedupBudget(t *testing.T) {
	s, _, cleanup := buildReadOnlySessionWithOpts(t, ApplyOptions{WorkDir: t.TempDir()})
	defer cleanup()
	exact := submitFS(t, s, `
        const pattern=n=>"{"+Array(n).fill("missing*").join(",")+"}";
        const rows=await glob(pattern(64));
        return [rows,rows.complete,rows.truncated];
    `)
	if len(exact.SourceWarnings) != 0 || !reflect.DeepEqual(exact.Value, []any{[]any{}, true, false}) {
		t.Fatalf("exact: %+v", exact)
	}
	unknown := submitFS(t, s, `
        const rows=await fs.glob(pattern(65));
        return [rows,rows.complete,rows.truncated,rows.truncatedReason,rows.nextOffset];
    `)
	if !reflect.DeepEqual(unknown.Value, []any{[]any{}, false, nil, "maxPatterns", nil}) || len(unknown.SourceWarnings) != 1 ||
		unknown.SourceWarnings[0].Truncated || unknown.SourceWarnings[0].Reason != "maxPatterns" || unknown.SourceWarnings[0].Hint == "" {
		t.Fatalf("unknown: %+v", unknown)
	}

	for _, offset := range []int{hardListMaxEntries, hardListMaxEntries + 1} {
		entries, err := newEntryPage(map[string]any{"offset": int64(offset)})
		if err != nil {
			t.Fatal(err)
		}
		p := globPage{entryPage: entries, seen: make(map[string]bool)}
		for n := 0; n <= hardListMaxEntries; n++ {
			p.add(fmt.Sprint(n))
		}
		res := p.result("fs.glob")
		w := res.SourceWarning
		known := offset == hardListMaxEntries
		if len(p.seen) != hardListMaxEntries || !p.stopped() || w == nil || w.Reason != "dedupLimit" ||
			w.Truncated != known || w.NextOffset != 0 || (!known && res.ArrayProperties["truncated"] != nil) {
			t.Fatalf("unbounded or misleading multi-pattern page at offset %d: %+v", offset, w)
		}
	}
}

func TestGlobBudgetAfterReadError(t *testing.T) {
	for limit, recovery := range map[string]string{
		"lookaheadLimit": "Narrow the search",
		"dedupLimit":     "Page each brace",
		"maxPatterns":    "Split the glob",
	} {
		page := globPage{entryPage: &entryPage{
			limit: 1, items: []any{"first"}, probes: hardListMaxEntries, unknown: "ioError",
		}}
		if limit == "lookaheadLimit" {
			if page.canProbe() {
				t.Fatal("expected the probe budget to be exhausted")
			}
		} else {
			page.exhausted = limit
		}
		res := page.result("fs.glob")
		w := res.SourceWarning
		if !page.stopped() || w == nil || w.Reason != "ioError" || w.NextOffset != 0 ||
			!strings.Contains(w.Hint, "Check access") || !strings.Contains(w.Hint, recovery) ||
			res.ArrayProperties["truncated"] != nil || res.ArrayProperties["nextOffset"] != nil {
			t.Fatalf("%s after read error: stopped=%v warning=%+v", limit, page.stopped(), w)
		}
	}
}

func TestGlobPrefixAfterFullPage(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	w, err := newWorkspace(ApplyOptions{WorkDir: root, ConfineWorkDir: true})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := w.fsGlob(t.Context(), []any{"{a.txt,a.txt/sub/*,b.txt}", map[string]any{"maxEntries": int64(1)}})
	if err != nil {
		t.Fatal(err)
	}
	res := raw.(mode.HostResult)
	if res.SourceWarning == nil || res.SourceWarning.NextOffset != 1 {
		t.Fatalf("lost remaining directory: %+v", res)
	}
}

func TestGlobBrokenProtectedLinkIsNotAnotherPage(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".env", filepath.Join(root, "z.txt")); err != nil {
		t.Skipf("symlink creation: %v", err)
	}
	w, err := newWorkspace(ApplyOptions{WorkDir: root, ConfineWorkDir: true})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := w.fsGlob(t.Context(), []any{"*.txt", map[string]any{"maxEntries": int64(1)}})
	if err != nil {
		t.Fatal(err)
	}
	res := raw.(mode.HostResult)
	if res.SourceWarning != nil || res.ArrayProperties["complete"] != true {
		t.Fatalf("excluded link affected coverage: %+v", res)
	}
}

func TestGlobIntermediateProtectedLink(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "visible"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, link := range [][2]string{{"visible", ".env"}, {".env", "alias"}, {"alias", "last.txt"}} {
		if err := os.Symlink(link[0], filepath.Join(root, link[1])); err != nil {
			t.Skipf("links unavailable: %v", err)
		}
	}
	w, err := newWorkspace(ApplyOptions{WorkDir: root, ConfineWorkDir: true})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := w.fsGlob(t.Context(), []any{"*.txt"})
	if err != nil {
		t.Fatal(err)
	}
	res := raw.(mode.HostResult)
	if len(res.Value.([]any)) != 0 || res.SourceWarning != nil {
		t.Fatalf("intermediate rule: %+v", res)
	}
}

func TestGlobContinuationAtOffsetLimit(t *testing.T) {
	const last = int(min(int64(math.MaxInt), mode.MaxSafeInteger))
	for _, offset := range []int{last - 2, last - 1} {
		entries, err := newEntryPage(map[string]any{"offset": int64(offset), "maxEntries": int64(2)})
		if err != nil {
			t.Fatal(err)
		}
		// Resume just before a deep offset without constructing billions of files.
		page := globPage{entryPage: entries}
		page.skipped = offset - 1
		page.add("skip")
		page.add("a")
		page.add("b")
		if res := page.result("fs.glob"); res.SourceWarning != nil || res.ArrayProperties["complete"] != true {
			t.Fatalf("exact fit at %d: %+v", offset, res)
		}
		page.add("c")
		res := page.result("fs.glob")
		w, props := res.SourceWarning, res.ArrayProperties
		if w == nil || !w.Truncated || props["truncated"] != true || props["complete"] != false ||
			!reflect.DeepEqual(res.Value, []any{"a", "b"}) {
			t.Fatalf("omitted third item at %d: %+v", offset, res)
		}
		if offset == last-2 {
			if w.Reason != "maxEntries" || w.NextOffset != last || props["nextOffset"] != last {
				t.Fatalf("last valid continuation: %+v, %+v", props, w)
			}
		} else if w.Reason != "offsetLimit" || props["truncatedReason"] != w.Reason ||
			w.NextOffset != 0 || props["nextOffset"] != nil || w.Hint == "" {
			t.Fatalf("unusable continuation: %+v, %+v", props, w)
		}
	}
}

func TestGlobExcludedBranchesKeepContinuation(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"a.txt", "z.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	locked := filepath.Join(root, "locked")
	if err := os.Mkdir(locked, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(locked, ".env")); !errors.Is(err, os.ErrPermission) {
		t.Skip("requires a directory without search permission")
	}

	for _, tc := range []struct {
		branch string
		allow  bool
		wantIO bool
	}{
		{"locked/.env", false, false},
		{"locked/data.private", false, false},
		{"locked/.env", true, true},
		{"locked/.env.example", false, true},
		{"*/node_modules/*.js", false, false},
		{"locked/child/*/NODE_MODULES/*.js", false, false},
		{"**/.git/**/config", false, false},
		{"*/visible/*.js", false, true},
	} {
		t.Run(fmt.Sprintf("%s/allow=%t", tc.branch, tc.allow), func(t *testing.T) {
			cfg := pathguard.PathGuardConfig{ProtectedPaths: []string{"*.private"}}
			if tc.allow {
				cfg.AllowedPaths = []string{"locked/.env"}
			}
			w, err := newWorkspace(ApplyOptions{WorkDir: root, ConfineWorkDir: true, PathGuard: cfg})
			if err != nil {
				t.Fatal(err)
			}
			raw, err := w.fsGlob(t.Context(), []any{"{a.txt," + tc.branch + ",z.txt}", map[string]any{"maxEntries": int64(1)}})
			if err != nil {
				t.Fatal(err)
			}
			res := raw.(mode.HostResult)
			warn, props := res.SourceWarning, res.ArrayProperties
			if !reflect.DeepEqual(res.Value, []any{"a.txt"}) || warn == nil || !warn.Truncated || props["truncated"] != true {
				t.Fatalf("missing evidence of z.txt: %+v", res)
			}
			if tc.wantIO {
				if warn.Reason != "ioError" || warn.NextOffset != 0 || props["nextOffset"] != nil {
					t.Fatalf("lost inspection failure: %+v, %+v", props, warn)
				}
			} else if warn.Reason != "maxEntries" || warn.NextOffset != 1 || props["nextOffset"] != 1 {
				t.Fatalf("excluded branch broke continuation: %+v, %+v", props, warn)
			}
		})
	}
}

func TestGlobSkippedDirectoryNamesCanBeFiles(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "src")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "node_modules"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	w, err := newWorkspace(ApplyOptions{WorkDir: root, ConfineWorkDir: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, pattern := range []string{"*/node_modules", "*/node_modules/**/**"} {
		raw, err := w.fsGlob(t.Context(), []any{pattern})
		if err != nil {
			t.Fatal(err)
		}
		res := raw.(mode.HostResult)
		if !reflect.DeepEqual(res.Value, []any{"src/node_modules"}) || res.ArrayProperties["complete"] != true {
			t.Fatalf("%s: %+v", pattern, res)
		}
	}
}

func TestGlobDistinctCaseSensitiveRoots(t *testing.T) {
	parent := t.TempDir()
	for _, dir := range []string{"Work", "work"} {
		path := filepath.Join(parent, dir)
		if err := os.Mkdir(path, 0700); err != nil {
			if errors.Is(err, fs.ErrExist) {
				t.Skip("requires a case-sensitive volume")
			}
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "a.txt"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, confined := range []bool{false, true} {
		opts := ApplyOptions{WorkDir: filepath.Join(parent, "Work")}
		if confined {
			opts = ApplyOptions{WorkDir: parent, ConfineWorkDir: true}
		}
		w, err := newWorkspace(opts)
		if err != nil {
			t.Fatal(err)
		}
		cwd, outside := "../work", filepath.ToSlash(filepath.Join(w.guard.PrimaryRoot(), "a.txt"))
		if confined {
			cwd, outside = "work", "../Work/a.txt"
		}
		for _, pattern := range []string{"../*/*.txt", "{../Work/a.txt,a.txt,../*/*.txt}"} {
			for offset, want := range []string{outside, "a.txt"} {
				opts := map[string]any{"cwd": cwd, "offset": int64(offset), "maxEntries": int64(1)}
				raw, err := w.fsGlob(t.Context(), []any{pattern, opts})
				if err != nil {
					t.Fatal(err)
				}
				res := raw.(mode.HostResult)
				if !reflect.DeepEqual(res.Value, []any{want}) || res.ArrayProperties["complete"] != (offset == 1) ||
					(offset == 0 && res.ArrayProperties["nextOffset"] != 1) || (offset == 1 && res.SourceWarning != nil) {
					t.Fatalf("confined=%t %s offset %d: %+v", confined, pattern, offset, res)
				}
			}
		}
	}
}

func TestGlobOffsetSafety(t *testing.T) {
	w, err := newWorkspace(ApplyOptions{WorkDir: t.TempDir(), ConfineWorkDir: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, opts := range []map[string]any{{"offset": int64(-1)}, {"offset": 0.5}, {"maxEntries": int64(0)}} {
		if _, err := w.fsGlob(t.Context(), []any{"*", opts}); !errors.Is(err, mode.ErrInvalidArgument) {
			t.Errorf("%v: %v", opts, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := w.fsGlob(ctx, []any{"*"}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	for _, pattern := range []string{"../*", "../*/.git/config"} {
		if _, err := w.fsGlob(t.Context(), []any{pattern, map[string]any{"offset": int64(1)}}); !errors.Is(err, pathguard.ErrPathGuardDenied) {
			t.Fatalf("%q: %v", pattern, err)
		}
	}
}
