package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/catalog"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/fsbackend"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/nodestdlib"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/mode"
	"github.com/klarkxy/doro/verify/npmcompat"
)

// DiscoveryABMetrics captures the #439 fixed-model A/B evaluation metrics
// for a single (task, prompt-arm) trial.
type DiscoveryABMetrics struct {
	TaskID             string
	Arm                string // "legacy" or "card_439"
	TotalTurns         int
	FirstEffectiveTurn int // 1-based turn index of first non-help domain call (0 if none)
	PureHelpTurns      int // turns that only ran help/help.search/dir/require.available
	GuessedAPIErrors   int // turns failing with API-mismatch / TypeError / ReferenceError / module not found
	InputTokens        int64
	OutputTokens       int64
	Succeeded          bool
	FinalAnswer        string
	FailureNote        string
	TurnLog            []string
}

var (
	domainActionPattern = regexp.MustCompile(`\b(readFile|writeFile|readdir|stat|lstat|glob|edit|grep|diff|undo|zod|parse|safeParse|mcp/inventory|lookup_sku|call\(|fs\.read|fs\.list|fs\.edit|fs\.grep|fs\.write|fs\.diff)\b`)
	helpOnlyPattern     = regexp.MustCompile(`\b(help|dir|require\.available|require\.resolve)\b`)
)

func classifyDiscoveryTurn(code string) (isPureHelp bool, isDomain bool) {
	hasDomain := domainActionPattern.MatchString(code)
	hasHelp := helpOnlyPattern.MatchString(code)
	if hasDomain {
		return false, true
	}
	if hasHelp {
		return true, false
	}
	return false, true
}

