// Baseline MoeJS Promise reaction tracking & await guard for Wave 1 (#348).
// TODO(#345/#346): complete full Promise reaction tracking, species edge cases, and 42/42 soft-interrupt recovery in #345/#346.
package moengine

import (
	"cmp"
	"slices"
	"weak"

	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"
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
    return hasOwn(promiseProto, "constructor") &&
      reactionGetter(promiseProto, "constructor") === undefined &&
      promiseProto.constructor === PromiseCtor &&
      hasOwn(PromiseCtor, species) && reactionGetter(PromiseCtor, species) === speciesGetter;
  }
  const passValue = value => value, passError = reason => { throw reason };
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
        return then(this, ok, fail);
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
}

// pendingReaction tracks an ordinary Promise reaction, thenable adoption, or
// gateAwait observer until it starts running. If MoeJS's dropJobs clears the
// microtask queue after another turn interrupts, surviving turns' already-settled
// sources are replayed in ascending registration order.
type pendingReaction struct {
	id          uint64
	source      weak.Pointer[moejs.Object]
	origin      asyncScope
	onFulfilled *moejs.Object
	onRejected  *moejs.Object
	deliver     func(moejs.Value, bool)
	fired       bool
	tracked     bool
}

func (l *EventLoop) hasContinuations() bool {
	return len(l.awaitJobs) != 0
}

func (l *EventLoop) markHostContinuation() {}

func (l *EventLoop) mayShareBatch() bool {
	if l.sharedBatch {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.execScope.hosts == nil || l.pendingReactions != l.execScope.hosts.reactions
}

func (l *EventLoop) pendingPromise() moejs.Value {
	p, _, _ := l.vm.NewPromise()
	return p
}

// subscribeTracked wraps ordinary Promise reactions and tracks them in Go so
// scope attribution is restored explicitly on invocation and surviving turns
// recover if another turn interrupts and drops native microtasks.
func (r *Runtime) subscribeTracked(rlm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
	l := r.loop
	sourceVal := moejs.Arg(args, 0)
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

	origin := asyncScope{id: l.CurrentExecScope(), hosts: l.execScope.hosts, reload: l.execScope.reload}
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
			if !sub.fired {
				sub.fired = true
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
			if l.IsScopeCanceled(sub.origin.id) {
				return moejs.Undefined(), nil
			}
			var out moejs.Value
			var callErr error
			l.withAsyncScope(sub.origin, func() {
				if l.currentScopeCanceled() {
					return
				}
				out, callErr = l.callWithDepthLimit(func() (moejs.Value, error) {
					return rm.CallObject(target, moejs.Undefined(), rArgs)
				})
			})
			return out, callErr
		})
	}

	sub.onFulfilled = makeGuarded(okFn)
	sub.onRejected = makeGuarded(failFn)
	if l.pendingSubs != nil {
		l.pendingSubs[sub.id] = sub
	}
	if _, err := rlm.CallObject(r.promiseThen, sourceVal, []moejs.Value{objVal(sub.onFulfilled), objVal(sub.onRejected)}); err != nil {
		delete(l.pendingSubs, sub.id)
		return moejs.Undefined(), err
	}
	return moejs.Undefined(), nil
}

func (l *EventLoop) recoverDroppedReactions() {
	if len(l.pendingSubs) == 0 {
		return
	}
	type dropped struct {
		sub    *pendingReaction
		state  moejs.PromiseState
		result moejs.Value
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
		state, result, ok := p.PromiseResult()
		if !ok || state == moejs.PromisePending {
			continue
		}
		sub.fired = true
		delete(l.pendingSubs, id)
		if sub.tracked && sub.origin.hosts != nil && sub.origin.hosts.reactions > 0 {
			sub.origin.hosts.reactions--
			l.pendingReactions--
		}
		ready = append(ready, dropped{sub: sub, state: state, result: result})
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
		l.awaitJobs = append(l.awaitJobs, func(vm *moejs.Runtime) {
			rlm := vm.Realm()
			l.withAsyncScope(sub.origin, func() {
				if l.currentScopeCanceled() {
					return
				}
				if sub.deliver != nil {
					sub.deliver(result, state == moejs.PromiseRejected)
					return
				}
				fn := sub.onFulfilled
				if state == moejs.PromiseRejected {
					fn = sub.onRejected
				}
				if fn == nil {
					return
				}
				rlm.HoldJobs()
				_, err := rlm.CallObject(fn, moejs.Undefined(), []moejs.Value{result})
				l.clearExecScopeForDrain()
				err = rlm.ReleaseJobs(err)
				if err != nil {
					if _, interrupted := err.(*moejs.InterruptedError); !interrupted && l.onAsyncError != nil {
						l.onAsyncError(sub.origin.id, err)
					}
				}
			})
		})
	}
}

