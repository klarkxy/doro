package moengine

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moejs"
	"github.com/klarkxy/doro/mode/internal/modules"
)

func mustEval(t *testing.T, r *Runtime, code string, inputs map[string]any) ExecResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := r.Eval(ctx, code, inputs)
	if err != nil {
		t.Fatalf("Eval(%q) failed: %v", code, err)
	}
	return res
}

func TestRuntimeLifecycle_PureGoNoJIT(t *testing.T) {
	if moejs.JITEnabled() {
		t.Fatalf("moejs.JITEnabled() = true; Doro must run MoeJS pure Go interpreter without -tags moejs_jit")
	}
}

func TestRuntimeLifecycle_RepeatedOpenClose(t *testing.T) {
	baseGoroutines := runtime.NumGoroutine()

	for i := range 20 {
		r, err := NewRuntime(RuntimeOptions{})
		if err != nil {
			t.Fatalf("iter %d NewRuntime: %v", i, err)
		}

		res := mustEval(t, r, `let n = inputs.seed; n * 2`, map[string]any{"seed": i + 1})
		if res.Value != int64((i+1)*2) {
			r.Close()
			t.Fatalf("iter %d got %#v, want %d", i, res.Value, (i+1)*2)
		}

		// Schedule a timer and ensure Close cleans it up promptly without hanging.
		_ = mustEval(t, r, `setTimeout(() => { n += 100; }, 5000); console.log("iter", n); n`, nil)
		if logs := r.Logs(); len(logs) != 1 || !strings.Contains(logs[0].Message, fmt.Sprintf("iter %d", i+1)) {
			r.Close()
			t.Fatalf("iter %d unexpected logs: %+v", i, logs)
		}

		if exited := r.CloseTimeout(2 * time.Second); !exited {
			t.Fatalf("iter %d CloseTimeout did not exit cleanly", i)
		}
		// Repeated Close must be idempotent.
		r.Close()

		// Eval after Close must return ErrRuntimeClosed.
		if _, err := r.Eval(context.Background(), `1 + 1`, nil); !errors.Is(err, ErrRuntimeClosed) {
			t.Fatalf("iter %d Eval after Close = %v, want ErrRuntimeClosed", i, err)
		}
		if act := r.Activity(); act.State != "stopped" {
			t.Fatalf("iter %d Activity.State = %q, want stopped", i, act.State)
		}
	}

	// Allow runtime scheduler a brief moment to reap exited EventLoop goroutines.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseGoroutines+6 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if cur := runtime.NumGoroutine(); cur > baseGoroutines+12 {
		t.Fatalf("goroutine leak suspected after 20 open/close cycles: before=%d after=%d", baseGoroutines, cur)
	}
}

