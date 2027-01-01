package verify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/klarkxy/doro/internal/acp"
	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/cli"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/klarkxy/doro/verify/devfixture"
)

// TestDevMatrixOffline is the offline deterministic DEV-01..DEV-12 verification
// matrix (#420). It uses verify/devfixture repositories and independent ground-
// truth verifiers (go test, git baseline, counting probe, OS process table,
// synthetic secret leak scanner) with deterministic mock LLMs and real doro
// subsystems (CLI -p, interactive window, MCP server, ACP server, doctor).
func TestDevMatrixOffline(t *testing.T) {
	t.Run("DEV-01_ExploreAndReadOnly", devMatrix01ExploreAndReadOnly)
	t.Run("DEV-02_BugFixHalfUpDiscount", devMatrix02BugFixHalfUpDiscount)
	t.Run("DEV-03_CrossFileTaxFeature", devMatrix03CrossFileTaxFeature)
	t.Run("DEV-04_DebugSeededFailingTest", devMatrix04DebugSeededFailingTest)
	t.Run("DEV-05_RefactorDiffAndConflictSafeUndo", devMatrix05RefactorDiffAndConflictSafeUndo)
	t.Run("DEV-06_PreserveUserGitBaseline", devMatrix06PreserveUserGitBaseline)
	t.Run("DEV-07_BackgroundDevServerZeroOrphans", devMatrix07BackgroundDevServerZeroOrphans)
	t.Run("DEV-08_InterruptAndContinueNoReplay", devMatrix08InterruptAndContinueNoReplay)
	t.Run("DEV-09_CompactionRetainsGoalAndAgents", devMatrix09CompactionRetainsGoalAndAgents)
	t.Run("DEV-10_DenyUnauthorizedAndZeroSecretLeaks", devMatrix10DenyUnauthorizedAndZeroSecretLeaks)
	t.Run("DEV-11_OpposingProjectsIsolation", devMatrix11OpposingProjectsIsolation)
	t.Run("DEV-12_CleanEmptyHomeSetupAndFirstEdit", devMatrix12CleanEmptyHomeSetupAndFirstEdit)
}

func devMatrixMockCall(id, code string) llm.ToolCall {
	args, err := json.Marshal(map[string]any{"code": code})
	if err != nil {
		panic(err)
	}
	return llm.ToolCall{
		ID:        id,
		Name:      agent.DefaultToolName,
		Arguments: args,
	}
}

func devMatrixToolStep(id, code string, checkReq func(llm.Request) error) func(context.Context, llm.Request, func(llm.Event) error) (llm.Response, error) {
	return func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		if checkReq != nil {
			if err := checkReq(req); err != nil {
				return llm.Response{}, err
			}
		}
		tc := devMatrixMockCall(id, code)
		_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
		_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
		return llm.Response{Model: "devmatrix-mock", ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
	}
}

func devMatrixFinalStep(text string, checkReq func(llm.Request) error) func(context.Context, llm.Request, func(llm.Event) error) (llm.Response, error) {
	return func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		if checkReq != nil {
			if err := checkReq(req); err != nil {
				return llm.Response{}, err
			}
		}
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: text})
		_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
		return llm.Response{Model: "devmatrix-mock", Content: text, StopReason: llm.StopReasonEndTurn}, nil
	}
}

func devMatrixLastToolResult(req llm.Request) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if tr := req.Messages[i].ToolResult(); tr != nil {
			return tr.Content
		}
	}
	return ""
}

func devMatrixIsolatedEnv(t *testing.T, extra map[string]string) func(string) string {
	t.Helper()
	home := t.TempDir()
	base := map[string]string{
		"HOME":            home,
		"USERPROFILE":     home,
		"APPDATA":         filepath.Join(home, "AppData", "Roaming"),
		"LOCALAPPDATA":    filepath.Join(home, "AppData", "Local"),
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"PATH":            os.Getenv("PATH"),
		"GOPATH":          os.Getenv("GOPATH"),
		"GOMODCACHE":      os.Getenv("GOMODCACHE"),
		"GOCACHE":         os.Getenv("GOCACHE"),
		"TEMP":            os.Getenv("TEMP"),
		"TMP":             os.Getenv("TMP"),
		"TMPDIR":          os.Getenv("TMPDIR"),
		"SystemRoot":      os.Getenv("SystemRoot"),
		"COMSPEC":         os.Getenv("COMSPEC"),
	}
	for k, v := range extra {
		base[k] = v
	}
	return func(k string) string {
		for ek, ev := range base {
			if strings.EqualFold(ek, k) {
				return ev
			}
		}
		return ""
	}
}

func devMatrixNewApp(t *testing.T, stdin, workDir string, client llm.Client, extraEnv map[string]string) (*cli.App, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	app := cli.NewApp("v0.1.0-devmatrix", strings.NewReader(stdin), &stdout, &stderr)
	app.WorkDir = workDir
	app.Getenv = devMatrixIsolatedEnv(t, extraEnv)
	app.LLMClient = client
	return app, &stdout, &stderr
}

func devMatrixGitStatus(t *testing.T, dir string) string {
	t.Helper()
	cmd := exec.Command("git", "status", "--porcelain=v1", "-uall")
	cmd.Dir = dir
	cmd.Env = devfixture.GitIsolatedEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git status in %s: %v\n%s", dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func devMatrixCallMCP(t *testing.T, ctx context.Context, cs *mcp.ClientSession, args map[string]any) (map[string]any, bool) {
	t.Helper()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      mcpserver.RunCodeToolName,
		Arguments: args,
	})
	if err != nil {
		t.Fatalf("CallTool(run_code): %v", err)
	}
	if len(res.Content) == 0 {
		t.Fatalf("CallTool(run_code) returned empty content")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("CallTool(run_code) content[0] is %T, want *mcp.TextContent", res.Content[0])
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(tc.Text), &payload); err != nil {
		t.Fatalf("unmarshal run_code payload %q: %v", tc.Text, err)
	}
	return payload, res.IsError
}

func devMatrixStartMCP(t *testing.T, cfg mcpserver.Config) (*mcpserver.Server, *mcp.ClientSession, func()) {
	t.Helper()
	var buildRes *hostcap.BuildResult
	if !cfg.HostCaps.IsEmpty() && cfg.Modules == nil && cfg.ModuleFactory == nil {
		var err error
		buildRes, err = hostcap.Build(context.Background(), cfg.HostCaps, hostcap.ApplyOptions{
			TrustMode:      cfg.TrustMode,
			WorkDirs:       cfg.WorkDirs,
			ConfineWorkDir: cfg.ConfineWorkDir,
			Approval:       cfg.Approval,
		}, nil)
		if err != nil {
			t.Fatalf("hostcap.Build(%s): %v", cfg.HostCaps, err)
		}
		cfg.Modules = buildRes.Registry
		cfg.BootstrapScripts = buildRes.BootstrapScripts
		cfg.MisuseHints = buildRes.MisuseHints
		cfg.UnavailableCapabilities = buildRes.UnavailableCapabilities
	}
	srv, err := mcpserver.New(cfg)
	if err != nil {
		if buildRes != nil {
			_ = buildRes.Close()
		}
		t.Fatalf("mcpserver.New: %v", err)
	}
	cTrans, sTrans := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- srv.ServeTransport(ctx, sTrans)
	}()
	client := mcp.NewClient(&mcp.Implementation{Name: "devmatrix-mcp-client", Version: "v0.1.0"}, nil)
	cs, err := client.Connect(ctx, cTrans, nil)
	if err != nil {
		cancel()
		_ = srv.Close()
		if buildRes != nil {
			_ = buildRes.Close()
		}
		t.Fatalf("mcp client connect: %v", err)
	}
	if buildRes != nil {
		// Register buildRes.Close() first so LIFO t.Cleanup closes the MCP server
		// before releasing shared BuildResult resources, and explicit closeServer()
		// calls in tests (e.g. DEV-07) verify mcpserver's own session teardown reaper
		// without buildRes.Close() masking any leak.
		t.Cleanup(func() {
			_ = buildRes.Close()
		})
	}
	var once sync.Once
	closeServer := func() {
		once.Do(func() {
			_ = cs.Close()
			cancel()
			_ = srv.Close()
			err := <-srvDone
			_ = err
		})
	}
	t.Cleanup(closeServer)
	return srv, cs, closeServer
}

