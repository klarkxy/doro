package tui

import (
	"bytes"
	"context"
	"io"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/mode"
)

func scriptedWindowEvents() []console.WindowEvent {
	inTok := int64(3200)
	outTok := int64(800)
	usage := llm.Usage{InputTokens: &inTok, OutputTokens: &outTok}

	var longResultLines []string
	for i := 1; i <= 25; i++ {
		longResultLines = append(longResultLines, "row-"+string(rune('A'+(i-1)%26)))
	}
	longResult := strings.Join(longResultLines, "\n")

	errSrc := `const 名称 = "测试"; 名称.missing()`

	return []console.WindowEvent{
		{
			Type:          console.EventInput,
			Actor:         "user",
			FloorDepth:    0,
			TurnIndex:     1,
			Code:          "// 检查测试并分析结果",
			IsHuman:       true,
			IsCommentOnly: true,
		},
		console.FromAgentEvent("doro", 1, agent.Event{
			Type:     agent.EventThinkingDelta,
			Thinking: "private chain of thought must never appear on screen",
		}),
		console.FromAgentEvent("doro", 1, agent.Event{
			Type: agent.EventTextDelta,
			Text: "partial discarded chunk",
		}),
		console.FromAgentEvent("doro", 1, agent.Event{
			Type: agent.EventStreamRetry,
			StreamRetry: &agent.StreamRetryEvent{
				Attempt:          1,
				MaxRetries:       2,
				DelayMs:          100,
				Error:            "transient EOF",
				HadPartialOutput: true,
			},
		}),
		console.FromAgentEvent("doro", 1, agent.Event{
			Type: agent.EventTextDelta,
			Text: "// 先跑一下命令\n",
		}),
		{
			Type:       console.EventToolCallStart,
			Actor:      "doro",
			FloorDepth: 1,
			TurnIndex:  2,
			ToolCall: &agent.ToolCallStartEvent{
				CallID:   "call-1",
				ToolName: "run_code",
				Code:     "await $`go test ./...`",
			},
		},
		console.FromAgentEvent("doro", 1, agent.Event{
			Type: agent.EventPermissionRequest,
			PermissionRequest: &agent.PermissionRequestEvent{
				RequestID: "perm-1",
				CallID:    "call-1",
				ToolName:  "run_code",
				Reason:    "execute test command",
			},
		}),
		console.FromAgentEvent("doro", 1, agent.Event{
			Type: agent.EventPermissionReply,
			PermissionReply: &agent.PermissionReplyEvent{
				RequestID: "perm-1",
				CallID:    "call-1",
				Decision:  agent.PermissionAllow,
				Reason:    "approved once",
				Scope:     "once",
			},
		}),
		console.FromAgentEvent("doro", 1, agent.Event{
			Type: agent.EventBackgroundLogs,
			BackgroundLogs: &agent.BackgroundLogsEvent{
				Entries: []mode.LogEntry{{Level: "log", Message: "bg tick"}},
			},
		}),
		{
			Type:       console.EventToolCallResult,
			Actor:      "doro",
			FloorDepth: 1,
			TurnIndex:  2,
			ToolResult: &agent.ToolCallResultEvent{
				CallID:    "call-1",
				ToolName:  "run_code",
				Status:    agent.StatusCompleted,
				HasResult: true,
				Result: map[string]any{
					"stdout":   "ok pkg/a\n",
					"stderr":   "warning: slow test\n",
					"exitCode": 1,
				},
				Logs: []mode.LogEntry{
					{Level: "log", Message: "running suite"},
					{Level: "warn", Message: "flaky check"},
				},
			},
		},
		{
			Type:       console.EventToolCallStart,
			Actor:      "doro",
			FloorDepth: 1,
			TurnIndex:  3,
			ToolCall: &agent.ToolCallStartEvent{
				CallID:   "call-2",
				ToolName: "run_code",
				Code:     errSrc,
			},
		},
		{
			Type:       console.EventToolCallResult,
			Actor:      "doro",
			FloorDepth: 1,
			TurnIndex:  3,
			ToolResult: &agent.ToolCallResultEvent{
				CallID:    "call-2",
				ToolName:  "run_code",
				Status:    string(mode.StatusRuntimeError),
				IsError:   true,
				HasResult: true,
				Result:    longResult,
				Error: &agent.ToolError{
					Status:   string(mode.StatusRuntimeError),
					Message:  "TypeError: 名称.missing is not a function",
					Filename: "turn-3.js",
					Line:     1,
					Column:   21, // 'm' in missing
					Stack: []mode.StackFrame{
						{FuncName: "main", Filename: "turn-3.js", Line: 1, Column: 21},
					},
				},
			},
		},
		{
			Type:       console.EventTurnEnd,
			Actor:      "doro",
			FloorDepth: 1,
			Duration:   2500 * time.Millisecond,
			TurnEnd: &agent.TurnEndEvent{
				StopReason: agent.StopCompleted,
				FinalText:  "完成诊断",
				Model:      "mock-model",
				Steps:      2,
				ToolCalls:  2,
				Usage:      &usage,
			},
		},
	}
}

