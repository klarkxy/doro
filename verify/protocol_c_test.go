package verify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/klarkxy/doro/internal/acp"
	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/cli"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/mode"
	"github.com/klarkxy/doro/verify/evidence"
)

// TestVerify_C01 verifies equivalence across all five execution frontends:
// line mode (`doro`), one-shot `-p`, headless `-p --json`, `doro acp`, and
// direct in-process `agent.Loop` across 3 independent runs.
func TestVerify_C01(t *testing.T) {
	type parityOutcome struct {
		finalText      string
		sideEffectSum  int64
		permissionHits int32
	}

	emptyEnv := func(string) string { return "" }
	normText := func(s string) string { return strings.Join(strings.Fields(s), " ") }

	makeStorePreset := func(sum *atomic.Int64) preset.Preset {
		return preset.FuncPreset{
			PresetName:        "parity",
			PresetDescription: "observable side-effect store for C01 parity",
			ApplyFunc: func(_ context.Context, _ preset.ApplyOptions, reg *mode.StaticRegistry) error {
				return reg.RegisterNative("parity/store", map[string]any{
					"add": mode.NewSyncFunc("parity/store.add", func(_ context.Context, args []any) (any, error) {
						n, ok := args[0].(int64)
						if !ok {
							return nil, mode.ErrInvalidArgument
						}
						return sum.Add(n), nil
					}),
				})
			},
		}
	}

	makeDecider := func(hits *atomic.Int32) agent.PermissionDecider {
		return agent.PermissionDeciderFunc(func(_ context.Context, _ agent.PermissionRequest) (agent.PermissionReply, error) {
			hits.Add(1)
			return agent.PermissionReply{Decision: agent.PermissionAllow, Reason: "approved-once"}, nil
		})
	}

	scriptedClient := func() llm.Client {
		return llm.NewMockClient(
			func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				tc := llm.ToolCall{
					ID:        "c01-call-1",
					Name:      agent.DefaultToolName,
					Arguments: json.RawMessage(`{"code":"const s = require('parity/store'); console.log('store-step'); s.add(21) + s.add(21) - 21"}`),
				}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
				return llm.Response{Model: "c01-mock", ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				var toolOut string
				for i := len(req.Messages) - 1; i >= 0; i-- {
					if tr := req.Messages[i].ToolResult(); tr != nil {
						toolOut = tr.Content
						break
					}
				}
				if !strings.Contains(toolOut, `"result":42`) {
					return llm.Response{}, fmt.Errorf("unexpected tool receipt: %s", toolOut)
				}
				const reply = "The computed total is 42."
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: reply})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
				return llm.Response{Model: "c01-mock", Content: reply, StopReason: llm.StopReasonEndTurn}, nil
			},
		)
	}

	for runIdx := 1; runIdx <= 3; runIdx++ {
		t.Run(fmt.Sprintf("run_%d", runIdx), func(t *testing.T) {
			guardCanonicalEvidence(t, "C01", evidence.LayerL1, runIdx, "parity-5way", "Cross-frontend behavioral equivalence across TUI, -p, -p --json, ACP, and agent.Loop")
			wsDir := t.TempDir()

			// 1. Line mode (`doro --preset parity`) via `// ...` comment sugar.
			var lineSum atomic.Int64
			var linePerm atomic.Int32
			var lineOut, lineErr bytes.Buffer
			appLine := cli.NewApp("v0.1.0-verify", strings.NewReader("// compute 21+21\nexit()\n"), &lineOut, &lineErr)
			appLine.Getenv = emptyEnv
			appLine.WorkDir = wsDir
			if err := appLine.Presets.Register(makeStorePreset(&lineSum)); err != nil {
				t.Fatalf("register parity preset (line): %v", err)
			}
			appLine.LLMClient = scriptedClient()
			appLine.PermissionDecider = makeDecider(&linePerm)
			if code := appLine.Run([]string{"--preset", "parity"}); code != cli.ExitOK {
				t.Fatalf("line mode exit=%d stderr=%q", code, lineErr.String())
			}
			var extractedLine []string
			for _, ln := range strings.Split(lineOut.String(), "\n") {
				if strings.HasPrefix(ln, "  ") {
					continue
				}
				tr := strings.TrimSpace(ln)
				if tr == "" || (strings.HasPrefix(tr, "'") && strings.HasSuffix(tr, "'")) {
					continue
				}
				extractedLine = append(extractedLine, tr)
			}
			outLine := parityOutcome{
				finalText:      normText(strings.Join(extractedLine, " ")),
				sideEffectSum:  lineSum.Load(),
				permissionHits: linePerm.Load(),
			}

			// 2. One-shot `-p` plain text mode.
			var pSum atomic.Int64
			var pPerm atomic.Int32
			var pOut, pErr bytes.Buffer
			appP := cli.NewApp("v0.1.0-verify", strings.NewReader(""), &pOut, &pErr)
			appP.Getenv = emptyEnv
			appP.WorkDir = wsDir
			if err := appP.Presets.Register(makeStorePreset(&pSum)); err != nil {
				t.Fatalf("register parity preset (-p): %v", err)
			}
			appP.LLMClient = scriptedClient()
			appP.PermissionDecider = makeDecider(&pPerm)
			if code := appP.Run([]string{"-p", "compute 21+21", "--preset", "parity"}); code != cli.ExitOK {
				t.Fatalf("-p exit=%d stderr=%q", code, pErr.String())
			}
			outP := parityOutcome{
				finalText:      normText(pOut.String()),
				sideEffectSum:  pSum.Load(),
				permissionHits: pPerm.Load(),
			}

			// 3. Headless `-p --json` mode.
			var pjSum atomic.Int64
			var pjPerm atomic.Int32
			var pjOut, pjErr bytes.Buffer
			appPJ := cli.NewApp("v0.1.0-verify", strings.NewReader(""), &pjOut, &pjErr)
			appPJ.Getenv = emptyEnv
			appPJ.WorkDir = wsDir
			if err := appPJ.Presets.Register(makeStorePreset(&pjSum)); err != nil {
				t.Fatalf("register parity preset (-p --json): %v", err)
			}
			appPJ.LLMClient = scriptedClient()
			appPJ.PermissionDecider = makeDecider(&pjPerm)
			if code := appPJ.Run([]string{"-p", "compute 21+21", "--json", "--preset", "parity"}); code != cli.ExitOK {
				t.Fatalf("-p --json exit=%d stderr=%q", code, pjErr.String())
			}
			pjEvents := decodeNDJSONEvents(t, pjOut.String())
			pjEnd := assertSingleTurnEnd(t, pjEvents)
			if pjEnd.Outcome != agent.OutcomeCompleted {
				t.Fatalf("-p --json outcome = %q, want completed", pjEnd.Outcome)
			}
			outPJ := parityOutcome{
				finalText:      normText(pjEnd.FinalText),
				sideEffectSum:  pjSum.Load(),
				permissionHits: pjPerm.Load(),
			}

			// 4. `doro acp` over real io.Pipe + acp-go-sdk client.
			var acpSum atomic.Int64
			var acpPerm atomic.Int32
			c2sR, c2sW := io.Pipe()
			s2cR, s2cW := io.Pipe()
			var acpStderr bytes.Buffer
			appACP := cli.NewApp("v0.1.0-verify", c2sR, s2cW, &acpStderr)
			appACP.Getenv = emptyEnv
			appACP.WorkDir = wsDir
			if err := appACP.Presets.Register(makeStorePreset(&acpSum)); err != nil {
				t.Fatalf("register parity preset (acp): %v", err)
			}
			appACP.LLMClient = scriptedClient()
			appACP.PermissionDecider = makeDecider(&acpPerm)

			acpExitCh := make(chan int, 1)
			go func() {
				code := appACP.Run([]string{"acp", "--preset", "parity"})
				_ = s2cW.Close()
				acpExitCh <- code
			}()

			rawACPOut := &syncBytesBuffer{}
			acpClient := &verifyACPClient{}
			acpConn := acpsdk.NewClientSideConnection(acpClient, c2sW, &teeReadCloser{rc: s2cR, dst: rawACPOut})
			acpConn.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := acpConn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
				t.Fatalf("ACP Initialize: %v", err)
			}
			ns, err := acpConn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: wsDir, McpServers: []acpsdk.McpServer{}})
			if err != nil {
				t.Fatalf("ACP NewSession: %v", err)
			}
			pr, err := acpConn.Prompt(ctx, acpsdk.PromptRequest{
				SessionId: ns.SessionId,
				Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("compute 21+21")},
			})
			if err != nil || pr.StopReason != acpsdk.StopReasonEndTurn {
				t.Fatalf("ACP Prompt: resp=%+v err=%v", pr, err)
			}
			_ = c2sW.Close()
			_ = s2cR.Close()
			if code := <-acpExitCh; code != cli.ExitOK {
				t.Fatalf("ACP exit=%d stderr=%q", code, acpStderr.String())
			}
			assertPureJSONRPCStdout(t, rawACPOut.Bytes(), "C01-ACP")
			outACP := parityOutcome{
				finalText:      normText(acpClient.text()),
				sideEffectSum:  acpSum.Load(),
				permissionHits: acpPerm.Load(),
			}

			// 5. Direct in-process `agent.Loop`.
			var embSum atomic.Int64
			var embPerm atomic.Int32
			pReg := preset.NewRegistry()
			if err := pReg.Register(makeStorePreset(&embSum)); err != nil {
				t.Fatalf("register parity preset (in-process): %v", err)
			}
			buildRes, err := pReg.Build(ctx, []string{"parity"}, preset.ApplyOptions{TrustMode: true, WorkDir: wsDir}, nil)
			if err != nil {
				t.Fatalf("preset build: %v", err)
			}
			defer buildRes.Close()
			modeSess, err := mode.New(mode.Options{Modules: buildRes.Registry})
			if err != nil {
				t.Fatalf("mode.New: %v", err)
			}
			defer modeSess.Close()
			loop, err := agent.NewLoop(agent.Config{
				Client:            scriptedClient(),
				Runner:            agent.NewSessionRunner(modeSess),
				PermissionDecider: makeDecider(&embPerm),
			})
			if err != nil {
				t.Fatalf("agent.NewLoop: %v", err)
			}
			var embText strings.Builder
			embRes, err := loop.RunTurn(ctx, agent.TurnInput{UserMessage: "compute 21+21"}, func(ev agent.Event) error {
				if ev.Type == agent.EventTextDelta {
					embText.WriteString(ev.Text)
				}
				return nil
			})
			if err != nil || embRes.StopReason != agent.StopCompleted {
				t.Fatalf("in-process loop: res=%+v err=%v", embRes, err)
			}
			outInProc := parityOutcome{
				finalText:      normText(embText.String()),
				sideEffectSum:  embSum.Load(),
				permissionHits: embPerm.Load(),
			}

			want := parityOutcome{
				finalText:      "The computed total is 42.",
				sideEffectSum:  42,
				permissionHits: 1,
			}
			for name, got := range map[string]parityOutcome{
				"line":       outLine,
				"-p":         outP,
				"-p --json":  outPJ,
				"acp":        outACP,
				"in-process": outInProc,
			} {
				if !reflect.DeepEqual(got, want) {
					t.Errorf("run %d parity mismatch for %s: got=%+v want=%+v", runIdx, name, got, want)
				}
			}

			recordProtocolEvidence(t, evidence.Record{
				ID:           "C01",
				Layer:        evidence.LayerL1,
				RunIndex:     runIdx,
				Env:          evidence.EnvSnapshot{Entry: "parity-5way"},
				SideEffects:  []string{fmt.Sprintf("store_sum=%d", outInProc.sideEffectSum), fmt.Sprintf("perm_hits=%d", outInProc.permissionHits)},
				Expected:     "All 5 frontends (line, -p, -p --json, acp, in-process) produce identical final text, side effects (42), and permission count (1)",
				Actual:       fmt.Sprintf("all 5 matched: text=%q sum=%d perm=%d", outInProc.finalText, outInProc.sideEffectSum, outInProc.permissionHits),
				ReproCommand: "go test -race -count=1 ./verify -run '^TestVerify_C01$'",
			})
		})
	}
}

