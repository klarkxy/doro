package engine

import (
	"reflect"

	"github.com/dop251/goja"
)

const promiseReactionJS = `
  const PromiseCtor = Promise, promiseProto = Promise.prototype;
  const then = uncurryThis(promiseProto.then);
  const getProto = Object.getPrototypeOf, species = Symbol.species;
  const reactionGetter = uncurryThis(Object.prototype.__lookupGetter__);
  const speciesGetter = reactionGetter(PromiseCtor, species);
  function ordinaryPromise(p) {
    if (!isPromise(p) || getProto(p) !== promiseProto || hasOwn(p, "constructor")) return false;
    // Goja materializes descriptors via ordinary writes. A user-installed
    // Object.prototype setter must not run while selecting a reaction path.
    return hasOwn(promiseProto, "constructor") &&
      reactionGetter(promiseProto, "constructor") === undefined &&
      promiseProto.constructor === PromiseCtor &&
      hasOwn(PromiseCtor, species) && reactionGetter(PromiseCtor, species) === speciesGetter;
  }
  // Supply the standard defaults too: goja otherwise grabs a subscription
  // but never resumes its missing branch.
  const passValue = value => value, passError = reason => { throw reason };
  // Native species resolution happens after the registration context
  // exits. Place a scope marker before any jobs the callback can start.
  async function enterResolver() { await 0 }
  function nativeSubscriber(handler) {
    return protectReaction(value => {
      enterResolver();
      retainResolver();
      return handler(value);
    });
  }
  PromiseCtor.prototype.then = {
    then(onFulfilled, onRejected) {
      const ok = typeof onFulfilled === "function" ? onFulfilled : passValue;
      const fail = typeof onRejected === "function" ? onRejected : passError;
      if (!ordinaryPromise(this)) {
        // Leave observable constructor/species lookup and exotic resolvers
        // to native then. The resolver must receive the original value.
        return then(this, nativeSubscriber(ok), nativeSubscriber(fail));
      }
      let resolve, reject;
      const result = new PromiseCtor((r, j) => { resolve = r; reject = j });
      function subscriber(handler) {
        return protectReaction(value => {
          try { resolve(handler(value)) } catch (error) { reject(error) }
        }, true);
      }
      then(this, subscriber(ok), subscriber(fail));
      return result;
    }
  }.then;
`

type asyncScopeFrame struct {
	prevExec       asyncScope
	prevRunning    int64
	scope          int64
	nativeResolver bool
}

type promiseSubscription struct {
	asyncScope
	observer bool
	resolver bool
}

type loopAsyncTracker struct {
	l *EventLoop
}

func (t *loopAsyncTracker) Grab() any {
	l := t.l
	scope := asyncScope{id: l.CurrentExecScope(), hosts: l.execScope.hosts}
	l.mu.Lock()
	if scope.hosts != nil && !l.isScopeCanceledLocked(scope.id) {
		scope.hosts.reactions++
		l.pendingReactions++
	}
	l.mu.Unlock()
	sub := &promiseSubscription{asyncScope: scope}
	l.lastSubscription = sub
	return sub
}

func (t *loopAsyncTracker) Resumed(v any) {
	t.l.pushAsyncScope(v.(*promiseSubscription))
}

func (t *loopAsyncTracker) Exited() {
	t.l.popAsyncScope()
}

func (l *EventLoop) pushAsyncScope(sub *promiseSubscription) {
	scope := sub.asyncScope
	prevExec := l.execScope
	// Thenable jobs queued by this reaction have no tracker callbacks.
	// A peer can still be settling after its last subscription retires.
	if prevExec.id != scope.id {
		l.sharedBatch = true
	}
	l.execScope = scope
	l.mu.Lock()
	if scope.hosts != nil && scope.hosts.reactions > 0 {
		scope.hosts.reactions--
		l.pendingReactions--
	}
	prevRunning := l.runningScope
	l.runningScope = scope.id
	// These bootstrap continuations only record a scope or deliver a
	// completion. Interrupting them would discard unrelated reactions.
	// User handlers and actual await continuations stay interruptible.
	if sub.observer || sub.resolver {
		l.runningScope = 0
	}
	if prevRunning != l.runningScope {
		l.releaseScopeInterruptsLocked(prevRunning)
	}
	l.mu.Unlock()
	l.asyncStack = append(l.asyncStack, asyncScopeFrame{
		prevExec:       prevExec,
		prevRunning:    prevRunning,
		scope:          scope.id,
		nativeResolver: sub.resolver,
	})
}

