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

	"github.com/dop251/goja"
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
	vm := goja.New()
	proto := vm.NewObject().Prototype()
	v, err := vm.RunString(`[{ok:1},{data:[2,undefined]}]`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = extractJSArgs(vm, proto, []goja.Value{goja.Null(), v}, InputLimits{})
	expectInputPath(t, err, ErrInvalidArgument, ErrUnsupportedType, "arg[1][1].data[1]")
	if msg := argumentMessage(err); !strings.HasPrefix(msg, "arg[1][1]:") || strings.Contains(msg, "data") {
		t.Fatalf("JS diagnostic should omit object keys: %s", msg)
	}
	valid, err := vm.RunString(`[{ok:1},{data:[2,"string"]}]`)
	if err != nil {
		t.Fatal(err)
	}
	args, err := extractJSArgs(vm, proto, []goja.Value{valid}, InputLimits{})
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
	resolved, err := modules.Resolve(reg, "", "", "tools")
	if err != nil {
		t.Fatal(err)
	}
	vm := goja.New()
	r := &Runtime{}
	r.modLoader = newModuleLoader(r, reg, modules.Limits{}, nil)
	exports := r.modLoader.loadNative(vm, resolved).ToObject(vm)
	if err := vm.Set("tools", exports); err != nil {
		t.Fatal(err)
	}
	top, ok := r.lookupHostDoc(exports.Get("run").(*goja.Object))
	if !ok || top.exports != exports || top.member != "run" {
		t.Fatal("lost top-level binding")
	}
	nested := exports.Get("nested").ToObject(vm).Get("0").ToObject(vm)
	doc, ok := r.lookupHostDoc(nested.Get("run").(*goja.Object))
	if !ok || !doc.Native || doc.exports != nil || doc.member != "" {
		t.Error("nested functions need their own help but no module owner")
	}
	if _, err := vm.RunString(`
		tools.nested[0].data = {payload: "script data"}
		tools.nested[0].run.parent = tools.nested[0]
		delete tools.nested
	`); err != nil {
		t.Fatal(err)
	}
	ref := weak.Make(nested.Get("data").ToObject(vm))
	for range 3 {
		runtime.GC()
		if ref.Value() == nil {
			break
		}
	}
	if ref.Value() != nil {
		t.Error("the deleted export still retains script data")
	}
	if doc, ok := r.lookupHostDoc(exports.Get("run").(*goja.Object)); !ok || doc != top {
		t.Error("live export lost its help after collection")
	}
	runtime.KeepAlive(vm)
}