// TestVerify_C02 verifies real built `doro mcp` subprocess over stdio using a
// local Go MCP client: zero model config startup, initialize handshake,
// tools/list exposing ONLY `run_code` (with session/timeout_ms and NO subagent
// capability), pure JSON-RPC on stdout, and diagnostics strictly on stderr.
func TestVerify_C02(t *testing.T) {
	guardCanonicalEvidence(t, "C02", evidence.LayerL3, 0, "mcp-stdio", "MCP stdio exposes zero modules by default and no subagent capabilities")
	bin := buildSharedDoroBinary(t)
	env := isolatedEnv(t, "DORO_CONFIG="+filepath.Join(t.TempDir(), "nonexistent.json"))

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// 1. Real subprocess starts cleanly with ZERO model config.
	proc := startRealMCPSubprocess(t, ctx, bin, env, t.TempDir(), "mcp", "--no-archive", "--timeout", "5s")

	initRes := proc.session.InitializeResult()
	if initRes == nil || initRes.ServerInfo == nil || initRes.ServerInfo.Name != "doro" {
		t.Fatalf("unexpected MCP initialize result: %+v", initRes)
	}
	if !strings.Contains(strings.ToLower(initRes.Instructions), "subagent") {
		t.Fatalf("MCP server instructions should document subagent negative contract: %q", initRes.Instructions)
	}

	// 2. tools/list exposes ONLY `run_code` with session & timeout_ms and NO subagent tool/param.
	listRes, err := proc.session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(listRes.Tools) != 1 || listRes.Tools[0].Name != mcpserver.RunCodeToolName {
		t.Fatalf("expected sole tool %q, got %+v", mcpserver.RunCodeToolName, listRes.Tools)
	}
	tool := listRes.Tools[0]
	schemaBytes, err := json.Marshal(tool.InputSchema)
	if err != nil {
		t.Fatalf("marshal InputSchema: %v", err)
	}
	var schemaMap map[string]any
	if err := json.Unmarshal(schemaBytes, &schemaMap); err != nil {
		t.Fatalf("unmarshal InputSchema: %v", err)
	}
	props, _ := schemaMap["properties"].(map[string]any)
	for _, wantProp := range []string{"code", "inputs", "session", "timeout_ms"} {
		if _, ok := props[wantProp]; !ok {
			t.Fatalf("run_code InputSchema missing property %q: %s", wantProp, string(schemaBytes))
		}
	}
	for _, forbidden := range []string{"subagent", "spawn", "agent", "fork"} {
		if _, exists := props[forbidden]; exists {
			t.Fatalf("run_code InputSchema must NOT expose subagent property %q", forbidden)
		}
	}
	if !strings.Contains(strings.ToLower(tool.Description), "subagent") {
		t.Fatalf("run_code description should explicitly state subagent policy: %q", tool.Description)
	}

	// Verify inside window that no subagent/doro helper is mounted.
	callRes, err := proc.session.CallTool(ctx, &mcp.CallToolParams{
		Name: mcpserver.RunCodeToolName,
		Arguments: map[string]any{
			"code": `({ hasDoro: typeof doro !== "undefined", avail: require.available() })`,
		},
	})
	if err != nil || callRes.IsError {
		t.Fatalf("run_code negative-contract probe failed: res=%+v err=%v", callRes, err)
	}
	out := decodeMCPOutput(t, callRes)
	m, _ := out.Result.(map[string]any)
	if m["hasDoro"] != false {
		t.Fatalf("MCP window must NOT expose global doro subagent API: %+v", m)
	}
	if avail, ok := m["avail"].([]any); ok {
		for _, item := range avail {
			if name, _ := item.(string); name == "subagent" || name == "doro" {
				t.Fatalf("MCP window must NOT mount subagent module %q", name)
			}
		}
	}

	if err := proc.CloseGracefully(5 * time.Second); err != nil {
		t.Fatalf("MCP subprocess clean close failed: %v", err)
	}
	frames := assertPureJSONRPCStdout(t, proc.rawStdout.Bytes(), "C02-MCP")

	// 3. Refusals & invalid flags emit diagnostics strictly on stderr with ZERO bytes on stdout.
	for _, badArgs := range [][]string{
		{"mcp", "--trust-mode=false"},
		{"mcp", "--max-sessions", "0"},
		{"mcp", "--timeout", "-1s"},
	} {
		stdout, stderr, code, err := runDoroCmd(ctx, bin, env, t.TempDir(), "", badArgs...)
		if err != nil {
			t.Fatalf("runDoroCmd(%v): %v", badArgs, err)
		}
		if code == 0 {
			t.Fatalf("args %v unexpectedly exited 0", badArgs)
		}
		if len(stdout) != 0 {
			t.Fatalf("args %v wrote non-protocol bytes to stdout: %q", badArgs, stdout)
		}
		if strings.TrimSpace(stderr) == "" {
			t.Fatalf("args %v wrote empty stderr diagnostics", badArgs)
		}
	}

	recordProtocolEvidence(t, evidence.Record{
		ID:           "C02",
		Layer:        evidence.LayerL3,
		Env:          evidence.EnvSnapshot{Entry: "mcp-stdio"},
		ExitCode:     evidence.IntPtr(0),
		Expected:     "Real doro mcp starts with zero model config, exposes sole run_code (session/timeout_ms, no subagent), pure JSON-RPC stdout, diagnostics on stderr",
		Actual:       fmt.Sprintf("tools=[%s] frames=%d subagent_exposed=false refusal_stdout_bytes=0", tool.Name, frames),
		ReproCommand: "go test -race -count=1 ./verify -run '^TestVerify_C02$'",
	})
}

// TestVerify_C03 verifies real `doro mcp` subprocess session semantics:
// concurrent `session: "new"` allocates collision-free unique session IDs,
// named sessions persist variables across turns, and omitted `session` is
// ephemeral and immediately closed.
func TestVerify_C03(t *testing.T) {
	guardCanonicalEvidence(t, "C03", evidence.LayerL3, 0, "mcp-stdio", "MCP stdio persistent named session and ephemeral isolation with pure JSON-RPC stdout")
	bin := buildSharedDoroBinary(t)
	env := isolatedEnv(t)

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	proc := startRealMCPSubprocess(t, ctx, bin, env, t.TempDir(), "mcp", "--no-archive", "--timeout", "10s")

	// 1. 12 concurrent callers passing session: "new" get unique non-colliding names & IDs.
	const workers = 12
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		seenNames = make(map[string]bool, workers)
		seenIDs   = make(map[string]bool, workers)
		errCh     = make(chan error, workers)
	)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r1, err := proc.session.CallTool(ctx, &mcp.CallToolParams{
				Name: mcpserver.RunCodeToolName,
				Arguments: map[string]any{
					"session": "new",
					"code":    "const workerVal = inputs.n * 10; workerVal",
					"inputs":  map[string]any{"n": idx + 1},
				},
			})
			if err != nil || r1.IsError {
				errCh <- fmt.Errorf("worker %d turn 1: res=%+v err=%v", idx, r1, err)
				return
			}
			out1 := decodeMCPOutput(t, r1)
			if out1.Session == "" || out1.Session == "new" || out1.SessionID == "" {
				errCh <- fmt.Errorf("worker %d missing allocated session: %+v", idx, out1)
				return
			}
			mu.Lock()
			if seenNames[out1.Session] || seenIDs[out1.SessionID] {
				mu.Unlock()
				errCh <- fmt.Errorf("worker %d collision: session=%q id=%q", idx, out1.Session, out1.SessionID)
				return
			}
			seenNames[out1.Session] = true
			seenIDs[out1.SessionID] = true
			mu.Unlock()

			// Follow-up turn on allocated session proves persistence & isolation.
			r2, err := proc.session.CallTool(ctx, &mcp.CallToolParams{
				Name: mcpserver.RunCodeToolName,
				Arguments: map[string]any{
					"session": out1.Session,
					"code":    "workerVal + 5",
				},
			})
			if err != nil || r2.IsError {
				errCh <- fmt.Errorf("worker %d turn 2: res=%+v err=%v", idx, r2, err)
				return
			}
			out2 := decodeMCPOutput(t, r2)
			want := float64((idx+1)*10 + 5)
			if out2.SessionID != out1.SessionID || out2.Result != want {
				errCh <- fmt.Errorf("worker %d turn 2 mismatch: got=%+v want_result=%v", idx, out2, want)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// 2. Named session persists variables across turns.
	rn1, err := proc.session.CallTool(ctx, &mcp.CallToolParams{
		Name:      mcpserver.RunCodeToolName,
		Arguments: map[string]any{"session": "named-c03", "code": "let acc = 100; acc"},
	})
	if err != nil || rn1.IsError {
		t.Fatalf("named turn 1 failed: res=%+v err=%v", rn1, err)
	}
	outN1 := decodeMCPOutput(t, rn1)
	rn2, err := proc.session.CallTool(ctx, &mcp.CallToolParams{
		Name:      mcpserver.RunCodeToolName,
		Arguments: map[string]any{"session": "named-c03", "code": "acc += 23; acc"},
	})
	if err != nil || rn2.IsError {
		t.Fatalf("named turn 2 failed: res=%+v err=%v", rn2, err)
	}
	outN2 := decodeMCPOutput(t, rn2)
	if outN2.SessionID != outN1.SessionID || outN2.Result != float64(123) {
		t.Fatalf("named session mismatch: t1=%+v t2=%+v", outN1, outN2)
	}

	// 3. Omitted session is ephemeral and immediately closed.
	re1, err := proc.session.CallTool(ctx, &mcp.CallToolParams{
		Name:      mcpserver.RunCodeToolName,
		Arguments: map[string]any{"code": "let ephem = 999; ephem"},
	})
	if err != nil || re1.IsError {
		t.Fatalf("ephemeral turn 1 failed: res=%+v err=%v", re1, err)
	}
	outE1 := decodeMCPOutput(t, re1)
	if !outE1.SessionClosed || outE1.Result != float64(999) {
		t.Fatalf("expected ephemeral turn 1 SessionClosed=true result=999, got %+v", outE1)
	}
	re2, err := proc.session.CallTool(ctx, &mcp.CallToolParams{
		Name:      mcpserver.RunCodeToolName,
		Arguments: map[string]any{"code": "typeof ephem"},
	})
	if err != nil || re2.IsError {
		t.Fatalf("ephemeral turn 2 failed: res=%+v err=%v", re2, err)
	}
	outE2 := decodeMCPOutput(t, re2)
	if !outE2.SessionClosed || outE2.Result != "undefined" {
		t.Fatalf("expected ephemeral turn 2 undefined & closed, got %+v", outE2)
	}

	if err := proc.CloseGracefully(5 * time.Second); err != nil {
		t.Fatalf("close mcp proc: %v", err)
	}
	assertPureJSONRPCStdout(t, proc.rawStdout.Bytes(), "C03-MCP")

	recordProtocolEvidence(t, evidence.Record{
		ID:           "C03",
		Layer:        evidence.LayerL3,
		Env:          evidence.EnvSnapshot{Entry: "mcp-stdio"},
		SessionID:    outN1.SessionID,
		ExitCode:     evidence.IntPtr(0),
		Expected:     "12 concurrent session:'new' unique allocations, named session persists state, omitted session ephemeral & immediately closed",
		Actual:       fmt.Sprintf("unique_new=%d named_result=123 ephemeral_closed=true", len(seenIDs)),
		ReproCommand: "go test -race -count=1 ./verify -run '^TestVerify_C03$'",
	})
}

