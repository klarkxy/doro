// Baseline MoeJS input validation & materialization for Wave 1 (#348).
// TODO(#349): complete full input validation, reflection paths, cycle/limit checks, and benchmarks in #349.
package moengine

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/MoeForge/moejs"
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
// values crossing the Go <-> JS boundary.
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

type valuePath []byte

func rootValuePath(name string) valuePath {
	return append(make(valuePath, 0, 96), name...)
}

func (p valuePath) field(name string) valuePath {
	if p == nil {
		return nil
	}
	return append(append(p, '.'), name...)
}

func (p valuePath) index(i int) valuePath {
	if p == nil {
		return nil
	}
	return append(strconv.AppendInt(append(p, '['), int64(i), 10), ']')
}

func integerBytes(v int64) int {
	var buf [20]byte
	return len(strconv.AppendInt(buf[:0], v, 10))
}

func floatBytes(v float64) int {
	var buf [32]byte
	return len(strconv.AppendFloat(buf[:0], v, 'g', -1, 64))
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
	typ    reflect.Type
	ptr    uintptr
	length int
}

type goPrepState struct {
	limits     InputLimits
	category   error
	allowFuncs bool
	usedBytes  int
	visiting   map[visitKey]struct{}
}

func newGoPrepState(limits InputLimits, category error, allowFuncs bool) *goPrepState {
	return &goPrepState{
		limits:     limits.normalize(),
		category:   category,
		allowFuncs: allowFuncs,
		visiting:   make(map[visitKey]struct{}),
	}
}

func (s *goPrepState) fail(cause error, path valuePath, msg string) error {
	return &InputError{
		Category: s.category,
		Cause:    cause,
		Path:     string(path),
		Message:  msg,
	}
}

func (s *goPrepState) addBytes(n int, path valuePath) error {
	if s.limits.MaxBytes < 0 {
		return nil
	}
	if n < 0 || s.usedBytes > s.limits.MaxBytes-n {
		return s.fail(ErrInputSizeExceeded, path, fmt.Sprintf("payload exceeds maximum size of %d bytes", s.limits.MaxBytes))
	}
	s.usedBytes += n
	return nil
}

func (s *goPrepState) checkDepth(depth int, path valuePath) error {
	if s.limits.MaxDepth < 0 {
		return nil
	}
	if depth > s.limits.MaxDepth {
		return s.fail(ErrInputDepthExceeded, path, fmt.Sprintf("nesting depth %d exceeds maximum depth of %d", depth, s.limits.MaxDepth))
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
	st := newGoPrepState(limits, category, allowFuncs)
	return st.prepare(val, 0, rootValuePath(rootPath))
}

func (s *goPrepState) prepare(val any, depth int, path valuePath) (preparedValue, error) {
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
		if !s.allowFuncs {
			return preparedValue{}, s.fail(ErrUnsupportedType, path, "HostFunc is not allowed here")
		}
		return preparedValue{kind: kindHostFunc, fnVal: v}, nil
	case bool:
		n := 5
		if v {
			n = 4
		}
		if err := s.addBytes(n, path); err != nil {
			return preparedValue{}, err
		}
		return preparedValue{kind: kindBool, bVal: v}, nil
	case string:
		if err := s.addBytes(len(v)+2, path); err != nil {
			return preparedValue{}, err
		}
		return preparedValue{kind: kindString, sVal: v}, nil
	case int:
		return s.prepareInt(int64(v), path)
	case int8:
		return s.prepareInt(int64(v), path)
	case int16:
		return s.prepareInt(int64(v), path)
	case int32:
		return s.prepareInt(int64(v), path)
	case int64:
		return s.prepareInt(v, path)
	case uint:
		if uint64(v) > uint64(MaxSafeInteger) {
			return preparedValue{}, s.fail(ErrUnsafeInteger, path, "integer exceeds JS safe integer range")
		}
		return s.prepareInt(int64(v), path)
	case uint8:
		return s.prepareInt(int64(v), path)
	case uint16:
		return s.prepareInt(int64(v), path)
	case uint32:
		return s.prepareInt(int64(v), path)
	case uint64:
		if v > uint64(MaxSafeInteger) {
			return preparedValue{}, s.fail(ErrUnsafeInteger, path, "integer exceeds JS safe integer range")
		}
		return s.prepareInt(int64(v), path)
	case float32:
		return s.prepareFloat(float64(v), path)
	case float64:
		return s.prepareFloat(v, path)
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return s.prepareInt(i, path)
		}
		f, err := v.Float64()
		if err != nil {
			return preparedValue{}, s.fail(ErrUnsupportedType, path, "invalid json.Number")
		}
		return s.prepareFloat(f, path)
	case map[string]any:
		if v == nil {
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
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		entries := make([]preparedEntry, 0, len(keys))
		for _, k := range keys {
			if err := s.addBytes(len(k)+4, path); err != nil {
				return preparedValue{}, err
			}
			pv, err := s.prepare(v[k], depth+1, path.field(k))
			if err != nil {
				return preparedValue{}, err
			}
			entries = append(entries, preparedEntry{key: k, val: pv})
		}
		return preparedValue{kind: kindObject, objVal: entries}, nil
	case []any:
		if v == nil {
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
		arr := make([]preparedValue, len(v))
		for i, elem := range v {
			pv, err := s.prepare(elem, depth+1, path.index(i))
			if err != nil {
				return preparedValue{}, err
			}
			arr[i] = pv
		}
		return preparedValue{kind: kindArray, arrVal: arr}, nil
	case []string:
		if v == nil {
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
		arr := make([]preparedValue, len(v))
		for i, sElem := range v {
			if err := s.addBytes(len(sElem)+3, path.index(i)); err != nil {
				return preparedValue{}, err
			}
			arr[i] = preparedValue{kind: kindString, sVal: sElem}
		}
		return preparedValue{kind: kindArray, arrVal: arr}, nil
	}
	return preparedValue{}, s.fail(ErrUnsupportedType, path, fmt.Sprintf("unsupported Go type %T", val))
}

func (s *goPrepState) prepareInt(v int64, path valuePath) (preparedValue, error) {
	if v < MinSafeInteger || v > MaxSafeInteger {
		return preparedValue{}, s.fail(ErrUnsafeInteger, path, "integer exceeds JS safe integer range")
	}
	if err := s.addBytes(integerBytes(v), path); err != nil {
		return preparedValue{}, err
	}
	return preparedValue{kind: kindInt, iVal: v}, nil
}

func (s *goPrepState) prepareFloat(v float64, path valuePath) (preparedValue, error) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return preparedValue{}, s.fail(ErrUnsupportedType, path, "non-finite float is not supported")
	}
	if err := s.addBytes(floatBytes(v), path); err != nil {
		return preparedValue{}, err
	}
	return preparedValue{kind: kindFloat, fVal: v}, nil
}

