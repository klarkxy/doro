package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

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
		var ok bool
		out, ok = redactJSONStrings(out, redact)
		if !ok {
			// JSON.stringify already succeeded; avoid re-entering JS (e.g.
			// Symbol.toPrimitive / Proxy traps) via realm.ToString on fallback.
			return redact(safeValueString(v)), true, nil
		}
		out = redact(out)
	}
	return out, true, nil
}

// redactJSONStrings decodes every JSON string token (including Proxy and
// non-plain object property names skipped by the replacer), applies redact to
// the unescaped string, disambiguates colliding redacted property keys within
// each JSON object (re-redacting suffixed candidates so disambiguation can
// never synthesize a registered secret, while preserving unmodified distinct
// lone UTF-16 surrogate keys with lossless UTF-16 identity), and re-encodes
// only modified tokens without re-invoking JS Proxy traps or getters.
// Returns ("", false) if a pathological redactor collapses every candidate key
// so callers can fall back to non-JSON formatting instead of emitting duplicate keys.
func redactJSONStrings(raw string, redact func(string) string) (string, bool) {
	if redact == nil || !strings.ContainsRune(raw, '"') {
		return raw, true
	}
	type jsonContainer struct {
		isObject     bool
		expectingKey bool
		usedJSON     map[string]bool
		baseCount    map[string]int
		fbNext       int
	}
	var stack []jsonContainer
	var out strings.Builder
	copied := 0
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case '{':
			stack = append(stack, jsonContainer{isObject: true, expectingKey: true})
			continue
		case '[':
			stack = append(stack, jsonContainer{isObject: false})
			continue
		case '}', ']':
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			continue
		case ',':
			if len(stack) > 0 && stack[len(stack)-1].isObject {
				stack[len(stack)-1].expectingKey = true
			}
			continue
		case ':':
			if len(stack) > 0 && stack[len(stack)-1].isObject {
				stack[len(stack)-1].expectingKey = false
			}
			continue
		case '"':
		default:
			continue
		}
		start := i
		hasEscape := false
		i++
		for i < len(raw) {
			if raw[i] == '\\' {
				hasEscape = true
				i += 2
				continue
			}
			if raw[i] == '"' {
				break
			}
			i++
		}
		if i >= len(raw) {
			break
		}
		tok := raw[start : i+1]
		var decoded string
		if !hasEscape {
			decoded = tok[1 : len(tok)-1]
		} else if err := json.Unmarshal([]byte(tok), &decoded); err != nil {
			continue
		}
		redacted := redact(decoded)
		if len(stack) > 0 && stack[len(stack)-1].isObject && stack[len(stack)-1].expectingKey {
			top := &stack[len(stack)-1]
			top.expectingKey = false
			if top.usedJSON == nil {
				top.usedJSON = make(map[string]bool)
				top.baseCount = make(map[string]int)
			}
			// Preserve unmodified keys with lone UTF-16 surrogate escapes using
			// a lossless UTF-16 canonical key ID (preserving case of ordinary
			// chars while normalizing \uXXXX hex digits) so distinct keys like
			// "A\ud800", "a\ud800", "A\ud801", "a\ud801", and "a\ufffd" never
			// collide or get rewritten.
			if redacted == decoded && hasEscape && hasJSONLoneSurrogateEscape(tok) {
				keyID := canonicalUTF16JSONKeyID(tok)
				if !top.usedJSON[keyID] {
					top.usedJSON[keyID] = true
					continue
				}
			}
			cand := redacted
			enc := encodeJSONString(cand)
			outputTok := enc
			if cand == decoded {
				outputTok = tok
			}
			if top.usedJSON[enc] || redact(outputTok) != outputTok {
				base := redacted
				found := false
				mutatedAttempts := 0
				maxAttempts := len(top.usedJSON) + 64
				for idx, steps := max(2, top.baseCount[base]), 0; steps < maxAttempts; idx, steps = idx+1, steps+1 {
					rawCand := fmt.Sprintf("%s [%d]", base, idx)
					safeCand := redact(rawCand)
					if safeCand != rawCand {
						safeCand = redact(safeCand)
					}
					safeEnc := encodeJSONString(safeCand)
					stable := safeCand == rawCand && redact(safeCand) == safeCand && redact(safeEnc) == safeEnc
					if !stable {
						mutatedAttempts++
					}
					if !top.usedJSON[safeEnc] && redact(safeCand) == safeCand && redact(safeEnc) == safeEnc {
						top.baseCount[base] = idx + 1
						cand = safeCand
						enc = safeEnc
						found = true
						break
					}
					if mutatedAttempts >= 64 {
						break
					}
				}
				if !found {
					fbMutated := 0
					for idx, steps := max(1, top.fbNext), 0; steps < maxAttempts; idx, steps = idx+1, steps+1 {
						fb := fmt.Sprintf("redacted_key_%d", idx)
						safeFB := redact(fb)
						if safeFB != fb {
							safeFB = redact(safeFB)
						}
						fbEnc := encodeJSONString(safeFB)
						stable := safeFB == fb && redact(safeFB) == safeFB && redact(fbEnc) == fbEnc
						if !stable {
							fbMutated++
						}
						if !top.usedJSON[fbEnc] && redact(safeFB) == safeFB && redact(fbEnc) == fbEnc {
							top.fbNext = idx + 1
							cand = safeFB
							enc = fbEnc
							found = true
							break
						}
						if fbMutated >= 64 {
							break
						}
					}
				}
				if !found {
					return "", false
				}
			}
			top.usedJSON[enc] = true
			if cand == decoded {
				continue
			}
			if out.Len() == 0 {
				out.Grow(len(raw))
			}
			out.WriteString(raw[copied:start])
			out.WriteString(enc)
			copied = i + 1
			continue
		}
		if redacted == decoded {
			continue
		}
		if out.Len() == 0 {
			out.Grow(len(raw))
		}
		out.WriteString(raw[copied:start])
		out.WriteString(encodeJSONString(redacted))
		copied = i + 1
	}
	if copied == 0 {
		return raw, true
	}
	out.WriteString(raw[copied:])
	return out.String(), true
}

