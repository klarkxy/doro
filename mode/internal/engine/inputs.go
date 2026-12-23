package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dop251/goja"
)

const (
	// MaxSafeInteger is the maximum exact integer representable by JS Number (2^53 - 1).
	MaxSafeInteger int64 = (1 << 53) - 1

	// MinSafeInteger is the minimum exact integer representable by JS Number (-(2^53 - 1)).
	MinSafeInteger int64 = -MaxSafeInteger

	// DefaultMaxInputDepth is the default maximum container nesting depth for values
	// crossing the host <-> JS boundary.
	DefaultMaxInputDepth = 128

	// DefaultMaxInputBytes is the default maximum estimated encoded byte size (32 MiB)
	// for values crossing the host <-> JS boundary.
	DefaultMaxInputBytes = 32 << 20

	// UnlimitedInputLimit disables the corresponding InputLimits cap when assigned
	// to MaxDepth or MaxBytes (0 selects the package default).
	UnlimitedInputLimit = -1
)

var (
	// ErrInvalidInput indicates host-provided inputs or native module exports failed validation.
	ErrInvalidInput = errors.New("doro: invalid input")

	// ErrInvalidArgument indicates JS arguments passed to a host function failed validation.
	ErrInvalidArgument = errors.New("doro: invalid argument")

	// ErrUnsafeInteger indicates an integer exceeds JavaScript's safe integer range [-(2^53-1), 2^53-1].
	ErrUnsafeInteger = errors.New("doro: integer exceeds JavaScript safe integer range")

	// ErrInputDepthExceeded indicates container nesting depth exceeded InputLimits.MaxDepth.
	ErrInputDepthExceeded = errors.New("doro: maximum nesting depth exceeded")

	// ErrInputSizeExceeded indicates estimated payload size exceeded InputLimits.MaxBytes.
	ErrInputSizeExceeded = errors.New("doro: maximum payload size exceeded")

	// ErrUnsupportedType indicates a Go or JS value type is not permitted across the host boundary.
	ErrUnsupportedType = errors.New("doro: unsupported value type")

	// ErrCapabilityNotFound indicates a script requested an unregistered module or host capability.
	ErrCapabilityNotFound = errors.New("doro: capability not found")
)

// InputLimits bounds the nesting depth and estimated encoded byte size of structured
// values crossing the Go <-> JS boundary (turn inputs, native module exports,
// host function arguments, and host function return values).
// Zero values select package defaults (DefaultMaxInputDepth / DefaultMaxInputBytes);
// negative values (such as UnlimitedInputLimit) disable the corresponding cap.
type InputLimits struct {
	MaxDepth int
	MaxBytes int
}

func (l InputLimits) normalize() InputLimits {
	if l.MaxDepth == 0 {
		l.MaxDepth = DefaultMaxInputDepth
	}
	if l.MaxBytes == 0 {
		l.MaxBytes = DefaultMaxInputBytes
	}
	return l
}

// InputError describes a deterministic validation failure at the Go <-> JS boundary.
// Its Unwrap method exposes both the high-level category (ErrInvalidInput or ErrInvalidArgument)
// and the specific cause sentinel (e.g. ErrUnsafeInteger, ErrInputDepthExceeded).
type InputError struct {
	Category error
	Cause    error
	Path     string
	Message  string
}

func (e *InputError) Error() string {
	if e.Path != "" {
		return fmt.Sprintf("%s: %s", e.Path, e.Message)
	}
	return e.Message
}

func (e *InputError) Unwrap() []error {
	var out []error
	if e.Category != nil {
		out = append(out, e.Category)
	}
	if e.Cause != nil && e.Cause != e.Category {
		out = append(out, e.Cause)
	}
	return out
}

type preparedKind uint8

const (
	kindNull preparedKind = iota
	kindBool
	kindInt
	kindFloat
	kindString
	kindArray
	kindObject
	kindHostFunc
)

type preparedEntry struct {
	key string
	val preparedValue
}

type preparedValue struct {
	kind   preparedKind
	bVal   bool
	iVal   int64
	fVal   float64
	sVal   string
	arrVal []preparedValue
	objVal []preparedEntry
	fnVal  *HostFunc
}

type preparedObject struct {
	entries []preparedEntry
}

type visitKey struct {
	typ reflect.Type
	ptr uintptr
}

