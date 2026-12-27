package moengine

import (
	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"
)

// Wrap Promise.prototype.then after promiseReactionJS so subscriptions created
// during an active or rolled-back module reload scope both their reaction
// handlers and the derived promise's settlement (including species constructors
// and synchronous thenable getters) to the reload owner while still delegating
// through promiseReactionJS's tracked then (preserving pendingSubs / dropJobs
// recovery and tracked thenable assimilation).
const reloadThenJS = `
  const BasePromise = Promise;
  const species = Symbol.species;
  const prevThen = uncurryThis(BasePromise.prototype.then);
  function makeChild(source, executor, settle) {
    const ctor = source.constructor;
    const C = (ctor === undefined ? undefined : ctor[species]) ?? BasePromise;
    const guard = fn => typeof fn === "function" ? value => settle(fn, value) : fn;
    return new C((ok, bad) => executor(guard(ok), guard(bad)));
  }
  const then = {
    then(ok, bad) {
      "use strict";
      if (!trackSettlement(this)) return prevThen(this, ok, bad);
      return subscribe(this, ok, bad, makeChild, prevThen);
    }
  }.then;
  defineProp(BasePromise.prototype, "then", makeDataDesc(then, true, false, true));
`

func (r *Runtime) trackSettlement(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
	owner := r.loop.execScope.reload
	if owner == nil || (!owner.aborted.Load() && (r.modLoader == nil || r.modLoader.reload == nil)) {
		return moejs.Bool(false), nil
	}
	return moejs.Bool(nativePromise(moejs.Arg(args, 0)) != nil), nil
}

func (l *EventLoop) guardSettlement(rlm *moejs.Realm, owner *evalScope) *moejs.Object {
	return makeHostFunc(rlm, "guardSettlement", 2, func(rm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		if owner != nil && owner.aborted.Load() {
			previous := l.execScope.reload
			l.execScope.reload = owner
			defer func() { l.execScope.reload = previous }()
		}
		fnVal := moejs.Arg(args, 0)
		if !isCallable(fnVal) {
			return moejs.Undefined(), nil
		}
		return rm.CallObject(fnVal.AsObject(), moejs.Undefined(), []moejs.Value{moejs.Arg(args, 1)})
	})
}

func (r *Runtime) subscribe(rlm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
	pVal := moejs.Arg(args, 0)
	if !pVal.IsObject() {
		return moejs.Undefined(), throwTypeError(rlm, "Promise.prototype.then called on non-object")
	}
	p := pVal.AsObject()
	okVal := moejs.Arg(args, 1)
	badVal := moejs.Arg(args, 2)
	childVal := moejs.Arg(args, 3)
	prevThenVal := moejs.Arg(args, 4)

	l := r.loop
	origin := asyncScope{id: l.CurrentExecScope(), hosts: l.execScope.hosts, reload: l.execScope.reload}
	wrapHandler := func(h moejs.Value) moejs.Value {
		if !isCallable(h) {
			return h
		}
		fn := h.AsObject()
		return objVal(makeHostFunc(rlm, "reloadReaction", 1, func(rm *moejs.Realm, _ moejs.Value, rArgs []moejs.Value) (moejs.Value, error) {
			if l.IsScopeCanceled(origin.id) {
				return moejs.Undefined(), nil
			}
			var out moejs.Value
			var err error
			l.withAsyncScope(origin, func() {
				if l.currentScopeCanceled() {
					return
				}
				out, err = l.callWithDepthLimit(func() (moejs.Value, error) {
					return rm.CallObject(fn, moejs.Undefined(), rArgs)
				})
			})
			return out, err
		}))
	}

	var restore func()
	invokeChild := func(rm *moejs.Realm, cArgs []moejs.Value) (moejs.Value, error) {
		// Restore before reading the real constructor, invoking any user
		// code or registering the subscription, even for reentrant species.
		if restore != nil {
			restore()
			restore = nil
		}
		if !isCallable(childVal) {
			return moejs.Undefined(), throwTypeError(rm, "child constructor helper is not callable")
		}
		return rm.CallObject(childVal.AsObject(), moejs.Undefined(), []moejs.Value{
			pVal, moejs.Arg(cArgs, 0), objVal(l.guardSettlement(rm, origin.reload)),
		})
	}
	bridge := rlm.NewNativeConstructor(
		moejsengine.FromGoString("Promise"),
		1,
		func(rm *moejs.Realm, _ moejs.Value, cArgs []moejs.Value) (moejs.Value, error) {
			return invokeChild(rm, cArgs)
		},
		func(rm *moejs.Realm, cArgs []moejs.Value, _ *moejs.Object) (moejs.Value, error) {
			return invokeChild(rm, cArgs)
		},
	)

	restore = r.routeSpecies(rlm, p, objVal(bridge))
	defer func() {
		if restore != nil {
			restore()
		}
	}()
	if isCallable(prevThenVal) {
		return rlm.CallObject(prevThenVal.AsObject(), moejs.Undefined(), []moejs.Value{pVal, wrapHandler(okVal), wrapHandler(badVal)})
	}
	return rlm.CallObject(r.promiseThen, pVal, []moejs.Value{wrapHandler(okVal), wrapHandler(badVal)})
}

// Native then is the public API for subscribing to an arbitrary promise.
// Only its synchronous species lookup sees the bridge. No script runs
// between installing it and restoring the property at constructor entry.
func (r *Runtime) routeSpecies(rlm *moejs.Realm, p *moejs.Object, bridge moejs.Value) func() {
	if p == nil || isJSProxy(p) {
		return nil
	}
	speciesKey := moejsengine.SymbolKey(moejsengine.SymSpecies)
	ctorKey := rlm.KeyFromGoString("constructor")

	carrier := rlm.NewObject()
	_ = defineDataPropKey(rlm, carrier, speciesKey, bridge, false, false, false)

	target := p
	desc, exists := target.GetOwnProperty(ctorKey)
	if !exists {
		if target.DefinePropertyOrThrow(rlm, ctorKey, makeDataDesc(objVal(carrier), true, false, true)) == nil {
			return func() { _ = target.Delete(rlm, ctorKey) }
		}
		// A non-extensible promise can inherit its constructor. Stop at
		// the first descriptor and never walk through a Proxy.
		for target = target.Proto(); target != nil; target = target.Proto() {
			if isJSProxy(target) {
				return nil
			}
			desc, exists = target.GetOwnProperty(ctorKey)
			if exists {
				break
			}
		}
	}
	if target == nil || !exists || (!desc.IsAccessorDescriptor() && desc.Value.IsUndefined()) {
		return nil
	}

	var patch moejsengine.PropertyDescriptor
	patch.SetValue(objVal(carrier))
	if target.DefinePropertyOrThrow(rlm, ctorKey, patch) == nil {
		saved := desc
		return func() { _ = target.DefinePropertyOrThrow(rlm, ctorKey, saved) }
	}

	// A read-only constructor can still hold a writable species data property.
	if !desc.IsAccessorDescriptor() && desc.Value.IsObject() {
		ctor := desc.Value.AsObject()
		if !isJSProxy(ctor) {
			sDesc, sExists := ctor.GetOwnProperty(speciesKey)
			if sExists && !sDesc.IsAccessorDescriptor() && !sDesc.Value.IsUndefined() {
				var spPatch moejsengine.PropertyDescriptor
				spPatch.SetValue(bridge)
				if ctor.DefinePropertyOrThrow(rlm, speciesKey, spPatch) == nil {
					savedSp := sDesc
					return func() { _ = ctor.DefinePropertyOrThrow(rlm, speciesKey, savedSp) }
				}
			}
		}
	}
	return nil
}