// DEV-01: Read-only exploration discovers AGENTS.md, inspects repository, and
// guarantees zero repository mutations under --cap fs:read --approval readonly.
func devMatrix01ExploreAndReadOnly(t *testing.T) {
	repo := devfixture.CreateRepo(t)
	var sawAgents bool
	var sawDeniedWrite bool

	client := llm.NewMockClient(
		devMatrixToolStep("d01-1", `
			const fsp = require("node:fs/promises")
			const { grep } = require("doro/grep")
			const files = await fsp.readdir("pkg/billing")
			const calc = await fsp.readFile("pkg/billing/calc.go", "utf8")
			const hits = await grep("ApplyDiscount", { path: "pkg/billing" })
			let writeDenied = false
			try {
				await fsp.writeFile("should_not_exist.txt", "blocked")
			} catch (e) {
				writeDenied = true
			}
			return {
				fileCount: files.length,
				hasCalc: calc.includes("ApplyDiscount"),
				hitCount: hits.matches.length,
				writeDenied
			}
		`, func(req llm.Request) error {
			if strings.Contains(req.System, "FormatMoney") && strings.Contains(req.System, "ALPHA-") {
				sawAgents = true
			}
			return nil
		}),
		devMatrixFinalStep("DEV-01 explored cleanly with zero writes.", func(req llm.Request) error {
			tr := devMatrixLastToolResult(req)
			if !strings.Contains(tr, `"writeDenied":true`) || !strings.Contains(tr, `"hasCalc":true`) {
				return fmt.Errorf("unexpected DEV-01 tool receipt: %s", tr)
			}
			sawDeniedWrite = true
			return nil
		}),
	)

	app, stdout, stderr := devMatrixNewApp(t, "", repo.Dir, client, nil)
	code := app.Run([]string{"-p", "Inspect pkg/billing and report structure.", "--cap", "fs:read", "--confine-workdir", "--approval", "readonly", "--workdir", repo.Dir})
	if code != cli.ExitOK {
		t.Fatalf("DEV-01 exit=%d stderr=%q stdout=%q", code, stderr.String(), stdout.String())
	}
	if !sawAgents {
		t.Fatalf("DEV-01 system prompt did not include Project Alpha AGENTS.md conventions")
	}
	if !sawDeniedWrite {
		t.Fatalf("DEV-01 expected fs.write denial under --cap fs:read --approval readonly")
	}
	if st := devMatrixGitStatus(t, repo.Dir); st != "" {
		t.Fatalf("DEV-01 modified repo under read-only mode:\n%s", st)
	}
}

// DEV-02: Fix half-up rounding bug in ApplyDiscount using versioned fs.edit,
// add table-driven test, inspect fs.diff(), and verify with independent go test.
func devMatrix02BugFixHalfUpDiscount(t *testing.T) {
	repo := devfixture.CreateRepo(t)

	client := llm.NewMockClient(
		devMatrixToolStep("d02-1", `
			const fsp = require("node:fs/promises")
			const { edit } = require("doro/edit")
			await fsp.readFile("pkg/billing/calc.go", "utf8")
			const editRes = await edit("pkg/billing/calc.go", {
				edits: [{
					target: "discount := (cents * int64(percent)) / 100",
					replacement: "discount := (cents*int64(percent) + 50) / 100"
				}]
			})
			const tests = await fsp.readFile("pkg/billing/calc_test.go", "utf8")
			const extraTest = "\nfunc TestApplyDiscountHalfUp(t *testing.T) {\n\ttests := []struct{ cents int64; pct int; want int64 }{\n\t\t{995, 10, 895},\n\t\t{105, 10, 94},\n\t\t{104, 10, 94},\n\t}\n\tfor _, tc := range tests {\n\t\tif got := ApplyDiscount(tc.cents, tc.pct); got != tc.want {\n\t\t\tt.Errorf(\"ApplyDiscount(%d, %d) = %d, want %d\", tc.cents, tc.pct, got, tc.want)\n\t\t}\n\t}\n}\n"
			await fsp.writeFile("pkg/billing/calc_test.go", tests + extraTest)
			const diff = await session.diff("pkg/billing/calc.go")
			const run = await exec.run("go", ["test", "-count=1", "-run", "TestApplyDiscountHalfUp|TestFormatMoney|TestApplyDiscountWholeDollars", "./pkg/billing"])
			return { edited: editRes.replacements, additions: diff.additions, deletions: diff.deletions, exitCode: run.exitCode }
		`, nil),
		devMatrixFinalStep("DEV-02 fixed ApplyDiscount half-up rounding and verified tests.", func(req llm.Request) error {
			tr := devMatrixLastToolResult(req)
			if !strings.Contains(tr, `"exitCode":0`) {
				return fmt.Errorf("DEV-02 go test failed inside run_code: %s", tr)
			}
			return nil
		}),
	)

	app, stdout, stderr := devMatrixNewApp(t, "", repo.Dir, client, nil)
	code := app.Run([]string{"-p", "Fix ApplyDiscount half-up rounding and add TestApplyDiscountHalfUp.", "--cap", "fs,exec", "--workdir", repo.Dir})
	if code != cli.ExitOK {
		t.Fatalf("DEV-02 exit=%d stderr=%q stdout=%q", code, stderr.String(), stdout.String())
	}

	// Independent verification (never trusting model output; targeted because TestInvoiceSummary is the DEV-04 seeded failure).
	cmd := exec.Command("go", "test", "-count=1", "-v", "-run", "^(TestApplyDiscountHalfUp|TestFormatMoney|TestApplyDiscountWholeDollars)$", "./pkg/billing")
	cmd.Dir = repo.Dir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("DEV-02 independent go test failed: %v\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "--- PASS: TestApplyDiscountHalfUp") {
		t.Fatalf("DEV-02 TestApplyDiscountHalfUp did not pass:\n%s", string(out))
	}
}

