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
		return l.scopedReactionResult(result)
	})
}

// goja exits the reaction scope before it reads and calls result.then.
// For a foreign object result, let the derived Promise's own resolver do
// both in an isolated drain under the saved scope. Never pre-read then:
// even a non-callable getter must run once and keep the object's identity.
func (l *EventLoop) scopedReactionResult(result goja.Value) goja.Value {
	n := len(l.asyncStack)
	origin := l.execScope
	if _, object := result.(*goja.Object); !object || n == 0 || l.asyncStack[n-1].prevExec.id == origin.id {
		return result
	}
	bridge := l.vm.NewObject()
	then := l.vm.ToValue(func(c goja.FunctionCall) goja.Value {
		resolve, ok := goja.AssertFunction(c.Argument(0))
		if !ok {
			panic(l.vm.NewTypeError("expected a Promise resolver"))
		}
		l.awaitJobs = append(l.awaitJobs, func(*goja.Runtime) {
			l.withAsyncScope(origin, func() {
				if !l.currentScopeCanceled() {
					if _, err := resolve(goja.Undefined(), result); err != nil {
						panic(err)
					}
				}
			})
		})
		return goja.Undefined()
	})
	if err := bridge.DefineDataProperty("then", then, goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE); err != nil {
		panic(err)
	}
	return bridge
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
	scope := r.getScope(origin.id)
	if scope == nil || scope.outcomeSent.Load() {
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
	return r.privateAwaitPromise(vm.ToValue(gated))
}
