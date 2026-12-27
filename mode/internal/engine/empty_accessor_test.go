package engine

import (
	"strings"
	"testing"
)

func TestEmptyAccessorHelpAndSnapshots(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `
		const empty = Object.defineProperty({}, "field", {get: undefined, set: undefined, enumerable: true});
		const data = Object.defineProperty({}, "field", {value: undefined, enumerable: true});
		const array = Object.defineProperty([], "0", {get: undefined, enumerable: true});
		const hidden = Object.defineProperty({}, "field", {set: undefined});
		[help(empty), help(data), help(array), help(hidden)].join("|")
	`, nil).Value
	if got != "{ field: [Getter] }|{ field: undefined }|[ [Getter] ]|{ field: [Getter] }" {
		t.Errorf("empty accessor versus data property: %v", got)
	}
	checkPropertySnapshots(t, r, map[string]string{
		"empty": "accessor_property", "array": "accessor_property", "data": "undefined", "hidden": "",
	})
}

func TestEmptyAccessorInspectionAvoidsPrototypeHooks(t *testing.T) {
	for _, key := range []string{"get", "set", "value", "writable", "configurable", "enumerable"} {
		t.Run(key, func(t *testing.T) {
			r, err := NewRuntime(RuntimeOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			// Own "_" before installing the hook to isolate help and snapshots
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
					return [help(empty), help(data), calls].join("|");
				})()
			`, map[string]any{"key": key}).Value.(string)
			if strings.Count(got, "field: [Unreadable]") != 2 || !strings.Contains(got, "n: 1") || !strings.HasSuffix(got, "|0") {
				t.Errorf("unsafe or misleading help: %s", got)
			}
			checkPropertySnapshots(t, r, map[string]string{"empty": "inspect_error", "data": "inspect_error", "hidden": ""})
			if got := mustEval(t, r, `delete Object.prototype[inputs.key]; calls`, map[string]any{"key": key}); got.Value != int64(0) {
				t.Fatalf("inspection invoked prototype hook %v times", got.Value)
			}
			checkPropertySnapshots(t, r, map[string]string{"empty": "accessor_property", "data": "undefined"})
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
	r, err := NewRuntime(RuntimeOptions{})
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
		const child = Object.create(parent, {field: {set: undefined}});
		Object.getOwnPropertyDescriptor = Object.getPrototypeOf = hostile;
		Object.prototype.__lookupGetter__ = Object.prototype.__lookupSetter__ = hostile;
		Object.prototype.hasOwnProperty = Object.prototype.propertyIsEnumerable = hostile;
		help(child).includes("field: [Getter]") && help(empty).includes("field: [Getter]") &&
			help(data).includes("field: undefined") && calls === 0
	`, nil)
	if got.Value != true {
		t.Fatal("inspection called a replacement intrinsic or consulted a proxy prototype")
	}
	checkPropertySnapshots(t, r, map[string]string{"empty": "accessor_property", "data": "undefined"})
	if got := mustEval(t, r, "calls", nil); got.Value != int64(0) {
		t.Fatalf("user callbacks ran %v times", got.Value)
	}
}

func TestHelpNestedGlobalAvoidsLazyPrototypeSetters(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `
		(() => {
			let calls=0;
			Object.defineProperty(Object.prototype,"source",{configurable:true,set(){ calls++ }});
			Object.defineProperty(Object.prototype,"value",{configurable:true,value:0,writable:false});
			try {
				help({g:globalThis});
				return calls;
			} finally {
				delete Object.prototype.value;
				delete Object.prototype.source;
			}
		})()
	`, nil).Value
	if got != int64(0) {
		t.Errorf("global inspection invoked a setter %v times", got)
	}
}

func TestHelpKeepsOriginalSurrogateKeys(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `
		const mixed={["\ud800"]:undefined,["\ufffd"]:42,["\udc00"]:7};
		const hiddenLone=Object.defineProperty({["\ufffd"]:1},"\ud800",{get:undefined});
		(() => {
			Object.defineProperty(Object.prototype,"value",{configurable:true,value:0});
			try {return help(mixed)+"|"+help({["\ud800"]:undefined})}
			finally {delete Object.prototype.value}
		})()
	`, nil).Value
	// A read-only inherited value does not hide the descriptor's own
	// writable flag. That still identifies undefined data unambiguously.
	if got != "{ �: undefined, �: 42, �: 7 }|{ �: undefined }" {
		t.Errorf("misidentified key: %v", got)
	}
	checkPropertySnapshots(t, r, map[string]string{"mixed": "lone_surrogate", "hiddenLone": ""})
}