// TestVerify_C04 verifies real `doro mcp` subprocess two-beat wake across real
// OS process exit and restart reading cold archive from disk, proving zero
// external side effects on Beat 1 using a VM-external disk ledger file, and
// Beat 2 execution + read-only session.archive() + session.restore() on Beat 2.
func TestVerify_C04(t *testing.T) {
	guardCanonicalEvidence(t, "C04", evidence.LayerL3, 0, "mcp-stdio", "MCP stdio archive restart two-beat wake contract (Beat 1 = 0, Beat 2 = 1)")
	bin := buildSharedDoroBinary(t)
	env := isolatedEnv(t)
	workDir := t.TempDir()
	archiveDir := t.TempDir()

	ledgerPath := filepath.Join(workDir, "exec_ledger.txt")
	if err := os.WriteFile(ledgerPath, []byte("0"), 0o600); err != nil {
		t.Fatalf("init external ledger: %v", err)
	}
	readLedger := func(t *testing.T) string {
		t.Helper()
		b, err := os.ReadFile(ledgerPath)
		if err != nil {
			t.Fatalf("read external ledger: %v", err)
		}
		return strings.TrimSpace(string(b))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	commonArgs := []string{
		"mcp",
		"--preset", "coding",
		"--workdir", workDir,
		"--confine-workdir",
		"--archive-dir", archiveDir,
		"--timeout", "10s",
	}

	// --- Subprocess 1: seed bindings (serializable + non-serializable) & exit cleanly ---
	proc1 := startRealMCPSubprocess(t, ctx, bin, env, workDir, commonArgs...)
	rSeed, err := proc1.session.CallTool(ctx, &mcp.CallToolParams{
		Name: mcpserver.RunCodeToolName,
		Arguments: map[string]any{
			"session": "wake-c04",
			"code": `
				const restoredNum = 42;
				let restoredObj = { tag: "alpha", count: 3 };
				const nonRestorableFn = (x) => x + 1;
				({ restoredNum, tag: restoredObj.tag })
			`,
		},
	})
	if err != nil || rSeed.IsError {
		t.Fatalf("proc1 seed failed: res=%+v err=%v stderr=%q", rSeed, err, proc1.stderr.String())
	}
	outSeed := decodeMCPOutput(t, rSeed)
	if outSeed.SessionID == "" || outSeed.VMGeneration != 1 {
		t.Fatalf("unexpected seed receipt: %+v", outSeed)
	}
	if err := proc1.CloseGracefully(8 * time.Second); err != nil {
		t.Fatalf("proc1 graceful exit failed: %v (stderr=%q)", err, proc1.stderr.String())
	}
	assertPureJSONRPCStdout(t, proc1.rawStdout.Bytes(), "C04-MCP-1")

	// Verify cold archive was written to disk and external ledger is still "0".
	entries, err := os.ReadDir(archiveDir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected persisted archive artifacts in archiveDir, entries=%v err=%v", entries, err)
	}
	if got := readLedger(t); got != "0" {
		t.Fatalf("ledger after proc1 = %q, want 0", got)
	}

	// --- Subprocess 2: fresh OS process pointing at same archiveDir & workDir ---
	proc2 := startRealMCPSubprocess(t, ctx, bin, env, workDir, commonArgs...)

	// Beat 1: submit code that WOULD increment exec_ledger.txt if executed.
	rBeat1, err := proc2.session.CallTool(ctx, &mcp.CallToolParams{
		Name: mcpserver.RunCodeToolName,
		Arguments: map[string]any{
			"session": "wake-c04",
			"code": `
				const fs = require("fs");
				const cur = parseInt((await fs.read("exec_ledger.txt")).content.trim(), 10);
				await fs.write("exec_ledger.txt", String(cur + 1));
				cur + 1
			`,
		},
	})
	if err != nil || rBeat1.IsError {
		t.Fatalf("Beat 1 must be non-error session_archived warning: res=%+v err=%v stderr=%q", rBeat1, err, proc2.stderr.String())
	}
	outBeat1 := decodeMCPOutput(t, rBeat1)
	if outBeat1.Status != "session_archived" || outBeat1.SessionID != outSeed.SessionID || outBeat1.VMGeneration != 2 {
		t.Fatalf("Beat 1 receipt mismatch: got=%+v want session_id=%q gen=2 status=session_archived", outBeat1, outSeed.SessionID)
	}
	if !strings.Contains(strings.ToLower(outBeat1.Notice), "archived") {
		t.Fatalf("Beat 1 notice missing archived explanation: %q", outBeat1.Notice)
	}
	// CRITICAL INVARIANT: VM-external disk ledger MUST still be "0" (ZERO code executed!).
	if got := readLedger(t); got != "0" {
		t.Fatalf("Beat 1 executed side effects! external ledger = %q, want 0", got)
	}

	// Beat 2: runs directly on SAME session_id with vm_generation=2, increments external ledger to 1,
	// proves session.archive() is read-only, and session.restore() restores serializable bindings
	// while reporting non-restorable items.
	rBeat2, err := proc2.session.CallTool(ctx, &mcp.CallToolParams{
		Name: mcpserver.RunCodeToolName,
		Arguments: map[string]any{
			"session": "wake-c04",
			"code": `
				const fs = require("fs");
				const cur = parseInt((await fs.read("exec_ledger.txt")).content.trim(), 10);
				await fs.write("exec_ledger.txt", String(cur + 1));

				const arch = await session.archive();
				const beforeRestoreNumType = typeof restoredNum;
				const rep = await session.restore();
				let constProtected = false;
				try {
					restoredNum = 999;
				} catch (e) {
					constProtected = e instanceof TypeError;
				}
				const nonRestorableEntry = (arch.bindings || []).find(b => b.name === "nonRestorableFn");
				({
					ledgerAfter: cur + 1,
					hasArchive: arch.has_archive,
					beforeRestoreNumType,
					restoredNum,
					restoredTag: restoredObj.tag,
					restoredCount: restoredObj.count,
					constProtected,
					nonRestorableType: typeof nonRestorableFn,
					nonRestorableReported: !!(nonRestorableEntry && nonRestorableEntry.restorable === false),
					restoredNames: rep.restored || [],
					droppedOrSkipped: rep.skipped || rep.dropped || []
				})
			`,
		},
	})
	if err != nil || rBeat2.IsError {
		t.Fatalf("Beat 2 failed: res=%+v err=%v stderr=%q", rBeat2, err, proc2.stderr.String())
	}
	outBeat2 := decodeMCPOutput(t, rBeat2)
	if outBeat2.Status != "completed" || outBeat2.SessionID != outSeed.SessionID || outBeat2.VMGeneration != 2 {
		t.Fatalf("Beat 2 receipt mismatch: %+v", outBeat2)
	}
	m2, ok := outBeat2.Result.(map[string]any)
	if !ok {
		t.Fatalf("Beat 2 expected map result, got %T (%+v)", outBeat2.Result, outBeat2.Result)
	}
	if m2["hasArchive"] != true || m2["beforeRestoreNumType"] != "undefined" {
		t.Fatalf("session.archive() was not read-only or missing archive: %+v", m2)
	}
	if m2["restoredNum"] != float64(42) || m2["restoredTag"] != "alpha" || m2["restoredCount"] != float64(3) || m2["constProtected"] != true {
		t.Fatalf("session.restore() failed to restore bindings/const semantics: %+v", m2)
	}
	if m2["nonRestorableType"] != "undefined" || m2["nonRestorableReported"] != true {
		t.Fatalf("non-restorable function binding not properly reported: %+v", m2)
	}
	// CRITICAL INVARIANT: VM-external disk ledger MUST now be "1"!
	if got := readLedger(t); got != "1" {
		t.Fatalf("external ledger after Beat 2 = %q, want 1", got)
	}

	if err := proc2.CloseGracefully(8 * time.Second); err != nil {
		t.Fatalf("proc2 graceful exit failed: %v", err)
	}
	assertPureJSONRPCStdout(t, proc2.rawStdout.Bytes(), "C04-MCP-2")

	recordProtocolEvidence(t, evidence.Record{
		ID:           "C04",
		Layer:        evidence.LayerL3,
		Env:          evidence.EnvSnapshot{Entry: "mcp-stdio"},
		SessionID:    outSeed.SessionID,
		VMGeneration: outBeat2.VMGeneration,
		ExitCode:     evidence.IntPtr(0),
		SideEffects:  []string{"beat1_external_ledger=0", "beat2_external_ledger=1"},
		ToolReceipts: []evidence.PublicToolReceipt{
			{ToolName: "run_code", Status: outBeat1.Status, VMGeneration: outBeat1.VMGeneration},
			{ToolName: "run_code", Status: outBeat2.Status, HasResult: outBeat2.HasResult, VMGeneration: outBeat2.VMGeneration},
		},
		Expected:     "Real restart reads disk archive; Beat 1 returns session_archived with external ledger=0; Beat 2 runs on same session_id gen=2 with ledger=1, read-only archive(), and restore()",
		Actual:       fmt.Sprintf("beat1=%s(ledger=0) beat2=%s(ledger=1,gen=%d,restoredNum=42,constProtected=true,nonRestorableReported=true)", outBeat1.Status, outBeat2.Status, outBeat2.VMGeneration),
		ReproCommand: "go test -race -count=1 ./verify -run '^TestVerify_C04$'",
	})
}

// TestVerify_C05 verifies a real `doro acp` stdio subprocess wired to a local
// scripted HTTP LLM server with an independent acp-go-sdk client: initialize
// capabilities, session/new, session/prompt, streaming updates, final response,
// pure JSON-RPC stdout, and negative contract (NO subagent capability exposed).
func TestVerify_C05(t *testing.T) {
	guardCanonicalEvidence(t, "C05", evidence.LayerL3, 0, "acp-stdio", "ACP stdio handshake, prompt stream, and no subagent capability leakage")
	bin := buildSharedDoroBinary(t)
	workDir := t.TempDir()

	handler := llm.NewMockHandler(
		responsesThinkingAndToolCallStep(
			"r1", "call-c05-1",
			"computing 19 + 23 and checking subagent absence",
			"Working... ",
			`console.log("acp-c05"); ({ sum: 19 + 23, hasDoro: typeof doro !== "undefined", avail: require.available() })`,
			20, 15,
		),
		responsesTextStep("r2", "ACP C05 result is 42.", 30, 8),
	)
	llmSrv := httptest.NewServer(handler)
	t.Cleanup(llmSrv.Close)

	env := isolatedEnv(t, "DORO_API_KEY=sk-verify-acp-c05")
	proc := startRealACPSubprocess(t, bin, env, workDir,
		"acp",
		"--protocol", "openai-responses",
		"--base-url", llmSrv.URL,
		"--model", "gpt-5",
		"--workdir", workDir,
	)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// 1. Initialize & honest capabilities.
	initResp, err := proc.conn.Initialize(ctx, acpsdk.InitializeRequest{
		ProtocolVersion: acpsdk.ProtocolVersionNumber,
	})
	if err != nil {
		t.Fatalf("ACP Initialize: %v (stderr=%q)", err, proc.stderr.String())
	}
	if initResp.AgentInfo == nil || initResp.AgentInfo.Name != "doro" {
		t.Fatalf("unexpected AgentInfo: %+v", initResp.AgentInfo)
	}
	caps := initResp.AgentCapabilities
	if caps.LoadSession || caps.PromptCapabilities.Audio || caps.PromptCapabilities.Image || caps.PromptCapabilities.EmbeddedContext {
		t.Fatalf("advertised unsupported capabilities: %+v", caps)
	}
	if caps.SessionCapabilities.Close == nil || caps.SessionCapabilities.List == nil {
		t.Fatalf("expected Close and List session capabilities: %+v", caps.SessionCapabilities)
	}
	if caps.SessionCapabilities.Fork != nil || caps.SessionCapabilities.Resume != nil || caps.SessionCapabilities.Archive != nil {
		t.Fatalf("advertised unsupported session capabilities: %+v", caps.SessionCapabilities)
	}

	// 2. NewSession & ListSessions.
	sessResp, err := proc.conn.NewSession(ctx, acpsdk.NewSessionRequest{
		Cwd:        workDir,
		McpServers: []acpsdk.McpServer{},
	})
	if err != nil || sessResp.SessionId == "" {
		t.Fatalf("NewSession: resp=%+v err=%v", sessResp, err)
	}
	listResp, err := proc.conn.ListSessions(ctx, acpsdk.ListSessionsRequest{})
	if err != nil || len(listResp.Sessions) != 1 || listResp.Sessions[0].SessionId != sessResp.SessionId {
		t.Fatalf("ListSessions: resp=%+v err=%v", listResp, err)
	}

	// 3. Prompt & streaming updates.
	promptResp, err := proc.conn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sessResp.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("compute 19+23")},
	})
	if err != nil {
		t.Fatalf("Prompt: %v (stderr=%q)", err, proc.stderr.String())
	}
	if promptResp.StopReason != acpsdk.StopReasonEndTurn {
		t.Fatalf("StopReason = %q, want end_turn", promptResp.StopReason)
	}
	if promptResp.Usage == nil || promptResp.Usage.InputTokens != 50 || promptResp.Usage.OutputTokens != 23 {
		t.Fatalf("unexpected Usage: %+v", promptResp.Usage)
	}
	if got := proc.client.text(); got != "Working... ACP C05 result is 42." {
		t.Fatalf("streamed text = %q", got)
	}

	var sawThought, sawToolStart, sawToolUpdate bool
	var rawToolOut string
	for _, n := range proc.client.snapshotUpdates() {
		if n.Update.AgentThoughtChunk != nil {
			sawThought = true
		}
		if n.Update.ToolCall != nil && n.Update.ToolCall.ToolCallId == "call-c05-1" {
			sawToolStart = true
		}
		if n.Update.ToolCallUpdate != nil && n.Update.ToolCallUpdate.ToolCallId == "call-c05-1" {
			if raw, ok := n.Update.ToolCallUpdate.RawOutput.Value(); ok {
				sawToolUpdate = true
				rawToolOut = string(raw)
			}
		}
	}
	if !sawThought || !sawToolStart || !sawToolUpdate {
		t.Fatalf("missing streaming updates: thought=%v start=%v update=%v", sawThought, sawToolStart, sawToolUpdate)
	}
	if !strings.Contains(rawToolOut, `"sum":42`) || !strings.Contains(rawToolOut, `"hasDoro":false`) {
		t.Fatalf("tool_call_update missing expected sum/no-subagent proof: %s", rawToolOut)
	}

	// 4. Negative contract: verify LLM wire request exposed ONLY `run_code` (no subagent tool).
	recs := handler.Recorded()
	if len(recs) != 2 {
		t.Fatalf("expected 2 LLM HTTP calls, got %d", len(recs))
	}
	var wireReq struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(recs[0].Body, &wireReq); err != nil {
		t.Fatalf("unmarshal wire request: %v", err)
	}
	if len(wireReq.Tools) != 1 || wireReq.Tools[0].Name != agent.DefaultToolName {
		t.Fatalf("ACP exposed unexpected tools to LLM (subagent negative contract): %+v", wireReq.Tools)
	}

	if _, err := proc.conn.CloseSession(ctx, acpsdk.CloseSessionRequest{SessionId: sessResp.SessionId}); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	if err := proc.CloseAndWait(5 * time.Second); err != nil {
		t.Fatalf("doro acp exit: %v", err)
	}
	frames := assertPureJSONRPCStdout(t, proc.rawStdout.Bytes(), "C05-ACP")

	recordProtocolEvidence(t, evidence.Record{
		ID:           "C05",
		Layer:        evidence.LayerL3,
		Env:          evidence.EnvSnapshot{Entry: "acp-stdio"},
		SessionID:    string(sessResp.SessionId),
		ExitCode:     evidence.IntPtr(0),
		Expected:     "Real doro acp stdio initializes cleanly, streams thought/tool/text updates, completes prompt, pure JSON-RPC stdout, and exposes zero subagent capabilities",
		Actual:       fmt.Sprintf("stop=%s frames=%d llm_tools=[run_code] hasDoro=false", promptResp.StopReason, frames),
		ReproCommand: "go test -race -count=1 ./verify -run '^TestVerify_C05$'",
	})
}

