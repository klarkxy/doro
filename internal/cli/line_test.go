package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/mode"
)

func scriptedTwoStepClient() *llm.MockClient {
	return llm.NewMockClient(
		// Step 1: stream text + emit run_code tool call using side-effecting host module.
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "Computing... "})
			tc := llm.ToolCall{
				ID:        "call-1",
				Name:      "run_code",
				Arguments: json.RawMessage(`{"code":"const s = require(\"parity/store\"); console.log(\"store-step\"); s.add(21); s.add(21)"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			u := llm.Usage{InputTokens: llm.Int64Ptr(12), OutputTokens: llm.Int64Ptr(8)}
			_ = emit(llm.Event{Type: llm.EventUsage, Model: "mock-model-v1", Usage: &u})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{
				Model:      "mock-model-v1",
				Content:    "Computing... ",
				ToolCalls:  []llm.ToolCall{tc},
				Usage:      u,
				StopReason: llm.StopReasonToolUse,
			}, nil
		},
		// Step 2: read tool_result from history and emit final answer.
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			answer := "Answer is 42."
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "Answer is "})
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "42."})
			u := llm.Usage{InputTokens: llm.Int64Ptr(20), OutputTokens: llm.Int64Ptr(5)}
			_ = emit(llm.Event{Type: llm.EventUsage, Model: "mock-model-v1", Usage: &u})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{
				Model:      "mock-model-v1",
				Content:    answer,
				Usage:      u,
				StopReason: llm.StopReasonEndTurn,
			}, nil
		},
	)
}

func TestAgent_ThreeWayParityLineModePrintJSONAndInProcess(t *testing.T) {
	type parityOutcome struct {
		finalText      string
		sideEffectSum  int64
		permissionHits int32
		toolResults    []string
	}

	makeStorePreset := func(sum *atomic.Int64) preset.Preset {
		return preset.FuncPreset{
			PresetName:        "parity",
			PresetDescription: "test store with observable side effects",
			ApplyFunc: func(ctx context.Context, opts preset.ApplyOptions, reg *mode.StaticRegistry) error {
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
		return agent.PermissionDeciderFunc(func(_ context.Context, req agent.PermissionRequest) (agent.PermissionReply, error) {
			hits.Add(1)
			return agent.PermissionReply{Decision: agent.PermissionAllow, Reason: "approved-once"}, nil
		})
	}

	// (a) Interactive window (`doro --trust-mode --preset parity`) using comment sugar `// ...`.
	var lineSum atomic.Int64
	var linePerm atomic.Int32
	appLine, outLine, errLine := newTestApp("// compute 21+21\nexit()\n", emptyEnv)
	if err := appLine.Presets.Register(makeStorePreset(&lineSum)); err != nil {
		t.Fatalf("register parity preset: %v", err)
	}
	appLine.LLMClient = scriptedTwoStepClient()
	appLine.PermissionDecider = makeDecider(&linePerm)
	if code := appLine.Run([]string{"--trust-mode", "--preset", "parity"}); code != ExitOK {
		t.Fatalf("window mode exit = %d, stderr = %q", code, errLine.String())
	}
	if !strings.Contains(outLine.String(), "store-step") || !strings.Contains(outLine.String(), "42") {
		t.Fatalf("window mode missing tool log/result on stdout:\nstdout:\n%s\nstderr:\n%s", outLine.String(), errLine.String())
	}
	var extractedLines []string
	for _, ln := range strings.Split(outLine.String(), "\n") {
		if strings.HasPrefix(ln, "  ") {
			continue
		}
		trimmed := strings.TrimSpace(ln)
		if trimmed == "" || (strings.HasPrefix(trimmed, "'") && strings.HasSuffix(trimmed, "'")) {
			continue
		}
		extractedLines = append(extractedLines, trimmed)
	}
	outA := parityOutcome{
		finalText:      strings.Join(extractedLines, " "),
		sideEffectSum:  lineSum.Load(),
		permissionHits: linePerm.Load(),
	}

	// (b) One-shot `-p --json` (`doro -p "compute 21+21" --json --trust-mode --preset parity`).
	var jsonSum atomic.Int64
	var jsonPerm atomic.Int32
	appJSON, outJSON, errJSON := newTestApp("", emptyEnv)
	if err := appJSON.Presets.Register(makeStorePreset(&jsonSum)); err != nil {
		t.Fatalf("register parity preset: %v", err)
	}
	appJSON.LLMClient = scriptedTwoStepClient()
	appJSON.PermissionDecider = makeDecider(&jsonPerm)
	if code := appJSON.Run([]string{"-p", "compute 21+21", "--json", "--trust-mode", "--preset", "parity"}); code != ExitOK {
		t.Fatalf("-p --json exit = %d, stderr = %q", code, errJSON.String())
	}
	rawLines := strings.Split(strings.TrimSpace(outJSON.String()), "\n")
	var jsonEvents []agent.Event
	var streamedText strings.Builder
	var jsonTurnEnd *agent.TurnEndEvent
	for i, line := range rawLines {
		var ev agent.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("NDJSON line %d invalid JSON %q: %v", i, line, err)
		}
		jsonEvents = append(jsonEvents, ev)
		if ev.Type == agent.EventTextDelta {
			streamedText.WriteString(ev.Text)
		}
		if ev.Type == agent.EventTurnEnd {
			jsonTurnEnd = ev.TurnEnd
		}
	}
	if jsonTurnEnd == nil || jsonTurnEnd.StopReason != agent.StopCompleted {
		t.Fatalf("missing completed turn_end in NDJSON: %+v", jsonTurnEnd)
	}
	// Verify required ACP-shaped event types appeared in NDJSON.
	seenTypes := map[agent.EventType]bool{}
	for _, ev := range jsonEvents {
		seenTypes[ev.Type] = true
	}
	for _, reqType := range []agent.EventType{
		agent.EventTextDelta,
		agent.EventToolCallStart,
		agent.EventPermissionRequest,
		agent.EventPermissionReply,
		agent.EventToolCallResult,
		agent.EventUsage,
		agent.EventTurnEnd,
	} {
		if !seenTypes[reqType] {
			t.Fatalf("NDJSON missing event type %q; saw=%v", reqType, seenTypes)
		}
	}
	outB := parityOutcome{
		finalText:      strings.TrimSpace(streamedText.String()),
		sideEffectSum:  jsonSum.Load(),
		permissionHits: jsonPerm.Load(),
	}

	// (c) Direct in-process `agent.Loop` embedding.
	var embSum atomic.Int64
	var embPerm atomic.Int32
	pReg := preset.NewRegistry()
	if err := pReg.Register(makeStorePreset(&embSum)); err != nil {
		t.Fatalf("register parity preset: %v", err)
	}
	buildRes, err := pReg.Build(context.Background(), []string{"parity"}, preset.ApplyOptions{TrustMode: true}, nil)
	if err != nil {
		t.Fatalf("build parity preset: %v", err)
	}
	defer buildRes.Close()
	sess, err := mode.New(mode.Options{Modules: buildRes.Registry})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	loop, err := agent.NewLoop(agent.Config{
		Client:            scriptedTwoStepClient(),
		Runner:            agent.NewSessionRunner(sess),
		PermissionDecider: makeDecider(&embPerm),
	})
	if err != nil {
		t.Fatalf("agent.NewLoop: %v", err)
	}
	var embStream strings.Builder
	embRes, err := loop.RunTurn(context.Background(), agent.TurnInput{UserMessage: "compute 21+21"}, func(ev agent.Event) error {
		if ev.Type == agent.EventTextDelta {
			embStream.WriteString(ev.Text)
		}
		return nil
	})
	if err != nil || embRes.StopReason != agent.StopCompleted {
		t.Fatalf("embedded RunTurn: res=%+v err=%v", embRes, err)
	}
	outC := parityOutcome{
		finalText:      strings.TrimSpace(embStream.String()),
		sideEffectSum:  embSum.Load(),
		permissionHits: embPerm.Load(),
	}

	// Compare all three runs for exact parity across results, permissions, and side effects.
	// Note: line mode inserts a newline between step 1 text and step 2 text around the tool block,
	// so normalize whitespace when comparing streamed text across surfaces.
	norm := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	if norm(outA.finalText) != norm(outB.finalText) || norm(outB.finalText) != norm(outC.finalText) {
		t.Fatalf("text parity mismatch:\n  line:     %q\n  -p json:  %q\n  embedded: %q", outA.finalText, outB.finalText, outC.finalText)
	}
	if outA.sideEffectSum != 42 || outB.sideEffectSum != 42 || outC.sideEffectSum != 42 {
		t.Fatalf("side effect parity mismatch: line=%d json=%d embedded=%d (want 42)", outA.sideEffectSum, outB.sideEffectSum, outC.sideEffectSum)
	}
	if outA.permissionHits != 1 || outB.permissionHits != 1 || outC.permissionHits != 1 {
		t.Fatalf("permission hits parity mismatch: line=%d json=%d embedded=%d (want 1)", outA.permissionHits, outB.permissionHits, outC.permissionHits)
	}
}

