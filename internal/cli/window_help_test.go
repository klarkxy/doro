package cli

import (
	"strings"
	"testing"
)

func TestPackageHelpAcrossCLIWindows(t *testing.T) {
	const code = `const dollar = require("$");
 if (!help("$").includes("ProcessError") || !help(dollar).includes("ProcessError") ||
     !help(dollar.parse).includes("without starting") ||
     !help.search("nothrow").matches.some(m => m.module === "$")) throw Error("missing manual");
 "command-help-ok"`
	app, out, stderr := newTestApp("", emptyEnv)
	app.WorkDir = t.TempDir()
	app.LLMClient = runSingleTurnCodeClient(code)
	if exit := app.Run([]string{"-p", "inspect the help", "--preset", "coding"}); exit != ExitOK || !strings.Contains(out.String(), "command-help-ok") {
		t.Fatalf("print help: exit=%d out=%q err=%q", exit, out, stderr)
	}
}