// TestVerify_C06 verifies ACP `user.ask()` mapped to client elicitation when
// supported, AND clean catchable error fallback when the client does not
// advertise elicitation (or when `{ secret: true }` is requested).
func TestVerify_C06(t *testing.T) {
	guardCanonicalEvidence(t, "C06", evidence.LayerL3, 0, "acp-stdio", "ACP stdio user.ask elicitation mapping and secret rejection")
	bin := buildSharedDoroBinary(t)

	// Subcase 1: Client supports form elicitation.
	t.Run("elicitation_supported", func(t *testing.T) {
		workDir := t.TempDir()
		llmSrv, _ := startDynamicResponsesServer(t, func(step int, rawBody []byte, w http.ResponseWriter) {
			if step == 1 {
				writeSSEChunks(w, responsesToolCallStep(
					"r1", "call-ask-c06",
					`const u = require("user"); const ans = await u.ask("Target environment?"); "picked:" + ans`,
					15, 10,
				).Chunks)
				return
			}
			out := extractLastResponsesToolOutput(rawBody)
			writeSSEChunks(w, responsesTextStep("r2", "received:"+out, 20, 10).Chunks)
		})

		env := isolatedEnv(t, "DORO_API_KEY=sk-verify-acp-c06a")
		proc := startRealACPSubprocess(t, bin, env, workDir,
			"acp", "--protocol", "openai-responses", "--base-url", llmSrv.URL, "--model", "gpt-5", "--workdir", workDir,
		)

		var gotMsg string
		var gotToolCallID string
		proc.client.onElicitation = func(_ context.Context, req acpsdk.CreateElicitationRequest) (acpsdk.CreateElicitationResponse, error) {
			if req.Form != nil {
				gotMsg = req.Form.Message
				if req.Form.Session != nil && req.Form.Session.ToolCallId != nil {
					gotToolCallID = string(*req.Form.Session.ToolCallId)
				}
			}
			ans := acpsdk.ElicitationContentValueString("staging-c06")
			return acpsdk.CreateElicitationResponse{
				Accept: &acpsdk.CreateElicitationAccept{
					Action:  "accept",
					Content: map[string]acpsdk.ElicitationContentValue{"answer": {String: &ans}},
				},
			}, nil
		}

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		if _, err := proc.conn.Initialize(ctx, acpsdk.InitializeRequest{
			ProtocolVersion: acpsdk.ProtocolVersionNumber,
			ClientCapabilities: acpsdk.ClientCapabilities{
				Elicitation: &acpsdk.ElicitationCapabilities{
					Form: &acpsdk.ElicitationFormCapabilities{},
				},
			},
		}); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		sess, err := proc.conn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: workDir, McpServers: []acpsdk.McpServer{}})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		resp, err := proc.conn.Prompt(ctx, acpsdk.PromptRequest{
			SessionId: sess.SessionId,
			Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("ask target env")},
		})
		if err != nil || resp.StopReason != acpsdk.StopReasonEndTurn {
			t.Fatalf("Prompt: resp=%+v err=%v", resp, err)
		}
		if gotMsg != "Target environment?" || gotToolCallID != "call-ask-c06" {
			t.Fatalf("unexpected elicitation request: msg=%q toolCallId=%q", gotMsg, gotToolCallID)
		}
		if !strings.Contains(proc.client.text(), "picked:staging-c06") {
			t.Fatalf("agent did not observe elicitation reply: %q", proc.client.text())
		}
		if err := proc.CloseAndWait(5 * time.Second); err != nil {
			t.Fatalf("CloseAndWait: %v", err)
		}
	})

	// Subcase 2: Client does NOT advertise elicitation -> clean catchable JS error.
	t.Run("elicitation_unsupported_fallback", func(t *testing.T) {
		workDir := t.TempDir()
		llmSrv, _ := startDynamicResponsesServer(t, func(step int, rawBody []byte, w http.ResponseWriter) {
			if step == 1 {
				writeSSEChunks(w, responsesToolCallStep(
					"r1", "call-ask-fb",
					`const u = require("user"); let e1 = "", e2 = ""; try { await u.ask("hi"); } catch (e) { e1 = e.message; } try { await u.ask("tok", { secret: true }); } catch (e) { e2 = e.message; } ({ e1, e2 })`,
					15, 10,
				).Chunks)
				return
			}
			out := extractLastResponsesToolOutput(rawBody)
			writeSSEChunks(w, responsesTextStep("r2", out, 20, 10).Chunks)
		})

		env := isolatedEnv(t, "DORO_API_KEY=sk-verify-acp-c06b")
		proc := startRealACPSubprocess(t, bin, env, workDir,
			"acp", "--protocol", "openai-responses", "--base-url", llmSrv.URL, "--model", "gpt-5", "--workdir", workDir,
		)

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		// Initialize WITHOUT Elicitation capability.
		if _, err := proc.conn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		sess, err := proc.conn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: workDir, McpServers: []acpsdk.McpServer{}})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		resp, err := proc.conn.Prompt(ctx, acpsdk.PromptRequest{
			SessionId: sess.SessionId,
			Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("test fallback")},
		})
		if err != nil || resp.StopReason != acpsdk.StopReasonEndTurn {
			t.Fatalf("Prompt: resp=%+v err=%v", resp, err)
		}
		got := proc.client.text()
		if !strings.Contains(got, "does not support form elicitation") || !strings.Contains(got, "not supported in v0.1") {
			t.Fatalf("missing clean fallback errors in response: %s", got)
		}
		if err := proc.CloseAndWait(5 * time.Second); err != nil {
			t.Fatalf("CloseAndWait: %v", err)
		}
	})

	recordProtocolEvidence(t, evidence.Record{
		ID:           "C06",
		Layer:        evidence.LayerL3,
		Env:          evidence.EnvSnapshot{Entry: "acp-stdio"},
		ExitCode:     evidence.IntPtr(0),
		Expected:     "ACP user.ask() routes to client form elicitation when supported and throws clean catchable errors when unsupported or secret:true",
		Actual:       "elicitation_accepted=staging-c06 unsupported_fallback_caught=true secret_rejected=true",
		ReproCommand: "go test -race -count=1 ./verify -run '^TestVerify_C06$'",
	})
}

// TestVerify_C07 verifies ACP `session/cancel` soft-interrupts active JS while
// preserving session variables, and client disconnect cleans up host sessions
// and exits cleanly.
func TestVerify_C07(t *testing.T) {
	guardCanonicalEvidence(t, "C07", evidence.LayerL3, 0, "acp-stdio", "ACP stdio session/cancel and clean disconnect teardown")
	bin := buildSharedDoroBinary(t)
	workDir := t.TempDir()

	// Part 1: Real `doro acp` subprocess soft-interrupt + abrupt EOF exit.
	llmSrv, _ := startDynamicResponsesServer(t, func(step int, rawBody []byte, w http.ResponseWriter) {
		switch step {
		case 1:
			writeSSEChunks(w, responsesToolCallStep("r1", "c07-1", `var survived = 400; survived`, 10, 8).Chunks)
		case 2:
			writeSSEChunks(w, responsesTextStep("r2", "seeded 400", 12, 5).Chunks)
		case 3:
			writeSSEChunks(w, responsesToolCallStep("r3", "c07-spin", `while (true) {}`, 15, 5).Chunks)
		case 4:
			writeSSEChunks(w, responsesToolCallStep("r4", "c07-check", `survived + 23`, 15, 5).Chunks)
		default:
			out := extractLastResponsesToolOutput(rawBody)
			writeSSEChunks(w, responsesTextStep("r5", "after-cancel:"+out, 20, 8).Chunks)
		}
	})

	env := isolatedEnv(t, "DORO_API_KEY=sk-verify-acp-c07")
	proc := startRealACPSubprocess(t, bin, env, workDir,
		"acp", "--protocol", "openai-responses", "--base-url", llmSrv.URL, "--model", "gpt-5", "--workdir", workDir,
	)

	loopStarted := make(chan struct{})
	var startOnce sync.Once
	proc.client.onUpdate = func(n acpsdk.SessionNotification) {
		if n.Update.ToolCall != nil && n.Update.ToolCall.ToolCallId == "c07-spin" {
			startOnce.Do(func() { close(loopStarted) })
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	if _, err := proc.conn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	sess, err := proc.conn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: workDir, McpServers: []acpsdk.McpServer{}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	// Turn 1: seed variable `survived = 400`.
	r1, err := proc.conn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sess.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("seed variable")},
	})
	if err != nil || r1.StopReason != acpsdk.StopReasonEndTurn {
		t.Fatalf("Turn 1: resp=%+v err=%v", r1, err)
	}

	// Turn 2: start infinite loop and send ACP session/cancel once tool starts.
	go func() {
		select {
		case <-loopStarted:
			time.Sleep(40 * time.Millisecond)
			_ = proc.conn.Cancel(ctx, acpsdk.CancelNotification{SessionId: sess.SessionId})
		case <-ctx.Done():
		}
	}()
	r2, err := proc.conn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sess.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("infinite loop")},
	})
	if err != nil {
		t.Fatalf("Turn 2 err: %v", err)
	}
	if r2.StopReason != acpsdk.StopReasonCancelled {
		t.Fatalf("Turn 2 StopReason = %q, want cancelled", r2.StopReason)
	}

	// Turn 3: verify `survived + 23 === 423` survived soft-interrupt!
	proc.client.resetUpdates()
	r3, err := proc.conn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sess.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("verify survived")},
	})
	if err != nil || r3.StopReason != acpsdk.StopReasonEndTurn {
		t.Fatalf("Turn 3: resp=%+v err=%v", r3, err)
	}
	if !strings.Contains(proc.client.text(), "423") {
		t.Fatalf("variable did not survive ACP session/cancel: %q", proc.client.text())
	}

	// Abrupt client disconnect WITHOUT CloseSession -> subprocess must exit cleanly.
	if err := proc.CloseAndWait(5 * time.Second); err != nil {
		t.Fatalf("subprocess did not clean up and exit on client disconnect: %v", err)
	}

	// Part 2: Verify HostManager directly cleans up HotVMs to 0 and marks Closed on client EOF.
	srv, err := acp.NewServer(acp.Config{
		LLMClient: llm.NewMockClient(),
		WorkDir:   workDir,
	})
	if err != nil {
		t.Fatalf("acp.NewServer: %v", err)
	}
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	serveDone := make(chan error, 1)
	go func() {
		err := srv.Serve(context.Background(), c2sR, s2cW)
		_ = s2cW.Close()
		serveDone <- err
	}()
	t.Cleanup(func() {
		_ = c2sW.Close()
		_ = s2cR.Close()
		_ = srv.Close()
	})
	cc := acpsdk.NewClientSideConnection(&verifyACPClient{}, c2sW, s2cR)
	cc.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := cc.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
		t.Fatalf("in-proc Initialize: %v", err)
	}
	if _, err := cc.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: workDir, McpServers: []acpsdk.McpServer{}}); err != nil {
		t.Fatalf("in-proc NewSession: %v", err)
	}
	if st := srv.HostManager().Stats(); st.HotVMs != 1 {
		t.Fatalf("expected HotVMs=1 before disconnect, got %+v", st)
	}
	_ = c2sW.Close()
	_ = s2cR.Close()
	select {
	case err := <-serveDone:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("Serve returned unexpected error on EOF: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return after client disconnect")
	}
	afterStats := srv.HostManager().Stats()
	if !afterStats.Closed || afterStats.HotVMs != 0 {
		t.Fatalf("HostManager not cleaned up after disconnect: %+v", afterStats)
	}

	recordProtocolEvidence(t, evidence.Record{
		ID:           "C07",
		Layer:        evidence.LayerL3,
		Env:          evidence.EnvSnapshot{Entry: "acp-stdio"},
		SessionID:    string(sess.SessionId),
		ExitCode:     evidence.IntPtr(0),
		Expected:     "ACP session/cancel soft-interrupts preserving variables (400+23=423); client disconnect cleans up host sessions (HotVMs 1->0) and exits subprocess cleanly",
		Actual:       fmt.Sprintf("cancel_stop=%s survived_sum=423 disconnect_hot_vms=%d closed=%v", r2.StopReason, afterStats.HotVMs, afterStats.Closed),
		ReproCommand: "go test -race -count=1 ./verify -run '^TestVerify_C07$'",
	})
}

