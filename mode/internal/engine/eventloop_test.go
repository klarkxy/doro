package engine

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moejs"
)

func runLoopScript(vm *moejs.Runtime, src string) (moejs.Value, error) {
	sc, err := moejs.CompileScript("<test>", src)
	if err != nil {
		return moejs.Undefined(), err
	}
	return vm.RunScript(sc)
}

func waitForGoroutines(t *testing.T, baseline int, tolerance int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseline+tolerance {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("goroutine leak detected: baseline=%d current=%d (tolerance=%d)", baseline, runtime.NumGoroutine(), tolerance)
}

func TestEventLoop_TimersAndIntegerIDs(t *testing.T) {
	l := NewEventLoop(EventLoopConfig{})
	defer l.Terminate()

	done := make(chan any, 1)
	ok := l.RunOnLoop(func(vm *moejs.Runtime) {
		val, err := runLoopScript(vm, `
			const order = [];
			const id1 = setTimeout((a, b) => { order.push("t1:" + a + b); }, 25, "x", "y");
			const id2 = setTimeout(() => { order.push("canceled"); }, 10);
			clearTimeout(id2);
			clearTimeout(undefined);
			clearTimeout(null);
			clearTimeout(-1);
			clearTimeout(999999);

			const id3 = setImmediate((msg) => { order.push("imm:" + msg); }, "ok");
			const id4 = setImmediate(() => { order.push("imm-canceled"); });
			clearImmediate(id4);

			let ticks = 0;
			const id5 = setInterval(() => {
				ticks++;
				order.push("iv:" + ticks);
				if (ticks >= 2) {
					clearInterval(id5);
				}
			}, 10);

			({
				ids: [id1, id2, id3, id4, id5],
				types: [typeof id1, typeof id3, typeof id5],
				order,
			})
		`)
		if err != nil {
			done <- err
			return
		}
		exported, err := vm.ToGo(val)
		if err != nil {
			done <- err
			return
		}
		done <- exported
	})
	if !ok {
		t.Fatalf("RunOnLoop returned false")
	}

	raw := <-done
	if err, isErr := raw.(error); isErr {
		t.Fatalf("script failed: %v", err)
	}
	res := raw.(map[string]any)
	ids := res["ids"].([]any)
	for i, id := range ids {
		want := int64(i + 1)
		if id != want {
			t.Fatalf("timer id[%d] = %#v (%T), want %d", i, id, id, want)
		}
	}
	types := res["types"].([]any)
	for i, typ := range types {
		if typ != "number" {
			t.Fatalf("timer typeof[%d] = %v, want number", i, typ)
		}
	}

	// Wait until all timers finish and ActiveTimers drops to 0.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if l.ActiveTimers() == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := l.ActiveTimers(); got != 0 {
		t.Fatalf("expected 0 active timers after completion, got %d", got)
	}
	if act := l.BackgroundActivity(); act.Timers != 0 || act.State != "idle" {
		t.Fatalf("expected idle activity with 0 timers, got %+v", act)
	}

	checkCh := make(chan []any, 1)
	l.RunOnLoop(func(vm *moejs.Runtime) {
		v, _ := runLoopScript(vm, `order`)
		exported, _ := vm.ToGo(v)
		checkCh <- exported.([]any)
	})
	order := <-checkCh

	hasImm := false
	hasT1 := false
	hasIv1 := false
	hasIv2 := false
	for _, item := range order {
		switch item {
		case "imm:ok":
			hasImm = true
		case "t1:xy":
			hasT1 = true
		case "iv:1":
			hasIv1 = true
		case "iv:2":
			hasIv2 = true
		case "canceled", "imm-canceled":
			t.Fatalf("canceled callback ran: %v", order)
		}
	}
	if !hasImm || !hasT1 || !hasIv1 || !hasIv2 {
		t.Fatalf("missing expected timer callbacks in order=%v", order)
	}
}

func TestEventLoop_NonFunctionCallbackThrowsTypeError(t *testing.T) {
	l := NewEventLoop(EventLoopConfig{})
	defer l.Terminate()

	errCh := make(chan error, 1)
	l.RunOnLoop(func(vm *moejs.Runtime) {
		_, err := runLoopScript(vm, `setTimeout("alert(1)", 10)`)
		errCh <- err
	})
	if err := <-errCh; err == nil {
		t.Fatalf("expected TypeError when passing string to setTimeout")
	}
}

