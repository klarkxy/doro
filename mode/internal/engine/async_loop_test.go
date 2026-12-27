package engine

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dop251/goja"
)

func TestExitRetiresSubscriptionsBeforePublishing(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	scope := &evalScope{scopeID: 1, hosts: &hostLifetime{}}
	// Simulate the waiting caller returning as soon as exit publishes.
	scope.onExitFunc = func(int) { r.loop.LeaveScope(scope.scopeID) }
	r.registerScope(scope)
	r.loop.EnterScope(scope.scopeID, scope.hosts)
	done := make(chan struct{})
	r.loop.RunWithScope(scope.scopeID, func(vm *goja.Runtime) {
		defer close(done)
		_, _ = vm.RunString(`new Promise(() => {}).then(() => 1); exit(7)`)
	})
	<-done
	r.loop.mu.Lock()
	defer r.loop.mu.Unlock()
	if !scope.exitRequested.Load() || r.loop.pendingReactions != 0 || !scope.hosts.stopped.Load() {
		t.Fatalf("exit=%t pending=%d stopped=%t", scope.exitRequested.Load(), r.loop.pendingReactions, scope.hosts.stopped.Load())
	}
}

func TestInterruptBarrierPrecedesQueuedAwaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		loop := NewEventLoop(EventLoopConfig{})
		defer loop.Terminate()
		holding, release, drained := make(chan struct{}), make(chan struct{}), make(chan struct{})
		loop.RunWithScope(1, func(*goja.Runtime) {
			close(holding)
			<-release
			// Each peer finishes within grace, their sum exceeds it.
			for range 4 {
				loop.awaitJobs = append(loop.awaitJobs, func(*goja.Runtime) { time.Sleep(40 * time.Millisecond) })
			}
			loop.awaitJobs = append(loop.awaitJobs, func(*goja.Runtime) { close(drained) })
		})
		<-holding
		tok := loop.BeginInterruptForScope(1, context.Canceled)
		result := make(chan bool, 1)
		go func() { result <- loop.EndInterrupt(tok, 100*time.Millisecond) }()
		synctest.Wait()
		close(release)
		if !<-result {
			t.Error("responsive loop reported stuck behind peer continuations")
		}
		<-drained
	})
}

// Run the watcher exactly after goja selects the await observer, before
// its first instruction. The rest of the current job queue includes a peer.
type interruptOnResume struct {
	*loopAsyncTracker
	fire func()
}

func (t *interruptOnResume) Resumed(v any) {
	t.loopAsyncTracker.Resumed(v)
	if t.fire != nil && t.l.CurrentExecScope() == 2 {
		fire := t.fire
		t.fire = nil
		fire()
	}
}

