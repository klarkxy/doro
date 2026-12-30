package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/mcpbridge"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestMain lets tests re-invoke the compiled test binary as cross-platform
// subprocess helpers (background process trees, stdio downstream MCP servers,
// counting probes, and a real stdio mcpserver) with zero shell dependencies.
func TestMain(m *testing.M) {
	if os.Getenv("DORO_W3_HELPER") != "" {
		runWave3Helper(os.Getenv("DORO_W3_HELPER"))
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runWave3Helper(kind string) {
	switch kind {
	case "bg-parent":
		// Spawn a long-lived grandchild process and print both PIDs so tests
		// verify the entire OS process tree is reaped (0 orphans).
		exe, err := os.Executable()
		if err != nil {
			os.Exit(2)
		}
		grand := exec.Command(exe)
		grand.Env = append(os.Environ(), "DORO_W3_HELPER=bg-grandchild")
		if err := grand.Start(); err != nil {
			os.Exit(3)
		}
		fmt.Printf("READY pid=%d child_pid=%d\n", os.Getpid(), grand.Process.Pid)
		_ = os.Stdout.Sync()
		time.Sleep(60 * time.Second)
		_ = grand.Process.Kill()
		_ = grand.Wait()

	case "bg-grandchild":
		time.Sleep(60 * time.Second)

	case "count-probe":
		counterPath := os.Getenv("DORO_W3_COUNTER")
		if counterPath != "" {
			if f, err := os.OpenFile(counterPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
				_, _ = f.WriteString("1\n")
				_ = f.Close()
			}
		}
		fmt.Println("counted")

	case "downstream-healthy":
		writeHelperPID(os.Getenv("DORO_W3_PIDFILE"))
		counterPath := os.Getenv("DORO_W3_COUNTER")
		srv := mcp.NewServer(&mcp.Implementation{Name: "healthy-peer", Version: "1.0.0"}, nil)
		mcp.AddTool(srv, &mcp.Tool{Name: "ping", Description: "Healthy ping tool"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ map[string]any) (*mcp.CallToolResult, map[string]any, error) {
			return nil, map[string]any{"source": "healthy", "ok": true}, nil
		})
		mcp.AddTool(srv, &mcp.Tool{Name: "mutate", Description: "Healthy counting mutator"}, func(ctx context.Context, _ *mcp.CallToolRequest, in map[string]any) (*mcp.CallToolResult, map[string]any, error) {
			if counterPath != "" {
				if f, err := os.OpenFile(counterPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
					_, _ = f.WriteString("1\n")
					_ = f.Close()
				}
			}
			return nil, map[string]any{"source": "healthy", "mutated": true, "echo": in["val"]}, nil
		})
		_ = srv.Run(context.Background(), &mcp.StdioTransport{})

	case "downstream-flaky":
		writeHelperPID(os.Getenv("DORO_W3_PIDFILE"))
		counterPath := os.Getenv("DORO_W3_COUNTER")
		srv := mcp.NewServer(&mcp.Implementation{Name: "flaky-peer", Version: "1.0.0"}, nil)
		mcp.AddTool(srv, &mcp.Tool{Name: "crash_after_count", Description: "Counts once then crashes abruptly"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ map[string]any) (*mcp.CallToolResult, map[string]any, error) {
			if counterPath != "" {
				if f, err := os.OpenFile(counterPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
					_, _ = f.WriteString("1\n")
					_ = f.Close()
				}
			}
			os.Exit(1)
			return nil, nil, nil
		})
		mcp.AddTool(srv, &mcp.Tool{Name: "hang", Description: "Counts once then hangs"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ map[string]any) (*mcp.CallToolResult, map[string]any, error) {
			if counterPath != "" {
				if f, err := os.OpenFile(counterPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
					_, _ = f.WriteString("1\n")
					_ = f.Close()
				}
			}
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-time.After(30 * time.Second):
				return nil, map[string]any{"done": true}, nil
			}
		})
		_ = srv.Run(context.Background(), &mcp.StdioTransport{})

	case "downstream-bad-startup":
		fmt.Fprintln(os.Stdout, "not-valid-mcp-json-startup-failure")
		os.Exit(1)

	case "mcp-stdio-server":
		srv, err := New(Config{
			Version:        "v0.1.0-stdio-test",
			TrustMode:      true,
			DisableArchive: true,
			DisableReaper:  true,
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		if err := srv.Serve(context.Background()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
}

func writeHelperPID(path string) {
	if path == "" {
		return
	}
	_ = os.WriteFile(path, []byte(strconv.Itoa(os.Getpid())), 0o600)
}

func readHelperPID(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if err == nil && strings.TrimSpace(string(raw)) != "" {
			pid, pErr := strconv.Atoi(strings.TrimSpace(string(raw)))
			if pErr == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for helper pid file %s", path)
	return 0
}

func readCountLines(path string) int {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n := 0
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

func waitProcessDead(t *testing.T, pid int, label string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !isProcessAlive(pid) {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("orphan process leaked: %s (pid=%d) is still alive after teardown", label, pid)
}

func TestWave3_RunCodeReceiptsDiffSummaryAndFSDiffDrillDown(t *testing.T) {
	ws := t.TempDir()
	const synthSecret = "sk-w3-receipt-secret-998877"
	scrubber := secrets.NewSecretScrubber(synthSecret)

	buildRes, err := hostcap.Build(t.Context(), hostcap.FullLocal(), hostcap.ApplyOptions{
		TrustMode:      true,
		WorkDir:        ws,
		ConfineWorkDir: true,
		SecretValues:   []string{synthSecret},
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer buildRes.Close()

	srv, err := New(Config{
		TrustMode:        true,
		HostCaps:         hostcap.FullLocal(),
		Modules:          buildRes.Registry,
		BootstrapScripts: buildRes.BootstrapScripts,
		WorkDirs:         []string{ws},
		ConfineWorkDir:   true,
		DisableArchive:   true,
		DisableReaper:    true,
		Secrets:          scrubber,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cs, wire, closeClient := connectTestClient(t, srv)
	defer closeClient()

	// Turn 1: pure JS produces NO receipts and NO diff_summary.
	res0, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "dev", "code": "21 * 2"},
	})
	if err != nil || res0.IsError {
		t.Fatalf("pure JS turn failed: err=%v res=%+v", err, res0)
	}
	out0 := decodeRunCodeOutput(t, res0)
	if out0.Receipts != nil || out0.DiffSummary != nil {
		t.Fatalf("pure JS turn should omit receipts/diff_summary, got receipts=%+v diff=%+v", out0.Receipts, out0.DiffSummary)
	}

	// Turn 2: node:fs/promises writeFile + doro/edit + readFile populates bounded, redacted Receipts and compact DiffSummary.
	res1, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "dev",
			"code": `
const fsp = require("node:fs/promises");
const { edit } = require("doro/edit");
await fsp.writeFile("app.txt", "line1\nline2\n", "utf8");
await edit("app.txt", { target: "line2", replacement: "line2-updated" });
await fsp.readFile("app.txt", "utf8");
`,
		},
	})
	if err != nil || res1.IsError {
		t.Fatalf("mutation turn failed: err=%v res=%+v", err, res1)
	}
	out1 := decodeRunCodeOutput(t, res1)
	if out1.Receipts == nil || out1.Receipts.Total != 3 || out1.Receipts.Completed != 3 || out1.Receipts.Denied != 0 {
		t.Fatalf("unexpected receipts summary: %+v", out1.Receipts)
	}
	if out1.DiffSummary == nil || out1.DiffSummary.TotalFiles != 1 || len(out1.DiffSummary.Files) != 1 {
		t.Fatalf("unexpected diff_summary: %+v", out1.DiffSummary)
	}
	f0 := out1.DiffSummary.Files[0]
	if f0.Path != "app.txt" || f0.ChangeType != "created" || f0.Additions <= 0 {
		t.Fatalf("unexpected diff_summary file entry: %+v", f0)
	}
	if !strings.Contains(out1.DiffSummary.DrillDownHint, "session.diff(path)") {
		t.Fatalf("diff_summary missing session.diff drill-down hint: %q", out1.DiffSummary.DrillDownHint)
	}

	// Turn 3: Drill down into full bounded unified diff via `await session.diff("app.txt")`.
	res2, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "dev",
			"code":    `await session.diff("app.txt")`,
		},
	})
	if err != nil || res2.IsError {
		t.Fatalf("session.diff drill-down failed: err=%v res=%+v", err, res2)
	}
	out2 := decodeRunCodeOutput(t, res2)
	diffObj, ok := out2.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected object from session.diff, got %T: %#v", out2.Result, out2.Result)
	}
	unified, _ := diffObj["unified"].(string)
	if !strings.Contains(unified, "+line2-updated") {
		t.Fatalf("session.diff unified diff missing updated line: %q", unified)
	}

	// Turn 4: Secret redaction in receipts & diff_summary (attempt reading a missing path containing secret).
	res3, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "dev",
			"code":    fmt.Sprintf(`try { await require("node:fs/promises").readFile(%q, "utf8"); } catch (e) { return e.message; }`, "missing-"+synthSecret+".txt"),
		},
	})
	if err != nil || res3.IsError {
		t.Fatalf("redaction turn failed: err=%v res=%+v", err, res3)
	}
	rawOut3, _ := json.Marshal(decodeRunCodeOutput(t, res3))
	if strings.Contains(string(rawOut3), synthSecret) {
		t.Fatalf("secret leaked in receipts/output JSON: %s", string(rawOut3))
	}

	// Egress byte budget test: many mutations under small MaxResultBytes must cap Receipts & DiffSummary cleanly.
	smallSrv, err := New(Config{
		TrustMode:        true,
		HostCaps:         hostcap.FullLocal(),
		Modules:          buildRes.Registry,
		BootstrapScripts: buildRes.BootstrapScripts,
		WorkDirs:         []string{ws},
		ConfineWorkDir:   true,
		DisableArchive:   true,
		DisableReaper:    true,
		MaxResultBytes:   2048,
	})
	if err != nil {
		t.Fatalf("smallSrv New: %v", err)
	}
	smallCS, _, closeSmall := connectTestClient(t, smallSrv)
	defer closeSmall()

	resSmall, err := smallCS.CallTool(t.Context(), &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "budget",
			"code": `
const fsp = require("node:fs/promises");
for (let i = 0; i < 40; i++) {
  await fsp.writeFile("f_" + i + ".txt", "content-" + i, "utf8");
}
"done";
`,
		},
	})
	if err != nil || resSmall.IsError {
		t.Fatalf("small budget turn failed: err=%v res=%+v", err, resSmall)
	}
	outSmall := decodeRunCodeOutput(t, resSmall)
	if outSmall.Receipts == nil || !outSmall.Receipts.Truncated {
		t.Fatalf("expected truncated receipts under 2048-byte result cap: %+v", outSmall.Receipts)
	}
	rcptBytes, _ := json.Marshal(outSmall.Receipts)
	if len(rcptBytes) > receiptsBudgetForResultCap(2048)+64 {
		t.Fatalf("receipts JSON exceeded budget: got %d bytes", len(rcptBytes))
	}
	if outSmall.DiffSummary == nil || outSmall.DiffSummary.TotalFiles != 40 {
		t.Fatalf("expected DiffSummary total_files=40, got %+v", outSmall.DiffSummary)
	}
	diffBytes, _ := json.Marshal(outSmall.DiffSummary)
	if len(diffBytes) > diffSummaryBudgetForResultCap(2048)+64 {
		t.Fatalf("diff_summary JSON exceeded budget: got %d bytes", len(diffBytes))
	}
	wire.assertAllLinesValidJSONRPC(t)
}

