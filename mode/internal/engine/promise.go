package engine

import (
	"cmp"
	"reflect"
	"slices"
	"weak"

	"github.com/dop251/goja"
)

const promiseReactionJS = `
  const PromiseCtor = Promise, promiseProto = Promise.prototype;
  const then = uncurryThis(promiseProto.then);
  const nativeResolve = uncurryThis(PromiseCtor.resolve);
  const callFn = uncurryThis(Function.prototype.call);
  const getProto = Object.getPrototypeOf, species = Symbol.species;
  const reactionGetter = uncurryThis(Object.prototype.__lookupGetter__);
  const speciesGetter = reactionGetter(PromiseCtor, species);
  const noop = () => {};
  const resolvedZero = PromiseCtor.resolve();
  const internalZeroCtor = createObj(null);
  internalZeroCtor[species] = function(exec) { exec(noop, noop); };
  defineProp(resolvedZero, "constructor", makeDataDesc(internalZeroCtor, false, false, false));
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
    return protectReaction(value => handler(value));
  }
  // Assimilate thenables through a tracked, guarded reaction on resolvedZero
  // instead of goja's untracked newPromiseResolveThenableJob. That keeps exact
  // FIFO microtask order while enforcing cancellation, scope ownership, and
  // abrupt-exit recovery.
  function adoptThenable(thenable, thenAction, target, resolve, reject) {
    const job = () => {
      let done = false;
      const res = next => {
        if (done) return;
        done = true;
        if (next !== null && (typeof next === "object" || typeof next === "function")) {
          resolvePromiseVal(target, resolve, reject, next, adoptThenable);
        } else {
          resolve(next);
        }
      };
      const rej = reason => {
        if (done) return;
        done = true;
        reject(reason);
      };
      try {
        callFn(thenAction, thenable, res, rej);
      } catch (error) {
        if (!done) {
          done = true;
          reject(error);
        }
      }
    };
    subscribeTracked(resolvedZero, job, null);
  }
  const wrappedResolve = {
    resolve(x) {
      if (this !== PromiseCtor) return nativeResolve(this, x);
      if (isPromise(x) && x.constructor === PromiseCtor) return x;
      let resolve, reject;
      const p = new PromiseCtor((r, j) => { resolve = r; reject = j });
      if (x !== null && (typeof x === "object" || typeof x === "function")) {
        resolvePromiseVal(p, resolve, reject, x, adoptThenable);
      } else {
        resolve(x);
      }
      return p;
    }
  }.resolve;
  defineProp(PromiseCtor, "resolve", makeDataDesc(wrappedResolve, true, false, true));
  PromiseCtor.prototype.then = {
    then(onFulfilled, onRejected) {
      const ok = typeof onFulfilled === "function" ? onFulfilled : passValue;
      const fail = typeof onRejected === "function" ? onRejected : passError;
      if (!ordinaryPromise(this)) {
        // Leave observable constructor/species lookup and exotic resolvers
        // to native then. The resolver must receive the original value.
        const out = then(this, nativeSubscriber(ok), nativeSubscriber(fail));
        protectReaction();
        return out;
      }
      let resolve, reject;
      const result = new PromiseCtor((r, j) => { resolve = r; reject = j });
      function subscriber(handler) {
        return value => {
          try {
            const out = handler(value);
            if (out !== null && (typeof out === "object" || typeof out === "function")) {
              resolvePromiseVal(result, resolve, reject, out, adoptThenable);
            } else {
              resolve(out);
            }
          } catch (error) { reject(error) }
        };
      }
      subscribeTracked(this, subscriber(ok), subscriber(fail));
      return result;
    }
  }.then;
`

type asyncScopeFrame struct {
	prevExec       asyncScope
	prevRunning    int64
	scope          int64
	nativeResolver bool
	bracketed      bool
}

type promiseSubscription struct {
	asyncScope
	observer  bool
	resolver  bool
	endMarker bool
	waveGuard bool
	guarded   bool
	tracked   bool
}

