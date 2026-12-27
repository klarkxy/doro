package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/mode"
)

func TestDoctorCapabilitiesOffline(t *testing.T) {
	app, out, stderr := doctorFixture(t)
	app.LLMClient = llm.ClientFunc(func(context.Context, llm.Request, func(llm.Event) error) (llm.Response, error) {
		t.Fatal("unexpected model request")
		return llm.Response{}, nil
	})
	if err := app.Presets.Register(preset.FuncPreset{
		PresetName: "private-custom",
		ApplyFunc: func(context.Context, preset.ApplyOptions, *mode.StaticRegistry) error {
			t.Fatal("unexpected preset application")
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(exe))
	marker := filepath.Join(app.WorkDir, "private-marker")
	t.Setenv("DOCTOR_TEST_MARKER", marker)

	modules := filepath.Join(app.WorkDir, "private-modules")
	if err := os.Mkdir(modules, 0700); err != nil {
		t.Fatal(err)
	}
	for i := range 10 {
		path := filepath.Join(modules, fmt.Sprintf("private-%02d.js", i))
		if err := os.WriteFile(path, []byte(`throw new Error("private-script")`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// The directory scanner skips dotfiles. The shared package filter also
	// excludes incomplete scoped names, even if the scanner returned them.
	for _, name := range []string{".hidden.js", "@private-incomplete.js"} {
		if err := os.WriteFile(filepath.Join(modules, name), []byte("invalid JS"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("unexpected downstream request")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer endpoint.Close()
	cfg := MCPConfigFile{
		Presets: []string{"readonly", "private-custom"}, ModulesDir: "private-modules",
		MCPServers: []string{
			"private-stdio=stdio:" + filepath.Base(exe) + " doctor-downstream",
			"private-http=" + endpoint.URL + "/private?key=private-query",
		},
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(app.WorkDir, "private.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	app.Getenv = mapEnv(map[string]string{
		"HOME": app.WorkDir, "DORO_API_KEY": "private-key",
		"DORO_MODEL": "private-model", "DORO_BASE_URL": "http://127.0.0.1:1/private-model",
	})
	if code := app.Run([]string{"doctor", "--mcp-config", path}); code != 0 {
		t.Fatalf("unexpected exit %d", code)
	}
	if stderr.Len() != 0 || strings.Contains(out.String(), "private") || strings.Contains(out.String(), app.WorkDir) {
		t.Fatal("sensitive name, key, URL or path in report")
	}
	requireDoctorOutput(t, out.String(), "PASS  capabilities", "presets=2, downstream=2, local modules=10",
		"SKIP  preset names", "12 module names visible", "SKIP  downstream  Unverified", "PASS  summary",
		fmt.Sprintf("of %d bytes", preset.SummaryBytes), "SKIP  live capabilities", "PASS  mcp reuse")
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a downstream command was launched")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(data) {
		t.Fatal("MCP configuration changed")
	}
}

func TestDoctorCapabilityConflictsAndPolicy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		local  string
		exit   int
		expect string
	}{
		{"empty", nil, "", 0, "No optional MCP capabilities registered"},
		{"unknown", []string{"--preset", "private-unknown"}, "", 1, "Unregistered preset"},
		{"conflict", []string{"--preset", "coding,readonly"}, "", 1, "Conflicting presets"},
		{"reserved", nil, "session.js", 1, "Local module name conflict"},
		{"native", []string{"--preset", "readonly"}, "fs.js", 1, "Local module name conflict"},
		{"package", []string{"--preset", "coding"}, "process.js", 1, "Local module name conflict"},
		{"bridge", []string{"--mcp-server", "a=stdio:private"}, "mcp.js", 1, "Local module name conflict"},
		{"duplicate", []string{"--mcp-server", "a=stdio:private", "--mcp-server", "a=stdio:private"}, "", 1, "unique name"},
		{"restricted", []string{"--trust-mode=false", "--preset", "coding"}, "", 0, "0 visible, 5 restricted"},
		{"invalid", []string{"--mcp-server", "private=http://user:private@localhost"}, "", 2, "invalid arguments"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, out, stderr := doctorFixture(t)
			args := append([]string{"doctor"}, tc.args...)
			if tc.local != "" {
				if err := os.WriteFile(filepath.Join(app.WorkDir, tc.local), []byte("private"), 0600); err != nil {
					t.Fatal(err)
				}
				args = append(args, "--modules-dir", app.WorkDir)
			}
			if code := app.Run(args); code != tc.exit {
				t.Fatalf("exit %d, want %d", code, tc.exit)
			}
			report := out.String() + stderr.String()
			if strings.Contains(report, "private") || strings.Contains(report, app.WorkDir) {
				t.Fatal("private declaration in diagnostics")
			}
			requireDoctorOutput(t, report, tc.expect)
		})
	}
}

func TestDoctorCLIDiscovery(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(exe))
	command := filepath.Base(exe)
	for _, tc := range []struct {
		name string
		args []string
		want []string
		hide string
	}{
		{"file", nil, []string{"CLI=2", "on_path=1", "not_found=1", "Execution unverified"}, ""},
		{"replace", []string{"--cli", "private-new=private-purpose"}, []string{"CLI=1", "not_found=1"}, "on_path="},
		{"repeat", []string{"--cli", command + "=private-purpose", "--cli", "private-second=private-more"}, []string{"CLI=2", "on_path=1", "not_found=1"}, ""},
		{"readonly", []string{"--preset", "readonly"}, []string{"CLI=2", "SKIP  CLI visibility  2 restricted"}, "CLI discovery"},
		{"disabled", []string{"--trust-mode=false"}, []string{"SKIP  visibility", "SKIP  CLI visibility  2 restricted", "SKIP  summary"}, "CLI discovery"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, out, stderr := doctorFixture(t)
			marker := filepath.Join(app.WorkDir, "private-marker")
			t.Setenv("DOCTOR_TEST_MARKER", marker)
			cfg := MCPConfigFile{
				Presets: []string{"coding"},
				CLI: []CLIDeclaration{
					{Command: command, Description: "private-description", Aliases: []string{"private-alias"}, Keywords: []string{"private-keyword"}, Priority: 3},
					{Command: "private-missing", Description: "private-description"},
				},
			}
			data, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(app.WorkDir, "private.json")
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			if code := app.Run(append([]string{"doctor", "--mcp-config", path}, tc.args...)); code != 0 || stderr.Len() != 0 {
				t.Fatalf("unexpected exit %d or diagnostics", code)
			}
			report := out.String()
			if strings.Contains(report, "private") || strings.Contains(report, command) || strings.Contains(report, app.WorkDir) {
				t.Fatal("CLI declaration or path in report")
			}
			requireDoctorOutput(t, report, tc.want...)
			if tc.hide != "" && strings.Contains(report, tc.hide) {
				t.Fatal("advertised hidden or overridden CLI")
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("doctor ran the CLI")
			}
		})
	}
}

func TestDoctorCLIValidation(t *testing.T) {
	for _, tc := range []struct {
		name, file, body string
		args             []string
		exit             int
		want             string
	}{
		{"no exec", "", "", []string{"--cli", "private=private-purpose"}, 0, "SKIP  CLI visibility  1 restricted"},
		{"help", "", "", []string{"--cli", "private=private-purpose", "--help"}, 0, "-cli"},
		{"path", "", "", []string{"--cli", "./private=private-purpose"}, 2, "invalid arguments"},
		{"duplicate flags", "", "", []string{"--cli", "private=first", "--cli", "PRIVATE=second"}, 2, "invalid arguments"},
		{"duplicate alias", "private.json", `{"cli":[{"command":"a","description":"first","aliases":["private"]},{"command":"PRIVATE","description":"second"}]}`, nil, 1, "FAIL  mcp config"},
		{"workspace", ".doro.json", `{"cli":[{"command":"private","description":"private-purpose"}]}`, nil, 1, "FAIL  mcp config"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, out, stderr := doctorFixture(t)
			args := append([]string{"doctor"}, tc.args...)
			if tc.file != "" {
				path := filepath.Join(app.WorkDir, tc.file)
				if err := os.WriteFile(path, []byte(tc.body), 0600); err != nil {
					t.Fatal(err)
				}
				args = append(args, "--mcp-config", path)
			}
			if code := app.Run(args); code != tc.exit {
				t.Fatalf("exit %d, want %d", code, tc.exit)
			}
			report := out.String() + stderr.String()
			if strings.Contains(strings.ToLower(report), "private") || strings.Contains(report, app.WorkDir) {
				t.Fatal("private value or path in CLI diagnostics")
			}
			requireDoctorOutput(t, report, tc.want)
		})
	}
}

// A host may supply its own preset with the same name and declared modules.
// It must never be applied or used as proof of an executable exec.run.
type doctorCustomCoding struct{ preset.CodingPreset }

func (doctorCustomCoding) Apply(context.Context, preset.ApplyOptions, *mode.StaticRegistry) error {
	panic("doctor applied a host preset")
}

func TestDoctorCustomPresetNamedCoding(t *testing.T) {
	app, out, stderr := doctorFixture(t)
	app.Presets = preset.NewRegistry()
	if err := app.Presets.Register(doctorCustomCoding{}); err != nil {
		t.Fatal(err)
	}
	// The host replacement doesn't export the built-in CommonJS aliases.
	registerDoctorPreset(t, app, "private-alias", []string{"process/index", "$/index.js"}, nil)
	if code := app.Run([]string{"doctor", "--preset", "coding,private-alias", "--cli", "private=private-purpose"}); code != 0 || stderr.Len() != 0 {
		t.Fatalf("unexpected exit %d or diagnostics", code)
	}
	requireDoctorOutput(t, out.String(), "SKIP  preset names", "SKIP  CLI visibility  1 restricted", "SKIP  summary")
}

func TestDoctorRejectsHintsForAbsentServers(t *testing.T) {
	app, out, stderr := doctorFixture(t)
	cfg := filepath.Join(app.WorkDir, "test.json")
	file := MCPConfigFile{MCPHints: []MCPHint{{Server: "private-source", Tool: "private-tool", Description: "public"}}}
	data, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, data, 0600); err != nil {
		t.Fatal(err)
	}
	exit := app.Run([]string{"doctor", "--mcp-config", cfg, "--no-archive"})
	report := out.String() + stderr.String()
	if exit != 1 || strings.Contains(report, "PASS  capabilities") || strings.Contains(report, "private-") || !strings.Contains(report, "mcp_hints") {
		t.Fatalf("expected safe declaration failure, exit %d: %s", exit, report)
	}
}

