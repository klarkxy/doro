package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestSourceWarningsInRunAndREPL(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "rows"), []byte("a\na\n"), 0600); err != nil {
		t.Fatal(err)
	}
	const read = `(await require("doro/grep").grep("a", {limit:1})).matches.length`
	for _, tc := range []struct {
		name          string
		args          []string
		input, output string
		exit          int
	}{
		{"run", []string{"run", "-"}, read, "1", ExitOK},
		{"repl", []string{"repl", "--cap", "fs:read"}, read + "\n42\n", "1\n42", ExitOK},
		{"exit", []string{"run", "-"}, read + "; exit(7)", "", 7},
		{"error", []string{"run", "-"}, read + `; throw Error("after read")`, "", ExitRuntimeError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, out, diag := newTestApp(tc.input, emptyEnv)
			app.WorkDir = dir
			if code := app.Run(tc.args); code != tc.exit || strings.TrimSpace(out.String()) != tc.output ||
				strings.Count(diag.String(), "Upstream doro/grep") != 1 || !strings.Contains(diag.String(), "maxMatches") ||
				strings.Contains(diag.String(), "[truncated]") || strings.Contains(diag.String(), "syntax_error") ||
				(tc.exit == ExitRuntimeError && !strings.Contains(diag.String(), "after read")) {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, out.String(), diag.String())
			}
		})
	}
	app, out, diag := newTestApp(read, emptyEnv)
	app.WorkDir = dir
	var res mode.Result
	if code := app.Run([]string{"run", "--json", "-"}); code != ExitOK || json.Unmarshal(out.Bytes(), &res) != nil ||
		res.Value != float64(1) || res.Truncated || len(res.SourceWarnings) != 1 ||
		res.SourceWarnings[0].Source != "doro/grep" || strings.Contains(diag.String(), "Upstream") {
		t.Fatalf("JSON receipt: exit=%d stdout=%q stderr=%q", code, out.String(), diag.String())
	}
}
