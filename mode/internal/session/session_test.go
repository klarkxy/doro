package session_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode/internal/modules"
	"github.com/klarkxy/doro/mode/internal/session"
)

func TestSession_OfflineReadmeTwoTurnExample(t *testing.T) {
	sess, err := session.New(session.Options{})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	ctx := context.Background()
	inputs := map[string]any{
		"rows": []map[string]any{
			{"name": "parser", "ok": false},
			{"name": "queue", "ok": true},
		},
	}

	r1, err := sess.Submit(ctx, session.Request{
		Code:   "const failures = inputs.rows.filter(row => !row.ok)\nfailures.length",
		Inputs: inputs,
	})
	if err != nil {
		t.Fatalf("turn 1 error: %v", err)
	}
	if r1.Status != session.StatusCompleted || !r1.HasResult || r1.Value != int64(1) {
		t.Fatalf("turn 1 unexpected result: %+v", r1)
	}

	r2, err := sess.Submit(ctx, session.Request{
		Code: "failures.map(row => row.name)",
	})
	if err != nil {
		t.Fatalf("turn 2 error: %v", err)
	}
	if r2.Status != session.StatusCompleted || !r2.HasResult || !reflect.DeepEqual(r2.Value, []any{"parser"}) {
		t.Fatalf("turn 2 unexpected result: %+v", r2)
	}
}

func TestSession_DistinguishableErrorsAndLifecycle(t *testing.T) {
	sess, err := session.New(session.Options{})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	ctx := context.Background()

	// 1. Syntax error -> StatusSyntaxError / ErrSyntax, session remains healthy.
	resSyn, err := sess.Submit(ctx, session.Request{Code: "const x = 1\nconst y = ;"})
	if !errors.Is(err, session.ErrSyntax) {
		t.Fatalf("expected ErrSyntax, got %v", err)
	}
	if resSyn.Status != session.StatusSyntaxError || resSyn.SessionClosed {
		t.Fatalf("syntax result mismatch: %+v", resSyn)
	}
	var se *session.Error
	if !errors.As(err, &se) || se.Line != 2 || se.Column != 11 {
		t.Fatalf("syntax error location mismatch: %+v", se)
	}

	// 2. Runtime error -> StatusRuntimeError / ErrRuntime, session remains healthy.
	resRun, err := sess.Submit(ctx, session.Request{Code: "const a = 1\nmissingVar.boom"})
	if !errors.Is(err, session.ErrRuntime) {
		t.Fatalf("expected ErrRuntime, got %v", err)
	}
	if resRun.Status != session.StatusRuntimeError || resRun.SessionClosed {
		t.Fatalf("runtime result mismatch: %+v", resRun)
	}
	if !errors.As(err, &se) || se.Line != 2 {
		t.Fatalf("runtime error location mismatch: %+v", se)
	}

	// Session still works after syntax + runtime errors.
	rAlive, err := sess.Submit(ctx, session.Request{Code: "const keep = 99\nkeep + 1"})
	if err != nil || rAlive.Value != int64(100) {
		t.Fatalf("session broken after syntax/runtime errors: res=%+v err=%v", rAlive, err)
	}

	// 3. Timeout -> soft interrupt (StatusTimeout / ErrTimeout / ErrInterrupted), session and variables survive!
	resTO, err := sess.Submit(ctx, session.Request{
		Code:    "while (true) {}",
		Timeout: 60 * time.Millisecond,
	})
	if !errors.Is(err, session.ErrTimeout) || !errors.Is(err, session.ErrInterrupted) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected ErrTimeout + ErrInterrupted wrapping DeadlineExceeded, got %v", err)
	}
	if resTO.Status != session.StatusTimeout || resTO.SessionClosed || !resTO.StatePartial || sess.Closed() {
		t.Fatalf("soft timeout should preserve session: res=%+v closed=%v", resTO, sess.Closed())
	}

	// Variable `keep` survived soft timeout!
	rKept, err := sess.Submit(ctx, session.Request{Code: "keep"})
	if err != nil || rKept.Value != int64(99) {
		t.Fatalf("expected keep=99 after soft timeout, got res=%+v err=%v", rKept, err)
	}

	// 4. Explicit Close() marks session closed; subsequent submit -> StatusClosed / ErrClosed.
	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	resClosed, err := sess.Submit(ctx, session.Request{Code: "keep"})
	if !errors.Is(err, session.ErrClosed) {
		t.Fatalf("expected ErrClosed after Close, got %v", err)
	}
	if resClosed.Status != session.StatusClosed || !resClosed.SessionClosed {
		t.Fatalf("closed result mismatch: %+v", resClosed)
	}

	// 5. Repeated Close() (sequential and concurrent) is safe and idempotent.
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if cerr := sess.Close(); cerr != nil {
				t.Errorf("repeated Close() returned error: %v", cerr)
			}
		}()
	}
	wg.Wait()
}