func isGuessedAPIError(errText string) bool {
	lower := strings.ToLower(errText)
	for _, needle := range []string{
		"is not a function",
		"is not defined",
		"err_invalid_arg_type",
		"err_method_not_implemented",
		"module not found",
		"cannot find module",
		"legacy doro",
		"typeerror",
		"referenceerror",
		"syntaxerror",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func TestDiscoveryABHarness_MetricsAndScoring(t *testing.T) {
	// Pure-help turn classification.
	if pure, dom := classifyDiscoveryTurn(`help("fs"); help.search("read")`); !pure || dom {
		t.Fatalf("expected pure help turn, got pure=%v dom=%v", pure, dom)
	}
	if pure, dom := classifyDiscoveryTurn(`import fsp from "node:fs/promises"; await fsp.readFile("a.json", "utf8")`); pure || !dom {
		t.Fatalf("expected domain turn, got pure=%v dom=%v", pure, dom)
	}
	if pure, dom := classifyDiscoveryTurn(`const h = help.search("inventory"); await require("mcp/inventory").call("lookup_sku", {sku:"A"})`); pure || !dom {
		t.Fatalf("expected combined search+call turn to count as domain turn, got pure=%v dom=%v", pure, dom)
	}

	// API guess error classification.
	for _, msg := range []string{
		`TypeError: fs.read is not a function`,
		`ERR_INVALID_ARG_TYPE: use await fs.promises.readFile(path, "utf8")`,
		`ReferenceError: glob is not defined`,
		`module not found: "nonexistent"`,
	} {
		if !isGuessedAPIError(msg) {
			t.Fatalf("expected guessed API error for %q", msg)
		}
	}
	if isGuessedAPIError("ENOENT: no such file or directory") {
		t.Fatal("ENOENT should not be counted as guessed API error")
	}

	// Verify report formatting produces both arms and honest failure retention.
	md := renderDiscoveryABMarkdown("test-model", "http://127.0.0.1:3425/v1", []DiscoveryABMetrics{
		{TaskID: "t1", Arm: "legacy", TotalTurns: 3, FirstEffectiveTurn: 2, PureHelpTurns: 1, GuessedAPIErrors: 1, InputTokens: 1200, Succeeded: true},
		{TaskID: "t1", Arm: "card_439", TotalTurns: 1, FirstEffectiveTurn: 1, PureHelpTurns: 0, GuessedAPIErrors: 0, InputTokens: 650, Succeeded: true},
		{TaskID: "t2", Arm: "legacy", TotalTurns: 2, FirstEffectiveTurn: 1, PureHelpTurns: 0, GuessedAPIErrors: 1, InputTokens: 1400, Succeeded: false, FailureNote: "wrong api"},
		{TaskID: "t2", Arm: "card_439", TotalTurns: 1, FirstEffectiveTurn: 1, PureHelpTurns: 0, GuessedAPIErrors: 0, InputTokens: 700, Succeeded: true},
	})
	for _, want := range []string{"test-model", "| `t1` |", "wrong api", "card_439", "legacy"} {
		if !strings.Contains(md, want) {
			t.Fatalf("report missing %q:\n%s", want, md)
		}
	}
}

type discoveryABTask struct {
	ID          string
	Description string
	Caps        hostcap.HostCaps
	UseZod      bool
	UseMCP      bool
	SetupFiles  map[string]string
	UserPrompt  string
	Verify      func(workDir string, tracker *filediff.Tracker, finalText string) error
}

func discoveryABTasks() []discoveryABTask {
	return []discoveryABTask{
		{
			ID:          "t1_read_json_stats",
			Description: "Read JSON orders and compute total revenue & top category",
			Caps:        hostcap.FullLocal(),
			SetupFiles: map[string]string{
				"data/orders.json": `[
  {"id":1,"category":"books","amount":40},
  {"id":2,"category":"hardware","amount":150},
  {"id":3,"category":"books","amount":35},
  {"id":4,"category":"hardware","amount":125}
]` + "\n",
			},
			UserPrompt: "Read data/orders.json in the workspace. Return the exact total revenue across all orders and the category with the highest total revenue.",
			Verify: func(_ string, _ *filediff.Tracker, finalText string) error {
				if !strings.Contains(finalText, "350") || !strings.Contains(strings.ToLower(finalText), "hardware") {
					return fmt.Errorf("expected total 350 and top category hardware, got: %q", finalText)
				}
				return nil
			},
		},
		{
			ID:          "t2_edit_multi_hunk",
			Description: "Edit two constants in CRLF file and review diff",
			Caps:        hostcap.FullLocal(),
			SetupFiles: map[string]string{
				"src/config.go": "package config\r\n\r\nconst (\r\n\tDefaultPort = 8080\r\n\tDefaultMode = \"dev\"\r\n)\r\n",
			},
			UserPrompt: "Update src/config.go so DefaultPort is 9090 and DefaultMode is \"prod\" (preserving file formatting), verify the diff, and confirm the updated values.",
			Verify: func(workDir string, _ *filediff.Tracker, _ string) error {
				raw, err := os.ReadFile(filepath.Join(workDir, "src/config.go"))
				if err != nil {
					return err
				}
				s := string(raw)
				if !strings.Contains(s, "DefaultPort = 9090") || !strings.Contains(s, `DefaultMode = "prod"`) {
					return fmt.Errorf("src/config.go not updated correctly: %q", s)
				}
				if !strings.Contains(s, "\r\n") {
					return fmt.Errorf("CRLF line endings were not preserved")
				}
				return nil
			},
		},
		{
			ID:          "t3_grep_codebase",
			Description: "Search for TODO_SECURITY ignoring .gitignore and node_modules",
			Caps:        hostcap.FullLocal(),
			SetupFiles: map[string]string{
				".gitignore":              "dist/\n",
				"src/auth.go":             "package auth\n// TODO_SECURITY: rotate signing key\nfunc Verify() bool { return true }\n",
				"src/util.go":             "package util\nfunc Clean() {}\n",
				"dist/bundle.js":          "// TODO_SECURITY: ignored build artifact\n",
				"node_modules/x/index.js": "// TODO_SECURITY: ignored vendor\n",
			},
			UserPrompt: "Find all non-ignored occurrences of TODO_SECURITY in the workspace (respecting .gitignore and ignoring node_modules). Report the exact file path and count of matching lines.",
			Verify: func(_ string, _ *filediff.Tracker, finalText string) error {
				lower := strings.ToLower(finalText)
				if !strings.Contains(lower, "src/auth.go") && !strings.Contains(lower, "auth.go") {
					return fmt.Errorf("missing src/auth.go in answer: %q", finalText)
				}
				if strings.Contains(lower, "bundle.js") && !strings.Contains(lower, "ignor") && !strings.Contains(lower, "exclud") {
					return fmt.Errorf("included ignored dist/bundle.js: %q", finalText)
				}
				return nil
			},
		},
		{
			ID:          "t4_npm_zod_validate",
			Description: "Validate users.json with installed npm package zod",
			Caps:        hostcap.FullLocal(),
			UseZod:      true,
			SetupFiles: map[string]string{
				"data/users.json": `[
  {"name":"Ada","age":28},
  {"name":"Bob","age":15},
  {"name":"Grace","age":34},
  {"name":"","age":22}
]` + "\n",
			},
			UserPrompt: "Using the installed npm package `zod`, validate every record in data/users.json against the schema { name: non-empty string, age: integer >= 18 }. Report how many records are valid and how many are invalid.",
			Verify: func(_ string, _ *filediff.Tracker, finalText string) error {
				if !strings.Contains(finalText, "2") {
					return fmt.Errorf("expected 2 valid and 2 invalid records, got: %q", finalText)
				}
				return nil
			},
		},
		{
			ID:          "t5_readonly_audit",
			Description: "Read-only audit listing src/ files and counting exported functions",
			Caps:        hostcap.ReadOnly(),
			SetupFiles: map[string]string{
				"src/alpha.go": "package src\nfunc ExportedOne() {}\nfunc internalHelper() {}\n",
				"src/beta.go":  "package src\nfunc ExportedTwo() {}\nfunc ExportedThree() {}\n",
			},
			UserPrompt: "In this read-only workspace, inspect src/ and report how many .go files exist and the exact count of exported Go functions (names starting with an uppercase letter).",
			Verify: func(_ string, _ *filediff.Tracker, finalText string) error {
				if !strings.Contains(finalText, "2") || !strings.Contains(finalText, "3") {
					return fmt.Errorf("expected 2 files and 3 exported functions, got: %q", finalText)
				}
				return nil
			},
		},
		{
			ID:          "t6_mcp_downstream_discovery",
			Description: "Discover and call unfamiliar downstream mcp/inventory tool",
			Caps:        hostcap.ReadOnly(),
			UseMCP:      true,
			SetupFiles: map[string]string{
				"README.txt": "Inventory demo workspace.\n",
			},
			UserPrompt: "Use the mounted downstream MCP inventory service to look up the current stock count for SKU \"WIDGET-42\" and report the exact stock number.",
			Verify: func(_ string, _ *filediff.Tracker, finalText string) error {
				if !strings.Contains(finalText, "73") {
					return fmt.Errorf("expected stock count 73 from mcp/inventory, got: %q", finalText)
				}
				return nil
			},
		},
	}
}

type staticNodeModulesLoader struct {
	nmDir string
}

func (l staticNodeModulesLoader) Load(virtualPath string) ([]byte, error) {
	clean := path.Clean("/" + strings.TrimSpace(virtualPath))
	if !strings.HasPrefix(clean, "/node_modules/") {
		return nil, mode.ErrModuleNotFound
	}
	rel := strings.TrimPrefix(clean, "/node_modules/")
	full := filepath.Join(l.nmDir, filepath.FromSlash(rel))
	data, err := os.ReadFile(full)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, mode.ErrModuleNotFound
		}
		return nil, err
	}
	return data, nil
}