func TestWave3_Beat1ArchiveWakeSurfacesReconcileReportZeroExec(t *testing.T) {
	ws := t.TempDir()
	archDir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	buildRes, err := hostcap.Build(t.Context(), hostcap.FullLocal(), hostcap.ApplyOptions{
		TrustMode:      true,
		WorkDir:        ws,
		ConfineWorkDir: true,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer buildRes.Close()

	srv, err := New(Config{
		TrustMode:        true,
		HostCaps:         hostcap.FullLocal(),
		Modules:          buildRes.Registry,
		BootstrapScripts: buildRes.BootstrapScripts,
		WorkDirs:         []string{ws},
		ConfineWorkDir:   true,
		ArchiveDir:       archDir,
		DisableReaper:    true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cs, wire, closeClient := connectTestClient(t, srv)
	defer closeClient()

	// Turn 1: create two files, keep one serializable binding + one non-serializable function, and start a bgproc.
	res1, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "reconcile-s",
			"inputs":  map[string]any{"exe": exe},
			"code": `
const savedVal = { step: 1 };
const fnBinding = () => 42;
const fsp = require("node:fs/promises");
await fsp.writeFile("drift.txt", "from-doro\n", "utf8");
await fsp.writeFile("vanish.txt", "will-be-deleted\n", "utf8");
const bg = await exec.start(inputs.exe, [], { env: { DORO_W3_HELPER: "bg-parent" } });
const ready = await exec.waitReady(bg.id, { pattern: "READY", timeoutMs: 5000 });
if (!ready.ready) throw new Error("bg-parent not ready");
ready.matched;
`,
		},
	})
	if err != nil || res1.IsError {
		t.Fatalf("turn 1 failed: err=%v res=%+v", err, res1)
	}
	out1 := decodeRunCodeOutput(t, res1)
	matchedStr, _ := out1.Result.(string)
	parentPID, childPID := parseHelperPIDs(t, matchedStr)

	// Archive the session: captures ResumeMetadata (TouchedFiles + HadRunningBGProcs) AND reaps bgproc!
	key := host.SessionKey{Namespace: srv.Namespace(), Name: "reconcile-s"}
	if _, err := srv.HostManager().Archive(t.Context(), key, host.ArchiveReasonManual); err != nil {
		t.Fatalf("Archive: %v", err)
	}
	waitProcessDead(t, parentPID, "bg-parent on archive")
	waitProcessDead(t, childPID, "bg-grandchild on archive")

	// Externally modify drift.txt and delete vanish.txt while session is archived.
	if err := os.WriteFile(filepath.Join(ws, "drift.txt"), []byte("edited-by-human-outside-doro\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(ws, "vanish.txt")); err != nil {
		t.Fatal(err)
	}

	// Beat 1 wake: submit a write that MUST NOT EXECUTE!
	resWake, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "reconcile-s",
			"code":    `await fs.write("must_not_exist.txt", "replayed"); "EXECUTED"`,
		},
	})
	if err != nil || resWake.IsError {
		t.Fatalf("beat 1 wake failed: err=%v res=%+v", err, resWake)
	}
	wake := decodeRunCodeOutput(t, resWake)
	if wake.Status != string(host.StatusSessionArchived) || wake.HasResult || wake.TurnSeq != 0 || !wake.SessionRebuilt {
		t.Fatalf("unexpected beat 1 output: %+v", wake)
	}
	if _, statErr := os.Stat(filepath.Join(ws, "must_not_exist.txt")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("Beat 1 executed submitted code! must_not_exist.txt statErr=%v", statErr)
	}
	if wake.Reconcile == nil {
		t.Fatalf("Beat 1 missing structured ReconcileReport: %+v", wake)
	}
	if !containsSlice(wake.Reconcile.ExternallyModified, "drift.txt") {
		t.Fatalf("expected drift.txt in ExternallyModified, got %+v", wake.Reconcile)
	}
	if !containsSlice(wake.Reconcile.Missing, "vanish.txt") {
		t.Fatalf("expected vanish.txt in Missing, got %+v", wake.Reconcile)
	}
	if wake.Reconcile.StoppedBGProcs != 1 {
		t.Fatalf("expected StoppedBGProcs=1, got %+v", wake.Reconcile)
	}
	if len(wake.Reconcile.UnrecoveredBindings) == 0 {
		t.Fatalf("expected unrecovered fnBinding in ReconcileReport, got %+v", wake.Reconcile)
	}
	for _, wantNotice := range []string{"drift.txt", "vanish.txt", "background process", "automatically replayed"} {
		if !strings.Contains(wake.Notice, wantNotice) {
			t.Fatalf("Beat 1 notice missing %q: %q", wantNotice, wake.Notice)
		}
	}

	// Beat 2: inspect session.status().last_reconcile.
	res2, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "reconcile-s",
			"code":    `(await session.status()).last_reconcile`,
		},
	})
	if err != nil || res2.IsError {
		t.Fatalf("beat 2 status failed: err=%v res=%+v", err, res2)
	}
	out2 := decodeRunCodeOutput(t, res2)
	recMap, ok := out2.Result.(map[string]any)
	if !ok || recMap["stopped_bg_procs"] != float64(1) {
		t.Fatalf("expected last_reconcile in session.status(), got %#v", out2.Result)
	}
	wire.assertAllLinesValidJSONRPC(t)
}