type goPrepState struct {
	limits     InputLimits
	category   error
	allowFuncs bool
	usedBytes  int
	visiting   map[visitKey]struct{}
}

func (s *goPrepState) fail(cause error, path, msg string) error {
	return &InputError{
		Category: s.category,
		Cause:    cause,
		Path:     path,
		Message:  msg,
	}
}

func (s *goPrepState) addBytes(n int, path string) error {
	if s.limits.MaxBytes < 0 {
		return nil
	}
	if n < 0 || s.usedBytes > s.limits.MaxBytes-n {
		return s.fail(
			ErrInputSizeExceeded,
			path,
			fmt.Sprintf("payload exceeds maximum size of %d bytes", s.limits.MaxBytes),
		)
	}
	s.usedBytes += n
	return nil
}

func (s *goPrepState) checkDepth(depth int, path string) error {
	if s.limits.MaxDepth < 0 {
		return nil
	}
	if depth > s.limits.MaxDepth {
		return s.fail(
			ErrInputDepthExceeded,
			path,
			fmt.Sprintf("nesting depth %d exceeds maximum depth of %d", depth, s.limits.MaxDepth),
		)
	}
	return nil
}

func prepareInputs(inputs map[string]any, limits InputLimits) (*preparedObject, error) {
	if inputs == nil {
		return &preparedObject{}, nil
	}
	pv, err := prepareGoValueWithCategory(inputs, limits, ErrInvalidInput, true, "inputs")
	if err != nil {
		return nil, err
	}
	return &preparedObject{entries: pv.objVal}, nil
}

func prepareNativeExports(moduleName string, exports map[string]any, limits InputLimits) (*preparedObject, error) {
	if exports == nil {
		return &preparedObject{}, nil
	}
	pv, err := prepareGoValueWithCategory(exports, limits, ErrInvalidInput, true, fmt.Sprintf("module %q exports", moduleName))
	if err != nil {
		return nil, err
	}
	return &preparedObject{entries: pv.objVal}, nil
}

func prepareGoValue(val any, limits InputLimits, allowFuncs bool, rootPath string) (preparedValue, error) {
	return prepareGoValueWithCategory(val, limits, ErrInvalidInput, allowFuncs, rootPath)
}

func prepareGoValueWithCategory(val any, limits InputLimits, category error, allowFuncs bool, rootPath string) (preparedValue, error) {
	st := &goPrepState{
		limits:     limits.normalize(),
		category:   category,
		allowFuncs: allowFuncs,
		visiting:   make(map[visitKey]struct{}),
	}
	return st.prepare(val, 0, rootPath)
}

func (s *goPrepState) prepare(val any, depth int, path string) (preparedValue, error) {
	if val == nil {
		if err := s.addBytes(4, path); err != nil {
			return preparedValue{}, err
		}
		return preparedValue{kind: kindNull}, nil
	}

	switch v := val.(type) {
	case *HostFunc:
		if v == nil {
			if err := s.addBytes(4, path); err != nil {
				return preparedValue{}, err
			}
			return preparedValue{kind: kindNull}, nil
		}
		return s.prepareHostFunc(v, path)

	case HostFunc:
		cp := v
		return s.prepareHostFunc(&cp, path)

	case bool:
		cost := 5
		if v {
			cost = 4
		}
		if err := s.addBytes(cost, path); err != nil {
			return preparedValue{}, err
		}
		return preparedValue{kind: kindBool, bVal: v}, nil

	case string:
		if err := s.addBytes(len(v)+2, path); err != nil {
			return preparedValue{}, err
		}
		return preparedValue{kind: kindString, sVal: v}, nil

	case int:
		return s.prepareInt64(int64(v), path)
	case int8:
		return s.prepareInt64(int64(v), path)
	case int16:
		return s.prepareInt64(int64(v), path)
	case int32:
		return s.prepareInt64(int64(v), path)
	case int64:
		return s.prepareInt64(v, path)

	case uint:
		return s.prepareUint64(uint64(v), path)
	case uint8:
		return s.prepareUint64(uint64(v), path)
	case uint16:
		return s.prepareUint64(uint64(v), path)
	case uint32:
		return s.prepareUint64(uint64(v), path)
	case uint64:
		return s.prepareUint64(v, path)
	case uintptr:
		return s.prepareUint64(uint64(v), path)

	case float32:
		return s.prepareFloat64(float64(v), path)
	case float64:
		return s.prepareFloat64(v, path)

	case json.Number:
		return s.prepareJSONNumber(v, path)

	case json.RawMessage:
		return s.prepareRawJSON(v, depth, path)

	case *big.Int:
		if v == nil {
			if err := s.addBytes(4, path); err != nil {
				return preparedValue{}, err
			}
			return preparedValue{kind: kindNull}, nil
		}
		return preparedValue{}, s.fail(
			ErrUnsafeInteger,
			path,
			fmt.Sprintf("big.Int %s is not supported as a JS number; pass large integers as strings", v.String()),
		)

	case big.Int:
		return preparedValue{}, s.fail(
			ErrUnsafeInteger,
			path,
			fmt.Sprintf("big.Int %s is not supported as a JS number; pass large integers as strings", v.String()),
		)

	case time.Time:
		ts := v.Format(time.RFC3339Nano)
		if err := s.addBytes(len(ts)+2, path); err != nil {
			return preparedValue{}, err
		}
		return preparedValue{kind: kindString, sVal: ts}, nil

	case map[string]any:
		if v == nil {
			if err := s.addBytes(4, path); err != nil {
				return preparedValue{}, err
			}
			return preparedValue{kind: kindNull}, nil
		}
		rv := reflect.ValueOf(v)
		return s.prepareMap(rv, depth, path)

	case []any:
		if v == nil {
			if err := s.addBytes(4, path); err != nil {
				return preparedValue{}, err
			}
			return preparedValue{kind: kindNull}, nil
		}
		rv := reflect.ValueOf(v)
		return s.prepareSlice(rv, depth, path)
	}

	rv := reflect.ValueOf(val)
	return s.prepareReflect(rv, depth, path)
}