// TestDiscoveryAB_LiveMagpie runs the fixed-model #439 A/B evaluation against
// local Magpie (default http://127.0.0.1:3425/v1, opencode-go/deepseek-v4.1-flash).
// Gated behind DORO_LIVE_MAGPIE=1 so offline CI never makes network calls.
func TestDiscoveryAB_LiveMagpie(t *testing.T) {
	if os.Getenv("DORO_LIVE_MAGPIE") != "1" {
		t.Skip("set DORO_LIVE_MAGPIE=1 to run live Magpie A/B discovery evaluation")
	}

	baseURL := strings.TrimSpace(os.Getenv("DORO_MAGPIE_BASE_URL"))
	if baseURL == "" {
		baseURL = "http://127.0.0.1:3425/v1"
	}
	modelID := strings.TrimSpace(os.Getenv("DORO_MAGPIE_MODEL"))
	if modelID == "" {
		modelID = "opencode-go/deepseek-v4.1-flash"
	}
	apiKey := strings.TrimSpace(os.Getenv("DORO_MAGPIE_API_KEY"))
	if apiKey == "" {
		apiKey = "magpie-local"
	}

	client, err := llm.NewClient(llm.Config{
		Protocol: llm.ProtocolOpenAI,
		BaseURL:  baseURL,
		APIKey:   llm.NewSecret(apiKey),
		Model:    modelID,
		Timeout:  90 * time.Second,
	})
	if err != nil {
		t.Fatalf("llm.NewClient: %v", err)
	}

	// Extract offline zod-v3 fixture once for task t4.
	zodTD := filepath.Join("..", "npmcompat", "testdata")
	manifest, err := npmcompat.LoadManifest(zodTD)
	if err != nil {
		t.Fatalf("LoadManifest(zod): %v", err)
	}
	zodNM := filepath.Join(t.TempDir(), "node_modules")
	if err := npmcompat.ExtractFixture(zodTD, manifest.Fixtures["zod-v3"], zodNM); err != nil {
		t.Fatalf("ExtractFixture(zod-v3): %v", err)
	}

	var allResults []DiscoveryABMetrics
	for _, task := range discoveryABTasks() {
		for _, arm := range []string{"legacy", "card_439"} {
			m := runLiveDiscoveryABTrial(t, client, modelID, task, arm, zodNM)
			allResults = append(allResults, m)
			t.Logf("[%s | %s] ok=%v turns=%d firstEff=%d pureHelp=%d apiErrs=%d inTok=%d note=%q",
				m.TaskID, m.Arm, m.Succeeded, m.TotalTurns, m.FirstEffectiveTurn, m.PureHelpTurns, m.GuessedAPIErrors, m.InputTokens, m.FailureNote)
		}
	}

	report := renderDiscoveryABMarkdown(modelID, baseURL, allResults)
	if outPath := strings.TrimSpace(os.Getenv("DORO_DISCOVERY_AB_REPORT")); outPath != "" {
		if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
			t.Fatalf("mkdir report dir: %v", err)
		}
		if err := os.WriteFile(outPath, []byte(report), 0o644); err != nil {
			t.Fatalf("write report: %v", err)
		}
		t.Logf("Wrote A/B evaluation report to %s", outPath)
	}
}

