package preset

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func helpWindow(t *testing.T, root string, names ...string) *mode.Session {
	t.Helper()
	build, err := DefaultRegistry().Build(t.Context(), names, ApplyOptions{
		WorkDir: root, ConfineWorkDir: true, TrustMode: len(names) == 1 && names[0] == CodingPresetName,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = build.Close() })
	s, err := mode.New(mode.Options{Modules: build.Registry})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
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
	for _, preset := range []string{CodingPresetName, ReadOnlyPresetName} {
		t.Run(preset, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("hello"), 0600); err != nil {
				t.Fatal(err)
			}
			s := helpWindow(t, root, preset)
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
				for _, want := range append(test.want, "preview/truncated", "Example:", "await fs."+test.member+"(") {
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
				if got := helpTurn(t, s, `help("function:fs:`+member+`").includes("Example:")`); got != (preset == CodingPresetName) {
					t.Fatalf("unexpected %s visibility in %s", member, preset)
				}
			}
		})
	}
}

func TestFSHelpAbsentWithoutPreset(t *testing.T) {
	s := helpWindow(t, t.TempDir())
	if got := helpTurn(t, s, `[require.available(), help.search("fs.list").total, help("fs").includes("maxEntries"), help("function:fs:list").includes("maxEntries")]`); !reflect.DeepEqual(got, []any{[]any{}, int64(0), false, false}) {
		t.Fatal(got)
	}
}

func TestDiscoverReadAndRefilterAcrossTurns(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "events.txt"), []byte("ok\nerror A\nerror B\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s := helpWindow(t, root, ReadOnlyPresetName)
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