func TestWave3_ProjectContextHintWithoutFullAgentsDuplication(t *testing.T) {
	ws := t.TempDir()
	const bodySentinel = "UNIQUE_AGENTS_BODY_SENTINEL_NEVER_DUPLICATE_IN_MCP"
	if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module example.com/demo\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("# Conventions\n"+bodySentinel+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(ws, "pkg", "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "AGENTS.md"), []byte("# Subdir rule\n"+bodySentinel+"_SUB\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	buildRes, err := hostcap.Build(t.Context(), hostcap.ReadOnly(), hostcap.ApplyOptions{
		TrustMode:      true,
		WorkDir:        ws,
		ConfineWorkDir: true,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer buildRes.Close()

	srv, err := New(Config{
		TrustMode:        true,
		HostCaps:         hostcap.ReadOnly(),
		Modules:          buildRes.Registry,
		BootstrapScripts: buildRes.BootstrapScripts,
		WorkDirs:         []string{ws},
		ConfineWorkDir:   true,
		DisableArchive:   true,
		DisableReaper:    true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cs, wire, closeClient := connectTestClient(t, srv)
	defer closeClient()

	initInst := cs.InitializeResult().Instructions
	for _, want := range []string{"Project hints:", "lang=go", "test=go test ./...", "instructions=AGENTS.md"} {
		if !strings.Contains(initInst, want) {
			t.Fatalf("InitializeResult.Instructions missing %q: %q", want, initInst)
		}
	}
	if strings.Contains(initInst, bodySentinel) {
		t.Fatalf("InitializeResult.Instructions duplicated full AGENTS.md body: %q", initInst)
	}
	if hint := srv.ProjectContextHint(); !strings.Contains(hint, "lang=go") || strings.Contains(hint, bodySentinel) {
		t.Fatalf("unexpected Server.ProjectContextHint(): %q", hint)
	}

	// Verify session.status() exposes compact read-only project context and refreshes on cd("pkg/sub").
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "ctx",
			"code": `
const rootStatus = await session.status();
cd("pkg/sub");
const subStatus = await session.status();
({ rootHint: rootStatus.project_context_hint, subHint: subStatus.project_context_hint, subCtx: subStatus.project_context });
`,
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("session.status project context failed: err=%v res=%+v", err, res)
	}
	out := decodeRunCodeOutput(t, res)
	raw, _ := json.Marshal(out.Result)
	if strings.Contains(string(raw), bodySentinel) {
		t.Fatalf("session.status leaked full AGENTS.md body: %s", string(raw))
	}
	resMap, _ := out.Result.(map[string]any)
	rootHint, _ := resMap["rootHint"].(string)
	subHint, _ := resMap["subHint"].(string)
	if !strings.Contains(rootHint, "instructions=AGENTS.md") {
		t.Fatalf("root project_context_hint missing AGENTS.md: %q", rootHint)
	}
	if !strings.Contains(subHint, "pkg/sub/AGENTS.md") {
		t.Fatalf("subdir project_context_hint did not refresh after cd: %q", subHint)
	}
	wire.assertAllLinesValidJSONRPC(t)
}

func TestWave3_ApprovalMutatingAndAllZeroSideEffects(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "readable.txt"), []byte("hello-ro"), 0o600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	execCounter := filepath.Join(ws, "exec_counter.txt")
	mcpCounter := filepath.Join(ws, "mcp_counter.txt")

	t.Setenv("DORO_W3_HELPER", "")
	// Start a real downstream stdio MCP server whose mutate tool increments mcpCounter.
	bridge, err := mcpbridge.ConnectMCPBridgeWithOptions(t.Context(), []mcpbridge.MCPServerSpec{
		{Name: "svc", Command: exe},
	}, mcpbridge.MCPBridgeOptions{
		ChildEnv: func(base []string) []string {
			return append(base,
				"DORO_W3_HELPER=downstream-healthy",
				"DORO_W3_COUNTER="+mcpCounter,
			)
		},
	})
	if err != nil {
		t.Fatalf("ConnectMCPBridgeWithOptions: %v", err)
	}
	defer bridge.Close()

	mutatingEngine := &approval.Engine{Mode: approval.ModeMutating, Decider: nil}
	buildRes, err := hostcap.Build(t.Context(), hostcap.FullLocal(), hostcap.ApplyOptions{
		TrustMode:      true,
		WorkDir:        ws,
		ConfineWorkDir: true,
		Approval:       mutatingEngine,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer buildRes.Close()
	if err := bridge.Register(buildRes.Static); err != nil {
		t.Fatalf("bridge.Register: %v", err)
	}
	bridge.SetApprovalEngine(mutatingEngine)

	srv, err := New(Config{
		TrustMode:        true,
		HostCaps:         hostcap.FullLocal(),
		Modules:          buildRes.Registry,
		BootstrapScripts: buildRes.BootstrapScripts,
		MCPServerNames:   []string{"svc"},
		WorkDirs:         []string{ws},
		ConfineWorkDir:   true,
		Approval:         mutatingEngine,
		DisableArchive:   true,
		DisableReaper:    true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cs, wire, closeClient := connectTestClient(t, srv)
	defer closeClient()

	// 1. In-workspace read succeeds under ModeMutating.
	resRead, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "appr", "code": `await require("node:fs/promises").readFile("readable.txt", "utf8")`},
	})
	if err != nil || resRead.IsError {
		t.Fatalf("in-workspace read should succeed under mutating: err=%v res=%+v", err, resRead)
	}
	if out := decodeRunCodeOutput(t, resRead); out.Result != "hello-ro" {
		t.Fatalf("unexpected read result: %+v", out)
	}

	// 2. fs.write fails closed with status: approval_required + ErrNoChannel + 0 side effects.
	resWrite, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "appr", "code": `await require("node:fs/promises").writeFile("blocked.txt", "nope", "utf8")`},
	})
	if err != nil || !resWrite.IsError {
		t.Fatalf("expected error on fs.write under mutating: err=%v res=%+v", err, resWrite)
	}
	outWrite := decodeRunCodeOutput(t, resWrite)
	if outWrite.Status != StatusApprovalRequired || outWrite.Error == nil || outWrite.Error.Status != mode.Status(StatusApprovalRequired) ||
		!strings.Contains(outWrite.Error.Message, approval.ErrNoChannel.Error()) {
		t.Fatalf("expected structured approval_required/ErrNoChannel, got %+v", outWrite)
	}
	if outWrite.Receipts == nil || outWrite.Receipts.Denied != 1 || outWrite.DiffSummary != nil {
		t.Fatalf("expected 1 denied receipt and nil diff_summary, got receipts=%+v diff=%+v", outWrite.Receipts, outWrite.DiffSummary)
	}
	if _, statErr := os.Stat(filepath.Join(ws, "blocked.txt")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("fs.write created blocked.txt despite denial!")
	}

	// 3. exec.run fails closed with 0 side effects (counting probe stays 0).
	resExec, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "appr",
			"inputs":  map[string]any{"exe": exe, "counter": execCounter},
			"code":    `await exec.run(inputs.exe, [], { env: { DORO_W3_HELPER: "count-probe", DORO_W3_COUNTER: inputs.counter } })`,
		},
	})
	if err != nil || !resExec.IsError {
		t.Fatalf("expected error on exec.run under mutating: err=%v res=%+v", err, resExec)
	}
	if out := decodeRunCodeOutput(t, resExec); out.Status != StatusApprovalRequired {
		t.Fatalf("expected approval_required for exec.run, got %+v", out)
	}
	if got := readCountLines(execCounter); got != 0 {
		t.Fatalf("exec probe executed despite denial: count=%d", got)
	}

	// 4. Downstream mcp/svc.call fails closed with 0 side effects (mcp counter stays 0).
	resMCP, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "appr", "code": `await require("mcp/svc").call("mutate", { val: "x" })`},
	})
	if err != nil || !resMCP.IsError {
		t.Fatalf("expected error on mcp/svc.call under mutating: err=%v res=%+v", err, resMCP)
	}
	if out := decodeRunCodeOutput(t, resMCP); out.Status != StatusApprovalRequired {
		t.Fatalf("expected approval_required for mcp.call, got %+v", out)
	}
	if got := readCountLines(mcpCounter); got != 0 {
		t.Fatalf("downstream MCP tool executed despite denial: count=%d", got)
	}

	// 4b. Verify hostcap-only Approval wiring (without Config.Approval, matching cli.go's `doro mcp --approval mutating`)
	// still returns structured status: approval_required with 0 side effects.
	cliWiredSrv, err := New(Config{
		TrustMode:        true,
		HostCaps:         hostcap.FullLocal(),
		Modules:          buildRes.Registry,
		BootstrapScripts: buildRes.BootstrapScripts,
		WorkDirs:         []string{ws},
		ConfineWorkDir:   true,
		DisableArchive:   true,
		DisableReaper:    true,
	})
	if err != nil {
		t.Fatalf("cliWiredSrv New: %v", err)
	}
	cliWiredCS, _, closeCLIWired := connectTestClient(t, cliWiredSrv)
	defer closeCLIWired()
	resCLIWrite, err := cliWiredCS.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"code": `await require("node:fs/promises").writeFile("blocked_cli_wired.txt", "nope", "utf8")`},
	})
	if err != nil || !resCLIWrite.IsError {
		t.Fatalf("expected error on cli-wired fs.write under mutating: err=%v res=%+v", err, resCLIWrite)
	}
	if out := decodeRunCodeOutput(t, resCLIWrite); out.Status != StatusApprovalRequired || out.Receipts == nil || out.Receipts.Denied != 1 {
		t.Fatalf("expected approval_required from hostcap-only wiring, got %+v", out)
	}
	if _, statErr := os.Stat(filepath.Join(ws, "blocked_cli_wired.txt")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("cli-wired fs.write created file despite denial!")
	}

	// 5. ModeAll denies even in-workspace fs.read with approval_required + 0 side effects.
	allEngine := &approval.Engine{Mode: approval.ModeAll, Decider: nil}
	allSrv, err := New(Config{
		TrustMode:        true,
		HostCaps:         hostcap.FullLocal(),
		Modules:          buildRes.Registry,
		BootstrapScripts: buildRes.BootstrapScripts,
		WorkDirs:         []string{ws},
		ConfineWorkDir:   true,
		Approval:         allEngine,
		DisableArchive:   true,
		DisableReaper:    true,
	})
	if err != nil {
		t.Fatalf("allSrv New: %v", err)
	}
	allCS, _, closeAll := connectTestClient(t, allSrv)
	defer closeAll()
	resAllRead, err := allCS.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"code": `await require("node:fs/promises").readFile("readable.txt", "utf8")`},
	})
	if err != nil || !resAllRead.IsError {
		t.Fatalf("expected error on fs.read under approval=all: err=%v res=%+v", err, resAllRead)
	}
	if out := decodeRunCodeOutput(t, resAllRead); out.Status != StatusApprovalRequired {
		t.Fatalf("expected approval_required for fs.read under all, got %+v", out)
	}
	wire.assertAllLinesValidJSONRPC(t)
}

