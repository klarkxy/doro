package moengine

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moejs"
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
	r.loop.RunWithScope(scope.scopeID, func(vm *moejs.Runtime) {
		defer close(done)
		_, _ = runLoopScript(vm, `new Promise(() => {}).then(() => 1); exit(7)`)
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
		loop.RunWithScope(1, func(*moejs.Runtime) {
			close(holding)
			<-release
			// Each peer finishes within grace, their sum exceeds it.
			for range 4 {
				loop.enqueueAwaitJob(func(*moejs.Runtime) { time.Sleep(40 * time.Millisecond) })
			}
			loop.enqueueAwaitJob(func(*moejs.Runtime) { close(drained) })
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

	// Fire a scoped timeout for turn 2 right as its await observer delivers,
	// while turn 1's peer reaction chain is sharing the microtask drain.
	fired := false
	if err := r.loop.RunSync(func(*moejs.Runtime) {
		r.loop.onAwaitObserver = func(scope int64) {
			if !fired && scope == 2 {
				fired = true
				r.loop.onAwaitObserver = nil
				r.getScope(2).beginInterrupt(context.DeadlineExceeded)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err = r.Eval(ctx, `
		var waiting;
		waiting = (async () => {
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
					hosts := r.loop.execScope.hosts
					if hosts == nil || !hosts.timed || !hosts.deadline.Equal(want) {
						t.Errorf("execScope.hosts=%+v, want deadline %v", hosts, want)
					}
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