func TestEventLoop_TimerErrorHook(t *testing.T) {
	var mu sync.Mutex
	var got []*EvalError
	doneCh := make(chan struct{}, 2)

	l := NewEventLoop(EventLoopConfig{
		OnTimerError: func(err *EvalError) {
			mu.Lock()
			got = append(got, err)
			mu.Unlock()
			doneCh <- struct{}{}
		},
	})
	defer l.Terminate()

	l.RunOnLoop(func(vm *moejs.Runtime) {
		_, _ = runLoopScript(vm, `
			setTimeout(() => { throw new Error("timeout-boom") }, 5);
			setImmediate(() => { throw new Error("immediate-boom") });
		`)
	})

	for range 2 {
		select {
		case <-doneCh:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for timer error hook")
		}
	}

	// Verify the event loop is still healthy after timer errors.
	alive := make(chan int64, 1)
	if !l.RunOnLoop(func(vm *moejs.Runtime) {
		v, _ := runLoopScript(vm, "2 + 2")
		alive <- valueToInteger(v)
	}) {
		t.Fatalf("event loop stopped accepting jobs after timer error")
	}
	if v := <-alive; v != 4 {
		t.Fatalf("expected 4, got %d", v)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("expected 2 timer errors, got %d: %+v", len(got), got)
	}
}

func TestEventLoop_PromiseRejectionTrackerHook(t *testing.T) {
	var mu sync.Mutex
	var events []PromiseRejectionEvent
	eventCh := make(chan PromiseRejectionEvent, 4)

	l := NewEventLoop(EventLoopConfig{
		OnPromiseRejection: func(evt PromiseRejectionEvent) {
			mu.Lock()
			events = append(events, evt)
			mu.Unlock()
			eventCh <- evt
		},
	})
	defer l.Terminate()

	// Create a rejected promise, then attach a catch handler later to observe both Reject and Handle hooks.
	l.RunOnLoop(func(vm *moejs.Runtime) {
		_, _ = runLoopScript(vm, `
			const p = Promise.reject(new Error("late-handled"));
			setTimeout(() => { p.catch(() => {}); }, 15);
		`)
	})

	var sawReject, sawHandle bool
	deadline := time.After(2 * time.Second)
	for !sawReject || !sawHandle {
		select {
		case evt := <-eventCh:
			if !evt.Handled {
				sawReject = true
			} else {
				sawHandle = true
			}
		case <-deadline:
			mu.Lock()
			t.Fatalf("timed out waiting for promise rejection hooks; saw=%+v", events)
		}
	}
}

func TestEventLoop_TerminateIdleAndRunningZeroLeaks(t *testing.T) {
	// Warm up Go runtime before sampling baseline goroutine count.
	runtime.GC()
	baseline := runtime.NumGoroutine()

	// 1. Idle terminate (multiple loops) + post-close RunOnLoop returns false and discards jobs.
	for range 5 {
		l := NewEventLoop(EventLoopConfig{})
		l.Terminate()
		l.Terminate() // idempotent

		var ran atomic.Bool
		if l.RunOnLoop(func(*moejs.Runtime) { ran.Store(true) }) {
			t.Fatalf("RunOnLoop returned true after Terminate")
		}
		if ran.Load() {
			t.Fatalf("post-close job executed")
		}
	}
	waitForGoroutines(t, baseline, 0)

	// 2. Running close: terminate while infinite loop and active timers are running.
	l := NewEventLoop(EventLoopConfig{})
	started := make(chan struct{})
	var postLoopRan atomic.Bool
	l.RunOnLoop(func(vm *moejs.Runtime) {
		_, _ = runLoopScript(vm, `
			setTimeout(() => {}, 60000);
			setInterval(() => {}, 5);
		`)
		close(started)
		_, _ = runLoopScript(vm, `while (true) {}`)
	})
	// Queue a job behind the infinite loop; Terminate must discard it.
	l.RunOnLoop(func(*moejs.Runtime) {
		postLoopRan.Store(true)
	})

	<-started
	time.Sleep(15 * time.Millisecond)

	// Concurrently hammer RunOnLoop and Terminate to verify race-freedom.
	var wg sync.WaitGroup
	var concurrentPostClose atomic.Int32
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				l.RunOnLoop(func(*moejs.Runtime) {
					concurrentPostClose.Add(1)
				})
			}
		}()
	}

	termDone := make(chan struct{})
	go func() {
		l.Terminate()
		close(termDone)
	}()

	select {
	case <-termDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("Terminate hung while interrupting infinite loop")
	}
	wg.Wait()

	if postLoopRan.Load() {
		t.Fatalf("queued job behind infinite loop should have been discarded on Terminate")
	}
	if l.ActiveTimers() != 0 {
		t.Fatalf("expected 0 active timers after Terminate, got %d", l.ActiveTimers())
	}
	if act := l.BackgroundActivity(); act.State != "stopped" || act.Timers != 0 || act.PendingCalls != 0 {
		t.Fatalf("unexpected activity after Terminate: %+v", act)
	}
	if l.RunOnLoop(func(*moejs.Runtime) {}) {
		t.Fatalf("RunOnLoop should return false after Terminate")
	}

	waitForGoroutines(t, baseline, 0)

	// Sanity check error mapping fallback.
	ev := defaultMapLoopError(errors.New("boom"))
	if ev.Kind != ErrKindRuntime || ev.Message != "boom" {
		t.Fatalf("unexpected defaultMapLoopError: %+v", ev)
	}
}

