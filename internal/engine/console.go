package engine

import (
	"fmt"
	"strings"

	"github.com/dop251/goja"
)

// ConsoleEntry represents a single captured console output record.
type ConsoleEntry struct {
	Level   string
	Message string
}

func installConsole(vm *goja.Runtime, sink func(ConsoleEntry)) {
	consoleObj := vm.NewObject()
	emit := func(level string) func(goja.FunctionCall) goja.Value {
		return func(call goja.FunctionCall) goja.Value {
			parts := make([]string, len(call.Arguments))
			for i, arg := range call.Arguments {
				parts[i] = formatConsoleArg(vm, arg)
			}
			if sink != nil {
				sink(ConsoleEntry{
					Level:   level,
					Message: strings.Join(parts, " "),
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

func formatConsoleArg(vm *goja.Runtime, v goja.Value) string {
	if v == nil || goja.IsUndefined(v) {
		return "undefined"
	}
	if goja.IsNull(v) {
		return "null"
	}
	if obj, ok := v.(*goja.Object); ok {
		switch obj.ClassName() {
		case "Error", "Function", "RegExp", "Date", "Symbol":
			if s, err := safeToString(obj); err == nil {
				return s
			}
			return "[" + obj.ClassName() + "]"
		}
		if s, ok := tryJSONStringify(vm, obj); ok {
			return s
		}
		if s, err := safeToString(obj); err == nil {
			return s
		}
		return "[Object]"
	}
	return v.String()
}

func tryJSONStringify(vm *goja.Runtime, v goja.Value) (string, bool) {
	jsonVal := vm.Get("JSON")
	if jsonVal == nil || goja.IsUndefined(jsonVal) || goja.IsNull(jsonVal) {
		return "", false
	}
	jsonObj := jsonVal.ToObject(vm)
	stringify, ok := goja.AssertFunction(jsonObj.Get("stringify"))
	if !ok {
		return "", false
	}
	res, err := stringify(jsonObj, v)
	if err != nil || res == nil || goja.IsUndefined(res) {
		return "", false
	}
	return res.String(), true
}

func safeToString(v goja.Value) (out string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	return v.String(), nil
}
