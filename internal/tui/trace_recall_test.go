package tui

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nyaosorg/go-readline-ny/keys"
	"github.com/nyaosorg/go-ttyadapter/auto"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/mode"
)

func TestTUIAppendOnlyTraceFailureReceiptRecallAndRetrievalHints(t *testing.T) {
	diffs := []filediff.FileDiff{
		{
			ID:         "diff-1",
			Path:       "pkg/calc.go",
			ChangeType: "modified",
			Additions:  4,
			Deletions:  1,
			Unified:    "--- a/pkg/calc.go\n+++ b/pkg/calc.go\n@@ -1,2 +1,5 @@\n package pkg\n-old()\n+new()\n",
			CanUndo:    true,
		},
	}
	editReceipts := &receipts.TurnSummary{
		Total:        2,
		Completed:    1,
		Denied:       1,
		MutatedPaths: []string{"pkg/calc.go"},
		Items: []receipts.Receipt{
			{
				ID:       "r1",
				Kind:     receipts.KindFSEdit,
				Status:   receipts.StatusCompleted,
				Mutating: true,
				Target:   "pkg/calc.go",
				Diff:     &receipts.DiffStat{ChangeType: "modified", Additions: 4, Deletions: 1},
			},
			{
				ID:     "r2",
				Kind:   receipts.KindExecRun,
				Status: receipts.StatusDenied,
				Target: "rm",
			},
		},
	}

	agentEvents := []console.WindowEvent{
		{
			Type: console.EventToolCallStart, SessionID: "s-tui", VMGeneration: 1,
			EventID: "ev-1", CallID: "c1", Actor: "doro", ActorKind: console.ActorAgent, FloorDepth: 1,
			Code:     "const big = loadBig(); big",
			ToolCall: &agent.ToolCallStartEvent{CallID: "c1", ToolName: "run_code", Code: "const big = loadBig(); big"},
		},
		{
			Type: console.EventToolCallResult, SessionID: "s-tui", VMGeneration: 1,
			EventID: "ev-1-r", ParentEventID: "ev-1", CallID: "c1", TurnSeq: 1, ShowIndex: 1, TurnIndex: 1,
			Actor: "doro", ActorKind: console.ActorAgent, FloorDepth: 1, Duration: 15 * time.Millisecond,
			ToolResult: &agent.ToolCallResultEvent{
				CallID: "c1", Status: "completed", HasResult: true,
				// Single-line truncated result (folded == 0, Truncated == true):
				// MUST still emit a clear `_1` / `session.show(1)` retrieval hint!
				Result:    `{"summary":"truncated-single-line-payload"}`,
				Truncated: true,
				Logs:      []mode.LogEntry{{Level: "log", Message: "step1-log-line"}},
				Receipts:  editReceipts,
			},
			Receipts:  editReceipts,
			FileDiffs: diffs,
		},
		{
			Type: console.EventToolCallStart, SessionID: "s-tui", VMGeneration: 1,
			EventID: "ev-2", CallID: "c2", Actor: "doro", ActorKind: console.ActorAgent, FloorDepth: 1,
			Code:     "throw new Error('tui-step2-boom')",
			ToolCall: &agent.ToolCallStartEvent{CallID: "c2", ToolName: "run_code", Code: "throw new Error('tui-step2-boom')"},
		},
		{
			Type: console.EventToolCallResult, SessionID: "s-tui", VMGeneration: 1,
			EventID: "ev-2-r", ParentEventID: "ev-2", CallID: "c2", TurnSeq: 2, ShowIndex: 2,
			Actor: "doro", ActorKind: console.ActorAgent, FloorDepth: 1, Duration: 9 * time.Millisecond,
			ToolResult: &agent.ToolCallResultEvent{
				CallID: "c2", Status: "runtime_error", IsError: true,
				Error: &agent.ToolError{Status: "runtime_error", Message: "tui-step2-boom"},
			},
		},
		{
			Type: console.EventTurnEnd, SessionID: "s-tui", VMGeneration: 1,
			EventID: "ev-end", Actor: "doro", ActorKind: console.ActorAgent, FloorDepth: 1,
			TurnEnd: &agent.TurnEndEvent{StopReason: agent.StopCompleted, Steps: 2, ToolCalls: 2},
		},
	}

	// 1. Verify PlainConsumer also emits the `_1` / `session.show(1)` retrieval hint with zero ANSI.
	var plainOut, plainErr bytes.Buffer
	plain := NewPlainConsumer(&plainOut, &plainErr, console.RenderConfig{Color: false})
	for _, ev := range agentEvents {
		if err := plain.Consume(ev); err != nil {
			t.Fatalf("plain Consume: %v", err)
		}
	}
	if strings.ContainsRune(plainOut.String()+plainErr.String(), '\x1b') {
		t.Fatalf("PlainConsumer emitted ANSI escapes")
	}
	if !strings.Contains(plainOut.String(), "_1") || !strings.Contains(plainOut.String(), "session.show(1)") {
		t.Fatalf("PlainConsumer missing _1 / session.show(1) hint on truncated result:\n%s", plainOut.String())
	}

	// 2. Run interactive TUI (NO_COLOR=1):
	//    - Turn 1 runs the multi-step Agent sequence via Backend.Submit
	//    - Then user invokes `.trace`, `.trace 2`, `.failures`, `.receipts`, and `exit(0)`.
	var termBuf, outBuf, errBuf bytes.Buffer
	var submitted []string
	var prefixAfterTurn1 string

	pilot := &auto.Pilot{Text: []string{
		"runAgent()", keys.Enter,
		".trace", keys.Enter,
		".trace 2", keys.Enter,
		".failures", keys.Enter,
		".receipts", keys.Enter,
		"exit(0)", keys.Enter,
	}}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &termBuf, Tty: pilot, Color: false})
	defer ed.Close()

	ui := New(Config{
		Editor:    ed,
		HasModel:  true,
		Stdout:    &outBuf,
		Stderr:    &errBuf,
		LookupEnv: func(k string) (string, bool) { return "1", k == "NO_COLOR" },
		Backend: console.WindowBackendFunc{
			SubmitFunc: func(_ context.Context, req console.SubmitRequest, emit func(console.WindowEvent) error) (console.SubmitOutcome, error) {
				submitted = append(submitted, req.Code)
				if req.Code == "runAgent()" {
					for _, ev := range agentEvents {
						if err := emit(ev); err != nil {
							return console.SubmitOutcome{}, err
						}
					}
					prefixAfterTurn1 = outBuf.String()
					return console.SubmitOutcome{}, nil
				}
				if req.Code == "exit(0)" {
					return console.SubmitOutcome{Exit: true}, nil
				}
				return console.SubmitOutcome{}, nil
			},
		},
	})
	defer ui.Close()

	if err := ui.Run(t.Context()); err != nil {
		t.Fatalf("ui.Run err: %v", err)
	}

	// Recall commands (.trace, .trace 2, .failures, .receipts) MUST NOT call Backend.Submit!
	if len(submitted) != 2 || submitted[0] != "runAgent()" || submitted[1] != "exit(0)" {
		t.Fatalf("recall commands re-executed backend code! submitted=%v", submitted)
	}

	finalOut := outBuf.String()
	// Strict append-only guarantee: previously printed scrollback MUST remain an exact untouched prefix!
	if prefixAfterTurn1 == "" || !strings.HasPrefix(finalOut, prefixAfterTurn1) {
		t.Fatalf("TUI rewrote already-printed scrollback!\nprefix len=%d final len=%d", len(prefixAfterTurn1), len(finalOut))
	}
	// Zero ANSI escape sequences under NO_COLOR.
	if strings.ContainsRune(finalOut, '\x1b') {
		t.Fatalf("NO_COLOR TUI output contained ANSI escape sequences:\n%q", finalOut)
	}

	// Verify truncated result retrieval hint in Turn 1 output.
	if !strings.Contains(prefixAfterTurn1, "…完整结果可用 _1 取回（session.show(1)）") {
		t.Fatalf("missing _1 retrieval hint in turn 1 output:\n%s", prefixAfterTurn1)
	}

	// Verify appended recall output contains trace summary, step 2 detail, failures, and receipts.
	appended := finalOut[len(prefixAfterTurn1):]
	for _, want := range []string{
		"execution trace (2 step(s)):",
		"▸ 执行了 2 步 JavaScript",
		"✓ 修改了 1 个文件",
		"✗ 1 处失败",
		"trace step #2 (doro",
		"tui-step2-boom",
		"execution failures (1):",
		"step #2 (doro): tui-step2-boom",
		"receipts: 1 edit · 1 cmd · 1 denied",
		"M pkg/calc.go (+4/-1)",
	} {
		if !strings.Contains(appended, want) {
			t.Errorf("appended recall output missing %q:\n%s", want, appended)
		}
	}
}