func TestRuntimeLifecycle_ConcurrentIndependentWindows(t *testing.T) {
	const workers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			r, err := NewRuntime(RuntimeOptions{})
			if err != nil {
				errCh <- fmt.Errorf("worker %d NewRuntime: %w", id, err)
				return
			}
			defer r.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			// Mutate an intrinsic per window to verify MutableIntrinsics isolation.
			if _, err := r.Eval(ctx, fmt.Sprintf(`Object.prototype.__winTag = "win-%d"; const myId = %d; let count = 0;`, id, id), nil); err != nil {
				errCh <- fmt.Errorf("worker %d init: %w", id, err)
				return
			}
			for step := range 5 {
				res, err := r.Eval(ctx, fmt.Sprintf(`count += %d; await sleep(1); ({ id: myId, tag: ({}).__winTag, count })`, step+1), nil)
				if err != nil {
					errCh <- fmt.Errorf("worker %d step %d: %w", id, step, err)
					return
				}
				m, ok := res.Value.(map[string]any)
				if !ok {
					errCh <- fmt.Errorf("worker %d step %d unexpected result %#v", id, step, res.Value)
					return
				}
				wantTag := fmt.Sprintf("win-%d", id)
				if m["tag"] != wantTag || m["id"] != int64(id) {
					errCh <- fmt.Errorf("worker %d isolation breach: got %+v", id, m)
					return
				}
			}
		}(w)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestRuntimeLifecycle_MultiTurnStatePersistence(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("mathx", map[string]any{
		"add": NewSyncFunc("mathx.add", func(_ context.Context, args []any) (any, error) {
			return args[0].(int64) + args[1].(int64), nil
		}),
		"asyncDouble": NewFunc("mathx.asyncDouble", func(_ context.Context, args []any) (any, error) {
			return args[0].(int64) * 2, nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}
	if err := reg.RegisterSource("/node_modules/greet.js", []byte(`exports.hello = name => "hi " + name;`)); err != nil {
		t.Fatalf("RegisterSource: %v", err)
	}

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	// Turn 1: let / const / var / function / class declarations persist.
	r1 := mustEval(t, r, `
		let counter = 10;
		const factor = 3;
		var label = "v1";
		function inc(n) { counter += n; return counter; }
		class Box { constructor(v) { this.v = v; } }
		inc(5)
	`, nil)
	if r1.Value != int64(15) || r1.TurnSeq != 1 || r1.ResultRef != "_1" {
		t.Fatalf("turn 1: got %+v", r1)
	}

	// Turn 2: verify history slots (_, _1), const immutability, function & class persistence.
	r2 := mustEval(t, r, `
		const box = new Box(_ + _1);
		let constBlocked = false;
		try { factor = 99; } catch (e) { constBlocked = e instanceof TypeError; }
		({ total: box.v, label, constBlocked, next: inc(2) })
	`, nil)
	m := r2.Value.(map[string]any)
	if m["total"] != int64(30) || m["label"] != "v1" || m["constBlocked"] != true || m["next"] != int64(17) {
		t.Fatalf("turn 2 unexpected: %+v", m)
	}

	// Turn 3: native & CommonJS modules + async HostFunc + inputs HostFunc.
	r3 := mustEval(t, r, `
		const mx = require("mathx");
		const gr = require("greet");
		const sum = mx.add(counter, inputs.bonus);
		const doubled = await mx.asyncDouble(sum);
		const tag = await inputs.tag(gr.hello("doro"));
		({ doubled, tag })
	`, map[string]any{
		"bonus": 3,
		"tag": NewFunc("tag", func(_ context.Context, args []any) (any, error) {
			return "[" + args[0].(string) + "]", nil
		}),
	})
	m3 := r3.Value.(map[string]any)
	if m3["doubled"] != int64(40) || m3["tag"] != "[hi doro]" {
		t.Fatalf("turn 3 unexpected: %+v", m3)
	}

	// Turn 4: InspectBindings + RestoreBinding into a fresh window.
	snaps, err := r.InspectBindings(SnapshotOptions{})
	if err != nil {
		t.Fatalf("InspectBindings: %v", err)
	}
	foundCounter := false
	for _, s := range snaps {
		if s.Name == "counter" && s.Restorable && string(s.ValueJSON) == "17" {
			foundCounter = true
		}
	}
	if !foundCounter {
		t.Fatalf("expected restorable binding counter=17 in snapshots: %+v", snaps)
	}

	rFresh, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime fresh: %v", err)
	}
	defer rFresh.Close()
	if err := rFresh.RestoreBinding("restored", []byte(`{"ok":true,"n":42}`), true); err != nil {
		t.Fatalf("RestoreBinding: %v", err)
	}
	gotRestored := mustEval(t, rFresh, `restored.n`, nil)
	if gotRestored.Value != int64(42) {
		t.Fatalf("restored.n = %#v, want 42", gotRestored.Value)
	}
}

func TestRuntimeLifecycle_RecoveryAfterJSException(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	mustEval(t, r, `let alive = 1;`, nil)

	// 1. Syntax error & wrapper boundary escape attempt.
	if _, err := r.Eval(ctx, `}); evil(); (async function(){`, nil); err == nil {
		t.Fatalf("expected wrapper escape syntax error")
	} else {
		var ev *EvalError
		if !errors.As(err, &ev) || ev.Kind != ErrKindSyntax {
			t.Fatalf("wrapper escape error = %v, want SyntaxError", err)
		}
	}

	// 2. Thrown JS error & _error recording.
	if _, err := r.Eval(ctx, `throw new TypeError("boom-sync")`, nil); err == nil {
		t.Fatalf("expected runtime error")
	} else {
		var ev *EvalError
		if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime || !strings.Contains(ev.Message, "boom-sync") {
			t.Fatalf("thrown error = %v, want RuntimeError(boom-sync)", err)
		}
	}
	if got := mustEval(t, r, `_error instanceof TypeError && _error.message === "boom-sync"`, nil); got.Value != true {
		t.Fatalf("_error check after throw = %#v, want true", got.Value)
	}

	// 3. Rejected Promise.
	if _, err := r.Eval(ctx, `await Promise.reject(new Error("boom-async"))`, nil); err == nil {
		t.Fatalf("expected rejected promise error")
	} else {
		var ev *EvalError
		if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime || !strings.Contains(ev.Message, "boom-async") {
			t.Fatalf("rejected promise error = %v, want RuntimeError(boom-async)", err)
		}
	}

	// 4. GoError constructor & instanceof compatibility.
	if got := mustEval(t, r, `const ge = new GoError("host-msg"); ge instanceof GoError && ge instanceof Error && ge.name === "GoError"`, nil); got.Value != true {
		t.Fatalf("GoError check = %#v, want true", got.Value)
	}

	// 5. Stack overflow recovery + custom small MaxCallStackSize.
	if _, err := r.Eval(ctx, `function inf(){ return inf() + 1 } inf()`, nil); err == nil {
		t.Fatalf("expected stack overflow error")
	} else {
		var ev *EvalError
		if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime {
			t.Fatalf("stack overflow error = %v, want ErrKindRuntime", err)
		}
		if len(ev.Stack) != stackHeadFrameCount+1+stackTailFrameCount {
			t.Fatalf("stack overflow collapsed frames = %d, want %d", len(ev.Stack), stackHeadFrameCount+1+stackTailFrameCount)
		}
	}

	rSmall, err := NewRuntime(RuntimeOptions{MaxCallStackSize: 16})
	if err != nil {
		t.Fatalf("NewRuntime small stack: %v", err)
	}
	defer rSmall.Close()
	if _, err := rSmall.Eval(ctx, `function d(n){ return n <= 0 ? 0 : d(n - 1) + 1 } d(30)`, nil); err == nil {
		t.Fatalf("expected small stack overflow")
	}
	if got := mustEval(t, rSmall, `d(5)`, nil); got.Value != int64(5) {
		t.Fatalf("small stack recovery = %#v, want 5", got.Value)
	}

	// 6. Soft interrupt on tight CPU spin (synchronized via sync host callback
	// so the spin is guaranteed running before cancellation) recovers cleanly.
	spinReady := make(chan struct{})
	spinCtx, spinCancel := context.WithCancel(context.Background())
	defer spinCancel()
	go func() {
		<-spinReady
		spinCancel()
	}()
	readyFn := NewSyncFunc("ready", func(_ context.Context, _ []any) (any, error) {
		close(spinReady)
		return nil, nil
	})
	if _, err := r.Eval(spinCtx, `inputs.ready(); while (true) {}`, map[string]any{"ready": readyFn}); err == nil {
		t.Fatalf("expected interrupted error for infinite loop")
	} else {
		var ev *EvalError
		if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted || !ev.Started || ev.Stuck {
			t.Fatalf("infinite loop interrupt = %+v, want Started=true Stuck=false InterruptedError", err)
		}
	}

	// 7. exit(code) signals clean ExitRequested and leaves runtime healthy.
	exitRes := mustEval(t, r, `exit(7); alive = 999;`, nil)
	if !exitRes.ExitRequested || exitRes.ExitCode != 7 {
		t.Fatalf("exit(7) = %+v, want ExitRequested=true ExitCode=7", exitRes)
	}

	// 8. Window state survived every failure cleanly.
	if got := mustEval(t, r, `alive + 41`, nil); got.Value != int64(42) {
		t.Fatalf("post-recovery alive + 41 = %#v, want 42", got.Value)
	}
}

func TestRuntimeLifecycle_ShutdownAndCancelRaceSafety(t *testing.T) {
	for round := range 8 {
		r, err := NewRuntime(RuntimeOptions{})
		if err != nil {
			t.Fatalf("round %d NewRuntime: %v", round, err)
		}

		hostStarted := make(chan struct{})
		hostExited := make(chan error, 1)
		slowHost := NewFunc("slow", func(ctx context.Context, _ []any) (any, error) {
			close(hostStarted)
			select {
			case <-ctx.Done():
				hostExited <- ctx.Err()
				return nil, ctx.Err()
			case <-time.After(5 * time.Second):
				hostExited <- nil
				return "done", nil
			}
		})

		evalCtx, evalCancel := context.WithTimeout(context.Background(), 2*time.Second)
		evalErrCh := make(chan error, 1)
		go func() {
			_, evalErr := r.Eval(evalCtx, `setInterval(() => {}, 5); await inputs.slow()`, map[string]any{"slow": slowHost})
			evalErrCh <- evalErr
		}()

		select {
		case <-hostStarted:
		case <-time.After(2 * time.Second):
			evalCancel()
			r.Close()
			t.Fatalf("round %d: slow host call did not start in time", round)
		}

		var closedCleanly bool
		if round%2 == 0 {
			evalCancel()
			closedCleanly = r.CloseTimeout(2 * time.Second)
		} else {
			closedCleanly = r.CloseTimeout(2 * time.Second)
			evalCancel()
		}
		if !closedCleanly {
			t.Fatalf("round %d: CloseTimeout returned false", round)
		}

		select {
		case hErr := <-hostExited:
			if hErr == nil {
				t.Fatalf("round %d: expected canceled host error, got nil", round)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("round %d: slow host goroutine did not observe cancellation", round)
		}

		select {
		case evalErr := <-evalErrCh:
			if evalErr == nil {
				t.Fatalf("round %d: expected canceled/closed eval error, got nil", round)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("round %d: Eval did not return after Close", round)
		}
	}
}

// TestRuntimeLifecycle_MemoryLimitMeasurementAndRebase verifies MoeJS's MemoryLimit
// measurement and paced RebaseAllocation semantics:
//
// IMPORTANT: MoeJS Options.MemoryLimit is an approximate engine-accounted JS heap
// and allocation budget (paced live-object graph walk via RebaseAllocation +
// AddLiveRoots plus per-allocation byte accounting). It is NOT a hard OS or Go
// process RSS cap.
func TestRuntimeLifecycle_MemoryLimitMeasurementAndRebase(t *testing.T) {
	const limit = 2 * 1024 * 1024 // 2 MiB engine-accounted JS budget

	r, err := NewRuntime(RuntimeOptions{
		MemoryLimit: limit,
	})
	if err != nil {
		t.Fatalf("NewRuntime(MemoryLimit): %v", err)
	}
	defer r.Close()

	// 1. Transient garbage across many turns should NOT trip MemoryLimit because
	// MoeJS's paced RebaseAllocation measures only retained live objects.
	for i := range 25 {
		res := mustEval(t, r, `
			let tmp = [];
			for (let j = 0; j < 200; j++) {
				tmp.push("transient-" + j + "-" + "x".repeat(512));
			}
			tmp.length
		`, nil)
		if res.Value != int64(200) {
			t.Fatalf("transient turn %d got %#v, want 200", i, res.Value)
		}
	}

	st, err := r.Stats()
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if st.AllocatedBytes <= 0 {
		t.Fatalf("expected positive engine-accounted AllocatedBytes with MemoryLimit set, got %+v", st)
	}
	if st.MemoryLimitHits != 0 {
		t.Fatalf("transient garbage should not trip MemoryLimit after rebase, got hits=%d live=%d alloc=%d",
			st.MemoryLimitHits, st.LiveBytes, st.AllocatedBytes)
	}

	// 2. Genuinely retained allocations exceeding MemoryLimit MUST trip ErrMemoryLimit.
	// Hold the allocation in a local closure so once the turn unwinds and the runtime
	// resets its request allocation budget, the heap drops back below limit.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = r.Eval(ctx, `
		(() => {
			const retained = [];
			for (let i = 0; i < 4000; i++) {
				retained.push("keep-" + i + "-" + "A".repeat(1024));
			}
			return retained.length;
		})()
	`, nil)
	if err == nil {
		t.Fatalf("expected MemoryLimit error for retained allocation > %d bytes", limit)
	}
	if !errors.Is(err, moejs.ErrMemoryLimit) {
		t.Fatalf("expected errors.Is(err, moejs.ErrMemoryLimit), got %v", err)
	}
	var memErr *moejs.MemoryLimitError
	if !errors.As(err, &memErr) || memErr.Limit != limit {
		t.Fatalf("expected *moejs.MemoryLimitError(Limit=%d), got %v", limit, err)
	}

	// 3. Verify MemoryLimitHits recorded and subsequent turns succeed once the
	// unwound turn's retained allocations are no longer reachable.
	stAfter, err := r.Stats()
	if err != nil {
		t.Fatalf("Stats after hit: %v", err)
	}
	if stAfter.MemoryLimitHits < 1 {
		t.Fatalf("expected MemoryLimitHits >= 1, got %+v", stAfter)
	}
	if res := mustEval(t, r, `40 + 2`, nil); res.Value != int64(42) {
		t.Fatalf("subsequent turn after MemoryLimit recovery = %#v, want 42", res.Value)
	}
}

func TestRuntimeLifecycle_CrossTurnExitDoesNotInterruptSettlingTurn(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	turnAReady := make(chan struct{})
	readyFn := NewSyncFunc("ready", func(_ context.Context, _ []any) (any, error) {
		close(turnAReady)
		return nil, nil
	})

	type turnOut struct {
		res ExecResult
		err error
	}
	turnACh := make(chan turnOut, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		res, evalErr := r.Eval(ctx, `
			let release;
			const shared = new Promise(res => { release = res; });
			shared.then(() => { exit(7); });
			inputs.ready();
			await new Promise(() => {});
		`, map[string]any{"ready": readyFn})
		turnACh <- turnOut{res: res, err: evalErr}
	}()

	<-turnAReady

	// Turn B resolves Turn A's shared Promise (triggering Turn A's exit(7) callback)
	// and must still complete cleanly with 42 instead of receiving Turn A's interrupt.
	resB := mustEval(t, r, `release(); 42`, nil)
	if resB.Value != int64(42) {
		t.Fatalf("Turn B got %+v, want Value=42", resB)
	}

	outA := <-turnACh
	if outA.err != nil {
		t.Fatalf("Turn A err = %v, want clean exit(7)", outA.err)
	}
	if !outA.res.ExitRequested || outA.res.ExitCode != 7 {
		t.Fatalf("Turn A = %+v, want ExitRequested=true ExitCode=7", outA.res)
	}
}

func TestRuntimeLifecycle_ReviewEdgeCases(t *testing.T) {
	// 1. Reentrant Eval from loop goroutine returns ErrLoopReentrant without deadlocking.
	var reentrantErr error
	var rRe *Runtime
	rRe, err := NewRuntime(RuntimeOptions{
		OnConsole: func(ConsoleEntry) {
			_, reentrantErr = rRe.Eval(context.Background(), `1`, nil)
		},
	})
	if err != nil {
		t.Fatalf("NewRuntime reentrant: %v", err)
	}
	mustEval(t, rRe, `console.log("hi"); 1`, nil)
	rRe.Close()
	if !errors.Is(reentrantErr, ErrLoopReentrant) {
		t.Fatalf("reentrant Eval err = %v, want ErrLoopReentrant", reentrantErr)
	}

	// 2. Direct Loop().Interrupt preserves EvalError.Started = true.
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	startedCh := make(chan struct{})
	go func() {
		<-startedCh
		r.Loop().Interrupt(context.Canceled)
	}()
	markReady := NewSyncFunc("markReady", func(_ context.Context, _ []any) (any, error) {
		close(startedCh)
		return nil, nil
	})
	_, err = r.Eval(context.Background(), `globalThis.changed = 1; inputs.markReady(); while (true) {}`, map[string]any{"markReady": markReady})
	var ev *EvalError
	if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted || !ev.Started {
		t.Fatalf("direct loop interrupt = %+v, want ErrKindInterrupted with Started=true", err)
	}

	// 3. Rejected plain object with stack getter must NOT invoke getter during tracking.
	if got := mustEval(t, r, `let reads = 0; Promise.reject({get stack(){ reads++; return ""; }}).catch(() => {}); reads`, nil); got.Value != int64(0) {
		t.Fatalf("stack getter reads = %#v, want 0", got.Value)
	}

	// 4. Multiline error message containing fake "at ..." lines must not spoof stack frames.
	_, err = r.Eval(context.Background(), `throw new Error("failed\n    at spoofed (other.js:77:9)")`, nil)
	if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime {
		t.Fatalf("multiline error = %v, want ErrKindRuntime", err)
	}
	if ev.Filename == "other.js" || (len(ev.Stack) > 0 && ev.Stack[0].Filename == "other.js") {
		t.Fatalf("multiline message spoofed stack: filename=%q stack=%+v", ev.Filename, ev.Stack)
	}

	// 5. Bounded dir() on large TypedArray and help() on loaded native module functions.
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("fs", map[string]any{
		"read": NewHostFunc(HostFuncOptions{
			Name:        "fs.read",
			Description: "read(path) reads a file",
			Sync:        true,
		}, func(_ context.Context, _ []any) (any, error) { return "ok", nil }),
	}); err != nil {
		t.Fatalf("RegisterNative fs: %v", err)
	}
	rMod, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime mod: %v", err)
	}
	defer rMod.Close()

	helpStr := mustEval(t, rMod, `help(require("fs").read)`, nil).Value.(string)
	if !strings.Contains(helpStr, "read(path) reads a file") {
		t.Fatalf("help(require('fs').read) = %q, missing host description", helpStr)
	}
	dirRes := mustEval(t, rMod, `dir(new Uint8Array(1024 * 1024)).length`, nil)
	if dirRes.Value != int64(maxDirItems+1) {
		t.Fatalf("dir(large Uint8Array).length = %#v, want %d", dirRes.Value, maxDirItems+1)
	}
	// Verify readOwnPropKeys also uses the bounded ClassTypedArray fast path.
	mustEval(t, rMod, `globalThis.__bigTA = new Uint8Array(1024 * 1024); 1`, nil)
	var gotKeys, gotTotal int
	var gotOK bool
	if err := rMod.Loop().RunSync(func(vm *moejs.Runtime) {
		v := getGlobal(vm.Realm(), "__bigTA")
		keys, total, ok := rMod.safeOwnPropKeys(vm, v.AsObject(), maxHelpItems)
		gotKeys, gotTotal, gotOK = len(keys), total, ok
	}); err != nil {
		t.Fatalf("RunSync safeOwnPropKeys: %v", err)
	}
	if !gotOK || gotKeys != maxHelpItems || gotTotal != 1024*1024 {
		t.Fatalf("safeOwnPropKeys(bigTA) = (len=%d, total=%d, ok=%v), want (%d, %d, true)",
			gotKeys, gotTotal, gotOK, maxHelpItems, 1024*1024)
	}
}
