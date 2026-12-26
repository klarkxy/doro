package engine

import (
	"reflect"

	"github.com/dop251/goja"
)

// guardReaction wraps a bootstrap JS closure, never a user-supplied object.
// goja drains a whole batch of Promise jobs together. An interrupt escaping
// the reaction would discard both its siblings and the next batch, including
// jobs belonging to other turns.
func (l *EventLoop) guardReaction(call goja.FunctionCall) goja.Value {
	// Object.Export provides the in-VM calling convention. AssertFunction
	// would re-enter the top-level microtask drain when the JS stack is empty.
	invoke := call.Argument(0).Export().(func(goja.FunctionCall) goja.Value)
	return l.vm.ToValue(func(args goja.FunctionCall) (result goja.Value) {
		if l.currentScopeCanceled() {
			return l.pendingPromise()
		}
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
	})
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
// A pending Promise or a reaction with no handler can conservatively keep
// another turn on the isolated path. No Promise or callback is retained.
func (l *EventLoop) mayShareBatch() bool {
	for _, frame := range l.asyncStack {
		if frame.prevExec.id != l.execScope.id {
			return true
		}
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

func isFulfilledPromise(v goja.Value) bool {
	return v.ExportType() == reflect.TypeFor[*goja.Promise]() &&
		v.Export().(*goja.Promise).State() == goja.PromiseStateFulfilled
}

func (r *Runtime) gateAwait(vm *goja.Runtime, arg goja.Value, checksResume bool) goja.Value {
	if r.loop.currentScopeCanceled() {
		return r.loop.pendingPromise()
	}
	id := r.loop.CurrentExecScope()
	scope := r.getScope(id)
	if scope == nil || scope.outcomeSent.Load() || r.promiseResolve == nil || r.promiseThen == nil || r.promiseCtor == nil {
		return arg
	}
	// Explicit awaits recheck cancellation on resume, so ready values
	// need no extra reaction. Rejections and implicit iterator awaits
	// must stay gated because they can bypass the resume check.
	inline := checksResume && !r.loop.mayShareBatch()
	if inline {
		// Let goja read the original promise's constructor just once.
		if _, ok := arg.(*goja.Object); !ok || isFulfilledPromise(arg) {
			return arg
		}
	}
	src, err := r.promiseResolve(r.promiseCtor, arg)
	if err != nil {
		panic(err) // preserve the original JS exception or VM interrupt
	}
	if inline && isFulfilledPromise(src) {
		// A plain object's then getter has already been read by resolve.
		return src
	}
	gated, resolve, reject := vm.NewPromise()
	onValue := func(rejected bool) func(goja.FunctionCall) goja.Value {
		return func(c goja.FunctionCall) goja.Value {
			if r.loop.currentScopeCanceled() {
				return goja.Undefined()
			}
			value := c.Argument(0)
			settle := resolve
			if checksResume {
				// A null prototype also prevents a second thenable lookup on
				// the result or a user-defined Object.prototype.then.
				box := vm.ToValue(&awaitCompletion{value, rejected}).ToObject(vm)
				if err := box.SetPrototype(nil); err != nil {
					panic(err)
				}
				value = box
			} else if rejected {
				settle = reject
			}
			// goja's implicit iterator await has no resume hook. Settle it
			// only in a fresh drain, immediately after the cancellation
			// check. No earlier queued subscriber can then interrupt between
			// this check and reading the iterator result.
			deliver := func() {
				if !r.loop.currentScopeCanceled() {
					_ = settle(value)
				}
			}
			if !checksResume || r.loop.mayShareBatch() {
				r.loop.awaitJobs = append(r.loop.awaitJobs, func(*goja.Runtime) {
					r.loop.WithScopeOnLoop(id, deliver)
				})
			} else {
				r.loop.WithScopeOnLoop(id, deliver)
			}
			return goja.Undefined()
		}
	}
	if checksResume && isFulfilledPromise(src) {
		// Promise.resolve already checked the constructor. Subscribing via
		// then would run the species getter even for a ready native await.
		value := src.Export().(*goja.Promise).Result()
		onValue(false)(goja.FunctionCall{Arguments: []goja.Value{value}})
	} else if _, err := r.promiseThen(src, vm.ToValue(onValue(false)), vm.ToValue(onValue(true))); err != nil {
		panic(err)
	}
	return vm.ToValue(gated)
}