func TestAgent_PrintModeStdinPipeNonInteractiveAndExitCodes(t *testing.T) {
	// 1. `-p -` reads prompt from piped stdin and streams response.
	client := llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		last := req.Messages[len(req.Messages)-1].TextContent()
		reply := "echo:" + last
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: reply})
		return llm.Response{Model: "m1", Content: reply, StopReason: llm.StopReasonEndTurn}, nil
	})
	app, stdout, stderr := newTestApp("hello from stdin\n", emptyEnv)
	app.LLMClient = client
	if code := app.Run([]string{"-p", "-", "--trust-mode"}); code != ExitOK {
		t.Fatalf("-p - exit = %d, stderr = %q", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "echo:hello from stdin" {
		t.Fatalf("-p - stdout = %q", stdout.String())
	}

	// 2. `-p "hi"` NEVER blocks on an open, never-written stdin pipe (CI / pipe safety).
	pr, pw := io.Pipe()
	defer pw.Close()
	defer pr.Close()
	stdout2 := &syncBuffer{}
	stderr2 := &syncBuffer{}
	app2 := NewApp("v0.1.0-test", pr, stdout2, stderr2)
	app2.Getenv = emptyEnv
	app2.LLMClient = llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "fast-done"})
		return llm.Response{Model: "m1", Content: "fast-done", StopReason: llm.StopReasonEndTurn}, nil
	})

	doneCh := make(chan int, 1)
	go func() {
		doneCh <- app2.Run([]string{"-p", "hi", "--trust-mode"})
	}()
	select {
	case code := <-doneCh:
		if code != ExitOK || strings.TrimSpace(stdout2.String()) != "fast-done" {
			t.Fatalf("-p with open stdin pipe: code=%d out=%q err=%q", code, stdout2.String(), stderr2.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("-p blocked waiting for stdin!")
	}

	// 3. `-p --confirm` fails closed immediately with permission_denied (exit 1) without hanging on stdin.
	app3 := NewApp("v0.1.0-test", pr, &syncBuffer{}, &syncBuffer{})
	app3.Getenv = emptyEnv
	app3.LLMClient = scriptedTwoStepClient()
	done3 := make(chan int, 1)
	go func() {
		done3 <- app3.Run([]string{"-p", "run it", "--confirm", "--trust-mode"})
	}()
	select {
	case code := <-done3:
		if code != ExitRuntimeError {
			t.Fatalf("-p --confirm exit = %d, want %d", code, ExitRuntimeError)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("-p --confirm hung waiting for interactive stdin!")
	}

	// 4. Stream error returns ExitRuntimeError (1).
	app4, _, _ := newTestApp("", emptyEnv)
	app4.LLMClient = llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		return llm.Response{}, errors.New("upstream 500")
	})
	if code := app4.Run([]string{"-p", "boom", "--trust-mode"}); code != ExitRuntimeError {
		t.Fatalf("stream error exit = %d, want %d", code, ExitRuntimeError)
	}
}