func (l *EventLoop) popAsyncScope() {
	n := len(l.asyncStack)
	if n == 0 {
		return
	}
	top := l.asyncStack[n-1]
	l.asyncStack[n-1] = asyncScopeFrame{}
	l.asyncStack = l.asyncStack[:n-1]
	l.mu.Lock()
	// A custom capability's resolver runs after Exited. Keep its scope
	// until the next tracked job or the end of this goja drain.
	if top.nativeResolver {
		l.runningScope = top.scope
		l.mu.Unlock()
		return
	}
	l.execScope = top.prevExec
	l.runningScope = top.prevRunning
	if l.runningScope != top.scope {
		l.releaseScopeInterruptsLocked(top.scope)
		if l.selfInterruptedScope == top.scope {
			l.selfInterruptedScope = 0
			if len(l.activeInterrupts) == 0 && !l.closing && !l.closed {
				l.vm.ClearInterrupt()
			}
		}
	}
	l.mu.Unlock()
}

// A native Promise subscriber owns its resolver. Run consecutive callbacks
// of one turn in a single drain: synchronous then lookups precede siblings,
// while thenable calls wait until all those siblings have returned.
type reactionJob struct {
	scope  asyncScope
	invoke func(goja.FunctionCall) goja.Value
	value  goja.Value
}

func (l *EventLoop) runReactions(vm *goja.Runtime) {
	origin := l.reactionJobs[0].scope
	n := 1
	for n < len(l.reactionJobs) && l.reactionJobs[n].scope == origin {
		n++
	}
	batch := l.reactionJobs[:n]
	l.reactionJobs = l.reactionJobs[n:]
	defer clear(batch)
	l.withAsyncScope(origin, func() {
		drain, _ := goja.AssertFunction(vm.ToValue(func(goja.FunctionCall) goja.Value {
			for _, job := range batch {
				if l.currentScopeCanceled() {
					break
				}
				l.invokeReaction(job.invoke, goja.FunctionCall{This: goja.Undefined(), Arguments: []goja.Value{job.value}})
			}
			return goja.Undefined()
		}))
		if _, err := drain(goja.Undefined()); err != nil {
			panic(err)
		}
	})
}

// Only bootstrap closures cross this boundary. Calling the exported JS
// closure avoids recursively draining unrelated reactions in the same batch.
func (l *EventLoop) guardReaction(call goja.FunctionCall) goja.Value {
	invoke := call.Argument(0).Export().(func(goja.FunctionCall) goja.Value)
	owned := call.Argument(1).ToBoolean()
	return l.vm.ToValue(func(args goja.FunctionCall) goja.Value {
		if l.currentScopeCanceled() {
			if owned {
				return goja.Undefined()
			}
			return l.pendingPromise()
		}
		n := len(l.asyncStack)
		origin := l.execScope
		if owned && n != 0 && (l.asyncStack[n-1].prevExec != origin || len(l.reactionJobs) != 0) {
			value := args.Argument(0)
			l.reactionJobs = append(l.reactionJobs, reactionJob{scope: origin, invoke: invoke, value: value})
			return goja.Undefined()
		}
		if !owned && n != 0 {
			l.asyncStack[n-1].nativeResolver = true
		}
		return l.invokeReaction(invoke, args)
	})
}