func TestWave3_DownstreamStartupFailureVsRuntimeDisconnectAndTeardown(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	// Subtest 1: Startup failure of one peer cleans up already-started healthy peer child cleanly.
	t.Run("startup_failure_cleans_up_healthy_child", func(t *testing.T) {
		tmp := t.TempDir()
		healthyPIDFile := filepath.Join(tmp, "healthy.pid")
		// Launch healthy + bad-startup together.
		specs := []mcpbridge.MCPServerSpec{
			{Name: "healthy", Command: exe, Args: []string{"--healthy"}},
			{Name: "broken", Command: exe, Args: []string{"--broken"}},
		}
		// Route helper mode per-arg using a tiny dispatch wrapper: since ChildEnv is shared,
		// test startup failure cleanly by pointing broken at a nonexistent binary alongside healthy!
		specs[1] = mcpbridge.MCPServerSpec{Name: "broken", Command: filepath.Join(tmp, "nonexistent-mcp-server-bin")}
		_, connErr := mcpbridge.ConnectMCPBridgeWithOptions(t.Context(), specs, mcpbridge.MCPBridgeOptions{
			ChildEnv: func(base []string) []string {
				return append(base,
					"DORO_W3_HELPER=downstream-healthy",
					"DORO_W3_PIDFILE="+healthyPIDFile,
				)
			},
		})
		if connErr == nil || !strings.Contains(connErr.Error(), `connect downstream MCP server "broken"`) {
			t.Fatalf("expected startup failure for broken peer, got %v", connErr)
		}
		if raw, rErr := os.ReadFile(healthyPIDFile); rErr == nil {
			if pid, pErr := strconv.Atoi(strings.TrimSpace(string(raw))); pErr == nil && pid > 0 {
				waitProcessDead(t, pid, "healthy peer after sibling startup failure")
			}
		}
	})

	// Subtest 2: Mid-run runtime disconnect vs healthy preservation + 0 silent retries + Server.Close() cleanup.
	t.Run("mid_run_disconnect_preserves_healthy_and_zero_retries", func(t *testing.T) {
		tmp := t.TempDir()
		healthyPIDFile := filepath.Join(tmp, "healthy.pid")
		flakyPIDFile := filepath.Join(tmp, "flaky.pid")
		flakyCounter := filepath.Join(tmp, "flaky.count")
		healthyCounter := filepath.Join(tmp, "healthy.count")

		healthyBridge, err := mcpbridge.ConnectMCPBridgeWithOptions(t.Context(), []mcpbridge.MCPServerSpec{
			{Name: "healthy", Command: exe},
		}, mcpbridge.MCPBridgeOptions{
			ChildEnv: func(base []string) []string {
				return append(base,
					"DORO_W3_HELPER=downstream-healthy",
					"DORO_W3_PIDFILE="+healthyPIDFile,
					"DORO_W3_COUNTER="+healthyCounter,
				)
			},
		})
		if err != nil {
			t.Fatalf("connect healthy: %v", err)
		}
		flakyBridge, err := mcpbridge.ConnectMCPBridgeWithOptions(t.Context(), []mcpbridge.MCPServerSpec{
			{Name: "flaky", Command: exe},
		}, mcpbridge.MCPBridgeOptions{
			ChildEnv: func(base []string) []string {
				return append(base,
					"DORO_W3_HELPER=downstream-flaky",
					"DORO_W3_PIDFILE="+flakyPIDFile,
					"DORO_W3_COUNTER="+flakyCounter,
				)
			},
		})
		if err != nil {
			_ = healthyBridge.Close()
			t.Fatalf("connect flaky: %v", err)
		}

		healthyPID := readHelperPID(t, healthyPIDFile)
		flakyPID := readHelperPID(t, flakyPIDFile)

		// Mount both servers into one unified StaticRegistry (mirroring multi-server bridge).
		reg := mode.NewStaticRegistry(nil)
		if err := healthyBridge.Register(reg); err != nil {
			t.Fatalf("register healthy: %v", err)
		}
		// Register flaky's per-server module alongside healthy.
		flakyReg := mode.NewStaticRegistry(nil)
		if err := flakyBridge.Register(flakyReg); err != nil {
			t.Fatalf("register flaky: %v", err)
		}
		flakyMod, ok := flakyReg.LookupNative("mcp/flaky")
		if !ok {
			t.Fatal("missing mcp/flaky module")
		}
		if err := reg.RegisterModule(*flakyMod); err != nil {
			t.Fatalf("register mcp/flaky onto shared reg: %v", err)
		}

		srv, err := New(Config{
			TrustMode:      true,
			Modules:        reg,
			MCPServerNames: []string{"healthy", "flaky"},
			DisableArchive: true,
			DisableReaper:  true,
			OnClose: func() error {
				return errors.Join(healthyBridge.Close(), flakyBridge.Close())
			},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		cs, wire, closeClient := connectTestClient(t, srv)

		// Both sources start healthy.
		sources := srv.DownstreamSources()
		if len(sources) != 2 || sources[0].State != "healthy" || sources[1].State != "healthy" {
			t.Fatalf("expected both downstream sources healthy, got %+v", sources)
		}

		// Trigger abrupt runtime crash of flaky during a mutating call.
		resCrash, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      RunCodeToolName,
			Arguments: map[string]any{"session": "ds", "code": `await require("mcp/flaky").call("crash_after_count", {})`},
		})
		if err != nil || !resCrash.IsError {
			t.Fatalf("expected error on flaky crash: err=%v res=%+v", err, resCrash)
		}
		outCrash := decodeRunCodeOutput(t, resCrash)
		if outCrash.Receipts == nil || outCrash.Receipts.Failed != 1 {
			t.Fatalf("expected 1 failed mcp.call receipt on disconnect, got %+v", outCrash.Receipts)
		}
		if got := readCountLines(flakyCounter); got != 1 {
			t.Fatalf("expected exactly 1 downstream invocation (0 silent retries!), got %d", got)
		}
		waitProcessDead(t, flakyPID, "crashed flaky peer")

		// Wait briefly for watchTools goroutine to mark flaky offline.
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			st := srv.DownstreamSources()
			if len(st) == 2 && st[0].Name == "flaky" && st[0].State == "offline" && st[1].Name == "healthy" && st[1].State == "healthy" {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		finalSources := srv.DownstreamSources()
		if len(finalSources) != 2 || finalSources[0].Name != "flaky" || finalSources[0].State != "offline" ||
			finalSources[1].Name != "healthy" || finalSources[1].State != "healthy" {
			t.Fatalf("expected flaky=offline and healthy=healthy, got %+v", finalSources)
		}
		if !strings.Contains(outCrash.Notice, "disconnected at runtime") || !strings.Contains(outCrash.Notice, "no automatic retry") {
			t.Fatalf("expected runtime disconnect + no-retry notice, got %q", outCrash.Notice)
		}

		// Healthy peer continues routing accurately with zero misrouting, and session.status() reports accurate health!
		resHealthy, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
			Name: RunCodeToolName,
			Arguments: map[string]any{
				"session": "ds",
				"code": `
const m = await require("mcp/healthy").call("mutate", { val: "ok" });
const st = await session.status();
({ m, sources: st.downstream_sources });
`,
			},
		})
		if err != nil || resHealthy.IsError {
			t.Fatalf("healthy peer failed after sibling crash: err=%v res=%+v", err, resHealthy)
		}
		outHealthy := decodeRunCodeOutput(t, resHealthy)
		hm, _ := outHealthy.Result.(map[string]any)
		mRes, _ := hm["m"].(map[string]any)
		if mRes["source"] != "healthy" || mRes["echo"] != "ok" {
			t.Fatalf("unexpected healthy peer response: %#v", hm)
		}
		if got := readCountLines(healthyCounter); got != 1 {
			t.Fatalf("expected healthy mutate count=1, got %d", got)
		}
		wire.assertAllLinesValidJSONRPC(t)

		// Closing server tears down the still-running healthy child process deterministically.
		closeClient()
		waitProcessDead(t, healthyPID, "healthy peer after Server.Close()")
	})

	// Subtest 3: Mid-run downstream timeout marks HasUnknownWrite=true with 0 silent retries and cleans up child.
	t.Run("mid_run_timeout_marks_unknown_write_zero_retries", func(t *testing.T) {
		tmp := t.TempDir()
		pidFile := filepath.Join(tmp, "hang.pid")
		counter := filepath.Join(tmp, "hang.count")
		bridge, err := mcpbridge.ConnectMCPBridgeWithOptions(t.Context(), []mcpbridge.MCPServerSpec{
			{Name: "slow", Command: exe},
		}, mcpbridge.MCPBridgeOptions{
			ChildEnv: func(base []string) []string {
				return append(base,
					"DORO_W3_HELPER=downstream-flaky",
					"DORO_W3_PIDFILE="+pidFile,
					"DORO_W3_COUNTER="+counter,
				)
			},
		})
		if err != nil {
			t.Fatalf("connect slow: %v", err)
		}
		slowPID := readHelperPID(t, pidFile)
		reg := mode.NewStaticRegistry(nil)
		if err := bridge.Register(reg); err != nil {
			_ = bridge.Close()
			t.Fatal(err)
		}
		srv, err := New(Config{
			TrustMode:      true,
			Modules:        reg,
			MCPServerNames: []string{"slow"},
			DisableArchive: true,
			DisableReaper:  true,
			OnClose:        bridge.Close,
		})
		if err != nil {
			_ = bridge.Close()
			t.Fatal(err)
		}
		cs, _, closeClient := connectTestClient(t, srv)

		resTO, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
			Name: RunCodeToolName,
			Arguments: map[string]any{
				"session":    "to",
				"timeout_ms": 300,
				"code":       `await require("mcp/slow").call("hang", {})`,
			},
		})
		if err != nil || !resTO.IsError {
			t.Fatalf("expected timeout error: err=%v res=%+v", err, resTO)
		}
		outTO := decodeRunCodeOutput(t, resTO)
		if outTO.Status != string(mode.StatusTimeout) {
			t.Fatalf("expected status=timeout, got %+v", outTO)
		}
		if outTO.Receipts == nil || !outTO.Receipts.HasUnknownWrite || outTO.Receipts.Unknown != 1 {
			t.Fatalf("expected HasUnknownWrite=true and Unknown=1 on timeout, got %+v", outTO.Receipts)
		}
		if !strings.Contains(outTO.Notice, "unknown outcome") || !strings.Contains(outTO.Notice, "no automatic retry") {
			t.Fatalf("expected unknown-outcome/no-retry notice, got %q", outTO.Notice)
		}
		if got := readCountLines(counter); got != 1 {
			t.Fatalf("expected exactly 1 call on timeout (0 retries), got %d", got)
		}
		closeClient()
		waitProcessDead(t, slowPID, "slow peer after Server.Close()")
	})
}