// TestVerify_C08 verifies the headless `-p --json` contract against local
// scripted HTTP LLM servers: single authoritative turn_end, exit codes
// (0/1/2/124), system prompt replace/append ordering + preflight exit 2,
// step/duration/token/context-window reminders & guardrails, transient stream
// disconnect retry without duplicate tool calls, and unconfirmed external write
// transitioning to pending_verification without replaying.
func TestVerify_C08(t *testing.T) {
	guardCanonicalEvidence(t, "C08", evidence.LayerL3, 0, "cli-p-json", "Headless CLI contract: system prompt override, budgets, -o atomic write, and NDJSON turn_end")
	bin := buildSharedDoroBinary(t)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()

	// 1. Single authoritative turn_end with duration_ms, nullable usage, usage_coverage, exit 0.
	t.Run("single_turn_end_usage_coverage_exit0", func(t *testing.T) {
		handler := llm.NewMockHandler(
			responsesToolCallStep("r1", "c1", `20 + 22`, 30, 10),
			responsesTextStep("r2", "answer is 42", 40, 12),
		)
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)

		stdout, stderr, code, err := runDoroCmd(ctx, bin, isolatedEnv(t, "DORO_API_KEY=sk-verify-c08-1"), t.TempDir(), "",
			"-p", "compute", "--json", "--protocol", "openai-responses", "--base-url", srv.URL, "--model", "gpt-5",
		)
		if err != nil || code != cli.ExitOK {
			t.Fatalf("exit=%d err=%v stderr=%q", code, err, stderr)
		}
		events := decodeNDJSONEvents(t, stdout)
		te := assertSingleTurnEnd(t, events)
		if te.Outcome != agent.OutcomeCompleted || te.ErrorCategory != "" || te.DurationMs < 0 {
			t.Fatalf("unexpected turn_end: %+v", te)
		}
		if te.Usage == nil || te.Usage.InputTokens == nil || *te.Usage.InputTokens != 70 || te.Usage.OutputTokens == nil || *te.Usage.OutputTokens != 22 || te.Usage.TotalTokens != nil {
			t.Fatalf("unexpected nullable usage: %+v", te.Usage)
		}
		if te.UsageCoverage == nil || te.UsageCoverage.Status != agent.UsageCoverageComplete || te.UsageCoverage.ReportedSteps != 2 || te.UsageCoverage.TotalSteps != 2 {
			t.Fatalf("unexpected usage_coverage: %+v", te.UsageCoverage)
		}
		lines := strings.Split(strings.TrimSpace(stdout), "\n")
		lastLine := lines[len(lines)-1]
		if !strings.Contains(lastLine, `"duration_ms":`) || strings.Contains(lastLine, `"total_tokens"`) {
			t.Fatalf("raw turn_end JSON contract violation: %s", lastLine)
		}
	})

	// 2. Exit codes: 1 (budget_exhausted / stream_error), 2 (config_error), 124 (canceled).
	t.Run("exit_codes_1_2_124", func(t *testing.T) {
		// Exit 1: token budget exhausted.
		handlerTok := llm.NewMockHandler(responsesToolCallStep("r1", "c1", `1+1`, 60, 50))
		srvTok := httptest.NewServer(handlerTok)
		t.Cleanup(srvTok.Close)
		out1, _, code1, err := runDoroCmd(ctx, bin, isolatedEnv(t, "DORO_API_KEY=sk-verify-c08-tok"), t.TempDir(), "",
			"-p", "work", "--json", "--protocol", "openai-responses", "--base-url", srvTok.URL, "--model", "gpt-5", "--max-tokens-budget", "100",
		)
		if err != nil || code1 != cli.ExitRuntimeError {
			t.Fatalf("token budget exit=%d want=%d err=%v", code1, cli.ExitRuntimeError, err)
		}
		te1 := assertSingleTurnEnd(t, decodeNDJSONEvents(t, out1))
		if te1.Outcome != agent.OutcomeBudgetExhausted || te1.ErrorCategory != agent.OutcomeBudgetExhausted {
			t.Fatalf("unexpected budget turn_end: %+v", te1)
		}

		// Exit 2: config_error (missing --system-prompt-file) with zero HTTP calls.
		var zeroHits atomic.Int32
		srvZero := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			zeroHits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		t.Cleanup(srvZero.Close)
		out2, _, code2, err := runDoroCmd(ctx, bin, isolatedEnv(t, "DORO_API_KEY=sk-verify-c08-cfg"), t.TempDir(), "",
			"-p", "hi", "--json", "--protocol", "openai-responses", "--base-url", srvZero.URL, "--model", "gpt-5",
			"--system-prompt-file", filepath.Join(t.TempDir(), "missing.md"),
		)
		if err != nil || code2 != cli.ExitSyntaxError {
			t.Fatalf("config error exit=%d want=%d err=%v", code2, cli.ExitSyntaxError, err)
		}
		if zeroHits.Load() != 0 {
			t.Fatalf("preflight config error issued %d model calls, want 0", zeroHits.Load())
		}
		te2 := assertSingleTurnEnd(t, decodeNDJSONEvents(t, out2))
		if te2.Outcome != agent.OutcomeConfigError || te2.ErrorCategory != agent.OutcomeConfigError {
			t.Fatalf("unexpected config_error turn_end: %+v", te2)
		}

		// Exit 124: canceled during active HTTP stream (deterministic AgentInterrupt over real httptest.Server).
		reqStarted := make(chan struct{})
		stopSlow := make(chan struct{})
		var startSlowOnce sync.Once
		srvSlow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			startSlowOnce.Do(func() { close(reqStarted) })
			select {
			case <-r.Context().Done():
			case <-stopSlow:
			case <-time.After(10 * time.Second):
			}
		}))
		t.Cleanup(func() {
			close(stopSlow)
			srvSlow.CloseClientConnections()
			srvSlow.Close()
		})

		intCh := make(chan struct{}, 1)
		var out124, err124 bytes.Buffer
		appCan := cli.NewApp("v0.1.0-verify", strings.NewReader(""), &out124, &err124)
		appCan.Getenv = func(k string) string {
			if k == "DORO_API_KEY" {
				return "sk-verify-c08-can"
			}
			return ""
		}
		appCan.WorkDir = t.TempDir()
		appCan.AgentInterrupt = intCh
		go func() {
			<-reqStarted
			intCh <- struct{}{}
		}()
		code124 := appCan.Run([]string{
			"-p", "wait", "--json", "--protocol", "openai-responses", "--base-url", srvSlow.URL, "--model", "gpt-5",
		})
		if code124 != cli.ExitTimeout {
			t.Fatalf("canceled exit=%d want=%d (stderr=%q)", code124, cli.ExitTimeout, err124.String())
		}
		te124 := assertSingleTurnEnd(t, decodeNDJSONEvents(t, out124.String()))
		if te124.Outcome != agent.OutcomeCanceled || te124.ErrorCategory != agent.OutcomeCanceled {
			t.Fatalf("unexpected canceled turn_end: %+v", te124)
		}
	})

	// 3. System prompt replace & append ordering + preflight exit 2 on invalid UTF-8 / conflict.
	t.Run("system_prompt_replace_append_order_and_preflight", func(t *testing.T) {
		dir := t.TempDir()
		baseFile := filepath.Join(dir, "base.md")
		appendFile := filepath.Join(dir, "append.md")
		badUTF8 := filepath.Join(dir, "bad.bin")
		_ = os.WriteFile(baseFile, append([]byte("\xEF\xBB\xBF"), []byte("BASE_C08")...), 0o600)
		_ = os.WriteFile(appendFile, []byte("APPEND_FILE_C08"), 0o600)
		_ = os.WriteFile(badUTF8, []byte{0xff, 0xfe, 0xfd}, 0o600)

		handler := llm.NewMockHandler(responsesTextStep("r1", "ok", 10, 5))
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)

		// Preflight rejections (bad UTF-8 & mutually exclusive flags) issue 0 HTTP calls.
		for _, badArgs := range [][]string{
			{"-p", "hi", "--json", "--protocol", "openai-responses", "--base-url", srv.URL, "--model", "gpt-5", "--system-prompt-file", badUTF8},
			{"-p", "hi", "--json", "--protocol", "openai-responses", "--base-url", srv.URL, "--model", "gpt-5", "--system-prompt", "X", "--system-prompt-file", baseFile},
		} {
			out, _, code, err := runDoroCmd(ctx, bin, isolatedEnv(t, "DORO_API_KEY=sk-verify-c08-sp"), dir, "", badArgs...)
			if err != nil || code != cli.ExitSyntaxError {
				t.Fatalf("preflight %v exit=%d want=2 err=%v", badArgs, code, err)
			}
			te := assertSingleTurnEnd(t, decodeNDJSONEvents(t, out))
			if te.Outcome != agent.OutcomeConfigError {
				t.Fatalf("preflight %v outcome=%q want=config_error", badArgs, te.Outcome)
			}
		}
		if len(handler.Recorded()) != 0 {
			t.Fatalf("preflight errors sent %d HTTP requests, want 0", len(handler.Recorded()))
		}

		// Valid replace + ordered appends verified directly on the HTTP wire body!
		_, stderr, code, err := runDoroCmd(ctx, bin, isolatedEnv(t, "DORO_API_KEY=sk-verify-c08-sp"), dir, "",
			"-p", "hi", "--json", "--protocol", "openai-responses", "--base-url", srv.URL, "--model", "gpt-5",
			"--system-prompt-file", baseFile,
			"--append-system-prompt", "FIRST_APPEND",
			"--append-system-prompt-file", appendFile,
			"--system", "THIRD_ALIAS",
		)
		if err != nil || code != cli.ExitOK {
			t.Fatalf("system prompt ordering exit=%d err=%v stderr=%q", code, err, stderr)
		}
		recs := handler.Recorded()
		if len(recs) != 1 {
			t.Fatalf("expected 1 HTTP call, got %d", len(recs))
		}
		var wire struct {
			Instructions string `json:"instructions"`
		}
		_ = json.Unmarshal(recs[0].Body, &wire)
		wantSys := "BASE_C08\n\nFIRST_APPEND\n\nAPPEND_FILE_C08\n\nTHIRD_ALIAS"
		if wire.Instructions != wantSys {
			t.Fatalf("wire instructions = %q, want %q", wire.Instructions, wantSys)
		}
	})

	// 4. Step, duration, token, and context-window convergence reminders & guardrails.
	t.Run("step_duration_token_context_guardrails", func(t *testing.T) {
		// (a) Step convergence (--max-steps 4): soft reminder step 3 + final step 4 tools_disabled.
		stepHandler := llm.NewMockHandler(
			responsesToolCallStep("r1", "s1", `1`, 10, 5),
			responsesToolCallStep("r2", "s2", `2`, 10, 5),
			responsesToolCallStep("r3", "s3", `3`, 10, 5),
			responsesTextStep("r4", "converged on final step", 10, 8),
		)
		stepSrv := httptest.NewServer(stepHandler)
		t.Cleanup(stepSrv.Close)
		outStep, stderrStep, codeStep, err := runDoroCmd(ctx, bin, isolatedEnv(t, "DORO_API_KEY=sk-verify-c08-step"), t.TempDir(), "",
			"-p", "go", "--json", "--protocol", "openai-responses", "--base-url", stepSrv.URL, "--model", "gpt-5", "--max-steps", "4",
		)
		if err != nil || codeStep != cli.ExitOK {
			t.Fatalf("step convergence exit=%d err=%v stderr=%q", codeStep, err, stderrStep)
		}
		var stepReminders []agent.LimitReminderEvent
		for _, ev := range decodeNDJSONEvents(t, outStep) {
			if ev.Type == agent.EventLimitReminder && ev.LimitReminder != nil {
				stepReminders = append(stepReminders, *ev.LimitReminder)
			}
		}
		if len(stepReminders) != 2 || stepReminders[0].FinalStep || !stepReminders[1].FinalStep || !stepReminders[1].ToolsDisabled {
			t.Fatalf("unexpected step limit reminders: %+v", stepReminders)
		}

		// (b) Token convergence reminder (--max-tokens-budget 1000; step 1 uses 850 -> remaining 15% triggers token_limit reminder).
		tokHandler := llm.NewMockHandler(
			responsesToolCallStep("r1", "t1", `1+1`, 700, 150),
			responsesTextStep("r2", "wrapped up under token budget", 50, 20),
		)
		tokSrv := httptest.NewServer(tokHandler)
		t.Cleanup(tokSrv.Close)
		outTok, stderrTok, codeTok, err := runDoroCmd(ctx, bin, isolatedEnv(t, "DORO_API_KEY=sk-verify-c08-tokrem"), t.TempDir(), "",
			"-p", "go", "--json", "--protocol", "openai-responses", "--base-url", tokSrv.URL, "--model", "gpt-5", "--max-tokens-budget", "1000",
		)
		if err != nil || codeTok != cli.ExitOK {
			t.Fatalf("token convergence exit=%d err=%v stderr=%q", codeTok, err, stderrTok)
		}
		sawTokenRem := false
		for _, ev := range decodeNDJSONEvents(t, outTok) {
			if ev.Type == agent.EventLimitReminder && ev.LimitReminder != nil && slices.Contains(ev.LimitReminder.Reasons, agent.LimitReminderReasonTokenLimit) {
				sawTokenRem = true
			}
		}
		if !sawTokenRem {
			t.Fatalf("expected token_limit reminder in NDJSON:\n%s", outTok)
		}

		// (c) Duration guardrail (--max-duration 80ms expires during slow LLM call -> budget_exhausted).
		stopDur := make(chan struct{})
		durSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-stopDur:
			case <-time.After(2 * time.Second):
			}
		}))
		t.Cleanup(func() {
			close(stopDur)
			durSrv.CloseClientConnections()
			durSrv.Close()
		})
		outDur, _, codeDur, err := runDoroCmd(ctx, bin, isolatedEnv(t, "DORO_API_KEY=sk-verify-c08-dur"), t.TempDir(), "",
			"-p", "slow", "--json", "--protocol", "openai-responses", "--base-url", durSrv.URL, "--model", "gpt-5", "--max-duration", "80ms",
		)
		if err != nil || codeDur != cli.ExitRuntimeError {
			t.Fatalf("duration budget exit=%d want=1 err=%v", codeDur, err)
		}
		teDur := assertSingleTurnEnd(t, decodeNDJSONEvents(t, outDur))
		if teDur.Outcome != agent.OutcomeBudgetExhausted {
			t.Fatalf("unexpected duration turn_end: %+v", teDur)
		}

		// (d) Context-window guardrail (Anthropic protocol + small --context-window 1000 + large tool result -> context_limit).
		anthHandler := llm.NewMockHandler(llm.MockStep{
			Chunks: []llm.MockChunk{
				{Event: "message_start", Data: `{"type":"message_start","message":{"id":"m1","model":"claude-sonnet-4-5","usage":{"input_tokens":950,"output_tokens":1}}}`},
				{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"run_code","input":{}}}`},
				{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"code\":\"'x'.repeat(2000)\"}"}}`},
				{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
				{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":20}}`},
				{Event: "message_stop", Data: `{"type":"message_stop"}`},
			},
		})
		anthSrv := httptest.NewServer(anthHandler)
		t.Cleanup(anthSrv.Close)
		outCtx, _, codeCtx, err := runDoroCmd(ctx, bin, isolatedEnv(t, "DORO_API_KEY=sk-verify-c08-ctx"), t.TempDir(), "",
			"-p", "overflow", "--json", "--protocol", "anthropic", "--base-url", anthSrv.URL, "--model", "claude-sonnet-4-5",
			"--context-window", "1000", "--max-tokens", "100",
		)
		if err != nil || codeCtx != cli.ExitRuntimeError {
			t.Fatalf("context_limit exit=%d want=1 err=%v", codeCtx, err)
		}
		teCtx := assertSingleTurnEnd(t, decodeNDJSONEvents(t, outCtx))
		if teCtx.Outcome != agent.OutcomeContextLimit || teCtx.ErrorCategory != agent.OutcomeContextLimit {
			t.Fatalf("unexpected context_limit turn_end: %+v", teCtx)
		}
	})

	// 5. Transient stream disconnect retry (no duplicate tool calls) AND unconfirmed external write -> pending_verification.
	t.Run("transient_stream_retry_no_dup_and_pending_verification", func(t *testing.T) {
		// (a) Real binary transient mid-stream EOF retry with external ledger file proving zero duplicate tool calls!
		wsDir := t.TempDir()
		ledgerPath := filepath.Join(wsDir, "retry_ledger.txt")
		if err := os.WriteFile(ledgerPath, []byte("0"), 0o600); err != nil {
			t.Fatal(err)
		}
		toolCode := `const fs=require('fs');const n=parseInt((await fs.read('retry_ledger.txt')).content.trim(),10)+1;await fs.write('retry_ledger.txt',String(n));n`
		argsJSON, _ := json.Marshal(map[string]string{"code": toolCode})
		argsQuoted, _ := json.Marshal(string(argsJSON))

		retryHandler := llm.NewMockHandler(
			// Step 1: execute tool call incrementing external ledger 0 -> 1.
			llm.MockStep{
				Chunks: []llm.MockChunk{
					{Data: fmt.Sprintf(`{"id":"c1","model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_once","type":"function","function":{"name":"run_code","arguments":%s}}]},"finish_reason":"tool_calls"}]}`, string(argsQuoted))},
					{Data: `[DONE]`},
				},
			},
			// Step 2 attempt 1: partial output then abrupt EOF (no [DONE]) -> transient stream error!
			llm.MockStep{
				Chunks: []llm.MockChunk{
					{Data: `{"id":"c2a","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"discarded partial..."}}]}`},
				},
			},
			// Step 2 attempt 2: clean final answer after backoff retry.
			llm.MockStep{
				Chunks: []llm.MockChunk{
					{Data: `{"id":"c2b","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"Retried cleanly once."}}]}`},
					{Data: `{"id":"c2b","model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`},
					{Data: `[DONE]`},
				},
			},
		)
		retrySrv := httptest.NewServer(retryHandler)
		t.Cleanup(retrySrv.Close)

		outRetry, stderrRetry, codeRetry, err := runDoroCmd(ctx, bin, isolatedEnv(t, "DORO_API_KEY=sk-verify-c08-retry"), wsDir, "",
			"-p", "increment once", "--json", "--preset", "coding", "--workdir", wsDir, "--confine-workdir",
			"--protocol", "openai", "--base-url", retrySrv.URL, "--model", "gpt-4o",
		)
		if err != nil || codeRetry != cli.ExitOK {
			t.Fatalf("stream retry exit=%d err=%v stderr=%q", codeRetry, err, stderrRetry)
		}
		retryEvents := decodeNDJSONEvents(t, outRetry)
		teRetry := assertSingleTurnEnd(t, retryEvents)
		if teRetry.Outcome != agent.OutcomeCompleted || teRetry.FinalText != "Retried cleanly once." {
			t.Fatalf("unexpected retry turn_end: %+v", teRetry)
		}
		sawRetryEv := false
		for _, ev := range retryEvents {
			if ev.Type == agent.EventStreamRetry && ev.StreamRetry != nil && ev.StreamRetry.HadPartialOutput {
				sawRetryEv = true
			}
		}
		if !sawRetryEv {
			t.Fatalf("expected stream_retry event with had_partial_output=true:\n%s", outRetry)
		}
		rawLedger, _ := os.ReadFile(ledgerPath)
		if strings.TrimSpace(string(rawLedger)) != "1" {
			t.Fatalf("stream retry duplicated tool execution! ledger=%q want=1", string(rawLedger))
		}

		// (b) Unconfirmed external write transitions to pending_verification without replaying!
		pvHandler := llm.NewMockHandler(
			responsesToolCallStep("r1", "call-write-1", `write_external()`, 15, 8),
			responsesTextStep("r2", "should never be requested", 10, 5),
		)
		pvSrv := httptest.NewServer(pvHandler)
		t.Cleanup(pvSrv.Close)

		httpClient, err := llm.NewClient(llm.Config{
			Protocol: llm.ProtocolOpenAIResponses,
			BaseURL:  pvSrv.URL,
			Model:    "gpt-5",
			APIKey:   llm.NewSecret("sk-verify-c08-pv"),
		}, llm.WithHTTPClient(pvSrv.Client()))
		if err != nil {
			t.Fatalf("llm.NewClient: %v", err)
		}
		var writeCalls atomic.Int32
		pvLoop, err := agent.NewLoop(agent.Config{
			Client: httpClient,
			Runner: agent.RunnerFunc(func(_ context.Context, _ agent.ExecRequest) (agent.ExecResult, error) {
				writeCalls.Add(1)
				return agent.ExecResult{
					Status:      agent.StatusUnconfirmedWrite,
					Unconfirmed: true,
					Notice:      "external write receipt lost; verify state before continuing",
				}, agent.ErrUnconfirmedWrite
			}),
		})
		if err != nil {
			t.Fatalf("NewLoop: %v", err)
		}
		var pvTurnEnd *agent.TurnEndEvent
		pvRes, err := pvLoop.RunTurn(ctx, agent.TurnInput{UserMessage: "write once"}, func(ev agent.Event) error {
			if ev.Type == agent.EventTurnEnd && ev.TurnEnd != nil {
				cp := *ev.TurnEnd
				pvTurnEnd = &cp
			}
			return nil
		})
		if err != nil {
			t.Fatalf("RunTurn err: %v", err)
		}
		if pvRes.StopReason != agent.StopPendingVerification || pvRes.Outcome != agent.OutcomePendingVerification || pvRes.ErrorCategory != agent.OutcomePendingVerification {
			t.Fatalf("unexpected pending_verification result: %+v", pvRes)
		}
		if writeCalls.Load() != 1 || len(pvHandler.Recorded()) != 1 {
			t.Fatalf("unconfirmed write replayed! writeCalls=%d httpCalls=%d want 1/1", writeCalls.Load(), len(pvHandler.Recorded()))
		}
		if pvTurnEnd == nil || pvTurnEnd.Outcome != agent.OutcomePendingVerification {
			t.Fatalf("unexpected pending_verification turn_end: %+v", pvTurnEnd)
		}
	})

	recordProtocolEvidence(t, evidence.Record{
		ID:           "C08",
		Layer:        evidence.LayerL3,
		Env:          evidence.EnvSnapshot{Entry: "cli-p-json"},
		ExitCode:     evidence.IntPtr(0),
		SideEffects:  []string{"stream_retry_ledger=1", "unconfirmed_write_calls=1"},
		Expected:     "Single turn_end, exit codes 0/1/2/124, system prompt ordering & preflight exit 2, step/duration/token/context guardrails, transient stream retry without duplicate tools, and unconfirmed write -> pending_verification without replay",
		Actual:       "all C08 sub-contracts verified against local scripted HTTP LLM servers",
		ReproCommand: "go test -race -count=1 ./verify -run '^TestVerify_C08$'",
	})
}