func TestTUIConsumerAndPlainConsumerParity(t *testing.T) {
	events := scriptedWindowEvents()

	var tuiBuf bytes.Buffer
	tuiConsumer := NewTUIConsumer(console.NewRenderer(&tuiBuf, console.RenderConfig{Color: true}))

	var plainOut, plainErr bytes.Buffer
	plainConsumer := NewPlainConsumer(&plainOut, &plainErr, console.RenderConfig{Color: false})

	for i, ev := range events {
		if err := tuiConsumer.Consume(ev); err != nil {
			t.Fatalf("tui Consume[%d] (%s): %v", i, ev.Type, err)
		}
		if err := plainConsumer.Consume(ev); err != nil {
			t.Fatalf("plain Consume[%d] (%s): %v", i, ev.Type, err)
		}
	}

	// Semantic parity: both consumers must record identical normalized outcomes.
	tuiSum := tuiConsumer.Summary()
	plainSum := plainConsumer.Summary()
	if !reflect.DeepEqual(tuiSum, plainSum) {
		t.Fatalf("TUI vs Plain semantic parity mismatch:\nTUI:   %+v\nPlain: %+v", tuiSum, plainSum)
	}
	if tuiSum.StreamedText != "// 先跑一下命令\n" {
		t.Fatalf("StreamedText should discard retried partial chunk, got %q", tuiSum.StreamedText)
	}
	if len(tuiSum.Permissions) != 1 || tuiSum.Permissions[0].Decision != agent.PermissionAllow {
		t.Fatalf("unexpected permissions: %+v", tuiSum.Permissions)
	}
	if len(tuiSum.ToolResults) != 2 {
		t.Fatalf("ToolResults len = %d, want 2", len(tuiSum.ToolResults))
	}

	tuiStr := tuiBuf.String()
	plainStr := plainOut.String() + plainErr.String()

	// Private thinking must never be printed to public scrollback.
	if strings.Contains(tuiStr, "private chain of thought") || strings.Contains(plainStr, "private chain of thought") {
		t.Fatalf("private thinking leaked to screen")
	}

	// TUI must never enter alt-screen.
	if strings.Contains(tuiStr, "\x1b[?1049h") || strings.Contains(tuiStr, "\x1b[?47h") {
		t.Fatalf("TUI emitted alt-screen escape sequence")
	}

	// Plain fallback must emit zero ANSI escapes.
	if strings.ContainsRune(plainStr, '\x1b') {
		t.Fatalf("PlainConsumer emitted ANSI escape sequences:\n%q", plainStr)
	}

	// Both must render lightweight historical prompt, per-segment speaker header, folded result with `_3`, `$` non-zero exit, CJK error caret, retry notice, and summary.
	for name, s := range map[string]string{"tui": console.StripANSI(tuiStr), "plain": plainStr} {
		for _, want := range []string{
			"? 检查测试并分析结果",
			"  ◉ doro",
			"discarding partial output: transient EOF",
			"  › await $`go test ./...`",
			"  ok pkg/a",
			"  exit 1",
			"  …已折叠 5 行，_3 取全部",
			"  runtime_error: TypeError: 名称.missing is not a function (turn-3.js:1:21)",
			"  — 2 步 · 4.0k tok · 2.5s",
		} {
			if !strings.Contains(s, want) {
				t.Errorf("%s output missing %q:\n%s", name, want, s)
			}
		}
	}
}

