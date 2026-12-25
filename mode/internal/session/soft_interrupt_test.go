package session_test

import (
	"context"
	"errors"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode/internal/modules"
	"github.com/klarkxy/doro/mode/internal/session"
)

func waitCh(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

// TestSession_SoftInterruptThreeScenarios verifies #74 acceptance criteria:
//  1. Infinite loop (while(true){}): soft interrupt preserves window & variables; next Submit works.
//  2. Long-running Promise (await new Promise(() => {})): soft interrupt preserves window & variables.
//  3. Stuck synchronous host function: grace period expires -> destroys window and reports clearly.
//  4. Pre-canceled context before execution starts sets StatePartial: false.
func TestSession_SoftInterruptThreeScenarios(t *testing.T) {
	t.Run("InfiniteLoopLongPromiseAndPreCanceled", func(t *testing.T) {
		enteredLoop := make(chan struct{})
		enteredPromise := make(chan struct{})
		var loopOnce, promOnce sync.Once

		reg := modules.NewStaticRegistry(nil)
		_ = reg.RegisterNative("probe", map[string]any{
			"loopReady": session.NewSyncFunc("probe.loopReady", func(context.Context, []any) (any, error) {
				loopOnce.Do(func() { close(enteredLoop) })
				return nil, nil
			}),
			"promiseReady": session.NewSyncFunc("probe.promiseReady", func(context.Context, []any) (any, error) {
				promOnce.Do(func() { close(enteredPromise) })
				return nil, nil
			}),
		})

		sess, err := session.New(session.Options{
			Modules:        reg,
			InterruptGrace: 100 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("session.New: %v", err)
		}
		defer sess.Close()

		if _, err := sess.Submit(context.Background(), session.Request{
			Code: `const base = 100; let touched = 0;`,
		}); err != nil {
			t.Fatalf("seed: %v", err)
		}

		// 0. Pre-canceled context before JS runs -> StatePartial: false.
		preCtx, preCancel := context.WithCancel(context.Background())
		preCancel()
		resPre, err := sess.Submit(preCtx, session.Request{
			Code: `touched = 999;`,
		})
		if !errors.Is(err, session.ErrInterrupted) || resPre.SessionClosed || resPre.StatePartial {
			t.Fatalf("pre-canceled submit mismatch: res=%+v err=%v", resPre, err)
		}

		// 1. Infinite loop interrupted deterministically after probe.loopReady() -> variables survive.
		ctx1, cancel1 := context.WithCancel(context.Background())
		defer cancel1()
		go func() {
			<-enteredLoop
			cancel1()
		}()
		resLoop, err := sess.Submit(ctx1, session.Request{
			Code: `touched = 1; require("probe").loopReady(); while (true) {}`,
		})
		if !errors.Is(err, session.ErrInterrupted) || !errors.Is(err, session.ErrCanceled) {
			t.Fatalf("infinite loop err = %v, want ErrInterrupted + ErrCanceled", err)
		}
		if resLoop.SessionClosed || !resLoop.StatePartial || sess.Closed() {
			t.Fatalf("infinite loop should soft-interrupt: res=%+v closed=%v", resLoop, sess.Closed())
		}

		// 2. Long Promise interrupted deterministically after probe.promiseReady() -> variables survive.
		ctx2, cancel2 := context.WithCancel(context.Background())
		defer cancel2()
		go func() {
			<-enteredPromise
			cancel2()
		}()
		resProm, err := sess.Submit(ctx2, session.Request{
			Code: `touched = 2; require("probe").promiseReady(); await new Promise(() => {})`,
		})
		if !errors.Is(err, session.ErrInterrupted) || !errors.Is(err, session.ErrCanceled) {
			t.Fatalf("long promise err = %v, want ErrInterrupted + ErrCanceled", err)
		}
		if resProm.Status != session.StatusInterrupted || resProm.SessionClosed || !resProm.StatePartial || sess.Closed() {
			t.Fatalf("long promise should soft-interrupt: res=%+v closed=%v", resProm, sess.Closed())
		}

		// Subsequent submit works and observes surviving + partial state (pre-canceled 999 never ran).
		check, err := sess.Submit(context.Background(), session.Request{
			Code: `[base, touched]`,
		})
		if err != nil || !reflect.DeepEqual(check.Value, []any{int64(100), int64(2)}) {
			t.Fatalf("post-soft-interrupt check = (%+v, %v), want [100 2]", check, err)
		}
	})

	t.Run("StuckHostFunctionDestroysWindowAfterGrace", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		finished := make(chan struct{})
		var startOnce sync.Once

		reg := modules.NewStaticRegistry(nil)
		_ = reg.RegisterNative("stuck", map[string]any{
			"hang": session.NewSyncFunc("stuck.hang", func(context.Context, []any) (any, error) {
				startOnce.Do(func() { close(started) })
				defer close(finished)
				<-release
				return "late", nil
			}),
		})

		sess, err := session.New(session.Options{
			Modules:        reg,
			InterruptGrace: 60 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("session.New: %v", err)
		}
		defer sess.Close()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		startCh := make(chan time.Time, 1)
		go func() {
			<-started
			startCh <- time.Now()
			cancel()
		}()

		res, err := sess.Submit(ctx, session.Request{
			Code: `require("stuck").hang()`,
		})
		waitCh(t, started, "stuck.hang entry")
		elapsed := time.Since(<-startCh)

		if !errors.Is(err, session.ErrCanceled) || !res.SessionClosed || !sess.Closed() {
			t.Fatalf("stuck host call should destroy session: res=%+v err=%v closed=%v", res, err, sess.Closed())
		}
		if !strings.Contains(err.Error(), "unresponsive") {
			t.Fatalf("expected explicit unresponsive/grace report in error, got %q", err.Error())
		}
		if elapsed > 1000*time.Millisecond {
			t.Fatalf("stuck escalation took %v, want <1000ms", elapsed)
		}

		if _, cerr := sess.Submit(context.Background(), session.Request{Code: `1 + 1`}); !errors.Is(cerr, session.ErrClosed) {
			t.Fatalf("expected ErrClosed after stuck destroy, got %v", cerr)
		}

		close(release)
		waitCh(t, finished, "detached stuck goroutine exit")
	})
}

// TestSession_SoftInterruptCancelsTurnTimersAndIsolatesPromises verifies #74 timer/promise cleanup:
//   - setTimeout / setInterval / setImmediate created during the interrupted turn (including ones
//     already queued behind a busy loop) never fire in later turns.
//   - Prior completed turn's legitimate timer (including async host calls from it) still completes.
//   - Escaped Promise resolvers (top-level await, catch parameter default await, for await) and
//     ctx-ignoring late async host functions from the interrupted turn cannot resume dead turns.
func TestSession_SoftInterruptCancelsTurnTimersAndIsolatesPromises(t *testing.T) {
	runtime.GC()
	time.Sleep(15 * time.Millisecond)
	baseG := runtime.NumGoroutine()

	turn2Ready := make(chan struct{})
	turn3Ready := make(chan struct{})
	turn4Ready := make(chan struct{})
	turn5Ready := make(chan struct{})
	lateHostDone := make(chan struct{})
	bgHostStarted := make(chan struct{})
	bgHostDone := make(chan struct{})
	bgThenDone := make(chan struct{})
	var t2Once, t3Once, t4Once, t5Once, lateOnce, bgStartOnce, bgOnce, bgThenOnce sync.Once

	reg := modules.NewStaticRegistry(nil)
	_ = reg.RegisterNative("slow", map[string]any{
		"ignoreCtx": session.NewFunc("slow.ignoreCtx", func(context.Context, []any) (any, error) {
			time.Sleep(50 * time.Millisecond)
			lateOnce.Do(func() { close(lateHostDone) })
			return "late-value", nil
		}),
		"bgWork": session.NewFunc("slow.bgWork", func(context.Context, []any) (any, error) {
			bgStartOnce.Do(func() { close(bgHostStarted) })
			time.Sleep(30 * time.Millisecond)
			bgOnce.Do(func() { close(bgHostDone) })
			return "bg-ok", nil
		}),
		"ready": session.NewSyncFunc("slow.ready", func(_ context.Context, args []any) (any, error) {
			switch args[0] {
			case "t2":
				t2Once.Do(func() { close(turn2Ready) })
			case "t3":
				t3Once.Do(func() { close(turn3Ready) })
			case "t4":
				t4Once.Do(func() { close(turn4Ready) })
			case "t5":
				t5Once.Do(func() { close(turn5Ready) })
			case "bgThen":
				bgThenOnce.Do(func() { close(bgThenDone) })
			}
			return nil, nil
		}),
	})

	sess, err := session.New(session.Options{
		Modules:        reg,
		InterruptGrace: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}

	// Turn 1 (normal): schedule a legitimate background timer (including an async host call) that MUST survive.
	if _, err := sess.Submit(context.Background(), session.Request{
		Code: `
			var priorFired = 0;
			var priorBgHost = "pending";
			var abortedFired = 0;
			var zombieAwait = false;
			var zombieCatchAwait = false;
			var zombieForAwait = false;
			var zombieHost = false;
			setTimeout(() => {
				priorFired++;
				require("slow").bgWork().then(v => {
					priorBgHost = v;
					require("slow").ready("bgThen");
				});
			}, 15);
		`,
	}); err != nil {
		t.Fatalf("turn 1: %v", err)
	}

	// Turn 2: interrupted deterministically after timers, lateHost, and escaped await are armed
	// AND after Turn 1's background timer has started slow.bgWork while Turn 2 is suspended.
	ctx2, cancel2 := context.WithCancel(context.Background())
	go func() {
		<-turn2Ready
		<-bgHostStarted
		cancel2()
	}()
	_, err = sess.Submit(ctx2, session.Request{
		Code: `
			setTimeout(() => { abortedFired += 1; console.log("bad-to"); }, 250);
			setInterval(() => { abortedFired += 2; console.log("bad-iv"); }, 250);
			require("slow").ignoreCtx().then(() => { zombieHost = true; });
			const p = new Promise(r => { globalThis.zombieRes = r; });
			require("slow").ready("t2");
			await p;
			zombieAwait = true;
		`,
	})
	if !errors.Is(err, session.ErrInterrupted) || sess.Closed() {
		t.Fatalf("turn 2 expected soft ErrInterrupted, got %v (closed=%v)", err, sess.Closed())
	}

	// Turn 3: interrupted during tight loop after scheduling 5ms setTimeout + setImmediate.
	ctx3, cancel3 := context.WithCancel(context.Background())
	go func() {
		<-turn3Ready
		time.Sleep(20 * time.Millisecond) // ensure 5ms timeout & setImmediate are queued in l.jobs behind while(true)
		cancel3()
	}()
	_, err = sess.Submit(ctx3, session.Request{
		Code: `
			setTimeout(() => { abortedFired += 10; console.log("queued-to"); }, 5);
			setImmediate(() => { abortedFired += 20; console.log("queued-imm"); });
			require("slow").ready("t3");
			while (true) {}
		`,
	})
	if !errors.Is(err, session.ErrInterrupted) || sess.Closed() {
		t.Fatalf("turn 3 expected soft ErrInterrupted, got %v (closed=%v)", err, sess.Closed())
	}

	// Turn 4: interrupted while suspended on `catch ({ a = await p })` parameter default.
	ctx4, cancel4 := context.WithCancel(context.Background())
	go func() {
		<-turn4Ready
		cancel4()
	}()
	_, err = sess.Submit(ctx4, session.Request{
		Code: `
			try {
				throw {};
			} catch ({ a = await new Promise(r => { globalThis.zombieCatchRes = r; require("slow").ready("t4"); }) }) {
				zombieCatchAwait = true;
			}
		`,
	})
	if !errors.Is(err, session.ErrInterrupted) || sess.Closed() {
		t.Fatalf("turn 4 expected soft ErrInterrupted, got %v (closed=%v)", err, sess.Closed())
	}

	// Turn 5: interrupted while suspended on `for await` iterator next().
	ctx5, cancel5 := context.WithCancel(context.Background())
	go func() {
		<-turn5Ready
		cancel5()
	}()
	_, err = sess.Submit(ctx5, session.Request{
		Code: `
			const iter = {
				[Symbol.asyncIterator]() {
					return {
						next() {
							return new Promise(r => { globalThis.zombieForRes = r; require("slow").ready("t5"); });
						}
					};
				}
			};
			for await (const item of iter) {
				zombieForAwait = true;
			}
		`,
	})
	if !errors.Is(err, session.ErrInterrupted) || sess.Closed() {
		t.Fatalf("turn 5 expected soft ErrInterrupted, got %v (closed=%v)", err, sess.Closed())
	}

	waitCh(t, lateHostDone, "lateHostDone")
	waitCh(t, bgHostDone, "bgHostDone")
	waitCh(t, bgThenDone, "bgThenDone")

	// Turn 6: trigger every escaped resolver from Turns 2/4/5 and inspect all state.
	res, err := sess.Submit(context.Background(), session.Request{
		Code: `
			globalThis.zombieRes("wake");
			globalThis.zombieCatchRes("wake-catch");
			globalThis.zombieForRes({ value: "wake-for", done: false });
			await new Promise(r => setTimeout(r, 15));
			({ priorFired, priorBgHost, abortedFired, zombieAwait, zombieCatchAwait, zombieForAwait, zombieHost })
		`,
	})
	if err != nil {
		t.Fatalf("turn 6 failed: %v", err)
	}
	want := map[string]any{
		"priorFired":       int64(1),
		"priorBgHost":      "bg-ok",
		"abortedFired":     int64(0),
		"zombieAwait":      false,
		"zombieCatchAwait": false,
		"zombieForAwait":   false,
		"zombieHost":       false,
	}
	if !reflect.DeepEqual(res.Value, want) {
		t.Fatalf("cleanup state = %#v, want %#v", res.Value, want)
	}
	if len(res.BackgroundLogs) != 0 {
		t.Fatalf("unexpected background logs from interrupted turns: %+v", res.BackgroundLogs)
	}

	_ = sess.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseG+2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("goroutine leak detected: baseline=%d current=%d", baseG, runtime.NumGoroutine())
}

// TestSession_SafetyValves92 verifies #92 physical safety valves in mode/:
//   - DefaultMaxCallStackSize = 1024 allows moderate recursion (depth 500) while still catching true infinite recursion.
//   - InputLimits default (32 MiB / depth 128) handles multi-MB data without ErrInputSizeExceeded;
//     UnlimitedInputLimit (-1) disables the cap cleanly.
func TestSession_SafetyValves92(t *testing.T) {
	sess, err := session.New(session.Options{})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	// 1. Depth-500 recursion works under DefaultMaxCallStackSize = 1024.
	rRec, err := sess.Submit(context.Background(), session.Request{
		Code: `function sumDown(n) { return n <= 0 ? 0 : 1 + sumDown(n - 1); } sumDown(500)`,
	})
	if err != nil || rRec.Value != int64(500) {
		t.Fatalf("depth-500 recursion failed under 1024 stack limit: res=%+v err=%v", rRec, err)
	}

	// 2. True infinite recursion still returns recoverable RangeError.
	if _, err := sess.Submit(context.Background(), session.Request{
		Code: `function inf() { return inf() + 1; } inf()`,
	}); !errors.Is(err, session.ErrRuntime) {
		t.Fatalf("infinite recursion expected ErrRuntime, got %v", err)
	}

	// 3. Multi-MB input (3 MiB > old 1 MiB cap) crosses boundary cleanly, processed in-window, returns small JSON summary!
	bigPayload := strings.Repeat("a", 3<<20)
	rBig, err := sess.Submit(context.Background(), session.Request{
		Code:   `({ len: inputs.blob.length, head: inputs.blob.slice(0, 4) })`,
		Inputs: map[string]any{"blob": bigPayload},
	})
	if err != nil {
		t.Fatalf("3 MiB input rejected under widened 32 MiB limit: %v", err)
	}
	wantBig := map[string]any{"len": int64(3 << 20), "head": "aaaa"}
	if !reflect.DeepEqual(rBig.Value, wantBig) {
		t.Fatalf("3 MiB summary = %#v, want %#v", rBig.Value, wantBig)
	}

	// 4. UnlimitedInputLimit (-1) disables depth/byte caps when explicitly requested.
	sessUnlim, err := session.New(session.Options{
		InputLimits: session.InputLimits{
			MaxDepth: session.UnlimitedInputLimit,
			MaxBytes: session.UnlimitedInputLimit,
		},
	})
	if err != nil {
		t.Fatalf("session.New unlimited: %v", err)
	}
	defer sessUnlim.Close()

	deep := map[string]any{"v": 42}
	for range 150 {
		deep = map[string]any{"n": deep}
	}
	rDeep, err := sessUnlim.Submit(context.Background(), session.Request{
		Code:   `let cur = inputs.deep; while (cur.n) cur = cur.n; cur.v`,
		Inputs: map[string]any{"deep": deep},
	})
	if err != nil || rDeep.Value != int64(42) {
		t.Fatalf("unlimited depth input failed: res=%+v err=%v", rDeep, err)
	}
}