func (l *EventLoop) invokeReaction(invoke func(goja.FunctionCall) goja.Value, args goja.FunctionCall) (result goja.Value) {
	defer func() {
		if p := recover(); p != nil {
			if _, interrupted := p.(*goja.InterruptedError); !interrupted || !l.consumeReactionInterrupt() {
				panic(p)
			}
			// The interrupted handler has unwound past all JS catch/finally
			// blocks. Leave only its derived Promise pending.
			result = l.pendingPromise()
		}
	}()
	// Restore the VM stacks at this reaction boundary even on interrupt.
	// Ordinary throws must reach goja's own rejection path unchanged.
	if ex := l.vm.Try(func() { result = invoke(args) }); ex != nil {
		panic(ex)
	}
	return result
}

func (l *EventLoop) hasContinuations() bool {
	return len(l.reactionJobs) != 0 || len(l.awaitJobs) != 0
}

// A native thenable can call a host and enqueue another thenable before
// returning. Carry its scope across this observable callback boundary.
func (l *EventLoop) markHostContinuation() {
	if l.sharedBatch && len(l.asyncStack) == 0 && l.execScope.hosts != nil && l.enterResolver != nil {
		l.enterResolver(goja.FunctionCall{This: goja.Undefined()})
		l.lastSubscription.resolver = true
	}
}

func (l *EventLoop) pendingPromise() goja.Value {
	p, _, _ := l.vm.NewPromise()
	return l.vm.ToValue(p)
}

// Only consume an interrupt committed for this subscriber. Shutdown and
// unscoped interrupts must still unwind the whole job. The queued EndInterrupt
// barrier still verifies responsiveness before the turn can return.
func (l *EventLoop) consumeReactionInterrupt() bool {
	scope := l.CurrentExecScope()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closing || l.closed || !l.isScopeCanceledLocked(scope) {
		return false
	}
	if l.selfInterruptedScope != scope && len(l.activeInterrupts) == 0 {
		return false
	}
	for _, target := range l.activeInterrupts {
		if target != scope {
			return false
		}
	}
	if l.selfInterruptedScope == scope {
		l.selfInterruptedScope = 0
	}
	l.releaseScopeInterruptsLocked(scope)
	l.vm.ClearInterrupt()
	return true
}