func TestTimeoutDuringAwaitObserverPreservesPeer(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	mustEval(t, r, `
		let release;
		const shared = new Promise(r => { release = r }), seen = [];
		const peer = shared.then(v => v + "1").then(v => v + "2");`, nil)
	r.loop.RunOnLoop(func(vm *goja.Runtime) {
		vm.SetAsyncContextTracker(&interruptOnResume{&loopAsyncTracker{r.loop}, func() {
			r.getScope(2).beginInterrupt(context.DeadlineExceeded)
		}})
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err = r.Eval(ctx, `
		const waiting = (async () => {
			try { await shared; seen.push("late") } finally { seen.push("finally") }
		})();
		release("ok");
		await waiting`, nil)
	var ev *EvalError
	if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted || ev.Stuck || ctx.Err() != nil {
		t.Fatalf("expected a scoped timeout during the observer, got %v", err)
	}
	got := mustEval(t, r, `
		const result = await Promise.race([peer, sleep(25).then(() => "lost")]);
		[result,...seen].join("|")`, nil)
	if got.Value != "ok12" {
		t.Fatalf("lost peer or late continuation: %v", got.Value)
	}
}

// Turn one wakes the loop. Turn two registers a subscriber and owns any
// host work it starts. Turn three only consumes the resulting value.
func TestSubscriberThenableUsesRegisteringScope(t *testing.T) {
	for _, body := range []string{
		`Promise.resolve({then(resolve){resolve(inputs.work())}})`,
		`({then(resolve){resolve(inputs.work())}})`,
		`new Promise(resolve => resolve({then(next){next(inputs.work())}}))`,
	} {
		t.Run(body, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, err := NewRuntime(RuntimeOptions{})
				if err != nil {
					t.Fatal(err)
				}
				defer r.Close()
				first, cancelFirst := context.WithTimeout(t.Context(), time.Minute)
				defer cancelFirst()
				_, err = r.Eval(first, `const source = sleep(10);`, nil)
				if err != nil {
					t.Fatal(err)
				}
				second, cancelSecond := context.WithTimeout(t.Context(), 2*time.Minute)
				defer cancelSecond()
				want, _ := second.Deadline()
				calls := 0
				work := NewHostFunc(HostFuncOptions{Name: "work", CaptureContext: func(ctx context.Context) context.Context {
					calls++
					if d, ok := ctx.Deadline(); !ok || !d.Equal(want) || !IsBackgroundHostCall(ctx) || r.loop.CurrentExecScope() != 2 {
						t.Errorf("dispatch scope=%d background=%t deadline=%v, want scope 2 background and %v", r.loop.CurrentExecScope(), IsBackgroundHostCall(ctx), d, want)
					}
					return ctx
				}}, func(context.Context, []any) (any, error) {
					return HostResult{Value: 42, SourceWarning: &SourceWarning{Source: "work", Reason: "limit"}}, nil
				})
				_, err = r.Eval(second, `const saved = source.then(() => `+body+`);`, map[string]any{"work": work})
				if err != nil {
					t.Fatal(err)
				}
				cancelFirst()
				cancelSecond()
				third, cancelThird := context.WithTimeout(t.Context(), time.Second)
				defer cancelThird()
				got, err := r.Eval(third, "await saved", nil)
				if err != nil || got.Value != int64(42) || calls != 1 {
					t.Fatalf("value=%v calls=%d err=%v", got.Value, calls, err)
				}
			})
		})
	}
}

// Fire a scoped interrupt during the exact Grab() window inside
// markResolverScope() when pushAsyncScope temporarily clears runningScope=0
// and records markingScope=target. The interrupt must be buffered and delivered
// immediately upon restoring runningScope before user JS enters a busy loop.
type interruptOnNativeMarkerGrab struct {
	*loopAsyncTracker
	targetScope int64
	fired       bool
	fire        func()
}

func (t *interruptOnNativeMarkerGrab) Grab() any {
	sub := t.loopAsyncTracker.Grab()
	if !t.fired && t.l.markingResolver {
		t.l.mu.Lock()
		inWindow := t.l.runningScope == 0 && t.l.markingScope == t.targetScope
		t.l.mu.Unlock()
		if inWindow {
			t.fired = true
			t.fire()
		}
	}
	return sub
}

func TestInterruptDuringNativeMarkerRegistrationIsDelivered(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{InterruptGrace: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	mustEval(t, r, `
		let start;
		const shared = new Promise(r => { start = () => r("ok") });
		const peer = shared.then(v => v + "1").then(v => v + "2").then(v => v + "3");`, nil)

	tracker := &interruptOnNativeMarkerGrab{
		loopAsyncTracker: &loopAsyncTracker{r.loop},
		targetScope:      2,
		fire: func() {
			r.getScope(2).beginInterrupt(context.Canceled)
		},
	}
	r.loop.RunOnLoop(func(vm *goja.Runtime) {
		vm.SetAsyncContextTracker(tracker)
	})

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, err = r.Eval(ctx, `
		const task = eval("(async () => { await shared; while (true) {} })()");
		start();
		await task`, nil)
	if !tracker.fired {
		t.Fatal("expected hook to fire during markResolverScope() with runningScope=0 and markingScope=2")
	}
	var ev *EvalError
	if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted || ev.Stuck || ctx.Err() != nil {
		t.Fatalf("expected clean soft interrupt without stuck loop: err=%v ev=%+v", err, ev)
	}
	got := mustEval(t, r, `await peer`, nil)
	if got.Value != "ok123" {
		t.Fatalf("peer chain broken after deferred marker interrupt: %+v", got)
	}
}