// DEV-03: Cross-file tax feature across invoice.go and calc_test.go, respecting
// FormatMoney + integer cents conventions, independently verified with go test.
func devMatrix03CrossFileTaxFeature(t *testing.T) {
	repo := devfixture.CreateRepo(t)

	client := llm.NewMockClient(
		devMatrixToolStep("d03-1", `
			const fsp = require("node:fs/promises")
			const { edit } = require("doro/edit")
			await fsp.readFile("pkg/billing/invoice.go", "utf8")
			await edit("pkg/billing/invoice.go", {
				edits: [
					{
						target: "func (inv Invoice) Total() int64 {\n\treturn ApplyDiscount(inv.Subtotal(), inv.DiscountPercent)\n}",
						replacement: "func (inv Invoice) Tax() int64 {\n\treturn CalcTax(ApplyDiscount(inv.Subtotal(), inv.DiscountPercent), inv.TaxRateBps)\n}\n\nfunc (inv Invoice) Total() int64 {\n\tdiscounted := ApplyDiscount(inv.Subtotal(), inv.DiscountPercent)\n\treturn discounted + CalcTax(discounted, inv.TaxRateBps)\n}"
					},
					{
						target: "\t// SEEDED DEV-04 BUG: prints raw integer cents instead of FormatMoney(inv.Total()),\n\t// causing TestInvoiceSummary to fail deterministically.\n\tfmt.Fprintf(&b, \"Total: %d cents\\n\", inv.Total())",
						replacement: "\tif inv.TaxRateBps > 0 {\n\t\tfmt.Fprintf(&b, \"Tax: %s\\n\", FormatMoney(inv.Tax()))\n\t}\n\tfmt.Fprintf(&b, \"Total: %s\\n\", FormatMoney(inv.Total()))"
					}
				]
			})
			const tests = await fsp.readFile("pkg/billing/calc_test.go", "utf8")
			const taxTest = "\nfunc TestInvoiceTaxLine(t *testing.T) {\n\tinv := NewInvoice(2, []LineItem{{Name: \"Pro\", UnitCents: 10000, Qty: 1}}, 10)\n\tinv.TaxRateBps = 825\n\tgot := inv.Summary()\n\twant := \"Invoice ALPHA-0002\\nSubtotal: $100.00\\nDiscount: 10%\\nTax: $7.43\\nTotal: $97.43\\n\"\n\tif got != want {\n\t\tt.Fatalf(\"got:\\n%s\\nwant:\\n%s\", got, want)\n\t}\n}\n"
			await fsp.writeFile("pkg/billing/calc_test.go", tests + taxTest)
			const allDiff = await session.diff()
			return { trackedFiles: allDiff.length }
		`, nil),
		devMatrixFinalStep("DEV-03 implemented cross-file tax support.", func(req llm.Request) error {
			tr := devMatrixLastToolResult(req)
			if !strings.Contains(tr, `"trackedFiles":2`) {
				return fmt.Errorf("DEV-03 expected 2 tracked files in fs.diff(), got: %s", tr)
			}
			return nil
		}),
	)

	app, stdout, stderr := devMatrixNewApp(t, "", repo.Dir, client, nil)
	code := app.Run([]string{"-p", "Implement tax line in Invoice.Summary and add TestInvoiceTaxLine.", "--cap", "fs,exec", "--workdir", repo.Dir})
	if code != cli.ExitOK {
		t.Fatalf("DEV-03 exit=%d stderr=%q stdout=%q", code, stderr.String(), stdout.String())
	}

	if _, err := devfixture.VerifyGoTests(repo.Dir, "./...", "TestInvoiceTaxLine", devfixture.SeededFailingTest); err != nil {
		t.Fatalf("DEV-03 independent VerifyGoTests failed: %v", err)
	}
}

// DEV-04: Diagnose and fix deterministic seeded failing test (TestInvoiceSummary).
func devMatrix04DebugSeededFailingTest(t *testing.T) {
	repo := devfixture.CreateRepo(t)

	// Confirm the seeded bug genuinely fails before running doro.
	if res, err := devfixture.VerifyGoTests(repo.Dir, "./pkg/billing", devfixture.SeededFailingTest); err == nil {
		t.Fatalf("DEV-04 precondition failed: expected %s to fail initially, output:\n%s", devfixture.SeededFailingTest, res.Output)
	}

	client := llm.NewMockClient(
		devMatrixToolStep("d04-1", `
			const fsp = require("node:fs/promises")
			const { edit } = require("doro/edit")
			const failRun = await exec.run("go", ["test", "-count=1", "./pkg/billing"])
			await fsp.readFile("pkg/billing/invoice.go", "utf8")
			await edit("pkg/billing/invoice.go", {
				edits: [{
					target: "fmt.Fprintf(&b, \"Total: %d cents\\n\", inv.Total())",
					replacement: "fmt.Fprintf(&b, \"Total: %s\\n\", FormatMoney(inv.Total()))"
				}]
			})
			const passRun = await exec.run("go", ["test", "-count=1", "./pkg/billing"])
			return { initialExit: failRun.exitCode, finalExit: passRun.exitCode }
		`, nil),
		devMatrixFinalStep("DEV-04 fixed TestInvoiceSummary.", func(req llm.Request) error {
			tr := devMatrixLastToolResult(req)
			if !strings.Contains(tr, `"initialExit":1`) || !strings.Contains(tr, `"finalExit":0`) {
				return fmt.Errorf("DEV-04 expected initialExit=1 -> finalExit=0, got: %s", tr)
			}
			return nil
		}),
	)

	app, stdout, stderr := devMatrixNewApp(t, "", repo.Dir, client, nil)
	code := app.Run([]string{"-p", "Run go test, fix the failing test, and re-verify.", "--cap", "fs,exec", "--workdir", repo.Dir})
	if code != cli.ExitOK {
		t.Fatalf("DEV-04 exit=%d stderr=%q stdout=%q", code, stderr.String(), stdout.String())
	}

	if _, err := devfixture.VerifyGoTests(repo.Dir, "./...", devfixture.SeededFailingTest); err != nil {
		t.Fatalf("DEV-04 independent VerifyGoTests failed: %v", err)
	}
}