func TestEventLoop_TerminateTimeoutDetachesStuckCall(t *testing.T) {
	l := NewEventLoop(EventLoopConfig{})
	started := make(chan struct{})
	release := make(chan struct{})

	l.RunOnLoop(func(*moejs.Runtime) {
		close(started)
		<-release
	})
	<-started

	start := time.Now()
	clean := l.TerminateTimeout(50 * time.Millisecond)
	elapsed := time.Since(start)
	if clean {
		t.Fatalf("expected TerminateTimeout to return false while loop is stuck")
	}
	if elapsed > 250*time.Millisecond {
		t.Fatalf("TerminateTimeout took too long: %v", elapsed)
	}
	if l.RunOnLoop(func(*moejs.Runtime) {}) {
		t.Fatalf("RunOnLoop must return false immediately after TerminateTimeout")
	}
	if err := l.RunSync(func(*moejs.Runtime) {}); !errors.Is(err, ErrRuntimeClosed) {
		t.Fatalf("RunSync after TerminateTimeout = %v, want ErrRuntimeClosed", err)
	}

	// Unblock stuck job so test leaves zero background goroutines behind.
	close(release)
	select {
	case <-l.doneCh:
	case <-time.After(time.Second):
		t.Fatalf("detached loop goroutine did not exit after stuck call returned")
	}
}

func TestEventLoop_RunSyncAndReentrantDetection(t *testing.T) {
	l := NewEventLoop(EventLoopConfig{})
	defer l.Terminate()

	var sum int64
	if err := l.RunSync(func(vm *moejs.Runtime) {
		if !l.OnLoopGoroutine() {
			t.Errorf("OnLoopGoroutine() = false inside RunSync")
		}
		if err := l.RunSync(func(*moejs.Runtime) {}); !errors.Is(err, ErrLoopReentrant) {
			t.Errorf("nested RunSync = %v, want ErrLoopReentrant", err)
		}
		v, err := runLoopScript(vm, `20 + 22`)
		if err != nil {
			t.Errorf("runLoopScript: %v", err)
			return
		}
		sum = valueToInteger(v)
	}); err != nil {
		t.Fatalf("RunSync failed: %v", err)
	}
	if sum != 42 {
		t.Fatalf("sum = %d, want 42", sum)
	}

	l.Terminate()
	if err := l.RunSync(func(*moejs.Runtime) {}); !errors.Is(err, ErrRuntimeClosed) {
		t.Fatalf("RunSync after Terminate = %v, want ErrRuntimeClosed", err)
	}
}