// pendingReaction tracks an ordinary Promise reaction, thenable adoption, or
// gateAwait observer until it starts running. If goja's leaveAbrupt clears the
// microtask queue after another turn interrupts or overflows, surviving turns'
// already-settled sources are replayed in registration order.
type pendingReaction struct {
	id          uint64
	source      weak.Pointer[goja.Promise]
	origin      asyncScope
	onFulfilled goja.Callable
	onRejected  goja.Callable
	deliver     func(goja.Value, bool)
	fired       bool
	tracked     bool
}

type loopAsyncTracker struct {
	l *EventLoop
}

func (t *loopAsyncTracker) Grab() any {
	l := t.l
	scope := asyncScope{id: l.CurrentExecScope(), hosts: l.execScope.hosts, reload: l.execScope.reload}
	tracked := false
	l.mu.Lock()
	if !l.markingResolver && scope.hosts != nil && !l.isScopeCanceledLocked(scope.id) {
		scope.hosts.reactions++
		l.pendingReactions++
		tracked = true
	}
	l.mu.Unlock()
	sub := &promiseSubscription{asyncScope: scope, tracked: tracked}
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
	if l.needDeferredEndMarker {
		l.needDeferredEndMarker = false
		l.markResolverEnd()
	}

	scope := sub.asyncScope
	prevExec := l.execScope
	if sub.endMarker {
		if l.hasUntrackedScope {
			scope = l.untrackedScope
		} else {
			scope = l.drainRootScope
		}
		l.execScope = scope
		l.mu.Lock()
		prevRunning := l.runningScope
		l.runningScope = 0
		if prevRunning != scope.id {
			l.releaseScopeInterruptsLocked(prevRunning)
		}
		l.mu.Unlock()
		if l.markedInBracket {
			// A native thenable inside this bracket called markHostContinuation()
			// and may have enqueued a nested thenable. Bracket that next wave too.
			l.markedInBracket = false
			l.markResolverEnd()
		}
		l.asyncStack = append(l.asyncStack, asyncScopeFrame{
			prevExec:       prevExec,
			prevRunning:    prevRunning,
			scope:          scope.id,
			nativeResolver: true,
		})
		return
	}

	if !l.hasDrainRoot {
		l.hasDrainRoot = true
		l.drainRootScope = prevExec
	}

	// Thenable jobs queued by this reaction have no tracker callbacks.
	// A peer can still be settling after its last subscription retires.
	if prevExec.id != scope.id {
		l.sharedBatch = true
	}
	l.execScope = scope
	l.mu.Lock()
	if sub.tracked && scope.hosts != nil && scope.hosts.reactions > 0 {
		scope.hosts.reactions--
		l.pendingReactions--
	}
	stopped := l.isScopeStoppedLocked(scope)
	prevRunning := l.runningScope
	// These bootstrap continuations only record a scope or deliver a
	// completion. Interrupting them would discard unrelated reactions.
	// User handlers and actual await continuations stay interruptible.
	nextRunning := scope.id
	if sub.observer || sub.resolver {
		nextRunning = 0
	}
	if prevRunning != nextRunning {
		l.releaseScopeInterruptsLocked(prevRunning)
	}
	canMark := l.enterResolver != nil && !l.closing && !l.closed && len(l.activeInterrupts) == 0 && l.selfInterruptedScope == 0
	markWave := sub.resolver && stopped && !sub.waveGuard && canMark
	markNative := !sub.observer && !sub.resolver && !sub.guarded && (l.sharedBatch || stopped) && canMark
	// Temporarily clear runningScope only while placing internal markers so a
	// scoped interrupt cannot abort marker registration before the handler starts.
	if markWave || markNative {
		l.runningScope = 0
	} else {
		l.runningScope = nextRunning
	}
	l.mu.Unlock()

	if sub.resolver {
		l.markedInBracket = false
		if stopped && !l.hasUntrackedScope {
			l.hasUntrackedScope = true
			l.untrackedScope = scope
		}
		if markWave {
			// Place a one-shot wave guard ahead of any level-2+ thenable that
			// a stopped scope's level-1 thenable may enqueue into the next wave.
			l.markWaveGuard()
		}
	}

	bracketed := false
	// Unguarded native reactions (such as dynamic eval / new Function async
	// continuations) bypass subscribeTracked's invokeReaction mark. Bracket any
	// untracked thenable jobs they enqueue in a shared batch (or when the scope
	// is already stopped) so they never borrow another turn's authorization.
	if markNative {
		if stopped && !l.hasUntrackedScope {
			l.hasUntrackedScope = true
			l.untrackedScope = scope
		}
		l.markResolverScope()
		bracketed = true
	}

	if (markWave || markNative) && nextRunning != 0 {
		l.mu.Lock()
		l.runningScope = nextRunning
		l.mu.Unlock()
	}
	l.asyncStack = append(l.asyncStack, asyncScopeFrame{
		prevExec:       prevExec,
		prevRunning:    prevRunning,
		scope:          scope.id,
		nativeResolver: sub.resolver,
		bracketed:      bracketed,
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
		if top.bracketed {
			// For nativeSubscriber, reaction.capability.resolve(handlerResult)
			// runs immediately after Exited and may enqueue a thenable job.
			// Defer EndMarker until the next tracked job begins.
			l.needDeferredEndMarker = true
		}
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
	if top.bracketed {
		l.markResolverEnd()
	}
}

// Only bootstrap closures cross this boundary. Calling the exported JS
// closure avoids recursively draining unrelated reactions in the same batch.
func (l *EventLoop) guardReaction(call goja.FunctionCall) goja.Value {
	if len(call.Arguments) == 0 {
		if l.lastSubscription != nil {
			l.lastSubscription.guarded = true
		}
		return goja.Undefined()
	}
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
		if !owned && n != 0 {
			l.asyncStack[n-1].nativeResolver = true
		}
		return l.invokeReaction(invoke, args, l.sharedBatch)
	})
}

