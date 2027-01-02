package cli

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/mode"
)

func TestDrainInterrupts_ClosedAndNilChannels(t *testing.T) {
	t.Run("nil channel", func(t *testing.T) {
		drainInterrupts(nil)
	})

	t.Run("closed empty channel returns promptly", func(t *testing.T) {
		ch := make(chan struct{})
		close(ch)

		done := make(chan struct{})
		go func() {
			drainInterrupts(ch)
			close(done)
		}()

		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("drainInterrupts hung on closed empty channel")
		}
	})

	t.Run("closed buffered channel drains queued values and returns promptly", func(t *testing.T) {
		ch := make(chan struct{}, 2)
		ch <- struct{}{}
		ch <- struct{}{}
		close(ch)

		done := make(chan struct{})
		go func() {
			drainInterrupts(ch)
			close(done)
		}()

		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("drainInterrupts hung on closed buffered channel")
		}
	})
}

func TestREPL_ClosedInterruptChannelDoesNotSpinOrSpamStderr(t *testing.T) {
	interruptCh := make(chan struct{}, 1)
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	stdout := &syncBuffer{}
	stderr := &syncBuffer{}

	app := NewApp("v0.1.0-test", pr, stdout, stderr)
	app.Getenv = emptyEnv
	app.REPLInterrupt = interruptCh
	app.REPLPrompt = true

	exitCh := make(chan int, 1)
	go func() {
		exitCh <- app.Run([]string{"repl", "--json"})
	}()

	waitStderr := func(substr string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if strings.Contains(stderr.String(), substr) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %q in stderr; got %q", substr, stderr.String())
	}

	// Wait until the REPL is idle at the prompt, then close the interrupt channel.
	waitStderr("user › ")
	close(interruptCh)
	time.Sleep(40 * time.Millisecond)

	if _, err := io.WriteString(pw, "21 + 21\n.exit\n"); err != nil {
		t.Fatalf("write repl input: %v", err)
	}
	_ = pw.Close()

	select {
	case code := <-exitCh:
		if code != ExitOK {
			t.Fatalf("repl exit = %d, want %d (stderr=%q)", code, ExitOK, stderr.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("REPL hung after closing REPLInterrupt; stdout=%q stderr=%q", stdout.String(), stderr.String())
	}

	var res mode.Result
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout.String())), &res); err != nil {
		t.Fatalf("decode JSON result %q: %v", stdout.String(), err)
	}
	if res.Status != mode.StatusCompleted {
		t.Fatalf("result status = %q, want %q (stdout=%q)", res.Status, mode.StatusCompleted, stdout.String())
	}
	if got, ok := res.Value.(float64); !ok || got != 42 {
		t.Fatalf("result value = %#v, want 42", res.Value)
	}
	if errStr := stderr.String(); strings.Contains(errStr, "repl: ^C") {
		t.Fatalf("unexpected ^C spam on stderr after closing REPLInterrupt:\n%s", errStr)
	}
}

func TestREPL_InterruptChannelClosedAfterSoftInterruptDoesNotHardDestroy(t *testing.T) {
	entered := make(chan struct{})
	interruptCh := make(chan struct{}, 2)

	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	stdout := &syncBuffer{}
	stderr := &syncBuffer{}

	app := NewApp("v0.1.0-test", pr, stdout, stderr)
	app.Getenv = emptyEnv
	app.REPLInterrupt = interruptCh
	app.ExtraNativeModules = []mode.NativeModule{{
		Name: "probe",
		Exports: map[string]any{
			"entered": mode.NewSyncFunc("probe.entered", func(context.Context, []any) (any, error) {
				select {
				case <-entered:
				default:
					close(entered)
				}
				return nil, nil
			}),
		},
	}}

	exitCh := make(chan int, 1)
	go func() {
		exitCh <- app.Run([]string{"repl", "--json"})
	}()

	writeLine := func(line string) {
		t.Helper()
		if _, err := io.WriteString(pw, line+"\n"); err != nil {
			t.Fatalf("write repl line %q: %v", line, err)
		}
	}

	writeLine(`const keep = "preserved"`)
	writeLine(`require("probe").entered(); while (true) {}`)

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("REPL never entered infinite loop")
	}

	// Send one real interrupt, then immediately close the channel while unwinding.
	interruptCh <- struct{}{}
	close(interruptCh)

	writeLine(`keep`)
	writeLine(`.exit`)
	_ = pw.Close()

	select {
	case code := <-exitCh:
		if code != ExitOK {
			t.Fatalf("repl exit = %d, want %d (stderr=%q)", code, ExitOK, stderr.String())
		}
	case <-time.After(4 * time.Second):
		t.Fatalf("REPL hung after soft interrupt + close; stdout=%q stderr=%q", stdout.String(), stderr.String())
	}

	errStr := stderr.String()
	if !strings.Contains(errStr, "window and variables preserved") {
		t.Fatalf("expected soft-interrupt notice on stderr, got:\n%s", errStr)
	}
	if strings.Contains(errStr, "window destroyed") {
		t.Fatalf("closing interruptCh after soft interrupt must not hard-destroy window; stderr:\n%s", errStr)
	}
	if strings.Contains(errStr, "repl: ^C") {
		t.Fatalf("unexpected ^C spam on stderr:\n%s", errStr)
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) == 0 || lines[0] == "" {
		t.Fatalf("expected JSON result lines on stdout, got %q", stdout.String())
	}
	var lastRes mode.Result
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &lastRes); err != nil {
		t.Fatalf("decode last JSON result %q: %v", lines[len(lines)-1], err)
	}
	if lastRes.Status != mode.StatusCompleted {
		t.Fatalf("last result status = %q, want %q (stdout=%q)", lastRes.Status, mode.StatusCompleted, stdout.String())
	}
	if got, ok := lastRes.Value.(string); !ok || got != "preserved" {
		t.Fatalf("last result value = %#v, want %q", lastRes.Value, "preserved")
	}
}