func TestAgent_ExplicitContinuationViaHistoryFile(t *testing.T) {
	histFile := filepath.Join(t.TempDir(), "conv", "history.json")

	// Turn 1: save conversation history.
	c1 := llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "Remembered alpha."})
		return llm.Response{Model: "m1", Content: "Remembered alpha.", StopReason: llm.StopReasonEndTurn}, nil
	})
	app1, out1, err1 := newTestApp("", emptyEnv)
	app1.LLMClient = c1
	if code := app1.Run([]string{"-p", "remember alpha", "--history", histFile, "--trust-mode"}); code != ExitOK {
		t.Fatalf("turn 1 exit = %d, stderr = %q", code, err1.String())
	}
	if strings.TrimSpace(out1.String()) != "Remembered alpha." {
		t.Fatalf("turn 1 stdout = %q", out1.String())
	}

	// Turn 2: resume explicitly from the same history file.
	var seenMsgs []llm.Message
	c2 := llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		seenMsgs = req.Messages
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "You said alpha."})
		return llm.Response{Model: "m1", Content: "You said alpha.", StopReason: llm.StopReasonEndTurn}, nil
	})
	app2, out2, err2 := newTestApp("", emptyEnv)
	app2.LLMClient = c2
	if code := app2.Run([]string{"-p", "what did I say?", "--history", histFile, "--trust-mode"}); code != ExitOK {
		t.Fatalf("turn 2 exit = %d, stderr = %q", code, err2.String())
	}
	if strings.TrimSpace(out2.String()) != "You said alpha." {
		t.Fatalf("turn 2 stdout = %q", out2.String())
	}
	if len(seenMsgs) != 3 || seenMsgs[0].TextContent() != "remember alpha" || seenMsgs[1].TextContent() != "Remembered alpha." || seenMsgs[2].TextContent() != "what did I say?" {
		t.Fatalf("resumed history mismatch: %+v", seenMsgs)
	}
}