func TestWave3_BGProcReapedAcrossAllLifecycleTransitions(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	startBG := func(t *testing.T, cs *mcp.ClientSession, session string) (int, int) {
		t.Helper()
		args := map[string]any{
			"inputs": map[string]any{"exe": exe},
			"code": `
const bg = await exec.start(inputs.exe, [], { env: { DORO_W3_HELPER: "bg-parent" } });
const ready = await exec.waitReady(bg.id, { pattern: "READY", timeoutMs: 5000 });
if (!ready.ready) throw new Error("bg-parent not ready");
ready.matched;
`,
		}
		if session != "" {
			args["session"] = session
		}
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: RunCodeToolName, Arguments: args})
		if err != nil || res.IsError {
			t.Fatalf("startBG failed: err=%v res=%+v", err, res)
		}
		out := decodeRunCodeOutput(t, res)
		matched, _ := out.Result.(string)
		return parseHelperPIDs(t, matched)
	}

	for _, scenario := range []string{"session_close", "session_reset", "archive_eviction", "ephemeral", "server_close"} {
		t.Run(scenario, func(t *testing.T) {
			ws := t.TempDir()
			buildRes, err := hostcap.Build(t.Context(), hostcap.FullLocal(), hostcap.ApplyOptions{
				TrustMode:      true,
				WorkDir:        ws,
				ConfineWorkDir: true,
			}, nil)
			if err != nil {
				t.Fatalf("hostcap.Build: %v", err)
			}
			defer buildRes.Close()

			maxHot := 4
			if scenario == "archive_eviction" {
				maxHot = 1
			}
			srv, err := New(Config{
				TrustMode:        true,
				HostCaps:         hostcap.FullLocal(),
				Modules:          buildRes.Registry,
				BootstrapScripts: buildRes.BootstrapScripts,
				WorkDirs:         []string{ws},
				ConfineWorkDir:   true,
				MaxHotVMs:        maxHot,
				DisableArchive:   true,
				DisableReaper:    true,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			cs, _, closeClient := connectTestClient(t, srv)
			closed := false
			defer func() {
				if !closed {
					closeClient()
				}
			}()

			switch scenario {
			case "ephemeral":
				parentPID, childPID := startBG(t, cs, "")
				waitProcessDead(t, parentPID, "ephemeral parent")
				waitProcessDead(t, childPID, "ephemeral grandchild")

			case "session_close":
				parentPID, childPID := startBG(t, cs, "s-close")
				res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
					Name:      RunCodeToolName,
					Arguments: map[string]any{"session": "s-close", "code": `await session.close()`},
				})
				if err != nil || res.IsError {
					t.Fatalf("session.close failed: err=%v res=%+v", err, res)
				}
				waitProcessDead(t, parentPID, "session_close parent")
				waitProcessDead(t, childPID, "session_close grandchild")

			case "session_reset":
				parentPID, childPID := startBG(t, cs, "s-reset")
				res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
					Name:      RunCodeToolName,
					Arguments: map[string]any{"session": "s-reset", "code": `await session.reset()`},
				})
				if err != nil || res.IsError {
					t.Fatalf("session.reset failed: err=%v res=%+v", err, res)
				}
				waitProcessDead(t, parentPID, "session_reset parent")
				waitProcessDead(t, childPID, "session_reset grandchild")

			case "archive_eviction":
				parentPID, childPID := startBG(t, cs, "s-victim")
				// With MaxHotVMs=1, starting a second named session LRU-evicts s-victim.
				res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
					Name:      RunCodeToolName,
					Arguments: map[string]any{"session": "s-other", "code": `1 + 1`},
				})
				if err != nil || res.IsError {
					t.Fatalf("evicting session failed: err=%v res=%+v", err, res)
				}
				waitProcessDead(t, parentPID, "archive_eviction parent")
				waitProcessDead(t, childPID, "archive_eviction grandchild")

			case "server_close":
				parentPID, childPID := startBG(t, cs, "s-shutdown")
				closed = true
				closeClient()
				waitProcessDead(t, parentPID, "server_close parent")
				waitProcessDead(t, childPID, "server_close grandchild")
			}
		})
	}
}

