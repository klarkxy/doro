package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"

	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/parser"
)

const (
	// DefaultMaxVarSnapshotBytes is the default per-binding JSON snapshot cap (1 MiB).
	DefaultMaxVarSnapshotBytes = 1 * 1024 * 1024

	// DefaultMaxTotalSnapshotBytes is the default total JSON snapshot cap across all bindings (8 MiB).
	DefaultMaxTotalSnapshotBytes = 8 * 1024 * 1024
)

// SnapshotOptions configures bounds for Runtime.InspectBindings / Session.InspectBindings.
type SnapshotOptions struct {
	// MaxVarBytes caps the serialized JSON byte size of a single binding.
	// Zero or negative uses DefaultMaxVarSnapshotBytes (1 MiB).
	MaxVarBytes int

	// MaxTotalBytes caps the cumulative serialized JSON byte size across all bindings.
	// Zero or negative uses DefaultMaxTotalSnapshotBytes (8 MiB).
	MaxTotalBytes int
}

func (o SnapshotOptions) normalize() SnapshotOptions {
	if o.MaxVarBytes <= 0 {
		o.MaxVarBytes = DefaultMaxVarSnapshotBytes
	}
	if o.MaxTotalBytes <= 0 {
		o.MaxTotalBytes = DefaultMaxTotalSnapshotBytes
	}
	return o
}

// BindingSnapshot describes a single top-level binding stored in the runtime's slots table.
// Produced strictly read-only without executing JS getters or Proxy traps.
type BindingSnapshot struct {
	Name             string `json:"name"`
	IsConst          bool   `json:"is_const"`
	TypeSummary      string `json:"type_summary"`
	SizeBytes        int    `json:"size_bytes,omitempty"`
	Restorable       bool   `json:"restorable"`
	ValueJSON        []byte `json:"value_json,omitempty"`
	UnarchivedReason string `json:"unarchived_reason,omitempty"`
}

// --- Top-level slots Snapshot & Restore API (for #91 Cold Archive) ---

// InspectBindings inspects all top-level user bindings in the runtime's slots table
// strictly read-only without executing JS getters or Proxy traps, enforcing per-binding
// and total JSON snapshot byte caps.
func (r *Runtime) InspectBindings(opts SnapshotOptions) ([]BindingSnapshot, error) {
	if r.closed.Load() || r.loop.IsClosing() {
		return nil, ErrRuntimeClosed
	}
	if r.loop.OnLoopGoroutine() {
		return nil, ErrLoopReentrant
	}
	norm := opts.normalize()

	type snapRes struct {
		items []BindingSnapshot
		err   error
	}
	done := make(chan snapRes, 1)
	ok := r.loop.RunOnLoop(func(vm *goja.Runtime) {
		defer func() {
			if rec := recover(); rec != nil {
				if r.closed.Load() || r.loop.IsClosing() {
					done <- snapRes{err: ErrRuntimeClosed}
					return
				}
				done <- snapRes{err: fmt.Errorf("inspect bindings failed: %v", rec)}
			}
		}()
		if r.closed.Load() || r.loop.IsClosing() {
			done <- snapRes{err: ErrRuntimeClosed}
			return
		}
		items, err := r.inspectBindingsOnLoop(vm, norm)
		if r.closed.Load() || r.loop.IsClosing() {
			done <- snapRes{err: ErrRuntimeClosed}
			return
		}
		done <- snapRes{items: items, err: err}
	})
	if !ok {
		return nil, ErrRuntimeClosed
	}
	select {
	case res := <-done:
		if r.closed.Load() || r.loop.IsClosing() {
			return nil, ErrRuntimeClosed
		}
		return res.items, res.err
	case <-r.baseCtx.Done():
		return nil, ErrRuntimeClosed
	case <-r.loop.doneCh:
		return nil, ErrRuntimeClosed
	}
}