// TestVerify_C09 verifies `-o` atomic output & `--output-schema`: atomic writes
// & overwrite, failure preservation + temp cleanup, 4-channel decoupling,
// startup schema validation (exit 2 / 0 model calls), native structured output
// wire formats across OpenAI Chat / OpenAI Responses / Anthropic + prompt
// fallback, and at-most-one tool-disabled repair with zero duplicate tool side
// effects & preserved `-o` on repair failure.
func TestVerify_C09(t *testing.T) {
	guardCanonicalEvidence(t, "C09", evidence.LayerL3, 0, "cli-p-schema", "Structured output --output-schema native constraint, fallback, and single tool-disabled repair")
	bin := buildSharedDoroBinary(t)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()

	// 1. `-o` atomic write, existing file overwrite, 4-channel decoupling, and failure preservation.
	t.Run("atomic_output_overwrite_decoupling_and_failure_preservation", func(t *testing.T) {
		dir := t.TempDir()
		outPath := filepath.Join(dir, "nested", "answer.txt")

		// (a) Initial creation in nested dir with --json.
		srv1 := httptest.NewServer(llm.NewMockHandler(responsesTextStep("r1", "最终答案：42 🚀\n第二行", 10, 8)))
		t.Cleanup(srv1.Close)
		stdout1, stderr1, code1, err := runDoroCmd(ctx, bin, isolatedEnv(t, "DORO_API_KEY=sk-verify-c09-1"), dir, "",
			"-p", "answer", "--json", "-o", outPath, "--protocol", "openai-responses", "--base-url", srv1.URL, "--model", "gpt-5",
		)
		if err != nil || code1 != cli.ExitOK {
			t.Fatalf("step 1 exit=%d err=%v stderr=%q", code1, err, stderr1)
		}
		got1, err := os.ReadFile(outPath)
		if err != nil || string(got1) != "最终答案：42 🚀\n第二行" {
			t.Fatalf("-o content=%q err=%v", string(got1), err)
		}
		te1 := assertSingleTurnEnd(t, decodeNDJSONEvents(t, stdout1))
		if te1.Outcome != agent.OutcomeCompleted || stderr1 != "" {
			t.Fatalf("unexpected step1 turn_end=%+v stderr=%q", te1, stderr1)
		}

		// (b) Overwrite existing target via --output-last-message with tool logs on stderr (4-channel decoupling).
		srv2 := httptest.NewServer(llm.NewMockHandler(
			responsesToolCallStep("r1", "c1", `console.log("c09-tool-diag"); 99`, 10, 6),
			responsesTextStep("r2", "OVERWRITTEN_OK", 12, 4),
		))
		t.Cleanup(srv2.Close)
		stdout2, stderr2, code2, err := runDoroCmd(ctx, bin, isolatedEnv(t, "DORO_API_KEY=sk-verify-c09-2"), dir, "",
			"-p", "overwrite", "--output-last-message", outPath, "--protocol", "openai-responses", "--base-url", srv2.URL, "--model", "gpt-5",
		)
		if err != nil || code2 != cli.ExitOK {
			t.Fatalf("step 2 exit=%d err=%v stderr=%q", code2, err, stderr2)
		}
		got2, _ := os.ReadFile(outPath)
		if string(got2) != "OVERWRITTEN_OK" || strings.TrimSpace(stdout2) != "OVERWRITTEN_OK" || !strings.Contains(stderr2, "c09-tool-diag") || strings.Contains(string(got2), "c09-tool-diag") {
			t.Fatalf("4-channel decoupling violation: file=%q stdout=%q stderr=%q", string(got2), stdout2, stderr2)
		}

		// (c) Stream failure preserves existing -o target & leaves zero .doro-out-* temp files.
		srvErr := httptest.NewServer(llm.NewMockHandler(llm.MockStep{
			StatusCode:  http.StatusBadRequest,
			ContentType: "application/json",
			Body:        `{"error":{"message":"bad request"}}`,
		}))
		t.Cleanup(srvErr.Close)
		outErr, _, codeErr, err := runDoroCmd(ctx, bin, isolatedEnv(t, "DORO_API_KEY=sk-verify-c09-err"), dir, "",
			"-p", "fail", "--json", "-o", outPath, "--protocol", "openai-responses", "--base-url", srvErr.URL, "--model", "gpt-5",
		)
		if err != nil || codeErr != cli.ExitRuntimeError {
			t.Fatalf("stream error exit=%d want=1 err=%v", codeErr, err)
		}
		teErr := assertSingleTurnEnd(t, decodeNDJSONEvents(t, outErr))
		if teErr.Outcome != agent.OutcomeStreamError {
			t.Fatalf("expected stream_error, got %+v", teErr)
		}
		afterErr, _ := os.ReadFile(outPath)
		if string(afterErr) != "OVERWRITTEN_OK" {
			t.Fatalf("existing -o file mutated on stream error: %q", string(afterErr))
		}

		// (d) Target is an existing directory -> output_write_error + exit 1 + zero temp files.
		targetDir := filepath.Join(dir, "dir-target")
		_ = os.MkdirAll(targetDir, 0o755)
		srvDir := httptest.NewServer(llm.NewMockHandler(responsesTextStep("r1", "valid text", 10, 4)))
		t.Cleanup(srvDir.Close)
		outDir, _, codeDir, err := runDoroCmd(ctx, bin, isolatedEnv(t, "DORO_API_KEY=sk-verify-c09-dir"), dir, "",
			"-p", "write-dir", "--json", "-o", targetDir, "--protocol", "openai-responses", "--base-url", srvDir.URL, "--model", "gpt-5",
		)
		if err != nil || codeDir != cli.ExitRuntimeError {
			t.Fatalf("dir target exit=%d want=1 err=%v", codeDir, err)
		}
		teDir := assertSingleTurnEnd(t, decodeNDJSONEvents(t, outDir))
		if teDir.Outcome != agent.OutcomeOutputWriteError {
			t.Fatalf("expected output_write_error, got %+v", teDir)
		}
		for _, checkDir := range []string{dir, filepath.Dir(outPath)} {
			entries, _ := os.ReadDir(checkDir)
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".doro-out-") {
					t.Fatalf("leftover temp file %q in %q", e.Name(), checkDir)
				}
			}
		}
	})

	// 2. `--output-schema` startup validation (exit 2, zero model calls).
	t.Run("output_schema_startup_validation_exit2_zero_calls", func(t *testing.T) {
		dir := t.TempDir()
		badDialect := filepath.Join(dir, "draft04.json")
		badKeyword := filepath.Join(dir, "typo.json")
		badFormat := filepath.Join(dir, "format.json")
		extRef := filepath.Join(dir, "extref.json")
		_ = os.WriteFile(badDialect, []byte(`{"$schema":"http://json-schema.org/draft-04/schema#","type":"object"}`), 0o600)
		_ = os.WriteFile(badKeyword, []byte(`{"type":"object","requird":["ok"]}`), 0o600)
		_ = os.WriteFile(badFormat, []byte(`{"type":"object","properties":{"e":{"type":"string","format":"email"}}}`), 0o600)
		_ = os.WriteFile(extRef, []byte(`{"$ref":"https://example.com/schema.json"}`), 0o600)

		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)

		for _, schemaFile := range []string{badDialect, badKeyword, badFormat, extRef} {
			out, _, code, err := runDoroCmd(ctx, bin, isolatedEnv(t, "DORO_API_KEY=sk-verify-c09-val"), dir, "",
				"-p", "hi", "--json", "--protocol", "openai-responses", "--base-url", srv.URL, "--model", "gpt-5",
				"--output-schema", schemaFile,
			)
			if err != nil || code != cli.ExitSyntaxError {
				t.Fatalf("bad schema %s exit=%d want=2 err=%v", filepath.Base(schemaFile), code, err)
			}
			te := assertSingleTurnEnd(t, decodeNDJSONEvents(t, out))
			if te.Outcome != agent.OutcomeConfigError {
				t.Fatalf("bad schema %s outcome=%q want=config_error", filepath.Base(schemaFile), te.Outcome)
			}
		}
		if calls.Load() != 0 {
			t.Fatalf("bad schemas triggered %d model calls, want 0", calls.Load())
		}
	})

	// 3. Native structured output wire formats across OpenAI Chat, OpenAI Responses, Anthropic + prompt fallback.
	t.Run("native_constraints_across_protocols_and_prompt_fallback", func(t *testing.T) {
		dir := t.TempDir()
		schemaPath := filepath.Join(dir, "result.schema.json")
		_ = os.WriteFile(schemaPath, []byte(`{"type":"object","properties":{"value":{"type":"integer"}},"required":["value"],"additionalProperties":false}`), 0o600)

		// (a) OpenAI Chat native (gpt-4o) vs prompt fallback (deepseek-chat).
		oaiStep := llm.MockStep{
			Chunks: []llm.MockChunk{
				{Data: `{"id":"c1","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"{\"value\":42}"}}]}`},
				{Data: `{"id":"c1","model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`},
				{Data: `[DONE]`},
			},
		}
		oaiHandler := llm.NewMockHandler(oaiStep, oaiStep)
		oaiSrv := httptest.NewServer(oaiHandler)
		t.Cleanup(oaiSrv.Close)

		for _, modelName := range []string{"gpt-4o", "deepseek-chat"} {
			_, stderr, code, err := runDoroCmd(ctx, bin, isolatedEnv(t, "DORO_API_KEY=sk-verify-c09-oai"), dir, "",
				"-p", "return 42", "--protocol", "openai", "--base-url", oaiSrv.URL, "--model", modelName, "--output-schema", schemaPath,
			)
			if err != nil || code != cli.ExitOK {
				t.Fatalf("openai %s exit=%d err=%v stderr=%q", modelName, code, err, stderr)
			}
		}
		oaiRecs := oaiHandler.Recorded()
		var oaiNative, oaiFallback map[string]any
		_ = json.Unmarshal(oaiRecs[0].Body, &oaiNative)
		_ = json.Unmarshal(oaiRecs[1].Body, &oaiFallback)
		if _, ok := oaiNative["response_format"]; !ok {
			t.Fatalf("OpenAI Chat gpt-4o missing response_format: %s", string(oaiRecs[0].Body))
		}
		if _, hasRF := oaiFallback["response_format"]; hasRF || !strings.Contains(string(oaiRecs[1].Body), "[Output Schema Requirement]") {
			t.Fatalf("OpenAI Chat deepseek-chat did not use prompt fallback: %s", string(oaiRecs[1].Body))
		}

		// (b) OpenAI Responses native (gpt-5).
		respHandler := llm.NewMockHandler(responsesTextStep("r1", `{"value":42}`, 10, 5))
		respSrv := httptest.NewServer(respHandler)
		t.Cleanup(respSrv.Close)
		_, stderr, code, err := runDoroCmd(ctx, bin, isolatedEnv(t, "DORO_API_KEY=sk-verify-c09-resp"), dir, "",
			"-p", "return 42", "--protocol", "openai-responses", "--base-url", respSrv.URL, "--model", "gpt-5", "--output-schema", schemaPath,
		)
		if err != nil || code != cli.ExitOK {
			t.Fatalf("openai-responses exit=%d err=%v stderr=%q", code, err, stderr)
		}
		var respWire map[string]any
		_ = json.Unmarshal(respHandler.Recorded()[0].Body, &respWire)
		textObj, _ := respWire["text"].(map[string]any)
		if textObj == nil || textObj["format"] == nil {
			t.Fatalf("OpenAI Responses gpt-5 missing text.format: %s", string(respHandler.Recorded()[0].Body))
		}

		// (c) Anthropic native (claude-sonnet-4-6) vs legacy fallback (claude-3-5-sonnet-20241022).
		anthStep := llm.MockStep{
			Chunks: []llm.MockChunk{
				{Event: "message_start", Data: `{"type":"message_start","message":{"id":"m1","model":"claude-sonnet-4-6","usage":{"input_tokens":10,"output_tokens":1}}}`},
				{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
				{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"{\"value\":42}"}}`},
				{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
				{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":6}}`},
				{Event: "message_stop", Data: `{"type":"message_stop"}`},
			},
		}
		anthHandler := llm.NewMockHandler(anthStep, anthStep)
		anthSrv := httptest.NewServer(anthHandler)
		t.Cleanup(anthSrv.Close)
		for _, modelName := range []string{"claude-sonnet-4-6", "claude-3-5-sonnet-20241022"} {
			_, stderr, code, err := runDoroCmd(ctx, bin, isolatedEnv(t, "DORO_API_KEY=sk-verify-c09-ant"), dir, "",
				"-p", "return 42", "--protocol", "anthropic", "--base-url", anthSrv.URL, "--model", modelName, "--output-schema", schemaPath,
			)
			if err != nil || code != cli.ExitOK {
				t.Fatalf("anthropic %s exit=%d err=%v stderr=%q", modelName, code, err, stderr)
			}
		}
		anthRecs := anthHandler.Recorded()
		var anthNative, anthFallback map[string]any
		_ = json.Unmarshal(anthRecs[0].Body, &anthNative)
		_ = json.Unmarshal(anthRecs[1].Body, &anthFallback)
		oc, _ := anthNative["output_config"].(map[string]any)
		if oc == nil || oc["format"] == nil {
			t.Fatalf("Anthropic claude-sonnet-4-6 missing output_config.format: %s", string(anthRecs[0].Body))
		}
		if ocFb, _ := anthFallback["output_config"].(map[string]any); (ocFb != nil && ocFb["format"] != nil) || !strings.Contains(string(anthRecs[1].Body), "[Output Schema Requirement]") {
			t.Fatalf("Anthropic claude-3-5 did not use prompt fallback: %s", string(anthRecs[1].Body))
		}
	})

	// 4. At-most-one tool-disabled repair with ZERO duplicate tool side effects + failure preservation.
	t.Run("single_tool_disabled_repair_and_failure_preservation", func(t *testing.T) {
		wsDir := t.TempDir()
		schemaPath := filepath.Join(wsDir, "val.schema.json")
		_ = os.WriteFile(schemaPath, []byte(`{"type":"object","properties":{"value":{"type":"integer"}},"required":["value"],"additionalProperties":false}`), 0o600)

		// Subcase A: repair succeeds with zero duplicate side effects on external ledger.
		ledgerPath := filepath.Join(wsDir, "schema_ledger.txt")
		_ = os.WriteFile(ledgerPath, []byte("0"), 0o600)
		outOK := filepath.Join(wsDir, "repaired.json")

		incJS := `const fs=require('fs');const n=parseInt((await fs.read('schema_ledger.txt')).content.trim(),10)+1;await fs.write('schema_ledger.txt',String(n));42`
		repHandler := llm.NewMockHandler(
			responsesToolCallStep("r1", "c1", incJS, 15, 10),
			responsesTextStep("r2", `Answer: {"value":42}`, 20, 8),
			responsesTextStep("r3", `{"value":42}`, 25, 6),
		)
		repSrv := httptest.NewServer(repHandler)
		t.Cleanup(repSrv.Close)

		stdoutA, stderrA, codeA, err := runDoroCmd(ctx, bin, isolatedEnv(t, "DORO_API_KEY=sk-verify-c09-rep"), wsDir, "",
			"-p", "compute", "--json", "--preset", "coding", "--workdir", wsDir, "--confine-workdir",
			"--protocol", "openai-responses", "--base-url", repSrv.URL, "--model", "gpt-5",
			"--output-schema", schemaPath, "-o", outOK,
		)
		if err != nil || codeA != cli.ExitOK {
			t.Fatalf("repair success exit=%d err=%v stderr=%q", codeA, err, stderrA)
		}
		gotOutA, _ := os.ReadFile(outOK)
		if string(gotOutA) != `{"value":42}` {
			t.Fatalf("-o after repair = %q", string(gotOutA))
		}
		gotLedger, _ := os.ReadFile(ledgerPath)
		if strings.TrimSpace(string(gotLedger)) != "1" {
			t.Fatalf("repair duplicated tool side effect! ledger=%q want=1", string(gotLedger))
		}
		recsA := repHandler.Recorded()
		if len(recsA) != 3 {
			t.Fatalf("expected 3 HTTP calls (tool, invalid, repair), got %d", len(recsA))
		}
		var req3 map[string]any
		_ = json.Unmarshal(recsA[2].Body, &req3)
		if _, hasTools := req3["tools"]; hasTools {
			t.Fatalf("repair step MUST disable tools, got %v", req3["tools"])
		}
		var sawValFailed bool
		for _, ev := range decodeNDJSONEvents(t, stdoutA) {
			if ev.Type == agent.EventOutputValidationFailed && ev.OutputValidationFailed != nil && ev.OutputValidationFailed.WillRepair {
				sawValFailed = true
			}
		}
		if !sawValFailed {
			t.Fatalf("missing output_validation_failed(will_repair=true) event")
		}

		// Subcase B: repair still fails -> stops after 1 repair (2 HTTP calls), output_invalid, exit 1, preserves -o!
		outFail := filepath.Join(wsDir, "keep-existing.json")
		const sentinel = `{"value":999}`
		_ = os.WriteFile(outFail, []byte(sentinel), 0o600)

		failHandler := llm.NewMockHandler(
			responsesTextStep("r1", "not json 1", 10, 5),
			responsesTextStep("r2", "not json 2", 12, 5),
			responsesTextStep("r3", `{"value":1}`, 10, 5), // must NEVER be reached!
		)
		failSrv := httptest.NewServer(failHandler)
		t.Cleanup(failSrv.Close)

		stdoutB, _, codeB, err := runDoroCmd(ctx, bin, isolatedEnv(t, "DORO_API_KEY=sk-verify-c09-fail"), wsDir, "",
			"-p", "fail", "--json", "--protocol", "openai-responses", "--base-url", failSrv.URL, "--model", "gpt-5",
			"--output-schema", schemaPath, "-o", outFail,
		)
		if err != nil || codeB != cli.ExitRuntimeError {
			t.Fatalf("repair failure exit=%d want=1 err=%v", codeB, err)
		}
		if len(failHandler.Recorded()) != 2 {
			t.Fatalf("expected at-most-one repair (2 HTTP requests), got %d", len(failHandler.Recorded()))
		}
		teB := assertSingleTurnEnd(t, decodeNDJSONEvents(t, stdoutB))
		if teB.Outcome != agent.OutcomeOutputInvalid || teB.ErrorCategory != agent.OutcomeOutputInvalid {
			t.Fatalf("unexpected failed-repair turn_end: %+v", teB)
		}
		preserved, _ := os.ReadFile(outFail)
		if string(preserved) != sentinel {
			t.Fatalf("pre-existing -o file overwritten on output_invalid: %q", string(preserved))
		}
	})

	recordProtocolEvidence(t, evidence.Record{
		ID:           "C09",
		Layer:        evidence.LayerL3,
		Env:          evidence.EnvSnapshot{Entry: "cli-p-schema"},
		ExitCode:     evidence.IntPtr(0),
		SideEffects:  []string{"repair_external_ledger=1", "failed_repair_preserved_target=true"},
		Expected:     "-o atomic write/overwrite/failure preservation, startup schema validation exit 2 (0 calls), native constraints across 3 protocols + fallback, at-most-one tool-disabled repair with 0 duplicate side effects",
		Actual:       "all C09 atomic -o, startup validation, 3-protocol native/fallback, and repair contracts verified",
		ReproCommand: "go test -race -count=1 ./verify -run '^TestVerify_C09$'",
	})
}