func TestWave3_ScopeIDIsolationAcrossProjectsConfigsAndNamespaces(t *testing.T) {
	archDir := t.TempDir()
	projA := t.TempDir()
	projB := t.TempDir()

	newSrv := func(t *testing.T, workDir string, caps hostcap.HostCaps, ns string, guard pathguard.PathGuardConfig, mcpIDs []host.MCPServerIdentity) (*Server, *mcp.ClientSession, func()) {
		t.Helper()
		srv, err := New(Config{
			TrustMode:           true,
			HostCaps:            caps,
			WorkDirs:            []string{workDir},
			ConfineWorkDir:      true,
			Guardrails:          guard,
			Namespace:           ns,
			MCPServerIdentities: mcpIDs,
			ArchiveDir:          archDir,
			DisableReaper:       true,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		cs, _, cleanup := connectTestClient(t, srv)
		return srv, cs, cleanup
	}

	srvA, csA, closeA := newSrv(t, projA, hostcap.ReadOnly(), "", pathguard.PathGuardConfig{}, nil)
	resA, err := csA.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "work", "code": `const secretOwner = "project-A"; secretOwner`},
	})
	if err != nil || resA.IsError {
		t.Fatalf("srvA turn failed: err=%v res=%+v", err, resA)
	}
	outA := decodeRunCodeOutput(t, resA)
	scopeA := srvA.ArchiveScope()
	closeA()

	cases := []struct {
		name   string
		dir    string
		caps   hostcap.HostCaps
		ns     string
		guard  pathguard.PathGuardConfig
		mcpIDs []host.MCPServerIdentity
	}{
		{"different_project", projB, hostcap.ReadOnly(), "", pathguard.PathGuardConfig{}, nil},
		{"different_caps", projA, hostcap.FullLocal(), "", pathguard.PathGuardConfig{}, nil},
		{"different_namespace", projA, hostcap.ReadOnly(), "team-b", pathguard.PathGuardConfig{}, nil},
		{"different_guardrails", projA, hostcap.ReadOnly(), "", pathguard.PathGuardConfig{ProtectedPaths: []string{"vault/**"}}, nil},
		{"different_mcp_target", projA, hostcap.ReadOnly(), "", pathguard.PathGuardConfig{}, []host.MCPServerIdentity{host.NewHTTPMCPServerIdentity("docs", "https://docs.example.com/mcp")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srvB, csB, closeB := newSrv(t, tc.dir, tc.caps, tc.ns, tc.guard, tc.mcpIDs)
			defer closeB()
			if srvB.ArchiveScope().PhysicalNamespace == scopeA.PhysicalNamespace {
				t.Fatalf("%s collided on PhysicalNamespace %q", tc.name, scopeA.PhysicalNamespace)
			}
			// Same session name "work" must start fresh (NOT wake Project A's archive).
			resSameName, err := csB.CallTool(t.Context(), &mcp.CallToolParams{
				Name:      RunCodeToolName,
				Arguments: map[string]any{"session": "work", "code": `typeof secretOwner`},
			})
			if err != nil || resSameName.IsError {
				t.Fatalf("same name turn failed: err=%v res=%+v", err, resSameName)
			}
			if out := decodeRunCodeOutput(t, resSameName); out.Status != "completed" || out.SessionID == outA.SessionID || out.Result != "undefined" {
				t.Fatalf("%s leaked session by name: %+v (A=%s)", tc.name, out, outA.SessionID)
			}
			// Explicitly passing Project A's session_id must NOT resume Project A's archive either.
			resByID, err := csB.CallTool(t.Context(), &mcp.CallToolParams{
				Name:      RunCodeToolName,
				Arguments: map[string]any{"session": outA.SessionID, "code": `typeof secretOwner`},
			})
			if err != nil || resByID.IsError {
				t.Fatalf("cross-scope session_id turn failed: err=%v res=%+v", err, resByID)
			}
			if out := decodeRunCodeOutput(t, resByID); out.Status == string(host.StatusSessionArchived) || out.SessionID == outA.SessionID || out.Result != "undefined" {
				t.Fatalf("%s resumed cross-scope session_id %q: %+v", tc.name, outA.SessionID, out)
			}
		})
	}
}

