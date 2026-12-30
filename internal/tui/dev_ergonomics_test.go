package tui

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nyaosorg/go-readline-ny/keys"
	"github.com/nyaosorg/go-ttyadapter/auto"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

type syncedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestDraftPreservedDuringConcurrentStreamingOutput(t *testing.T) {
	var out syncedBuffer
	draft := `const 路径 = "C:\Users\开发者\workspace\pkg\calc.go"`

	// Type draft, move cursor 4 runes left (before `.go"`), pause for concurrent
	// streaming output, then insert `_v2` and submit with Enter.
	insertReady := make(chan struct{})
	streamDone := make(chan struct{})

	pilot := &resizePilot{
		Pilot: auto.Pilot{
			Width: 100,
			Text: []string{
				draft,
				keys.Left, keys.Left, keys.Left, keys.Left,
				"_v2",
				keys.Enter,
			},
		},
	}
	pilot.OnGetKey = func(p *auto.Pilot) error {
		if len(p.Text) > 0 && p.Text[0] == "_v2" {
			close(insertReady)
			<-streamDone
		}
		return nil
	}

	ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: pilot, Color: true})
	defer ed.Close()

	renderer := console.NewRenderer(&out, console.RenderConfig{Color: true, ResultFoldLines: 4})
	consumer := NewTUIConsumer(renderer)
	consumer.SetDraftPreserver(ed)
	consumer.SetInteractiveHints(true)

	type readRes struct {
		text string
		err  error
	}
	resCh := make(chan readRes, 1)
	go func() {
		line, err := ed.readLine(t.Context(), "user [JS] › ", jsInput, true)
		resCh <- readRes{text: line, err: err}
	}()

	select {
	case <-insertReady:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for readline to reach mid-draft wait state")
	}

	// Verify ActiveDraft sees exact text & cursor while waiting.
	gotDraft, gotCursor, active := ed.ActiveDraft()
	if !active || gotDraft != draft {
		t.Fatalf("ActiveDraft() = (%q, %d, %v), want (%q, active=true)", gotDraft, gotCursor, active, draft)
	}
	wantCursor := len([]rune(draft)) - 4
	if gotCursor != wantCursor {
		t.Fatalf("ActiveDraft cursor = %d, want %d", gotCursor, wantCursor)
	}

	// Emit long streaming text, background logs, and a tool result with receipts & diffs
	// while the user is actively sitting mid-draft.
	streamEvents := []console.WindowEvent{
		{Type: console.EventTextDelta, Actor: "doro", FloorDepth: 1, Text: "streaming partial chunk without newline"},
		{Type: console.EventTextDelta, Actor: "doro", FloorDepth: 1, Text: "second streamed line\n"},
		{
			Type:       console.EventBackgroundLogs,
			Actor:      "doro",
			FloorDepth: 1,
			BackgroundLogs: &agent.BackgroundLogsEvent{
				Entries: []mode.LogEntry{{Level: "log", Message: "bg server READY on 127.0.0.1:8080"}},
			},
		},
		{
			Type:       console.EventToolCallResult,
			Actor:      "doro",
			FloorDepth: 1,
			TurnIndex:  2,
			ToolResult: &agent.ToolCallResultEvent{
				Status:    agent.StatusCompleted,
				HasResult: true,
				Result: map[string]any{
					"stdout":   strings.Repeat("ok pkg/step\n", 8) + "--- FAIL: TestInvoiceSummary (0.01s)\n    calc_test.go:18: got 99, want 100\nFAIL\texample.com/billing\t0.02s\n",
					"stderr":   "",
					"exitCode": 1,
				},
			},
			Receipts: &receipts.TurnSummary{
				Total:     2,
				Completed: 2,
				Items: []receipts.Receipt{
					{Kind: receipts.KindFSEdit, Status: receipts.StatusCompleted, Target: "pkg/calc.go"},
					{Kind: receipts.KindExecRun, Status: receipts.StatusCompleted, Target: "go"},
				},
			},
			FileDiffs: []filediff.FileDiff{
				{Path: "pkg/calc.go", ChangeType: "modified", Additions: 3, Deletions: 1, CanUndo: true},
			},
		},
		{Type: console.EventSystemNotice, Notice: "async notice arrived safely"},
	}
	for _, ev := range streamEvents {
		if err := consumer.Consume(ev); err != nil {
			t.Fatalf("Consume(%s): %v", ev.Type, err)
		}
	}

	// Re-check ActiveDraft after streaming: buffer and cursor must be untouched!
	gotDraft2, gotCursor2, active2 := ed.ActiveDraft()
	if !active2 || gotDraft2 != draft || gotCursor2 != wantCursor {
		t.Fatalf("draft corrupted by streaming: got (%q, %d, %v), want (%q, %d, true)", gotDraft2, gotCursor2, active2, draft, wantCursor)
	}

	close(streamDone)

	select {
	case res := <-resCh:
		if res.err != nil {
			t.Fatalf("readLine error: %v", res.err)
		}
		wantFinal := `const 路径 = "C:\Users\开发者\workspace\pkg\calc_v2.go"`
		if res.text != wantFinal {
			t.Fatalf("submitted draft = %q, want %q", res.text, wantFinal)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for readLine to finish")
	}

	plainOut := console.StripANSI(out.String())
	for _, want := range []string{
		"streaming partial chunk without newline",
		"second streamed line",
		"bg server READY on 127.0.0.1:8080",
		"failures (exit 1):",
		"TestInvoiceSummary",
		"receipts: 1 edit · 1 cmd · 0 denied",
		"M pkg/calc.go (+3/-1)",
		"async notice arrived safely",
	} {
		if !strings.Contains(plainOut, want) {
			t.Errorf("terminal output missing %q:\n%s", want, plainOut)
		}
	}
}