func TestEndToEndTUIRunWithModeSessionAndSoftInterrupt(t *testing.T) {
	sess, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()

	var sessMu sync.Mutex
	var turnCounter atomic.Int32
	var hardDestroyed atomic.Int32
	var commentsReceived []string
	var commentMu sync.Mutex

	// Pipe inputs step by step so we can trigger a real soft Ctrl+C mid-turn
	// and verify variables created in turn 1 survive in turn 3!
	pr, pw := io.Pipe()
	defer pr.Close()
	intCh := make(chan struct{}, 2)

	var outBuf, errBuf bytes.Buffer
	showPrompt := true
	ui := New(Config{
		Stdin:          pr,
		Stdout:         &outBuf,
		Stderr:         &errBuf,
		InterruptCh:    intCh,
		InterruptGrace: 2 * time.Second,
		PlainMode:      true,
		ShowPrompt:     &showPrompt,
		RenderConfig: console.RenderConfig{
			ResultFoldLines: 3,
		},
		Backend: console.WindowBackendFunc{
			SubmitFunc: func(ctx context.Context, req console.SubmitRequest, emit func(console.WindowEvent) error) (console.SubmitOutcome, error) {
				n := int(turnCounter.Add(1))
				if req.Classification.Kind == console.InputCommentOnly {
					commentMu.Lock()
					commentsReceived = append(commentsReceived, req.Classification.CommentText)
					commentMu.Unlock()
					_ = emit(console.WindowEvent{
						Type:       console.EventTextDelta,
						Actor:      "doro",
						FloorDepth: 1,
						Text:       "收到指令: " + req.Classification.CommentText + "\n",
					})
					return console.SubmitOutcome{TurnIndex: n}, nil
				}

				sessMu.Lock()
				cur := sess
				sessMu.Unlock()
				res, _ := cur.Submit(ctx, mode.Request{Code: req.Code})
				tr := &agent.ToolCallResultEvent{
					Status:        string(res.Status),
					HasResult:     res.HasResult,
					Result:        res.Value,
					Preview:       res.Preview,
					Truncated:     res.Truncated,
					IsNull:        res.IsNull,
					IsUndefined:   res.IsUndefined,
					Logs:          res.Logs,
					SessionClosed: res.SessionClosed,
				}
				if res.Error != nil {
					tr.IsError = true
					tr.Error = &agent.ToolError{
						Status:   string(res.Error.Status),
						Message:  res.Error.Message,
						Filename: res.Error.Filename,
						Line:     res.Error.Line,
						Column:   res.Error.Column,
						Stack:    res.Error.Stack,
					}
				}
				_ = emit(console.WindowEvent{
					Type:       console.EventToolCallResult,
					Actor:      req.Actor,
					FloorDepth: req.FloorDepth,
					TurnIndex:  n,
					SourceCode: req.Code,
					ToolResult: tr,
				})
				return console.SubmitOutcome{TurnIndex: n, SessionClosed: res.SessionClosed}, nil
			},
			HardInterruptFunc: func() error {
				hardDestroyed.Add(1)
				sessMu.Lock()
				defer sessMu.Unlock()
				return sess.Close()
			},
		},
	})
	defer ui.Close()

	runDone := make(chan error, 1)
	go func() {
		runDone <- ui.Run(context.Background())
	}()

	// Turn 1: multiline JS defining a variable + returning a 6-line string (folds at 3 lines).
	_, _ = io.WriteString(pw, "var keepMe = 42;\n")
	time.Sleep(40 * time.Millisecond)

	// Turn 2: long loop interrupted softly by 1st Ctrl+C; keepMe must survive!
	_, _ = io.WriteString(pw, "while (true) {}\n")
	time.Sleep(80 * time.Millisecond)
	intCh <- struct{}{}
	time.Sleep(100 * time.Millisecond)

	// Turn 3: verify keepMe survived soft interrupt and prompt returned!
	_, _ = io.WriteString(pw, "const _3 = 'a\\nb\\nc\\nd\\ne\\nf';\nkeepMe\n")
	time.Sleep(80 * time.Millisecond)

	// Turn 4: comment-only input routes as doro.ask sugar.
	_, _ = io.WriteString(pw, "// 帮我检查变量\n")
	time.Sleep(80 * time.Millisecond)

	// Turn 5: retrieve full multiline value `_3` (folded at 3 lines with `_5` notice).
	_, _ = io.WriteString(pw, "_3\n")
	time.Sleep(80 * time.Millisecond)

	_ = pw.Close()

	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("ui.Run returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ui.Run timed out waiting for EOF exit")
	}

	if hardDestroyed.Load() != 0 {
		t.Fatalf("soft interrupt should not have hard-destroyed session")
	}

	commentMu.Lock()
	gotComments := append([]string(nil), commentsReceived...)
	commentMu.Unlock()
	if len(gotComments) != 1 || gotComments[0] != "帮我检查变量" {
		t.Fatalf("comment-only ask sugar = %v, want [帮我检查变量]", gotComments)
	}

	stdoutStr := outBuf.String()
	stderrStr := errBuf.String()
	if !strings.Contains(stdoutStr, "42\n") {
		t.Fatalf("variable keepMe did not survive soft interrupt:\nstdout:\n%s\nstderr:\n%s", stdoutStr, stderrStr)
	}
	if !strings.Contains(stdoutStr, "收到指令: 帮我检查变量") {
		t.Fatalf("missing agent reply:\n%s", stdoutStr)
	}
	if !strings.Contains(stdoutStr, "…已折叠 3 行，_") {
		t.Fatalf("expected folded result notice in stdout:\n%s", stdoutStr)
	}
	if !strings.Contains(stderrStr, "interrupted (Ctrl+C): window and variables preserved") {
		t.Fatalf("missing soft interrupt notice:\n%s", stderrStr)
	}
	// Prompts should use `user › ` (never legacy `doro>`).
	if strings.Contains(stderrStr, "doro>") {
		t.Fatalf("legacy doro> prompt found in output:\n%s", stderrStr)
	}
	if !strings.Contains(stderrStr, "user › ") {
		t.Fatalf("expected user › prompt in stderr:\n%s", stderrStr)
	}
}