// TestVerify_C10 verifies real built `doro` binary L3 CLI checks:
// `doro version`, `doro smoke`, `doro run` (argv, stdin, shebang, exit codes),
// downstream `--mcp-server` bridge (local HTTP and stdio test MCP servers),
// and frontend policy differences across `doro` / `run` / `-p` / `mcp` / `acp`.
func TestVerify_C10(t *testing.T) {
	guardCanonicalEvidence(t, "C10", evidence.LayerL3, 0, "cli-binary", "Built CGO_ENABLED=0 binary version/smoke/run/repl/shebang/downstream-MCP contracts")
	bin := buildSharedDoroBinary(t)
	env := isolatedEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()

	// 1. `doro version`
	verOut, verErr, verCode, err := runDoroCmd(ctx, bin, env, t.TempDir(), "", "version")
	if err != nil || verCode != 0 || !strings.Contains(verOut, "doro ") {
		t.Fatalf("doro version failed: code=%d err=%v out=%q stderr=%q", verCode, err, verOut, verErr)
	}

	// 2. `doro smoke`
	smokeOut, smokeErr, smokeCode, err := runDoroCmd(ctx, bin, env, t.TempDir(), "", "smoke")
	if err != nil || smokeCode != 0 {
		t.Fatalf("doro smoke failed: code=%d err=%v stderr=%q", smokeCode, err, smokeErr)
	}
	var smokeParsed struct {
		Turn1 struct {
			Status string  `json:"status"`
			Result float64 `json:"result"`
		} `json:"turn1"`
		Turn2 struct {
			Status string   `json:"status"`
			Result []string `json:"result"`
		} `json:"turn2"`
	}
	if err := json.Unmarshal([]byte(smokeOut), &smokeParsed); err != nil {
		t.Fatalf("unmarshal smoke JSON %q: %v", smokeOut, err)
	}
	if smokeParsed.Turn1.Status != "completed" || smokeParsed.Turn1.Result != 1 ||
		smokeParsed.Turn2.Status != "completed" || len(smokeParsed.Turn2.Result) != 1 || smokeParsed.Turn2.Result[0] != "parser" {
		t.Fatalf("unexpected smoke output: %+v", smokeParsed)
	}

	// 3. `doro run` (argv, stdin, shebang, exit codes 0 / custom / 1 / 2 / 124).
	t.Run("doro_run_argv_stdin_shebang_exit_codes", func(t *testing.T) {
		ws := t.TempDir()
		writeJS := func(name, body string) string {
			p := filepath.Join(ws, name)
			if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			return p
		}

		// argv + shebang
		argvScript := writeJS("argv.js", "#!/usr/bin/env -S doro run\n({ argv: process.argv.slice(2), sum: 40 + 2 })\n")
		out, stderr, code, err := runDoroCmd(ctx, bin, env, ws, "", "run", argvScript, "alpha", "beta")
		if err != nil || code != cli.ExitOK {
			t.Fatalf("argv/shebang exit=%d err=%v stderr=%q", code, err, stderr)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &parsed); err != nil {
			t.Fatalf("unmarshal argv output %q: %v", out, err)
		}
		if !reflect.DeepEqual(parsed["argv"], []any{"alpha", "beta"}) || parsed["sum"] != float64(42) {
			t.Fatalf("argv/shebang mismatch: %+v", parsed)
		}

		// shebang preserves 1-based line number on error
		shebangErr := writeJS("shebang_err.js", "#!/usr/bin/env -S doro run\nconst ok = 1;\nnoSuchSymbol.boom\n")
		outSE, _, codeSE, err := runDoroCmd(ctx, bin, env, ws, "", "run", "--json", shebangErr)
		if err != nil || codeSE != cli.ExitRuntimeError {
			t.Fatalf("shebang runtime error exit=%d want=1 err=%v", codeSE, err)
		}
		var seReceipt mode.Result
		if err := json.Unmarshal([]byte(outSE), &seReceipt); err != nil || seReceipt.Error == nil || seReceipt.Error.Line != 3 {
			t.Fatalf("shebang error line mismatch: %+v err=%v", seReceipt.Error, err)
		}

		// stdin via `doro run -` and via `process.stdin.text()`
		outDash, stderrDash, codeDash, err := runDoroCmd(ctx, bin, env, ws, `21 * 2`, "run", "-")
		if err != nil || codeDash != cli.ExitOK || strings.TrimSpace(outDash) != "42" {
			t.Fatalf("run - failed: code=%d out=%q err=%v stderr=%q", codeDash, outDash, err, stderrDash)
		}
		stdinScript := writeJS("stdin.js", `(await process.stdin.text()).trim().toUpperCase()`)
		outStdin, stderrStdin, codeStdin, err := runDoroCmd(ctx, bin, env, ws, "hello c10\n", "run", stdinScript)
		if err != nil || codeStdin != cli.ExitOK || strings.TrimSpace(outStdin) != `"HELLO C10"` {
			t.Fatalf("process.stdin.text() failed: code=%d out=%q err=%v stderr=%q", codeStdin, outStdin, err, stderrStdin)
		}

		// Exit codes: custom process.exit(7), runtime error (1), syntax error (2), timeout (124).
		exit7 := writeJS("exit7.js", `process.exit(7); console.log("never");`)
		_, _, c7, err := runDoroCmd(ctx, bin, env, ws, "", "run", exit7)
		if err != nil || c7 != 7 {
			t.Fatalf("process.exit(7) code=%d want=7 err=%v", c7, err)
		}
		synErr := writeJS("syn.js", `const bad = ;`)
		_, _, c2, err := runDoroCmd(ctx, bin, env, ws, "", "run", synErr)
		if err != nil || c2 != cli.ExitSyntaxError {
			t.Fatalf("syntax error code=%d want=2 err=%v", c2, err)
		}
		toScript := writeJS("timeout.js", `while (true) {}`)
		_, _, c124, err := runDoroCmd(ctx, bin, env, ws, "", "run", "--timeout", "120ms", toScript)
		if err != nil || c124 != cli.ExitTimeout {
			t.Fatalf("timeout code=%d want=124 err=%v", c124, err)
		}
	})

	// 4. Downstream `--mcp-server` bridge (both local HTTP MCP server and local stdio MCP server).
	t.Run("downstream_mcp_server_http_and_stdio", func(t *testing.T) {
		ws := t.TempDir()
		httpSrv := startLocalDownstreamHTTPMCPServer(t)

		// Prepend bin's directory to PATH so `stdio:doro mcp --no-archive` resolves without space issues.
		binDir := filepath.Dir(bin)
		binName := filepath.Base(bin)
		pathVal := os.Getenv("PATH")
		bridgeEnv := isolatedEnv(t, "PATH="+binDir+string(os.PathListSeparator)+pathVal)

		script := filepath.Join(ws, "bridge.js")
		js := `
			const calc = require("mcp/calc");
			const sub = require("mcp/sub");
			const httpRes = await calc.call("add", { a: 17, b: 25 });
			const stdioRes = await sub.call("run_code", { code: "6 * 7" });
			({
				servers: require("mcp").servers().sort(),
				httpSum: httpRes.sum,
				stdioResult: stdioRes.result
			})
		`
		if err := os.WriteFile(script, []byte(js), 0o600); err != nil {
			t.Fatal(err)
		}
		out, stderr, code, err := runDoroCmd(ctx, bin, bridgeEnv, ws, "",
			"run",
			"--mcp-server", "calc="+httpSrv.URL,
			"--mcp-server", fmt.Sprintf("sub=stdio:%s mcp --no-archive", binName),
			script,
		)
		if err != nil || code != cli.ExitOK {
			t.Fatalf("downstream mcp bridge failed: code=%d err=%v out=%q stderr=%q", code, err, out, stderr)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &parsed); err != nil {
			t.Fatalf("unmarshal bridge output %q: %v", out, err)
		}
		if !reflect.DeepEqual(parsed["servers"], []any{"calc", "sub"}) || parsed["httpSum"] != float64(42) || parsed["stdioResult"] != float64(42) {
			t.Fatalf("downstream mcp bridge result mismatch: %+v", parsed)
		}
	})

	// 5. Frontend policy differences across `doro` / `run` / `-p` / `mcp` / `acp` via real `--show-config`.
	t.Run("frontend_policy_differences", func(t *testing.T) {
		type policyExpect struct {
			name            string
			args            []string
			wantMode        cli.Mode
			wantPresets     []string
			wantTimeoutMS   int64
			wantMaxResult   int
			wantMaxLog      int
			wantModelConfig bool
		}
		cases := []policyExpect{
			{
				name:            "doro_interactive",
				args:            []string{"--show-config"},
				wantMode:        cli.ModeAgent,
				wantPresets:     []string{"coding"},
				wantTimeoutMS:   30000,
				wantMaxResult:   mode.DefaultMaxResultBytes,
				wantMaxLog:      mode.DefaultMaxLogBytes,
				wantModelConfig: true,
			},
			{
				name:            "doro_run",
				args:            []string{"run", "--show-config"},
				wantMode:        cli.ModeRun,
				wantPresets:     []string{"coding"},
				wantTimeoutMS:   0,
				wantMaxResult:   mode.DefaultMaxResultBytes,
				wantMaxLog:      mode.DefaultMaxLogBytes,
				wantModelConfig: false,
			},
			{
				name:            "doro_prompt",
				args:            []string{"-p", "hi", "--show-config"},
				wantMode:        cli.ModePrompt,
				wantPresets:     []string{},
				wantTimeoutMS:   30000,
				wantMaxResult:   mode.DefaultMaxResultBytes,
				wantMaxLog:      mode.DefaultMaxLogBytes,
				wantModelConfig: true,
			},
			{
				name:            "doro_mcp",
				args:            []string{"mcp", "--show-config"},
				wantMode:        cli.ModeMCP,
				wantPresets:     []string{},
				wantTimeoutMS:   120000,
				wantMaxResult:   mode.DefaultMaxResultBytes,
				wantMaxLog:      mcpserver.DefaultMaxLogBytes,
				wantModelConfig: false,
			},
			{
				name:            "doro_acp",
				args:            []string{"acp", "--show-config"},
				wantMode:        cli.Mode("acp"),
				wantPresets:     []string{},
				wantTimeoutMS:   30000,
				wantMaxResult:   mode.DefaultMaxResultBytes,
				wantMaxLog:      mode.DefaultMaxLogBytes,
				wantModelConfig: true,
			},
		}

		for _, tc := range cases {
			out, stderr, code, err := runDoroCmd(ctx, bin, env, t.TempDir(), "", tc.args...)
			if err != nil || code != cli.ExitOK {
				t.Fatalf("%s --show-config failed: code=%d err=%v stderr=%q", tc.name, code, err, stderr)
			}
			var eff cli.EffectiveConfig
			if err := json.Unmarshal([]byte(out), &eff); err != nil {
				t.Fatalf("%s unmarshal EffectiveConfig: %v (raw=%q)", tc.name, err, out)
			}
			if eff.Mode != tc.wantMode ||
				!reflect.DeepEqual(eff.Presets, tc.wantPresets) ||
				eff.TimeoutMS != tc.wantTimeoutMS ||
				eff.MaxResultBytes != tc.wantMaxResult ||
				eff.MaxLogBytes != tc.wantMaxLog ||
				eff.ModelConfigUsed != tc.wantModelConfig {
				t.Fatalf("%s policy mismatch: got=%+v want(mode=%q presets=%v timeout=%dms res=%d log=%d model=%v)",
					tc.name, eff, tc.wantMode, tc.wantPresets, tc.wantTimeoutMS, tc.wantMaxResult, tc.wantMaxLog, tc.wantModelConfig)
			}
		}
	})

	recordProtocolEvidence(t, evidence.Record{
		ID:           "C10",
		Layer:        evidence.LayerL3,
		Env:          evidence.EnvSnapshot{Entry: "cli-binary"},
		ExitCode:     evidence.IntPtr(0),
		Expected:     "Real doro binary passes version, smoke, run (argv/stdin/shebang/exit codes 0/7/1/2/124), downstream HTTP+stdio --mcp-server bridge, and 5-frontend policy matrix",
		Actual:       "version/smoke/run/mcp-bridge(http+stdio)/5-frontend-policies all verified on CGO_ENABLED=0 binary",
		ReproCommand: "go test -race -count=1 ./verify -run '^TestVerify_C10$'",
	})
}