func (l *EventLoop) invokeReaction(invoke func(goja.FunctionCall) goja.Value, args goja.FunctionCall, markScope bool) (result goja.Value) {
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
	if ex := l.vm.Try(func() {
		// Keep the handler and synchronous resolution in their native queue
		// position. Goja skips the tracker for thenable jobs, so mark the
		// registering scope before either can enqueue one in a shared drain.
		// The marker itself must be inside the same interrupt boundary.
		if markScope {
			l.mu.Lock()
			stopped := l.isScopeStoppedLocked(l.execScope)
			l.mu.Unlock()
			if stopped && !l.hasUntrackedScope {
				l.hasUntrackedScope = true
				l.untrackedScope = l.execScope
			}
			l.markResolverScope()
			if n := len(l.asyncStack); n != 0 {
				l.asyncStack[n-1].bracketed = true
			}
		}
		result = invoke(args)
	}); ex != nil {
		panic(ex)
	}
	return result
}

func (l *EventLoop) hasContinuations() bool {
	return len(l.awaitJobs) != 0
}

func (l *EventLoop) canMarkResolver() bool {
	if l.enterResolver == nil {
		return false
	}
	l.mu.Lock()
	ok := !l.closing && !l.closed && len(l.activeInterrupts) == 0 && l.selfInterruptedScope == 0
	l.mu.Unlock()
	return ok
}

// A native thenable can call a host and enqueue another thenable before
// returning. Carry its scope across this observable callback boundary.
func (l *EventLoop) markHostContinuation() {
	if l.sharedBatch && len(l.asyncStack) == 0 && l.execScope.hosts != nil && l.canMarkResolver() {
		l.markResolverScope()
		l.markedInBracket = true
	}
}

func (l *EventLoop) markResolverScope() {
	l.markingResolver = true
	defer func() { l.markingResolver = false }()
	l.enterResolver(goja.FunctionCall{This: goja.Undefined()})
	if l.lastSubscription != nil {
		l.lastSubscription.resolver = true
	}
}