func TestAgent_ClosedInterruptChannelDoesNotCancelOrSpin(t *testing.T) {
	interruptCh := make(chan struct{})
	close(interruptCh)

	stdout := &syncBuffer{}
	stderr := &syncBuffer{}
	app := NewApp("v0.1.0-test", strings.NewReader(""), stdout, stderr)
	app.Getenv = emptyEnv
	app.AgentInterrupt = interruptCh
	app.LLMClient = llm.NewMockClient(
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			if ctx.Err() != nil {
				t.Errorf("turn context unexpectedly canceled: %v", ctx.Err())
			}
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "ALL_GOOD\n"})
			return llm.Response{Model: "m1", Content: "ALL_GOOD\n", StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	exitCh := make(chan int, 1)
	go func() {
		exitCh <- app.Run([]string{"--trust-mode", "-p", "hello"})
	}()

	select {
	case code := <-exitCh:
		if code != ExitOK {
			t.Fatalf("agent exit = %d, want %d (stderr=%q)", code, ExitOK, stderr.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("agent hung with closed AgentInterrupt; stdout=%q stderr=%q", stdout.String(), stderr.String())
	}

	if got := strings.TrimSpace(stdout.String()); got != "ALL_GOOD" {
		t.Fatalf("stdout = %q, want %q", got, "ALL_GOOD")
	}
}

func TestRunAgentTurnWithInterrupt_ClosedAfterSoftInterruptDoesNotHardInterrupt(t *testing.T) {
	sess, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer func() { _ = sess.Close() }()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		started := make(chan struct{})
		canceled := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseTurn := func() {
			releaseOnce.Do(func() { close(release) })
		}
		defer releaseTurn()

		client := llm.NewMockClient(
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				close(started)
				<-ctx.Done()
				close(canceled)
				// Stay in unwinding until released so a closed interruptCh hits the inner select.
				<-release
				return llm.Response{}, ctx.Err()
			},
		)

		loop, err := agent.NewLoop(agent.Config{
			Client: client,
			Runner: agent.NewSessionRunner(sess),
		})
		if err != nil {
			t.Fatalf("agent.NewLoop: %v", err)
		}

		interruptCh := make(chan struct{}, 1)
		var hardInterrupts atomic.Int32

		doneCh := make(chan error, 1)
		go func() {
			_, runErr := runAgentTurnWithInterrupt(
				ctx,
				interruptCh,
				loop,
				agent.TurnInput{UserMessage: "slow turn"},
				func(agent.Event) error { return nil },
				func() { hardInterrupts.Add(1) },
			)
			doneCh <- runErr
		}()

		// Wait until the mock LLM turn has started and is blocked on ctx.Done().
		synctest.Wait()
		select {
		case <-started:
		default:
			t.Fatal("mock LLM turn never started")
		}

		// Send one real soft interrupt and wait until turnCtx is canceled and
		// runAgentTurnWithInterrupt is blocked in its inner select.
		interruptCh <- struct{}{}
		synctest.Wait()
		select {
		case <-canceled:
		default:
			t.Fatal("turn context was not canceled on first interrupt")
		}

		// Close interruptCh and wait until runAgentTurnWithInterrupt processes the
		// closure, disables the closed channel, and blocks again on doneCh/rootCtx.
		close(interruptCh)
		synctest.Wait()

		if got := hardInterrupts.Load(); got != 0 {
			t.Fatalf("onHardInterrupt called %d times on channel close, want 0", got)
		}

		releaseTurn()
		synctest.Wait()

		select {
		case runErr := <-doneCh:
			if runErr != nil {
				t.Fatalf("runAgentTurnWithInterrupt returned unexpected error: %v", runErr)
			}
		default:
			t.Fatal("runAgentTurnWithInterrupt did not finish after releasing unwinding turn")
		}

		if got := hardInterrupts.Load(); got != 0 {
			t.Fatalf("onHardInterrupt called %d times total, want 0", got)
		}
	})
}
