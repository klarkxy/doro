package engine

import (
	"errors"
	"fmt"
	"strings"

	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"
)

// ConsoleEntry represents a single captured console output record or runtime diagnostic.
type ConsoleEntry struct {
	Level      string
	Message    string
	Scope      int64
	Background bool
	// Diagnostic marks engine-generated runtime diagnostics (such as background
	// host delivery failures) that are not JS console.* calls and have not yet
	// passed through the console redaction pipeline.
	Diagnostic bool
}

func installConsole(vm *moejs.Runtime, currentScope func() (int64, bool), redact func(string) string, sink func(ConsoleEntry), checkAbort func(*moejs.Realm) error) {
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
				msg := strings.Join(parts, " ")
				if redact != nil {
					msg = redact(msg)
				}
				sink(ConsoleEntry{
					Level:      level,
					Message:    msg,
					Scope:      scope,
					Background: bg,
				})
				if checkAbort != nil {
					if err := checkAbort(r); err != nil {
						return moejs.Undefined(), err
					}
				} else if err := r.CheckInterrupt(); err != nil {
					return moejs.Undefined(), err
				}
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
	switch v.Type() {
	case moejsengine.TypeUndefined, moejsengine.TypeHole:
		return "undefined", nil
	case moejsengine.TypeNull:
		return "null", nil
	case moejsengine.TypeBoolean:
		if v.AsBool() {
			return "true", nil
		}
		return "false", nil
	case moejsengine.TypeNumber:
		return moejsengine.NumberToGoString(v.AsNumber()), nil
	case moejsengine.TypeString:
		s := v.AsString().GoString()
		if redact != nil {
			s = redact(s)
		}
		return s, nil
	case moejsengine.TypeSymbol:
		s := v.String()
		if redact != nil {
			s = redact(s)
		}
		return s, nil
	case moejsengine.TypeBigInt:
		return v.AsBigInt().ToString(), nil
	case moejsengine.TypeObject:
		obj := v.AsObject()
		switch obj.Class() {
		case moejsengine.ClassError, moejsengine.ClassFunction, moejsengine.ClassRegExp, moejsengine.ClassDate, moejsengine.ClassSymbol:
			s, err := consoleValueToString(realm, v)
			if err != nil {
				return "", err
			}
			if redact != nil {
				s = redact(s)
			}
			return s, nil
		}
		if s, ok, err := tryJSONStringify(vm, v, redact); err != nil {
			return "", err
		} else if ok {
			return s, nil
		}
		s, err := consoleValueToString(realm, v)
		if err != nil {
			return "", err
		}
		if redact != nil {
			s = redact(s)
		}
		return s, nil
	default:
		return "[unprintable value]", nil
	}
}

func consoleValueToString(realm *moejs.Realm, v moejs.Value) (string, error) {
	s, err := realm.ToString(v)
	if err != nil {
		var intErr *moejs.InterruptedError
		if errors.As(err, &intErr) {
			return "", intErr
		}
		return safeValueString(v), nil
	}
	return s.GoString(), nil
}

func tryJSONStringify(vm *moejs.Runtime, v moejs.Value, redact func(string) string) (string, bool, error) {
	realm := vm.Realm()
	jsonVal, err := getProp(realm, realm.Global, "JSON")
	if err != nil {
		var intErr *moejs.InterruptedError
		if errors.As(err, &intErr) {
			return "", false, intErr
		}
		return "", false, nil
	}
	if !jsonVal.IsObject() {
		return "", false, nil
	}
	jsonObj := jsonVal.AsObject()
	stringifyVal, err := getProp(realm, jsonObj, "stringify")
	if err != nil {
		var intErr *moejs.InterruptedError
		if errors.As(err, &intErr) {
			return "", false, intErr
		}
		return "", false, nil
	}
	if !isCallable(stringifyVal) {
		return "", false, nil
	}
	var res moejs.Value
	if redact != nil {
		// Redact string values, boxed String objects, and property names before JSON
		// escaping so secrets containing quotes, backslashes, or newlines are scrubbed
		// before escaping alters their literal form.
		cloned := make(map[*moejs.Object]*moejs.Object)
		replacer := makeHostFunc(realm, "replacer", 2, func(rlm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
			val := moejs.Arg(args, 1)
			if val.IsString() {
				return strVal(redact(val.AsString().GoString())), nil
			}
			if !val.IsObject() {
				return val, nil
			}
			obj := val.AsObject()
			if obj.Class() == moejsengine.ClassString {
				s, err := rlm.ToString(val)
				if err != nil {
					return moejs.Undefined(), err
				}
				return strVal(redact(s.GoString())), nil
			}
			if isJSProxy(obj) || obj.Class() != moejsengine.ClassObject {
				return val, nil
			}
			if existing, seen := cloned[obj]; seen {
				return objVal(existing), nil
			}
			keys := obj.OwnEnumerableStringKeys()
			needsClone := false
			for _, k := range keys {
				ks, ok := propKeyToString(k)
				if ok && redact(ks) != ks {
					needsClone = true
					break
				}
			}
			if !needsClone {
				return val, nil
			}
			copyObj := rlm.NewObject()
			cloned[obj] = copyObj
			used := make(map[string]int, len(keys))
			for _, k := range keys {
				ks, ok := propKeyToString(k)
				if !ok {
					continue
				}
				rk := redact(ks)
				if count, dup := used[rk]; dup {
					for idx := max(2, count); ; idx++ {
						cand := fmt.Sprintf("%s [%d]", rk, idx)
						if _, taken := used[cand]; !taken {
							used[rk] = idx + 1
							rk = cand
							break
						}
					}
				}
				used[rk] = 2
				pv, err := obj.GetProp(rlm, k)
				if err != nil {
					return moejs.Undefined(), err
				}
				if err := defineDataProp(rlm, copyObj, rk, pv, true, true, true); err != nil {
					return moejs.Undefined(), err
				}
			}
			return objVal(copyObj), nil
		})
		res, err = realm.CallObject(stringifyVal.AsObject(), jsonVal, []moejs.Value{v, objVal(replacer)})
	} else {
		res, err = realm.CallObject(stringifyVal.AsObject(), jsonVal, []moejs.Value{v})
	}
	if err != nil {
		var intErr *moejs.InterruptedError
		if errors.As(err, &intErr) {
			return "", false, intErr
		}
		return "", false, nil
	}
	if !res.IsString() {
		return "", false, nil
	}
	out := res.AsString().GoString()
	if redact != nil {
		out = redact(out)
	}
	return out, true, nil
}