func TestPromptAskNestedAndSecret(t *testing.T) {
	var outBuf, errBuf bytes.Buffer
	showPrompt := true
	ed := NewReaderEditor(strings.NewReader("不用，直接改\nsuper-secret-token\n"), &errBuf, showPrompt, nil)
	defer ed.Close()

	ui := New(Config{
		Stdout:     &outBuf,
		Stderr:     &errBuf,
		Editor:     ed,
		PlainMode:  true,
		ShowPrompt: &showPrompt,
	})
	defer ui.Close()

	ans, err := ui.PromptAsk(context.Background(), 1, "旧行为要保留吗？", false)
	if err != nil {
		t.Fatalf("PromptAsk normal err = %v", err)
	}
	if ans != "不用，直接改" {
		t.Fatalf("PromptAsk answer = %q", ans)
	}
	if !strings.Contains(errBuf.String(), "  user › ") {
		t.Fatalf("nested ask prompt missing FloorDepth indentation: %q", errBuf.String())
	}

	sec, err := ui.PromptAsk(context.Background(), 2, "请输入 token", true)
	if err != nil {
		t.Fatalf("PromptAsk secret err = %v", err)
	}
	if sec != "super-secret-token" {
		t.Fatalf("PromptAsk secret = %q", sec)
	}
	// Secret input must NOT be added to editor history!
	for _, h := range ed.History() {
		if strings.Contains(h, "super-secret-token") {
			t.Fatalf("secret leaked into editor history: %v", ed.History())
		}
	}
}

func TestTUIRunIdleCtrlCAndExitOutcome(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()
	intCh := make(chan struct{}, 2)

	var outBuf, errBuf bytes.Buffer
	var submitted []string
	var mu sync.Mutex

	done := make(chan error, 1)
	go func() {
		done <- Run(context.Background(), Config{
			Stdin:       pr,
			Stdout:      &outBuf,
			Stderr:      &errBuf,
			InterruptCh: intCh,
			PlainMode:   true,
			Backend: console.WindowBackendFunc{
				SubmitFunc: func(ctx context.Context, req console.SubmitRequest, emit func(console.WindowEvent) error) (console.SubmitOutcome, error) {
					mu.Lock()
					submitted = append(submitted, req.Code)
					mu.Unlock()
					if strings.TrimSpace(req.Code) == "exit()" {
						return console.SubmitOutcome{Exit: true}, nil
					}
					return console.SubmitOutcome{}, nil
				},
			},
		})
	}()

	// Send idle Ctrl+C while buffering an incomplete multiline block; buffer must clear cleanly.
	_, _ = io.WriteString(pw, "const x = {\n")
	time.Sleep(30 * time.Millisecond)
	intCh <- struct{}{}
	time.Sleep(30 * time.Millisecond)

	// Next line should submit cleanly on its own (no leftover `const x = {`).
	_, _ = io.WriteString(pw, "exit()\n")
	_ = pw.Close()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run timed out")
	}

	mu.Lock()
	got := append([]string(nil), submitted...)
	mu.Unlock()
	if len(got) != 1 || got[0] != "exit()" {
		t.Fatalf("submitted = %v, want [exit()]", got)
	}
	if !strings.Contains(errBuf.String(), "^C (input cleared") {
		t.Fatalf("expected idle Ctrl+C notice in stderr:\n%s", errBuf.String())
	}
}