func TestWave3_RealStdioTwoTurnNamedWindowReuseAndPureJSONRPC(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, exe)
	// Point DORO_CONFIG at a broken path to prove mcpserver NEVER reads model config.
	cmd.Env = append(os.Environ(),
		"DORO_W3_HELPER=mcp-stdio-server",
		"DORO_CONFIG="+filepath.Join(t.TempDir(), "broken-nonexistent-model-config.json"),
	)
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		t.Fatalf("start stdio helper: %v", err)
	}

	// Tap raw stdout to verify every line is strictly a valid JSON-RPC 2.0 frame.
	pr, pw := io.Pipe()
	var rawMu sync.Mutex
	var rawStdout bytes.Buffer
	go func() {
		defer pw.Close()
		buf := make([]byte, 4096)
		for {
			n, rErr := stdoutPipe.Read(buf)
			if n > 0 {
				rawMu.Lock()
				rawStdout.Write(buf[:n])
				rawMu.Unlock()
				if _, wErr := pw.Write(buf[:n]); wErr != nil {
					return
				}
			}
			if rErr != nil {
				return
			}
		}
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "stdio-reuse-test", Version: "1.0"}, nil)
	cs, err := client.Connect(ctx, &mcp.IOTransport{Reader: pr, Writer: stdinPipe}, nil)
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("client.Connect over real stdio: %v (stderr=%q)", err, stderrBuf.String())
	}

	// Single tool run_code only.
	tools, err := cs.ListTools(ctx, nil)
	if err != nil || len(tools.Tools) != 1 || tools.Tools[0].Name != RunCodeToolName {
		t.Fatalf("expected sole run_code tool, got tools=%+v err=%v", tools, err)
	}

	// Turn 1: declare binding & confirm default zero host_caps (only "session" available).
	r1, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "stdio-reuse",
			"code":    `const base = 41; JSON.stringify(require.available())`,
		},
	})
	if err != nil || r1.IsError {
		t.Fatalf("turn 1 failed: err=%v res=%+v", err, r1)
	}
	o1 := decodeRunCodeOutput(t, r1)
	if o1.Result != `["session"]` || o1.TurnSeq != 1 || o1.VMGeneration != 1 || o1.SessionID == "" {
		t.Fatalf("unexpected turn 1 output: %+v", o1)
	}

	// Turn 2: reuse named window across turns.
	r2, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "stdio-reuse",
			"code":    `base + 1`,
		},
	})
	if err != nil || r2.IsError {
		t.Fatalf("turn 2 failed: err=%v res=%+v", err, r2)
	}
	o2 := decodeRunCodeOutput(t, r2)
	if o2.Result != float64(42) || o2.SessionID != o1.SessionID || o2.VMGeneration != o1.VMGeneration || o2.TurnSeq != 2 {
		t.Fatalf("named window lost state across turns: turn1=%+v turn2=%+v", o1, o2)
	}

	// Close client (sending EOF on stdin) -> child exits cleanly with code 0.
	if err := cs.Close(); err != nil {
		t.Fatalf("cs.Close: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("stdio server did not exit cleanly on stdin EOF: %v (stderr=%q)", err, stderrBuf.String())
	}

	// Verify 100% pure JSON-RPC 2.0 stdout framing.
	rawMu.Lock()
	captured := append([]byte(nil), rawStdout.Bytes()...)
	rawMu.Unlock()
	scanner := bufio.NewScanner(bytes.NewReader(captured))
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	frames := 0
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		frames++
		var frame map[string]any
		if err := json.Unmarshal([]byte(line), &frame); err != nil || frame["jsonrpc"] != "2.0" {
			t.Fatalf("non-JSON-RPC line on real stdio stdout: %q (err=%v)", line, err)
		}
	}
	if frames == 0 {
		t.Fatal("captured zero JSON-RPC frames on real stdio stdout")
	}
}

