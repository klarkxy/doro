// Baseline reload settlement hooks for Wave 1 (#348).
// TODO(#350): complete full reload Promise settlement tracking in #350.
package moengine

import "github.com/MoeForge/moejs"

// Placeholder reload settlement hook injected into slotBootstrapJS.
// TODO(#350): wire full Promise.prototype.then reload settlement scoping in #350.
const reloadThenJS = ``

func (r *Runtime) trackSettlement(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
	owner := r.loop.execScope.reload
	if owner == nil || (!owner.aborted.Load() && (r.modLoader == nil || r.modLoader.reload == nil)) {
		return moejs.Bool(false), nil
	}
	return moejs.Bool(nativePromise(moejs.Arg(args, 0)) != nil), nil
}

func (r *Runtime) subscribe(rlm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
	pVal := moejs.Arg(args, 0)
	return rlm.CallObject(r.promiseThen, pVal, []moejs.Value{moejs.Arg(args, 1), moejs.Arg(args, 2)})
}