func (l *EventLoop) markResolverEnd() {
	if !l.canMarkResolver() {
		return
	}
	l.markingResolver = true
	defer func() { l.markingResolver = false }()
	l.enterResolver(goja.FunctionCall{This: goja.Undefined()})
	if l.lastSubscription != nil {
		l.lastSubscription.resolver = true
		l.lastSubscription.endMarker = true
	}
}

func (l *EventLoop) markWaveGuard() {
	l.markingResolver = true
	defer func() { l.markingResolver = false }()
	l.enterResolver(goja.FunctionCall{This: goja.Undefined()})
	if l.lastSubscription != nil {
		l.lastSubscription.resolver = true
		l.lastSubscription.waveGuard = true
	}
}

func (l *EventLoop) pendingPromise() goja.Value {
	p, _, _ := l.vm.NewPromise()
	return l.vm.ToValue(p)
}

// subscribeTracked wraps ordinary Promise reactions and thenable adoption jobs
// in guardReaction-equivalent boundaries and tracks them until they start so
// surviving turns recover if another turn triggers goja's leaveAbrupt.
func (r *Runtime) subscribeTracked(call goja.FunctionCall) goja.Value {
	l := r.loop
	sourceVal := call.Argument(0)
	source := nativePromise(sourceVal)
	okInvoke := call.Argument(1).Export().(func(goja.FunctionCall) goja.Value)
	var failInvoke func(goja.FunctionCall) goja.Value
	if arg := call.Argument(2); arg != nil && !goja.IsUndefined(arg) && !goja.IsNull(arg) {
		failInvoke = arg.Export().(func(goja.FunctionCall) goja.Value)
	}

	l.nextSubID++
	sub := &pendingReaction{
		id:     l.nextSubID,
		source: weak.Make(source),
		origin: asyncScope{id: l.CurrentExecScope(), hosts: l.execScope.hosts, reload: l.execScope.reload},
	}
	makeGuarded := func(invoke func(goja.FunctionCall) goja.Value) (goja.Value, goja.Callable) {
		if invoke == nil {
			return goja.Undefined(), nil
		}
		v := l.vm.ToValue(func(args goja.FunctionCall) goja.Value {
			if !sub.fired {
				sub.fired = true
				delete(l.pendingSubs, sub.id)
			}
			if l.currentScopeCanceled() {
				return goja.Undefined()
			}
			return l.invokeReaction(invoke, args, l.sharedBatch)
		})
		fn, _ := goja.AssertFunction(v)
		return v, fn
	}
	gOk, gOkFn := makeGuarded(okInvoke)
	gFail, gFailFn := makeGuarded(failInvoke)
	sub.onFulfilled = gOkFn
	sub.onRejected = gFailFn
	if l.pendingSubs != nil {
		l.pendingSubs[sub.id] = sub
	}
	if _, err := r.promiseThen(sourceVal, gOk, gFail); err != nil {
		delete(l.pendingSubs, sub.id)
		panic(err)
	}
	if l.lastSubscription != nil {
		sub.tracked = l.lastSubscription.tracked
		l.lastSubscription.guarded = true
	}
	return goja.Undefined()
}

func (l *EventLoop) registerAwaitObserver(source *goja.Promise, origin asyncScope, tracked bool, deliver func(goja.Value, bool)) *pendingReaction {
	if l.pendingSubs == nil || source == nil {
		return nil
	}
	l.nextSubID++
	sub := &pendingReaction{
		id:      l.nextSubID,
		source:  weak.Make(source),
		origin:  origin,
		deliver: deliver,
		tracked: tracked,
	}
	l.pendingSubs[sub.id] = sub
	return sub
}

