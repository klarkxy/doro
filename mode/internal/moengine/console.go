// Baseline MoeJS console implementation for Wave 1 (#348).
// TODO(#351): complete full console formatting & redaction coverage in #351.
package moengine

import (
	"strings"

	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"
)

// ConsoleEntry represents a single captured console output record.
type ConsoleEntry struct {
	Level      string
	Message    string
	Scope      int64
	Background bool
}

func installConsole(vm *moejs.Runtime, currentScope func() (int64, bool), redact func(string) string, sink func(ConsoleEntry)) {
	realm := vm.Realm()
	consoleObj := realm.NewObject()
	emit := func(level string) moejs.NativeFunc {
		return func(r *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
			parts := make([]string, len(args))
			for i, arg := range args {
				s, err := formatConsoleArg(vm, arg, redact)
				if err != nil {
					return moejs.Undefined(), err
				}
				parts[i] = s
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
			return moejs.Undefined(), nil
		}
	}

	for _, level := range []string{"log", "info", "warn", "error", "debug"} {
		_ = defineDataProp(realm, consoleObj, level, objVal(makeHostFunc(realm, level, 0, emit(level))), true, true, true)
	}
	_ = defineGlobalProp(realm, "console", objVal(consoleObj))
}

func formatConsoleArg(vm *moejs.Runtime, v moejs.Value, redact func(string) string) (string, error) {
	realm := vm.Realm()
	if v.IsUndefined() || v.IsHole() {
		return "undefined", nil
	}
	if v.IsNull() {
		return "null", nil
	}
	if v.IsObject() {
		obj := v.AsObject()
		switch obj.Class() {
		case moejsengine.ClassError, moejsengine.ClassFunction, moejsengine.ClassRegExp, moejsengine.ClassDate, moejsengine.ClassSymbol:
			return valueToString(realm, v)
		}
		if s, ok, err := tryJSONStringify(vm, v, redact); err != nil {
			return "", err
		} else if ok {
			return s, nil
		}
		return valueToString(realm, v)
	}
	if v.IsString() {
		s := v.AsString().GoString()
		if redact != nil {
			s = redact(s)
		}
		return s, nil
	}
	return valueToString(realm, v)
}

func tryJSONStringify(vm *moejs.Runtime, v moejs.Value, redact func(string) string) (string, bool, error) {
	realm := vm.Realm()
	jsonVal := getGlobal(realm, "JSON")
	if !jsonVal.IsObject() {
		return "", false, nil
	}
	jsonObj := jsonVal.AsObject()
	stringifyVal, ok := safeGetProp(realm, jsonObj, "stringify")
	if !ok || !isCallable(stringifyVal) {
		return "", false, nil
	}
	var (
		res moejs.Value
		err error
	)
	if redact != nil {
		replacer := makeHostFunc(realm, "replacer", 2, func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
			val := moejs.Arg(args, 1)
			if val.IsString() {
				return strVal(redact(val.AsString().GoString())), nil
			}
			return val, nil
		})
		res, err = realm.CallObject(stringifyVal.AsObject(), jsonVal, []moejs.Value{v, objVal(replacer)})
	} else {
		res, err = realm.CallObject(stringifyVal.AsObject(), jsonVal, []moejs.Value{v})
	}
	if err != nil {
		if _, isInt := err.(*moejs.InterruptedError); isInt {
			return "", false, err
		}
		return "", false, nil
	}
	if !res.IsString() {
		return "", false, nil
	}
	return res.AsString().GoString(), true, nil
}
