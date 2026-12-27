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

	"github.com/dop251/goja"
)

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
	ok := l.RunOnLoop(func(vm *goja.Runtime) {
		val, err := vm.RunString(`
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
		done <- val.Export()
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

	checkCh := make(chan []any, 1)
	l.RunOnLoop(func(vm *goja.Runtime) {
		v, _ := vm.RunString(`order`)
		checkCh <- v.Export().([]any)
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
	l.RunOnLoop(func(vm *goja.Runtime) {
		_, err := vm.RunString(`setTimeout("alert(1)", 10)`)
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

	l.RunOnLoop(func(vm *goja.Runtime) {
		_, _ = vm.RunString(`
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
	if !l.RunOnLoop(func(vm *goja.Runtime) {
		v, _ := vm.RunString("2 + 2")
		alive <- v.ToInteger()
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
	l.RunOnLoop(func(vm *goja.Runtime) {
		_, _ = vm.RunString(`
			const p = Promise.reject(new Error("late-handled"));
			setTimeout(() => { p.catch(() => {}); }, 15);
		`)
	})

	var sawReject, sawHandle bool
	deadline := time.After(2 * time.Second)
	for !(sawReject && sawHandle) {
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
		if l.RunOnLoop(func(*goja.Runtime) { ran.Store(true) }) {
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
	l.RunOnLoop(func(vm *goja.Runtime) {
		_, _ = vm.RunString(`
			setTimeout(() => {}, 60000);
			setInterval(() => {}, 5);
		`)
		close(started)
		_, _ = vm.RunString(`while (true) {}`)
	})
	// Queue a job behind the infinite loop; Terminate must discard it.
	l.RunOnLoop(func(*goja.Runtime) {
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
				l.RunOnLoop(func(*goja.Runtime) {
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
	if l.RunOnLoop(func(*goja.Runtime) {}) {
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

	l.RunOnLoop(func(*goja.Runtime) {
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
	if l.RunOnLoop(func(*goja.Runtime) {}) {
		t.Fatalf("RunOnLoop must return false immediately after TerminateTimeout")
	}

	// Unblock stuck job so test leaves zero background goroutines behind.
	close(release)
	select {
	case <-l.doneCh:
	case <-time.After(time.Second):
		t.Fatalf("detached loop goroutine did not exit after stuck call returned")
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
		if got.Value != int64(2) || r.loop.ActiveTimers() != 0 || len(reports) != 1 || reports[0] != "first tick" {
			t.Fatalf("ticks=%v registered=%d reports=%v", got.Value, r.loop.ActiveTimers(), reports)
		}
	})
}
