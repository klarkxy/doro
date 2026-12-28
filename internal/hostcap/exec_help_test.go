package hostcap

import (
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

func TestCommandHelpBeforeAndAfterLoad(t *testing.T) {
	s := helpWindow(t, t.TempDir(), FullLocal())
	byID := helpTurn(t, s, `help(help.search("exec.run").matches[0].id)`).(string)
	for _, want := range []string{
		"env optionally overrides", "timeoutMs", "maxOutputBytes is a positive per-stream budget", "4194304", "33554432",
		"exitCode: -1", "stdoutTruncated", "stderrTruncated", "Launch errors reject",
		"whole return object", "both streams and metadata", "default 32 MiB, configurable",
		"rejects the call", "in batches", "preview/truncated",
	} {
		if !strings.Contains(byID, want) {
			t.Fatalf("missing %q: %s", want, byID)
		}
	}
	dollar := helpTurn(t, s, `help("$")`).(string)
	if !strings.Contains(dollar, "not yet loaded") {
		t.Fatal(dollar)
	}
	for _, want := range []string{".env(vars)", ".nothrow()", ".quiet()", ".stdin(text)", ".timeout(ms)", ".text()", ".lines()", ".json()", ".bytes()", "$.parse(", "ProcessError", `help("function:exec:run")`} {
		if !strings.Contains(dollar, want) {
			t.Fatalf("missing %q: %s", want, dollar)
		}
	}
	if got := helpTurn(t, s, `
		const match = help.search("nothrow").matches[0];
		match.module === "$" && !match.summary.includes("Example:") &&
		help(match.id).includes("ProcessError") && require.list().length === 0
	`); got != true {
		t.Fatal("package search loaded a module or missed static details")
	}
	if got := helpTurn(t, s, `
		const $ = require("$");
		const parse = $.parse;
		help($).includes("ProcessError") && help("$").includes("package, loaded") &&
		help(parse).includes("without starting") && help(require("exec").run).includes("timeoutMs defaults")
	`); got != true {
		t.Fatal("loaded callable lost help")
	}
	if got := helpTurn(t, s, `parse(["git ", ""], ["--version"])`); !reflect.DeepEqual(got, []any{"git", "--version"}) {
		t.Fatal(got)
	}
	if got := helpTurn(t, s, `$.parse = function() {}; !help($.parse).includes("without starting") && help(parse).includes("without starting")`); got != true {
		t.Fatal("documentation did not follow function identity")
	}
}

func TestCommandHelpExamples(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("examples require git on PATH")
	}
	s := helpWindow(t, t.TempDir(), FullLocal())
	for _, query := range []string{`help("function:exec:run")`, `help("$")`} {
		doc := helpTurn(t, s, query).(string)
		i := strings.LastIndex(doc, "\nExample: ")
		if i == -1 {
			t.Fatalf("missing example: %s", doc)
		}
		out := helpTurn(t, s, doc[i+len("\nExample: "):])
		if result, ok := out.(map[string]any); ok {
			if result["exitCode"] != int64(0) || result["timedOut"] != false {
				t.Fatal(result)
			}
			out = result["stdout"]
		}
		if !strings.HasPrefix(out.(string), "git version ") {
			t.Fatal(out)
		}
	}
}

func TestCommandHelpIsCodingOnly(t *testing.T) {
	for _, caps := range []HostCaps{None(), ReadOnly()} {
		s := helpWindow(t, t.TempDir(), caps)
		if got := helpTurn(t, s, `
			!help("$").includes("ProcessError") && !help("package:$:$").includes("nothrow") &&
			!help("function:exec:run").includes("maxOutputBytes") &&
			help.search("nothrow").total === 0 && help.search("exec.run").total === 0
		`); got != true {
			t.Fatalf("command help visible in %s", caps)
		}
	}
}