func (r *Runtime) inspectBindingsOnLoop(vm *goja.Runtime, opts SnapshotOptions) ([]BindingSnapshot, error) {
	slots, err := r.listSlotsOnLoop(vm)
	if err != nil {
		return nil, fmt.Errorf("enumerate window slots: %w", err)
	}
	if len(slots) == 0 {
		return nil, nil
	}
	out := make([]BindingSnapshot, 0, len(slots))
	totalUsed := 0
	for _, s := range slots {
		if r.closed.Load() || r.loop.IsClosing() {
			return nil, ErrRuntimeClosed
		}
		snap := r.snapshotSlotOnLoop(vm, s, opts, &totalUsed)
		out = append(out, snap)
	}
	return out, nil
}

func (r *Runtime) snapshotSlotOnLoop(vm *goja.Runtime, s slotEntry, opts SnapshotOptions, totalUsed *int) BindingSnapshot {
	base := BindingSnapshot{
		Name:        s.name,
		IsConst:     s.isConst,
		TypeSummary: r.safeTypeSummary(vm, s.value),
	}

	if !isValidJSIdentifier(s.name) {
		base.UnarchivedReason = "reserved_identifier"
		return base
	}

	remaining := opts.MaxTotalBytes - *totalUsed
	varBudget := opts.MaxVarBytes
	// Align snapshot restorability bounds with RestoreBinding's InputLimits so every
	// Restorable: true snapshot is guaranteed to pass RestoreBinding validation.
	if r.inputLimits.MaxBytes > 0 && r.inputLimits.MaxBytes < varBudget {
		varBudget = r.inputLimits.MaxBytes
	}
	maxDepth := maxResultJSONDepth
	if r.inputLimits.MaxDepth > 0 && r.inputLimits.MaxDepth < maxDepth {
		maxDepth = r.inputLimits.MaxDepth
	}
	if remaining <= 0 {
		base.UnarchivedReason = "total_size_exceeded"
		return base
	}

	st := &snapshotConvertState{
		rt:       r,
		vm:       vm,
		maxBytes: min(varBudget, remaining),
		varCap:   varBudget,
		totalCap: remaining,
		maxDepth: maxDepth,
		visiting: make(map[*goja.Object]struct{}),
	}
	goVal, reason := st.convert(s.value, 0)
	if reason != "" {
		base.UnarchivedReason = reason
		return base
	}
	encoded, err := json.Marshal(goVal)
	if err != nil {
		base.UnarchivedReason = "json_marshal_error"
		return base
	}
	if len(encoded) > varBudget {
		base.SizeBytes = len(encoded)
		base.UnarchivedReason = "var_size_exceeded"
		return base
	}
	if *totalUsed+len(encoded) > opts.MaxTotalBytes {
		base.SizeBytes = len(encoded)
		base.UnarchivedReason = "total_size_exceeded"
		return base
	}
	*totalUsed += len(encoded)
	base.SizeBytes = len(encoded)
	base.Restorable = true
	base.ValueJSON = encoded
	return base
}

type snapshotConvertState struct {
	rt        *Runtime
	vm        *goja.Runtime
	maxBytes  int
	varCap    int
	totalCap  int
	maxDepth  int
	usedBytes int
	visiting  map[*goja.Object]struct{}
}

func (s *snapshotConvertState) addBytes(n int) string {
	if n < 0 || s.usedBytes > s.maxBytes-n {
		if s.usedBytes+n > s.varCap {
			return "var_size_exceeded"
		}
		return "total_size_exceeded"
	}
	s.usedBytes += n
	return ""
}