func TestSession_ContextCancelSoftInterruptsAndPreservesSession(t *testing.T) {
	entered := make(chan struct{})
	var enteredOnce sync.Once
	reg := modules.NewStaticRegistry(nil)
	_ = reg.RegisterNative("syncprobe", map[string]any{
		"entered": session.NewSyncFunc("syncprobe.entered", func(context.Context, []any) (any, error) {
			enteredOnce.Do(func() { close(entered) })
			return nil, nil
		}),
	})

	sess, err := session.New(session.Options{Modules: reg})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	if _, err := sess.Submit(context.Background(), session.Request{Code: `const keep = "alive"`}); err != nil {
		t.Fatalf("seed submit: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-entered
		cancel()
	}()

	res, err := sess.Submit(ctx, session.Request{
		Code: `require("syncprobe").entered(); await new Promise(() => {})`,
	})
	if !errors.Is(err, session.ErrInterrupted) || !errors.Is(err, session.ErrCanceled) || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected ErrInterrupted + ErrCanceled wrapping context.Canceled, got %v", err)
	}
	if res.Status != session.StatusInterrupted || res.SessionClosed || !res.StatePartial || sess.Closed() {
		t.Fatalf("soft cancel should preserve session: res=%+v closed=%v", res, sess.Closed())
	}

	check, err := sess.Submit(context.Background(), session.Request{Code: `keep`})
	if err != nil || check.Value != "alive" {
		t.Fatalf("session variable lost after soft cancel: res=%+v err=%v", check, err)
	}
}

func TestSession_BusyRejectsConcurrentSubmit(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	reg := modules.NewStaticRegistry(nil)
	_ = reg.RegisterNative("syncprobe", map[string]any{
		"wait": session.NewFunc("syncprobe.wait", func(ctx context.Context, _ []any) (any, error) {
			select {
			case <-started:
			default:
				close(started)
			}
			select {
			case <-release:
				return "first-ok", nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}),
	})

	sess, err := session.New(session.Options{Modules: reg})
	if err != nil {
		t.Fatalf("session.New with modules: %v", err)
	}
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
		_ = sess.Close()
	}()

	firstDone := make(chan session.Result, 1)
	firstErr := make(chan error, 1)
	go func() {
		res, sErr := sess.Submit(context.Background(), session.Request{
			Code: `await require("syncprobe").wait();`,
		})
		firstDone <- res
		firstErr <- sErr
	}()

	waitCh(t, started, "first turn entry")

	// Concurrent submit while first turn is running must fail immediately with ErrBusy.
	resBusy, err := sess.Submit(context.Background(), session.Request{Code: "1 + 1"})
	if !errors.Is(err, session.ErrBusy) {
		t.Fatalf("expected ErrBusy for concurrent submit, got %v", err)
	}
	if resBusy.Status != session.StatusBusy || resBusy.SessionClosed {
		t.Fatalf("busy result mismatch: %+v", resBusy)
	}

	close(release)

	// First turn still completes normally.
	if sErr := <-firstErr; sErr != nil {
		t.Fatalf("first turn failed: %v", sErr)
	}
	r1 := <-firstDone
	if r1.Status != session.StatusCompleted {
		t.Fatalf("first turn status = %v, want completed", r1.Status)
	}
}

