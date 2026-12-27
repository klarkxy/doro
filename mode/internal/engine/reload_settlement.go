package engine

import (
	"reflect"

	"github.com/dop251/goja"
)

// goja calls AsyncContextTracker.Exited before invoking the child's resolve
// or reject. Scope just those calls, including the synchronous then getter.
// Holding cancellation until the next Resumed would also block unrelated
// thenable jobs, which have no tracker notifications at all.
const reloadThenJS = `
  const BasePromise = Promise;
  const species = Symbol.species;
  const nativeThen = uncurryThis(BasePromise.prototype.then);
  function makeChild(source, executor, settle) {
    const ctor = source.constructor;
    const C = (ctor === undefined ? undefined : ctor[species]) ?? BasePromise;
    const guard = fn => typeof fn === "function" ? value => settle(fn, value) : fn;
    return new C((ok, bad) => executor(guard(ok), guard(bad)));
  }
  const then = {
    then(ok, bad) {
      "use strict";
      if (!trackSettlement(this)) return nativeThen(this, ok, bad);
      return subscribe(this, ok, bad, makeChild);
    }
  }.then;
  defineProp(BasePromise.prototype, "then", makeDataDesc(then, true, false, true));
`

func (r *Runtime) trackSettlement(call goja.FunctionCall) goja.Value {
	owner := r.loop.execScope.reload
	if owner == nil || (!owner.aborted.Load() && r.modLoader.reload == nil) {
		return goja.Undefined()
	}
	obj, ok := call.Argument(0).(*goja.Object)
	return r.loop.vm.ToValue(ok && obj.ExportType() == reflect.TypeFor[*goja.Promise]())
}

func (l *EventLoop) guardSettlement(owner *evalScope) goja.Value {
	return l.vm.ToValue(func(call goja.FunctionCall) goja.Value {
		if owner.aborted.Load() {
			previous := l.execScope.reload
			l.execScope.reload = owner
			defer func() { l.execScope.reload = previous }()
		}
		fn, _ := goja.AssertFunction(call.Argument(0))
		v, err := fn(goja.Undefined(), call.Argument(1))
		if err != nil {
			panic(err)
		}
		return v
	})
}

func (r *Runtime) subscribe(call goja.FunctionCall) goja.Value {
	p := call.Argument(0).(*goja.Object)
	child, _ := goja.AssertFunction(call.Argument(3))
	vm := r.loop.vm
	var restore func()
	bridge := vm.ToValue(func(c goja.ConstructorCall) *goja.Object {
		// Restore before reading the real constructor, invoking any user
		// code or registering the subscription, even for reentrant species.
		restore()
		restore = nil
		v, err := child(goja.Undefined(), p, c.Argument(0), r.loop.guardSettlement(r.loop.execScope.reload))
		if err != nil {
			panic(err)
		}
		return v.(*goja.Object)
	})
	restore = r.routeSpecies(p, bridge)
	defer func() {
		if restore != nil {
			restore()
		}
	}()
	v, err := r.promiseThen(p, call.Argument(1), call.Argument(2))
	if err != nil {
		panic(err)
	}
	return v
}

// Native then is the public API for subscribing to an arbitrary promise.
// Only its synchronous species lookup sees the bridge. No script runs
// between installing it and restoring the property at constructor entry.
func (r *Runtime) routeSpecies(p *goja.Object, bridge goja.Value) func() {
	vm := r.loop.vm
	carrier := vm.NewObject()
	_ = carrier.DefineDataPropertySymbol(goja.SymSpecies, bridge, goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
	desc := r.safeOwnPropDesc(vm, p, "constructor")
	if !desc.exists && desc.readErr == nil {
		if p.DefineDataProperty("constructor", carrier, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_FALSE) == nil {
			return func() { _ = p.Delete("constructor") }
		}
		// A non-extensible promise can inherit its constructor. Stop at
		// the first descriptor and never walk through a Proxy.
		for p = p.Prototype(); p != nil; p = p.Prototype() {
			desc = r.safeOwnPropDesc(vm, p, "constructor")
			if desc.exists || desc.readErr != nil {
				break
			}
		}
	}
	// An undefined value can also be an accessor with no getter or setter.
	// Leave ambiguous descriptors alone rather than changing their kind.
	if !desc.exists || desc.readErr != nil || (!desc.isAccessor && goja.IsUndefined(desc.value)) {
		return nil
	}
	const keep = goja.FLAG_NOT_SET
	if p.DefineDataProperty("constructor", carrier, keep, keep, keep) == nil {
		if desc.isAccessor {
			return func() { _ = p.DefineAccessorProperty("constructor", desc.getter, desc.setter, keep, keep) }
		}
		return func() { _ = p.DefineDataProperty("constructor", desc.value, keep, keep, keep) }
	}
	// A read-only constructor can still hold a writable species data property.
	if ctor, ok := desc.value.(*goja.Object); ok && !isJSProxy(ctor) {
		s := r.safeOwnPropDescKey(ctor, goja.SymSpecies)
		if s.exists && !s.isAccessor && s.readErr == nil && !goja.IsUndefined(s.value) &&
			ctor.DefineDataPropertySymbol(goja.SymSpecies, bridge, keep, keep, keep) == nil {
			return func() { _ = ctor.DefineDataPropertySymbol(goja.SymSpecies, s.value, keep, keep, keep) }
		}
	}
	return nil
}
