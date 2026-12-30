package engine

import (
	"cmp"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"weak"

	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"
)

const promiseReactionJS = `
  const NativePromise = windowGlobal.Promise, promiseProto = NativePromise.prototype;
  const nativeThen = uncurryThis(promiseProto.then);
  const nativeResolve = uncurryThis(NativePromise.resolve);
  const callFn = uncurryThis(Function.prototype.call);
  const reflectConstruct = Reflect.construct;
  const getProto = Object.getPrototypeOf, freezeObj = Object.freeze, species = Symbol.species;
  const reactionGetter = uncurryThis(Object.prototype.__lookupGetter__);
  const noop = () => {};
  const resolvedZero = NativePromise.resolve();
  const internalZeroCtor = createObj(null);
  defineProp(internalZeroCtor, species, makeDataDesc(function(exec) { exec(noop, noop); }, false, false, false));
  freezeObj(internalZeroCtor);
  defineProp(resolvedZero, "constructor", makeDataDesc(internalZeroCtor, false, false, false));

  // nativeThenWrap holds a scope-binding wrapper only during the synchronous
  // nativeThen(this, ...) call for non-ordinary Promises (subclasses / custom species)
  // so derived capabilities' resolve/reject execute in the registering turn's scope.
  // Gated by Go-side l.nativeThenDepth (reset unconditionally in runJobSafe defer)
  // so an uncatchable interrupt skipping JS finally can never leak nativeThenWrap.
  let nativeThenWrap = null;

  // Assimilate thenables through a tracked, guarded reaction on resolvedZero
  // instead of MoeJS's untracked promiseResolveThenableJob. That keeps exact
  // FIFO microtask order while enforcing per-registration scope ownership,
  // cancellation, and abrupt-exit recovery.
  function adoptThenable(thenable, thenAction, target, resolve, reject, box) {
    const job = () => {
      let done = false;
      const res = next => {
        if (done) return;
        done = true;
        const tgt = box ? box.p : target;
        subscribeTracked("__pin__", tgt);
        if (next !== null && (typeof next === "object" || typeof next === "function")) {
          resolvePromiseVal(tgt, resolve, reject, next, adoptThenable, box);
        } else {
          resolve(next);
        }
      };
      const rej = reason => {
        if (done) return;
        done = true;
        subscribeTracked("__pin__", box ? box.p : target);
        reject(reason);
      };
      try {
        callFn(thenAction, thenable, res, rej);
      } catch (error) {
        if (!done) {
          done = true;
          subscribeTracked("__pin__", box ? box.p : target);
          reject(error);
        }
      }
    };
    subscribeTracked(resolvedZero, job, null);
  }

  function assimilateThenable(x) {
    let resolve, reject;
    const p = new NativePromise((r, j) => { resolve = r; reject = j });
    subscribeTracked("__pin__", p);
    if (x !== null && (typeof x === "object" || typeof x === "function")) {
      resolvePromiseVal(p, resolve, reject, x, adoptThenable);
    } else {
      resolve(x);
    }
    return p;
  }

  // PublicPromise wraps NativePromise construction so executor resolve(thenable),
  // Promise.withResolvers(), Promise.try(), Promise.prototype.finally(), and
  // Promise subclasses all assimilate thenables through tracked adoptThenable.
  const PublicPromise = function Promise(executor) {
    if (!new.target) {
      return NativePromise(executor);
    }
    if (new.target === PublicPromise && subscribeTracked("__internal__")) {
      executor(noop, noop);
      return resolvedZero;
    }
    if (typeof executor !== "function") {
      return reflectConstruct(NativePromise, arguments, new.target);
    }
    const wrapResolver = nativeThenWrap !== null && subscribeTracked("__in_native_then__") ? nativeThenWrap : null;
    const box = createObj(null);
    const wrappedExec = (resolve, reject) => {
      let settled = false;
      let wrappedResolve = value => {
        if (settled) return;
        settled = true;
        subscribeTracked("__pin__", box.p);
        if (value !== null && (typeof value === "object" || typeof value === "function")) {
          resolvePromiseVal(box.p, resolve, reject, value, adoptThenable, box);
        } else {
          resolve(value);
        }
      };
      let wrappedReject = reason => {
        if (settled) return;
        settled = true;
        subscribeTracked("__pin__", box.p);
        reject(reason);
      };
      if (wrapResolver !== null) {
        wrappedResolve = wrapResolver(wrappedResolve, false);
        wrappedReject = wrapResolver(wrappedReject, true);
      }
      try {
        callFn(executor, undefined, wrappedResolve, wrappedReject);
      } catch (err) {
        if (!settled) {
          settled = true;
          subscribeTracked("__pin__", box.p);
          reject(err);
        }
      }
    };
    const instance = reflectConstruct(NativePromise, [wrappedExec], new.target);
    box.p = instance;
    return instance;
  };

  const wrappedResolve = {
    resolve(x) {
      if (this !== PublicPromise && this !== NativePromise) return nativeResolve(this, x);
      if (isPromise(x)) {
        const c = x.constructor;
        if (c === PublicPromise || c === NativePromise) return x;
      }
      return assimilateThenable(x);
    }
  }.resolve;

  const staticNames = ["all", "allSettled", "any", "race", "reject", "try", "withResolvers"];
  for (let i = 0; i < staticNames.length; i++) {
    const k = staticNames[i];
    const desc = getOwnDesc(NativePromise, k);
    if (desc) defineProp(PublicPromise, k, desc);
  }
  const speciesDesc = getOwnDesc(NativePromise, species);
  if (speciesDesc) defineProp(PublicPromise, species, speciesDesc);
  defineProp(PublicPromise, "prototype", makeDataDesc(promiseProto, false, false, false));
  defineProp(PublicPromise, "resolve", makeDataDesc(wrappedResolve, true, false, true));
  defineProp(NativePromise, "resolve", makeDataDesc(wrappedResolve, true, false, true));
  freezeObj(NativePromise);
  defineProp(promiseProto, "constructor", makeDataDesc(PublicPromise, true, false, true));
  defineProp(windowGlobal, "Promise", makeDataDesc(PublicPromise, true, false, true));

  const publicSpeciesGetter = reactionGetter(PublicPromise, species);
  subscribeTracked("__init__", PublicPromise, publicSpeciesGetter, resolvedZero, assimilateThenable, internalZeroCtor);

  function ordinaryPromise(p) {
    if (!isPromise(p) || getProto(p) !== promiseProto || hasOwn(p, "constructor")) return false;
    return hasOwn(promiseProto, "constructor") &&
      reactionGetter(promiseProto, "constructor") === undefined &&
      promiseProto.constructor === PublicPromise &&
      hasOwn(PublicPromise, species) && reactionGetter(PublicPromise, species) === publicSpeciesGetter;
  }

  const passValue = value => value, passError = reason => { throw reason };

  promiseProto.then = {
    then(onFulfilled, onRejected) {
      const ok = typeof onFulfilled === "function" ? onFulfilled : passValue;
      const fail = typeof onRejected === "function" ? onRejected : passError;
      if (!ordinaryPromise(this)) {
        // Leave observable constructor/species lookup and exotic resolvers to native then,
        // while binding per-registration asyncScope onto both callbacks and derived resolvers,
        // and registering recoverable settlement in pendingSubs for dropJobs protection.
        let capResolve = null, capReject = null;
        const pair = subscribeTracked(null, ok, fail, this);
        const prevWrap = subscribeTracked("__enter_native_then__") ? null : nativeThenWrap;
        nativeThenWrap = (fn, isReject) => {
          const wrapped = subscribeTracked(undefined, fn);
          if (isReject) {
            if (capReject === null) capReject = wrapped;
          } else {
            if (capResolve === null) capResolve = wrapped;
          }
          return wrapped;
        };
        let derived;
        try {
          derived = nativeThen(this, pair[0], pair[1]);
        } catch (err) {
          pair[2](null, null);
          throw err;
        } finally {
          subscribeTracked("__exit_native_then__");
          nativeThenWrap = prevWrap;
        }
        if (capResolve !== null && capReject !== null) {
          pair[2](capResolve, capReject);
        }
        return derived;
      }
      let resolve, reject;
      const result = new NativePromise((r, j) => { resolve = r; reject = j });
      function subscriber(handler) {
        return value => {
          try {
            const out = handler(value);
            subscribeTracked("__pin__", result);
            if (out !== null && (typeof out === "object" || typeof out === "function")) {
              resolvePromiseVal(result, resolve, reject, out, adoptThenable);
            } else {
              resolve(out);
            }
          } catch (error) {
            subscribeTracked("__pin__", result);
            reject(error);
          }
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
}

// pendingReaction tracks an ordinary Promise reaction, thenable adoption,
// microtask, or gateAwait observer until it starts running. If MoeJS's
// dropJobs clears the microtask queue after another turn interrupts, surviving
// turns' already-settled sources are replayed in ascending registration order.
type pendingReaction struct {
	id           uint64
	source       weak.Pointer[moejs.Object]
	strongSource *moejs.Object // non-nil only for direct observers with no native reaction pinning source
	origin       asyncScope
	onFulfilled  *moejs.Object
	onRejected   *moejs.Object
	deliver      func(moejs.Value, bool)
	queued       bool // retired from pendingSubs / already queued for replay
	started      bool // execution has started (strict at-most-once guard)
	tracked      bool
	microtask    bool
}

func (l *EventLoop) hasContinuations() bool {
	l.mu.Lock()
	n := len(l.awaitJobs)
	l.mu.Unlock()
	return n != 0
}

func (l *EventLoop) markHostContinuation() {}

func (l *EventLoop) mayShareBatch() bool {
	if l.sharedBatch {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.canceledScopes) > 0 {
		return true
	}
	return l.execScope.hosts == nil || l.pendingReactions != l.execScope.hosts.reactions
}

func (l *EventLoop) pendingPromise() moejs.Value {
	p, _, _ := l.vm.NewPromise()
	return p
}

// retireReaction removes sub from pendingSubs and decrements pendingReactions
// once. Loop-goroutine only.
func (l *EventLoop) retireReaction(sub *pendingReaction) {
	if sub == nil || sub.queued {
		return
	}
	sub.queued = true
	sub.strongSource = nil
	delete(l.pendingSubs, sub.id)
	if sub.tracked && sub.origin.hosts != nil {
		l.mu.Lock()
		if sub.origin.hosts.reactions > 0 {
			sub.origin.hosts.reactions--
			l.pendingReactions--
		}
		l.mu.Unlock()
	}
}

// claimReactionExecution atomically claims single-execution ownership of sub
// across both native microtask dispatch and recoverDroppedReactions replay.
func (l *EventLoop) claimReactionExecution(sub *pendingReaction) bool {
	if sub == nil {
		return true
	}
	l.retireReaction(sub)
	if sub.started {
		return false
	}
	sub.started = true
	return true
}

// consumeReactionInterrupt consumes an interrupt committed specifically for
// scope when other turns may share the current microtask drain, allowing
// surviving peer reactions to continue in exact FIFO order.
func (l *EventLoop) consumeReactionInterrupt(scope int64) bool {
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

// subscribeTracked handles Promise bootstrap registration, non-ordinary reaction
// wrapping, and tracked ordinary Promise reaction registration so every
// registration captures the registering turn's asyncScope (never binding
// attribution onto the reusable user JS function object itself).
func (r *Runtime) subscribeTracked(rlm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
	l := r.loop
	sourceVal := moejs.Arg(args, 0)

	// Internal bootstrap / flag queries from promiseReactionJS.
	if sourceVal.IsString() {
		switch sourceVal.AsString().GoString() {
		case "__init__":
			if v := moejs.Arg(args, 1); v.IsObject() {
				l.publicPromiseCtor = v.AsObject()
			}
			if v := moejs.Arg(args, 2); v.IsObject() {
				l.publicSpeciesGetter = v.AsObject()
			}
			if v := moejs.Arg(args, 3); v.IsObject() {
				l.resolvedZero = v.AsObject()
			}
			if v := moejs.Arg(args, 4); v.IsObject() {
				l.assimilateThenable = v.AsObject()
			}
			if v := moejs.Arg(args, 5); v.IsObject() {
				l.internalZeroCtor = v.AsObject()
			}
			return moejs.Undefined(), nil
		case "__internal__":
			return moejs.Bool(l.internalThenDepth > 0), nil
		case "__enter_native_then__":
			outermost := l.nativeThenDepth == 0
			l.nativeThenDepth++
			return moejs.Bool(outermost), nil
		case "__exit_native_then__":
			if l.nativeThenDepth > 0 {
				l.nativeThenDepth--
			}
			return moejs.Undefined(), nil
		case "__in_native_then__":
			return moejs.Bool(l.nativeThenDepth > 0), nil
		case "__pin__":
			if p := nativePromise(moejs.Arg(args, 1)); p != nil {
				l.pinSettled(p)
			}
			return moejs.Undefined(), nil
		}
	}

	// Non-ordinary Promise reaction pair wrapping: subscribeTracked(null, ok, fail, source).
	if sourceVal.IsNull() {
		return r.wrapNativeReactionPair(rlm, moejs.Arg(args, 1), moejs.Arg(args, 2), moejs.Arg(args, 3)), nil
	}

	// Non-ordinary derived resolver wrapping: subscribeTracked(undefined, fn).
	if sourceVal.IsUndefined() {
		return r.wrapScopedResolver(rlm, moejs.Arg(args, 1)), nil
	}

	source := nativePromise(sourceVal)
	okVal := moejs.Arg(args, 1)
	failVal := moejs.Arg(args, 2)

	var okFn, failFn *moejs.Object
	if isCallable(okVal) {
		okFn = okVal.AsObject()
	}
	if isCallable(failVal) {
		failFn = failVal.AsObject()
	}

	origin := l.effectiveOrigin(rlm)
	tracked := false
	l.mu.Lock()
	if origin.hosts != nil && !l.isScopeCanceledLocked(origin.id) {
		origin.hosts.reactions++
		l.pendingReactions++
		tracked = true
	}
	l.mu.Unlock()

	l.nextSubID++
	sub := &pendingReaction{
		id:      l.nextSubID,
		source:  weak.Make(source),
		origin:  origin,
		tracked: tracked,
	}

	makeGuarded := func(target *moejs.Object) *moejs.Object {
		if target == nil {
			return nil
		}
		return makeHostFunc(rlm, "reaction", 1, func(rm *moejs.Realm, _ moejs.Value, rArgs []moejs.Value) (moejs.Value, error) {
			if l.IsScopeCanceled(sub.origin.id) || (l.checkScopeCanceled != nil && l.checkScopeCanceled(sub.origin.id)) {
				l.retireReaction(sub)
				return moejs.Undefined(), nil
			}
			var out moejs.Value
			var callErr error
			l.withAsyncScope(sub.origin, func() {
				if l.currentScopeCanceled() || (l.checkScopeCanceled != nil && l.checkScopeCanceled(sub.origin.id)) {
					l.retireReaction(sub)
					return
				}
				if !l.claimReactionExecution(sub) {
					return
				}
				l.noteBatchScope(sub.origin.id)
				out, callErr = l.callWithDepthLimit(func() (moejs.Value, error) {
					return rm.CallObject(target, moejs.Undefined(), rArgs)
				})
				if isSoftInterrupt(callErr) && l.consumeReactionInterrupt(sub.origin.id) {
					out = moejs.Undefined()
					callErr = nil
				}
			})
			return out, callErr
		})
	}

	sub.onFulfilled = makeGuarded(okFn)
	sub.onRejected = makeGuarded(failFn)
	if l.pendingSubs != nil && source != nil {
		l.pendingSubs[sub.id] = sub
		if st, _, ok := source.PromiseResult(); ok && st != moejs.PromisePending {
			l.pinSettled(source)
		}
	}

	// pinNative passes a thin wrapper to MoeJS's native reaction list (never stored
	// on sub/pendingSubs) that retains source only while source's own reaction list
	// or MoeJS's active microtask queue holds the job. Unreachable forever-pending
	// promises stay 100% GC-able, while settled anonymous chain promises stay pinned
	// across CPU spins until dropJobs/recoverDroppedReactions.
	pinNative := func(guarded *moejs.Object) moejs.Value {
		if guarded == nil {
			return moejs.Undefined()
		}
		if source == nil {
			return objVal(guarded)
		}
		pinned := source
		return objVal(makeHostFunc(rlm, "pinReaction", 1, func(rm *moejs.Realm, _ moejs.Value, rArgs []moejs.Value) (moejs.Value, error) {
			res, err := rm.CallObject(guarded, moejs.Undefined(), rArgs)
			runtime.KeepAlive(pinned)
			return res, err
		}))
	}

	l.internalThenDepth++
	_, err := rlm.CallObject(r.promiseThen, sourceVal, []moejs.Value{pinNative(sub.onFulfilled), pinNative(sub.onRejected)})
	l.internalThenDepth--
	if err != nil {
		l.retireReaction(sub)
		return moejs.Undefined(), err
	}
	return moejs.Undefined(), nil
}

// wrapNativeReactionPair wraps (ok, fail) for a non-ordinary Promise.prototype.then
// call, sharing a single reaction lifetime count, restoring caller scope on
// both normal return and thrown exception/interrupt, and registering a recoverable
// entry in pendingSubs so Promise subclasses / custom constructors do not lose
// queued callbacks when another turn interrupts and triggers dropJobs.
func (r *Runtime) wrapNativeReactionPair(rlm *moejs.Realm, okVal, failVal, sourceVal moejs.Value) moejs.Value {
	l := r.loop
	origin := l.effectiveOrigin(rlm)
	source := nativePromise(sourceVal)

	tracked := false
	l.mu.Lock()
	if origin.hosts != nil && !l.isScopeCanceledLocked(origin.id) {
		origin.hosts.reactions++
		l.pendingReactions++
		tracked = true
	}
	l.mu.Unlock()

	l.nextSubID++
	sub := &pendingReaction{
		id:      l.nextSubID,
		source:  weak.Make(source),
		origin:  origin,
		tracked: tracked,
	}

	wrapOne := func(v moejs.Value) *moejs.Object {
		if !isCallable(v) {
			return nil
		}
		target := v.AsObject()
		return makeHostFunc(rlm, "nativeReaction", 1, func(rm *moejs.Realm, _ moejs.Value, rArgs []moejs.Value) (moejs.Value, error) {
			if l.IsScopeCanceled(origin.id) {
				l.retireReaction(sub)
				return l.pendingPromise(), nil
			}
			var out moejs.Value
			var callErr error
			l.withAsyncScope(origin, func() {
				if l.currentScopeCanceled() {
					l.retireReaction(sub)
					out = l.pendingPromise()
					return
				}
				if !l.claimReactionExecution(sub) {
					out = l.pendingPromise()
					return
				}
				l.noteBatchScope(origin.id)
				out, callErr = l.callWithDepthLimit(func() (moejs.Value, error) {
					return rm.CallObject(target, moejs.Undefined(), rArgs)
				})
				if isSoftInterrupt(callErr) && l.consumeReactionInterrupt(origin.id) {
					out = l.pendingPromise()
					callErr = nil
				}
			})
			return out, callErr
		})
	}

	okObj := wrapOne(okVal)
	failObj := wrapOne(failVal)
	sub.onFulfilled = okObj
	sub.onRejected = failObj

	// bindResolvers is called by promiseReactionJS right after nativeThen succeeds
	// (with derived capResolve/capReject), or with (null, null) if nativeThen threw.
	bindResolvers := makeHostFunc(rlm, "bindNativeResolvers", 2, func(_ *moejs.Realm, _ moejs.Value, bArgs []moejs.Value) (moejs.Value, error) {
		resVal := moejs.Arg(bArgs, 0)
		rejVal := moejs.Arg(bArgs, 1)
		if !isCallable(resVal) || !isCallable(rejVal) {
			// nativeThen failed before subscribing — roll back tracking.
			l.retireReaction(sub)
			return moejs.Undefined(), nil
		}
		resFn := resVal.AsObject()
		rejFn := rejVal.AsObject()
		sub.deliver = func(val moejs.Value, rejected bool) {
			fn := okObj
			if rejected {
				fn = failObj
			}
			if fn == nil {
				return
			}
			rm := l.realm
			rm.HoldJobs()
			out, callErr := rm.CallObject(fn, moejs.Undefined(), []moejs.Value{val})
			var settleErr error
			if callErr == nil {
				_, settleErr = rm.CallObject(resFn, moejs.Undefined(), []moejs.Value{out})
			} else if ex, ok := callErr.(*moejs.Exception); ok {
				_, settleErr = rm.CallObject(rejFn, moejs.Undefined(), []moejs.Value{ex.Value})
			} else {
				settleErr = callErr
			}
			settleErr = l.releaseJobsIsolated(origin.id, settleErr)
			if settleErr != nil && !isSoftInterrupt(settleErr) {
				if l.onAsyncError != nil {
					l.onAsyncError(origin.id, settleErr)
				}
			}
		}
		if l.pendingSubs != nil && source != nil && !sub.queued && !sub.started {
			l.pendingSubs[sub.id] = sub
			if st, _, ok := source.PromiseResult(); ok && st != moejs.PromisePending {
				l.pinSettled(source)
			}
		}
		return moejs.Undefined(), nil
	})

	pinNative := func(orig moejs.Value, guarded *moejs.Object) moejs.Value {
		if guarded == nil {
			return orig
		}
		if source == nil {
			return objVal(guarded)
		}
		pinned := source
		return objVal(makeHostFunc(rlm, "pinNativeReaction", 1, func(rm *moejs.Realm, _ moejs.Value, rArgs []moejs.Value) (moejs.Value, error) {
			res, err := rm.CallObject(guarded, moejs.Undefined(), rArgs)
			runtime.KeepAlive(pinned)
			return res, err
		}))
	}
	return objVal(rlm.NewArrayFromSlice([]moejs.Value{pinNative(okVal, okObj), pinNative(failVal, failObj), objVal(bindResolvers)}))
}

// subscribeTrackedWithBridge wraps (okVal, badVal) with full pendingSubs,
// pendingReactions, at-most-once claiming, and consumeReactionInterrupt
// tracking, invokes attachNative(wrappedOk, wrappedBad) to attach the native
// reaction (e.g. with reload_settlement.go's temporary Symbol.species bridge),
// and registers derived (resFn, rejFn) resolvers for dropJobs recovery.
func (r *Runtime) subscribeTrackedWithBridge(
	rlm *moejs.Realm,
	pVal, okVal, badVal moejs.Value,
	attachNative func(wrappedOk, wrappedBad moejs.Value) (derived moejs.Value, resFn, rejFn *moejs.Object, err error),
) (moejs.Value, error) {
	l := r.loop
	source := nativePromise(pVal)
	origin := l.effectiveOrigin(rlm)

	tracked := false
	l.mu.Lock()
	if origin.hosts != nil && !l.isScopeCanceledLocked(origin.id) {
		origin.hosts.reactions++
		l.pendingReactions++
		tracked = true
	}
	l.mu.Unlock()

	l.nextSubID++
	sub := &pendingReaction{
		id:      l.nextSubID,
		source:  weak.Make(source),
		origin:  origin,
		tracked: tracked,
	}

	wrapHandler := func(v moejs.Value, rethrowDefault bool) *moejs.Object {
		var target *moejs.Object
		if isCallable(v) {
			target = v.AsObject()
		}
		return makeHostFunc(rlm, "bridgedReaction", 1, func(rm *moejs.Realm, _ moejs.Value, rArgs []moejs.Value) (moejs.Value, error) {
			if l.IsScopeCanceled(origin.id) {
				l.retireReaction(sub)
				return l.pendingPromise(), nil
			}
			var out moejs.Value
			var callErr error
			l.withAsyncScope(origin, func() {
				if l.currentScopeCanceled() {
					l.retireReaction(sub)
					out = l.pendingPromise()
					return
				}
				if !l.claimReactionExecution(sub) {
					out = l.pendingPromise()
					return
				}
				l.noteBatchScope(origin.id)
				val := moejs.Arg(rArgs, 0)
				if target == nil {
					if rethrowDefault {
						callErr = &moejs.Exception{Value: val}
					} else {
						out = val
					}
					return
				}
				out, callErr = l.callWithDepthLimit(func() (moejs.Value, error) {
					return rm.CallObject(target, moejs.Undefined(), rArgs)
				})
				if isSoftInterrupt(callErr) && l.consumeReactionInterrupt(origin.id) {
					out = l.pendingPromise()
					callErr = nil
				}
			})
			return out, callErr
		})
	}

	okObj := wrapHandler(okVal, false)
	badObj := wrapHandler(badVal, true)
	sub.onFulfilled = okObj
	sub.onRejected = badObj

	pinNative := func(guarded *moejs.Object) moejs.Value {
		if guarded == nil {
			return moejs.Undefined()
		}
		if source == nil {
			return objVal(guarded)
		}
		pinned := source
		return objVal(makeHostFunc(rlm, "pinBridgedReaction", 1, func(rm *moejs.Realm, _ moejs.Value, rArgs []moejs.Value) (moejs.Value, error) {
			res, err := rm.CallObject(guarded, moejs.Undefined(), rArgs)
			runtime.KeepAlive(pinned)
			return res, err
		}))
	}

	derived, resFn, rejFn, err := attachNative(pinNative(okObj), pinNative(badObj))
	if err != nil {
		l.retireReaction(sub)
		return moejs.Undefined(), err
	}
	if source != nil && l.pendingSubs != nil && !sub.queued && !sub.started {
		sub.deliver = func(val moejs.Value, rejected bool) {
			fn := okObj
			if rejected {
				fn = badObj
			}
			if fn == nil {
				return
			}
			rm := l.realm
			rm.HoldJobs()
			out, callErr := rm.CallObject(fn, moejs.Undefined(), []moejs.Value{val})
			var settleErr error
			if callErr == nil {
				if resFn != nil {
					_, settleErr = rm.CallObject(resFn, moejs.Undefined(), []moejs.Value{out})
				}
			} else if ex, ok := callErr.(*moejs.Exception); ok {
				if rejFn != nil {
					_, settleErr = rm.CallObject(rejFn, moejs.Undefined(), []moejs.Value{ex.Value})
				}
			} else {
				settleErr = callErr
			}
			settleErr = l.releaseJobsIsolated(origin.id, settleErr)
			if settleErr != nil && !isSoftInterrupt(settleErr) && l.onAsyncError != nil {
				l.onAsyncError(origin.id, settleErr)
			}
		}
		l.pendingSubs[sub.id] = sub
		if st, _, ok := source.PromiseResult(); ok && st != moejs.PromisePending {
			l.pinSettled(source)
		}
	}
	return derived, nil
}

// wrapScopedResolver wraps a derived capability's resolve/reject function created
// inside non-ordinary nativeThen so thenable inspection and adoption execute in
// the registering turn's asyncScope without leaving scope dangling afterward.
func (r *Runtime) wrapScopedResolver(rlm *moejs.Realm, fnVal moejs.Value) moejs.Value {
	if !isCallable(fnVal) {
		return fnVal
	}
	l := r.loop
	target := fnVal.AsObject()
	origin := l.effectiveOrigin(rlm)

	wrapped := makeHostFunc(rlm, "scopedResolver", 1, func(rm *moejs.Realm, _ moejs.Value, rArgs []moejs.Value) (moejs.Value, error) {
		if l.IsScopeCanceled(origin.id) {
			return moejs.Undefined(), nil
		}
		var out moejs.Value
		var callErr error
		l.withAsyncScope(origin, func() {
			if l.currentScopeCanceled() {
				return
			}
			out, callErr = rm.CallObject(target, moejs.Undefined(), rArgs)
		})
		return out, callErr
	})
	return objVal(wrapped)
}

func (l *EventLoop) registerDirectObserver(source *moejs.Object, origin asyncScope, deliver func(moejs.Value, bool)) *pendingReaction {
	if l.pendingSubs == nil || source == nil {
		return nil
	}
	tracked := false
	l.mu.Lock()
	if origin.hosts != nil && !l.isScopeCanceledLocked(origin.id) {
		origin.hosts.reactions++
		l.pendingReactions++
		tracked = true
	}
	l.mu.Unlock()

	l.nextSubID++
	sub := &pendingReaction{
		id:           l.nextSubID,
		source:       weak.Make(source),
		strongSource: source, // pin source until settled/delivered or canceled since no native reaction holds it
		origin:       origin,
		deliver:      deliver,
		tracked:      tracked,
	}
	l.pendingSubs[sub.id] = sub
	return sub
}

func (l *EventLoop) recoverDroppedReactions() {
	if len(l.pendingSubs) == 0 {
		return
	}
	// If MoeJS still has held or pending native microtasks (e.g. a caller kept
	// HoldJobs across jobs), do not replay reactions prematurely.
	if l.realm.CallDepth() != 0 || l.realm.JobsPending() {
		return
	}
	type dropped struct {
		sub    *pendingReaction
		source *moejs.Object
		state  moejs.PromiseState
		result moejs.Value
	}
	var ready []dropped
	l.mu.Lock()
	if l.closing || l.closed {
		l.mu.Unlock()
		return
	}
	decrementLocked := func(sub *pendingReaction) {
		if sub.tracked && sub.origin.hosts != nil && sub.origin.hosts.reactions > 0 {
			sub.origin.hosts.reactions--
			l.pendingReactions--
		}
	}
	for id, sub := range l.pendingSubs {
		if sub.queued || sub.started {
			sub.strongSource = nil
			delete(l.pendingSubs, id)
			continue
		}
		if l.isScopeCanceledLocked(sub.origin.id) {
			sub.queued = true
			sub.strongSource = nil
			delete(l.pendingSubs, id)
			decrementLocked(sub)
			continue
		}
		if sub.microtask {
			// MoeJS's microtask queue is empty at the end of runJobSafe; any
			// unfired microtask was dropped by an interrupt's dropJobs.
			sub.queued = true
			delete(l.pendingSubs, id)
			decrementLocked(sub)
			ready = append(ready, dropped{sub: sub, state: moejs.PromiseFulfilled, result: moejs.Undefined()})
			continue
		}
		p := sub.strongSource
		if p == nil {
			p = sub.source.Value()
		}
		if p == nil {
			sub.queued = true
			delete(l.pendingSubs, id)
			decrementLocked(sub)
			continue
		}
		state, result, ok := p.PromiseResult()
		if !ok || state == moejs.PromisePending {
			continue
		}
		// MoeJS's job queue is empty at the end of runJobSafe; a settled source
		// whose reaction never started was either dropped by dropJobs or registered
		// via a direct observer to avoid re-reading a custom constructor getter.
		sub.queued = true
		sub.strongSource = nil
		delete(l.pendingSubs, id)
		decrementLocked(sub)
		ready = append(ready, dropped{sub: sub, source: p, state: state, result: result})
	}
	l.mu.Unlock()
	if len(ready) == 0 {
		return
	}
	slices.SortFunc(ready, func(a, b dropped) int {
		return cmp.Compare(a.sub.id, b.sub.id)
	})
	for _, item := range ready {
		sub, source, state, result := item.sub, item.source, item.state, item.result
		roots := make([]moejs.Value, 0, 4)
		roots = append(roots, result)
		if source != nil {
			roots = append(roots, objVal(source))
		}
		if sub.onFulfilled != nil {
			roots = append(roots, objVal(sub.onFulfilled))
		}
		if sub.onRejected != nil {
			roots = append(roots, objVal(sub.onRejected))
		}
		l.enqueueAwaitJobWithRoots(func(vm *moejs.Runtime) {
			if sub.started || l.IsScopeCanceled(sub.origin.id) {
				return
			}
			rlm := vm.Realm()
			if sub.deliver != nil {
				// Note: wrapNativeReactionPair's deliver calls okObj/failObj which
				// claims sub.started itself; direct observers claim sub.started here.
				l.withAsyncScope(sub.origin, func() {
					if l.currentScopeCanceled() {
						return
					}
					sub.deliver(result, state == moejs.PromiseRejected)
				})
				return
			}
			fn := sub.onFulfilled
			if state == moejs.PromiseRejected {
				fn = sub.onRejected
			}
			if fn == nil {
				return
			}
			var callArgs []moejs.Value
			if !sub.microtask {
				callArgs = []moejs.Value{result}
			}
			rlm.HoldJobs()
			_, err := rlm.CallObject(fn, moejs.Undefined(), callArgs)
			err = l.releaseJobsIsolated(sub.origin.id, err)
			if err != nil && !isSoftInterrupt(err) && l.onAsyncError != nil {
				l.onAsyncError(sub.origin.id, err)
			}
		}, roots...)
	}
}

type thenPropKind uint8

const (
	thenPropMissing thenPropKind = iota
	thenPropData
	thenPropAccessor
	thenPropProxy
)

func (r *Runtime) lookupProp(vm *moejs.Runtime, obj *moejs.Object, name string) (thenPropKind, *moejs.Object, ownPropInfo) {
	for cur := obj; cur != nil; cur = cur.Proto() {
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

func (r *Runtime) lookupThenProp(vm *moejs.Runtime, obj *moejs.Object) (thenPropKind, *moejs.Object, ownPropInfo) {
	return r.lookupProp(vm, obj, "then")
}

func (r *Runtime) isBuiltinPromiseCtor(v moejs.Value) bool {
	if !v.IsObject() {
		return false
	}
	o := v.AsObject()
	return o == r.promiseCtor || (r.loop.publicPromiseCtor != nil && o == r.loop.publicPromiseCtor)
}

func (r *Runtime) isStandardPromiseSpecies() bool {
	ctor := r.loop.publicPromiseCtor
	getter := r.loop.publicSpeciesGetter
	if ctor == nil || getter == nil {
		return true
	}
	desc, ok := ctor.GetOwnProperty(moejsengine.SymbolKey(moejsengine.SymSpecies))
	if !ok || !desc.IsAccessorDescriptor() || !desc.Get.IsObject() {
		return false
	}
	return desc.Get.AsObject() == getter
}

// suppressThenProp temporarily masks an accessor (or optionally callable data)
// "then" property on obj so an internal Promise resolution fulfills with obj
// directly without invoking a second getter or re-assimilating a mutated then.
func (r *Runtime) suppressThenProp(vm *moejs.Runtime, obj *moejs.Object, includeCallableData bool) func() {
	if obj == nil || isJSProxy(obj) {
		return nil
	}
	rlm := vm.Realm()
	kind, owner, desc := r.lookupThenProp(vm, obj)
	if owner == nil {
		return nil
	}
	suppress := kind == thenPropAccessor || (includeCallableData && kind == thenPropData && isCallable(desc.value))
	if !suppress {
		return nil
	}
	key := rlm.KeyFromGoString("then")
	if owner != obj {
		if defineDataPropKey(rlm, obj, key, moejs.Undefined(), true, false, true) == nil {
			return func() { _ = obj.Delete(rlm, key) }
		}
		return nil
	}
	ownDesc, ok := owner.GetOwnProperty(key)
	if !ok || !ownDesc.Configurable() {
		return nil
	}
	enum := ownDesc.Enumerable()
	if defineDataPropKey(rlm, owner, key, moejs.Undefined(), true, enum, true) != nil {
		return nil
	}
	if kind == thenPropAccessor {
		var getObj, setObj *moejs.Object
		if desc.getter.IsObject() {
			getObj = desc.getter.AsObject()
		}
		if desc.setter.IsObject() {
			setObj = desc.setter.AsObject()
		}
		return func() {
			_ = defineAccessorProp(rlm, owner, "then", getObj, setObj, enum, true)
		}
	}
	origVal := ownDesc.Value
	w := ownDesc.Writable()
	return func() {
		_ = defineDataPropKey(rlm, owner, key, origVal, w, enum, true)
	}
}

func (r *Runtime) fulfillWithoutSecondThen(vm *moejs.Runtime, resolveFn *moejs.Object, obj *moejs.Object) error {
	if restore := r.suppressThenProp(vm, obj, false); restore != nil {
		defer restore()
	}
	_, err := vm.Realm().CallObject(resolveFn, moejs.Undefined(), []moejs.Value{objVal(obj)})
	return err
}

// settleResolvedAwaitValue settles an internal host await promise with val while
// HoldJobs is active, temporarily suppressing any "then" property on val so
// plain objects and mutated then properties are never re-read or re-assimilated
// before the awaiting async function resumes and observes the restored object.
func (r *Runtime) settleResolvedAwaitValue(vm *moejs.Runtime, p *moejs.Object, val moejs.Value) error {
	if val.IsObject() {
		if restore := r.suppressThenProp(vm, val.AsObject(), true); restore != nil {
			defer restore()
		}
	}
	return vm.Realm().SettlePromise(p, val, false)
}

func (r *Runtime) resolvePromiseValue(rlm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
	target := moejs.Arg(args, 0)
	resolveVal := moejs.Arg(args, 1)
	rejectVal := moejs.Arg(args, 2)
	value := moejs.Arg(args, 3)
	adoptVal := moejs.Arg(args, 4)
	boxVal := moejs.Arg(args, 5)

	if !isCallable(resolveVal) || !isCallable(rejectVal) {
		return moejs.Undefined(), nil
	}
	resolveFn := resolveVal.AsObject()
	rejectFn := rejectVal.AsObject()

	if !target.IsUndefined() && sameValue(value, target) {
		_, err := rlm.CallObject(rejectFn, moejs.Undefined(), []moejs.Value{objVal(newTypeError(rlm, "Promise self-resolution"))})
		return moejs.Undefined(), err
	}
	if !value.IsObject() {
		_, err := rlm.CallObject(resolveFn, moejs.Undefined(), []moejs.Value{value})
		return moejs.Undefined(), err
	}
	obj := value.AsObject()
	kind, _, desc := r.lookupThenProp(r.loop.vm, obj)
	switch kind {
	case thenPropMissing:
		_, err := rlm.CallObject(resolveFn, moejs.Undefined(), []moejs.Value{value})
		return moejs.Undefined(), err
	case thenPropData:
		if isCallable(desc.value) && isCallable(adoptVal) {
			_, err := rlm.CallObject(adoptVal.AsObject(), moejs.Undefined(), []moejs.Value{value, desc.value, target, resolveVal, rejectVal, boxVal})
			return moejs.Undefined(), err
		}
		_, err := rlm.CallObject(resolveFn, moejs.Undefined(), []moejs.Value{value})
		return moejs.Undefined(), err
	case thenPropAccessor, thenPropProxy:
		thenVal, err := getProp(rlm, obj, "then")
		if err != nil {
			if ex, ok := err.(*moejs.Exception); ok {
				_, rErr := rlm.CallObject(rejectFn, moejs.Undefined(), []moejs.Value{ex.Value})
				return moejs.Undefined(), rErr
			}
			// Propagate interrupts or internal errors without turning them into rejections.
			return moejs.Undefined(), err
		}
		if isCallable(thenVal) && isCallable(adoptVal) {
			_, aErr := rlm.CallObject(adoptVal.AsObject(), moejs.Undefined(), []moejs.Value{value, thenVal, target, resolveVal, rejectVal, boxVal})
			return moejs.Undefined(), aErr
		}
		return moejs.Undefined(), r.fulfillWithoutSecondThen(r.loop.vm, resolveFn, obj)
	}
	return moejs.Undefined(), nil
}

// An explicit await must resume normally even on rejection when guardAwait
// emits checksResume=true; otherwise native await jumps straight to user
// catch/finally before cancellation is checked.
//
// When inlineOrigin is true (created ONLY by the private AST await guard with
// a non-nil ownerFrame, NEVER by globalThis["<doro:await>"]), the completion
// is strictly single-use and bound to ownerFrame so resume() enters ownerFrame
// once and every exit path (next await, for-await, return, throw) clears
// execScope synchronously before control returns to MoeJS's microtask drain.
type awaitCompletion struct {
	value        moejs.Value
	rejected     bool
	inlineOrigin bool
	consumed     bool
	ownerFrame   *asyncSliceFrame
	origin       asyncScope
}

func (out *awaitCompletion) box(rlm *moejs.Realm) moejs.Value {
	box := rlm.NewObjectWithProto(nil)
	box.SetInternal(out)
	return objVal(box)
}

func extractSliceFrame(v moejs.Value) *asyncSliceFrame {
	if !v.IsObject() {
		return nil
	}
	f, _ := v.AsObject().Internal().(*asyncSliceFrame)
	return f
}

// shieldInternalPromise sets a private, unexposed Promise's constructor to the
// frozen null-proto internalZeroCtor (never r.promiseCtor) so subscribing via
// native promiseThen never invokes user-mutated Promise[Symbol.species] and
// never exposes NativePromise to user JavaScript.
func (r *Runtime) shieldInternalPromise(vm *moejs.Runtime, obj *moejs.Object) {
	if obj == nil || r.loop.internalZeroCtor == nil {
		return
	}
	_ = defineDataProp(vm.Realm(), obj, "constructor", objVal(r.loop.internalZeroCtor), false, false, false)
}

// newPrivateAwaitPromise creates a pending host Promise whose own `constructor`
// is non-writable/non-enumerable/non-configurable frozen NativePromise so MoeJS
// `awaitTarget` attaches the awaiting asyncFrame synchronously (zero droppable
// PromiseResolveThenableJob) and user JS cannot poison NativePromise[Symbol.species]
// or inject a custom resolver before awaitExit.
func (r *Runtime) newPrivateAwaitPromise(vm *moejs.Runtime) (*moejs.Object, moejs.Value) {
	rlm := vm.Realm()
	p := rlm.NewHostPromise()
	_ = defineDataProp(rlm, p, "constructor", objVal(r.promiseCtor), false, false, false)
	return p, objVal(p)
}

func (r *Runtime) makeAwaitRetFunc(vm *moejs.Runtime) *moejs.Object {
	rlm := vm.Realm()
	return makeHostFunc(rlm, "ret", 1, func(rm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		val := moejs.Arg(args, 0)
		if !val.IsObject() || nativePromise(val) != nil {
			return val, nil
		}
		obj := val.AsObject()
		kind, _, desc := r.lookupThenProp(vm, obj)
		switch kind {
		case thenPropMissing:
			return val, nil
		case thenPropData:
			if !isCallable(desc.value) {
				return val, nil
			}
		}
		if r.loop.assimilateThenable == nil {
			return val, nil
		}
		return rm.CallObject(r.loop.assimilateThenable, moejs.Undefined(), []moejs.Value{val})
	})
}

func (r *Runtime) detectCallerModuleReferrer(rm *moejs.Realm) string {
	if rm == nil {
		return ""
	}
	errObj := rm.NewError(moejsengine.KindError, "")
	ed := errObj.ErrorData()
	if ed == nil {
		return ""
	}
	for _, f := range ed.Frames() {
		code := f.Code()
		if code == nil || code.Source == nil {
			continue
		}
		name := code.Source.Name
		if name == "" || name == bootstrapFilename || name == "<eval>" {
			continue
		}
		if r.esmLoader != nil {
			if _, ok := r.esmLoader.compiled[name]; ok {
				return name
			}
		}
		if r.modLoader != nil {
			if _, ok := r.modLoader.cache[name]; ok {
				return name
			}
		}
		if strings.HasPrefix(name, "/") || strings.HasPrefix(name, "doro-pkg://") || strings.HasPrefix(name, "node:") {
			return name
		}
		return ""
	}
	return ""
}

func (r *Runtime) makeRewriteEvalFunc(vm *moejs.Runtime) *moejs.Object {
	rlm := vm.Realm()
	return makeHostFunc(rlm, "rewriteEval", 2, func(rm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		callee := moejs.Arg(args, 0)
		arg := moejs.Arg(args, 1)
		if r.origEvalFn == nil || !callee.IsObject() || callee.AsObject() != r.origEvalFn || !arg.IsString() {
			return arg, nil
		}
		referrerID := ""
		if refArg := moejs.Arg(args, 2); refArg.IsString() {
			referrerID = refArg.AsString().GoString()
		}
		if referrerID == "" {
			referrerID = r.detectCallerModuleReferrer(rm)
		}
		src := arg.AsString().GoString()
		rewritten := rewriteEvalSourceWithReferrer(src, referrerID)
		if rewritten == src {
			return arg, nil
		}
		return strVal(rewritten), nil
	})
}

func (r *Runtime) formatStaticMissingExportMessage(spec, exportName string) string {
	base := fmt.Sprintf("The requested module '%s' does not provide an export named '%s'", spec, exportName)
	if r.esmLoader == nil || spec == "" {
		return base
	}
	isCJS := false
	if mod := r.esmLoader.resolvedCache[esmResolveCacheKey{spec: spec, dynamic: false}]; mod != nil {
		if rec := r.esmLoader.byModule[mod]; rec != nil {
			isCJS = rec.format == ESMFormatCJS
		}
	} else if res, err := r.esmLoader.resolveWithFallback(ESMResolveRequest{
		Specifier: spec,
		Dynamic:   false,
	}); err == nil && res != nil && res.Format == ESMFormatCJS {
		isCJS = true
	} else if rec := r.esmLoader.compiled[spec]; rec != nil && rec.format == ESMFormatCJS {
		isCJS = true
	}
	if !isCJS {
		return base
	}
	return fmt.Sprintf(
		"Named export '%s' not found. The requested module '%s' is a CommonJS module, which may not support all module.exports as named exports. CommonJS modules can always be imported via the default export, for example using: import pkg from '%s'; const { %s } = pkg;",
		exportName, spec, spec, exportName,
	)
}

func (r *Runtime) makeAwaitUnwrapFunc(vm *moejs.Runtime) *moejs.Object {
	rlm := vm.Realm()
	return makeHostFunc(rlm, "u", 1, func(rm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		fn := moejs.Arg(args, 0)
		if !isCallable(fn) {
			return moejs.Undefined(), nil
		}
		return rm.CallObject(fn.AsObject(), moejs.Undefined(), nil)
	})
}

// makePublicAwaitGuard builds the immutable guard installed on
// globalThis["<doro:await>"]. Because user JS can read globalThis["<doro:await>"],
// it NEVER enables inline slice framing, NEVER exposes enter/exit, NEVER produces
// an inlineOrigin completion box, and NEVER modifies execScope in resume(); every
// await through it runs strictly isolated via enqueueAwaitJob.
func (r *Runtime) makePublicAwaitGuard(vm *moejs.Runtime) moejs.Value {
	rlm := vm.Realm()
	guard := makeHostFunc(rlm, "awaitGuard", 2, func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		if len(args) == 0 {
			_, pendingVal := r.newPrivateAwaitPromise(vm)
			return pendingVal, nil
		}
		return r.gateAwait(vm, moejs.Arg(args, 0), toBoolean(moejs.Arg(args, 1)), nil)
	})
	resume := makeHostFunc(rlm, "resume", 1, func(rm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		val := moejs.Arg(args, 0)
		var out *awaitCompletion
		if val.IsObject() {
			if c, ok := val.AsObject().Internal().(*awaitCompletion); ok {
				out = c
			}
		}
		if r.loop.currentScopeCanceled() {
			if err := rm.CheckInterrupt(); err != nil {
				return moejs.Undefined(), err
			}
			return moejs.Undefined(), nil
		}
		if out != nil {
			if out.rejected {
				return moejs.Undefined(), &moejs.Exception{Value: out.value}
			}
			val = out.value
		}
		return objVal(makeHostFunc(rm, "unwrap", 0, func(_ *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
			return val, nil
		})), nil
	})
	ret := r.makeAwaitRetFunc(vm)
	iter := makeHostFunc(rlm, "iter", 1, func(rm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		src := moejs.Arg(args, 0)
		if r.wrapAsyncIterFn == nil {
			return src, nil
		}
		return rm.CallObject(r.wrapAsyncIterFn, moejs.Undefined(), []moejs.Value{src, objVal(guard)})
	})
	_ = defineDataProp(rlm, guard, "resume", objVal(resume), false, false, false)
	_ = defineDataProp(rlm, guard, "ret", objVal(ret), false, false, false)
	_ = defineDataProp(rlm, guard, "iter", objVal(iter), false, false, false)
	_ = defineDataProp(rlm, guard, "u", objVal(r.makeAwaitUnwrapFunc(vm)), false, false, false)
	_ = defineDataProp(rlm, guard, "rewriteEval", objVal(r.makeRewriteEvalFunc(vm)), false, false, false)
	_ = defineDataProp(rlm, guard, "imp", objVal(r.makeDynamicImportFunc(vm)), false, false, false)
	return objVal(guard)
}

// makeAwaitGuard builds the private await guard passed exclusively into the
// synthetic outer arrow of AST-rewritten turns and CommonJS modules. It is
// never placed on globalThis, never passed in arguments, and unreachable from
// user JS, eval, or with(proxy).
func (r *Runtime) makeAwaitGuard(vm *moejs.Runtime) moejs.Value {
	rlm := vm.Realm()
	guard := makeHostFunc(rlm, "awaitGuard", 3, func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		frame := extractSliceFrame(moejs.Arg(args, 2))
		if len(args) == 0 {
			r.loop.exitSliceFrame(frame)
			_, pendingVal := r.newPrivateAwaitPromise(vm)
			return pendingVal, nil
		}
		return r.gateAwait(vm, moejs.Arg(args, 0), toBoolean(moejs.Arg(args, 1)), frame)
	})
	enter := makeHostFunc(rlm, "enter", 0, func(rm *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
		box := rm.NewObjectWithProto(nil)
		box.SetInternal(&asyncSliceFrame{})
		return objVal(box), nil
	})
	exit := makeHostFunc(rlm, "exit", 1, func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		r.loop.exitSliceFrame(extractSliceFrame(moejs.Arg(args, 0)))
		return moejs.Undefined(), nil
	})
	resume := makeHostFunc(rlm, "resume", 2, func(rm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		val := moejs.Arg(args, 0)
		frame := extractSliceFrame(moejs.Arg(args, 1))
		var out *awaitCompletion
		if val.IsObject() {
			if c, ok := val.AsObject().Internal().(*awaitCompletion); ok {
				out = c
			}
		}
		if out != nil && out.inlineOrigin {
			if out.consumed || frame == nil || out.ownerFrame != frame {
				return moejs.Undefined(), nil
			}
			out.consumed = true
			if r.loop.IsScopeCanceled(out.origin.id) {
				if err := rm.CheckInterrupt(); err != nil {
					return moejs.Undefined(), err
				}
				return moejs.Undefined(), nil
			}
			r.loop.enterSliceFrame(frame, out.origin)
		}
		if r.loop.currentScopeCanceled() {
			r.loop.exitSliceFrame(frame)
			if err := rm.CheckInterrupt(); err != nil {
				return moejs.Undefined(), err
			}
			return moejs.Undefined(), nil
		}
		if out != nil {
			if out.rejected {
				return moejs.Undefined(), &moejs.Exception{Value: out.value}
			}
			val = out.value
		}
		return objVal(makeHostFunc(rm, "unwrap", 0, func(_ *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
			return val, nil
		})), nil
	})
	ret := r.makeAwaitRetFunc(vm)
	iter := makeHostFunc(rlm, "iter", 2, func(rm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		src := moejs.Arg(args, 0)
		if r.wrapAsyncIterFn == nil {
			return src, nil
		}
		return rm.CallObject(r.wrapAsyncIterFn, moejs.Undefined(), []moejs.Value{src, objVal(guard), moejs.Arg(args, 1)})
	})
	impStatic := makeHostFunc(rlm, "impStatic", 2, func(rm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		return r.handleDynamicImportCall(vm, rm, moejs.Arg(args, 0), moejs.Undefined(), moejs.Arg(args, 1), true)
	})
	isRejected := makeHostFunc(rlm, "isRejected", 1, func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		if p := nativePromise(moejs.Arg(args, 0)); p != nil {
			if st, _, ok := p.PromiseResult(); ok && st == moejs.PromiseRejected {
				return moejs.Bool(true), nil
			}
		}
		return moejs.Bool(false), nil
	})
	silence := makeHostFunc(rlm, "silence", 0, func(rm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		noop := makeHostFunc(rm, "noop", 1, func(_ *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
			return moejs.Undefined(), nil
		})
		for _, a := range args {
			if p := nativePromise(a); p != nil {
				delete(r.rejectionTracker, p)
				_, _ = r.subscribeTracked(rm, moejs.Undefined(), []moejs.Value{a, moejs.Undefined(), objVal(noop)})
			}
		}
		return moejs.Undefined(), nil
	})
	commitLiveImports := makeHostFunc(rlm, "commitLiveImports", 1, func(rm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		itemsVal := moejs.Arg(args, 0)
		if !itemsVal.IsObject() {
			return moejs.Undefined(), throwTypeError(rm, "invalid live import batch")
		}
		itemsObj := itemsVal.AsObject()
		itemLenVal, ok := itemsObj.GetOwnDataValue(rm.KeyFromGoString("length"))
		if !ok {
			return moejs.Undefined(), throwTypeError(rm, "invalid live import batch")
		}
		itemLen := int(itemLenVal.AsNumber())
		var flatEntries []moejs.Value
		for i := 0; i < itemLen; i++ {
			itemVal, ok := itemsObj.GetOwnDataValue(moejsengine.IndexKey(uint32(i)))
			if !ok || !itemVal.IsObject() {
				return moejs.Undefined(), throwTypeError(rm, "invalid live import entry")
			}
			itemObj := itemVal.AsObject()
			specVal, ok0 := itemObj.GetOwnDataValue(moejsengine.IndexKey(0))
			nsVal, ok1 := itemObj.GetOwnDataValue(moejsengine.IndexKey(1))
			bindingsVal, ok2 := itemObj.GetOwnDataValue(moejsengine.IndexKey(2))
			if !ok0 || !specVal.IsString() || !ok2 || !bindingsVal.IsObject() {
				return moejs.Undefined(), throwTypeError(rm, "invalid live import entry")
			}
			bindingsObj := bindingsVal.AsObject()
			bLenVal, ok := bindingsObj.GetOwnDataValue(rm.KeyFromGoString("length"))
			if !ok {
				return moejs.Undefined(), throwTypeError(rm, "invalid live import bindings")
			}
			bLen := int(bLenVal.AsNumber())
			if bLen == 0 {
				// Side-effect-only import (which may export a callable `then`
				// that assimilates dynamic import() to a non-namespace value).
				continue
			}
			if !ok1 || !nsVal.IsObject() {
				return moejs.Undefined(), throwTypeError(rm, "invalid live import entry")
			}
			spec := specVal.AsString().GoString()
			nsObj := nsVal.AsObject()
			if !nsObj.IsModuleNamespace() || (r.esmLoader != nil && !r.esmLoader.isVerifiedNamespace(nsObj)) {
				return moejs.Undefined(), throwTypeError(rm, "invalid module namespace")
			}
			nsKeys, err := rm.OwnKeys(nsObj)
			if err != nil {
				return moejs.Undefined(), err
			}
			for j := 0; j < bLen; j++ {
				bVal, ok := bindingsObj.GetOwnDataValue(moejsengine.IndexKey(uint32(j)))
				if !ok || !bVal.IsObject() {
					return moejs.Undefined(), throwTypeError(rm, "invalid live import binding")
				}
				bObj := bVal.AsObject()
				localVal, okL := bObj.GetOwnDataValue(moejsengine.IndexKey(0))
				expVal, okE := bObj.GetOwnDataValue(moejsengine.IndexKey(1))
				isNSVal, okN := bObj.GetOwnDataValue(moejsengine.IndexKey(2))
				if !okL || !localVal.IsString() || !okE || !expVal.IsString() || !okN {
					return moejs.Undefined(), throwTypeError(rm, "invalid live import binding")
				}
				isNS := toBoolean(isNSVal)
				exportName := expVal.AsString().GoString()
				if !isNS {
					wantKey := rm.KeyFromGoString(exportName)
					if !slices.Contains(nsKeys, wantKey) {
						msg := r.formatStaticMissingExportMessage(spec, exportName)
						return moejs.Undefined(), rm.SyntaxError("%s", msg)
					}
				}
				flatEntries = append(flatEntries, objVal(rm.NewArrayFromSlice([]moejs.Value{
					localVal,
					nsVal,
					expVal,
					moejs.Bool(isNS),
				})))
			}
		}
		if len(flatEntries) == 0 || r.commitLiveImportsFn == nil {
			return moejs.Undefined(), nil
		}
		return rm.CallObject(r.commitLiveImportsFn, moejs.Undefined(), []moejs.Value{objVal(rm.NewArrayFromSlice(flatEntries))})
	})
	_ = defineDataProp(rlm, guard, "enter", objVal(enter), false, false, false)
	_ = defineDataProp(rlm, guard, "exit", objVal(exit), false, false, false)
	_ = defineDataProp(rlm, guard, "resume", objVal(resume), false, false, false)
	_ = defineDataProp(rlm, guard, "ret", objVal(ret), false, false, false)
	_ = defineDataProp(rlm, guard, "iter", objVal(iter), false, false, false)
	_ = defineDataProp(rlm, guard, "rewriteEval", objVal(r.makeRewriteEvalFunc(vm)), false, false, false)
	_ = defineDataProp(rlm, guard, "impStatic", objVal(impStatic), false, false, false)
	_ = defineDataProp(rlm, guard, "isRejected", objVal(isRejected), false, false, false)
	_ = defineDataProp(rlm, guard, "silence", objVal(silence), false, false, false)
	_ = defineDataProp(rlm, guard, "commitLiveImports", objVal(commitLiveImports), false, false, false)
	_ = defineDataProp(rlm, guard, "imp", objVal(r.makeDynamicImportFunc(vm)), false, false, false)
	return objVal(guard)
}

func (r *Runtime) gateAwait(vm *moejs.Runtime, arg moejs.Value, checksResume bool, frame *asyncSliceFrame) (moejs.Value, error) {
	rlm := vm.Realm()
	if r.loop.currentScopeCanceled() {
		r.loop.exitSliceFrame(frame)
		_, pendingVal := r.newPrivateAwaitPromise(vm)
		return pendingVal, nil
	}
	origin := r.loop.effectiveOrigin(rlm)
	if origin.id == 0 && origin.hosts == nil {
		r.loop.exitSliceFrame(frame)
		return arg, nil
	}
	// On any non-error return from gateAwait, the awaiting async function is
	// about to execute native OpAwait and suspend back to MoeJS's drainJobs.
	// Synchronously pop any active inline slice frame before returning so
	// execScope is always cleared before the next microtask runs.
	// On a synchronous throw inside gateAwait (e.g. constructor getter), keep
	// frame active so user catch runs with origin and outer finally pops it.
	popFrameOnSuspend := func(v moejs.Value) (moejs.Value, error) {
		r.loop.exitSliceFrame(frame)
		return v, nil
	}
	isolate := !checksResume || frame == nil || r.loop.mayShareBatch()

	var (
		srcVal              moejs.Value
		srcObj              *moejs.Object
		alreadySettled      bool
		settledVal          moejs.Value
		settledRejected     bool
		skipNativeThenOnSrc bool
	)

	if !arg.IsObject() {
		if !isolate {
			return popFrameOnSuspend((&awaitCompletion{value: arg, inlineOrigin: true, ownerFrame: frame, origin: origin}).box(rlm))
		}
		alreadySettled = true
		settledVal = arg
	} else if p := nativePromise(arg); p == nil {
		res, err := rlm.CallObject(r.promiseResolve, objVal(r.promiseCtor), []moejs.Value{arg})
		if err != nil {
			return moejs.Undefined(), err
		}
		srcVal = res
		srcObj = nativePromise(res)
		if !isolate && srcObj != nil {
			if st, fv, ok := srcObj.PromiseResult(); ok && st == moejs.PromiseFulfilled {
				return popFrameOnSuspend((&awaitCompletion{value: fv, inlineOrigin: true, ownerFrame: frame, origin: origin}).box(rlm))
			}
		}
		r.shieldInternalPromise(vm, srcObj)
	} else {
		ctorKind, _, ctorDesc := r.lookupProp(vm, p, "constructor")
		switch ctorKind {
		case thenPropData:
			if r.isBuiltinPromiseCtor(ctorDesc.value) {
				if !isolate {
					if st, fv, ok := p.PromiseResult(); ok && st == moejs.PromiseFulfilled {
						return popFrameOnSuspend((&awaitCompletion{value: fv, inlineOrigin: true, ownerFrame: frame, origin: origin}).box(rlm))
					}
				}
				srcVal = arg
				srcObj = p
				if !r.isStandardPromiseSpecies() {
					skipNativeThenOnSrc = true
				}
			} else {
				res, err := rlm.CallObject(r.promiseResolve, objVal(r.promiseCtor), []moejs.Value{arg})
				if err != nil {
					return moejs.Undefined(), err
				}
				srcVal = res
				srcObj = nativePromise(res)
				if !isolate && srcObj != nil {
					if st, fv, ok := srcObj.PromiseResult(); ok && st == moejs.PromiseFulfilled {
						return popFrameOnSuspend((&awaitCompletion{value: fv, inlineOrigin: true, ownerFrame: frame, origin: origin}).box(rlm))
					}
				}
				if srcObj != nil && srcObj != p {
					r.shieldInternalPromise(vm, srcObj)
				}
			}
		case thenPropMissing:
			res, err := rlm.CallObject(r.promiseResolve, objVal(r.promiseCtor), []moejs.Value{arg})
			if err != nil {
				return moejs.Undefined(), err
			}
			srcVal = res
			srcObj = nativePromise(res)
			if !isolate && srcObj != nil {
				if st, fv, ok := srcObj.PromiseResult(); ok && st == moejs.PromiseFulfilled {
					return popFrameOnSuspend((&awaitCompletion{value: fv, inlineOrigin: true, ownerFrame: frame, origin: origin}).box(rlm))
				}
			}
			if srcObj != nil && srcObj != p {
				r.shieldInternalPromise(vm, srcObj)
			}
		case thenPropAccessor, thenPropProxy:
			// Read constructor ONCE to match ECMAScript PromiseResolve.
			ctorVal, err := getProp(rlm, p, "constructor")
			if err != nil {
				return moejs.Undefined(), err
			}
			if r.isBuiltinPromiseCtor(ctorVal) {
				if !isolate {
					if st, fv, ok := p.PromiseResult(); ok && st == moejs.PromiseFulfilled {
						return popFrameOnSuspend((&awaitCompletion{value: fv, inlineOrigin: true, ownerFrame: frame, origin: origin}).box(rlm))
					}
				}
				srcVal = arg
				srcObj = p
				skipNativeThenOnSrc = true
			} else if r.loop.assimilateThenable != nil {
				res, err := rlm.CallObject(r.loop.assimilateThenable, moejs.Undefined(), []moejs.Value{arg})
				if err != nil {
					return moejs.Undefined(), err
				}
				srcVal = res
				srcObj = nativePromise(res)
				if !isolate && srcObj != nil {
					if st, fv, ok := srcObj.PromiseResult(); ok && st == moejs.PromiseFulfilled {
						return popFrameOnSuspend((&awaitCompletion{value: fv, inlineOrigin: true, ownerFrame: frame, origin: origin}).box(rlm))
					}
				}
				if srcObj != nil && srcObj != p {
					r.shieldInternalPromise(vm, srcObj)
				}
			} else {
				res, err := rlm.CallObject(r.promiseResolve, objVal(r.promiseCtor), []moejs.Value{arg})
				if err != nil {
					return moejs.Undefined(), err
				}
				srcVal = res
				srcObj = nativePromise(res)
			}
		}
	}

	wasInitiallySettled := alreadySettled
	if !wasInitiallySettled && srcObj != nil {
		if st, res, ok := srcObj.PromiseResult(); ok && st != moejs.PromisePending {
			wasInitiallySettled = true
			if skipNativeThenOnSrc {
				alreadySettled = true
				settledVal = res
				settledRejected = (st == moejs.PromiseRejected)
				if settledRejected {
					delete(r.rejectionTracker, srcObj)
				}
			}
		}
	}

	gatedObj, gatedVal := r.newPrivateAwaitPromise(vm)

	var settledOnce bool
	enqueueGatedSettlement := func(val moejs.Value, rejected bool) {
		if r.loop.onAwaitObserver != nil {
			r.loop.onAwaitObserver(origin.id)
		}
		if settledOnce || r.loop.IsScopeCanceled(origin.id) {
			return
		}
		settledOnce = true
		if wasInitiallySettled && !isolate && !r.loop.mayShareBatch() {
			// Single-turn fast path for synchronously-settled inputs (e.g. an already-
			// rejected Promise): settle gatedObj inline in the current microtask drain
			// to preserve exact native FIFO ordering relative to sibling .then() chains,
			// using a single-use frame-bound awaitCompletion cleared synchronously on exit.
			boxed := (&awaitCompletion{value: val, rejected: rejected, inlineOrigin: true, ownerFrame: frame, origin: origin}).box(rlm)
			_ = rlm.SettlePromise(gatedObj, boxed, false)
			return
		}
		r.loop.enqueueAwaitJobWithRoots(func(vm *moejs.Runtime) {
			if r.loop.IsScopeCanceled(origin.id) {
				return
			}
			rm := vm.Realm()
			r.loop.withAsyncScope(origin, func() {
				if r.loop.currentScopeCanceled() {
					return
				}
				// Queue a post-resumption sentinel microtask via MoeJS's native
				// queueMicrotask right after settling gatedObj in pure Go while
				// HoldJobs is active. Because gatedObj is a HostPromise (zero
				// user JS runs during SettlePromise) and the job queue is empty
				// at awaitJob entry, this guarantees strict FIFO order
				// [af, ..., clearFn] without touching Promise.prototype /
				// Symbol.species / globalThis.queueMicrotask:
				//   1. af resumes with l.execScope == origin.
				//   2. clearFn runs next and clears l.execScope to unattributed ({}).
				//   3. Any untracked dynamic eval/Function microtask woken by af
				//      (or by a user .then on gatedObj) runs after clearFn with
				//      unattributed scope.
				clearFn := makeHostFunc(rm, "awaitExit", 0, func(_ *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
					r.loop.clearExecScopeForDrain()
					return moejs.Undefined(), nil
				})

				rm.HoldJobs()
				var err error
				if checksResume {
					err = rm.SettlePromise(gatedObj, (&awaitCompletion{value: val, rejected: rejected}).box(rm), false)
				} else if rejected {
					err = rm.SettlePromise(gatedObj, val, true)
				} else {
					err = r.settleResolvedAwaitValue(vm, gatedObj, val)
				}
				var qErr error
				if err == nil {
					if r.loop.nativeQueueMicrotask != nil {
						_, qErr = rm.CallObject(r.loop.nativeQueueMicrotask, moejs.Undefined(), []moejs.Value{objVal(clearFn)})
					} else if r.loop.resolvedZero != nil {
						_, qErr = rm.CallObject(r.promiseThen, objVal(r.loop.resolvedZero), []moejs.Value{objVal(clearFn), objVal(clearFn)})
					}
				}
				if err != nil || qErr != nil {
					// Never drain microtasks with origin still active if settling
					// or attaching awaitExit failed.
					r.loop.clearExecScopeForDrain()
				}
				if err == nil {
					err = qErr
				}
				drainStackBase := len(r.loop.asyncStack)
				err = rm.ReleaseJobs(err)
				if len(r.loop.asyncStack) > drainStackBase {
					r.loop.restoreScopeOnExit(drainStackBase, asyncScope{}, 0, 0)
				}
				if err != nil && !isSoftInterrupt(err) {
					r.reportAsyncError(origin.id, err)
				}
			})
		}, val, objVal(gatedObj))
	}

	if alreadySettled {
		tickSrc := objVal(r.loop.resolvedZero)
		if r.loop.resolvedZero == nil {
			p, res, _ := vm.NewPromise()
			_ = res(moejs.Undefined())
			r.shieldInternalPromise(vm, nativePromise(p))
			tickSrc = p
		}
		val, rej := settledVal, settledRejected
		okCb := makeHostFunc(rlm, "awaitReady", 1, func(_ *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
			enqueueGatedSettlement(val, rej)
			return moejs.Undefined(), nil
		})
		if _, err := r.subscribeTracked(rlm, moejs.Undefined(), []moejs.Value{tickSrc, objVal(okCb), moejs.Undefined()}); err != nil {
			return moejs.Undefined(), err
		}
		return popFrameOnSuspend(gatedVal)
	}

	if srcObj == nil {
		return popFrameOnSuspend(arg)
	}

	if skipNativeThenOnSrc {
		// Pending ClassPromise with custom constructor accessor or mutated
		// Promise[Symbol.species]: observe via pendingSubs (strongly pinned until
		// settled/canceled) without invoking native promiseThen (which would
		// trigger an extra constructor/species read).
		var directSub *pendingReaction
		directSub = r.loop.registerDirectObserver(srcObj, origin, func(val moejs.Value, rejected bool) {
			if !r.loop.claimReactionExecution(directSub) {
				return
			}
			if rejected {
				delete(r.rejectionTracker, srcObj)
			}
			enqueueGatedSettlement(val, rejected)
		})
		return popFrameOnSuspend(gatedVal)
	}

	okCb := makeHostFunc(rlm, "awaitOk", 1, func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		enqueueGatedSettlement(moejs.Arg(args, 0), false)
		return moejs.Undefined(), nil
	})
	failCb := makeHostFunc(rlm, "awaitFail", 1, func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		enqueueGatedSettlement(moejs.Arg(args, 0), true)
		return moejs.Undefined(), nil
	})
	if _, err := r.subscribeTracked(rlm, moejs.Undefined(), []moejs.Value{srcVal, objVal(okCb), objVal(failCb)}); err != nil {
		return moejs.Undefined(), err
	}
	return popFrameOnSuspend(gatedVal)
}
