package hostcap

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func helpWindow(t *testing.T, root string, caps HostCaps) *mode.Session {
	t.Helper()
	s, _ := helpWindowBuild(t, root, caps)
	return s
}

func helpWindowBuild(t *testing.T, root string, caps HostCaps) (*mode.Session, *BuildResult) {
	t.Helper()
	build, err := Build(t.Context(), caps, ApplyOptions{
		WorkDir: root, ConfineWorkDir: true, TrustMode: caps.RequiresTrustMode(), CompatLegacyFS: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = build.Close() })
	s, err := mode.New(build.ApplyModeOptions(mode.Options{}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, build
}

func helpTurn(t *testing.T, s *mode.Session, code string) any {
	t.Helper()
	res, err := s.Submit(t.Context(), mode.Request{Code: code})
	if err != nil || res.Truncated || res.Preview {
		t.Fatalf("%s: %+v, %v", code, res, err)
	}
	return res.Value
}

func TestFSHelpFromPublicMembersAndSearch(t *testing.T) {
	for _, caps := range []HostCaps{FullLocal(), ReadOnly()} {
		t.Run(caps.String(), func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("hello"), 0600); err != nil {
				t.Fatal(err)
			}
			s := helpWindow(t, root, caps)
			overview := helpTurn(t, s, `help("fs")`).(string)
			if !strings.Contains(overview, "maxEntries") || strings.Contains(overview, "Example:") {
				t.Fatalf("expected compact module help, got %q", overview)
			}
			for _, test := range []struct {
				member string
				want   []string
			}{
				{"list", []string{"recursive", "includeHidden", "2000", "50000", "nextOffset", "complete", "isDir"}},
				{"glob", []string{"cwd", "includeHidden", "2000", "50000", "nextOffset", "unique paths"}},
				{"grep", []string{"maxMatches", "500", "5000", "offset", "maxOutput", "matchLines", "matches.length"}},
				{"read", []string{".content", "numbered", "4194304", "33554432", "67108864", "1-based"}},
			} {
				code := fmt.Sprintf(`help(help.search("fs.%s").matches[0].id)`, test.member)
				detail := helpTurn(t, s, code).(string)
				for _, want := range append(test.want, "preview/truncated", fmt.Sprint(mode.DefaultMaxResultBytes),
					"source_warnings_dropped", "next_offset", "Example:", "await fs."+test.member+"(") {
					if !strings.Contains(detail, want) {
						t.Fatalf("help for %s missing %q: %s", test.member, want, detail)
					}
				}
			}
			if got := helpTurn(t, s, `require.list().length`); got != int64(0) {
				t.Fatalf("discovery loaded %v modules", got)
			}
			helpTurn(t, s, `const fs = require("fs");`)
			for _, member := range []string{"list", "glob", "grep", "read", "stat"} {
				detail := helpTurn(t, s, "help(fs."+member+")").(string)
				_, notes, ok := strings.Cut(detail, "\n")
				byID := helpTurn(t, s, `help("function:fs:`+member+`")`).(string)
				if !ok || !strings.Contains(byID, notes) {
					t.Fatalf("member and ID help differ: %s / %s", detail, byID)
				}
				_, example, ok := strings.Cut(notes, "\nExample: ")
				if !ok {
					t.Fatalf("missing example for %s", member)
				}
				helpTurn(t, s, example)
			}
			if helpTurn(t, s, `[help(fs), help({fn: fs.list}), help.search("fs.list").matches[0].summary].some(x => x.includes("Example:"))`) != false {
				t.Fatal("detailed help escaped into a summary")
			}
			for _, member := range []string{"edit", "write", "remove"} {
				if got := helpTurn(t, s, `help("function:fs:`+member+`").includes("Example:")`); got != caps.HasFSWrite() {
					t.Fatalf("unexpected %s visibility in %s", member, caps)
				}
			}
		})
	}
}

func TestFSHelpAbsentWithoutPreset(t *testing.T) {
	s := helpWindow(t, t.TempDir(), None())
	if got := helpTurn(t, s, `[require.available().includes("fs"), help.search("fs.list").total, help("fs").includes("maxEntries"), help("function:fs:list").includes("maxEntries")]`); !reflect.DeepEqual(got, []any{false, int64(0), false, false}) {
		t.Fatal(got)
	}
}

func TestDiscoverReadAndRefilterAcrossTurns(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "events.txt"), []byte("ok\nerror A\nerror B\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s := helpWindow(t, root, ReadOnly())
	if got := helpTurn(t, s, `help().includes("help.search") && help().includes("fs (native)") && dir().includes("require")`); got != true {
		t.Fatal("undiscoverable helpers")
	}
	if got := helpTurn(t, s, `const match = help.search("fs.read").matches[0]; help(match.id).includes(".content")`); got != true {
		t.Fatal("missing read contract")
	}
	if got := helpTurn(t, s, `
		const fs = require(match.module);
		const paths = await fs.glob("*.txt");
		const source = await fs[match.name](paths[0]);
		const rows = source.content.trim().split(/\r?\n/);
		const select = prefix => rows.filter(row => row.startsWith(prefix));
		[source.truncated, select("error").length]`); !reflect.DeepEqual(got, []any{false, int64(2)}) {
		t.Fatal(got)
	}
	if got := helpTurn(t, s, `select("ok")`); !reflect.DeepEqual(got, []any{"ok"}) {
		t.Fatal(got)
	}
}

// Run the actual help snippets. A sliced or serialized array by itself
// cannot preserve non-enumerable coverage fields.
func TestHelpExamplesPreserveSourceCoverage(t *testing.T) {
	root := t.TempDir()
	for i := range 101 {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("%03d.go", i)), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	s := helpWindow(t, root, ReadOnly())
	for _, member := range []string{"list", "glob"} {
		doc := helpTurn(t, s, `help("function:fs:`+member+`")`).(string)
		_, example, ok := strings.Cut(doc, "\nExample: ")
		if !ok || !strings.Contains(doc, "lookaheadLimit") || !strings.Contains(doc, "ioError") {
			t.Fatal(doc)
		}
		res := submitFS(t, s, example)
		out := res.Value.(map[string]any)
		if res.Truncated || res.Preview {
			t.Fatalf("example exceeded the display budget: %+v", res)
		}
		if member == "glob" {
			// This also works when glob gains page receipts.
			if len(out["files"].([]any)) != 5 || out["nextOffset"] != nil ||
				out["complete"] != helpTurn(t, s, `page.complete ?? null`) {
				t.Fatalf("invented or lost coverage: %+v", out)
			}
			continue
		}
		if out["count"] != int64(100) || out["complete"] != false || out["nextOffset"] != int64(100) ||
			out["reason"] != "maxEntries" || len(res.SourceWarnings) != 1 || res.SourceWarnings[0].NextOffset != 100 {
			t.Fatalf("lost partial page: %+v", res)
		}
		if got := helpTurn(t, s, `
			const tail = await require("fs").list(".", {recursive:true, maxEntries:100, offset:page.nextOffset});
			tail.length === 1 && tail.complete && tail.nextOffset === null
		`); got != true {
			t.Fatal("did not reach a verified end")
		}
	}
}
