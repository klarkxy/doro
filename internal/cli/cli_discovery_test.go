package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/catalog"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/mode"
)

func TestCLIDiscoveryMatchesMountedExecution(t *testing.T) {
	dir := t.TempDir()
	exe := "demotool"
	if runtime.GOOS == "windows" {
		exe += ".exe"
		t.Setenv("PATHEXT", ".EXE")
	}
	// A stub with no executable content. Discovery must not need --help.
	if err := os.WriteFile(filepath.Join(dir, exe), nil, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	cfgPath := filepath.Join(dir, "tools.json")
	body := `{"host_caps":["fs","exec"],"cli":[
 {"command":"demotool","description":"封面转换","aliases":["cover"],"keywords":["convert","hidden-literal"],"priority":5},
 {"command":"not-present","description":"query issues"}]}`
	if err := os.WriteFile(cfgPath, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadMCPConfigFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	flags := DefaultCommonFlagsForMode(ModeMCP)
	applyMCPConfigFile(cfg, &flags, &MCPPoolFlags{}, nil)
	flags.WorkDir = dir
	app := &App{}
	list := func(flags CommonFlags) map[string]mode.Operation {
		res, err := app.buildModules(t.Context(), flags, "hidden-literal")
		if err != nil {
			t.Fatal(err)
		}
		defer res.Close()
		ops := map[string]mode.Operation{}
		for _, cap := range mode.Capabilities(res.Registry) {
			if cap.Source == "cli" {
				if cap.Module != "exec" {
					t.Fatal(cap)
				}
				ops[cap.Name] = cap.Operation
			}
		}
		// Check exclusions again with room for every entry. The compact
		// index alone could hide a mistakenly included command by clipping.
		for _, budget := range []int{96, catalog.SummaryBytes} {
			index := catalog.CapabilitySummaryWithBudget(res.Registry, nil, budget)
			if strings.Contains(index, "cli/demotool [封面转换") != (ops["demotool"].Status == "on_path") ||
				strings.Contains(index, "not-present") || strings.Contains(index, "hidden-literal") {
				t.Fatalf("budget %d: index does not match visible commands: %s", budget, index)
			}
		}
		return ops
	}
	ops := list(flags)
	op := ops["demotool"]
	if op.Status != "on_path" || op.Summary != "封面转换" || op.Priority != 5 || len(op.Keywords) != 3 || op.Keywords[0] != "cover" || !strings.Contains(op.Detail, `require("exec").run("demotool", args)`) {
		t.Fatalf("bad capability %+v", op)
	}
	if strings.Contains(fmt.Sprint(ops), dir) || strings.Contains(fmt.Sprint(ops), "hidden-literal") {
		t.Fatal("private metadata leaked")
	}
	if ops["not-present"].Status != "not_found" || strings.Contains(ops["not-present"].Detail, ".run(") {
		t.Fatal(ops)
	}
	flags.HostCaps = hostcap.ReadOnly()
	if len(list(flags)) != 0 {
		t.Fatal("readonly advertised CLI")
	}
	flags.HostCaps = hostcap.None()
	if len(list(flags)) != 0 {
		t.Fatal("empty registry advertised CLI")
	}
	flags.HostCaps = hostcap.FullLocal()
	flags.CLI = nil
	if len(list(flags)) != 0 {
		t.Fatal("declaration survived removal")
	}
}

func TestCLIHelpExample(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("example requires git on PATH")
	}
	flags := DefaultCommonFlagsForMode(ModeMCP)
	flags.WorkDir = t.TempDir()
	flags.HostCaps = hostcap.FullLocal()
	flags.CLI = []CLIDeclaration{{Command: "git", Description: "Version control"}}
	build, err := (&App{}).buildModules(t.Context(), flags)
	if err != nil {
		t.Fatal(err)
	}
	defer build.Close()
	s, err := mode.New(mode.Options{Modules: build.Registry})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	run := func(code string, args ...string) any {
		t.Helper()
		req := mode.Request{Code: code}
		if args != nil {
			req.Inputs = map[string]any{"args": args}
		}
		res, err := s.Submit(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		return res.Value
	}
	doc := run(`help(help.search("git").matches.find(x => x.source === "cli").id)`).(string)
	_, example, ok := strings.Cut(doc, "\nExample with authorized inputs.args:\n")
	if !ok || !strings.Contains(doc, "unknown") || !strings.Contains(doc, "exitCode") ||
		run(example) != "Supply inputs.args" || run("require.list().length") != int64(0) {
		t.Fatal(doc)
	}
	run(`Object.prototype.args = ["--version"]`)
	if run(example) != "Supply inputs.args" || run("require.list().length") != int64(0) {
		t.Fatal("inherited args loaded exec or ran the command")
	}
	result := run(example, "--version").(map[string]any)
	if result["exitCode"] != int64(0) || !strings.HasPrefix(result["stdout"].(string), "git version ") {
		t.Fatal(result)
	}
}

func TestCLIDiscoveryValidation(t *testing.T) {
	var f CommonFlags
	if err := f.declareCLI("gh=Issues and PRs"); err != nil {
		t.Fatal(err)
	}
	for _, arg := range []string{"GH=duplicate", "command with args=value", "./gh=local", "missing", "x=", "xx=abc\nline", "test=/private/path", "ff=convert /private/target"} {
		if err := f.declareCLI(arg); err == nil {
			t.Fatalf("accepted %q", arg)
		}
	}
	if err := validateDeclarations([]CLIDeclaration{{Command: "a", Description: "first", Aliases: []string{"b"}}, {Command: "B", Description: "second"}}); err == nil {
		t.Fatal("accepted ambiguous alias")
	}
	applyMCPConfigFile(ResolvedMCPConfig{CLI: []CLIDeclaration{{Command: "other"}}}, &f, &MCPPoolFlags{}, map[string]bool{"cli": true})
	if len(f.CLI) != 1 || f.CLI[0].Command != "gh" {
		t.Fatal(f.CLI)
	}
}