func parseHelperPIDs(t *testing.T, matched string) (int, int) {
	t.Helper()
	var parentPID, childPID int
	for _, tok := range strings.Fields(matched) {
		if v, ok := strings.CutPrefix(tok, "pid="); ok {
			parentPID, _ = strconv.Atoi(v)
		}
		if v, ok := strings.CutPrefix(tok, "child_pid="); ok {
			childPID, _ = strconv.Atoi(v)
		}
	}
	if parentPID <= 0 || childPID <= 0 {
		t.Fatalf("failed to parse helper PIDs from %q", matched)
	}
	return parentPID, childPID
}

func containsSlice(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

// Keep receipt kind import exercised cleanly if needed across subtests.
var _ = receipts.KindMCPCall

func TestWave3_ZeroCapDoesNotScanOrLeakProjectContext(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module example.com/zero\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("# Secret project convention\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		caps hostcap.HostCaps
	}{
		{"default_none", hostcap.None()},
		{"env_only", hostcap.HostCaps{Env: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, err := New(Config{
				TrustMode:      true,
				HostCaps:       tc.caps,
				WorkDirs:       []string{ws},
				ConfineWorkDir: true,
				DisableArchive: true,
				DisableReaper:  true,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if srv.ProjectContext() != nil || srv.ProjectContextHint() != "" {
				t.Fatalf("zero-FS server must not resolve project context, got ctx=%+v hint=%q", srv.ProjectContext(), srv.ProjectContextHint())
			}
			cs, _, closeClient := connectTestClient(t, srv)
			defer closeClient()

			inst := cs.InitializeResult().Instructions
			for _, forbidden := range []string{"Project hints:", "lang=go", "AGENTS.md"} {
				if strings.Contains(inst, forbidden) {
					t.Fatalf("zero-FS instructions leaked %q: %q", forbidden, inst)
				}
			}

			res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
				Name:      RunCodeToolName,
				Arguments: map[string]any{"session": "zero", "code": `await session.status()`},
			})
			if err != nil || res.IsError {
				t.Fatalf("session.status failed: err=%v res=%+v", err, res)
			}
			st, _ := decodeRunCodeOutput(t, res).Result.(map[string]any)
			if _, hasHint := st["project_context_hint"]; hasHint {
				t.Fatalf("zero-FS session.status leaked project_context_hint: %+v", st)
			}
			if _, hasCtx := st["project_context"]; hasCtx {
				t.Fatalf("zero-FS session.status leaked project_context: %+v", st)
			}
		})
	}
}

func TestWave3_TruncatedReceiptsStillReapBGProc(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "seed.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	buildRes, err := hostcap.Build(t.Context(), hostcap.FullLocal(), hostcap.ApplyOptions{
		TrustMode:      true,
		WorkDir:        ws,
		ConfineWorkDir: true,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer buildRes.Close()

	// Tiny MaxResultBytes shrinks receiptBudget to 256 bytes so earlier fs.read
	// receipts fill the budget and exec.start is dropped from Receipts.Items.
	srv, err := New(Config{
		TrustMode:        true,
		HostCaps:         hostcap.FullLocal(),
		Modules:          buildRes.Registry,
		BootstrapScripts: buildRes.BootstrapScripts,
		WorkDirs:         []string{ws},
		ConfineWorkDir:   true,
		MaxResultBytes:   512,
		DisableArchive:   true,
		DisableReaper:    true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cs, _, closeClient := connectTestClient(t, srv)
	defer closeClient()

	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "trunc-bg",
			"inputs":  map[string]any{"exe": exe},
			"code": `
for (let i = 0; i < 12; i++) {
  await require("node:fs/promises").readFile("seed.txt", "utf8");
}
const bg = await exec.start(inputs.exe, [], { env: { DORO_W3_HELPER: "bg-parent" } });
const ready = await exec.waitReady(bg.id, { pattern: "READY", timeoutMs: 5000 });
if (!ready.ready) throw new Error("bg-parent not ready");
ready.matched;
`,
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("turn failed: err=%v res=%+v", err, res)
	}
	out := decodeRunCodeOutput(t, res)
	if out.Receipts == nil || !out.Receipts.Truncated {
		t.Fatalf("expected truncated receipts under 512-byte cap, got %+v", out.Receipts)
	}
	matched, _ := out.Result.(string)
	parentPID, childPID := parseHelperPIDs(t, matched)

	// Closing session must still reap both parent and grandchild even though
	// exec.start was dropped from truncated Receipts.Items!
	closeRes, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "trunc-bg", "code": `await session.close()`},
	})
	if err != nil || closeRes.IsError {
		t.Fatalf("session.close failed: err=%v res=%+v", err, closeRes)
	}
	waitProcessDead(t, parentPID, "truncated-receipt bg-parent")
	waitProcessDead(t, childPID, "truncated-receipt bg-grandchild")
}

func TestWave3_ReconcileReportRespectsStrictByteBudget(t *testing.T) {
	rep := &host.ReconcileReport{
		StoppedBGProcs:     2,
		HadUnknownReceipts: true,
	}
	for i := range 50 {
		p := fmt.Sprintf("pkg/service/module_%02d/file_%02d.go", i, i)
		rep.Files = append(rep.Files, host.FileReconcileEntry{Path: p, Status: host.FileExternallyModified, ExpectedHash: "aaa", CurrentHash: "bbb"})
		rep.ExternallyModified = append(rep.ExternallyModified, p)
		rep.Missing = append(rep.Missing, "missing/"+p)
		rep.OutOfBounds = append(rep.OutOfBounds, "oob/"+p)
		rep.Unchanged = append(rep.Unchanged, "same/"+p)
		rep.UnrecoveredBindings = append(rep.UnrecoveredBindings, fmt.Sprintf("fn_%02d (function)", i))
	}

	const maxBytes = 512
	bounded := redactReconcileReport(rep, maxBytes, nil)
	raw, err := json.Marshal(bounded)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > maxBytes {
		t.Fatalf("reconcile report exceeded budget %d: got %d bytes (%s)", maxBytes, len(raw), string(raw))
	}
	if bounded.StoppedBGProcs != 2 || !bounded.HadUnknownReceipts {
		t.Fatalf("budget trimming lost scalar flags: %+v", bounded)
	}
}