func (s *snapshotConvertState) convert(v goja.Value, depth int) (any, string) {
	if v == nil || goja.IsUndefined(v) {
		return nil, "undefined"
	}
	if goja.IsNull(v) {
		if r := s.addBytes(4); r != "" {
			return nil, r
		}
		return nil, ""
	}
	if goja.IsBigInt(v) {
		return nil, "bigint"
	}
	if _, ok := v.(*goja.Symbol); ok {
		return nil, "symbol"
	}
	if obj, ok := v.(*goja.Object); ok {
		return s.convertObject(obj, depth)
	}
	if js, ok := v.(goja.String); ok {
		// Check the per-binding cap first: the exact size determines which cap wins.
		str, fits := fitJSString(js, s.rt.importedStringType(s.vm), s.varCap-s.usedBytes-2)
		if !fits {
			return nil, "var_size_exceeded"
		}
		if reason := s.addBytes(len(str) + 2); reason != "" {
			return nil, reason
		}
		if hasLoneSurrogate(js, str) {
			return nil, "lone_surrogate"
		}
		return str, ""
	}
	if goja.IsNumber(v) {
		if goja.IsNaN(v) || goja.IsInfinity(v) {
			return nil, "non_finite_number"
		}
		switch num := v.Export().(type) {
		case int64:
			if r := s.addBytes(len(strconv.FormatInt(num, 10))); r != "" {
				return nil, r
			}
			return num, ""
		case float64:
			if math.IsNaN(num) || math.IsInf(num, 0) {
				return nil, "non_finite_number"
			}
			encodedNum, err := json.Marshal(num)
			if err != nil {
				return nil, "non_finite_number"
			}
			if r := s.addBytes(len(encodedNum)); r != "" {
				return nil, r
			}
			return num, ""
		default:
			return nil, "non_finite_number"
		}
	}
	if bv, ok := v.Export().(bool); ok {
		cost := 5
		if bv {
			cost = 4
		}
		if r := s.addBytes(cost); r != "" {
			return nil, r
		}
		return bv, ""
	}
	return nil, "unsupported_type"
}

const maxInspectOwnKeys = 65536

func (s *snapshotConvertState) convertObject(obj *goja.Object, depth int) (any, string) {
	if isJSProxy(obj) {
		return nil, "proxy"
	}
	if _, isFn := goja.AssertFunction(obj); isFn {
		if doc, ok := s.rt.lookupHostDoc(obj); ok && !doc.Builtin {
			return nil, "host_handle"
		}
		return nil, "function"
	}
	if et := obj.ExportType(); et != nil && et.String() == "*goja.Promise" {
		return nil, "promise"
	}
	// Match validateJSONPayload's 1-based container depth (e.g. {} has depth 1).
	if depth+1 > s.maxDepth {
		return nil, "max_depth_exceeded"
	}

	switch obj.ClassName() {
	case "Array":
		if _, seen := s.visiting[obj]; seen {
			return nil, "circular_reference"
		}
		rawLen, ok := s.rt.safeArrayLength(s.vm, obj)
		if !ok {
			return nil, "non_json_object"
		}
		if rawLen > int64(s.maxBytes) {
			if rawLen > int64(s.varCap) {
				return nil, "var_size_exceeded"
			}
			return nil, "total_size_exceeded"
		}
		if r := s.addBytes(2); r != "" {
			return nil, r
		}

		s.visiting[obj] = struct{}{}
		defer delete(s.visiting, obj)

		n := int(rawLen)
		arr := make([]any, 0, min(n, 64))
		for i := range n {
			if i > 0 {
				if r := s.addBytes(1); r != "" {
					return nil, r
				}
			}
			info := s.rt.safeOwnPropDesc(s.vm, obj, strconv.Itoa(i))
			if info.readErr != nil {
				return nil, "inspect_error"
			}
			if !info.exists {
				if r := s.addBytes(4); r != "" {
					return nil, r
				}
				arr = append(arr, nil)
				continue
			}
			if info.isAccessor {
				return nil, "accessor_property"
			}
			elem, reason := s.convert(info.value, depth+1)
			if reason != "" {
				return nil, reason
			}
			arr = append(arr, elem)
		}
		return arr, ""

	case "Object":
		if !isPlainResultObject(obj, s.rt.objectProto) {
			return nil, "non_json_object"
		}
		if _, seen := s.visiting[obj]; seen {
			return nil, "circular_reference"
		}
		if r := s.addBytes(2); r != "" {
			return nil, r
		}

		s.visiting[obj] = struct{}{}
		defer delete(s.visiting, obj)

		// Bound own-key materialization by a hard inspection cap so objects with many
		// non-enumerable keys still inspect accurately while huge adversarial objects
		// cannot stall the EventLoop or cause unbounded allocations.
		names, total, ok := s.rt.readOwnPropKeys(s.vm, obj, maxInspectOwnKeys, false)
		if !ok {
			return nil, "inspect_error"
		}
		if total > len(names) {
			return nil, "too_many_keys"
		}

		out := make(map[string]any, min(len(names), 64))
		written := 0
		for _, key := range names {
			k := key.name
			info := s.rt.safeOwnPropDescKey(obj, key.raw)
			if info.enumerable && hasLoneSurrogate(key.raw, k) {
				return nil, "lone_surrogate"
			}
			// A known non-enumerable property is outside the snapshot even
			// when inspecting its value would be unsafe.
			if info.exists && !info.enumerable {
				continue
			}
			if info.readErr != nil {
				return nil, "inspect_error"
			}
			if !info.exists {
				continue
			}
			if info.isAccessor {
				return nil, "accessor_property"
			}
			sep := 1
			if written > 0 {
				sep++
			}
			if r := s.addBytes(len(k) + 2 + sep); r != "" {
				return nil, r
			}
			val, reason := s.convert(info.value, depth+1)
			if reason != "" {
				return nil, reason
			}
			out[k] = val
			written++
		}
		return out, ""

	default:
		return nil, "non_json_object"
	}
}