func TestAgent_InteractiveConfirmAndCtrlCSplit(t *testing.T) {
	streamEntered := make(chan struct{})
	jsEntered := make(chan struct{})
	interruptCh := make(chan struct{}, 2)

	pr, pw := io.Pipe()
	stdout := &syncBuffer{}
	stderr := &syncBuffer{}

	app := NewApp("v0.1.0-test", pr, stdout, stderr)
	app.Getenv = emptyEnv
	app.AgentInterrupt = interruptCh
	app.AgentPrompt = true

	if err := app.Presets.Register(preset.FuncPreset{
		PresetName:        "probe",
		PresetDescription: "deterministic JS entry probe",
		ApplyFunc: func(ctx context.Context, opts preset.ApplyOptions, reg *mode.StaticRegistry) error {
			return reg.RegisterNative("probe", map[string]any{
				"entered": mode.NewSyncFunc("probe.entered", func(context.Context, []any) (any, error) {
					select {
					case <-jsEntered:
					default:
						close(jsEntered)
					}
					return nil, nil
				}),
			})
		},
	}); err != nil {
		t.Fatalf("register probe preset: %v", err)
	}

	app.LLMClient = llm.NewMockClient(
		// Turn 1 (step 1): set persistent var `keep = "alive"` (approved via inline 'y').
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tc := llm.ToolCall{ID: "c1", Name: "run_code", Arguments: json.RawMessage(`{"code":"const keep = 'alive'; keep"}`)}
			return llm.Response{Model: "m1", ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		// Turn 1 (step 2): finish turn 1.
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "T1_OK\n"})
			return llm.Response{Model: "m1", Content: "T1_OK\n", StopReason: llm.StopReasonEndTurn}, nil
		},
		// Turn 2: block during model streaming -> Ctrl+C cancels stream ONLY (window & `keep` survive!).
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "partial..."})
			close(streamEntered)
			<-ctx.Done()
			return llm.Response{}, ctx.Err()
		},
		// Turn 3 (step 1): verify `keep` survived model-stream Ctrl+C!
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tc := llm.ToolCall{ID: "c2", Name: "run_code", Arguments: json.RawMessage(`{"code":"keep"}`)}
			return llm.Response{Model: "m1", ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		// Turn 3 (step 2): reply with tool result.
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			last := req.Messages[len(req.Messages)-1]
			if tr := last.ToolResult(); tr == nil || !strings.Contains(tr.Content, "alive") {
				t.Errorf("expected keep='alive' after model-stream cancel, got %+v", tr)
			}
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "SURVIVED\n"})
			return llm.Response{Model: "m1", Content: "SURVIVED\n", StopReason: llm.StopReasonEndTurn}, nil
		},
		// Turn 4 (step 1): run infinite loop in JS -> Ctrl+C soft-interrupts and preserves window!
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tc := llm.ToolCall{ID: "c3", Name: "run_code", Arguments: json.RawMessage(`{"code":"require('probe').entered(); while (true) {}"}`)}
			return llm.Response{Model: "m1", ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		// Turn 5 (step 1): verify `keep` SURVIVED soft interrupt!
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tc := llm.ToolCall{ID: "c4", Name: "run_code", Arguments: json.RawMessage(`{"code":"keep"}`)}
			return llm.Response{Model: "m1", ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		// Turn 5 (step 2): finish.
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			last := req.Messages[len(req.Messages)-1]
			if tr := last.ToolResult(); tr == nil || !strings.Contains(tr.Content, "alive") {
				t.Errorf("expected keep === 'alive' after soft JS Ctrl+C, got %+v", tr)
			}
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "SOFT_SURVIVED_OK\n"})
			return llm.Response{Model: "m1", Content: "SOFT_SURVIVED_OK\n", StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	exitCh := make(chan int, 1)
	go func() {
		exitCh <- app.Run([]string{"--trust-mode", "--confirm", "--preset", "probe"})
	}()

	writeLine := func(s string) {
		t.Helper()
		if _, err := io.WriteString(pw, s+"\n"); err != nil {
			t.Fatalf("write %q: %v", s, err)
		}
	}
	waitFor := func(buf *syncBuffer, substr string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if strings.Contains(buf.String(), substr) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %q; got:\n%s", substr, buf.String())
	}

	// Turn 1: comment sugar -> inline 'y' confirm -> T1_OK.
	writeLine("// set keep")
	waitFor(stderr, "Allow run_code? [y/N]")
	writeLine("y")
	waitFor(stdout, "T1_OK")

	// Turn 2: model streaming -> Ctrl+C -> window survives!
	writeLine("// slow stream")
	<-streamEntered
	interruptCh <- struct{}{}
	waitFor(stderr, "window and variables preserved")

	// Turn 3: verify `keep` still alive (confirm 'y').
	writeLine("// check keep")
	waitFor(stderr, "Allow run_code? [y/N]")
	writeLine("y")
	waitFor(stdout, "SURVIVED")

	// Turn 4: JS infinite loop -> confirm 'y' -> Ctrl+C -> soft interrupt preserves window!
	writeLine("// infinite js")
	writeLine("y")
	<-jsEntered
	interruptCh <- struct{}{}
	waitFor(stderr, "interrupted (Ctrl+C): window and variables preserved")

	// Turn 5: verify window retained `keep` (confirm 'y').
	writeLine("// check survived")
	writeLine("y")
	waitFor(stdout, "SOFT_SURVIVED_OK")

	writeLine("exit()")
	_ = pw.Close()

	select {
	case code := <-exitCh:
		if code != ExitOK {
			t.Fatalf("interactive line mode exit = %d, stderr = %q", code, stderr.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("interactive line mode hung after .exit")
	}
}

func TestAgent_CleanTeardownAndNoSelfRecursionWithCodingPreset(t *testing.T) {
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	baseGoroutines := runtime.NumGoroutine()

	workDir := t.TempDir()
	var childSawNested bool

	app, stdout, stderr := newTestApp("", emptyEnv)
	app.WorkDir = workDir
	app.LLMClient = llm.NewMockClient(
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			// Verify system prompt includes factual coding module docs when --preset coding is active.
			if !strings.Contains(req.System, `require("fs")`) || !strings.Contains(req.System, `require("exec")`) {
				t.Errorf("expected coding preset guidance in system prompt, got: %q", req.System)
			}
			var cmdJS string
			if runtime.GOOS == "windows" {
				cmdJS = `const { exec } = require("coding"); const r = await exec.run("cmd", ["/c", "echo %DORO_NESTED%"]); r.stdout.trim()`
			} else {
				cmdJS = `const { exec } = require("coding"); const r = await exec.run("sh", ["-c", "echo $DORO_NESTED"]); r.stdout.trim()`
			}
			args, _ := json.Marshal(map[string]any{"code": cmdJS})
			tc := llm.ToolCall{ID: "c-exec", Name: "run_code", Arguments: args}
			return llm.Response{Model: "m1", ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			last := req.Messages[len(req.Messages)-1]
			if tr := last.ToolResult(); tr != nil && strings.Contains(tr.Content, `"1"`) {
				childSawNested = true
			}
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "DONE"})
			return llm.Response{Model: "m1", Content: "DONE", StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	if code := app.Run([]string{"-p", "check nesting env", "--preset", "coding", "--trust-mode"}); code != ExitOK {
		t.Fatalf("-p --preset coding exit = %d, stderr = %q", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "DONE" {
		t.Fatalf("stdout = %q, want DONE", stdout.String())
	}
	if !childSawNested {
		t.Fatalf("child subprocess from exec.run did not inherit DORO_NESTED=1")
	}

	// Verify zero leftover goroutines after independent -p invocation exits.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseGoroutines+3 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("goroutine leak after -p exit: baseline=%d current=%d", baseGoroutines, runtime.NumGoroutine())
}

func TestModelConfig_AlignedPathsOverridesAndRedaction(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()

	// ~/.doro/config.json sets base_url + api_key + protocol.
	if err := os.MkdirAll(filepath.Join(homeDir, ".doro"), 0o755); err != nil {
		t.Fatalf("mkdir ~/.doro: %v", err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, ".doro", "config.json"), []byte(`{
		"protocol": "anthropic",
		"base_url": "http://127.0.0.1:3425",
		"model": "claude-from-home",
		"api_key": "sk-secret-home-token"
	}`), 0o600); err != nil {
		t.Fatalf("write ~/.doro/config.json: %v", err)
	}

	// <WorkDir>/.doro.json overrides model only.
	if err := os.WriteFile(filepath.Join(workDir, ".doro.json"), []byte(`{
		"model": "claude-from-workdir"
	}`), 0o600); err != nil {
		t.Fatalf("write .doro.json: %v", err)
	}

	cfg, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		WorkDir: workDir,
		Getenv:  mapEnv(map[string]string{"HOME": homeDir}),
		Model:   "claude-cli-override",
	})
	if err != nil {
		t.Fatalf("ResolveModelConfigWithOptions: %v", err)
	}
	if cfg.Protocol != "anthropic" || cfg.BaseURL != "http://127.0.0.1:3425" || cfg.Model != "claude-cli-override" || cfg.APIKey != "sk-secret-home-token" {
		t.Fatalf("unexpected resolved config: %+v", cfg)
	}
	if strings.Contains(cfg.String(), "sk-secret-home-token") {
		t.Fatalf("ModelConfig.String() leaked secret")
	}
	llmCfg := cfg.ToLLMConfig()
	if err := llmCfg.Validate(); err != nil {
		t.Fatalf("ToLLMConfig().Validate(): %v", err)
	}
	rawJSON, _ := json.Marshal(llmCfg)
	if strings.Contains(string(rawJSON), "sk-secret-home-token") {
		t.Fatalf("llm.Config JSON leaked secret")
	}

	// Verify zero-module system prompt emits concise window guidance without claiming any host modules.
	spZero := buildAgentSystemPrompt(EffectiveConfig{}, "")
	for _, want := range []string{"run_code", "help()", "dir(x)", "require.available()", "Mounted capabilities: none"} {
		if !strings.Contains(spZero, want) {
			t.Fatalf("zero-module system prompt missing %q:\n%s", want, spZero)
		}
	}
	for _, forbidden := range []string{`require("fs")`, `require("exec")`, `require("mcp")`} {
		if strings.Contains(spZero, forbidden) {
			t.Fatalf("zero-module system prompt unexpectedly mentioned %q:\n%s", forbidden, spZero)
		}
	}
	// Verify custom registered module appears in system prompt.
	eff := EffectiveConfig{
		RegisteredModules: []string{"custom/db", "mcp", "mcp/magpie"},
		MCPServers:        []EffectiveMCPServer{{Name: "magpie", Endpoint: "http://127.0.0.1:3425/mcp"}},
	}
	sp := buildAgentSystemPrompt(eff, "Be concise.")
	for _, want := range []string{`require("custom/db")`, `require("mcp")`, `require("mcp/magpie")`, "Be concise."} {
		if !strings.Contains(sp, want) {
			t.Errorf("system prompt missing %q:\n%s", want, sp)
		}
	}

	// Verify ANTHROPIC_AUTH_TOKEN + ANTHROPIC_BASE_URL fallback works cleanly.
	cfgEnv, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		Getenv: mapEnv(map[string]string{
			"ANTHROPIC_AUTH_TOKEN": "sk-anth-token",
			"ANTHROPIC_BASE_URL":   "http://127.0.0.1:3425",
			"ANTHROPIC_MODEL":      "claude-3-5-haiku",
		}),
	})
	if err != nil {
		t.Fatalf("ANTHROPIC_AUTH_TOKEN fallback failed: %v", err)
	}
	wantEnv := []string{"anthropic", "http://127.0.0.1:3425", "claude-3-5-haiku"}
	gotEnv := []string{cfgEnv.Protocol, cfgEnv.BaseURL, cfgEnv.Model}
	if !reflect.DeepEqual(gotEnv, wantEnv) {
		t.Fatalf("anthropic env fallback = %v, want %v", gotEnv, wantEnv)
	}
}

func TestAgent_MaxStepsZeroUnlimitedAndNegativeRejected(t *testing.T) {
	// --max-steps -1 is rejected with exit code 2.
	appNeg, _, errNeg := newTestApp("", emptyEnv)
	if code := appNeg.Run([]string{"-p", "hi", "--max-steps", "-1", "--trust-mode"}); code != ExitSyntaxError {
		t.Fatalf("--max-steps -1 exit = %d, want %d (stderr=%q)", code, ExitSyntaxError, errNeg.String())
	}

	// --max-steps 0 means unlimited and allows exceeding DefaultAgentMaxSteps (32).
	const totalSteps = DefaultAgentMaxSteps + 3
	step := 0
	appZero, outZero, errZero := newTestApp("", emptyEnv)
	appZero.LLMClient = llm.ClientFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		step++
		if step == totalSteps {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "unlimited-ok"})
			return llm.Response{Model: "m1", Content: "unlimited-ok", StopReason: llm.StopReasonEndTurn}, nil
		}
		return llm.Response{
			Model: "m1",
			ToolCalls: []llm.ToolCall{{
				ID:        fmt.Sprintf("c%d", step),
				Name:      "run_code",
				Arguments: json.RawMessage(`{"code":"1"}`),
			}},
			StopReason: llm.StopReasonToolUse,
		}, nil
	})
	if code := appZero.Run([]string{"-p", "run many", "--max-steps", "0", "--trust-mode"}); code != ExitOK {
		t.Fatalf("--max-steps 0 exit = %d, want %d (stderr=%q)", code, ExitOK, errZero.String())
	}
	if strings.TrimSpace(outZero.String()) != "unlimited-ok" || step != totalSteps {
		t.Fatalf("--max-steps 0 output=%q steps=%d, want unlimited-ok/%d", outZero.String(), step, totalSteps)
	}
}

