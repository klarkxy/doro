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
