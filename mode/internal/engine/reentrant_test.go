package engine

import (
	"context"
	"errors"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"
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
