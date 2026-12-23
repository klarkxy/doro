package session_test

import (
	"context"
	"errors"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode/internal/modules"
	"github.com/klarkxy/doro/mode/internal/session"
)

// TestSession_SoftInterruptThreeScenarios verifies #74 acceptance criteria:
//  1. Infinite loop (while(true){}): soft interrupt preserves window & variables; next Submit works.
//  2. Long-running Promise (await new Promise(() => {})): soft interrupt preserves window & variables.
//  3. Stuck synchronous host function: grace period expires -> destroys window and reports clearly.
func TestSession_SoftInterruptThreeScenarios(t *testing.T) {
	t.Run("InfiniteLoopAndLongPromiseSurvive", func(t *testing.T) {
		sess, err := session.New(session.Options{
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

		// 1. Infinite loop interrupted via ctx cancel -> variables survive.
		ctx1, cancel1 := context.WithTimeout(context.Background(), 35*time.Millisecond)
		defer cancel1()
		resLoop, err := sess.Submit(ctx1, session.Request{
			Code: `touched = 1; while (true) {}`,
		})
		if !errors.Is(err, session.ErrTimeout) || !errors.Is(err, session.ErrInterrupted) {
			t.Fatalf("infinite loop err = %v, want ErrTimeout + ErrInterrupted", err)
		}
		if resLoop.SessionClosed || !resLoop.StatePartial || sess.Closed() {
			t.Fatalf("infinite loop should soft-interrupt: res=%+v closed=%v", resLoop, sess.Closed())
		}

		// 2. Long Promise interrupted via explicit cancel -> variables survive.
		ctx2, cancel2 := context.WithCancel(context.Background())
		go func() {
			time.Sleep(35 * time.Millisecond)
			cancel2()
		}()
		resProm, err := sess.Submit(ctx2, session.Request{
			Code: `touched = 2; await new Promise(() => {})`,
		})
		if !errors.Is(err, session.ErrInterrupted) || !errors.Is(err, session.ErrCanceled) {
			t.Fatalf("long promise err = %v, want ErrInterrupted + ErrCanceled", err)
		}
		if resProm.Status != session.StatusInterrupted || resProm.SessionClosed || !resProm.StatePartial || sess.Closed() {
			t.Fatalf("long promise should soft-interrupt: res=%+v closed=%v", resProm, sess.Closed())
		}

		// Subsequent submit works and observes surviving + partial state.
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

		reg := modules.NewStaticRegistry(nil)
		_ = reg.RegisterNative("stuck", map[string]any{
			"hang": session.NewSyncFunc("stuck.hang", func(context.Context, []any) (any, error) {
				close(started)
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

		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()

		start := time.Now()
		res, err := sess.Submit(ctx, session.Request{
			Code: `require("stuck").hang()`,
		})
		elapsed := time.Since(start)
		<-started

		if !errors.Is(err, session.ErrTimeout) || !res.SessionClosed || !sess.Closed() {
			t.Fatalf("stuck host call should destroy session: res=%+v err=%v closed=%v", res, err, sess.Closed())
		}
		if !strings.Contains(err.Error(), "unresponsive") {
			t.Fatalf("expected explicit unresponsive/grace report in error, got %q", err.Error())
		}
		if elapsed > 250*time.Millisecond {
			t.Fatalf("stuck escalation took %v, want <250ms", elapsed)
		}

		// Session is dead; subsequent submit returns ErrClosed.
		if _, cerr := sess.Submit(context.Background(), session.Request{Code: `1 + 1`}); !errors.Is(cerr, session.ErrClosed) {
			t.Fatalf("expected ErrClosed after stuck destroy, got %v", cerr)
		}

		close(release)
		select {
		case <-finished:
		case <-time.After(time.Second):
			t.Fatalf("detached stuck goroutine never exited")
		}
	})
}

// TestSession_SoftInterruptCancelsTurnTimersAndIsolatesPromises verifies #74 timer/promise cleanup:
//   - setTimeout / setInterval / setImmediate created during the interrupted turn (including ones
//     already queued behind a busy loop) never fire in later turns.
//   - Prior completed turn's legitimate timer is NOT falsely canceled.
//   - Escaped Promise resolvers and ctx-ignoring late async host functions from the interrupted turn
//     cannot resume the dead turn or emit unhandled rejections.
func TestSession_SoftInterruptCancelsTurnTimersAndIsolatesPromises(t *testing.T) {
	runtime.GC()
	time.Sleep(15 * time.Millisecond)
	baseG := runtime.NumGoroutine()

	lateHostDone := make(chan struct{})
	reg := modules.NewStaticRegistry(nil)
	_ = reg.RegisterNative("slow", map[string]any{
		"ignoreCtx": session.NewFunc("slow.ignoreCtx", func(context.Context, []any) (any, error) {
			time.Sleep(60 * time.Millisecond)
			close(lateHostDone)
			return "late-value", nil
		}),
	})

	sess, err := session.New(session.Options{
		Modules:        reg,
		InterruptGrace: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}

	// Turn 1 (normal): schedule a legitimate background timer that MUST still fire.
	if _, err := sess.Submit(context.Background(), session.Request{
		Code: `
			var priorFired = 0;
			var abortedFired = 0;
			var zombieAwait = false;
			var zombieHost = false;
			setTimeout(() => { priorFired++; }, 70);
		`,
	}); err != nil {
		t.Fatalf("turn 1: %v", err)
	}

	// Turn 2 (interrupted while awaiting escaped Promise): timers + late host func + escaped await.
	_, err = sess.Submit(context.Background(), session.Request{
		Timeout: 25 * time.Millisecond,
		Code: `
			setTimeout(() => { abortedFired += 1; console.log("bad-to"); }, 45);
			setInterval(() => { abortedFired += 2; console.log("bad-iv"); }, 45);
			require("slow").ignoreCtx().then(() => { zombieHost = true; });
			await new Promise(r => { globalThis.zombieRes = r; });
			zombieAwait = true;
		`,
	})
	if !errors.Is(err, session.ErrInterrupted) || sess.Closed() {
		t.Fatalf("turn 2 expected soft ErrInterrupted, got %v (closed=%v)", err, sess.Closed())
	}

	// Turn 3 (interrupted during tight loop after scheduling 5ms setTimeout + setImmediate).
	_, err = sess.Submit(context.Background(), session.Request{
		Timeout: 30 * time.Millisecond,
		Code: `
			setTimeout(() => { abortedFired += 10; console.log("queued-to"); }, 5);
			setImmediate(() => { abortedFired += 20; console.log("queued-imm"); });
			while (true) {}
		`,
	})
	if !errors.Is(err, session.ErrInterrupted) || sess.Closed() {
		t.Fatalf("turn 3 expected soft ErrInterrupted, got %v (closed=%v)", err, sess.Closed())
	}

	<-lateHostDone
	time.Sleep(80 * time.Millisecond)

	// Turn 4: trigger escaped resolver from Turn 2 and inspect state.
	res, err := sess.Submit(context.Background(), session.Request{
		Code: `
			globalThis.zombieRes("wake");
			await new Promise(r => setTimeout(r, 15));
			({ priorFired, abortedFired, zombieAwait, zombieHost })
		`,
	})
	if err != nil {
		t.Fatalf("turn 4 failed: %v", err)
	}
	want := map[string]any{
		"priorFired":   int64(1),
		"abortedFired": int64(0),
		"zombieAwait":  false,
		"zombieHost":   false,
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
