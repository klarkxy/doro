package tui

import (
	"bytes"
	"context"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/subagent"
)

type blockingReadEditor struct {
	unblock chan struct{}
	calls   atomic.Int32
}

func (e *blockingReadEditor) ReadLine(_ context.Context, _ string) (string, error) {
	if e.calls.Add(1) == 1 {
		// Deliberately ignores ctx to simulate a blocking terminal read.
		<-e.unblock
		return "", io.EOF
	}
	return "y", nil
}
func (e *blockingReadEditor) AddHistory(string) {}
func (e *blockingReadEditor) Close() error      { return nil }

// TestFix463PromptTaskApprovalUnblocksAndReleasesLockOnRevoke verifies Finding #11:
// When a pending cross-task approval is revoked/canceled while ReadLine is blocked,
// PromptTaskApproval MUST unblock immediately and release the approval lock so
// subsequent approvals are never deadlocked.
func TestFix463PromptTaskApprovalUnblocksAndReleasesLockOnRevoke(t *testing.T) {
	ed := &blockingReadEditor{unblock: make(chan struct{})}
	t.Cleanup(func() { close(ed.unblock) })

	var out bytes.Buffer
	ui := New(Config{
		Stdout: &out,
		Stderr: &out,
		Editor: ed,
	})

	ctx1, cancel1 := context.WithCancel(t.Context())
	done1 := make(chan error, 1)
	go func() {
		_, err := ui.PromptTaskApproval(ctx1, subagent.TaskApprovalRequest{
			RequestID: "subapr_sub-1_1",
			TaskID:    "sub-1",
			Action:    approval.Action{Kind: approval.ActionFSWrite, Target: "a.txt"},
		})
		done1 <- err
	}()

	time.Sleep(40 * time.Millisecond)
	cancel1()

	select {
	case err := <-done1:
		if err == nil {
			t.Fatal("expected canceled error from first PromptTaskApproval")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("PromptTaskApproval deadlocked when revoked during blocking ReadLine")
	}

	// Second approval MUST acquire the prompt lock immediately and succeed!
	rep2, err := ui.PromptTaskApproval(t.Context(), subagent.TaskApprovalRequest{
		RequestID: "subapr_sub-2_2",
		TaskID:    "sub-2",
		Action:    approval.Action{Kind: approval.ActionFSWrite, Target: "b.txt"},
	})
	if err != nil || rep2.Decision != approval.AllowOnce {
		t.Fatalf("expected 2nd PromptTaskApproval to succeed without deadlock, got rep=%+v err=%v", rep2, err)
	}
}

type ctrlCTakeoverBackend struct {
	requestTakeoverCalled atomic.Int32
	takeoverStatusCalled  atomic.Int32
	submitEntered         chan struct{}
}

func (b *ctrlCTakeoverBackend) Submit(ctx context.Context, _ console.SubmitRequest, _ func(console.WindowEvent) error) (console.SubmitOutcome, error) {
	select {
	case <-b.submitEntered:
	default:
		close(b.submitEntered)
	}
	<-ctx.Done()
	return console.SubmitOutcome{}, ctx.Err()
}
func (b *ctrlCTakeoverBackend) HardInterrupt() error { return nil }
func (b *ctrlCTakeoverBackend) RequestTakeover() (bool, int) {
	b.requestTakeoverCalled.Add(1)
	return true, 2
}
func (b *ctrlCTakeoverBackend) TakeoverStatus(_ context.Context) (bool, bool, bool, bool, int, []string, []string) {
	b.takeoverStatusCalled.Add(1)
	return true, true, false, true, 0, nil, []string{"file modified: a.txt"}
}

type scriptLinesEditor struct {
	lines []string
	idx   int
}

func (e *scriptLinesEditor) ReadLine(_ context.Context, _ string) (string, error) {
	if e.idx >= len(e.lines) {
		return "", io.EOF
	}
	line := e.lines[e.idx]
	e.idx++
	return line, nil
}
func (e *scriptLinesEditor) AddHistory(string) {}
func (e *scriptLinesEditor) Close() error      { return nil }

// TestFix463CtrlCProductionPathTriggersTakeover verifies Finding #12:
// Pressing Ctrl+C during an active turn in TUI.Run() invokes RequestTakeover +
// TakeoverStatus and reports revoked approvals & occurred side effects.
func TestFix463CtrlCProductionPathTriggersTakeover(t *testing.T) {
	backend := &ctrlCTakeoverBackend{submitEntered: make(chan struct{})}
	intCh := make(chan struct{}, 1)
	var out bytes.Buffer

	ui := New(Config{
		Backend:        backend,
		Editor:         &scriptLinesEditor{lines: []string{"await sleep(5000)"}},
		Stdout:         &out,
		Stderr:         &out,
		InterruptCh:    intCh,
		InterruptGrace: -1,
	})

	runDone := make(chan error, 1)
	go func() {
		runDone <- ui.Run(t.Context())
	}()

	select {
	case <-backend.submitEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Submit to start")
	}

	intCh <- struct{}{}

	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("TUI.Run returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for TUI.Run to exit")
	}

	if backend.requestTakeoverCalled.Load() < 1 {
		t.Fatal("expected Ctrl+C in TUI.Run() to invoke RequestTakeover()")
	}
	if backend.takeoverStatusCalled.Load() < 1 {
		t.Fatal("expected Ctrl+C in TUI.Run() to invoke TakeoverStatus()")
	}
	rendered := out.String()
	if !strings.Contains(rendered, "已撤销 2 项待审批") || !strings.Contains(rendered, "file modified: a.txt") {
		t.Fatalf("expected Ctrl+C notice to surface revoked approvals and side effects, got:\n%s", rendered)
	}
}
