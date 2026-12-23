package session

import (
	"errors"

	"github.com/klarkxy/doro/mode/internal/engine"
)

// Default snapshot bounds for Session.InspectBindings (aligned with #91 cold archive).
const (
	DefaultMaxVarSnapshotBytes   = engine.DefaultMaxVarSnapshotBytes
	DefaultMaxTotalSnapshotBytes = engine.DefaultMaxTotalSnapshotBytes
)

// Host-facing introspection, misuse hint, and slot snapshot types (zero goja exposure).
type (
	UnavailableCapability = engine.UnavailableCapability
	MisuseHint            = engine.MisuseHint
	SnapshotOptions       = engine.SnapshotOptions
	BindingSnapshot       = engine.BindingSnapshot
)

// InspectBindings performs a strictly read-only, bounded inspection of top-level user
// bindings stored in this Session's VM slots table without executing JS getters or Proxy traps.
// Intended for cold archiving (#91) and window state diagnostics.
func (s *Session) InspectBindings(opts SnapshotOptions) ([]BindingSnapshot, error) {
	if s.Closed() {
		return nil, ErrClosed
	}
	items, err := s.rt.InspectBindings(opts)
	if err != nil {
		if errors.Is(err, engine.ErrRuntimeClosed) {
			return nil, ErrClosed
		}
		return nil, err
	}
	return items, nil
}

// RestoreBinding restores a JSON-serialized top-level binding directly into this Session's
// VM slots table, honoring isConst (for #91 cold archive session.restore).
func (s *Session) RestoreBinding(name string, rawJSON []byte, isConst bool) error {
	if s.Closed() {
		return ErrClosed
	}
	if err := s.rt.RestoreBinding(name, rawJSON, isConst); err != nil {
		if errors.Is(err, engine.ErrRuntimeClosed) {
			return ErrClosed
		}
		return err
	}
	return nil
}