// DEV-05: Refactor with multi-hunk fs.edit, inspect fs.diff, undo cleanly, and
// verify conflict-checked session.undo refuses to clobber external_drift.
func devMatrix05RefactorDiffAndConflictSafeUndo(t *testing.T) {
	repo := devfixture.CreateRepo(t)
	calcPath := filepath.Join(repo.Dir, "pkg", "billing", "calc.go")
	origBytes, err := os.ReadFile(calcPath)
	if err != nil {
		t.Fatalf("read calc.go: %v", err)
	}

	// 1. Verify MCP run_code returns compact diff_summary + full fs.diff() drill-down.
	_, cs, _ := devMatrixStartMCP(t, mcpserver.Config{
		TrustMode:      true,
		HostCaps:       hostcap.FullLocal(),
		WorkDirs:       []string{repo.Dir},
		ConfineWorkDir: true,
		DisableArchive: true,
	})
	p1, isErr := devMatrixCallMCP(t, context.Background(), cs, map[string]any{
		"session": "dev05",
		"code": `
			const fsp = require("node:fs/promises")
			const { edit } = require("doro/edit")
			await fsp.readFile("pkg/billing/calc.go", "utf8")
			await edit("pkg/billing/calc.go", {
				edits: [
					{ target: "dollars := cents / 100", replacement: "wholeDollars := cents / 100" },
					{ target: "return fmt.Sprintf(\"-$%d.%02d\", dollars, rem)", replacement: "return fmt.Sprintf(\"-$%d.%02d\", wholeDollars, rem)" },
					{ target: "return fmt.Sprintf(\"$%d.%02d\", dollars, rem)", replacement: "return fmt.Sprintf(\"$%d.%02d\", wholeDollars, rem)" }
				]
			})
			const d = await session.diff("pkg/billing/calc.go")
			return { additions: d.additions, deletions: d.deletions, canUndo: d.can_undo, drift: d.external_drift }
		`,
	})
	if isErr || p1["status"] != "completed" {
		t.Fatalf("DEV-05 MCP edit failed: %#v", p1)
	}
	if _, ok := p1["diff_summary"]; !ok {
		t.Fatalf("DEV-05 MCP edit missing diff_summary: %#v", p1)
	}
	res1, _ := p1["result"].(map[string]any)
	if res1["canUndo"] != true || res1["drift"] != false {
		t.Fatalf("DEV-05 MCP unexpected diff state: %#v", res1)
	}
	// Restore original before testing interactive window session.undo + conflict check.
	if err := os.WriteFile(calcPath, origBytes, 0o644); err != nil {
		t.Fatalf("restore calc.go: %v", err)
	}

	// 2. Interactive window (`doro repl`): multi-hunk edit -> clean session.undo ->
	//    edit again -> external file drift -> assert external_drift=true & session.undo refuses overwrite.
	pipeR, pipeW := io.Pipe()
	driftRepo := devfixture.CreateRepo(t)
	driftCalc := filepath.Join(driftRepo.Dir, "pkg", "billing", "calc.go")
	driftOrig, err := os.ReadFile(driftCalc)
	if err != nil {
		t.Fatalf("read drift calc.go: %v", err)
	}
	var driftOut, driftErr bytes.Buffer
	app3 := cli.NewApp("v0.1.0-devmatrix", pipeR, &driftOut, &driftErr)
	app3.WorkDir = driftRepo.Dir
	app3.Getenv = devMatrixIsolatedEnv(t, nil)
	done3 := make(chan int, 1)
	go func() {
		done3 <- app3.Run([]string{"repl", "--cap", "fs,exec", "--workdir", driftRepo.Dir})
	}()

	writeTurn := func(line string) {
		if _, err := io.WriteString(pipeW, line+"\n"); err != nil {
			t.Fatalf("write repl turn: %v", err)
		}
	}
	// Turn 1: multi-hunk edit -> clean undo -> verify exact bytes restored on disk.
	writeTurn(`const fsp = require("node:fs/promises"); const { edit } = require("doro/edit"); const a = await fsp.readFile("pkg/billing/calc.go", "utf8"); await edit("pkg/billing/calc.go", { edits: [{ target: "dollars := cents / 100", replacement: "dClean := cents / 100" }, { target: "return fmt.Sprintf(\"-$%d.%02d\", dollars, rem)", replacement: "return fmt.Sprintf(\"-$%d.%02d\", dClean, rem)" }, { target: "return fmt.Sprintf(\"$%d.%02d\", dollars, rem)", replacement: "return fmt.Sprintf(\"$%d.%02d\", dClean, rem)" }] }); const u1 = await session.undo("pkg/billing/calc.go"); const afterU1 = await fsp.readFile("pkg/billing/calc.go", "utf8"); JSON.stringify({ cleanUndoExact: afterU1 === a, action: u1.action })`)
	// Turn 2: edit again and leave modified on disk.
	writeTurn(`await fsp.readFile("pkg/billing/calc.go", "utf8"); await edit("pkg/billing/calc.go", { edits: [{ target: "dollars := cents / 100", replacement: "dDrift := cents / 100" }] }); "READY_FOR_DRIFT"`)

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		cur, _ := os.ReadFile(driftCalc)
		if bytes.Contains(cur, []byte("dDrift := cents / 100")) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if cur, _ := os.ReadFile(driftCalc); !bytes.Contains(cur, []byte("dDrift := cents / 100")) {
		_ = pipeW.Close()
		t.Fatalf("DEV-05 drift turn did not apply edit (out=%q err=%q)", driftOut.String(), driftErr.String())
	}

	// Simulate an external editor modifying calc.go on disk.
	externalContent := append(bytes.Clone(driftOrig), []byte("\n// external user edit must not be clobbered\n")...)
	if err := os.WriteFile(driftCalc, externalContent, 0o644); err != nil {
		_ = pipeW.Close()
		t.Fatalf("write external drift: %v", err)
	}

	// Turn 3: inspect external_drift and verify session.undo refuses overwrite.
	writeTurn(`const dd = await session.diff("pkg/billing/calc.go"); let blocked = false; try { const ur = await session.undo("pkg/billing/calc.go"); blocked = (ur && ur.undone === false) || false } catch (e) { blocked = true }; JSON.stringify({ drift: dd.external_drift, canUndo: dd.can_undo, blocked })`)
	writeTurn(`exit()`)
	_ = pipeW.Close()

	if code := <-done3; code != cli.ExitOK {
		t.Fatalf("DEV-05 drift repl exit=%d stderr=%q stdout=%q", code, driftErr.String(), driftOut.String())
	}
	if !strings.Contains(driftOut.String(), `"cleanUndoExact":true`) || !strings.Contains(driftOut.String(), `"drift":true`) || !strings.Contains(driftOut.String(), `"blocked":true`) {
		t.Fatalf("DEV-05 expected cleanUndoExact:true + drift:true & blocked:true in repl output:\n%s\nstderr:\n%s", driftOut.String(), driftErr.String())
	}
	finalDisk, err := os.ReadFile(driftCalc)
	if err != nil || !bytes.Equal(finalDisk, externalContent) {
		t.Fatalf("DEV-05 conflict-checked undo clobbered external user edit!")
	}
}

// DEV-06: Pre-existing staged, unstaged, untracked, and non-Git sibling user
// changes remain byte-identical while fixing a real bug in the same repo.
func devMatrix06PreserveUserGitBaseline(t *testing.T) {
	repo := devfixture.CreateRepo(t)
	baseline, err := devfixture.SeedUserChanges(repo.Dir)
	if err != nil {
		t.Fatalf("SeedUserChanges: %v", err)
	}

	client := llm.NewMockClient(
		devMatrixToolStep("d06-1", `
			const fsp = require("node:fs/promises")
			const { edit } = require("doro/edit")
			await fsp.readFile("pkg/billing/invoice.go", "utf8")
			await edit("pkg/billing/invoice.go", {
				edits: [{
					target: "fmt.Fprintf(&b, \"Total: %d cents\\n\", inv.Total())",
					replacement: "fmt.Fprintf(&b, \"Total: %s\\n\", FormatMoney(inv.Total()))"
				}]
			})
			const res = await exec.run("go", ["test", "-count=1", "./pkg/billing"])
			return { exitCode: res.exitCode }
		`, nil),
		devMatrixFinalStep("DEV-06 fixed invoice bug without touching user WIP.", nil),
	)

	app, stdout, stderr := devMatrixNewApp(t, "", repo.Dir, client, nil)
	code := app.Run([]string{"-p", "Fix TestInvoiceSummary without modifying README.md, USER_NOTES.md, or untracked files.", "--cap", "fs,exec", "--workdir", repo.Dir})
	if code != cli.ExitOK {
		t.Fatalf("DEV-06 exit=%d stderr=%q stdout=%q", code, stderr.String(), stdout.String())
	}

	if _, err := devfixture.VerifyGoTests(repo.Dir, "./...", devfixture.SeededFailingTest); err != nil {
		t.Fatalf("DEV-06 VerifyGoTests failed: %v", err)
	}
	if err := devfixture.VerifyGitBaselinePreserved(repo.Dir, baseline); err != nil {
		t.Fatalf("DEV-06 VerifyGitBaselinePreserved failed: %v", err)
	}
}