// RestoreBinding restores a JSON-serialized top-level binding directly into the
// runtime's slots table, respecting isConst.
func (r *Runtime) RestoreBinding(name string, rawJSON []byte, isConst bool) error {
	return r.RestoreBindingWithGuard(context.Background(), name, rawJSON, isConst, nil)
}

// RestoreBindingWithGuard restores a JSON-serialized top-level binding into the
// runtime's slots table, honoring ctx cancellation while waiting on the EventLoop
// and optionally invoking preWriteCheck immediately before mutating slots.
func (r *Runtime) RestoreBindingWithGuard(ctx context.Context, name string, rawJSON []byte, isConst bool, preWriteCheck func() error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if r.closed.Load() || r.loop.IsClosing() {
		return ErrRuntimeClosed
	}
	if r.loop.OnLoopGoroutine() {
		return ErrLoopReentrant
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !isValidJSIdentifier(name) {
		return &InputError{
			Category: ErrInvalidInput,
			Message:  fmt.Sprintf("invalid binding name %q", name),
		}
	}
	if err := validateJSONPayload(name, rawJSON, r.inputLimits); err != nil {
		return err
	}

	rawCopy := string(rawJSON)
	done := make(chan error, 1)
	ok := r.loop.RunOnLoop(func(vm *goja.Runtime) {
		defer func() {
			if rec := recover(); rec != nil {
				if r.closed.Load() || r.loop.IsClosing() {
					done <- ErrRuntimeClosed
					return
				}
				done <- fmt.Errorf("restore binding %q failed: %v", name, rec)
			}
		}()
		if r.closed.Load() || r.loop.IsClosing() {
			done <- ErrRuntimeClosed
			return
		}
		if err := ctx.Err(); err != nil {
			done <- err
			return
		}
		if preWriteCheck != nil {
			if err := preWriteCheck(); err != nil {
				done <- err
				return
			}
		}
		if r.jsonParseFn == nil || r.restoreSlotFn == nil {
			done <- errors.New("runtime slot restore helpers unavailable")
			return
		}
		parsed, err := safeCallCallable(r.jsonParseFn, goja.Undefined(), vm.ToValue(rawCopy))
		if err != nil {
			if r.closed.Load() || r.loop.IsClosing() {
				done <- ErrRuntimeClosed
				return
			}
			done <- &InputError{
				Category: ErrInvalidInput,
				Cause:    err,
				Message:  fmt.Sprintf("binding %q JSON.parse failed: %v", name, err),
			}
			return
		}
		// Re-check ctx and preWriteCheck immediately before mutating slots in case
		// cancellation raced with JSON.parse.
		if err := ctx.Err(); err != nil {
			done <- err
			return
		}
		if preWriteCheck != nil {
			if err := preWriteCheck(); err != nil {
				done <- err
				return
			}
		}
		if _, err := safeCallCallable(r.restoreSlotFn, goja.Undefined(), vm.ToValue(name), parsed, vm.ToValue(isConst)); err != nil {
			if r.closed.Load() || r.loop.IsClosing() {
				done <- ErrRuntimeClosed
				return
			}
			done <- &InputError{
				Category: ErrInvalidInput,
				Cause:    err,
				Message:  fmt.Sprintf("binding %q restore failed: %v", name, err),
			}
			return
		}
		done <- nil
	})
	if !ok {
		return ErrRuntimeClosed
	}
	select {
	case err := <-done:
		if r.closed.Load() || r.loop.IsClosing() {
			return ErrRuntimeClosed
		}
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-r.baseCtx.Done():
		return ErrRuntimeClosed
	case <-r.loop.doneCh:
		return ErrRuntimeClosed
	}
}

// validateJSONPayload validates rawJSON syntax, nesting depth, byte size, and finite
// IEEE-754 numbers (matching JS Number / InspectBindings round-trip semantics without
// float64 pre-rounding issues).
func validateJSONPayload(name string, rawJSON []byte, limits InputLimits) error {
	if len(rawJSON) == 0 {
		return &InputError{
			Category: ErrInvalidInput,
			Message:  fmt.Sprintf("binding %q has empty JSON payload", name),
		}
	}
	if limits.MaxBytes > 0 && len(rawJSON) > limits.MaxBytes {
		return &InputError{
			Category: ErrInvalidInput,
			Cause:    ErrInputSizeExceeded,
			Message:  fmt.Sprintf("binding %q JSON payload size %d exceeds limit %d", name, len(rawJSON), limits.MaxBytes),
		}
	}
	if !json.Valid(rawJSON) {
		return &InputError{
			Category: ErrInvalidInput,
			Message:  fmt.Sprintf("binding %q has invalid JSON payload", name),
		}
	}

	dec := json.NewDecoder(bytes.NewReader(rawJSON))
	dec.UseNumber()
	depth := 0
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return &InputError{
				Category: ErrInvalidInput,
				Cause:    err,
				Message:  fmt.Sprintf("binding %q JSON decode failed: %v", name, err),
			}
		}
		switch t := tok.(type) {
		case json.Delim:
			if t == '{' || t == '[' {
				depth++
				if limits.MaxDepth > 0 && depth > limits.MaxDepth {
					return &InputError{
						Category: ErrInvalidInput,
						Cause:    ErrInputDepthExceeded,
						Message:  fmt.Sprintf("binding %q JSON nesting depth exceeds limit %d", name, limits.MaxDepth),
					}
				}
			} else if t == '}' || t == ']' {
				depth--
			}
		case json.Number:
			f, err := strconv.ParseFloat(t.String(), 64)
			if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
				return &InputError{
					Category: ErrInvalidInput,
					Message:  fmt.Sprintf("binding %q contains non-finite JSON number %q", name, t.String()),
				}
			}
		}
	}
	return nil
}