// goja exposes registrations, not its job queue. A turn may just have
// resolved another turn's Promise, even before the first reaction starts.
// Only use the fast path when all outstanding subscriptions are ours.
// A pending subscription can conservatively keep another turn on the
// isolated path. No Promise or callback is retained by the counter.
func (l *EventLoop) mayShareBatch() bool {
	if l.sharedBatch {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.execScope.hosts == nil || l.pendingReactions != l.execScope.hosts.reactions
}

// An explicit await must resume normally even on rejection. Otherwise goja
// jumps straight to user catch/finally before we can check cancellation.
type awaitCompletion struct {
	value    goja.Value
	rejected bool
}

// makeAwaitGuard supplies the operations used by guardAwait and for-await
// iterators. A saved async function can run in later turns, so look up its
// scope at each await instead of capturing the turn that defined it.
func (r *Runtime) makeAwaitGuard(vm *goja.Runtime) goja.Value {
	guard := vm.ToValue(func(c goja.FunctionCall) goja.Value {
		return r.gateAwait(vm, c.Argument(0), c.Argument(1).ToBoolean())
	}).ToObject(vm)
	resume := vm.ToValue(func(c goja.FunctionCall) goja.Value {
		if r.loop.currentScopeCanceled() {
			return goja.Undefined()
		}
		value := c.Argument(0)
		if value.ExportType() == reflect.TypeFor[*awaitCompletion]() {
			out := value.Export().(*awaitCompletion)
			if out.rejected {
				panic(out.value)
			}
			value = out.value
		}
		return vm.ToValue(func(goja.FunctionCall) goja.Value { return value })
	})
	iter := vm.ToValue(func(c goja.FunctionCall) goja.Value {
		src := c.Argument(0)
		if r.wrapAsyncIterFn == nil {
			return src
		}
		wrapped, err := r.wrapAsyncIterFn(goja.Undefined(), src, guard)
		if err != nil {
			panic(err)
		}
		return wrapped
	})
	_ = guard.DefineDataProperty("resume", resume, goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
	_ = guard.DefineDataProperty("iter", iter, goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
	return guard
}

func nativePromise(v goja.Value) *goja.Promise {
	if v.ExportType() == reflect.TypeFor[*goja.Promise]() {
		return v.Export().(*goja.Promise)
	}
	return nil
}

func (out *awaitCompletion) box(vm *goja.Runtime) goja.Value {
	// Do not re-read then on a resolved value or assimilate a rejection.
	box := vm.ToValue(out).ToObject(vm)
	if err := box.SetPrototype(nil); err != nil {
		panic(err)
	}
	return box
}

// A native await reads its input's constructor. Shield only promises
// created for the gate, never the user's original input.
func (r *Runtime) privateAwaitPromise(v goja.Value) goja.Value {
	if err := v.(*goja.Object).DefineDataProperty("constructor", r.promiseCtor,
		goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE); err != nil {
		panic(err)
	}
	return v
}

func (r *Runtime) gateAwait(vm *goja.Runtime, arg goja.Value, checksResume bool) goja.Value {
	if r.loop.currentScopeCanceled() {
		return r.privateAwaitPromise(r.loop.pendingPromise())
	}
	origin := r.loop.execScope
	// Detached callbacks still have a host lifetime. A later turn may
	// settle their input and drain a returned thenable after tracker exit.
	if origin.hosts == nil {
		return arg
	}
	isolate := !checksResume || r.loop.mayShareBatch()
	if !isolate {
		if _, object := arg.(*goja.Object); !object {
			return arg
		}
		// PromiseResolve can turn even a fulfilled Promise into a pending
		// thenable if its constructor differs. Read the constructor once.
		// For pending and rejected Promises leave that read to observeAwait.
		if p := nativePromise(arg); p == nil || p.State() == goja.PromiseStateFulfilled {
			src, err := r.promiseResolve(r.promiseCtor, arg)
			if err != nil {
				panic(err)
			}
			if p := nativePromise(src); p != nil && p.State() == goja.PromiseStateFulfilled {
				return (&awaitCompletion{value: p.Result()}).box(vm)
			}
			// The input was not a Promise or was already fulfilled. Only
			// a newly created assimilation Promise can reach this point.
			arg = r.privateAwaitPromise(src)
		}
	}

	gated, resolve, reject := vm.NewPromise()
	// An abrupt PromiseResolve (e.g. a throwing constructor getter) must
	// reach the original await without an intervening microtask.
	var immediateThrow goja.Value
	observing := true
	deliver := vm.ToValue(func(c goja.FunctionCall) goja.Value {
		if r.loop.currentScopeCanceled() {
			return goja.Undefined()
		}
		value, rejected := c.Argument(0), c.Argument(1).ToBoolean()
		if observing && rejected {
			immediateThrow = value
			return goja.Undefined()
		}
		settle := resolve
		if checksResume {
			value = (&awaitCompletion{value: value, rejected: rejected}).box(vm)
		} else if rejected {
			settle = reject
		}
		finish := func() {
			if !r.loop.currentScopeCanceled() {
				_ = settle(value)
			}
		}
		// The implicit iterator await has no resume hook. Settle it in a
		// fresh drain with no queued subscriber ahead of the continuation.
		if isolate || r.loop.mayShareBatch() {
			r.loop.awaitJobs = append(r.loop.awaitJobs, func(*goja.Runtime) {
				r.loop.withAsyncScope(origin, finish)
			})
		} else {
			finish()
		}
		return goja.Undefined()
	})
	_, err := r.observeAwait(goja.Undefined(), arg, deliver, vm.ToValue(!checksResume))
	observing = false
	if err != nil {
		panic(err)
	}
	if immediateThrow != nil {
		panic(immediateThrow)
	}
	// Native await registers last, after PromiseResolve and any user
	// constructor getter. Mark only that subscription, never ones created
	// by the getter, and never the eventual user continuation.
	r.loop.lastSubscription.observer = true
	return r.privateAwaitPromise(vm.ToValue(gated))
}