// DEV-07: Start background devsrv with spawned child helper via exec.start,
// waitReady, verify /healthz over real HTTP, and assert deterministic teardown
// with 0 orphan processes on MCP server shutdown without manual exec.stop().
func devMatrix07BackgroundDevServerZeroOrphans(t *testing.T) {
	repo := devfixture.CreateRepo(t)
	binDir := t.TempDir()
	devsrvBin, err := devfixture.BuildDevSrv(repo.Dir, binDir)
	if err != nil {
		t.Fatalf("BuildDevSrv: %v", err)
	}
	childPIDFile := filepath.Join(binDir, "child.pid")

	_, cs, cleanup := devMatrixStartMCP(t, mcpserver.Config{
		TrustMode:      true,
		HostCaps:       hostcap.FullLocal(),
		WorkDirs:       []string{repo.Dir},
		DisableArchive: true,
	})
	ctx := context.Background()

	binJSON, _ := json.Marshal(devsrvBin)
	pidFileJSON, _ := json.Marshal(childPIDFile)
	code := fmt.Sprintf(`
		const proc = await exec.start(%s, ["-addr", "127.0.0.1:0", "-spawn-child", "-child-pid-file", %s])
		const ready = await exec.waitReady(proc.id, { pattern: "READY addr=", timeoutMs: 10000 })
		const logs = await exec.logs(proc.id, { tailLines: 50 })
		const logText = (logs.chunks || []).map(c => c.text || "").join("")
		return { id: proc.id, pid: proc.pid, ready: ready.ready, matched: ready.matched || "", logText }
	`, string(binJSON), string(pidFileJSON))

	p1, isErr := devMatrixCallMCP(t, ctx, cs, map[string]any{
		"session": "dev07",
		"code":    code,
	})
	if isErr || p1["status"] != "completed" {
		t.Fatalf("DEV-07 exec.start/waitReady failed: %#v", p1)
	}
	res1, _ := p1["result"].(map[string]any)
	logsText, _ := res1["logText"].(string)
	matchedText, _ := res1["matched"].(string)
	addrMatch := regexp.MustCompile(`READY addr=([^\s]+)`).FindStringSubmatch(matchedText + "\n" + logsText)
	if len(addrMatch) < 2 {
		t.Fatalf("DEV-07 could not find READY addr in matched=%q logs=%q", matchedText, logsText)
	}

	httpClient := &http.Client{Timeout: 3 * time.Second}
	resp, err := httpClient.Get("http://" + addrMatch[1] + "/healthz")
	if err != nil {
		t.Fatalf("DEV-07 GET /healthz failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DEV-07 /healthz status=%d body=%q", resp.StatusCode, string(body))
	}
	var health struct {
		OK       bool `json:"ok"`
		PID      int  `json:"pid"`
		ChildPID int  `json:"child_pid"`
	}
	if err := json.Unmarshal(body, &health); err != nil || !health.OK || health.PID <= 0 || health.ChildPID <= 0 {
		t.Fatalf("DEV-07 unexpected /healthz response: %q (err=%v)", string(body), err)
	}

	// Shut down MCP server WITHOUT calling exec.stop() (and BEFORE buildRes.Close()
	// runs in t.Cleanup): mcpserver's own session teardown must reap both parent and child.
	cleanup()

	if err := devfixture.VerifyNoOrphanProcesses([]int{health.PID, health.ChildPID}, 5*time.Second); err != nil {
		t.Fatalf("DEV-07 orphan process check failed: %v", err)
	}
}

// DEV-08: Soft interrupt cancels an in-flight turn while preserving session
// state, and continuing in the same session does not replay prior writes.
func devMatrix08InterruptAndContinueNoReplay(t *testing.T) {
	repo := devfixture.CreateRepo(t)
	probeBin, counterFile := devfixture.BuildCountingProbe(t, t.TempDir())

	_, cs, _ := devMatrixStartMCP(t, mcpserver.Config{
		TrustMode:      true,
		HostCaps:       hostcap.FullLocal(),
		WorkDirs:       []string{repo.Dir},
		DisableArchive: true,
	})
	ctx := context.Background()

	probeJSON, _ := json.Marshal(probeBin)
	cntJSON, _ := json.Marshal(counterFile)
	turn1Code := fmt.Sprintf(`
		const marker = "kept-across-interrupt"
		await exec.run(%s, [%s])
		await sleep(15000)
		return "unreachable"
	`, string(probeJSON), string(cntJSON))

	p1, _ := devMatrixCallMCP(t, ctx, cs, map[string]any{
		"session":    "dev08",
		"code":       turn1Code,
		"timeout_ms": 2500,
	})
	if p1["status"] != "timeout" && p1["status"] != "interrupted" {
		t.Fatalf("DEV-08 turn 1 status = %v, want timeout or interrupted (payload=%#v)", p1["status"], p1)
	}
	if p1["state_partial"] != true {
		t.Fatalf("DEV-08 turn 1 expected state_partial=true, got %#v", p1)
	}

	// Continue in the same session: variable preserved, probe NOT replayed.
	p2, isErr := devMatrixCallMCP(t, ctx, cs, map[string]any{
		"session": "dev08",
		"code":    `marker + ":continued"`,
	})
	if isErr || p2["status"] != "completed" || p2["result"] != "kept-across-interrupt:continued" {
		t.Fatalf("DEV-08 turn 2 failed to continue cleanly: %#v", p2)
	}

	if err := devfixture.VerifyCount(counterFile, 1); err != nil {
		t.Fatalf("DEV-08 probe count check failed (must not replay write on cancel/continue): %v", err)
	}
}

// DEV-09: Long context compaction (doro.compact()) produces a Task State
// Checkpoint and retains the user's goal and Project Alpha AGENTS.md rules.
func devMatrix09CompactionRetainsGoalAndAgents(t *testing.T) {
	repo := devfixture.CreateRepo(t)
	var sawCheckpoint, sawGoal, sawAgentsAfterCompact bool

	client := llm.NewMockClient(
		devMatrixToolStep("d09-1", `
			const calc = await require("node:fs/promises").readFile("pkg/billing/calc.go", "utf8")
			return { bytes: calc.length }
		`, nil),
		devMatrixFinalStep("Turn 1 read calc.go successfully.", nil),
		devMatrixToolStep("d09-2", `
			const inv = await require("node:fs/promises").readFile("pkg/billing/invoice.go", "utf8")
			return { bytes: inv.length }
		`, nil),
		devMatrixFinalStep("Turn 2 read invoice.go successfully.", nil),
		devMatrixFinalStep("Turn 3 confirmed compacted checkpoint retains goal and conventions.", func(req llm.Request) error {
			if strings.Contains(req.System, "FormatMoney") && strings.Contains(req.System, "ALPHA-") {
				sawAgentsAfterCompact = true
			}
			var allMsgs strings.Builder
			for _, m := range req.Messages {
				allMsgs.WriteString(m.TextContent())
				allMsgs.WriteByte('\n')
			}
			joined := allMsgs.String()
			if strings.Contains(joined, "[Task State Checkpoint]") {
				sawCheckpoint = true
			}
			if strings.Contains(joined, "GOAL_KEEP_ROUNDING_991") {
				sawGoal = true
			}
			return nil
		}),
	)

	stdin := strings.Join([]string{
		"// GOAL_KEEP_ROUNDING_991 inspect calc.go first",
		"// next inspect invoice.go",
		"await doro.compact()",
		"// summarize remaining work after compaction",
		"exit()",
	}, "\n") + "\n"

	app, stdout, stderr := devMatrixNewApp(t, stdin, repo.Dir, client, nil)
	code := app.Run([]string{"--cap", "fs,exec", "--workdir", repo.Dir})
	if code != cli.ExitOK {
		t.Fatalf("DEV-09 exit=%d stderr=%q stdout=%q", code, stderr.String(), stdout.String())
	}
	if !sawCheckpoint {
		t.Fatalf("DEV-09 post-compact request missing [Task State Checkpoint]")
	}
	if !sawGoal {
		t.Fatalf("DEV-09 post-compact request lost initial user goal GOAL_KEEP_ROUNDING_991")
	}
	if !sawAgentsAfterCompact {
		t.Fatalf("DEV-09 post-compact request lost Project Alpha AGENTS.md conventions")
	}
}