func (r *Runtime) resolvePromiseValue(rlm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
	target := moejs.Arg(args, 0)
	resolveVal := moejs.Arg(args, 1)
	rejectVal := moejs.Arg(args, 2)
	value := moejs.Arg(args, 3)
	adoptVal := moejs.Arg(args, 4)

	if !isCallable(resolveVal) || !isCallable(rejectVal) {
		return moejs.Undefined(), nil
	}
	resolveFn := resolveVal.AsObject()
	rejectFn := rejectVal.AsObject()

	if sameValue(value, target) {
		_, err := rlm.CallObject(rejectFn, moejs.Undefined(), []moejs.Value{objVal(newTypeError(rlm, "Promise self-resolution"))})
		return moejs.Undefined(), err
	}
	if !value.IsObject() {
		_, err := rlm.CallObject(resolveFn, moejs.Undefined(), []moejs.Value{value})
		return moejs.Undefined(), err
	}
	obj := value.AsObject()
	thenVal, err := getProp(rlm, obj, "then")
	if err != nil {
		if ex, ok := err.(*moejs.Exception); ok {
			_, rErr := rlm.CallObject(rejectFn, moejs.Undefined(), []moejs.Value{ex.Value})
			return moejs.Undefined(), rErr
		}
		return moejs.Undefined(), err
	}
	if isCallable(thenVal) && isCallable(adoptVal) {
		_, aErr := rlm.CallObject(adoptVal.AsObject(), moejs.Undefined(), []moejs.Value{value, thenVal, target, resolveVal, rejectVal})
		return moejs.Undefined(), aErr
	}
	_, rErr := rlm.CallObject(resolveFn, moejs.Undefined(), []moejs.Value{value})
	return moejs.Undefined(), rErr
}

type awaitCompletion struct {
	value    moejs.Value
	rejected bool
}

func (out *awaitCompletion) box(rlm *moejs.Realm) moejs.Value {
	box := rlm.NewObjectWithProto(nil)
	box.SetInternal(out)
	return objVal(box)
}

func (r *Runtime) makeAwaitGuard(vm *moejs.Runtime) moejs.Value {
	rlm := vm.Realm()
	guard := makeHostFunc(rlm, "awaitGuard", 2, func(rm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		return r.gateAwait(vm, moejs.Arg(args, 0), toBoolean(moejs.Arg(args, 1)))
	})
	resume := makeHostFunc(rlm, "resume", 1, func(rm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		if r.loop.currentScopeCanceled() {
			return moejs.Undefined(), nil
		}
		val := moejs.Arg(args, 0)
		if val.IsObject() {
			if out, ok := val.AsObject().Internal().(*awaitCompletion); ok {
				if out.rejected {
					return moejs.Undefined(), &moejs.Exception{Value: out.value}
				}
				val = out.value
			}
		}
		return objVal(makeHostFunc(rm, "unwrap", 0, func(_ *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
			return val, nil
		})), nil
	})
	iter := makeHostFunc(rlm, "iter", 1, func(rm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		src := moejs.Arg(args, 0)
		if r.wrapAsyncIterFn == nil {
			return src, nil
		}
		return rm.CallObject(r.wrapAsyncIterFn, moejs.Undefined(), []moejs.Value{src, objVal(guard)})
	})
	_ = defineDataProp(rlm, guard, "resume", objVal(resume), false, false, false)
	_ = defineDataProp(rlm, guard, "iter", objVal(iter), false, false, false)
	return objVal(guard)
}

func (r *Runtime) gateAwait(vm *moejs.Runtime, arg moejs.Value, checksResume bool) (moejs.Value, error) {
	if r.loop.currentScopeCanceled() {
		return r.loop.pendingPromise(), nil
	}
	origin := r.loop.execScope
	if origin.hosts == nil {
		return arg, nil
	}
	rlm := vm.Realm()
	pVal, resolve, reject := vm.NewPromise()

	// Resolve arg through wrapped Promise.resolve so thenables and primitives
	// settle cleanly through our tracked reaction pipeline.
	srcVal, err := rlm.CallObject(r.promiseResolve, objVal(r.promiseCtor), []moejs.Value{arg})
	if err != nil {
		return moejs.Undefined(), err
	}
	srcObj := nativePromise(srcVal)
	if srcObj == nil {
		return arg, nil
	}
	onDone := func(val moejs.Value, rejected bool) {
		if r.loop.IsScopeCanceled(origin.id) {
			return
		}
		r.loop.awaitJobs = append(r.loop.awaitJobs, func(vm *moejs.Runtime) {
			if r.loop.IsScopeCanceled(origin.id) {
				return
			}
			r.loop.withAsyncScope(origin, func() {
				if r.loop.currentScopeCanceled() {
					return
				}
				if checksResume {
					_ = resolve((&awaitCompletion{value: val, rejected: rejected}).box(vm.Realm()))
				} else if rejected {
					_ = reject(val)
				} else {
					_ = resolve(val)
				}
			})
		})
	}

	okCb := makeHostFunc(rlm, "awaitOk", 1, func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		onDone(moejs.Arg(args, 0), false)
		return moejs.Undefined(), nil
	})
	failCb := makeHostFunc(rlm, "awaitFail", 1, func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		onDone(moejs.Arg(args, 0), true)
		return moejs.Undefined(), nil
	})
	if _, err := r.subscribeTracked(rlm, moejs.Undefined(), []moejs.Value{srcVal, objVal(okCb), objVal(failCb)}); err != nil {
		return moejs.Undefined(), err
	}
	_ = moejsengine.PromisePending // ensure engine import stays active
	return pVal, nil
}