func (r *Runtime) materializeInputs(vm *moejs.Runtime, prepared *preparedObject, scope *evalScope) *moejs.Object {
	realm := vm.Realm()
	obj := realm.NewObject()
	if prepared == nil {
		return obj
	}
	path := rootValuePath("inputs")
	for _, entry := range prepared.entries {
		v := r.materializeValue(vm, entry.val, path.field(entry.key), false, scope)
		_ = defineDataProp(realm, obj, entry.key, v, true, true, true)
	}
	return obj
}

func (r *Runtime) materializeValue(vm *moejs.Runtime, pv preparedValue, path valuePath, native bool, scope *evalScope) moejs.Value {
	realm := vm.Realm()
	switch pv.kind {
	case kindNull:
		return moejs.Null()
	case kindBool:
		return moejs.Bool(pv.bVal)
	case kindInt:
		return moejs.Int(pv.iVal)
	case kindFloat:
		return moejs.Number(pv.fVal)
	case kindString:
		return strVal(pv.sVal)
	case kindArray:
		elems := make([]moejs.Value, len(pv.arrVal))
		for i, elem := range pv.arrVal {
			elems[i] = r.materializeValue(vm, elem, path.index(i), native, scope)
		}
		return objVal(realm.NewArrayFromSlice(elems))
	case kindObject:
		obj := realm.NewObject()
		for _, entry := range pv.objVal {
			v := r.materializeValue(vm, entry.val, path.field(entry.key), native, scope)
			_ = defineDataProp(realm, obj, entry.key, v, true, true, true)
		}
		return objVal(obj)
	case kindHostFunc:
		fallback := ""
		if len(path) > 0 {
			fallback = strings.TrimPrefix(string(path), "inputs.")
		}
		return r.materializeHostFunc(vm, pv.fnVal, fallback, native, scope)
	default:
		return moejs.Null()
	}
}

// BindNativeExports validates and materializes a host-registered native module's
// exports onto vm using the exact same validation and HostFunc binding pipeline.
func (r *Runtime) BindNativeExports(vm *moejs.Runtime, moduleName string, exports map[string]any) (*moejs.Object, error) {
	prepared, err := prepareNativeExports(moduleName, exports, r.inputLimits)
	if err != nil {
		return nil, err
	}
	realm := vm.Realm()
	obj := realm.NewObject()
	path := rootValuePath(moduleName)
	for _, entry := range prepared.entries {
		v := r.materializeValue(vm, entry.val, path.field(entry.key), true, nil)
		_ = defineDataProp(realm, obj, entry.key, v, true, true, true)
	}
	return obj, nil
}