func (l *EventLoop) recoverDroppedReactions() {
	if len(l.pendingSubs) == 0 {
		return
	}
	type dropped struct {
		sub    *pendingReaction
		state  goja.PromiseState
		result goja.Value
	}
	var ready []dropped
	l.mu.Lock()
	if l.closing || l.closed {
		l.mu.Unlock()
		return
	}
	for id, sub := range l.pendingSubs {
		p := sub.source.Value()
		if p == nil || sub.fired {
			delete(l.pendingSubs, id)
			continue
		}
		if l.isScopeCanceledLocked(sub.origin.id) {
			delete(l.pendingSubs, id)
			continue
		}
		state := p.State()
		if state == goja.PromiseStatePending {
			continue
		}
		// goja's job queue is empty at the end of runJobSafe; a settled source
		// whose reaction never started was dropped by leaveAbrupt.
		sub.fired = true
		delete(l.pendingSubs, id)
		if sub.tracked && sub.origin.hosts != nil && sub.origin.hosts.reactions > 0 {
			sub.origin.hosts.reactions--
			l.pendingReactions--
		}
		ready = append(ready, dropped{sub: sub, state: state, result: p.Result()})
	}
	l.mu.Unlock()
	if len(ready) == 0 {
		return
	}
	slices.SortFunc(ready, func(a, b dropped) int {
		return cmp.Compare(a.sub.id, b.sub.id)
	})
	for _, item := range ready {
		sub, state, result := item.sub, item.state, item.result
		l.awaitJobs = append(l.awaitJobs, func(*goja.Runtime) {
			l.withAsyncScope(sub.origin, func() {
				if l.currentScopeCanceled() {
					return
				}
				if sub.deliver != nil {
					sub.deliver(result, state == goja.PromiseStateRejected)
					return
				}
				fn := sub.onFulfilled
				if state == goja.PromiseStateRejected {
					fn = sub.onRejected
				}
				if fn == nil {
					return
				}
				if _, err := fn(goja.Undefined(), result); err != nil {
					if _, interrupted := err.(*goja.InterruptedError); !interrupted && l.onAsyncError != nil {
						l.onAsyncError(sub.origin.id, err)
					}
				}
			})
		})
	}
}

type thenPropKind uint8

const (
	thenPropMissing thenPropKind = iota
	thenPropData
	thenPropAccessor
	thenPropProxy
)

func (r *Runtime) lookupProp(vm *goja.Runtime, obj *goja.Object, name string) (thenPropKind, *goja.Object, ownPropInfo) {
	for cur := obj; cur != nil; cur = cur.Prototype() {
		if isJSProxy(cur) {
			return thenPropProxy, nil, ownPropInfo{}
		}
		desc := r.safeOwnPropDesc(vm, cur, name)
		if desc.readErr != nil {
			return thenPropProxy, nil, ownPropInfo{}
		}
		if desc.exists {
			if desc.isAccessor {
				return thenPropAccessor, cur, desc
			}
			return thenPropData, cur, desc
		}
	}
	return thenPropMissing, nil, ownPropInfo{}
}

func (r *Runtime) lookupThenProp(vm *goja.Runtime, obj *goja.Object) (thenPropKind, *goja.Object, ownPropInfo) {
	return r.lookupProp(vm, obj, "then")
}

func (r *Runtime) fulfillWithoutSecondThen(vm *goja.Runtime, resolveFn goja.Callable, obj *goja.Object) {
	// Re-check in case the getter mutated or deleted "then" before returning
	// a non-callable value, and temporarily suppress goja's second lookup.
	kind, owner, desc := r.lookupThenProp(vm, obj)
	var restore func()
	if kind == thenPropAccessor && owner != nil && !isJSProxy(obj) {
		const keep = goja.FLAG_NOT_SET
		if owner != obj && obj.DefineDataProperty("then", goja.Undefined(), goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_FALSE) == nil {
			restore = func() { _ = obj.Delete("then") }
		} else if owner.DefineDataProperty("then", goja.Undefined(), keep, keep, keep) == nil {
			restore = func() { _ = owner.DefineAccessorProperty("then", desc.getter, desc.setter, keep, keep) }
		}
	}
	if restore != nil {
		defer restore()
	}
	if _, err := resolveFn(goja.Undefined(), obj); err != nil {
		panic(err)
	}
}

