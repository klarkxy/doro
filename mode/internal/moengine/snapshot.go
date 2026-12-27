// Baseline MoeJS binding snapshot & restore for Wave 1 (#348).
// TODO(#351): complete full read-only snapshot type summaries, lone surrogate checks, and restore validation in #351.
package moengine

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"
	"github.com/MoeForge/moejs/syntax"
)

const (
	// DefaultMaxVarSnapshotBytes is the default per-binding JSON snapshot cap (1 MiB).
	DefaultMaxVarSnapshotBytes = 1 * 1024 * 1024

	// DefaultMaxTotalSnapshotBytes is the default total JSON snapshot cap across all bindings (8 MiB).
	DefaultMaxTotalSnapshotBytes = 8 * 1024 * 1024
)

// SnapshotOptions configures bounds for Runtime.InspectBindings / Session.InspectBindings.
type SnapshotOptions struct {
	MaxVarBytes   int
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
type BindingSnapshot struct {
	Name             string `json:"name"`
	IsConst          bool   `json:"is_const"`
	TypeSummary      string `json:"type_summary"`
	SizeBytes        int    `json:"size_bytes,omitempty"`
	Restorable       bool   `json:"restorable"`
	ValueJSON        []byte `json:"value_json,omitempty"`
	UnarchivedReason string `json:"unarchived_reason,omitempty"`
}

// InspectBindings inspects all top-level user bindings strictly read-only.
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
	ok := r.loop.RunOnLoop(func(vm *moejs.Runtime) {
		if r.closed.Load() || r.loop.IsClosing() {
			done <- snapRes{err: ErrRuntimeClosed}
			return
		}
		slots, err := r.listSlotsOnLoop(vm)
		if err != nil {
			done <- snapRes{err: fmt.Errorf("enumerate window slots: %w", err)}
			return
		}
		if len(slots) == 0 {
			done <- snapRes{}
			return
		}
		out := make([]BindingSnapshot, 0, len(slots))
		totalUsed := 0
		for _, s := range slots {
			snap := BindingSnapshot{
				Name:        s.name,
				IsConst:     s.isConst,
				TypeSummary: moejsengine.TypeOf(s.value).GoString(),
			}
			if !isValidJSIdentifier(s.name) {
				snap.UnarchivedReason = "reserved_identifier"
				out = append(out, snap)
				continue
			}
			remaining := norm.MaxTotalBytes - totalUsed
			varBudget := norm.MaxVarBytes
			if r.inputLimits.MaxBytes > 0 && r.inputLimits.MaxBytes < varBudget {
				varBudget = r.inputLimits.MaxBytes
			}
			if remaining <= 0 {
				snap.UnarchivedReason = "total_size_exceeded"
				out = append(out, snap)
				continue
			}
			st := jsonResultState{
				realm:    vm.Realm(),
				maxBytes: min(varBudget, remaining),
				visiting: make(map[*moejs.Object]struct{}),
			}
			goVal, ok := st.convert(s.value, 0)
			if !ok {
				snap.UnarchivedReason = "non_json_value"
				out = append(out, snap)
				continue
			}
			encoded, err := json.Marshal(goVal)
			if err != nil {
				snap.UnarchivedReason = "json_marshal_error"
				out = append(out, snap)
				continue
			}
			if len(encoded) > varBudget {
				snap.SizeBytes = len(encoded)
				snap.UnarchivedReason = "var_size_exceeded"
				out = append(out, snap)
				continue
			}
			if totalUsed+len(encoded) > norm.MaxTotalBytes {
				snap.SizeBytes = len(encoded)
				snap.UnarchivedReason = "total_size_exceeded"
				out = append(out, snap)
				continue
			}
			totalUsed += len(encoded)
			snap.SizeBytes = len(encoded)
			snap.Restorable = true
			snap.ValueJSON = encoded
			out = append(out, snap)
		}
		done <- snapRes{items: out}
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

// RestoreBinding restores a JSON-serialized top-level binding directly into slots.
func (r *Runtime) RestoreBinding(name string, rawJSON []byte, isConst bool) error {
	return r.RestoreBindingWithGuard(context.Background(), name, rawJSON, isConst, nil)
}

// RestoreBindingWithGuard restores a JSON-serialized top-level binding into slots.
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
	if !isValidJSIdentifier(name) {
		return fmt.Errorf("%w: invalid binding identifier %q", ErrInvalidInput, name)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var decoded any
	if err := json.Unmarshal(rawJSON, &decoded); err != nil {
		return fmt.Errorf("%w: invalid snapshot JSON for %q: %v", ErrInvalidInput, name, err)
	}
	pv, err := prepareGoValue(decoded, r.inputLimits, false, name)
	if err != nil {
		return err
	}

	done := make(chan error, 1)
	ok := r.loop.RunOnLoop(func(vm *moejs.Runtime) {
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
		if r.restoreSlotFn == nil {
			done <- fmt.Errorf("restore slot helper unavailable")
			return
		}
		val := r.materializeValue(vm, pv, nil, false, nil)
		_, err := callObj(vm.Realm(), r.restoreSlotFn, moejs.Undefined(), strVal(name), val, moejs.Bool(isConst))
		done <- err
	})
	if !ok {
		return ErrRuntimeClosed
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-r.baseCtx.Done():
		return ErrRuntimeClosed
	case <-r.loop.doneCh:
		return ErrRuntimeClosed
	}
}

func isValidJSIdentifier(name string) bool {
	if name == "" {
		return false
	}
	s, err := syntax.ParseScript("<ident>", "let "+name+";", syntax.Options{})
	if err != nil || len(s.Body) != 1 {
		return false
	}
	vd, ok := s.Body[0].(*syntax.VarDecl)
	if !ok || len(vd.Decls) != 1 {
		return false
	}
	id, ok := vd.Decls[0].Target.(*syntax.Ident)
	return ok && id.Name == name
}