func TestDoctorCapabilitiesUseAllWorkspaces(t *testing.T) {
	app, out, _ := doctorFixture(t)
	flags := DefaultCommonFlagsForMode(ModeMCP)
	flags.Presets = []string{"readonly"}
	flags.WorkDirs = []string{app.WorkDir, filepath.Join(app.WorkDir, "bad-private-root")}
	if _, problem := app.readDoctorCapabilities(flags); problem == "" || strings.Contains(problem, "bad-private-root") {
		t.Fatalf("invalid second workspace: %q", problem)
	}
	// An empty bounded scan cannot establish that no modules were configured.
	dir := t.TempDir()
	if code := app.Run([]string{"doctor", "--modules-dir", dir, "--no-archive"}); code != 0 {
		t.Fatalf("empty module directory: exit %d: %s", code, out)
	}
	if !strings.Contains(out.String(), "completeness unverified") || strings.Contains(out.String(), "No optional MCP capabilities") {
		t.Fatalf("empty module scan presented as conclusive: %s", out)
	}
}

func TestDoctorExcludesItsOwnMCPConfig(t *testing.T) {
	app, out, stderr := doctorFixture(t)
	dir := filepath.Join(app.WorkDir, "mods")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "fs.json")
	if err := os.WriteFile(path, []byte(`{"presets":["readonly"],"modules_dir":"."}`), 0600); err != nil {
		t.Fatal(err)
	}
	code := app.Run([]string{"doctor", "--mcp-config", path, "--no-archive"})
	if code != 0 || !strings.Contains(out.String(), "local modules=0") {
		t.Fatalf("self-conflict: exit=%d %s %s", code, out, stderr)
	}
}