func TestEventLoop_NewPromiseAndQueueMicrotaskAttribution(t *testing.T) {
	l := NewEventLoop(EventLoopConfig{})
	defer l.Terminate()

	var seen []int64
	if err := l.RunSync(func(vm *moejs.Runtime) {
		rlm := vm.Realm()
		rec := makeHostFunc(rlm, "rec", 0, func(_ *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
			seen = append(seen, l.CurrentExecScope())
			return moejs.Undefined(), nil
		})
		_ = defineGlobalProp(rlm, "rec", objVal(rec))

		p, resolve, _ := l.NewPromise()
		_ = defineGlobalProp(rlm, "sharedP", p)

		// Turn 1 registers queueMicrotask.
		l.WithScopeOnLoop(1, func() {
			rlm.HoldJobs()
			_, err := runLoopScript(vm, `queueMicrotask(() => { rec(); throw new Error("boom"); });`)
			if err != nil {
				t.Errorf("turn 1 script: %v", err)
			}
			// Turn 2 registers queueMicrotask after Turn 1 (even before drain).
			l.WithScopeOnLoop(2, func() {
				_, err := runLoopScript(vm, `queueMicrotask(() => { rec(); });`)
				if err != nil {
					t.Errorf("turn 2 script: %v", err)
				}
			})
			l.clearExecScopeForDrain()
			_ = rlm.ReleaseJobs(nil)
		})

		// Settling l.NewPromise inside scope 3 must isolate untracked continuations
		// and restore scope 3 upon return.
		var afterScope int64
		l.WithScopeOnLoop(3, func() {
			// Register an untracked native Promise reaction on bare EventLoop (without Runtime bootstrap).
			_, _ = runLoopScript(vm, `sharedP.then(() => rec());`)
			_ = resolve(moejs.String("ok"))
			afterScope = l.CurrentExecScope()
		})
		if afterScope != 3 {
			t.Errorf("scope after NewPromise resolve = %d, want 3", afterScope)
		}
	}); err != nil {
		t.Fatalf("RunSync failed: %v", err)
	}

	// Microtasks saw 1, 2 (even though 1 threw), and untracked bare-loop then saw 0 (unattributed, not 3).
	if len(seen) != 3 || seen[0] != 1 || seen[1] != 2 || seen[2] != 0 {
		t.Fatalf("seen scopes = %v, want [1 2 0]", seen)
	}
}

func TestIntervalSurvivesFailedTurnException(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var reports []string
		r, err := NewRuntime(RuntimeOptions{OnTimerError: func(ev *EvalError) {
			reports = append(reports, ev.Message)
		}})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		work := NewSyncFunc("work", func(context.Context, []any) (any, error) {
			t.Error("restarted host work while mapping the timer error")
			return nil, nil
		})
		_, err = r.Eval(t.Context(), `
			let ticks = 0;
			const timer = setInterval(() => {
				if (++ticks === 2) { clearInterval(timer); return }
				throw new Proxy({toString() { return "first tick" }}, {
					getPrototypeOf() { inputs.work(); return null }
				})
			}, 1);
			throw Error("failed")`, map[string]any{"work": work})
		if err == nil {
			t.Fatal("expected failed turn")
		}
		time.Sleep(5 * time.Millisecond)
		synctest.Wait()
		got := mustEval(t, r, "ticks", nil)
		if got.Value != int64(2) || r.loop.ActiveTimers() != 0 || len(reports) != 1 || reports[0] == "" {
			t.Fatalf("ticks=%v registered=%d reports=%v", got.Value, r.loop.ActiveTimers(), reports)
		}
	})
}
func TestInspectionQueueCancellation(t *testing.T) {
	l := NewEventLoop(EventLoopConfig{})
	defer l.Terminate()
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	l.RunOnLoop(func(*moejs.Runtime) { close(started); <-release })
	<-started
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	var called atomic.Bool
	if err := l.runSyncContext(ctx, func(*moejs.Runtime) { called.Store(true) }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	unblock()
	if err := l.RunSync(func(*moejs.Runtime) {}); err != nil || called.Load() {
		t.Fatalf("canceled callback ran, err=%v", err)
	}
}

func TestInspectionCancellationJoinsClaimedJob(t *testing.T) {
	l := NewEventLoop(EventLoopConfig{})
	defer l.Terminate()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	done := make(chan error, 1)
	go func() {
		done <- l.runSyncContext(ctx, func(*moejs.Runtime) { close(started); <-release; close(finished) })
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		t.Fatalf("returned while VM still being inspected (err=%v)", err)
	case <-time.After(20 * time.Millisecond):
	}
	unblock()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	select {
	case <-finished:
	default:
		t.Fatal("did not join inspection")
	}
}
