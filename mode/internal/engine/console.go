package engine

import (
	"errors"
	"fmt"
	"strings"

	"github.com/dop251/goja"
)

// ConsoleEntry represents a single captured console output record.
type ConsoleEntry struct {
	Level      string
	Message    string
	Scope      int64
	Background bool
}

func installConsole(vm *goja.Runtime, currentScope func() (int64, bool), redact func(string) string, sink func(ConsoleEntry)) {
	consoleObj := vm.NewObject()
	emit := func(level string) func(goja.FunctionCall) goja.Value {
		return func(call goja.FunctionCall) goja.Value {
			parts := make([]string, len(call.Arguments))
			for i, arg := range call.Arguments {
				parts[i] = formatConsoleArg(vm, arg, redact)
			}
			if sink != nil {
				var scope int64
				bg := false
				if currentScope != nil {
					scope, bg = currentScope()
				}
				sink(ConsoleEntry{
					Level:      level,
					Message:    strings.Join(parts, " "),
					Scope:      scope,
					Background: bg,
				})
			}
			return goja.Undefined()
		}
	}

	_ = consoleObj.Set("log", emit("log"))
	_ = consoleObj.Set("info", emit("info"))
	_ = consoleObj.Set("warn", emit("warn"))
	_ = consoleObj.Set("error", emit("error"))
	_ = consoleObj.Set("debug", emit("debug"))
	_ = vm.Set("console", consoleObj)
}

func formatConsoleArg(vm *goja.Runtime, v goja.Value, redact func(string) string) string {
	if v == nil || goja.IsUndefined(v) {
		return "undefined"
	}
	if goja.IsNull(v) {
		return "null"
	}
	if obj, ok := v.(*goja.Object); ok {
		switch obj.ClassName() {
		case "Error", "Function", "RegExp", "Date", "Symbol":
			return safeValueString(obj)
		}
		if s, ok := tryJSONStringify(vm, obj, redact); ok {
			return s
		}
		return safeValueString(obj)
	}
	return safeValueString(v)
}

func tryJSONStringify(vm *goja.Runtime, v goja.Value, redact func(string) string) (string, bool) {
	jsonVal := vm.Get("JSON")
	if jsonVal == nil || goja.IsUndefined(jsonVal) || goja.IsNull(jsonVal) {
		return "", false
	}
	jsonObj := jsonVal.ToObject(vm)
	stringify, ok := goja.AssertFunction(jsonObj.Get("stringify"))
	if !ok {
		return "", false
	}
	var (
		res goja.Value
		err error
	)
	if redact != nil {
		// Redact string values before JSON escaping so secrets containing
		// quotes, backslashes, or newlines are scrubbed before escaping.
		replacer := vm.ToValue(func(call goja.FunctionCall) goja.Value {
			val := call.Argument(1)
			if val != nil && goja.IsString(val) {
				return vm.ToValue(redact(val.String()))
			}
			return val
		})
		res, err = stringify(jsonObj, v, replacer)
	} else {
		res, err = stringify(jsonObj, v)
	}
	if err != nil {
		var intErr *goja.InterruptedError
		if errors.As(err, &intErr) {
			panic(intErr)
		}
		return "", false
	}
	if res == nil || goja.IsUndefined(res) {
		return "", false
	}
	return safeValueString(res), true
}

func repanicInterrupt(rec any) {
	if _, ok := rec.(*goja.InterruptedError); ok {
		panic(rec)
	}
}

func safeToString(v goja.Value) (out string, err error) {
	defer func() {
		if r := recover(); r != nil {
			repanicInterrupt(r)
			err = fmt.Errorf("%v", r)
		}
	}()
	return v.String(), nil
}

// safeValueString converts a goja.Value to string without panicking on
// null-prototype objects (Object.create(null)) or throwing toString() methods.
func safeValueString(v goja.Value) string {
	if v == nil || goja.IsUndefined(v) {
		return "undefined"
	}
	if goja.IsNull(v) {
		return "null"
	}
	if s, err := safeToString(v); err == nil {
		return s
	}
	if obj, ok := v.(*goja.Object); ok {
		if cls := obj.ClassName(); cls != "" {
			return "[object " + cls + "]"
		}
	}
	return "[unprintable value]"
}

// safeGetProp reads a property from a goja.Object without panicking if a getter throws.
func safeGetProp(obj *goja.Object, name string) (val goja.Value, ok bool) {
	if obj == nil {
		return nil, false
	}
	defer func() {
		if rec := recover(); rec != nil {
			repanicInterrupt(rec)
			val = nil
			ok = false
		}
	}()
	return obj.Get(name), true
}

// safeExport exports a goja.Object without panicking on exotic objects or throwing getters.
func safeExport(obj *goja.Object) (val any, ok bool) {
	if obj == nil {
		return nil, false
	}
	defer func() {
		if rec := recover(); rec != nil {
			repanicInterrupt(rec)
			val = nil
			ok = false
		}
	}()
	return obj.Export(), true
}