func TestSession_CloseDuringRunningSubmit(t *testing.T) {
	sess, err := session.New(session.Options{})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, sErr := sess.Submit(context.Background(), session.Request{
			Code: "await new Promise(() => {})",
		})
		done <- sErr
	}()

	time.Sleep(30 * time.Millisecond)
	if err := sess.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}

	select {
	case sErr := <-done:
		if !errors.Is(sErr, session.ErrClosed) {
			t.Fatalf("expected ErrClosed, got %v", sErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("Submit hung after Close()")
	}
}

func TestSession_LogsAndBackgroundLogs(t *testing.T) {
	sess, err := session.New(session.Options{})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	// Turn 1 emits a foreground log, schedules a background timer log + timer error, and leaves an unhandled rejection.
	r1, err := sess.Submit(context.Background(), session.Request{
		Code: `
			console.log("fg-hello");
			setTimeout(() => { console.log("bg-timer-log") }, 15);
			setTimeout(() => { throw new Error("bg-timer-err") }, 20);
			Promise.reject(new Error("bg-unhandled"));
			"ok1"
		`,
	})
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if len(r1.Logs) != 1 || r1.Logs[0].Message != "fg-hello" {
		t.Fatalf("turn 1 foreground logs = %+v", r1.Logs)
	}

	// Poll until all 3 background diagnostics arrive (resilient under heavy parallel CPU load).
	var sawTimerLog, sawTimerErr, sawRejection bool
	var allBg []session.LogEntry
	deadline := time.Now().Add(3 * time.Second)
	for (!sawTimerLog || !sawTimerErr || !sawRejection) && time.Now().Before(deadline) {
		rNext, err := sess.Submit(context.Background(), session.Request{Code: `"ok2"`})
		if err != nil {
			t.Fatalf("turn 2: %v", err)
		}
		for _, entry := range rNext.BackgroundLogs {
			allBg = append(allBg, entry)
			switch {
			case strings.Contains(entry.Message, "bg-timer-log"):
				sawTimerLog = true
			case strings.Contains(entry.Message, "bg-timer-err"):
				sawTimerErr = true
			case strings.Contains(entry.Message, "bg-unhandled"):
				sawRejection = true
			}
		}
		if !sawTimerLog || !sawTimerErr || !sawRejection {
			time.Sleep(15 * time.Millisecond)
		}
	}
	if !sawTimerLog || !sawTimerErr || !sawRejection {
		t.Fatalf("expected bg timer log, timer error, and unhandled rejection; got %+v", allBg)
	}
}

func TestSession_PriorTurnTimerDoesNotPolluteNextTurnLogs(t *testing.T) {
	sess, err := session.New(session.Options{})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	// Turn 1 schedules a timer that will fire while Turn 2 is awaiting.
	if _, err := sess.Submit(context.Background(), session.Request{
		Code: `setTimeout(() => { console.log("from-turn-1") }, 25); "t1"`,
	}); err != nil {
		t.Fatalf("turn 1: %v", err)
	}

	// Turn 2 awaits longer than Turn 1's timer and logs its own awaited timer message.
	r2, err := sess.Submit(context.Background(), session.Request{
		Code: `await new Promise(r => setTimeout(() => { console.log("from-turn-2"); r() }, 60)); "t2"`,
	})
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	for _, entry := range r2.Logs {
		if strings.Contains(entry.Message, "from-turn-1") {
			t.Fatalf("prior-turn timer polluted turn 2 Logs: %+v", r2.Logs)
		}
	}
	if len(r2.Logs) != 1 || r2.Logs[0].Message != "from-turn-2" {
		t.Fatalf("turn 2 Logs = %+v, want [from-turn-2]", r2.Logs)
	}

	// Turn 3 receives Turn 1's background timer log in BackgroundLogs.
	r3, err := sess.Submit(context.Background(), session.Request{Code: `"t3"`})
	if err != nil {
		t.Fatalf("turn 3: %v", err)
	}
	found := false
	for _, entry := range r3.BackgroundLogs {
		if entry.Message == "from-turn-1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected from-turn-1 in turn 3 BackgroundLogs, got %+v", r3.BackgroundLogs)
	}
}