func TestDoctorAndMCPAgreeOnProtectedModules(t *testing.T) {
	app, _, _ := doctorFixture(t)
	flags := DefaultCommonFlagsForMode(ModeMCP)
	flags.WorkDir = app.WorkDir
	flags.ModulesDir = filepath.Join(app.WorkDir, "mods")
	if err := os.Mkdir(flags.ModulesDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(flags.ModulesDir, "inventory.js"), []byte("throw Error('do not execute')"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, protected := range []bool{false, true} {
		if protected {
			flags.Guardrails.ProtectedPaths = []string{"inventory.js"}
		}
		build, err := app.buildModules(t.Context(), flags)
		if err != nil {
			t.Fatal(err)
		}
		names := build.Registry.ListSourcePackages()
		_ = build.Close()
		c, problem := app.readDoctorCapabilities(flags)
		if problem != "" || c.local != len(names) || (c.local == 0) != protected {
			t.Fatalf("protected=%v, runtime=%v doctor=%+v problem=%q", protected, names, c, problem)
		}
	}
}

func TestDoctorSharedSummary(t *testing.T) {
	app, _, _ := doctorFixture(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(exe))
	t.Setenv("DORO_API_KEY", "private-token")
	flags := DefaultCommonFlagsForMode(ModeMCP)
	flags.Presets = []string{"coding"}
	flags.CLI = []CLIDeclaration{
		{Command: filepath.Base(exe), Description: "查询库存", Keywords: []string{"private-token"}, Priority: 5},
		{Command: "private-missing", Description: "hidden"},
		{Command: "private-token", Description: "redacted"},
	}
	for _, size := range []int{1, 64} {
		flags.ModulesDir = t.TempDir()
		for i := range size {
			name := fmt.Sprintf("private-%02d-%s.js", i, strings.Repeat("x", 40))
			if err := os.WriteFile(filepath.Join(flags.ModulesDir, name), []byte("invalid JS"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		// The reference contains only the local fixtures. Add an unverified
		// service solely to doctor and check that it cannot affect the budget.
		ref, err := app.buildModules(t.Context(), flags)
		if err != nil {
			t.Fatal(err)
		}
		defer ref.Close()
		check := flags
		check.MCPServers = []string{"private=stdio:private"}
		for _, budget := range []int{preset.MinSummaryBytes, preset.SummaryBytes, preset.MaxSummaryBytes} {
			check.MaxSummaryBytes = budget
			want := preset.CapabilitySummaryWithBudget(ref.Registry, app.buildSecretScrubber().Redact, budget)
			if budget == preset.SummaryBytes && (!strings.Contains(want, "查询库存") || size == 64 && !strings.Contains(want, "omitted")) {
				t.Fatal("fixture did not exercise CLI priority and summary truncation")
			}
			if size == 64 && budget == preset.MaxSummaryBytes && len(want) <= preset.SummaryBytes {
				t.Fatal("fixture did not exceed the default summary budget")
			}
			got, problem := app.readDoctorCapabilities(check)
			if problem != "" || got.maxSummaryBytes != budget || got.summaryBytes != len(want) || got.summaryBytes > budget ||
				got.visible != size+5 || got.onPath != 1 || got.missing != 1 {
				t.Fatalf("budget %d: offline counts %+v, problem %q, shared size %d", budget, got, problem, len(want))
			}
		}
	}
}

func TestDoctorSummaryBudget(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		args         []string
		exit, budget int
	}{
		{"file", `{"max_summary_bytes":64,"max_log_bytes":512,"max_result_bytes":2048}`, nil, 0, 64},
		{"override", `{"max_summary_bytes":64}`, []string{"--max-summary-bytes", "1024"}, 0, 1024},
		{"flag", "", []string{"--max-summary-bytes=16384"}, 0, 16384},
		{"restricted", `{"max_summary_bytes":64,"trust_mode":false}`, nil, 0, 0},
		{"bad file", `{"max_summary_bytes":0}`, nil, 1, 0},
		{"bad file with override", `{"max_summary_bytes":16385}`, []string{"--max-summary-bytes", "64"}, 1, 0},
		{"zero", "", []string{"--max-summary-bytes=0"}, 2, 0},
		{"too small", "", []string{"--max-summary-bytes=63"}, 2, 0},
		{"too large", "", []string{"--max-summary-bytes=16385"}, 2, 0},
		{"malformed", "", []string{"--max-summary-bytes=private"}, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, out, stderr := doctorFixture(t)
			args := []string{"doctor", "--preset", "coding"}
			if tc.config != "" {
				path := filepath.Join(app.WorkDir, "private.json")
				if err := os.WriteFile(path, []byte(tc.config), 0600); err != nil {
					t.Fatal(err)
				}
				args = append(args, "--mcp-config", path)
			}
			exit := app.Run(append(args, tc.args...))
			report := out.String() + stderr.String()
			if strings.Contains(report, "private") || strings.Contains(report, app.WorkDir) || strings.Contains(report, "Task index:") {
				t.Fatal("leaked configuration or task index")
			}
			if exit != tc.exit || strings.Contains(report, "PASS  summary") != (tc.budget > 0) {
				t.Fatalf("exit %d, want %d with budget %d: %s", exit, tc.exit, tc.budget, report)
			}
			switch {
			case tc.budget > 0:
				requireDoctorOutput(t, report, fmt.Sprintf("of %d bytes.", tc.budget))
			case tc.exit == 2:
				requireDoctorOutput(t, report, "invalid arguments")
			case tc.exit == 1:
				requireDoctorOutput(t, report, "FAIL  mcp config", "SKIP  summary", "PASS  commonjs")
			default:
				requireDoctorOutput(t, report, "SKIP  summary")
			}
		})
	}
}

func TestDoctorSummaryLimit(t *testing.T) {
	for _, tc := range []struct {
		used, limit, exit int
		want              string
	}{
		{0, 64, 0, "SKIP  summary"},
		{64, 64, 0, "PASS  summary  Offline task index uses 64 of 64 bytes."},
		{65, 64, 1, "FAIL  summary  Offline task index uses 65 bytes, exceeding the 64-byte budget."},
		{1025, 2048, 0, "PASS  summary  Offline task index uses 1025 of 2048 bytes."},
	} {
		var out strings.Builder
		r := doctorReport{out: &out}
		r.capabilities(doctorCapabilities{presets: 1, summaryBytes: tc.used, maxSummaryBytes: tc.limit}, "")
		if r.exit != tc.exit || !strings.Contains(out.String(), tc.want) {
			t.Errorf("used=%d limit=%d: exit %d, report %s", tc.used, tc.limit, r.exit, out.String())
		}
	}
}

type doctorDeclaredPreset struct {
	preset.FuncPreset
	owned, conflicts []string
}

func (p doctorDeclaredPreset) OwnedModules() []string                    { return p.owned }
func (p doctorDeclaredPreset) PromptSection(preset.PromptContext) string { return "" }
func (p doctorDeclaredPreset) ConflictingPresets() []string              { return p.conflicts }

func registerDoctorPreset(t *testing.T, app *App, name string, owned, conflicts []string) {
	t.Helper()
	p := doctorDeclaredPreset{
		FuncPreset: preset.FuncPreset{
			PresetName: name,
			ApplyFunc: func(context.Context, preset.ApplyOptions, *mode.StaticRegistry) error {
				t.Fatal("doctor applied a custom preset")
				return nil
			},
		},
		owned: owned, conflicts: conflicts,
	}
	if err := app.Presets.Register(p); err != nil {
		t.Fatal(err)
	}
}

func TestDoctorDeclaredModuleNames(t *testing.T) {
	for _, tc := range []struct {
		name  string
		owned []string
		want  string
	}{
		{"reserved", []string{"\u2003session\t"}, "Preset name conflict"},
		{"builtin", []string{" fs "}, "Preset name conflict"},
		{"same preset", []string{"private-x", " private-x "}, "Preset name conflict"},
		{"other preset", []string{" private-other "}, "Preset name conflict"},
		{"downstream root", []string{" mcp "}, "downstream MCP namespace"},
		{"downstream module", []string{" mcp/private-svc "}, "downstream MCP module names conflict"},
		{"local", []string{" private-local "}, "Local module name conflict"},
		{"blank", []string{" \t "}, "Invalid preset module name"},
		{"invalid segment", []string{" private/../bad "}, "Invalid preset module name"},
		{"valid subpath", []string{" private/nested "}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, _, _ := doctorFixture(t)
			registerDoctorPreset(t, app, "private-a", tc.owned, nil)
			registerDoctorPreset(t, app, "private-b", []string{"private-other"}, nil)
			flags := DefaultCommonFlagsForMode(ModeMCP)
			flags.Presets = []string{"private-a", "readonly", "private-b"}
			flags.MCPServers = []string{"private-svc=stdio:private"}
			flags.ModulesDir = t.TempDir()
			if err := os.WriteFile(filepath.Join(flags.ModulesDir, "private-local.js"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			for _, trusted := range []bool{true, false} {
				flags.TrustMode = trusted
				_, problem := app.readDoctorCapabilities(flags)
				if (tc.want == "") != (problem == "") || !strings.Contains(problem, tc.want) || strings.Contains(problem, "private") {
					t.Errorf("trust=%t: unexpected or sensitive diagnostic %q, want %q", trusted, problem, tc.want)
				}
			}
		})
	}
}

func TestDoctorCodingPackageExports(t *testing.T) {
	for _, tc := range []struct {
		presets, name string
		conflict      bool
	}{
		{"coding,private-custom", "process", true},
		{"coding,private-custom", "$", true},
		{"coding,private-custom", "process/index", true},
		{"private-custom,coding", "process/index.js", true},
		{"coding,private-custom", "$/index", true},
		{"private-custom,coding", "$/index.js", true},
		{"coding,private-custom", "process/other", false},
		{"coding,private-custom", "$/index.json", false},
		{"readonly,private-custom", "process/index.js", false},
	} {
		t.Run(tc.presets+"/"+tc.name, func(t *testing.T) {
			app, out, stderr := doctorFixture(t)
			registerDoctorPreset(t, app, "private-custom", []string{"\u2003" + tc.name + "\t"}, nil)
			for _, trust := range []bool{true, false} {
				out.Reset()
				exit := app.Run([]string{"doctor", "--preset", tc.presets, fmt.Sprintf("--trust-mode=%t", trust)})
				report := out.String()
				if stderr.Len() != 0 || strings.Contains(report, "private-custom") ||
					(strings.Contains(tc.name, "/") && strings.Contains(report, tc.name)) {
					t.Fatal("private declaration in diagnostics")
				}
				if tc.conflict {
					if exit != 1 || strings.Contains(report, "PASS  capabilities") {
						t.Fatalf("trust=%t: missed conflict, exit %d", trust, exit)
					}
					requireDoctorOutput(t, report, "FAIL  capabilities  Preset name conflict", "SKIP  summary")
				} else if exit != 0 || !strings.Contains(report, "PASS  capabilities") {
					t.Fatalf("trust=%t: unexpected conflict, exit %d: %s", trust, exit, report)
				}
			}
		})
	}
}

func TestDoctorMutuallyExclusivePresets(t *testing.T) {
	for _, tc := range []struct {
		first, second string
		builtin       bool
	}{
		{"private-a", "private-b", false},
		{"coding", "readonly", false}, // Host replacements can reuse built-in names.
		{"readonly", "coding", true},
	} {
		app, _, _ := doctorFixture(t)
		if !tc.builtin {
			app.Presets = preset.NewRegistry()
			registerDoctorPreset(t, app, tc.first, nil, []string{tc.second})
			registerDoctorPreset(t, app, tc.second, nil, nil)
		}
		flags := DefaultCommonFlagsForMode(ModeMCP)
		flags.Presets = []string{tc.first, tc.second}
		_, problem := app.readDoctorCapabilities(flags)
		if !strings.Contains(problem, "Conflicting presets") || strings.Contains(problem, "private") ||
			strings.Contains(problem, "filesystem") != tc.builtin || (!tc.builtin && !strings.Contains(problem, "mutually exclusive")) {
			t.Errorf("builtin=%t: unexpected remedy %q", tc.builtin, problem)
		}
	}
}

func TestDoctorTrustOnlyRestrictsCatalogNames(t *testing.T) {
	app, out, _ := doctorFixture(t)
	registerDoctorPreset(t, app, "private-custom", []string{" private-name "}, nil)
	flags := DefaultCommonFlagsForMode(ModeMCP)
	flags.Presets = []string{"coding", "private-custom"}
	flags.MCPServers = []string{"private-svc=stdio:private"}
	flags.ModulesDir = t.TempDir()
	// The shared ID budget includes the source and two copies of the name.
	// Both filenames fit on disk, but only the 188-byte name fits the catalog.
	short := strings.Repeat("界", 62) + "ab"
	for _, name := range []string{short, short + "c"} {
		if err := os.WriteFile(filepath.Join(flags.ModulesDir, name+".js"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	trusted, problem := app.readDoctorCapabilities(flags)
	if problem != "" || trusted.local != 2 || trusted.visible != 6 || trusted.filtered != 1 || trusted.unverifiedNames != 3 {
		t.Fatalf("trusted snapshot: %+v, problem %q", trusted, problem)
	}
	flags.TrustMode = false
	restricted, problem := app.readDoctorCapabilities(flags)
	if problem != "" || restricted.restricted != trusted.visible || restricted.visible != 0 || restricted.summaryBytes != 0 {
		t.Fatalf("restricted snapshot: %+v, problem %q", restricted, problem)
	}
	report := doctorReport{out: out}
	report.capabilities(restricted, problem)
	requireDoctorOutput(t, out.String(), "0 visible, 6 restricted", "1 filtered", "3 unverified")
	if strings.Contains(out.String(), "private") || strings.Contains(out.String(), short) {
		t.Fatal("private name in report")
	}

	// Filtering must not hide a real collision.
	registerDoctorPreset(t, app, "private-shadow", []string{short + "c"}, nil)
	flags.Presets = append(flags.Presets, "private-shadow")
	if _, problem := app.readDoctorCapabilities(flags); !strings.Contains(problem, "Local module name conflict") {
		t.Fatalf("missed filtered name conflict: %q", problem)
	}
}

func TestDoctorRestrictedCatalogEncoding(t *testing.T) {
	// Windows filenames cannot preserve malformed UTF-8. Pass the frozen
	// package list directly so this boundary is exercised on every platform.
	c := doctorCapabilities{trustRestricted: true}
	if problem := c.inspectRestricted(nil, doctorPackages{"valid", "invalid-\xff"}); problem != "" {
		t.Fatal(problem)
	}
	if c.restricted != 1 || c.filtered != 1 || c.visible != 0 {
		t.Fatalf("unexpected counts: %+v", c)
	}
}

func TestDoctorCLIInjectedCredentials(t *testing.T) {
	app, _, _ := doctorFixture(t)
	t.Setenv("DORO_API_KEY", "process-token")
	app.Getenv = mapEnv(map[string]string{
		"DORO_API_KEY":   "injected-token",
		"OPENAI_API_KEY": "demo", // Short placeholders must not hide public names.
	})
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("PATHEXT", ".EXE")
	for _, name := range []string{"demo.exe", "run-injected-token.exe"} {
		if err := os.WriteFile(filepath.Join(bin, name), nil, 0700); err != nil {
			t.Fatal(err)
		}
	}
	flags := DefaultCommonFlagsForMode(ModeMCP)
	flags.Presets = []string{"coding"}
	flags.CLI = []CLIDeclaration{
		{Command: "demo.exe", Description: "List injected-token", Aliases: []string{"alias-process-token"}, Keywords: []string{"tag-injected-token"}},
		{Command: "missing-public", Description: "Not installed"},
		{Command: "run-injected-token.exe", Description: "Hidden on PATH"},
		{Command: "missing-process-token", Description: "Hidden off PATH"},
	}
	// A package name is outside CLI metadata. It independently exercises
	// redaction when the shared task summary is rendered.
	flags.ModulesDir = t.TempDir()
	if err := os.WriteFile(filepath.Join(flags.ModulesDir, "pkg-injected-token.js"), nil, 0600); err != nil {
		t.Fatal(err)
	}

	res, err := app.buildModules(t.Context(), flags)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close()
	ops := make(map[string]mode.Operation)
	for _, item := range mode.Capabilities(res.Registry) {
		if item.Source == "cli" {
			ops[item.Name] = item.Operation
		}
	}
	if len(ops) != 2 || ops["demo.exe"].Status != "on_path" || ops["missing-public"].Status != "not_found" {
		t.Fatalf("expected one public CLI on PATH and one missing, got %d entries", len(ops))
	}
	public := ops["demo.exe"]
	if public.Summary != "List ***" || strings.Join(public.Keywords, ",") != "alias-***,tag-***" {
		t.Fatal("registered CLI metadata was not scrubbed")
	}
	summary := preset.CapabilitySummary(res.Registry, app.buildSecretScrubber().Redact)
	if strings.Contains(summary, "injected-token") || strings.Contains(summary, "process-token") || !strings.Contains(summary, "demo.exe") {
		t.Fatal("unexpected shared summary")
	}
	c, problem := app.readDoctorCapabilities(flags)
	if problem != "" || c.cli != 4 || c.onPath != 1 || c.missing != 1 || c.summaryBytes != len(summary) {
		t.Fatalf("doctor disagrees with MCP registration: %+v, problem %q, summary bytes %d", c, problem, len(summary))
	}
}

func TestDoctorChecksServerNamesBeforeHints(t *testing.T) {
	app, _, _ := doctorFixture(t)
	f := DefaultCommonFlagsForMode(ModeMCP)
	f.MCPServers = []string{"private=stdio:first", "private=stdio:second"}
	f.MCPHints = []MCPHint{{Server: "private", Tool: "lookup", Description: "stock"}}
	problem := app.doctorMCPSettings(f, MCPPoolFlags{})
	if !strings.Contains(problem, "unique") || strings.Contains(problem, "mcp_hints") || strings.Contains(problem, "private") {
		t.Fatalf("duplicate server reported as an unrelated failure: %q", problem)
	}
}