func (s *goPrepState) prepareHostFunc(hf *HostFunc, path string) (preparedValue, error) {
	if !s.allowFuncs {
		return preparedValue{}, s.fail(
			ErrUnsupportedType,
			path,
			"host functions are only permitted in turn inputs or registered native module exports",
		)
	}
	if hf.handler == nil {
		return preparedValue{}, s.fail(
			ErrUnsupportedType,
			path,
			fmt.Sprintf("host function %q has nil handler", hf.name),
		)
	}
	if err := s.addBytes(16+len(hf.name), path); err != nil {
		return preparedValue{}, err
	}
	return preparedValue{kind: kindHostFunc, fnVal: hf}, nil
}

func (s *goPrepState) prepareInt64(v int64, path string) (preparedValue, error) {
	if v < MinSafeInteger || v > MaxSafeInteger {
		return preparedValue{}, s.fail(
			ErrUnsafeInteger,
			path,
			fmt.Sprintf("integer %d exceeds JavaScript safe integer range [%d, %d]; pass large integers as strings", v, MinSafeInteger, MaxSafeInteger),
		)
	}
	if err := s.addBytes(len(strconv.FormatInt(v, 10)), path); err != nil {
		return preparedValue{}, err
	}
	return preparedValue{kind: kindInt, iVal: v}, nil
}

func (s *goPrepState) prepareUint64(v uint64, path string) (preparedValue, error) {
	if v > uint64(MaxSafeInteger) {
		return preparedValue{}, s.fail(
			ErrUnsafeInteger,
			path,
			fmt.Sprintf("integer %d exceeds JavaScript safe integer range [%d, %d]; pass large integers as strings", v, MinSafeInteger, MaxSafeInteger),
		)
	}
	if err := s.addBytes(len(strconv.FormatUint(v, 10)), path); err != nil {
		return preparedValue{}, err
	}
	return preparedValue{kind: kindInt, iVal: int64(v)}, nil
}

func (s *goPrepState) prepareFloat64(v float64, path string) (preparedValue, error) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return preparedValue{}, s.fail(
			ErrUnsupportedType,
			path,
			fmt.Sprintf("non-finite floating-point value %v is not valid JSON", v),
		)
	}
	if math.Trunc(v) == v {
		if v > float64(MaxSafeInteger) || v < float64(MinSafeInteger) {
			return preparedValue{}, s.fail(
				ErrUnsafeInteger,
				path,
				fmt.Sprintf("number %g exceeds JavaScript safe integer range [%d, %d]; pass large integers as strings", v, MinSafeInteger, MaxSafeInteger),
			)
		}
		iv := int64(v)
		if err := s.addBytes(len(strconv.FormatInt(iv, 10)), path); err != nil {
			return preparedValue{}, err
		}
		return preparedValue{kind: kindInt, iVal: iv}, nil
	}
	if err := s.addBytes(len(strconv.FormatFloat(v, 'g', -1, 64)), path); err != nil {
		return preparedValue{}, err
	}
	return preparedValue{kind: kindFloat, fVal: v}, nil
}