func TestSession_TimeoutPreventsConcurrentSubmitOnDoomedSession(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	reg := modules.NewStaticRegistry(nil)
	_ = reg.RegisterNative("gate", map[string]any{
		"block": session.NewSyncFunc("gate.block", func(context.Context, []any) (any, error) {
			select {
			case <-started:
			default:
				close(started)
			}
			<-release
			return nil, nil
		}),
	})

	sess, err := session.New(session.Options{
		Modules:        reg,
		InterruptGrace: 40 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer func() {
		close(release)
		_ = sess.Close()
	}()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	var unexpectedErr error
	var errMu sync.Mutex

	// Start a stuck sync host call and trigger cancellation deterministically once entered.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	timeoutDone := make(chan error, 1)
	go func() {
		_, sErr := sess.Submit(ctx, session.Request{
			Code: `require("gate").block()`,
		})
		timeoutDone <- sErr
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatalf("gate.block was never entered")
	}

	// Concurrently hammer Submit across the hard-destroy transition; every call must see ErrBusy or ErrClosed, never succeed.
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					res, sErr := sess.Submit(context.Background(), session.Request{Code: "1 + 1"})
					if sErr == nil || (!errors.Is(sErr, session.ErrBusy) && !errors.Is(sErr, session.ErrClosed)) {
						errMu.Lock()
						if unexpectedErr == nil {
							unexpectedErr = errors.New("concurrent submit slipped into doomed session: status=" + string(res.Status))
						}
						errMu.Unlock()
						return
					}
				}
			}
		}()
	}

	cancel()
	sErr := <-timeoutDone
	close(stop)
	wg.Wait()

	if !errors.Is(sErr, session.ErrCanceled) {
		t.Fatalf("expected ErrCanceled, got %v", sErr)
	}
	if unexpectedErr != nil {
		t.Fatal(unexpectedErr)
	}
}

func TestSession_PerTurnInputsAliceBobAndConsoleSeparation(t *testing.T) {
	sess, err := session.New(session.Options{})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	ctx := context.Background()

	// Turn 1 passes Alice and schedules a delayed callback reading inputs.name; also emits a foreground log.
	r1, err := sess.Submit(ctx, session.Request{
		Code:   `console.log("turn1-fg:" + inputs.name); setTimeout(() => { console.log("delayed:" + inputs.name) }, 35); "r1-val"`,
		Inputs: map[string]any{"name": "Alice"},
	})
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if r1.Status != session.StatusCompleted || !r1.HasResult || r1.Value != "r1-val" {
		t.Fatalf("turn 1 result mismatch: %+v", r1)
	}
	if len(r1.Logs) != 1 || r1.Logs[0].Message != "turn1-fg:Alice" {
		t.Fatalf("turn 1 logs mismatch: %+v", r1.Logs)
	}

	// Turn 2 immediately passes Bob and logs inputs.name.
	r2, err := sess.Submit(ctx, session.Request{
		Code:   `console.log("turn2-fg:" + inputs.name);`,
		Inputs: map[string]any{"name": "Bob"},
	})
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	// Trailing console.log() returns undefined (HasResult: true, IsUndefined: true), while logs stay separated.
	if len(r2.Logs) != 1 || r2.Logs[0].Message != "turn2-fg:Bob" {
		t.Fatalf("turn 2 logs mismatch: %+v", r2.Logs)
	}

	// Wait for Turn 1's delayed callback to fire while idle, then read BackgroundLogs on Turn 3.
	sawAlice := false
	var allBg []session.LogEntry
	deadline := time.Now().Add(3 * time.Second)
	for !sawAlice && time.Now().Before(deadline) {
		r3, err := sess.Submit(ctx, session.Request{
			Code: `Object.keys(inputs).length`,
		})
		if err != nil {
			t.Fatalf("turn 3: %v", err)
		}
		if !r3.HasResult || r3.Value != int64(0) {
			t.Fatalf("omitted inputs should default to {}: got %+v", r3)
		}
		for _, entry := range r3.BackgroundLogs {
			allBg = append(allBg, entry)
			if entry.Message == "delayed:Alice" {
				sawAlice = true
			}
		}
		if !sawAlice {
			time.Sleep(15 * time.Millisecond)
		}
	}
	if !sawAlice {
		t.Fatalf("expected delayed:Alice in BackgroundLogs, got %+v", allBg)
	}
}