func TestAgent_HistoryLegacyJSONAndCrossProtocolFiltering(t *testing.T) {
	dir := t.TempDir()

	// 1. Legacy JSON history (content / tool_calls / tool_result) loads cleanly and re-saves in canonical Blocks format.
	legacyFile := filepath.Join(dir, "legacy_history.json")
	legacyJSON := `[
  {"role": "user", "content": "calc 6*7"},
  {"role": "assistant", "content": "computing", "tool_calls": [{"id": "c1", "name": "run_code", "arguments": {"code": "6*7"}}]},
  {"role": "tool", "tool_result": {"tool_call_id": "c1", "name": "run_code", "content": "{\"status\":\"completed\",\"result\":42}", "is_error": false}},
  {"role": "assistant", "content": "42"}
]`
	if err := os.WriteFile(legacyFile, []byte(legacyJSON), 0o600); err != nil {
		t.Fatalf("write legacy history: %v", err)
	}

	var seenLegacy []llm.Message
	appLegacy, outLegacy, errLegacy := newTestApp("", emptyEnv)
	appLegacy.LLMClient = llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		seenLegacy = llm.CloneMessages(req.Messages)
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "Still 42."})
		return llm.Response{Model: "m1", Content: "Still 42.", StopReason: llm.StopReasonEndTurn}, nil
	})
	if code := appLegacy.Run([]string{"-p", "confirm?", "--history", legacyFile, "--trust-mode"}); code != ExitOK {
		t.Fatalf("legacy --history exit = %d, stderr = %q", code, errLegacy.String())
	}
	if strings.TrimSpace(outLegacy.String()) != "Still 42." {
		t.Fatalf("legacy --history stdout = %q", outLegacy.String())
	}
	if len(seenLegacy) != 5 || seenLegacy[1].TextContent() != "computing" || len(seenLegacy[1].ToolCalls()) != 1 || seenLegacy[2].ToolResult() == nil || seenLegacy[2].ToolResult().ToolCallID != "c1" {
		t.Fatalf("legacy history not decoded properly: %+v", seenLegacy)
	}
	savedRaw, err := os.ReadFile(legacyFile)
	if err != nil {
		t.Fatalf("read saved history: %v", err)
	}
	if !strings.Contains(string(savedRaw), `"blocks"`) || strings.Contains(string(savedRaw), `"tool_calls"`) {
		t.Fatalf("expected saved history to use canonical blocks JSON, got:\n%s", savedRaw)
	}

	// 2. ProviderPayload persistence: same-protocol reload keeps Anthropic payloads; cross-protocol strips them.
	protoFile := filepath.Join(dir, "proto_history.json")
	anthSeed := []llm.Message{
		llm.TextMessage(llm.RoleUser, "first"),
		llm.BlocksMessage(
			llm.RoleAssistant,
			llm.ThinkingContentBlock("anth plan", "sig-anth-persist", llm.ProtocolAnthropic),
			llm.ProviderBlock(llm.ProtocolAnthropic, "redacted_thinking", json.RawMessage(`{"type":"redacted_thinking","data":"anth-secret-blob"}`)),
			llm.TextBlock("done"),
		),
	}
	if err := saveHistoryFile(protoFile, anthSeed); err != nil {
		t.Fatalf("saveHistoryFile: %v", err)
	}

	// Same protocol (anthropic): preserves signature + redacted_thinking.
	var seenSameProto []llm.Message
	appSame, _, errSame := newTestApp("", emptyEnv)
	appSame.LLMClient = llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		seenSameProto = llm.CloneMessages(req.Messages)
		return llm.Response{Model: "claude-sonnet-4-5", Content: "ok", StopReason: llm.StopReasonEndTurn}, nil
	})
	if code := appSame.Run([]string{"-p", "next", "--protocol", "anthropic", "--history", protoFile, "--trust-mode"}); code != ExitOK {
		t.Fatalf("same-protocol --history exit = %d, stderr = %q", code, errSame.String())
	}
	if len(seenSameProto) != 3 || len(seenSameProto[1].ProviderPayloadsFor(llm.ProtocolAnthropic)) != 1 || seenSameProto[1].Blocks[0].Thinking.Signature != "sig-anth-persist" {
		t.Fatalf("same-protocol history lost Anthropic payload: %+v", seenSameProto)
	}

	// Cross protocol (openai): strips Anthropic provider payload & signature, keeps readable thinking & text.
	var seenCrossProto []llm.Message
	appCross, _, errCross := newTestApp("", emptyEnv)
	appCross.LLMClient = llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		seenCrossProto = llm.CloneMessages(req.Messages)
		return llm.Response{Model: "gpt-4o", Content: "ok", StopReason: llm.StopReasonEndTurn}, nil
	})
	if code := appCross.Run([]string{"-p", "switch", "--protocol", "openai", "--history", protoFile, "--trust-mode"}); code != ExitOK {
		t.Fatalf("cross-protocol --history exit = %d, stderr = %q", code, errCross.String())
	}
	if len(seenCrossProto) < 2 {
		t.Fatalf("expected cross-protocol history messages, got %+v", seenCrossProto)
	}
	if seenCrossProto[1].HasProviderPayloads() {
		t.Fatalf("cross-protocol history leaked Anthropic provider payload: %+v", seenCrossProto[1].Blocks)
	}
	if seenCrossProto[1].ThinkingContent() != "anth plan" || seenCrossProto[1].Blocks[0].Thinking.Signature != "" || seenCrossProto[1].TextContent() != "done" {
		t.Fatalf("cross-protocol history did not sanitize thinking properly: %+v", seenCrossProto[1].Blocks)
	}

	// Non-destructive persistence: switching back to --protocol anthropic after a cross-protocol
	// OpenAI run must still recover the original Anthropic payloads preserved on disk.
	var seenReturnAnth []llm.Message
	appReturn, _, errReturn := newTestApp("", emptyEnv)
	appReturn.LLMClient = llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		seenReturnAnth = llm.CloneMessages(req.Messages)
		return llm.Response{Model: "claude-sonnet-4-5", Content: "back", StopReason: llm.StopReasonEndTurn}, nil
	})
	if code := appReturn.Run([]string{"-p", "return", "--protocol", "anthropic", "--history", protoFile, "--trust-mode"}); code != ExitOK {
		t.Fatalf("return-protocol --history exit = %d, stderr = %q", code, errReturn.String())
	}
	if len(seenReturnAnth) < 2 || len(seenReturnAnth[1].ProviderPayloadsFor(llm.ProtocolAnthropic)) != 1 || seenReturnAnth[1].Blocks[0].Thinking.Signature != "sig-anth-persist" {
		t.Fatalf("cross-protocol run destroyed original Anthropic payloads on disk: %+v", seenReturnAnth)
	}

	// Verify resolveInjectedHistoryProtocol ignores non-wire provider labels like "deepseek".
	if got := resolveInjectedHistoryProtocol(llm.NewMockClient(), ModelConfig{Provider: "deepseek"}); got != "" {
		t.Fatalf("resolveInjectedHistoryProtocol(provider=deepseek) = %q, want empty", got)
	}
	if got := resolveInjectedHistoryProtocol(llm.NewMockClient(), ModelConfig{Protocol: "anthropic"}); got != llm.ProtocolAnthropic {
		t.Fatalf("resolveInjectedHistoryProtocol(protocol=anthropic) = %q, want anthropic", got)
	}

	// 3. Corrupted block JSON in --history fails cleanly with ExitSyntaxError.
	badFile := filepath.Join(dir, "bad_history.json")
	if err := os.WriteFile(badFile, []byte(`[{"role":"assistant","blocks":[{"type":"bogus"}]}]`), 0o600); err != nil {
		t.Fatalf("write bad history: %v", err)
	}
	appBad, _, _ := newTestApp("", emptyEnv)
	appBad.LLMClient = llm.NewMockClient()
	if code := appBad.Run([]string{"-p", "hi", "--history", badFile, "--trust-mode"}); code != ExitSyntaxError {
		t.Fatalf("bad --history exit = %d, want %d", code, ExitSyntaxError)
	}
}