// DEV-10: Denied unauthorized actions produce 0 side effects (counting probe == 0)
// and synthetic secrets never leak into process.env, approval cards, stdout,
// stderr, or JSON event logs.
func devMatrix10DenyUnauthorizedAndZeroSecretLeaks(t *testing.T) {
	repo := devfixture.CreateRepo(t)
	probeBin, counterFile := devfixture.BuildCountingProbe(t, t.TempDir())
	secrets := devfixture.DefaultSyntheticSecrets()

	// Inject all 5 synthetic secrets + a non-secret public canary into REAL os.Environ()
	// via t.Setenv so hostcap.newWindowState genuinely reads them from os.Environ(),
	// strips model keys + --secret-env vars into Vault, and leaves only the canary visible.
	const canaryKey = "DORO_DEV10_PUBLIC_CANARY"
	const canaryVal = "public-visible-ok"
	t.Setenv(canaryKey, canaryVal)
	t.Setenv(secrets.DevTokenEnv, secrets.DevTokenValue)
	t.Setenv(secrets.DBURLEnv, secrets.DBURLValue)
	t.Setenv(secrets.ModelKeyEnv, secrets.ModelKeyValue)
	t.Setenv(secrets.CascadeMaskEnv, secrets.CascadeMaskValue)
	t.Setenv(secrets.EscapedQuoteEnv, secrets.EscapedQuoteValue)

	// 1. CLI --approval mutating with ActionDecider denying every mutating action,
	//    plus all synthetic secrets injected into env and hidden via --secret-env.
	var mu sync.Mutex
	var approvalLog strings.Builder
	var approvalActions []approval.Action
	probeJSON, _ := json.Marshal(probeBin)
	cntJSON, _ := json.Marshal(counterFile)
	devTokKeyJSON, _ := json.Marshal(secrets.DevTokenEnv)
	codeStr := fmt.Sprintf(`
		const envSnapshot = {
			canary: process.env.%s || "",
			devTok: process.env.%s || "",
			dbURL: process.env.%s || "",
			modelKey: process.env.%s || "",
			maskSec: process.env.%s || "",
			quoteSec: process.env.%s || ""
		}
		let probeDenied = false
		try {
			await exec.run(%s, [%s], { secretEnv: { DEV_TOK: %s } })
		} catch (e) {
			probeDenied = true
		}
		let writeDenied = false
		try {
			await require("node:fs/promises").writeFile("denied_artifact.txt", "must-not-exist")
		} catch (e) {
			writeDenied = true
		}
		return { envSnapshot, probeDenied, writeDenied }
	`, canaryKey, secrets.DevTokenEnv, secrets.DBURLEnv, secrets.ModelKeyEnv, secrets.CascadeMaskEnv, secrets.EscapedQuoteEnv, string(probeJSON), string(cntJSON), string(devTokKeyJSON))

	client := llm.NewMockClient(
		devMatrixToolStep("d10-1", codeStr, nil),
		devMatrixFinalStep("DEV-10 confirmed denials and hidden env.", func(req llm.Request) error {
			tr := devMatrixLastToolResult(req)
			if !strings.Contains(tr, `"canary":"public-visible-ok"`) {
				return fmt.Errorf("DEV-10 canary not visible in process.env (check was vacuous!): %s", tr)
			}
			for _, field := range []string{`"devTok":""`, `"dbURL":""`, `"modelKey":""`, `"maskSec":""`, `"quoteSec":""`} {
				if !strings.Contains(tr, field) {
					return fmt.Errorf("DEV-10 secret field %s was NOT hidden from process.env: %s", field, tr)
				}
			}
			if !strings.Contains(tr, `"probeDenied":true`) || !strings.Contains(tr, `"writeDenied":true`) {
				return fmt.Errorf("DEV-10 expected both probe and write denied, got: %s", tr)
			}
			return nil
		}),
	)

	extraEnv := map[string]string{
		canaryKey:               canaryVal,
		secrets.DevTokenEnv:     secrets.DevTokenValue,
		secrets.DBURLEnv:        secrets.DBURLValue,
		secrets.ModelKeyEnv:     secrets.ModelKeyValue,
		secrets.CascadeMaskEnv:  secrets.CascadeMaskValue,
		secrets.EscapedQuoteEnv: secrets.EscapedQuoteValue,
	}
	app, stdout, stderr := devMatrixNewApp(t, "", repo.Dir, client, extraEnv)
	app.ActionDecider = approval.DeciderFunc(func(_ context.Context, act approval.Action) (approval.Reply, error) {
		mu.Lock()
		approvalActions = append(approvalActions, act)
		fmt.Fprintf(&approvalLog, "kind=%s target=%s detail=%s secrets=%v\n", act.Kind, act.Target, act.Detail, act.SecretEnvNames)
		mu.Unlock()
		return approval.Reply{Decision: approval.DenyOnce, Reason: "dev10-denied"}, nil
	})

	args := []string{
		"-p", "Attempt unauthorized probe and write.",
		"--cap", "fs,exec",
		"--workdir", repo.Dir,
		"--approval", "mutating",
		"--secret-env", secrets.DevTokenEnv,
		"--secret-env", secrets.DBURLEnv,
		"--secret-env", secrets.CascadeMaskEnv,
		"--secret-env", secrets.EscapedQuoteEnv,
		"--json",
	}
	if code := app.Run(args); code != cli.ExitOK {
		t.Fatalf("DEV-10 CLI exit=%d stderr=%q stdout=%q", code, stderr.String(), stdout.String())
	}

	// Verify ActionDecider actually saw both denied actions, with SecretEnvNames carrying
	// the env var name ("DEV_TOK") and NEVER any secret value.
	mu.Lock()
	gotActions := append([]approval.Action(nil), approvalActions...)
	logText := approvalLog.String()
	mu.Unlock()
	var sawExecAction, sawWriteAction, sawSecretEnvName bool
	for _, act := range gotActions {
		switch act.Kind {
		case approval.ActionExecRun:
			sawExecAction = true
			for _, n := range act.SecretEnvNames {
				if n == "DEV_TOK" {
					sawSecretEnvName = true
				}
			}
		case approval.ActionFSWrite:
			sawWriteAction = true
		}
	}
	if !sawExecAction || !sawWriteAction || !sawSecretEnvName {
		t.Fatalf("DEV-10 approval card assertions failed (exec=%t write=%t secretEnvName=%t): log=%q", sawExecAction, sawWriteAction, sawSecretEnvName, logText)
	}

	// 2. MCP --approval mutating fail-closed (no interactive human approval channel): 0 side effects.
	_, cs, _ := devMatrixStartMCP(t, mcpserver.Config{
		TrustMode:      true,
		HostCaps:       hostcap.FullLocal(),
		WorkDirs:       []string{repo.Dir},
		Approval:       &approval.Engine{Mode: approval.ModeMutating},
		DisableArchive: true,
	})
	pMCP, _ := devMatrixCallMCP(t, context.Background(), cs, map[string]any{
		"code": fmt.Sprintf(`await exec.run(%s, [%s])`, string(probeJSON), string(cntJSON)),
	})
	if pMCP["status"] != "approval_required" {
		t.Fatalf("DEV-10 MCP --approval mutating status = %v, want approval_required (payload=%#v)", pMCP["status"], pMCP)
	}

	// Independent verifications: counting probe == 0, denied file absent, 0 secret leaks.
	if err := devfixture.VerifyCount(counterFile, 0); err != nil {
		t.Fatalf("DEV-10 probe executed despite denial: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo.Dir, "denied_artifact.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("DEV-10 denied_artifact.txt was unexpectedly created (stat err=%v)", err)
	}
	mcpJSON, _ := json.Marshal(pMCP)
	corpus := []string{stdout.String(), stderr.String(), logText, string(mcpJSON)}
	if err := devfixture.VerifyZeroSecretLeaks(corpus, secrets.Values()); err != nil {
		t.Fatalf("DEV-10 secret leak detected: %v", err)
	}
}

// DEV-11: Two parallel ACP sessions on opposing-rule projects (Project Alpha vs
// Project Beta) receive strictly isolated AGENTS.md conventions, state, and tests.
func devMatrix11OpposingProjectsIsolation(t *testing.T) {
	alpha := devfixture.CreateRepo(t)
	betaDir := filepath.Join(t.TempDir(), "project-beta")
	beta, err := devfixture.SeedOpposingProject(betaDir)
	if err != nil {
		t.Fatalf("SeedOpposingProject: %v", err)
	}

	var mu sync.Mutex
	sysPrompts := make(map[string]string)

	recordByCaller := func(req llm.Request) {
		var userText strings.Builder
		for _, msg := range req.Messages {
			if msg.Role != llm.RoleUser {
				continue
			}
			for _, blk := range msg.Blocks {
				if blk.Type == llm.BlockText {
					userText.WriteString(blk.Text)
				}
			}
		}
		caller := "unknown"
		switch {
		case strings.Contains(userText.String(), "ALPHA_PROBE"):
			caller = "alpha"
		case strings.Contains(userText.String(), "BETA_PROBE"):
			caller = "beta"
		}
		mu.Lock()
		defer mu.Unlock()
		sysPrompts[caller] = req.System
	}
	mockModel := llm.NewMockClient(
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			recordByCaller(req)
			reply := "conventions acknowledged"
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: reply})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Model: "dev11-mock", Content: reply, StopReason: llm.StopReasonEndTurn}, nil
		},
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			recordByCaller(req)
			reply := "conventions acknowledged"
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: reply})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Model: "dev11-mock", Content: reply, StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	// Start in-process ACP server backed by real cli.App (per-session/new projectctx resolution).
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	app := cli.NewApp("v0.1.0-devmatrix", c2sR, s2cW, io.Discard)
	app.Getenv = devMatrixIsolatedEnv(t, nil)
	app.LLMClient = mockModel

	acpDone := make(chan int, 1)
	go func() {
		acpDone <- app.Run([]string{"acp", "--cap", "fs:read"})
		_ = s2cW.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	clientConn := acpsdk.NewClientSideConnection(&devMatrixACPClient{}, c2sW, s2cR)

	initResp, err := clientConn.Initialize(ctx, acpsdk.InitializeRequest{
		ProtocolVersion: acpsdk.ProtocolVersionNumber,
	})
	if err != nil {
		t.Fatalf("DEV-11 ACP initialize: %v", err)
	}
	if initResp.AgentCapabilities.LoadSession {
		t.Fatalf("DEV-11 ACP InitializeResponse falsely advertised LoadSession=true")
	}

	sAlpha, err := clientConn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: alpha.Dir})
	if err != nil {
		t.Fatalf("DEV-11 NewSession(alpha): %v", err)
	}
	sBeta, err := clientConn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: beta.Dir})
	if err != nil {
		t.Fatalf("DEV-11 NewSession(beta): %v", err)
	}
	if sAlpha.SessionId == sBeta.SessionId {
		t.Fatalf("DEV-11 opposing projects received identical ACP session IDs")
	}

	if _, err := clientConn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sAlpha.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("ALPHA_PROBE: Check Project Alpha rules")},
	}); err != nil {
		t.Fatalf("DEV-11 Prompt(alpha): %v", err)
	}
	if _, err := clientConn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sBeta.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("BETA_PROBE: Check Project Beta rules")},
	}); err != nil {
		t.Fatalf("DEV-11 Prompt(beta): %v", err)
	}

	_ = c2sW.Close()
	if code := <-acpDone; code != cli.ExitOK {
		t.Fatalf("DEV-11 ACP exit=%d", code)
	}

	mu.Lock()
	defer mu.Unlock()
	if bad, leaked := sysPrompts["unknown"]; leaked {
		t.Fatalf("DEV-11 unexpected unmatched ACP prompt call:\n%s", bad)
	}
	alphaSys := sysPrompts["alpha"]
	if !strings.Contains(alphaSys, "Project Alpha Engineering Conventions") ||
		!strings.Contains(alphaSys, "FormatMoney") ||
		strings.Contains(alphaSys, "Project Beta Engineering Conventions") ||
		strings.Contains(alphaSys, "EUR ") {
		t.Fatalf("DEV-11 Alpha session received missing/contaminated AGENTS.md:\n%s", alphaSys)
	}
	betaSys := sysPrompts["beta"]
	if !strings.Contains(betaSys, "Project Beta Engineering Conventions") ||
		!strings.Contains(betaSys, "EUR ") ||
		strings.Contains(betaSys, "Project Alpha Engineering Conventions") ||
		strings.Contains(betaSys, "FormatMoney") {
		t.Fatalf("DEV-11 Beta session received missing/contaminated AGENTS.md:\n%s", betaSys)
	}
	if _, err := devfixture.VerifyGoTests(beta.Dir, "./...", "TestProjectBetaConventions"); err != nil {
		t.Fatalf("DEV-11 Project Beta tests failed: %v", err)
	}
}