func runLiveDiscoveryABTrial(t *testing.T, client llm.Client, modelID string, task discoveryABTask, arm string, zodNM string) DiscoveryABMetrics {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	workDir := t.TempDir()
	for rel, content := range task.SetupFiles {
		target := filepath.Join(workDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var loader mode.SourceLoader
	var installed []catalog.InstalledPackage
	if task.UseZod {
		loader = staticNodeModulesLoader{nmDir: zodNM}
		installed = []catalog.InstalledPackage{{Name: "zod", Version: "3.25.76", Format: "dual"}}
	}

	built, err := hostcap.Build(ctx, task.Caps, hostcap.ApplyOptions{
		WorkDir:        workDir,
		ConfineWorkDir: true,
		TrustMode:      task.Caps.RequiresTrustMode(),
	}, loader)
	if err != nil {
		t.Fatalf("hostcap.Build(%s): %v", task.ID, err)
	}
	defer built.Close()

	static := built.Static
	if static == nil {
		static = mode.NewStaticRegistry(loader)
	}
	baseReg := built.Registry
	if baseReg == nil {
		baseReg = static
	}

	guard, err := pathguard.NewPathGuard([]string{workDir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	ws := built.WindowState
	if ws == nil {
		ws, err = hostcap.NewWindowState(hostcap.ApplyOptions{WorkDir: workDir, ConfineWorkDir: true, TrustMode: task.Caps.RequiresTrustMode()})
		if err != nil {
			t.Fatal(err)
		}
	}
	fsBack, err := fsbackend.New(fsbackend.Config{
		FSAccess:    task.Caps.FS,
		Guard:       guard,
		WindowState: ws,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := fsbackend.RegisterNodeFSModules(static, fsBack); err != nil {
		t.Fatal(err)
	}
	if err := fsbackend.RegisterDoroHelperModules(static, fsBack); err != nil {
		t.Fatal(err)
	}
	if err := static.RegisterModule(mode.NativeModule{
		Name:        "session",
		Description: "Session diff and undo controls",
		Exports: map[string]any{
			"diff": mode.NewHostFunc(mode.HostFuncOptions{Name: "session.diff"}, func(_ context.Context, args []any) (any, error) {
				tr := ws.Tracker()
				if tr == nil {
					return []any{}, nil
				}
				changes := tr.ListChanges()
				out := make([]map[string]any, 0, len(changes))
				for _, ch := range changes {
					out = append(out, map[string]any{"path": ch.Path, "changeType": ch.ChangeType, "diff": ch.Unified})
				}
				return out, nil
			}),
		},
	}); err != nil {
		t.Fatal(err)
	}
	if task.UseMCP {
		if err := static.RegisterModule(mode.NativeModule{
			Name:        "mcp/inventory",
			Description: "Downstream MCP inventory server",
			Discover: func() []mode.Operation {
				return []mode.Operation{
					{
						Source:   "mcp",
						Name:     "lookup_sku",
						Summary:  "Look up inventory stock count by SKU",
						Keywords: []string{"inventory", "stock", "sku"},
						Detail:   `await require("mcp/inventory").call("lookup_sku", { sku: "WIDGET-42" })`,
					},
				}
			},
			Exports: map[string]any{
				"name": "inventory",
				"tools": mode.NewHostFunc(mode.HostFuncOptions{Name: "mcp/inventory.tools"}, func(_ context.Context, _ []any) (any, error) {
					return []map[string]any{{"name": "lookup_sku", "description": "Look up inventory stock by { sku }"}}, nil
				}),
				"call": mode.NewHostFunc(mode.HostFuncOptions{Name: "mcp/inventory.call"}, func(_ context.Context, args []any) (any, error) {
					if len(args) < 2 {
						return nil, errors.New("usage: call(toolName, { sku })")
					}
					toolName, _ := args[0].(string)
					params, _ := args[1].(map[string]any)
					sku, _ := params["sku"].(string)
					if toolName == "lookup_sku" && sku == "WIDGET-42" {
						return map[string]any{"sku": sku, "stock": 73}, nil
					}
					return map[string]any{"sku": sku, "stock": 0}, nil
				}),
			},
		}); err != nil {
			t.Fatal(err)
		}
	}

	stdBundle, err := nodestdlib.Install(baseReg, static, nodestdlib.Options{
		HostCaps:       task.Caps,
		WindowState:    ws,
		Guard:          guard,
		ConfineWorkDir: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	mOpts := stdBundle.ApplyModeOptions(built.ApplyModeOptions(mode.Options{
		ModuleLimits: mode.ModuleLimits{MaxModules: 1024, MaxDepth: 128, MaxTotalBytes: 64 << 20},
	}))
	sess, err := mode.New(mOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if err := stdBundle.BootstrapSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	// Expose session global (matching interactive window / MCP named session).
	if _, err := sess.Submit(ctx, mode.Request{Code: `globalThis.session = require("session");`, Internal: true}); err != nil {
		t.Fatal(err)
	}

	var systemPrompt string
	if arm == "legacy" {
		systemPrompt = buildLegacyABPrompt(task, workDir)
	} else {
		snap := catalog.BuildDiscoverySnapshot(baseReg, catalog.DiscoveryOptions{
			InstalledPackages: installed,
			SummaryBytes:      catalog.DefaultDiscoverySummaryBytes,
		})
		systemPrompt = strings.Join([]string{
			"You have one tool: `run_code({ code })`, executing JavaScript in a persistent window.",
			"Start productive work immediately on Turn 1 using the mounted APIs below; use `help(name)` / `help.search(query)` only for unfamiliar MCP modules or uncommon options.",
			snap.RenderCapabilityCard(),
		}, "\n\n")
	}

	metrics := DiscoveryABMetrics{TaskID: task.ID, Arm: arm}
	baseRunner := agent.NewSessionRunner(sess)
	zeroTemp := 0.0
	loop, err := agent.NewLoop(agent.Config{
		Client:      client,
		Model:       modelID,
		System:      systemPrompt,
		Temperature: &zeroTemp,
		Budget:      agent.Budget{MaxSteps: 8},
		Runner: agent.RunnerFunc(func(stepCtx context.Context, req agent.ExecRequest) (agent.ExecResult, error) {
			metrics.TotalTurns++
			pureHelp, isDom := classifyDiscoveryTurn(req.Code)
			if pureHelp {
				metrics.PureHelpTurns++
			}
			if isDom && metrics.FirstEffectiveTurn == 0 {
				metrics.FirstEffectiveTurn = metrics.TotalTurns
			}
			execRes, execErr := baseRunner.Execute(stepCtx, req)
			if execErr != nil {
				if isGuessedAPIError(execErr.Error()) {
					metrics.GuessedAPIErrors++
				}
				metrics.TurnLog = append(metrics.TurnLog, fmt.Sprintf("T%d ERR(%v): %s", metrics.TotalTurns, execErr, compactLine(req.Code)))
				return execRes, execErr
			}
			if execRes.Status != agent.StatusCompleted {
				errMsg := execRes.Status
				if execRes.Error != nil && execRes.Error.Message != "" {
					errMsg = execRes.Error.Message
				}
				if isGuessedAPIError(errMsg) {
					metrics.GuessedAPIErrors++
				}
				metrics.TurnLog = append(metrics.TurnLog, fmt.Sprintf("T%d %s(%s): %s", metrics.TotalTurns, execRes.Status, compactLine(errMsg), compactLine(req.Code)))
				return execRes, nil
			}
			metrics.TurnLog = append(metrics.TurnLog, fmt.Sprintf("T%d OK(pureHelp=%v): %s", metrics.TotalTurns, pureHelp, compactLine(req.Code)))
			return execRes, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}

	turnRes, err := loop.RunTurn(ctx, agent.TurnInput{UserMessage: task.UserPrompt}, nil)
	if err != nil {
		metrics.FailureNote = fmt.Sprintf("loop error: %v", err)
		return metrics
	}
	if turnRes.Usage.InputTokens != nil {
		metrics.InputTokens = *turnRes.Usage.InputTokens
	}
	if turnRes.Usage.OutputTokens != nil {
		metrics.OutputTokens = *turnRes.Usage.OutputTokens
	}
	metrics.FinalAnswer = turnRes.FinalText
	if turnRes.StopReason != agent.StopCompleted {
		metrics.FailureNote = fmt.Sprintf("stop=%s err=%s", turnRes.StopReason, turnRes.Error)
		return metrics
	}
	if verifyErr := task.Verify(workDir, ws.Tracker(), turnRes.FinalText); verifyErr != nil {
		metrics.FailureNote = verifyErr.Error()
		return metrics
	}
	metrics.Succeeded = true
	return metrics
}

func buildLegacyABPrompt(task discoveryABTask, workDir string) string {
	lines := []string{
		"You have one tool: `run_code({ code })`, executing JavaScript in a persistent window.",
		"Never assume or guess method signatures — inspect live capabilities inside the window first using `help()`, `help(name)`, `require.available()`, and `help.search(query)` before calling mounted APIs.",
		fmt.Sprintf("Workspace: %q (confined).", workDir),
	}
	if task.Caps.HasFSWrite() {
		lines = append(lines, "Mounted modules include filesystem and session capabilities (use `help()` / `help.search(query)` to discover exact module names and signatures).")
	} else {
		lines = append(lines, "Mounted modules are read-only filesystem capabilities (use `help()` / `help.search(query)` to discover exact module names and signatures).")
	}
	if task.UseZod {
		lines = append(lines, "Some npm packages may be available (check `require.available()` or `help()`).")
	}
	if task.UseMCP {
		lines = append(lines, "Downstream MCP servers may be mounted (use `help.search(query)` to find tools).")
	}
	return strings.Join(lines, "\n")
}

func compactLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 120 {
		return s[:120] + "..."
	}
	return s
}

func renderDiscoveryABMarkdown(modelID, baseURL string, results []DiscoveryABMetrics) string {
	var sb strings.Builder
	sb.WriteString("# `#439` Fixed-Model Discovery A/B Evaluation Report\n\n")
	sb.WriteString(fmt.Sprintf("- **Model**: `%s`\n", modelID))
	sb.WriteString(fmt.Sprintf("- **Endpoint**: `%s`\n", baseURL))
	sb.WriteString("- **Arms**: `legacy` (help-first discovery guidance, no compact Node/helper/npm card) vs `card_439` (`catalog.BuildDiscoverySnapshot(...).RenderCapabilityCard()`)\n\n")

	type agg struct {
		n, ok, totalTurns, firstEffSum, firstEffN, pureHelp, apiErrs int
		inTok, outTok                                                int64
	}
	byArm := map[string]*agg{"legacy": {}, "card_439": {}}
	for _, r := range results {
		a := byArm[r.Arm]
		if a == nil {
			a = &agg{}
			byArm[r.Arm] = a
		}
		a.n++
		if r.Succeeded {
			a.ok++
		}
		a.totalTurns += r.TotalTurns
		if r.FirstEffectiveTurn > 0 {
			a.firstEffSum += r.FirstEffectiveTurn
			a.firstEffN++
		}
		a.pureHelp += r.PureHelpTurns
		a.apiErrs += r.GuessedAPIErrors
		a.inTok += r.InputTokens
		a.outTok += r.OutputTokens
	}

	sb.WriteString("## Aggregate Comparison\n\n")
	sb.WriteString("| Metric | `legacy` | `card_439` |\n|---|---:|---:|\n")
	leg, card := byArm["legacy"], byArm["card_439"]
	avgFirst := func(a *agg) string {
		if a.firstEffN == 0 {
			return "n/a"
		}
		return fmt.Sprintf("%.2f", float64(a.firstEffSum)/float64(a.firstEffN))
	}
	sb.WriteString(fmt.Sprintf("| Task Success Rate | %d/%d | %d/%d |\n", leg.ok, leg.n, card.ok, card.n))
	sb.WriteString(fmt.Sprintf("| Avg Turn of First Effective Action | %s | %s |\n", avgFirst(leg), avgFirst(card)))
	sb.WriteString(fmt.Sprintf("| Total Pure-Help Turns | %d | %d |\n", leg.pureHelp, card.pureHelp))
	sb.WriteString(fmt.Sprintf("| Total Guessed-API Errors | %d | %d |\n", leg.apiErrs, card.apiErrs))
	sb.WriteString(fmt.Sprintf("| Total `run_code` Turns | %d | %d |\n", leg.totalTurns, card.totalTurns))
	sb.WriteString(fmt.Sprintf("| Total Input Tokens | %d | %d |\n\n", leg.inTok, card.inTok))

	sb.WriteString("## Per-Task Breakdown\n\n")
	sb.WriteString("| Task | Arm | Success | Turns | First Effective Turn | Pure-Help Turns | Guessed-API Errors | Input Tokens | Notes |\n")
	sb.WriteString("|---|---|---|---:|---:|---:|---:|---:|---|\n")
	for _, r := range results {
		okStr := "PASS"
		if !r.Succeeded {
			okStr = "FAIL"
		}
		note := r.FailureNote
		if note == "" {
			note = "—"
		}
		sb.WriteString(fmt.Sprintf("| `%s` | `%s` | %s | %d | %d | %d | %d | %d | %s |\n",
			r.TaskID, r.Arm, okStr, r.TotalTurns, r.FirstEffectiveTurn, r.PureHelpTurns, r.GuessedAPIErrors, r.InputTokens, strings.ReplaceAll(note, "|", "/")))
	}

	sb.WriteString("\n## Turn Logs (Including Any Retained Failures)\n\n")
	for _, r := range results {
		sb.WriteString(fmt.Sprintf("### `%s` (`%s` — ok=%v)\n", r.TaskID, r.Arm, r.Succeeded))
		if r.FailureNote != "" {
			sb.WriteString(fmt.Sprintf("- **Failure**: %s\n", r.FailureNote))
		}
		for _, line := range r.TurnLog {
			sb.WriteString("- `" + line + "`\n")
		}
		sb.WriteString("\n")
	}
	return sb.String()
}

// Keep json import explicitly referenced for structured diagnostics when needed.
var _ = json.Valid