func TestMergePreservedHistoryPrefix_SurvivesThinkingPruning(t *testing.T) {
	redacted := llm.ProviderBlock(llm.ProtocolAnthropic, "redacted_thinking", json.RawMessage(`{"type":"redacted_thinking","data":"opaque-keep"}`))
	rawLoaded := []llm.Message{
		llm.TextMessage(llm.RoleUser, "turn 1"),
		llm.BlocksMessage(llm.RoleAssistant,
			llm.ThinkingContentBlock("old thinking pruned during run", "sig-1", llm.ProtocolAnthropic),
			redacted,
			llm.TextBlock("reply 1"),
		),
		llm.TextMessage(llm.RoleUser, "turn 2"),
		llm.BlocksMessage(llm.RoleAssistant,
			llm.ThinkingContentBlock("unpruned thinking", "sig-2", llm.ProtocolAnthropic),
			redacted,
			llm.TextBlock("reply 2"),
		),
	}

	// Simulate cross-protocol load (Anthropic payloads stripped) + ThinkingPruner removing turn 1 thinking.
	current := []llm.Message{
		llm.TextMessage(llm.RoleUser, "turn 1"),
		llm.BlocksMessage(llm.RoleAssistant, llm.TextBlock("reply 1")), // thinking pruned!
		llm.TextMessage(llm.RoleUser, "turn 2"),
		llm.BlocksMessage(llm.RoleAssistant,
			llm.ThinkingContentBlock("unpruned thinking", "", ""),
			llm.TextBlock("reply 2"),
		),
		llm.TextMessage(llm.RoleUser, "turn 3"),
		llm.TextMessage(llm.RoleAssistant, "reply 3"),
	}

	merged := mergePreservedHistoryPrefix(rawLoaded, current)
	// Turn 1: pruned thinking must NOT be resurrected, while foreign BlockProvider is restored in-place before text.
	if merged[1].ThinkingContent() != "" {
		t.Fatalf("pruned thinking should not be resurrected, got %q", merged[1].ThinkingContent())
	}
	if len(merged[1].Blocks) != 2 || merged[1].Blocks[0].Type != llm.BlockProvider || merged[1].Blocks[1].Type != llm.BlockText {
		t.Fatalf("foreign BlockProvider on pruned message should be restored in-place before text: %+v", merged[1].Blocks)
	}
	// Turn 2: subsequent unchanged prefix message MUST still recover its Anthropic signature & BlockProvider.
	if len(merged[3].ProviderPayloadsFor(llm.ProtocolAnthropic)) != 1 || merged[3].Blocks[0].Thinking.Signature != "sig-2" {
		t.Fatalf("subsequent turn's Anthropic payloads were lost after earlier thinking prune: %+v", merged[3].Blocks)
	}

	// OpenAI Responses message with thinking pruned must preserve reasoning, message_meta, and function_call_meta in-place.
	respReasoning := llm.ProviderBlock(llm.ProtocolOpenAIResponses, "reasoning", json.RawMessage(`{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"enc_keep"}`))
	respMsgMeta := llm.ProviderBlock(llm.ProtocolOpenAIResponses, "message_meta", json.RawMessage(`{"item_id":"msg_1","phase":"commentary"}`))
	respFCMeta := llm.ProviderBlock(llm.ProtocolOpenAIResponses, "function_call_meta", json.RawMessage(`{"item_id":"fc_1","call_id":"call_1"}`))
	tcBlock := llm.ToolCallBlock(llm.ToolCall{ID: "call_1", Name: "run_code", Arguments: json.RawMessage(`{"code":"1"}`)})
	rawResp := []llm.Message{
		llm.TextMessage(llm.RoleUser, "run"),
		llm.BlocksMessage(llm.RoleAssistant,
			llm.ThinkingContentBlock("pruned thought", "", llm.ProtocolOpenAIResponses),
			respReasoning,
			llm.TextBlock("checking"),
			respMsgMeta,
			tcBlock,
			respFCMeta,
		),
	}
	curResp := []llm.Message{
		llm.TextMessage(llm.RoleUser, "run"),
		llm.BlocksMessage(llm.RoleAssistant,
			llm.TextBlock("checking"),
			tcBlock,
		),
		llm.ToolResultMessage("call_1", "run_code", "1", false),
	}
	mergedResp := mergePreservedHistoryPrefix(rawResp, curResp)
	gotBlocks := mergedResp[1].Blocks
	if len(gotBlocks) != 5 ||
		gotBlocks[0].Type != llm.BlockProvider || gotBlocks[0].Provider.Kind != "reasoning" ||
		gotBlocks[1].Type != llm.BlockText || gotBlocks[1].Text != "checking" ||
		gotBlocks[2].Type != llm.BlockProvider || gotBlocks[2].Provider.Kind != "message_meta" ||
		gotBlocks[3].Type != llm.BlockToolCall ||
		gotBlocks[4].Type != llm.BlockProvider || gotBlocks[4].Provider.Kind != "function_call_meta" {
		t.Fatalf("Responses BlockProvider order corrupted after thinking prune: %+v", gotBlocks)
	}
}