// canonicalUTF16JSONKeyID decodes a JSON string token into its exact UTF-16
// code unit sequence (without collapsing lone surrogates to U+FFFD or folding
// case of ordinary characters) and re-encodes it canonically so equivalent JSON
// escapes match while distinct lone surrogates and cases stay distinct.
func canonicalUTF16JSONKeyID(tok string) string {
	parseHex4 := func(s string) (uint16, bool) {
		if len(s) < 4 {
			return 0, false
		}
		var v uint16
		for j := 0; j < 4; j++ {
			c := s[j]
			v <<= 4
			switch {
			case c >= '0' && c <= '9':
				v |= uint16(c - '0')
			case c >= 'a' && c <= 'f':
				v |= uint16(c - 'a' + 10)
			case c >= 'A' && c <= 'F':
				v |= uint16(c - 'A' + 10)
			default:
				return 0, false
			}
		}
		return v, true
	}
	inner := tok
	if len(inner) >= 2 && inner[0] == '"' && inner[len(inner)-1] == '"' {
		inner = inner[1 : len(inner)-1]
	}
	units := make([]uint16, 0, len(inner))
	for i := 0; i < len(inner); {
		if inner[i] == '\\' && i+1 < len(inner) {
			switch inner[i+1] {
			case '"', '\\', '/':
				units = append(units, uint16(inner[i+1]))
				i += 2
			case 'b':
				units = append(units, '\b')
				i += 2
			case 'f':
				units = append(units, '\f')
				i += 2
			case 'n':
				units = append(units, '\n')
				i += 2
			case 'r':
				units = append(units, '\r')
				i += 2
			case 't':
				units = append(units, '\t')
				i += 2
			case 'u':
				if i+6 <= len(inner) {
					if u, ok := parseHex4(inner[i+2 : i+6]); ok {
						units = append(units, u)
						i += 6
						continue
					}
				}
				units = append(units, uint16(inner[i]))
				i++
			default:
				units = append(units, uint16(inner[i]))
				i++
			}
			continue
		}
		r, size := utf8.DecodeRuneInString(inner[i:])
		if r <= 0xFFFF {
			units = append(units, uint16(r))
		} else {
			r1, r2 := utf16.EncodeRune(r)
			units = append(units, uint16(r1), uint16(r2))
		}
		i += size
	}
	// Prefix with a marker distinct from JSON quotes so canonical UTF-16 IDs
	// with lone surrogates can never collide with valid UTF-8 JSON keys.
	var sb strings.Builder
	sb.Grow(len(units)*2 + 6)
	sb.WriteString("utf16:")
	for _, u := range units {
		fmt.Fprintf(&sb, "%04x", u)
	}
	return sb.String()
}

// hasJSONLoneSurrogateEscape reports whether a JSON string token contains any
// unpaired UTF-16 \uXXXX surrogate escape.
func hasJSONLoneSurrogateEscape(tok string) bool {
	parseHex4 := func(s string) (uint16, bool) {
		if len(s) < 4 {
			return 0, false
		}
		var v uint16
		for j := 0; j < 4; j++ {
			c := s[j]
			v <<= 4
			switch {
			case c >= '0' && c <= '9':
				v |= uint16(c - '0')
			case c >= 'a' && c <= 'f':
				v |= uint16(c - 'a' + 10)
			case c >= 'A' && c <= 'F':
				v |= uint16(c - 'A' + 10)
			default:
				return 0, false
			}
		}
		return v, true
	}
	for i := 1; i+1 < len(tok); i++ {
		if tok[i] != '\\' {
			continue
		}
		if tok[i+1] != 'u' {
			i++
			continue
		}
		if i+6 > len(tok) {
			return false
		}
		u1, ok := parseHex4(tok[i+2 : i+6])
		if !ok {
			i++
			continue
		}
		if isHighSurrogate(u1) {
			if i+12 <= len(tok) && tok[i+6] == '\\' && tok[i+7] == 'u' {
				if u2, ok2 := parseHex4(tok[i+8 : i+12]); ok2 && isLowSurrogate(u2) {
					i += 11
					continue
				}
			}
			return true
		}
		if isLowSurrogate(u1) {
			return true
		}
		i += 5
	}
	return false
}

func encodeJSONString(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(buf.String(), "\n")
}