func (s *goPrepState) prepareJSONNumber(n json.Number, path string) (preparedValue, error) {
	raw := string(n)
	if raw == "" {
		return preparedValue{}, s.fail(ErrUnsupportedType, path, "empty json.Number")
	}
	if !strings.ContainsAny(raw, ".eE") {
		iv, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			if errors.Is(err, strconv.ErrRange) {
				if _, ok := new(big.Int).SetString(raw, 10); ok {
					return preparedValue{}, s.fail(
						ErrUnsafeInteger,
						path,
						fmt.Sprintf("integer %s exceeds JavaScript safe integer range [%d, %d]; pass large integers as strings", raw, MinSafeInteger, MaxSafeInteger),
					)
				}
			}
			return preparedValue{}, s.fail(ErrUnsupportedType, path, fmt.Sprintf("invalid json.Number %q", raw))
		}
		return s.prepareInt64(iv, path)
	}
	fv, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) {
			return preparedValue{}, s.fail(
				ErrUnsafeInteger,
				path,
				fmt.Sprintf("number %s exceeds JavaScript safe range; pass large numbers as strings", raw),
			)
		}
		return preparedValue{}, s.fail(ErrUnsupportedType, path, fmt.Sprintf("invalid json.Number %q", raw))
	}
	return s.prepareFloat64(fv, path)
}

func (s *goPrepState) prepareRawJSON(raw json.RawMessage, depth int, path string) (preparedValue, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return preparedValue{}, s.fail(ErrUnsupportedType, path, "empty json.RawMessage")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var decoded any
	if err := dec.Decode(&decoded); err != nil {
		return preparedValue{}, s.fail(ErrUnsupportedType, path, fmt.Sprintf("invalid JSON payload: %v", err))
	}
	var trailing any
	if err := dec.Decode(&trailing); err == nil {
		return preparedValue{}, s.fail(ErrUnsupportedType, path, "unexpected trailing data in json.RawMessage")
	}
	prevAllow := s.allowFuncs
	s.allowFuncs = false
	defer func() { s.allowFuncs = prevAllow }()
	return s.prepare(decoded, depth, path)
}

func (s *goPrepState) prepareReflect(rv reflect.Value, depth int, path string) (preparedValue, error) {
	if !rv.IsValid() {
		if err := s.addBytes(4, path); err != nil {
			return preparedValue{}, err
		}
		return preparedValue{kind: kindNull}, nil
	}

	switch rv.Kind() {
	case reflect.Interface:
		if rv.IsNil() {
			if err := s.addBytes(4, path); err != nil {
				return preparedValue{}, err
			}
			return preparedValue{kind: kindNull}, nil
		}
		return s.prepare(rv.Elem().Interface(), depth, path)

	case reflect.Pointer:
		if rv.IsNil() {
			if err := s.addBytes(4, path); err != nil {
				return preparedValue{}, err
			}
			return preparedValue{kind: kindNull}, nil
		}
		key := visitKey{typ: rv.Type(), ptr: rv.Pointer()}
		if _, seen := s.visiting[key]; seen {
			return preparedValue{}, s.fail(ErrUnsupportedType, path, "circular reference detected")
		}
		s.visiting[key] = struct{}{}
		defer delete(s.visiting, key)
		return s.prepare(rv.Elem().Interface(), depth, path)

	case reflect.Bool:
		return s.prepare(rv.Bool(), depth, path)
	case reflect.String:
		return s.prepare(rv.String(), depth, path)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return s.prepareInt64(rv.Int(), path)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return s.prepareUint64(rv.Uint(), path)
	case reflect.Float32, reflect.Float64:
		return s.prepareFloat64(rv.Float(), path)

	case reflect.Map:
		return s.prepareMap(rv, depth, path)

	case reflect.Slice:
		return s.prepareSlice(rv, depth, path)

	case reflect.Array:
		return s.prepareArray(rv, depth, path)

	case reflect.Struct:
		return s.prepareStruct(rv, depth, path)

	case reflect.Func:
		return preparedValue{}, s.fail(
			ErrUnsupportedType,
			path,
			"raw Go functions are not permitted; wrap host functions with NewFunc (async) or NewSyncFunc (explicit sync)",
		)

	default:
		return preparedValue{}, s.fail(
			ErrUnsupportedType,
			path,
			fmt.Sprintf("unsupported Go type %s", rv.Type()),
		)
	}
}