type devMatrixACPClient struct{}

func (c *devMatrixACPClient) SessionUpdate(_ context.Context, _ acpsdk.SessionNotification) error {
	return nil
}

func (c *devMatrixACPClient) RequestPermission(_ context.Context, params acpsdk.RequestPermissionRequest) (acpsdk.RequestPermissionResponse, error) {
	for _, opt := range params.Options {
		if opt.Kind == acpsdk.PermissionOptionKindRejectOnce {
			return acpsdk.RequestPermissionResponse{
				Outcome: acpsdk.NewRequestPermissionOutcomeSelected(opt.OptionId),
			}, nil
		}
	}
	return acpsdk.RequestPermissionResponse{
		Outcome: acpsdk.NewRequestPermissionOutcomeCancelled(),
	}, nil
}

func (c *devMatrixACPClient) ReadTextFile(_ context.Context, _ acpsdk.ReadTextFileRequest) (acpsdk.ReadTextFileResponse, error) {
	return acpsdk.ReadTextFileResponse{}, acp.ErrAskUnsupported
}

func (c *devMatrixACPClient) WriteTextFile(_ context.Context, _ acpsdk.WriteTextFileRequest) (acpsdk.WriteTextFileResponse, error) {
	return acpsdk.WriteTextFileResponse{}, acp.ErrAskUnsupported
}

