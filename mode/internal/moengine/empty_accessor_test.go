package moengine

import (
	"strings"
	"testing"
)

func TestEmptyAccessorPreviewAndSnapshots(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{SamplePreviews: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	mustEval(t, r, `
		const empty = Object.defineProperty({}, "field", {get: undefined, set: undefined, enumerable: true});
		const data = Object.defineProperty({}, "field", {value: undefined, enumerable: true});
		const array = Object.defineProperty([], "0", {get: undefined, enumerable: true});
		const hidden = Object.defineProperty({}, "field", {set: undefined});
	`, nil)
	got := mustEval(t, r, `[undefined, empty, data, array]`, nil)
	raw, _ := got.Value.(string)
	if raw != `[ undefined, { field: [Getter] }, { field: undefined }, [ [Getter] ] ]` {
		t.Errorf("empty accessor versus data property preview: %q", raw)
	}
	checkPropertySnapshots(t, r, map[string]string{
		"empty": "accessor_property", "array": "accessor_property", "data": "undefined", "hidden": "",
	})
}

func TestEmptyAccessorInspectionAvoidsPrototypeHooks(t *testing.T) {
	for _, key := range []string{"get", "set", "value", "writable", "configurable", "enumerable"} {
		t.Run(key, func(t *testing.T) {
			r, err := NewRuntime(RuntimeOptions{SamplePreviews: true})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			// Own "_" before installing the hook to isolate preview and snapshots
			// from the independent history bookkeeping after a turn.
			got := mustEval(t, r, `
				_ = 0;
				let calls = 0;
				const empty = Object.defineProperty({}, "field", {get: undefined, set: undefined, enumerable: true});
				const data = {field: undefined, n: 1};
				const hidden = Object.defineProperty({n: 1}, "field", {get: undefined});
				(() => {
					const hook = Object.create(null);
					hook.get = hook.set = () => { calls++; throw Error("prototype hook") };
					hook.configurable = true;
					Object.defineProperty(Object.prototype, inputs.key, hook);
					return [undefined, empty, data, hidden];
				})()
			`, map[string]any{"key": key}).Value.(string)
			// MoeJS reads own property descriptors directly in Go without allocating
			// a JS descriptor object, so Object.prototype hooks never run and never
			// degrade inspection accuracy.
			if !strings.Contains(got, "{ field: [Getter] }") || !strings.Contains(got, "n: 1") {
				t.Errorf("unexpected preview under Object.prototype.%s hook: %s", key, got)
			}
			checkPropertySnapshots(t, r, map[string]string{"empty": "accessor_property", "data": "undefined", "hidden": ""})
			if calls := mustEval(t, r, `delete Object.prototype[inputs.key]; calls`, map[string]any{"key": key}); calls.Value != int64(0) {
				t.Fatalf("inspection invoked prototype hook %v times", calls.Value)
			}
		})
	}
}

func checkPropertySnapshots(t *testing.T, r *Runtime, want map[string]string) {
	t.Helper()
	items, err := r.InspectBindings(SnapshotOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		reason, ok := want[item.Name]
		if !ok {
			continue
		}
		if item.UnarchivedReason != reason || item.Restorable != (reason == "") {
			t.Errorf("snapshot %s: got restorable=%t reason=%q, want reason=%q", item.Name, item.Restorable, item.UnarchivedReason, reason)
		}
		delete(want, item.Name)
	}
	if len(want) != 0 {
		t.Fatalf("missing snapshots: %v", want)
	}
}

func TestEmptyAccessorUsesCapturedIntrinsics(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{SamplePreviews: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `
		let calls = 0;
		const empty = Object.defineProperty({}, "field", {get: undefined, enumerable: true});
		const data = {field: undefined};
		const hostile = () => { calls++; throw Error("unexpected call") };
		const parent = new Proxy({}, { get: hostile, getOwnPropertyDescriptor: hostile });
		const child = Object.create(parent, {field: {set: undefined, enumerable: true}});
		Object.getOwnPropertyDescriptor = Object.getPrototypeOf = hostile;
		Object.prototype.__lookupGetter__ = Object.prototype.__lookupSetter__ = hostile;
		Object.prototype.hasOwnProperty = Object.prototype.propertyIsEnumerable = hostile;
		[undefined, child, empty, data]
	`, nil)
	raw, _ := got.Value.(string)
	if !strings.Contains(raw, "field: [Getter]") || !strings.Contains(raw, "field: undefined") {
		t.Fatalf("unexpected preview with replaced intrinsics: %q", raw)
	}
	checkPropertySnapshots(t, r, map[string]string{"empty": "accessor_property", "data": "undefined"})
	if calls := mustEval(t, r, "calls", nil); calls.Value != int64(0) {
		t.Fatalf("user callbacks ran %v times", calls.Value)
	}
}

func TestSurrogateKeysDistinguishedInSnapshots(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	mustEval(t, r, `
		const mixed={["\ud800"]:undefined,["\ufffd"]:42,["\udc00"]:7};
		const hiddenLone=Object.defineProperty({["\ufffd"]:1},"\ud800",{get:undefined});
		Object.defineProperty(Object.prototype,"value",{configurable:true,value:0});
	`, nil)
	checkPropertySnapshots(t, r, map[string]string{"mixed": "lone_surrogate", "hiddenLone": ""})
	mustEval(t, r, `delete Object.prototype.value`, nil)
}