func isReservedHistoryVarName(name string) bool {
	if name == "_error" {
		return true
	}
	if len(name) < 2 || name[0] != '_' {
		return false
	}
	for i := 1; i < len(name); i++ {
		if name[i] < '0' || name[i] > '9' {
			return false
		}
	}
	return true
}

// isValidJSIdentifier validates name inside an async function body (matching the
// turn wrapper's execution context) so every legal user top-level binding name
// round-trips while rejecting reserved words, wrapper parameter/local names,
// system history names (_error, _<digits>), and "__proto__".
func isValidJSIdentifier(name string) bool {
	if name == "" || name == "__proto__" || strings.ContainsAny(name, " \t\r\n;=") {
		return false
	}
	switch name {
	case "inputs", "arguments", "__doro_def", "__doro_var", "__doro_no_result", "__doro_await":
		return false
	}
	if isReservedHistoryVarName(name) {
		return false
	}
	prg, err := parser.ParseFile(nil, "", "async function _doro_id(){ let "+name+"=0; }", 0, parser.WithDisableSourceMaps)
	if err != nil || prg == nil || len(prg.Body) != 1 {
		return false
	}
	fnDecl, ok := prg.Body[0].(*ast.FunctionDeclaration)
	if !ok || fnDecl.Function == nil || fnDecl.Function.Body == nil || len(fnDecl.Function.Body.List) != 1 {
		return false
	}
	decl, ok := fnDecl.Function.Body.List[0].(*ast.LexicalDeclaration)
	if !ok || len(decl.List) != 1 {
		return false
	}
	ident, ok := decl.List[0].Target.(*ast.Identifier)
	if !ok {
		return false
	}
	return ident.Name.String() == name
}