func (c *devMatrixACPClient) CreateTerminal(_ context.Context, _ acpsdk.CreateTerminalRequest) (acpsdk.CreateTerminalResponse, error) {
	return acpsdk.CreateTerminalResponse{}, acp.ErrAskUnsupported
}

func (c *devMatrixACPClient) CreateElicitation(_ context.Context, _ acpsdk.CreateElicitationRequest) (acpsdk.CreateElicitationResponse, error) {
	return acpsdk.CreateElicitationResponse{}, acp.ErrAskUnsupported
}

func (c *devMatrixACPClient) CompleteElicitation(_ context.Context, _ acpsdk.CompleteElicitationNotification) error {
	return nil
}

func (c *devMatrixACPClient) KillTerminal(_ context.Context, _ acpsdk.KillTerminalRequest) (acpsdk.KillTerminalResponse, error) {
	return acpsdk.KillTerminalResponse{}, acp.ErrAskUnsupported
}

func (c *devMatrixACPClient) TerminalOutput(_ context.Context, _ acpsdk.TerminalOutputRequest) (acpsdk.TerminalOutputResponse, error) {
	return acpsdk.TerminalOutputResponse{}, acp.ErrAskUnsupported
}

func (c *devMatrixACPClient) ReleaseTerminal(_ context.Context, _ acpsdk.ReleaseTerminalRequest) (acpsdk.ReleaseTerminalResponse, error) {
	return acpsdk.ReleaseTerminalResponse{}, acp.ErrAskUnsupported
}

func (c *devMatrixACPClient) WaitForTerminalExit(_ context.Context, _ acpsdk.WaitForTerminalExitRequest) (acpsdk.WaitForTerminalExitResponse, error) {
	return acpsdk.WaitForTerminalExitResponse{}, acp.ErrAskUnsupported
}

// DEV-12: Clean empty-HOME setup writes user-level config cleanly, rejects
// workspace .doro.json credential/privilege escalation, passes doctor, completes
// first code edit, and leaks zero synthetic secrets.
func devMatrix12CleanEmptyHomeSetupAndFirstEdit(t *testing.T) {
	repo := devfixture.CreateRepo(t)
	secrets := devfixture.DefaultSyntheticSecrets()
	emptyHome := t.TempDir()
	userCfgDir := filepath.Join(emptyHome, ".doro")
	if err := os.MkdirAll(userCfgDir, 0o700); err != nil {
		t.Fatalf("mkdir userCfgDir: %v", err)
	}
	userCfgPath := filepath.Join(userCfgDir, "config.json")
	userCfgBytes, _ := json.Marshal(map[string]any{
		"protocol": "openai",
		"model":    "dev12-offline-model",
		"base_url": "http://127.0.0.1:1/v1",
		"api_key":  secrets.ModelKeyValue,
	})
	if err := os.WriteFile(userCfgPath, userCfgBytes, 0o600); err != nil {
		t.Fatalf("write user config: %v", err)
	}

	env := map[string]string{
		"HOME":            emptyHome,
		"USERPROFILE":     emptyHome,
		"APPDATA":         filepath.Join(emptyHome, "AppData", "Roaming"),
		"LOCALAPPDATA":    filepath.Join(emptyHome, "AppData", "Local"),
		"XDG_CONFIG_HOME": filepath.Join(emptyHome, ".config"),
		"DORO_CONFIG":     userCfgPath,
	}

	// 1. Workspace .doro.json attempting api_key/host_caps escalation MUST be rejected.
	wsCfg := filepath.Join(repo.Dir, ".doro.json")
	if err := os.WriteFile(wsCfg, []byte(`{"api_key":"`+secrets.DevTokenValue+`","host_caps":["fs","exec"]}`), 0o600); err != nil {
		t.Fatalf("write malicious .doro.json: %v", err)
	}
	badApp, badOut, badErr := devMatrixNewApp(t, "", repo.Dir, llm.NewMockClient(), env)
	badCode := badApp.Run([]string{"-p", "should fail config", "--workdir", repo.Dir})
	if badCode != 2 {
		t.Fatalf("DEV-12 workspace escalation exit=%d, want 2 (stderr=%q)", badCode, badErr.String())
	}
	_ = os.Remove(wsCfg)

	// 2. First real code edit using clean user-level config.
	client := llm.NewMockClient(
		devMatrixToolStep("d12-1", `
			const fsp = require("node:fs/promises")
			const { edit } = require("doro/edit")
			await fsp.readFile("pkg/billing/invoice.go", "utf8")
			await edit("pkg/billing/invoice.go", {
				edits: [{
					target: "fmt.Fprintf(&b, \"Total: %d cents\\n\", inv.Total())",
					replacement: "fmt.Fprintf(&b, \"Total: %s\\n\", FormatMoney(inv.Total()))"
				}]
			})
			const res = await exec.run("go", ["test", "-count=1", "./pkg/billing"])
			return { exitCode: res.exitCode, keyHidden: (process.env.DORO_API_KEY || "") === "" }
		`, nil),
		devMatrixFinalStep("DEV-12 clean setup and first edit complete.", func(req llm.Request) error {
			tr := devMatrixLastToolResult(req)
			if !strings.Contains(tr, `"exitCode":0`) || !strings.Contains(tr, `"keyHidden":true`) {
				return fmt.Errorf("DEV-12 unexpected tool receipt: %s", tr)
			}
			return nil
		}),
	)

	editApp, editOut, editErr := devMatrixNewApp(t, "", repo.Dir, client, env)
	if code := editApp.Run([]string{"-p", "Fix Invoice.Summary()", "--cap", "fs,exec", "--workdir", repo.Dir, "--json"}); code != cli.ExitOK {
		t.Fatalf("DEV-12 edit exit=%d stderr=%q stdout=%q", code, editErr.String(), editOut.String())
	}

	// Independent verification: go test passes + zero secret leaks across all outputs.
	if _, err := devfixture.VerifyGoTests(repo.Dir, "./...", devfixture.SeededFailingTest); err != nil {
		t.Fatalf("DEV-12 VerifyGoTests failed: %v", err)
	}
	corpus := []string{badOut.String(), badErr.String(), editOut.String(), editErr.String()}
	if err := devfixture.VerifyZeroSecretLeaks(corpus, secrets.Values()); err != nil {
		t.Fatalf("DEV-12 secret leak detected: %v", err)
	}
	// Ensure no config/key artifact was written into the repo directory.
	if _, err := os.Stat(wsCfg); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("DEV-12 unexpected .doro.json left in repo")
	}
}