func TestPlainModeSharesRendererAndSessionClosedNotice(t *testing.T) {
	var outBuf, errBuf bytes.Buffer
	ui := New(Config{
		Stdin:     strings.NewReader("closeMe()\n"),
		Stdout:    &outBuf,
		Stderr:    &errBuf,
		PlainMode: true,
		Backend: console.WindowBackendFunc{
			SubmitFunc: func(ctx context.Context, req console.SubmitRequest, emit func(console.WindowEvent) error) (console.SubmitOutcome, error) {
				_ = emit(console.WindowEvent{
					Type:      console.EventToolCallResult,
					TurnIndex: 1,
					ToolResult: &agent.ToolCallResultEvent{
						Status:    agent.StatusCompleted,
						HasResult: true,
						Result:    "L1\nL2\nL3\nL4",
					},
				})
				return console.SubmitOutcome{TurnIndex: 1, SessionClosed: true}, nil
			},
		},
	})
	defer ui.Close()

	// Dynamically updating fold threshold via ui.Renderer() must affect PlainMode consumer!
	ui.Renderer().SetResultFoldLines(2)

	if err := ui.Run(context.Background()); err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if !strings.Contains(outBuf.String(), "…已折叠 2 行，_1 取全部") {
		t.Fatalf("PlainMode did not apply dynamic SetResultFoldLines(2):\n%s", outBuf.String())
	}
	if !strings.Contains(errBuf.String(), "window closed and previous variables were lost") {
		t.Fatalf("missing SessionClosed notice:\n%s", errBuf.String())
	}
}

func TestLoopGuardEventRenderingInTUIAndPlainConsumer(t *testing.T) {
	ev := console.FromAgentEvent("doro", 1, agent.Event{
		Type: agent.EventLoopGuard,
		Step: 3,
		LoopGuard: &agent.LoopGuardEvent{
			Reason:   agent.LoopGuardRepeatedCall,
			Count:    3,
			CallID:   "c3",
			ToolName: agent.DefaultToolName,
			Message:  "Loop guard: repeated 3 times.",
		},
	})
	if ev.Type != console.EventLoopGuard || ev.LoopGuard == nil || ev.LoopGuard.Message != "Loop guard: repeated 3 times." {
		t.Fatalf("console.FromAgentEvent failed for console.EventLoopGuard: %+v", ev)
	}

	var tuiOut bytes.Buffer
	tc := NewTUIConsumer(console.NewRenderer(&tuiOut, console.RenderConfig{Color: false}))
	if err := tc.Consume(ev); err != nil {
		t.Fatalf("TUIConsumer.Consume: %v", err)
	}
	if !strings.Contains(tuiOut.String(), "Loop guard: repeated 3 times.") {
		t.Fatalf("TUIConsumer did not render loop_guard message: %q", tuiOut.String())
	}

	var plainOut, plainErr bytes.Buffer
	pc := NewPlainConsumer(&plainOut, &plainErr, console.RenderConfig{Color: false})
	if err := pc.Consume(ev); err != nil {
		t.Fatalf("PlainConsumer.Consume: %v", err)
	}
	if !strings.Contains(plainErr.String(), "Loop guard: repeated 3 times.") {
		t.Fatalf("PlainConsumer did not render loop_guard message to stderr: %q", plainErr.String())
	}
}