func (s *goPrepState) prepareMap(rv reflect.Value, depth int, path string) (preparedValue, error) {
	if rv.IsNil() {
		if err := s.addBytes(4, path); err != nil {
			return preparedValue{}, err
		}
		return preparedValue{kind: kindNull}, nil
	}
	if rv.Type().Key().Kind() != reflect.String {
		return preparedValue{}, s.fail(
			ErrUnsupportedType,
			path,
			fmt.Sprintf("map key type %s is not supported; only string-keyed maps are allowed", rv.Type().Key()),
		)
	}
	if err := s.checkDepth(depth+1, path); err != nil {
		return preparedValue{}, err
	}
	if err := s.addBytes(2, path); err != nil {
		return preparedValue{}, err
	}

	ptr := rv.Pointer()
	if ptr != 0 {
		key := visitKey{typ: rv.Type(), ptr: ptr}
		if _, seen := s.visiting[key]; seen {
			return preparedValue{}, s.fail(ErrUnsupportedType, path, "circular reference detected")
		}
		s.visiting[key] = struct{}{}
		defer delete(s.visiting, key)
	}

	rawKeys := rv.MapKeys()
	keys := make([]string, len(rawKeys))
	for i, rk := range rawKeys {
		keys[i] = rk.String()
	}
	slices.Sort(keys)

	entries := make([]preparedEntry, 0, len(keys))
	keyType := rv.Type().Key()
	for i, k := range keys {
		sep := 1 // ':'
		if i > 0 {
			sep++ // ','
		}
		childPath := path + "." + k
		if err := s.addBytes(len(k)+2+sep, childPath); err != nil {
			return preparedValue{}, err
		}
		kv := reflect.ValueOf(k)
		if kv.Type() != keyType {
			kv = kv.Convert(keyType)
		}
		mv := rv.MapIndex(kv)
		elem, err := s.prepare(mv.Interface(), depth+1, childPath)
		if err != nil {
			return preparedValue{}, err
		}
		entries = append(entries, preparedEntry{key: k, val: elem})
	}
	return preparedValue{kind: kindObject, objVal: entries}, nil
}

func (s *goPrepState) prepareSlice(rv reflect.Value, depth int, path string) (preparedValue, error) {
	if rv.IsNil() {
		if err := s.addBytes(4, path); err != nil {
			return preparedValue{}, err
		}
		return preparedValue{kind: kindNull}, nil
	}
	if err := s.checkDepth(depth+1, path); err != nil {
		return preparedValue{}, err
	}
	if err := s.addBytes(2, path); err != nil {
		return preparedValue{}, err
	}

	n := rv.Len()
	if n > 0 {
		ptr := rv.Pointer()
		if ptr != 0 {
			key := visitKey{typ: rv.Type(), ptr: ptr}
			if _, seen := s.visiting[key]; seen {
				return preparedValue{}, s.fail(ErrUnsupportedType, path, "circular reference detected")
			}
			s.visiting[key] = struct{}{}
			defer delete(s.visiting, key)
		}
	}

	items := make([]preparedValue, 0, n)
	for i := range n {
		childPath := fmt.Sprintf("%s[%d]", path, i)
		if i > 0 {
			if err := s.addBytes(1, childPath); err != nil {
				return preparedValue{}, err
			}
		}
		elem, err := s.prepare(rv.Index(i).Interface(), depth+1, childPath)
		if err != nil {
			return preparedValue{}, err
		}
		items = append(items, elem)
	}
	return preparedValue{kind: kindArray, arrVal: items}, nil
}