func (r *Runtime) resolvePromiseValue(call goja.FunctionCall) goja.Value {
	vm := r.loop.vm
	target := call.Argument(0)
	resolveFn, _ := goja.AssertFunction(call.Argument(1))
	rejectFn, _ := goja.AssertFunction(call.Argument(2))
	value := call.Argument(3)
	adoptFn, _ := goja.AssertFunction(call.Argument(4))

	if value.SameAs(target) {
		if _, err := rejectFn(goja.Undefined(), vm.NewTypeError("Promise self-resolution")); err != nil {
			panic(err)
		}
		return goja.Undefined()
	}
	obj, isObj := value.(*goja.Object)
	if !isObj {
		if _, err := resolveFn(goja.Undefined(), value); err != nil {
			panic(err)
		}
		return goja.Undefined()
	}

	kind, _, desc := r.lookupThenProp(vm, obj)
	switch kind {
	case thenPropMissing:
		if _, err := resolveFn(goja.Undefined(), value); err != nil {
			panic(err)
		}
	case thenPropData:
		if _, callable := goja.AssertFunction(desc.value); callable {
			if _, err := adoptFn(goja.Undefined(), value, desc.value, target, call.Argument(1), call.Argument(2)); err != nil {
				panic(err)
			}
		} else if _, err := resolveFn(goja.Undefined(), value); err != nil {
			panic(err)
		}
	case thenPropAccessor, thenPropProxy:
		var thenAction goja.Value
		if ex := vm.Try(func() { thenAction = obj.Get("then") }); ex != nil {
			if _, err := rejectFn(goja.Undefined(), ex.Value()); err != nil {
				panic(err)
			}
			return goja.Undefined()
		}
		if _, callable := goja.AssertFunction(thenAction); callable {
			if _, err := adoptFn(goja.Undefined(), value, thenAction, target, call.Argument(1), call.Argument(2)); err != nil {
				panic(err)
			}
			return goja.Undefined()
		}
		r.fulfillWithoutSecondThen(vm, resolveFn, obj)
	}
	return goja.Undefined()
}