func TestSession_ControlledModulesAndNoGojaExposure(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("tests", map[string]any{
		"list": session.NewSyncFunc("tests.list", func(context.Context, []any) (any, error) {
			return []map[string]any{
				{"name": "parser", "ok": false},
				{"name": "queue", "ok": true},
			}, nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	sess, err := session.New(session.Options{Modules: reg})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	r1, err := sess.Submit(context.Background(), session.Request{
		Code: `require("tests").list().filter(r => !r.ok).map(r => r.name)`,
	})
	if err != nil || !reflect.DeepEqual(r1.Value, []any{"parser"}) {
		t.Fatalf("controlled native require failed: res=%+v err=%v", r1, err)
	}

	// Unregistered paths must be rejected.
	if _, err := sess.Submit(context.Background(), session.Request{Code: `require("/etc/passwd")`}); !errors.Is(err, session.ErrRuntime) {
		t.Fatalf("expected ErrRuntime for unregistered require, got %v", err)
	}

	// Verify exported Session methods never expose engine-specific types.
	st := reflect.TypeOf(sess)
	for i := range st.NumMethod() {
		m := st.Method(i)
		mt := m.Type
		for j := range mt.NumIn() {
			inType := mt.In(j).String()
			for _, forbidden := range []string{"goja", "moejs", "moego"} {
				if strings.Contains(inType, forbidden) {
					t.Fatalf("method %s input %d exposes %s type: %s", m.Name, j, forbidden, inType)
				}
			}
		}
		for j := range mt.NumOut() {
			outType := mt.Out(j).String()
			for _, forbidden := range []string{"goja", "moejs", "moego"} {
				if strings.Contains(outType, forbidden) {
					t.Fatalf("method %s output %d exposes %s type: %s", m.Name, j, forbidden, outType)
				}
			}
		}
	}
}

func TestSession_InfiniteRecursionReturnsRuntimeErrorAndStaysHealthy(t *testing.T) {
	sess, err := session.New(session.Options{})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	ctx := context.Background()
	start := time.Now()
	res, err := sess.Submit(ctx, session.Request{
		Code: `function inf(){ return inf() + 1 } inf()`,
	})
	elapsed := time.Since(start)

	if !errors.Is(err, session.ErrRuntime) || res.Status != session.StatusRuntimeError || res.SessionClosed || sess.Closed() {
		t.Fatalf("infinite recursion should be recoverable runtime error: res=%+v err=%v closed=%v", res, err, sess.Closed())
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("infinite recursion took %v, want <500ms", elapsed)
	}
	if res.Error == nil || len(res.Error.Stack) > 32 {
		t.Fatalf("expected collapsed stack trace (<=32 frames), got %d frames", len(res.Error.Stack))
	}

	// Session must remain healthy for subsequent turns.
	rNext, err := sess.Submit(ctx, session.Request{Code: `const x = 123; x + 1`})
	if err != nil || rNext.Status != session.StatusCompleted || rNext.Value != int64(124) {
		t.Fatalf("session unhealthy after stack overflow: res=%+v err=%v", rNext, err)
	}
}

func TestSession_NonPreemptibleSyncHostCallTimeoutReturnsPromptly(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }

	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("blocker", map[string]any{
		"sleep": session.NewSyncFunc("blocker.sleep", func(context.Context, []any) (any, error) {
			close(started)
			defer close(finished)
			// Intentionally ignore ctx to simulate a non-preemptible Go call / ReDoS.
			<-release
			return "too-late", nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	sess, err := session.New(session.Options{Modules: reg})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer func() {
		unblock()
		_ = sess.Close()
	}()

	type outcome struct {
		res session.Result
		err error
	}
	done := make(chan outcome, 1)
	start := time.Now()
	go func() {
		r, e := sess.Submit(context.Background(), session.Request{
			Code:    `require("blocker").sleep()`,
			Timeout: 150 * time.Millisecond,
		})
		done <- outcome{res: r, err: e}
	}()

	// Wait for blocker entry without deadlocking if Submit somehow returns before entering.
	select {
	case <-started:
	case out := <-done:
		t.Fatalf("Submit returned before entering blocker.sleep: res=%+v err=%v", out.res, out.err)
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for blocker.sleep entry")
	}

	out := <-done
	res, err := out.res, out.err
	elapsed := time.Since(start)

	if !errors.Is(err, session.ErrTimeout) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected ErrTimeout wrapping DeadlineExceeded, got %v", err)
	}
	if res.Status != session.StatusTimeout || !res.SessionClosed || !sess.Closed() {
		t.Fatalf("expected StatusTimeout + SessionClosed=true, got res=%+v closed=%v", res, sess.Closed())
	}
	if elapsed >= 1200*time.Millisecond {
		t.Fatalf("Submit with non-preemptible sync Go call took %v, want <1200ms", elapsed)
	}

	// Session must already be marked closed immediately so subsequent Submit returns StatusClosed.
	resClosed, errClosed := sess.Submit(context.Background(), session.Request{Code: `1 + 1`})
	if !errors.Is(errClosed, session.ErrClosed) || resClosed.Status != session.StatusClosed || !resClosed.SessionClosed {
		t.Fatalf("subsequent Submit after timeout: res=%+v err=%v, want StatusClosed", resClosed, errClosed)
	}

	// Release detached blocker so no goroutine leaks after test return.
	unblock()
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatalf("detached sync host call never finished")
	}
}

func TestSession_CloseDuringNonPreemptibleSyncHostCallReturnsPromptly(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})

	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("blocker", map[string]any{
		"hold": session.NewSyncFunc("blocker.hold", func(context.Context, []any) (any, error) {
			close(started)
			<-release
			return "done", nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	sess, err := session.New(session.Options{Modules: reg})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}

	submitDone := make(chan error, 1)
	go func() {
		_, sErr := sess.Submit(context.Background(), session.Request{
			Code:    `require("blocker").hold()`,
			Timeout: 5 * time.Second,
		})
		submitDone <- sErr
	}()

	<-started

	start := time.Now()
	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	closeElapsed := time.Since(start)
	if closeElapsed >= 1000*time.Millisecond {
		t.Fatalf("Close during stuck sync call took %v, want <1000ms", closeElapsed)
	}

	select {
	case sErr := <-submitDone:
		if !errors.Is(sErr, session.ErrClosed) {
			t.Fatalf("Submit during Close err = %v, want ErrClosed", sErr)
		}
	case <-time.After(1000 * time.Millisecond):
		t.Fatalf("Submit did not unblock promptly after Close()")
	}

	close(release)
}
