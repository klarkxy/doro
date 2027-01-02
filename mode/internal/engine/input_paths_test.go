package engine

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"weak"

	"github.com/MoeForge/moejs"
	"github.com/klarkxy/doro/mode/internal/modules"
)

func expectInputPath(t *testing.T, err, category, cause error, path string) {
	t.Helper()
	var detail *InputError
	if !errors.As(err, &detail) || !errors.Is(err, category) || !errors.Is(err, cause) || detail.Path != path {
		t.Fatalf("want %v / %v at %q, got %v", category, cause, path, err)
	}
}

func TestPreparedValuePaths(t *testing.T) {
	type key string
	type record struct {
		Items []map[key]any `json:"items"`
	}
	wide := strings.Repeat("分", 100)
	nested := record{Items: []map[key]any{{"a": 1}, {"bad": uint64(MaxSafeInteger) + 1}}}
	_, err := prepareInputs(map[string]any{"a": []any{0, map[string]any{wide: nested}}}, InputLimits{})
	expectInputPath(t, err, ErrInvalidInput, ErrUnsafeInteger, "inputs.a[1]."+wide+".items[1].bad")
	_, err = prepareNativeExports("test", map[string]any{"rows": [1]record{nested}}, InputLimits{})
	expectInputPath(t, err, ErrInvalidInput, ErrUnsafeInteger, `module "test" exports.rows[0].items[1].bad`)
	_, err = prepareGoValue([]any{0, 1, 2}, InputLimits{MaxBytes: 6}, false, "host return")
	expectInputPath(t, err, ErrInvalidInput, ErrInputSizeExceeded, "host return[2]")
	_, err = prepareGoValue([]any{0, []any{1}}, InputLimits{MaxDepth: 1}, false, "host return")
	expectInputPath(t, err, ErrInvalidInput, ErrInputDepthExceeded, "host return[1]")
	_, err = prepareGoValue([]any{map[string]any{"fn": NewFunc("f", func(context.Context, []any) (any, error) { return nil, nil })}}, InputLimits{}, false, "host return")
	expectInputPath(t, err, ErrInvalidInput, ErrUnsupportedType, "host return[0].fn")
}

func TestPreparedSlicesWithSharedBackingArray(t *testing.T) {
	rows := []any{1, nil}
	rows[1] = rows[:1]
	got, err := prepareGoValue(rows, InputLimits{}, false, "rows")
	if err != nil || len(got.arrVal) != 2 || len(got.arrVal[1].arrVal) != 1 || got.arrVal[1].arrVal[0].iVal != 1 {
		t.Fatalf("shared prefix is a valid nested slice: %+v %v", got, err)
	}
	rows[1] = rows
	_, err = prepareGoValue(rows, InputLimits{}, false, "rows")
	expectInputPath(t, err, ErrInvalidInput, ErrUnsupportedType, "rows[1]")
}

func TestRawJSONSingleValue(t *testing.T) {
	for _, raw := range []string{"true []", "0 junk", `{"ok":true} {`, "[] \x00"} {
		_, err := prepareInputs(map[string]any{"raw": json.RawMessage(raw)}, InputLimits{})
		expectInputPath(t, err, ErrInvalidInput, ErrUnsupportedType, "inputs.raw")
	}
	value, err := prepareGoValue(json.RawMessage(" [10] \t\n"), InputLimits{}, false, "raw")
	if err != nil || len(value.arrVal) != 1 || value.arrVal[0].iVal != 10 {
		t.Fatalf("valid JSON = %+v %v", value, err)
	}
}