func (s *goPrepState) prepareArray(rv reflect.Value, depth int, path string) (preparedValue, error) {
	if err := s.checkDepth(depth+1, path); err != nil {
		return preparedValue{}, err
	}
	if err := s.addBytes(2, path); err != nil {
		return preparedValue{}, err
	}
	n := rv.Len()
	items := make([]preparedValue, 0, n)
	for i := range n {
		childPath := fmt.Sprintf("%s[%d]", path, i)
		if i > 0 {
			if err := s.addBytes(1, childPath); err != nil {
				return preparedValue{}, err
			}
		}
		elem, err := s.prepare(rv.Index(i).Interface(), depth+1, childPath)
		if err != nil {
			return preparedValue{}, err
		}
		items = append(items, elem)
	}
	return preparedValue{kind: kindArray, arrVal: items}, nil
}

func (s *goPrepState) prepareStruct(rv reflect.Value, depth int, path string) (preparedValue, error) {
	if err := s.checkDepth(depth+1, path); err != nil {
		return preparedValue{}, err
	}
	if err := s.addBytes(2, path); err != nil {
		return preparedValue{}, err
	}
	rt := rv.Type()
	entries := make([]preparedEntry, 0, rt.NumField())
	for i := range rt.NumField() {
		sf := rt.Field(i)
		if !sf.IsExported() {
			continue
		}
		name, omitEmpty, skip := parseJSONTag(sf)
		if skip {
			continue
		}
		fv := rv.Field(i)
		if omitEmpty && fv.IsZero() {
			continue
		}
		sep := 1
		if len(entries) > 0 {
			sep++
		}
		childPath := path + "." + name
		if err := s.addBytes(len(name)+2+sep, childPath); err != nil {
			return preparedValue{}, err
		}
		elem, err := s.prepare(fv.Interface(), depth+1, childPath)
		if err != nil {
			return preparedValue{}, err
		}
		entries = append(entries, preparedEntry{key: name, val: elem})
	}
	return preparedValue{kind: kindObject, objVal: entries}, nil
}

func parseJSONTag(sf reflect.StructField) (name string, omitEmpty bool, skip bool) {
	tag := sf.Tag.Get("json")
	if tag == "-" {
		return "", false, true
	}
	if tag == "" {
		return sf.Name, false, false
	}
	parts := strings.Split(tag, ",")
	name = parts[0]
	if name == "" {
		name = sf.Name
	}
	for _, opt := range parts[1:] {
		if opt == "omitempty" {
			omitEmpty = true
		}
	}
	return name, omitEmpty, false
}

// --- JS -> Go argument extraction & validation ---

type jsExtractState struct {
	objectProto *goja.Object
	limits      InputLimits
	usedBytes   int
	visiting    map[*goja.Object]struct{}
}

func (s *jsExtractState) fail(cause error, path, msg string) error {
	return &InputError{
		Category: ErrInvalidArgument,
		Cause:    cause,
		Path:     path,
		Message:  msg,
	}
}

func (s *jsExtractState) addBytes(n int, path string) error {
	if s.limits.MaxBytes < 0 {
		return nil
	}
	if n < 0 || s.usedBytes > s.limits.MaxBytes-n {
		return s.fail(
			ErrInputSizeExceeded,
			path,
			fmt.Sprintf("arguments exceed maximum size of %d bytes", s.limits.MaxBytes),
		)
	}
	s.usedBytes += n
	return nil
}

func (s *jsExtractState) checkDepth(depth int, path string) error {
	if s.limits.MaxDepth < 0 {
		return nil
	}
	if depth > s.limits.MaxDepth {
		return s.fail(
			ErrInputDepthExceeded,
			path,
			fmt.Sprintf("argument nesting depth %d exceeds maximum depth of %d", depth, s.limits.MaxDepth),
		)
	}
	return nil
}