func TestMultilinePasteCJKLongPathResizeHistoryModeAndCancel(t *testing.T) {
	longPath := `H:\Worktrees\开发者项目\internal\pkg\billing\invoice_calculator_v2_test.go`
	pastedBlock := "检查路径 " + longPath + "\r\n.mode js\r\n第二行中文描述"

	var termOut bytes.Buffer
	pilot := &resizePilot{
		Pilot: auto.Pilot{
			Width: 90,
			Text: []string{
				// 1. Switch to AI via Ctrl+/ on empty prompt, paste multiline CJK + long path + literal ".mode js",
				//    edit mid-draft after resize, and submit.
				keys.CtrlUnderbar,
				"\x1b[200~", pastedBlock, "\x1b[201~",
				keys.Left, keys.Left, "修改",
				keys.Enter,
				// 2. Recall pasted AI entry with Up, verify Ctrl+/ round-trip preserves AI draft across JS without clobbering, then cancel with Ctrl+C.
				keys.Up, keys.CtrlUnderbar, keys.CtrlUnderbar, keys.CtrlC,
				// 3. Switch back to JS via `.mode js`, type CJK + long path JS, resize narrow & wide, submit.
				".mode js", keys.Enter,
				`const 文件 = "` + strings.ReplaceAll(longPath, `\`, `\\`) + `"`,
				keys.Left, "!",
				keys.Enter,
				// 4. Recall JS entry via Ctrl+R search and submit.
				keys.CtrlR, "文件", keys.Enter, keys.Enter,
			},
		},
	}
	pilot.OnGetKey = func(p *auto.Pilot) error {
		if len(p.Text) > 0 && p.Text[0] == "修改" {
			p.Width = 24
			pilot.resize(24, 24)
			p.Width = 12
			pilot.resize(12, 24)
			p.Width = 90
			pilot.resize(90, 24)
		}
		if len(p.Text) > 0 && p.Text[0] == "!" {
			p.Width = 18
			pilot.resize(18, 24)
			p.Width = 100
			pilot.resize(100, 24)
		}
		return nil
	}

	ed := NewReadlineEditor(ReadlineConfig{Writer: &termOut, Tty: pilot, Color: false})
	defer ed.Close()

	var stdout, stderr bytes.Buffer
	ui := New(Config{
		Editor:    ed,
		HasModel:  true,
		Stdout:    &stdout,
		Stderr:    &stderr,
		LookupEnv: func(k string) (string, bool) { return "1", k == "NO_COLOR" },
	})
	defer ui.Close()

	// Submission 1: pasted AI multiline block with mid-draft CJK edit after resize.
	code1, cls1, err := ui.readSubmission(t.Context(), 0)
	if err != nil {
		t.Fatalf("submission 1 err: %v", err)
	}
	want1 := "检查路径 " + longPath + "\r\n.mode js\r\n第二行中文修改描述"
	if ui.inputMode != aiInput || cls1.Kind != console.InputCommentOnly || cls1.CommentText != want1 {
		t.Fatalf("submission 1: mode=%q cls=%+v code=%q want=%q", ui.inputMode, cls1, code1, want1)
	}

	// Submission 2: recalled draft cancelled by Ctrl+C (mode stays AI, no extra history).
	if _, _, err := ui.readSubmission(t.Context(), 0); !errors.Is(err, ErrInterrupted) {
		t.Fatalf("submission 2 err = %v, want ErrInterrupted", err)
	}
	if ui.inputMode != aiInput {
		t.Fatalf("Ctrl+C changed mode to %q, want AI", ui.inputMode)
	}

	// Submission 3: `.mode js` switches cleanly, then CJK + escaped long path edited across resizes.
	code3, cls3, err := ui.readSubmission(t.Context(), 0)
	if err != nil {
		t.Fatalf("submission 3 err: %v", err)
	}
	want3 := `const 文件 = "` + strings.ReplaceAll(longPath, `\`, `\\`) + `!"`
	if ui.inputMode != jsInput || cls3.Kind != console.InputCode || code3 != want3 {
		t.Fatalf("submission 3: mode=%q code=%q want=%q", ui.inputMode, code3, want3)
	}

	// Submission 4: Ctrl+R search recalls JS line verbatim.
	code4, _, err := ui.readSubmission(t.Context(), 0)
	if err != nil || code4 != want3 || len(pilot.Text) != 0 {
		t.Fatalf("submission 4: code=%q err=%v remaining=%q", code4, err, pilot.Text)
	}
}

func TestCommandFailureLocatorAndNoColorParity(t *testing.T) {
	goTestOut := strings.Repeat("ok  example.com/pkg/ok\t0.01s\n", 12) +
		"=== RUN   TestInvoiceSummary\n" +
		"--- FAIL: TestInvoiceSummary (0.00s)\n" +
		"    calc_test.go:42: got 99, want 100\n" +
		"FAIL\texample.com/pkg/billing\t0.03s\n"
	pytestOut := strings.Repeat("tests/test_ok.py::test_pass PASSED\n", 10) +
		"FAILED tests/test_billing.py::test_discount - AssertionError: expected 100\n" +
		"E       assert 99 == 100\n"
	rustOut := "running 3 tests\ntest calc::tests::discount ... FAILED\nerror[E0308]: mismatched types\n"

	events := []console.WindowEvent{
		{
			Type:       console.EventToolCallResult,
			Actor:      "doro",
			FloorDepth: 1,
			TurnIndex:  1,
			ToolResult: &agent.ToolCallResultEvent{
				CallID:    "go-fail",
				Status:    agent.StatusCompleted,
				HasResult: true,
				Result:    map[string]any{"stdout": goTestOut, "stderr": "", "exitCode": 1},
			},
		},
		{
			Type:       console.EventToolCallResult,
			Actor:      "doro",
			FloorDepth: 1,
			TurnIndex:  2,
			ToolResult: &agent.ToolCallResultEvent{
				CallID:    "py-fail",
				Status:    agent.StatusCompleted,
				HasResult: true,
				Result:    map[string]any{"stdout": pytestOut, "stderr": "", "exitCode": 1},
			},
		},
		{
			Type:       console.EventToolCallResult,
			Actor:      "doro",
			FloorDepth: 1,
			TurnIndex:  3,
			ToolResult: &agent.ToolCallResultEvent{
				CallID:    "rs-fail",
				Status:    agent.StatusCompleted,
				HasResult: true,
				Result:    map[string]any{"stdout": rustOut, "stderr": "panicked at src/lib.rs:12\n", "exitCode": 101},
			},
		},
		{
			Type:       console.EventToolCallResult,
			Actor:      "doro",
			FloorDepth: 1,
			TurnIndex:  4,
			ToolResult: &agent.ToolCallResultEvent{
				CallID:    "timeout-cmd",
				Status:    agent.StatusCompleted,
				HasResult: true,
				Result:    map[string]any{"stdout": "still running...\n", "stderr": "", "exitCode": -1, "timedOut": true},
			},
		},
	}

	var tuiColorBuf, tuiNoColorBuf, plainOut, plainErr bytes.Buffer
	tuiColor := NewTUIConsumer(console.NewRenderer(&tuiColorBuf, console.RenderConfig{Color: true, ResultFoldLines: 5}))
	tuiNoColor := NewTUIConsumer(console.NewRenderer(&tuiNoColorBuf, console.RenderConfig{Color: false, ResultFoldLines: 5}))
	plain := NewPlainConsumer(&plainOut, &plainErr, console.RenderConfig{Color: false, ResultFoldLines: 5})

	for _, ev := range events {
		if err := tuiColor.Consume(ev); err != nil {
			t.Fatal(err)
		}
		if err := tuiNoColor.Consume(ev); err != nil {
			t.Fatal(err)
		}
		if err := plain.Consume(ev); err != nil {
			t.Fatal(err)
		}
	}

	if !reflect.DeepEqual(tuiColor.Summary(), plain.Summary()) {
		t.Fatalf("TUI vs Plain summary mismatch:\nTUI:   %+v\nPlain: %+v", tuiColor.Summary(), plain.Summary())
	}
	if len(tuiColor.Summary().CommandFailures) != 4 {
		t.Fatalf("CommandFailures count = %d, want 4", len(tuiColor.Summary().CommandFailures))
	}

	// NO_COLOR and PlainConsumer MUST emit ZERO ANSI escape sequences!
	if strings.ContainsRune(tuiNoColorBuf.String(), '\x1b') {
		t.Fatalf("NO_COLOR TUIConsumer emitted ANSI escape:\n%q", tuiNoColorBuf.String())
	}
	if strings.ContainsRune(plainOut.String()+plainErr.String(), '\x1b') {
		t.Fatalf("PlainConsumer emitted ANSI escape:\n%q", plainOut.String()+plainErr.String())
	}

	for name, rendered := range map[string]string{
		"tui-color":   console.StripANSI(tuiColorBuf.String()),
		"tui-nocolor": tuiNoColorBuf.String(),
		"plain":       plainOut.String() + plainErr.String(),
	} {
		for _, want := range []string{
			"failures (exit 1):",
			"L14: --- FAIL: TestInvoiceSummary",
			"L15: calc_test.go:42: got 99, want 100",
			"L11: FAILED tests/test_billing.py::test_discount",
			"failures (exit 101):",
			"L2: test calc::tests::discount ... FAILED",
			"stderr:L1: panicked at src/lib.rs:12",
			"failures (timed out, exit -1)",
		} {
			if !strings.Contains(rendered, want) {
				t.Errorf("%s output missing %q:\n%s", name, want, rendered)
			}
		}
	}
}

func TestReceiptsFileDiffsDotDiffDotUndoAndReconcile(t *testing.T) {
	diffs := []filediff.FileDiff{
		{
			ID:         "diff_1",
			Path:       "pkg/app.go",
			ChangeType: "modified",
			PreTaskGit: filediff.GitStateUnstaged,
			Additions:  4,
			Deletions:  2,
			Unified:    "--- a/pkg/app.go\n+++ b/pkg/app.go\n@@ -1,3 +1,5 @@\n package pkg\n-old()\n+new()\n",
			CanUndo:    true,
		},
		{
			ID:            "diff_2",
			Path:          "pkg/drift.go",
			ChangeType:    "created",
			Additions:     5,
			Deletions:     0,
			Unified:       "--- /dev/null\n+++ b/pkg/drift.go\n@@ -0,0 +1,2 @@\n+package pkg\n",
			ExternalDrift: true,
			CanUndo:       false,
		},
	}

	ev1 := console.WindowEvent{
		Type:       console.EventToolCallResult,
		Actor:      "doro",
		FloorDepth: 1,
		ToolResult: &agent.ToolCallResultEvent{Status: agent.StatusCompleted},
		Receipts: &receipts.TurnSummary{
			Total:     3,
			Completed: 3,
			Items: []receipts.Receipt{
				{Kind: receipts.KindFSEdit, Status: receipts.StatusCompleted, Target: "pkg/app.go"},
				{Kind: receipts.KindFSWrite, Status: receipts.StatusCompleted, Target: "pkg/drift.go"},
				{Kind: receipts.KindExecRun, Status: receipts.StatusCompleted, Target: "go"},
			},
		},
		FileDiffs: diffs,
	}
	ev2 := console.WindowEvent{
		Type:       console.EventToolCallResult,
		Actor:      "doro",
		FloorDepth: 1,
		ToolResult: &agent.ToolCallResultEvent{Status: string(mode.StatusCanceled)},
		Receipts: &receipts.TurnSummary{
			Total:           1,
			Unknown:         1,
			HasUnknownWrite: true,
			UnknownPaths:    []string{"pkg/app.go"},
			Items: []receipts.Receipt{
				{Kind: receipts.KindFSWrite, Status: receipts.StatusUnknown, Mutating: true, Target: "pkg/app.go"},
			},
		},
	}

	var tuiNoColorBuf, plainOut, plainErr bytes.Buffer
	tc := NewTUIConsumer(console.NewRenderer(&tuiNoColorBuf, console.RenderConfig{Color: false}))
	pc := NewPlainConsumer(&plainOut, &plainErr, console.RenderConfig{Color: false})
	for _, ev := range []console.WindowEvent{ev1, ev2} {
		if err := tc.Consume(ev); err != nil {
			t.Fatal(err)
		}
		if err := pc.Consume(ev); err != nil {
			t.Fatal(err)
		}
	}

	if !reflect.DeepEqual(tc.Summary(), pc.Summary()) {
		t.Fatalf("TUI vs Plain receipt/diff parity mismatch:\nTUI:   %+v\nPlain: %+v", tc.Summary(), pc.Summary())
	}
	for name, s := range map[string]string{"tui-nocolor": tuiNoColorBuf.String(), "plain": plainOut.String() + plainErr.String()} {
		if strings.ContainsRune(s, '\x1b') {
			t.Fatalf("%s emitted ANSI under NO_COLOR/Plain:\n%q", name, s)
		}
		for _, want := range []string{
			"receipts: 2 edits · 1 cmd · 0 denied",
			"M pkg/app.go (+4/-2) [pre-task:unstaged]",
			"A pkg/drift.go (+5/-0) [external-drift]",
			"warning: unknown-outcome host write(s) on [pkg/app.go]",
		} {
			if !strings.Contains(s, want) {
				t.Errorf("%s missing %q:\n%s", name, want, s)
			}
		}
	}

	// Test interactive `.diff`, `.diff pkg/app.go`, pasted literal `.diff`, `.undo pkg/app.go`, and ReconcileArchive startup banner.
	var undoCalledWith []string
	var submitted []string
	pilot := &auto.Pilot{Text: []string{
		".diff pkg/app.go", keys.Enter,
		".diff", keys.Enter,
		".undo pkg/app.go", keys.Enter,
		"\x1b[200~.diff\x1b[201~", keys.Enter, // pasted `.diff` must NOT run dot-command
		"exit(0)", keys.Enter,
	}}
	var termBuf, outBuf, errBuf bytes.Buffer
	ed := NewReadlineEditor(ReadlineConfig{Writer: &termBuf, Tty: pilot, Color: false})
	defer ed.Close()

	reconcileRep := &host.ReconcileReport{
		ExternallyModified:  []string{"pkg/app.go"},
		Missing:             []string{"deleted.txt"},
		OutOfBounds:         []string{"escape-link"},
		StoppedBGProcs:      2,
		UnrecoveredBindings: []string{"serverHandle (function)"},
		HadUnknownReceipts:  true,
	}

	ui := New(Config{
		Editor:         ed,
		HasModel:       true,
		Stdout:         &outBuf,
		Stderr:         &errBuf,
		LookupEnv:      func(k string) (string, bool) { return "1", k == "NO_COLOR" },
		DiffProvider:   func() []filediff.FileDiff { return diffs },
		StartupNotices: []string{FormatReconcileReport(reconcileRep)},
		UndoHandler: func(_ context.Context, path string) (string, error) {
			undoCalledWith = append(undoCalledWith, path)
			return "restored " + path, nil
		},
		Backend: console.WindowBackendFunc{
			SubmitFunc: func(_ context.Context, req console.SubmitRequest, _ func(console.WindowEvent) error) (console.SubmitOutcome, error) {
				submitted = append(submitted, req.Code)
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
	if !slices.Equal(undoCalledWith, []string{"pkg/app.go"}) {
		t.Fatalf("UndoHandler called with %v, want [pkg/app.go]", undoCalledWith)
	}
	// Pasted `.diff` should reach backend as literal input, NOT be intercepted as a dot-command.
	if !slices.Equal(submitted, []string{".diff", "exit(0)"}) {
		t.Fatalf("submitted = %v, want [.diff exit(0)]", submitted)
	}
	// `.diff` and `.undo` typed commands must NEVER enter JS history.
	if slices.Contains(ed.History(), ".diff pkg/app.go") || slices.Contains(ed.History(), ".undo pkg/app.go") {
		t.Fatalf("dot-commands polluted JS history: %q", ed.History())
	}

	outStr := outBuf.String()
	if strings.ContainsRune(outStr, '\x1b') {
		t.Fatalf("NO_COLOR stdout contained ANSI escape:\n%q", outStr)
	}
	for _, want := range []string{
		"resumed archived session — disk reconciliation:",
		"externally modified: pkg/app.go",
		"missing on disk: deleted.txt",
		"skipped out-of-bounds/symlink: escape-link",
		"2 background process(es) terminated at archive time (not restarted)",
		"unrecovered bindings: serverHandle (function)",
		"unknown-outcome writes",
		"no previous writes or commands were automatically replayed",
		"--- a/pkg/app.go",
		"+new()",
		"[external drift: undo blocked]",
		"restored pkg/app.go",
	} {
		if !strings.Contains(outStr, want) {
			t.Errorf("Run stdout missing %q:\n%s", want, outStr)
		}
	}
}

func TestPromptActionApprovalIMESafeAndDraftPreserving(t *testing.T) {
	act := approval.Action{
		RequestID:      "act_1",
		Kind:           approval.ActionExecRun,
		Mutating:       true,
		OutOfWorkspace: true,
		Target:         "npm",
		Detail:         "cmd=npm args=2 cwd=/repo",
		SecretEnvNames: []string{"DEPLOY_KEY", "NPM_TOKEN"},
		BoundaryNote:   "subprocess runs with host-user privileges (no OS sandbox); PathGuard applies to cwd checks only",
	}

	// Verify parser rejects bare Enter, full-width IME, CJK, stray keys, and extra tokens.
	for _, bad := range []string{"", "   ", "\t", "是", "确认", "ｙ", "ｙｅｓ", "ｎ", "y好的", "yes please", "yy", "k", ".mode ai", "1"} {
		if got := ParseConfirmationDecision(bad); got != confirmInvalid {
			t.Errorf("ParseConfirmationDecision(%q) = %v, want confirmInvalid", bad, got)
		}
	}
	for _, allow := range []string{"y", "Y", "yes", "YES", "  Yes \t"} {
		if got := ParseConfirmationDecision(allow); got != confirmAllow {
			t.Errorf("ParseConfirmationDecision(%q) = %v, want confirmAllow", allow, got)
		}
	}
	for _, deny := range []string{"n", "N", "no", "NO", " n "} {
		if got := ParseConfirmationDecision(deny); got != confirmDeny {
			t.Errorf("ParseConfirmationDecision(%q) = %v, want confirmDeny", deny, got)
		}
	}

	// Interactive flow:
	// - Queue a user draft before confirmation.
	// - Send bare Enter, IME text ("是", "ｙ", "y好的"), stray key ("k"), bracketed paste ("y"),
	//   then explicit "n" -> DenyOnce (queued draft preserved!).
	// - Next prompt: standalone Esc -> DenyOnce (queued draft preserved!).
	// - Next prompt: Ctrl+C -> DenyOnce + ErrInterrupted (queued draft preserved!).
	// - Next prompt: explicit "YES" -> AllowOnce (queued draft preserved!).
	// - Top-level readSubmission restores queued draft with cursor at index 8 and remains editable!
	pilot := &auto.Pilot{Text: []string{
		keys.Enter,      // bare Enter -> rejected
		"是", keys.Enter, // IME CJK -> rejected
		"ｙｅｓ", keys.Enter, // full-width IME -> rejected
		"y好的", keys.Enter, // mixed IME -> rejected
		"k", keys.Enter, // stray key -> rejected
		"\x1b[200~y\x1b[201~", keys.Enter, // pasted "y" -> rejected
		"n", keys.Enter, // explicit deny
		keys.Escape,       // Esc -> deny once
		keys.CtrlC,        // Ctrl+C -> deny + ErrInterrupted
		"YES", keys.Enter, // explicit allow once
		"插入", keys.Enter, // edit restored queued draft at cursor index 8!
	}}
	var termOut, stdout, stderr bytes.Buffer
	ed := NewReadlineEditor(ReadlineConfig{Writer: &termOut, Tty: pilot, Color: false})
	defer ed.Close()

	ui := New(Config{
		Editor:    ed,
		HasModel:  true,
		Stdout:    &stdout,
		Stderr:    &stderr,
		LookupEnv: func(k string) (string, bool) { return "1", k == "NO_COLOR" },
	})
	defer ui.Close()

	const savedDraft = "const 保留变量 = 123"
	ui.SetQueuedDraftWithCursor(savedDraft, 8) // right after `const 保留`

	// 1. Bare Enter / IME / stray / paste rejected, then "n" denies.
	rep1, err := ui.PromptActionApproval(t.Context(), act)
	if err != nil || rep1.Decision != approval.DenyOnce {
		t.Fatalf("prompt 1 = (%+v, %v), want DenyOnce, nil", rep1, err)
	}
	if ui.QueuedDraft() != savedDraft {
		t.Fatalf("queued draft altered after IME/deny: got %q, want %q", ui.QueuedDraft(), savedDraft)
	}

	// 2. Standalone Esc denies cleanly.
	act2 := act
	act2.RequestID = "act_2"
	rep2, err := ui.PromptActionApproval(t.Context(), act2)
	if err != nil || rep2.Decision != approval.DenyOnce || !strings.Contains(rep2.Reason, "Esc") {
		t.Fatalf("prompt 2 (Esc) = (%+v, %v), want DenyOnce via Esc", rep2, err)
	}
	if ui.QueuedDraft() != savedDraft {
		t.Fatalf("queued draft altered after Esc: got %q", ui.QueuedDraft())
	}

	// 3. Ctrl+C denies and returns ErrInterrupted.
	act3 := act
	act3.RequestID = "act_3"
	rep3, err := ui.PromptActionApproval(t.Context(), act3)
	if !errors.Is(err, ErrInterrupted) || rep3.Decision != approval.DenyOnce {
		t.Fatalf("prompt 3 (Ctrl+C) = (%+v, %v), want DenyOnce + ErrInterrupted", rep3, err)
	}
	if ui.QueuedDraft() != savedDraft {
		t.Fatalf("queued draft altered after Ctrl+C: got %q", ui.QueuedDraft())
	}

	// 4. Explicit "YES" allows once.
	act4 := act
	act4.RequestID = "act_4"
	rep4, err := ui.PromptActionApproval(t.Context(), act4)
	if err != nil || rep4.Decision != approval.AllowOnce {
		t.Fatalf("prompt 4 (YES) = (%+v, %v), want AllowOnce, nil", rep4, err)
	}
	if ui.QueuedDraft() != savedDraft {
		t.Fatalf("queued draft altered after AllowOnce: got %q", ui.QueuedDraft())
	}

	// 5. Next top-level readSubmission restores queued draft with cursor at index 8!
	code, _, err := ui.readSubmission(t.Context(), 0)
	if err != nil {
		t.Fatalf("readSubmission err: %v", err)
	}
	wantEdited := "const 保留插入变量 = 123"
	if code != wantEdited {
		t.Fatalf("restored draft edited = %q, want %q", code, wantEdited)
	}
	if len(pilot.Text) != 0 {
		t.Fatalf("unconsumed keys: %q", pilot.Text)
	}
	// None of the confirmation inputs may enter JS or AI history.
	if !slices.Equal(ed.History(), []string{wantEdited}) || ed.aiHistory.Len() != 0 {
		t.Fatalf("confirmation leaked into history: js=%q ai=%d", ed.History(), ed.aiHistory.Len())
	}

	// Verify rendered confirmation card details and zero ANSI under NO_COLOR.
	outStr := stdout.String()
	if strings.ContainsRune(outStr, '\x1b') {
		t.Fatalf("NO_COLOR approval prompt emitted ANSI:\n%q", outStr)
	}
	for _, want := range []string{
		"[confirm action] exec.run -> npm",
		"detail: cmd=npm args=2 cwd=/repo",
		"secret_env: [DEPLOY_KEY, NPM_TOKEN] (names only)",
		"scope: out-of-workspace",
		"boundary: subprocess runs with host-user privileges",
		"pasted input ignored for confirmation",
		"explicit confirmation required",
	} {
		if !strings.Contains(outStr, want) {
			t.Errorf("approval output missing %q:\n%s", want, outStr)
		}
	}
}

func TestPromptActionApproval_SplitBracketedPasteDoesNotEscapeOrLeak(t *testing.T) {
	act := approval.Action{
		RequestID: "act_split_paste",
		Kind:      approval.ActionFSWrite,
		Mutating:  true,
		Target:    "notes.txt",
	}

	t.Run("auto_pilot_single_char_split_paste_and_standalone_esc", func(t *testing.T) {
		// Adapter delivers "\x1b[200~y\r\x1b[201~" split into single-char keys
		// during confirmation, followed by Enter (submitting the pasted text ->
		// ignored), explicit "n" + Enter (denies), standalone Esc on a second
		// confirmation prompt (denies via Esc), and a clean top-level submission.
		pilot := &auto.Pilot{Text: []string{
			keys.Escape, "[", "2", "0", "0", "~", "y", keys.Enter, keys.Escape, "[", "2", "0", "1", "~",
			keys.Enter,      // submit pasted line -> ignored (literal=true)
			"n", keys.Enter, // explicit deny on prompt 1
			keys.Escape,                // standalone Esc -> denies prompt 2
			"const ok = 1", keys.Enter, // top-level prompt sees zero leaked paste bytes
		}}
		var termOut, stdout, stderr bytes.Buffer
		ed := NewReadlineEditor(ReadlineConfig{Writer: &termOut, Tty: pilot, Color: false})
		defer ed.Close()

		ui := New(Config{
			Editor:    ed,
			HasModel:  true,
			Stdout:    &stdout,
			Stderr:    &stderr,
			LookupEnv: func(k string) (string, bool) { return "1", k == "NO_COLOR" },
		})
		defer ui.Close()

		rep1, err := ui.PromptActionApproval(t.Context(), act)
		if err != nil || rep1.Decision != approval.DenyOnce || rep1.Reason != "denied by user" {
			t.Fatalf("prompt 1 = (%+v, %v), want DenyOnce ('denied by user', not Esc abort)", rep1, err)
		}
		if !strings.Contains(stdout.String(), "pasted input ignored for confirmation") {
			t.Fatalf("expected pasted-input notice in stdout:\n%s", stdout.String())
		}

		act2 := act
		act2.RequestID = "act_split_paste_2"
		rep2, err := ui.PromptActionApproval(t.Context(), act2)
		if err != nil || rep2.Decision != approval.DenyOnce || !strings.Contains(rep2.Reason, "Esc") {
			t.Fatalf("prompt 2 (standalone Esc) = (%+v, %v), want DenyOnce via Esc", rep2, err)
		}

		gotCode, _, err := ui.readSubmission(t.Context(), 0)
		if err != nil {
			t.Fatalf("readSubmission err: %v", err)
		}
		if gotCode != "const ok = 1" {
			t.Fatalf("subsequent prompt leaked paste payload: got %q, want %q", gotCode, "const ok = 1")
		}
		if len(pilot.Text) != 0 {
			t.Fatalf("unconsumed keys remaining: %q", pilot.Text)
		}
	})

	t.Run("custom_async_tty_split_paste_and_standalone_esc_race_free", func(t *testing.T) {
		ch := make(chan string, 32)
		for _, k := range []string{
			keys.Escape, "[", "2", "0", "0", "~", "y", keys.Enter, keys.Escape, "[", "2", "0", "1", "~",
			keys.Enter,
			"n", keys.Enter,
			keys.Escape, // standalone Esc followed by pause > escPeekTimeout
		} {
			ch <- k
		}
		tty := &chanTestTty{ch: ch}
		var termOut, stdout, stderr bytes.Buffer
		ed := NewReadlineEditor(ReadlineConfig{Writer: &termOut, Tty: tty, Color: false})
		defer func() {
			close(ch)
			_ = ed.Close()
		}()

		ui := New(Config{
			Editor:    ed,
			HasModel:  true,
			Stdout:    &stdout,
			Stderr:    &stderr,
			LookupEnv: func(k string) (string, bool) { return "1", k == "NO_COLOR" },
		})
		defer ui.Close()

		rep1, err := ui.PromptActionApproval(t.Context(), act)
		if err != nil || rep1.Decision != approval.DenyOnce || rep1.Reason != "denied by user" {
			t.Fatalf("async tty prompt 1 = (%+v, %v), want DenyOnce ('denied by user')", rep1, err)
		}

		act2 := act
		act2.RequestID = "act_async_esc"
		rep2, err := ui.PromptActionApproval(t.Context(), act2)
		if err != nil || rep2.Decision != approval.DenyOnce || !strings.Contains(rep2.Reason, "Esc") {
			t.Fatalf("async tty prompt 2 (standalone Esc) = (%+v, %v), want DenyOnce via Esc", rep2, err)
		}

		// After timed-out standalone Esc, the next key sent on the channel must
		// still be delivered cleanly to the next prompt without being stolen.
		ch <- "42"
		ch <- keys.Enter
		gotCode, _, err := ui.readSubmission(t.Context(), 0)
		if err != nil {
			t.Fatalf("async tty readSubmission err: %v", err)
		}
		if gotCode != "42" {
			t.Fatalf("async tty readSubmission = %q, want %q", gotCode, "42")
		}
	})
}

type chanTestTty struct {
	ch   <-chan string
	open bool
}

func (c *chanTestTty) Open(func(int, int)) error { c.open = true; return nil }
func (c *chanTestTty) IsOpen() bool              { return c.open }
func (c *chanTestTty) Size() (int, int, error)   { return 80, 24, nil }
func (c *chanTestTty) Close() error              { c.open = false; return nil }
func (c *chanTestTty) GetKey() (string, error) {
	k, ok := <-c.ch
	if !ok {
		return "", io.EOF
	}
	return k, nil
}

func TestPromptActionApprovalEOFFailsClosed(t *testing.T) {
	ed := NewReaderEditor(strings.NewReader("\n是\n"), io.Discard, false, nil)
	defer ed.Close()
	var out, errBuf bytes.Buffer
	ui := New(Config{
		Editor:    ed,
		Stdout:    &out,
		Stderr:    &errBuf,
		PlainMode: true,
	})
	defer ui.Close()

	rep, err := ui.PromptActionApproval(t.Context(), approval.Action{
		RequestID: "act_eof",
		Kind:      approval.ActionFSWrite,
		Target:    "secret.txt",
	})
	if err != nil || rep.Decision != approval.DenyOnce {
		t.Fatalf("EOF approval = (%+v, %v), want DenyOnce, nil", rep, err)
	}
}

func TestProtectedSecretInputFailClosedAndIsolated(t *testing.T) {
	const secretVal = "doro-super-secret-token-778899"

	// 1. Non-TTY pipe with no SecretReader MUST fail closed with ErrSecretInputUnavailable
	//    and NEVER read or echo plaintext!
	var out1, err1 bytes.Buffer
	uiPipe := New(Config{
		Stdin:  strings.NewReader(secretVal + "\n"),
		Stdout: &out1,
		Stderr: &err1,
	})
	defer uiPipe.Close()

	if uiPipe.SupportsProtectedSecretInput() {
		t.Fatal("non-TTY pipe without SecretReader should report SupportsProtectedSecretInput() == false")
	}
	got, err := uiPipe.PromptSecret(t.Context(), "doro", 1, "Enter deploy key")
	if !errors.Is(err, secrets.ErrSecretInputUnavailable) || got != "" {
		t.Fatalf("PromptSecret on non-TTY = (%q, %v), want ErrSecretInputUnavailable", got, err)
	}
	if strings.Contains(out1.String()+err1.String(), secretVal) {
		t.Fatalf("non-TTY secret leaked to output!")
	}
	// Legacy PromptAnswer(..., secret=true) with default owned non-TTY editor also fails closed!
	gotAns, _, ansErr := uiPipe.PromptAnswer(t.Context(), "doro", 1, "Enter deploy key", true)
	if !errors.Is(ansErr, secrets.ErrSecretInputUnavailable) || gotAns != "" {
		t.Fatalf("PromptAnswer(secret=true) on owned non-TTY = (%q, %v), want ErrSecretInputUnavailable", gotAns, ansErr)
	}

	// 2. Protected SecretReader succeeds and isolates secret from history, scrollback, and TranscriptSummary!
	var out2, err2 bytes.Buffer
	ed := NewReadlineEditor(ReadlineConfig{Writer: &out2, Tty: &auto.Pilot{}})
	defer ed.Close()

	uiProtected := New(Config{
		Editor:    ed,
		HasModel:  true,
		Stdout:    &out2,
		Stderr:    &err2,
		LookupEnv: func(k string) (string, bool) { return "1", k == "NO_COLOR" },
		SecretReader: func(_ context.Context, prompt string) (string, error) {
			if !strings.Contains(prompt, "user") {
				t.Errorf("unexpected secret prompt: %q", prompt)
			}
			return secretVal, nil
		},
	})
	defer uiProtected.Close()

	if !uiProtected.SupportsProtectedSecretInput() {
		t.Fatal("expected SupportsProtectedSecretInput() == true when SecretReader is set")
	}
	gotSec, err := uiProtected.PromptSecret(t.Context(), "doro", 1, "Enter deploy key")
	if err != nil || gotSec != secretVal {
		t.Fatalf("PromptSecret = (%q, %v), want %q", gotSec, err, secretVal)
	}
	if strings.Contains(out2.String(), secretVal) || strings.Contains(err2.String(), secretVal) {
		t.Fatalf("secret leaked into scrollback/stderr!")
	}
	if !strings.Contains(out2.String(), "Enter deploy key (secret input — echo disabled)") {
		t.Fatalf("missing echo-disabled announcement in scrollback: %q", out2.String())
	}
	if len(ed.History()) != 0 || ed.aiHistory.Len() != 0 {
		t.Fatalf("secret entered readline history: js=%q ai=%d", ed.History(), ed.aiHistory.Len())
	}
	sum := uiProtected.consumer.Summary()
	for _, s := range append(append([]string(nil), sum.Inputs...), sum.Notices...) {
		if strings.Contains(s, secretVal) {
			t.Fatalf("secret leaked into TranscriptSummary: %+v", sum)
		}
	}
}

func TestReceiptsAndDiffsRenderWhenToolResultIsNil(t *testing.T) {
	ev := console.WindowEvent{
		Type: console.EventToolCallResult,
		Receipts: &receipts.TurnSummary{
			Total:     1,
			Completed: 1,
			Items:     []receipts.Receipt{{Kind: receipts.KindFSEdit, Status: receipts.StatusCompleted, Target: "app.go"}},
		},
		FileDiffs: []filediff.FileDiff{{Path: "app.go", ChangeType: "modified", Additions: 2, Deletions: 1}},
	}

	var tuiBuf bytes.Buffer
	tc := NewTUIConsumer(console.NewRenderer(&tuiBuf, console.RenderConfig{Color: false}))
	if err := tc.Consume(ev); err != nil {
		t.Fatalf("TUIConsumer.Consume: %v", err)
	}
	if !strings.Contains(tuiBuf.String(), "receipts: 1 edit · 0 denied") {
		t.Fatalf("TUIConsumer output missing receipt summary:\n%s", tuiBuf.String())
	}
	if !strings.Contains(tuiBuf.String(), "M app.go (+2/-1)") {
		t.Fatalf("TUIConsumer output missing diff summary:\n%s", tuiBuf.String())
	}

	var plainOut, plainErr bytes.Buffer
	pc := NewPlainConsumer(&plainOut, &plainErr, console.RenderConfig{Color: false})
	if err := pc.Consume(ev); err != nil {
		t.Fatalf("PlainConsumer.Consume: %v", err)
	}
	combined := plainOut.String() + plainErr.String()
	if !strings.Contains(combined, "receipts: 1 edit · 0 denied") {
		t.Fatalf("PlainConsumer output missing receipt summary:\n%s", combined)
	}
	if !strings.Contains(combined, "M app.go (+2/-1)") {
		t.Fatalf("PlainConsumer output missing diff summary:\n%s", combined)
	}
}
