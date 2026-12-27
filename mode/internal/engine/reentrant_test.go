package engine

import (
	"context"
	"errors"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moejs"
)

func TestRuntime_ReentrantEvalSharedVMScopedLogsAndInputs(t *testing.T) {
	var (
		logMu sync.Mutex
		logs  []ConsoleEntry
	)
	var r *Runtime
	var err error
	r, err = NewRuntime(RuntimeOptions{
		OnConsole: func(entry ConsoleEntry) {
			logMu.Lock()
			logs = append(logs, entry)
			logMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	var inner1, inner2 ExecResult
	var seenScopes []int64
	var scopeMu sync.Mutex
	recordScope := func(seq int64) {
		scopeMu.Lock()
		seenScopes = append(seenScopes, seq)
		scopeMu.Unlock()
	}

	askFn := NewFunc("ask", func(ctx context.Context, args []any) (any, error) {
		var e error
		inner1, e = r.EvalWithOptions(ctx, `
			console.log("doro-1", inputs.tag);
			const y = x * 2;
			y
		`, map[string]any{"tag": "inner-1"}, EvalOptions{OnScopeStart: recordScope})
		if e != nil {
			return nil, e
		}
		inner2, e = r.EvalWithOptions(ctx, `
			console.log("doro-2", inputs.tag || "none");
			y
		`, nil, EvalOptions{OnScopeStart: recordScope})
		if e != nil {
			return nil, e
		}
		return inner2.Value, nil
	})

	outerRes, err := r.EvalWithOptions(context.Background(), `
		console.log("outer-before", inputs.tag);
		const x = 1;
		const ans = await inputs.ask("doro", "double x");
		console.log("outer-after", inputs.tag, ans);
		x + ans
	`, map[string]any{"tag": "outer", "ask": askFn}, EvalOptions{OnScopeStart: recordScope})
	if err != nil {
		t.Fatalf("outer EvalWithOptions failed: %v", err)
	}

	if !outerRes.HasResult || outerRes.Value != int64(3) || outerRes.TurnSeq != 1 {
		t.Fatalf("outerRes = %+v, want TurnSeq=1 Value=3", outerRes)
	}
	if inner1.TurnSeq != 2 || inner1.Value != int64(2) {
		t.Fatalf("inner1 = %+v, want TurnSeq=2 Value=2", inner1)
	}
	if inner2.TurnSeq != 3 || inner2.Value != int64(2) {
		t.Fatalf("inner2 = %+v, want TurnSeq=3 Value=2", inner2)
	}
	if !reflect.DeepEqual(seenScopes, []int64{1, 2, 3}) {
		t.Fatalf("OnScopeStart order = %v, want [1 2 3]", seenScopes)
	}

	// Verify every console entry received exact foreground scope attribution.
	logMu.Lock()
	gotLogs := append([]ConsoleEntry(nil), logs...)
	logMu.Unlock()
	wantLogs := []ConsoleEntry{
		{Level: "log", Message: "outer-before outer", Scope: 1, Background: false},
		{Level: "log", Message: "doro-1 inner-1", Scope: 2, Background: false},
		{Level: "log", Message: "doro-2 none", Scope: 3, Background: false},
		{Level: "log", Message: "outer-after outer 2", Scope: 1, Background: false},
	}
	if !reflect.DeepEqual(gotLogs, wantLogs) {
		t.Fatalf("console logs = %+v\nwant:          %+v", gotLogs, wantLogs)
	}
}

func TestRuntime_PostAwaitContinuationInterruptibleAndConcurrentNestedCancel(t *testing.T) {
	runtime.GC()
	baseline := runtime.NumGoroutine()

	r, err := NewRuntime(RuntimeOptions{InterruptGrace: 150 * time.Millisecond})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}

	// 1. Concurrent outer+inner cancel while inner spins in while(true){} -> both unwind cleanly.
	enteredInner := make(chan struct{})
	innerErrCh := make(chan error, 1)

	mark := NewSyncFunc("mark", func(context.Context, []any) (any, error) {
		close(enteredInner)
		return nil, nil
	})
	askFn := NewFunc("ask", func(ctx context.Context, _ []any) (any, error) {
		_, innerErr := r.Eval(ctx, `inputs.mark(); while (true) {}`, map[string]any{"mark": mark})
		innerErrCh <- innerErr
		return nil, innerErr
	})

	outerCtx, outerCancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var outerErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, outerErr = r.Eval(outerCtx, `const outerKept = 123; await inputs.ask()`, map[string]any{"ask": askFn})
	}()

	select {
	case <-enteredInner:
	case <-time.After(3 * time.Second):
		t.Fatalf("inner loop never started")
	}
	outerCancel()
	wg.Wait()

	innerErr := <-innerErrCh
	var evOuter, evInner *EvalError
	if !errors.As(outerErr, &evOuter) || evOuter.Kind != ErrKindInterrupted || evOuter.Stuck {
		t.Fatalf("outerErr = %v (ev=%+v), want non-stuck ErrKindInterrupted", outerErr, evOuter)
	}
	if !errors.As(innerErr, &evInner) || evInner.Kind != ErrKindInterrupted || evInner.Stuck {
		t.Fatalf("innerErr = %v (ev=%+v), want non-stuck ErrKindInterrupted", innerErr, evInner)
	}

	// 2. Post-await continuation entering while(true){} is still interruptible via BeginInterruptForScope.
	postAwaitEntered := make(chan struct{})
	markPost := NewSyncFunc("markPost", func(context.Context, []any) (any, error) {
		close(postAwaitEntered)
		return nil, nil
	})
	postCtx, postCancel := context.WithCancel(context.Background())
	defer postCancel()
	go func() {
		<-postAwaitEntered
		postCancel()
	}()
	_, postErr := r.Eval(postCtx, `
		await new Promise(res => setTimeout(res, 10));
		inputs.markPost();
		while (true) {}
	`, map[string]any{"markPost": markPost})
	var evPost *EvalError
	if !errors.As(postErr, &evPost) || evPost.Kind != ErrKindInterrupted || evPost.Stuck {
		t.Fatalf("post-await spin err = %v (ev=%+v), want non-stuck ErrKindInterrupted", postErr, evPost)
	}

	if got := mustEval(t, r, `outerKept + 1`, nil).Value; got != int64(124) {
		t.Fatalf("post-interrupt eval = %#v, want 124", got)
	}

	r.Close()
	waitForGoroutines(t, baseline, 2)
}

func TestRuntime_CrossScopeSharedPromiseThenSoftInterrupt(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{InterruptGrace: 150 * time.Millisecond})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	slowGate := make(chan struct{})
	innerReady := make(chan struct{})
	cbEntered := make(chan struct{})
	var innerErr error

	slowHost := NewFunc("slowHost", func(ctx context.Context, _ []any) (any, error) {
		select {
		case <-slowGate:
			return "settled-by-A", nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	markInnerReady := NewSyncFunc("markInnerReady", func(context.Context, []any) (any, error) {
		close(innerReady)
		return nil, nil
	})
	markCb := NewSyncFunc("markCb", func(context.Context, []any) (any, error) {
		close(cbEntered)
		return nil, nil
	})
	askFn := NewFunc("ask", func(ctx context.Context, _ []any) (any, error) {
		innerCtx, innerCancel := context.WithCancel(ctx)
		defer innerCancel()
		go func() {
			<-cbEntered
			innerCancel()
		}()
		_, innerErr = r.Eval(innerCtx, `
			const p = globalThis.hp.then(() => {
				inputs.markCb();
				while (true) {}
			});
			inputs.markInnerReady();
			await p;
		`, map[string]any{"markCb": markCb, "markInnerReady": markInnerReady})
		return nil, innerErr
	})

	outerDone := make(chan struct{})
	var outerRes ExecResult
	var outerErr error
	go func() {
		defer close(outerDone)
		outerRes, outerErr = r.Eval(context.Background(), `
			const surviving = "ok";
			globalThis.hp = inputs.slowHost();
			let sibling = "";
			hp.then(v => v).then(v => { sibling = v });
			let caught = "";
			try {
				await inputs.ask();
			} catch (e) {
				caught = e.message;
			}
			({ surviving, caught })
		`, map[string]any{"slowHost": slowHost, "ask": askFn})
	}()

	select {
	case <-innerReady:
	case <-time.After(3 * time.Second):
		t.Fatalf("inner turn never attached .then")
	}
	close(slowGate)

	select {
	case <-outerDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("outer eval hung")
	}

	var evInner *EvalError
	if !errors.As(innerErr, &evInner) || evInner.Kind != ErrKindInterrupted || evInner.Stuck {
		t.Fatalf("innerErr = %v (ev=%+v), want non-stuck ErrKindInterrupted", innerErr, evInner)
	}
	if outerErr != nil {
		t.Fatalf("outer should have caught inner rejection cleanly, got err: %v", outerErr)
	}
	m, _ := outerRes.Value.(map[string]any)
	if m["surviving"] != "ok" || m["caught"] == "" {
		t.Fatalf("unexpected outer result: %#v", outerRes.Value)
	}
	if got := mustEval(t, r, `surviving + ":" + sibling`, nil).Value; got != "ok:settled-by-A" {
		t.Fatalf("runtime corrupted after cross-scope .then soft interrupt: %#v", got)
	}
}

func TestRuntime_CrossTurnSharedPromiseContinuationAttribution(t *testing.T) {
	var (
		logMu sync.Mutex
		logs  []ConsoleEntry
	)
	r, err := NewRuntime(RuntimeOptions{
		OnConsole: func(entry ConsoleEntry) {
			logMu.Lock()
			logs = append(logs, entry)
			logMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	afterStarted := make(chan struct{})
	afterCtxCanceled := make(chan bool, 1)

	afterTask := NewFunc("afterTask", func(ctx context.Context, _ []any) (any, error) {
		close(afterStarted)
		<-ctx.Done()
		afterCtxCanceled <- true
		return nil, ctx.Err()
	})
	doroAsk := NewFunc("doroAsk", func(ctx context.Context, _ []any) (any, error) {
		res, err := r.Eval(ctx, `
			var taskP = new Promise(res => setTimeout(() => res("from-inner-timer"), 25));
			"started"
		`, nil)
		if err != nil {
			return nil, err
		}
		return res.Value, nil
	})

	outerCtx, outerCancel := context.WithCancel(context.Background())
	defer outerCancel()

	go func() {
		<-afterStarted
		outerCancel()
	}()

	_, outerErr := r.Eval(outerCtx, `
		await inputs.doroAsk();
		const v = await taskP;
		console.log("outer-after-task", v);
		await inputs.afterTask();
	`, map[string]any{"doroAsk": doroAsk, "afterTask": afterTask})

	var ev *EvalError
	if !errors.As(outerErr, &ev) || ev.Kind != ErrKindInterrupted || ev.Stuck {
		t.Fatalf("outerErr = %v (ev=%+v), want non-stuck ErrKindInterrupted", outerErr, ev)
	}

	select {
	case canceled := <-afterCtxCanceled:
		if !canceled {
			t.Fatalf("afterTask ctx was not canceled by outer cancel")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("afterTask handler ctx was not bound to outer turn ctx")
	}

	logMu.Lock()
	gotLogs := append([]ConsoleEntry(nil), logs...)
	logMu.Unlock()
	wantLogs := []ConsoleEntry{
		{Level: "log", Message: "outer-after-task from-inner-timer", Scope: 1, Background: false},
	}
	if !reflect.DeepEqual(gotLogs, wantLogs) {
		t.Fatalf("cross-turn continuation console logs = %+v, want %+v", gotLogs, wantLogs)
	}
}

func TestRuntime_OnScopeStartCancelAndErrorTurnSeq(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	// 1. Cancel inside OnScopeStart -> Started:false, TurnSeq matches allocated seq, JS never runs.
	ctx, cancel := context.WithCancel(context.Background())
	var startedSeq int64
	res1, err1 := r.EvalWithOptions(ctx, `globalThis.shouldNotRun = true; 42`, nil, EvalOptions{
		OnScopeStart: func(seq int64) {
			startedSeq = seq
			cancel()
		},
	})
	var ev1 *EvalError
	if !errors.As(err1, &ev1) || ev1.Kind != ErrKindInterrupted || ev1.Started || ev1.TurnSeq != startedSeq || res1.TurnSeq != startedSeq {
		t.Fatalf("OnScopeStart cancel = (res:%+v, err:%v, ev:%+v), want Started=false TurnSeq=%d", res1, err1, ev1, startedSeq)
	}
	if got := mustEval(t, r, `typeof globalThis.shouldNotRun`, nil).Value; got != "undefined" {
		t.Fatalf("JS ran after OnScopeStart cancel: typeof shouldNotRun = %#v", got)
	}

	// 2. Syntax error carries allocated TurnSeq matching turn-N.js.
	resSyn, errSyn := r.Eval(context.Background(), `const = ;`, nil)
	var evSyn *EvalError
	if !errors.As(errSyn, &evSyn) || evSyn.Kind != ErrKindSyntax || evSyn.TurnSeq != 3 || resSyn.TurnSeq != 3 || evSyn.Filename != "turn-3.js" {
		t.Fatalf("syntax error = (res:%+v, ev:%+v), want TurnSeq=3 turn-3.js", resSyn, evSyn)
	}

	// 3. Runtime error carries allocated TurnSeq matching turn-N.js.
	resRun, errRun := r.Eval(context.Background(), `throw new Error("boom")`, nil)
	var evRun *EvalError
	if !errors.As(errRun, &evRun) || evRun.Kind != ErrKindRuntime || evRun.TurnSeq != 4 || resRun.TurnSeq != 4 {
		t.Fatalf("runtime error = (res:%+v, ev:%+v), want TurnSeq=4", resRun, evRun)
	}
}

func TestEventLoop_ScopeInterruptDoesNotBleedIntoQueuedJob(t *testing.T) {
	loop := NewEventLoop(EventLoopConfig{})
	defer loop.Terminate()

	entered1 := make(chan struct{})
	release1 := make(chan struct{})
	res2Ch := make(chan int64, 1)
	err2Ch := make(chan error, 1)

	loop.RunWithScope(1, func(vm *moejs.Runtime) {
		close(entered1)
		<-release1
		// Exit scope 1 without running any further JS bytecode (so the VM never consumes the pending interrupt).
	})

	<-entered1
	// Interrupt scope 1 while it is running on the loop, then queue scope 2 BEFORE EndInterrupt.
	tok := loop.BeginInterruptForScope(1, errors.New("scope-1-canceled"))
	loop.RunWithScope(2, func(vm *moejs.Runtime) {
		v, err := runLoopScript(vm, `1 + 1`)
		if err != nil {
			err2Ch <- err
			return
		}
		res2Ch <- int64(v.AsNumber())
	})
	close(release1)

	select {
	case err := <-err2Ch:
		t.Fatalf("unrelated scope 2 job was killed by stale scope 1 interrupt: %v", err)
	case got := <-res2Ch:
		if got != 2 {
			t.Fatalf("scope 2 got %d, want 2", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("scope 2 job timed out")
	}

	if !loop.EndInterrupt(tok, time.Second) {
		t.Fatalf("EndInterrupt barrier failed")
	}
}