func extractJSArgs(objectProto *goja.Object, rawArgs []goja.Value, limits InputLimits) ([]any, error) {
	if len(rawArgs) == 0 {
		return []any{}, nil
	}
	st := &jsExtractState{
		objectProto: objectProto,
		limits:      limits.normalize(),
		visiting:    make(map[*goja.Object]struct{}),
	}
	out := make([]any, len(rawArgs))
	for i, arg := range rawArgs {
		path := fmt.Sprintf("arg[%d]", i)
		v, err := st.extract(arg, 0, path)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

func (s *jsExtractState) extract(v goja.Value, depth int, path string) (any, error) {
	if v == nil || goja.IsUndefined(v) {
		return nil, s.fail(
			ErrUnsupportedType,
			path,
			"undefined is not a valid JSON argument; pass null or omit optional fields",
		)
	}
	if goja.IsNull(v) {
		if err := s.addBytes(4, path); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if goja.IsBigInt(v) {
		return nil, s.fail(
			ErrUnsafeInteger,
			path,
			"BigInt arguments are not supported; pass large integers as strings",
		)
	}
	if _, isSym := v.(*goja.Symbol); isSym {
		return nil, s.fail(ErrUnsupportedType, path, "Symbol is not a valid JSON argument")
	}

	if obj, isObj := v.(*goja.Object); isObj {
		return s.extractObject(obj, depth, path)
	}

	if goja.IsString(v) {
		str := v.String()
		if err := s.addBytes(len(str)+2, path); err != nil {
			return nil, err
		}
		return str, nil
	}

	if goja.IsNumber(v) {
		if goja.IsNaN(v) || goja.IsInfinity(v) {
			return nil, s.fail(
				ErrUnsupportedType,
				path,
				fmt.Sprintf("non-finite number %s is not a valid JSON argument", safeValueString(v)),
			)
		}
		exported := v.Export()
		switch num := exported.(type) {
		case int64:
			if num < MinSafeInteger || num > MaxSafeInteger {
				return nil, s.fail(
					ErrUnsafeInteger,
					path,
					fmt.Sprintf("integer %d exceeds JavaScript safe integer range [%d, %d]; pass large integers as strings", num, MinSafeInteger, MaxSafeInteger),
				)
			}
			if err := s.addBytes(len(strconv.FormatInt(num, 10)), path); err != nil {
				return nil, err
			}
			return num, nil
		case float64:
			if math.IsNaN(num) || math.IsInf(num, 0) {
				return nil, s.fail(
					ErrUnsupportedType,
					path,
					fmt.Sprintf("non-finite number %v is not a valid JSON argument", num),
				)
			}
			if math.Trunc(num) == num {
				if num > float64(MaxSafeInteger) || num < float64(MinSafeInteger) {
					return nil, s.fail(
						ErrUnsafeInteger,
						path,
						fmt.Sprintf("number %g exceeds JavaScript safe integer range [%d, %d]; pass large integers as strings", num, MinSafeInteger, MaxSafeInteger),
					)
				}
				iv := int64(num)
				if err := s.addBytes(len(strconv.FormatInt(iv, 10)), path); err != nil {
					return nil, err
				}
				return iv, nil
			}
			if err := s.addBytes(len(strconv.FormatFloat(num, 'g', -1, 64)), path); err != nil {
				return nil, err
			}
			return num, nil
		default:
			return nil, s.fail(ErrUnsupportedType, path, fmt.Sprintf("unsupported numeric value %T", exported))
		}
	}

	if b, ok := v.Export().(bool); ok {
		cost := 5
		if b {
			cost = 4
		}
		if err := s.addBytes(cost, path); err != nil {
			return nil, err
		}
		return b, nil
	}

	return nil, s.fail(ErrUnsupportedType, path, fmt.Sprintf("unsupported JS argument value %q", safeValueString(v)))
}

func (s *jsExtractState) extractObject(obj *goja.Object, depth int, path string) (any, error) {
	if _, isFn := goja.AssertFunction(obj); isFn {
		return nil, s.fail(ErrUnsupportedType, path, "functions cannot be passed as arguments to host functions")
	}

	cls := obj.ClassName()
	switch cls {
	case "Array":
		if err := s.checkDepth(depth+1, path); err != nil {
			return nil, err
		}
		if err := s.addBytes(2, path); err != nil {
			return nil, err
		}
		if _, seen := s.visiting[obj]; seen {
			return nil, s.fail(ErrUnsupportedType, path, "circular reference detected in array argument")
		}
		s.visiting[obj] = struct{}{}
		defer delete(s.visiting, obj)

		lenVal, err := safeGetPropErr(obj, "length")
		if err != nil {
			return nil, s.fail(ErrUnsupportedType, path, fmt.Sprintf("failed reading array length: %v", err))
		}
		rawLen := lenVal.ToInteger()
		if rawLen < 0 || (s.limits.MaxBytes > 0 && rawLen > int64(s.limits.MaxBytes)) {
			return nil, s.fail(
				ErrInputSizeExceeded,
				path,
				fmt.Sprintf("array length %d exceeds maximum size budget of %d bytes", rawLen, s.limits.MaxBytes),
			)
		}
		n := int(rawLen)
		arr := make([]any, 0, min(n, 256))
		for i := range n {
			childPath := fmt.Sprintf("%s[%d]", path, i)
			if i > 0 {
				if err := s.addBytes(1, childPath); err != nil {
					return nil, err
				}
			}
			elemVal, err := safeGetPropErr(obj, strconv.Itoa(i))
			if err != nil {
				return nil, s.fail(ErrUnsupportedType, childPath, fmt.Sprintf("failed reading array element: %v", err))
			}
			elem, err := s.extract(elemVal, depth+1, childPath)
			if err != nil {
				return nil, err
			}
			arr = append(arr, elem)
		}
		return arr, nil

	case "Object":
		if !s.isPlainJSObject(obj) {
			return nil, s.fail(
				ErrUnsupportedType,
				path,
				fmt.Sprintf("unsupported non-plain JS object (%s); pass plain JSON objects, arrays, or primitives", describeJSObject(obj)),
			)
		}
		if err := s.checkDepth(depth+1, path); err != nil {
			return nil, err
		}
		if err := s.addBytes(2, path); err != nil {
			return nil, err
		}
		if _, seen := s.visiting[obj]; seen {
			return nil, s.fail(ErrUnsupportedType, path, "circular reference detected in object argument")
		}
		s.visiting[obj] = struct{}{}
		defer delete(s.visiting, obj)

		keys, err := safeObjectKeys(obj)
		if err != nil {
			return nil, s.fail(ErrUnsupportedType, path, fmt.Sprintf("failed enumerating object keys: %v", err))
		}
		res := make(map[string]any, len(keys))
		for i, k := range keys {
			sep := 1
			if i > 0 {
				sep++
			}
			childPath := path + "." + k
			if err := s.addBytes(len(k)+2+sep, childPath); err != nil {
				return nil, err
			}
			propVal, err := safeGetPropErr(obj, k)
			if err != nil {
				return nil, s.fail(ErrUnsupportedType, childPath, fmt.Sprintf("failed reading property %q: %v", k, err))
			}
			extracted, err := s.extract(propVal, depth+1, childPath)
			if err != nil {
				return nil, err
			}
			res[k] = extracted
		}
		return res, nil

	default:
		return nil, s.fail(
			ErrUnsupportedType,
			path,
			fmt.Sprintf("unsupported JS object type %q; pass plain JSON objects, arrays, or primitives", cls),
		)
	}
}

func (s *jsExtractState) isPlainJSObject(obj *goja.Object) bool {
	if obj == nil {
		return false
	}
	if et := obj.ExportType(); et != nil {
		// Reject exotic goja runtime objects such as *goja.Promise even if their prototype was altered.
		if et == reflect.TypeOf((*goja.Promise)(nil)) {
			return false
		}
	}
	proto := obj.Prototype()
	if proto == nil {
		// Object.create(null) is a plain null-prototype dictionary.
		return true
	}
	if s.objectProto != nil && proto.SameAs(s.objectProto) {
		return true
	}
	return false
}

func describeJSObject(obj *goja.Object) string {
	if obj == nil {
		return "Object"
	}
	if ctor, ok := safeGetProp(obj, "constructor"); ok && ctor != nil && !goja.IsUndefined(ctor) && !goja.IsNull(ctor) {
		if ctorObj, ok := ctor.(*goja.Object); ok {
			if nameVal, ok := safeGetProp(ctorObj, "name"); ok && nameVal != nil && goja.IsString(nameVal) && nameVal.String() != "" {
				return nameVal.String()
			}
		}
	}
	return obj.ClassName()
}

func safeGetPropErr(obj *goja.Object, name string) (val goja.Value, err error) {
	if obj == nil {
		return nil, errors.New("nil object")
	}
	defer func() {
		if rec := recover(); rec != nil {
			repanicInterrupt(rec)
			val = nil
			if e, ok := rec.(error); ok {
				err = e
				return
			}
			err = fmt.Errorf("%v", rec)
		}
	}()
	return obj.Get(name), nil
}

func safeObjectKeys(obj *goja.Object) (keys []string, err error) {
	if obj == nil {
		return nil, errors.New("nil object")
	}
	defer func() {
		if rec := recover(); rec != nil {
			repanicInterrupt(rec)
			keys = nil
			if e, ok := rec.(error); ok {
				err = e
				return
			}
			err = fmt.Errorf("%v", rec)
		}
	}()
	return obj.Keys(), nil
}