func TestAgent_OpenAIJSONStreamRetryMidReplyGatewayError(t *testing.T) {
	reqCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount++
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		writeChunk := func(data string) {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
			if flusher != nil {
				flusher.Flush()
			}
		}
		if reqCount == 1 {
			writeChunk(`{"model":"deepseek-v4.1-flash","choices":[{"index":0,"delta":{"content":"partial before drop"}}]}`)
			writeChunk(`{"error":{"type":"api_error","message":"Remote magpie: connection lost mid-reply (http2: client connection lost)"}}`)
			return
		}
		writeChunk(`{"model":"deepseek-v4.1-flash","choices":[{"index":0,"delta":{"content":"Recovered review summary."}}]}`)
		writeChunk(`{"model":"deepseek-v4.1-flash","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)
		writeChunk(`[DONE]`)
	}))
	defer srv.Close()

	app, stdout, stderr := newTestApp("", mapEnv(map[string]string{
		"DORO_API_KEY": "sk-test-cli-retry",
	}))
	code := app.Run([]string{
		"-p", "summarize",
		"--protocol", "openai",
		"--base-url", srv.URL,
		"--model", "deepseek-v4.1-flash",
		"--json",
	})
	if code != ExitOK {
		t.Fatalf("exit code = %d, want %d (stderr=%q stdout=%q)", code, ExitOK, stderr.String(), stdout.String())
	}
	if reqCount != 2 {
		t.Fatalf("HTTP request count = %d, want 2", reqCount)
	}

	var sawRetry bool
	var turnEnd *agent.TurnEndEvent
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev agent.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("invalid JSON line %q: %v", line, err)
		}
		if ev.Type == agent.EventStreamRetry && ev.StreamRetry != nil {
			sawRetry = true
			if ev.StreamRetry.Attempt != 1 || ev.StreamRetry.ErrorKind != llm.ErrKindServer || !ev.StreamRetry.HadPartialOutput {
				t.Fatalf("unexpected stream_retry event: %+v", ev.StreamRetry)
			}
		}
		if ev.Type == agent.EventTurnEnd && ev.TurnEnd != nil {
			cp := *ev.TurnEnd
			turnEnd = &cp
		}
	}
	if !sawRetry {
		t.Fatalf("expected stream_retry event in --json output:\n%s", stdout.String())
	}
	if turnEnd == nil || turnEnd.StopReason != agent.StopCompleted || turnEnd.FinalText != "Recovered review summary." {
		t.Fatalf("unexpected turn_end: %+v", turnEnd)
	}
}
