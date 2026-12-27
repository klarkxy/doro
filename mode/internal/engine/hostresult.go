package engine

import (
	"math"
	"slices"
	"strconv"
	"unicode/utf8"

	"github.com/dop251/goja"
)

// HostResult and *HostResult are optional HostFunc return envelopes.
// A nil *HostResult becomes JS null with no receipt. Only Value is
// delivered to JS. ArrayProperties adds non-enumerable, read-only properties
// to a returned array. SourceWarning describes an incomplete upstream call,
// independently of the JS return value and the output and console budgets.
type HostResult struct {
	Value           any
	ArrayProperties map[string]any
	SourceWarning   *SourceWarning
}

// SourceWarning reports one partial host call. Truncated means that more
// results are known to exist. Otherwise coverage could not be verified.
// Use short, non-sensitive descriptions, never paths or source content.
type SourceWarning struct {
	Source     string `json:"source"`
	Reason     string `json:"reason"`
	Truncated  bool   `json:"truncated"`
	NextOffset int    `json:"next_offset,omitempty"`
	Hint       string `json:"hint"`
}

const (
	MaxSourceNameBytes   = 64
	MaxSourceReasonBytes = 64
	MaxSourceHintBytes   = 512
	maxSourceWarnings    = 8
)

// An ArrayIndex is a canonical decimal name in [0, 2^32-2].
// "01" and "4294967295" are ordinary, non-index properties.
func isArrayIndex(name string) bool {
	n, err := strconv.ParseUint(name, 10, 32)
	return err == nil && n < math.MaxUint32 && strconv.FormatUint(n, 10) == name
}

// Validate the envelope only at the HostFunc boundary. JS maps, request
// inputs and nested values cannot supply receipts. Array properties share
// the value's byte budget and go through the same data-only validation.
func prepareHostResult(value any, limits InputLimits, name string) (preparedValue, *SourceWarning, error) {
	var result HostResult
	switch v := value.(type) {
	case HostResult:
		result = v
	case *HostResult:
		if v != nil {
			result = *v
		}
	default:
		pv, err := prepareGoValue(value, limits, false, name+" return")
		return pv, nil, err
	}
	st := newGoPrepState(limits, ErrInvalidInput, false)
	path := rootValuePath(name + " return")
	pv, err := st.prepare(result.Value, 0, path)
	if err != nil {
		return preparedValue{}, nil, err
	}
	if len(result.ArrayProperties) != 0 {
		if pv.kind != kindArray {
			return preparedValue{}, nil, st.fail(ErrUnsupportedType, path, "array properties require an array result")
		}
		props, err := st.prepare(result.ArrayProperties, 0, path)
		if err != nil {
			return preparedValue{}, nil, err
		}
		for _, prop := range props.objVal {
			if !utf8.ValidString(prop.key) {
				return preparedValue{}, nil, st.fail(ErrUnsupportedType, path, "array property names must be valid UTF-8")
			}
			if prop.key == "length" || isArrayIndex(prop.key) {
				return preparedValue{}, nil, st.fail(ErrUnsupportedType, path, "array properties cannot replace length or indices")
			}
		}
		pv.objVal = props.objVal
	}
	if result.SourceWarning == nil {
		return pv, nil, nil
	}
	warning := *result.SourceWarning
	if len(warning.Source) > MaxSourceNameBytes || len(warning.Reason) > MaxSourceReasonBytes || len(warning.Hint) > MaxSourceHintBytes {
		return preparedValue{}, nil, st.fail(ErrInputSizeExceeded, path, "source warning is too long")
	}
	return pv, &warning, nil
}

// Both paths run on the event loop. Record only validated results delivered
// to the owning scope, never detached work from another turn.
func (r *Runtime) deliverHostResult(vm *goja.Runtime, scope *evalScope, pv preparedValue, warning *SourceWarning) (goja.Value, error) {
	value := r.materializeValue(vm, pv, nil, false)
	if pv.kind == kindArray && len(pv.objVal) > 0 {
		arr := value.ToObject(vm)
		for _, prop := range pv.objVal {
			v := r.materializeValue(vm, prop.val, nil, false)
			if err := arr.DefineDataProperty(prop.key, v, goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE); err != nil {
				return nil, err
			}
		}
	}
	if scope != nil && warning != nil {
		scope.recordSourceWarning(*warning)
	}
	return value, nil
}

func (s *evalScope) recordSourceWarning(w SourceWarning) {
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	if s.aborted.Load() || s.outcomeSent.Load() || slices.Contains(s.sourceWarnings, w) {
		return
	}
	if len(s.sourceWarnings) < maxSourceWarnings {
		s.sourceWarnings = append(s.sourceWarnings, w)
	} else {
		s.sourceWarningsDropped++
	}
}

// An interrupt or Close can return while a synchronous handler is still on
// the event loop. Seal under the writer's lock before transferring ownership.
func (s *evalScope) takeSourceWarnings(result *ExecResult) {
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	s.outcomeSent.Store(true)
	result.SourceWarnings, s.sourceWarnings = s.sourceWarnings, nil
	result.SourceWarningsDropped = s.sourceWarningsDropped
}