func TestExtractedPaths(t *testing.T) {
	vm := moejs.NewRuntime(moejs.Options{MutableIntrinsics: true})
	proto := vm.Realm().ObjectPrototype
	scBad, err := moejs.CompileScript("bad.js", `([{ok:1},{data:[2,undefined]}])`)
	if err != nil {
		t.Fatal(err)
	}
	v, err := vm.RunScript(scBad)
	if err != nil {
		t.Fatal(err)
	}
	_, err = extractJSArgs(vm, proto, []moejs.Value{moejs.Null(), v}, InputLimits{})
	expectInputPath(t, err, ErrInvalidArgument, ErrUnsupportedType, "arg[1][1].data[1]")
	if msg := argumentMessage(err); !strings.HasPrefix(msg, "arg[1][1]:") || strings.Contains(msg, "data") {
		t.Fatalf("JS diagnostic should omit object keys: %s", msg)
	}
	scValid, err := moejs.CompileScript("valid.js", `([{ok:1},{data:[2,"string"]}])`)
	if err != nil {
		t.Fatal(err)
	}
	valid, err := vm.RunScript(scValid)
	if err != nil {
		t.Fatal(err)
	}
	args, err := extractJSArgs(vm, proto, []moejs.Value{valid}, InputLimits{})
	want := []any{[]any{map[string]any{"ok": int64(1)}, map[string]any{"data": []any{int64(2), "string"}}}}
	if err != nil || !reflect.DeepEqual(args, want) {
		t.Fatalf("arguments: %#v %v", args, err)
	}
}

func TestNativeDocsReleaseDeletedNestedExports(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	fn := NewSyncFunc("tools.run", func(context.Context, []any) (any, error) { return nil, nil })
	if err := reg.RegisterNative("tools", map[string]any{
		"run": fn, "nested": []any{map[string]any{"run": fn}},
	}); err != nil {
		t.Fatal(err)
	}
	resolved, err := modules.ResolveUnified(reg, modules.ResolveRequest{Specifier: "tools", Mode: modules.ModeRequire})
	if err != nil {
		t.Fatal(err)
	}
	vm := moejs.NewRuntime(moejs.Options{MutableIntrinsics: true})
	rlm := vm.Realm()
	r := &Runtime{}
	r.modLoader = newModuleLoader(r, reg, modules.Limits{}, nil)
	exports, err := r.BindNativeExports(vm, resolved.Native.Name, resolved.Native.Exports)
	if err != nil {
		t.Fatal(err)
	}
	if err := defineGlobalProp(rlm, "tools", objVal(exports)); err != nil {
		t.Fatal(err)
	}
	runVal, err := getProp(rlm, exports, "run")
	if err != nil || !runVal.IsObject() {
		t.Fatalf("missing run export: %v %v", runVal, err)
	}
	top, ok := r.nativeHostDocs[weak.Make(runVal.AsObject())]
	if !ok || top.exports != exports || top.member != "run" {
		t.Fatalf("lost top-level binding: ok=%v doc=%+v", ok, top)
	}
	ref := func() weak.Pointer[moejs.Object] {
		nestedArrVal, err := getProp(rlm, exports, "nested")
		if err != nil || !nestedArrVal.IsObject() {
			t.Fatalf("missing nested export: %v %v", nestedArrVal, err)
		}
		nested0Val, err := nestedArrVal.AsObject().GetIndex(rlm, 0)
		if err != nil || !nested0Val.IsObject() {
			t.Fatalf("missing nested[0]: %v %v", nested0Val, err)
		}
		nested := nested0Val.AsObject()
		nestedRunVal, err := getProp(rlm, nested, "run")
		if err != nil || !nestedRunVal.IsObject() {
			t.Fatalf("missing nested[0].run: %v %v", nestedRunVal, err)
		}
		doc, ok := r.nativeHostDocs[weak.Make(nestedRunVal.AsObject())]
		if !ok || !doc.Native || doc.exports != nil || doc.member != "" {
			t.Errorf("nested functions need their own help but no module owner: ok=%v doc=%+v", ok, doc)
		}
		sc, err := moejs.CompileScript("mutate.js", `
			tools.nested[0].data = {payload: "script data"}
			tools.nested[0].run.parent = tools.nested[0]
			delete tools.nested
		`)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := vm.RunScript(sc); err != nil {
			t.Fatal(err)
		}
		dataVal, err := getProp(rlm, nested, "data")
		if err != nil || !dataVal.IsObject() {
			t.Fatalf("missing nested.data: %v %v", dataVal, err)
		}
		return weak.Make(dataVal.AsObject())
	}()
	rlm.ReleaseScratch()
	for range 5 {
		runtime.GC()
		if ref.Value() == nil {
			break
		}
	}
	if ref.Value() != nil {
		t.Error("the deleted export still retains script data")
	}
	if liveDoc, ok := r.nativeHostDocs[weak.Make(runVal.AsObject())]; !ok || liveDoc != top {
		t.Error("live export lost its help after collection")
	}
	runtime.KeepAlive(vm)
}