// Only consume an interrupt committed for this subscriber. Shutdown, unscoped
// interrupts, and single-turn batches unwind the whole job so no untracked
// native jobs of the canceled turn can continue running.
func (l *EventLoop) consumeReactionInterrupt() bool {
	scope := l.CurrentExecScope()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closing || l.closed || !l.isScopeCanceledLocked(scope) {
		return false
	}
	if !l.sharedBatch && l.execScope.hosts != nil && l.pendingReactions == l.execScope.hosts.reactions {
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
	directNative := false
	if obj, isObj := arg.(*goja.Object); !isObj {
		if !isolate {
			return arg
		}
	} else if p := nativePromise(arg); p == nil {
		// Plain objects and non-Promise thenables always go through our guarded
		// Promise.resolve so observeAwait never queues an unguarded native job.
		src, err := r.promiseResolve(r.promiseCtor, arg)
		if err != nil {
			panic(err)
		}
		if !isolate {
			if ps := nativePromise(src); ps != nil && ps.State() == goja.PromiseStateFulfilled {
				return (&awaitCompletion{value: ps.Result()}).box(vm)
			}
		}
		arg = r.privateAwaitPromise(src)
		directNative = true
	} else {
		ctorKind, _, ctorDesc := r.lookupProp(vm, obj, "constructor")
		switch ctorKind {
		case thenPropData:
			if ctorDesc.value != nil && ctorDesc.value.SameAs(r.promiseCtor) {
				if !isolate && p.State() == goja.PromiseStateFulfilled {
					return (&awaitCompletion{value: p.Result()}).box(vm)
				}
				directNative = true
			} else {
				// Promise subclass (e.g. Sub.prototype.constructor), own data
				// constructor override, or mutated Promise.prototype.constructor:
				// reading constructor is side-effect-free, so assimilate through
				// our guarded Promise.resolve and watch the resulting Promise.
				src, err := r.promiseResolve(r.promiseCtor, arg)
				if err != nil {
					panic(err)
				}
				if !isolate {
					if ps := nativePromise(src); ps != nil && ps.State() == goja.PromiseStateFulfilled {
						return (&awaitCompletion{value: ps.Result()}).box(vm)
					}
				}
				arg = r.privateAwaitPromise(src)
				directNative = true
			}
		case thenPropMissing:
			// Null-prototype Promise has constructor === undefined !== Promise.
			src, err := r.promiseResolve(r.promiseCtor, arg)
			if err != nil {
				panic(err)
			}
			if !isolate {
				if ps := nativePromise(src); ps != nil && ps.State() == goja.PromiseStateFulfilled {
					return (&awaitCompletion{value: ps.Result()}).box(vm)
				}
			}
			arg = r.privateAwaitPromise(src)
			directNative = true
		case thenPropAccessor, thenPropProxy:
			// Preserve single constructor getter evaluation. For fulfilled
			// non-isolated Promises, resolve once here; otherwise leave the
			// lookup to observeAwait and do NOT register a direct observer on
			// arg (observeAwait may assimilate into a separate Promise if the
			// getter returns a non-Promise constructor).
			if !isolate && p.State() == goja.PromiseStateFulfilled {
				src, err := r.promiseResolve(r.promiseCtor, arg)
				if err != nil {
					panic(err)
				}
				if ps := nativePromise(src); ps != nil && ps.State() == goja.PromiseStateFulfilled {
					return (&awaitCompletion{value: ps.Result()}).box(vm)
				}
				arg = r.privateAwaitPromise(src)
				directNative = true
			}
		}
	}

	gated, resolve, reject := vm.NewPromise()
	// An abrupt PromiseResolve (e.g. a throwing constructor getter) must
	// reach the original await without an intervening microtask.
	var immediateThrow goja.Value
	observing := true
	delivered := false
	var sub *pendingReaction
	runDeliver := func(value goja.Value, rejected, detached bool) {
		delivered = true
		if sub != nil && !sub.fired {
			sub.fired = true
			delete(r.loop.pendingSubs, sub.id)
		}
		if r.loop.currentScopeCanceled() {
			return
		}
		if observing && rejected {
			immediateThrow = value
			return
		}
		settle := resolve
		if checksResume {
			value = (&awaitCompletion{value: value, rejected: rejected}).box(vm)
		} else if rejected {
			settle = reject
		}
		finish := func() {
			if !r.loop.currentScopeCanceled() {
				if err := settle(value); err != nil {
					if _, interrupted := err.(*goja.InterruptedError); !interrupted {
						r.reportAsyncError(origin.id, err)
					}
				}
			}
		}
		if detached {
			finish()
			return
		}
		// The implicit iterator await has no resume hook. Settle it in a
		// fresh drain with no queued subscriber ahead of the continuation.
		if isolate || r.loop.mayShareBatch() {
			r.loop.awaitJobs = append(r.loop.awaitJobs, func(*goja.Runtime) {
				r.loop.withAsyncScope(origin, finish)
			})
		} else if !r.loop.currentScopeCanceled() {
			if err := settle(value); err != nil {
				panic(err)
			}
		}
	}
	deliver := vm.ToValue(func(c goja.FunctionCall) goja.Value {
		runDeliver(c.Argument(0), c.Argument(1).ToBoolean(), false)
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
	if !delivered && directNative {
		if p := nativePromise(arg); p != nil {
			sub = r.loop.registerAwaitObserver(p, origin, r.loop.lastSubscription.tracked, func(val goja.Value, rejected bool) {
				if !checksResume && !rejected && r.forwardRecordFn != nil {
					forwarded, err := r.forwardRecordFn(goja.Undefined(), val)
					if err != nil {
						if ex, ok := err.(*goja.Exception); ok {
							runDeliver(ex.Value(), true, true)
							return
						}
						if _, interrupted := err.(*goja.InterruptedError); !interrupted {
							r.reportAsyncError(origin.id, err)
						}
						return
					}
					val = forwarded
				}
				runDeliver(val, rejected, true)
			})
		}
	}
	return r.privateAwaitPromise(vm.ToValue(gated))
}