func TestContextPrunedAndContextLimitEventRendering(t *testing.T) {
	before, after := int64(820), int64(540)
	prunedEv := console.FromAgentEvent("doro", 1, agent.Event{
		Type: agent.EventContextPruned,
		Step: 2,
		ContextPruned: &agent.ContextPrunedEvent{
			Step:                  2,
			RemovedBlocks:         3,
			EstimatedTokensBefore: &before,
			EstimatedTokensAfter:  &after,
			Source:                agent.OccupancySourceProviderDelta,
		},
	})
	limitEv := console.FromAgentEvent("doro", 1, agent.Event{
		Type: agent.EventLimitReminder,
		Step: 2,
		LimitReminder: &agent.LimitReminderEvent{
			Reason:  agent.LimitReminderReasonContextLimit,
			Step:    2,
			Message: "[System context limit notice] high occupancy",
		},
	})
	if prunedEv.Type != console.EventContextPruned || prunedEv.ContextPruned == nil {
		t.Fatalf("console.FromAgentEvent failed for console.EventContextPruned: %+v", prunedEv)
	}

	var tuiOut bytes.Buffer
	tc := NewTUIConsumer(console.NewRenderer(&tuiOut, console.RenderConfig{Color: false}))
	if err := tc.Consume(prunedEv); err != nil {
		t.Fatalf("TUIConsumer.Consume(pruned): %v", err)
	}
	if err := tc.Consume(limitEv); err != nil {
		t.Fatalf("TUIConsumer.Consume(limit): %v", err)
	}
	if !strings.Contains(tuiOut.String(), "pruned 3 historical thinking block(s)") || !strings.Contains(tuiOut.String(), "high occupancy") {
		t.Fatalf("TUIConsumer output missing context_pruned / context_limit: %q", tuiOut.String())
	}

	var plainOut, plainErr bytes.Buffer
	pc := NewPlainConsumer(&plainOut, &plainErr, console.RenderConfig{Color: false})
	if err := pc.Consume(prunedEv); err != nil {
		t.Fatalf("PlainConsumer.Consume(pruned): %v", err)
	}
	if err := pc.Consume(limitEv); err != nil {
		t.Fatalf("PlainConsumer.Consume(limit): %v", err)
	}
	if !strings.Contains(plainErr.String(), "pruned 3 historical thinking block(s)") || !strings.Contains(plainErr.String(), "high occupancy") {
		t.Fatalf("PlainConsumer stderr missing context_pruned / context_limit: %q", plainErr.String())
	}

	// Verify time_limit / merged reminders render their message instead of "step N/0".
	remMs := int64(4000)
	mergedEv := console.FromAgentEvent("doro", 1, agent.Event{
		Type: agent.EventLimitReminder,
		Step: 2,
		LimitReminder: &agent.LimitReminderEvent{
			Reason:              agent.LimitReminderReasonTimeLimit,
			Reasons:             []string{agent.LimitReminderReasonTimeLimit, agent.LimitReminderReasonTokenLimit},
			Step:                2,
			MaxDurationMs:       100000,
			RemainingDurationMs: &remMs,
			FinalStep:           true,
			ToolsDisabled:       true,
			Message:             "[System budget notice] Multiple limits reached (time_limit, token_limit) and tools are now disabled.",
		},
	})
	tuiOut.Reset()
	if err := tc.Consume(mergedEv); err != nil {
		t.Fatalf("TUIConsumer.Consume(merged): %v", err)
	}
	if !strings.Contains(tuiOut.String(), "Multiple limits reached") || strings.Contains(tuiOut.String(), "(2/0)") {
		t.Fatalf("unexpected TUIConsumer merged reminder output: %q", tuiOut.String())
	}
	plainErr.Reset()
	if err := pc.Consume(mergedEv); err != nil {
		t.Fatalf("PlainConsumer.Consume(merged): %v", err)
	}
	if !strings.Contains(plainErr.String(), "Multiple limits reached") || strings.Contains(plainErr.String(), "(2/0)") {
		t.Fatalf("unexpected PlainConsumer merged reminder output: %q", plainErr.String())
	}
}

func TestDeltaEndsBeforeNotice(t *testing.T) {
	var out bytes.Buffer
	consumer := NewTUIConsumer(console.NewRenderer(&out, console.RenderConfig{}))
	for _, ev := range []console.WindowEvent{
		{Type: console.EventTextDelta, Text: "part"},
		{Type: console.EventTextDelta, Text: "ial"},
		{Type: console.EventSystemNotice, Notice: "done"},
	} {
		if err := consumer.Consume(ev); err != nil {
			t.Fatal(err)
		}
	}
	if got := out.String(); got != "partial\ndone\n" {
		t.Fatalf("streamed output %q", got)
	}
}
