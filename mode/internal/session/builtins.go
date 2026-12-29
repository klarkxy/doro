package session

import (
	"context"
	"errors"
	"fmt"

	"github.com/klarkxy/doro/mode/internal/engine"
)

// Default snapshot bounds for Session.InspectBindings (aligned with #91 cold archive).
const (
	DefaultMaxVarSnapshotBytes   = engine.DefaultMaxVarSnapshotBytes
	DefaultMaxTotalSnapshotBytes = engine.DefaultMaxTotalSnapshotBytes
)

// Host-facing introspection, misuse hint, and slot snapshot types (zero engine-type exposure).
type (
	UnavailableCapability = engine.UnavailableCapability
	MisuseHint            = engine.MisuseHint
	SnapshotOptions       = engine.SnapshotOptions
	BindingSnapshot       = engine.BindingSnapshot
	LiveSnapshot          = engine.LiveSnapshot
)

// InspectBindings performs a strictly read-only, bounded inspection of top-level user
// bindings stored in this Session's VM slots table without executing JS getters or Proxy traps.
// Intended for cold archiving (#91) and window state diagnostics.
//
// InspectBindings is atomically mutually exclusive with Submit/BorrowFloor: calling it
// while a foreground turn or floor borrow is active (including from a synchronous HostFunc)
// returns ErrBusy rather than inspecting mid-turn state or deadlocking the event loop.
func (s *Session) InspectBindings(opts SnapshotOptions) ([]BindingSnapshot, error) {
	var items []BindingSnapshot
	err := s.inspect(func() (err error) {
		items, err = s.rt.InspectBindings(opts)
		return err
	})
	return items, err
}

// InspectLive captures detached, currently bound slots and reference metadata.
// A deadline cancels a queued read even if a timer is occupying the event loop.
// Like InspectBindings, this returns raw host data. Redact it before display.
func (s *Session) InspectLive(ctx context.Context, opts SnapshotOptions) (LiveSnapshot, error) {
	var out LiveSnapshot
	err := s.inspect(func() (err error) {
		out, err = s.rt.InspectLive(ctx, opts)
		return err
	})
	return out, err
}

func (s *Session) inspect(read func() error) error {
	if s.rt.OnLoopGoroutine() {
		return &Error{
			Status:  StatusBusy,
			Message: "cannot inspect bindings from the event loop goroutine",
		}
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrClosed
	}
	if len(s.floor) > 0 || s.maintActive {
		s.mu.Unlock()
		return &Error{
			Status:  StatusBusy,
			Message: "cannot inspect bindings while session is busy",
		}
	}
	s.maintActive = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.maintActive = false
		s.mu.Unlock()
	}()

	if err := read(); err != nil {
		if errors.Is(err, engine.ErrRuntimeClosed) || s.Closed() {
			return ErrClosed
		}
		if errors.Is(err, engine.ErrLoopReentrant) {
			return &Error{
				Status:  StatusBusy,
				Message: "cannot inspect bindings from the event loop goroutine",
			}
		}
		return err
	}
	return nil
}

// RestoreBinding restores a JSON-serialized top-level binding directly into this Session's
// VM slots table, honoring isConst (for #91 cold archive session.restore).
//
// RestoreBinding requires the Session to be idle (atomically mutually exclusive with
// Submit/BorrowFloor); calling it while a turn is active returns ErrBusy. When restoring
// from inside an active turn's asynchronous HostFunc (e.g. `await session.restore()`),
// use RestoreBindingWithContext with the HostFunc's call ctx.
func (s *Session) RestoreBinding(name string, rawJSON []byte, isConst bool) error {
	return s.RestoreBindingWithContext(context.Background(), name, rawJSON, isConst)
}

// RestoreBindingWithContext restores a JSON-serialized top-level binding into this Session's
// VM slots table, honoring isConst.
//
// Concurrency & floor ownership rules:
//   - When the session is idle, acquires exclusive maintenance access so concurrent Submit
//     calls see ErrBusy until restoration finishes.
//   - When a turn is active on the floor stack, permits restoration ONLY when ctx carries
//     the active top turn's floor token (automatically propagated to async HostFuncs such as
//     `session.restore()`), rejecting unrelated goroutines, background calls, and synchronous
//     HostFuncs with ErrBusy / ErrInvalidInput.
func (s *Session) RestoreBindingWithContext(ctx context.Context, name string, rawJSON []byte, isConst bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if engine.IsSyncHostCall(ctx) {
		return fmt.Errorf("%w: RestoreBinding cannot be called from a synchronous HostFunc on the event loop; use an async HostFunc", ErrInvalidInput)
	}
	if s.rt.OnLoopGoroutine() {
		return &Error{
			Status:  StatusBusy,
			Message: "cannot restore binding from the event loop goroutine",
		}
	}
	if engine.IsBackgroundHostCall(ctx) {
		return &Error{
			Status:  StatusBusy,
			Message: "background host call cannot restore session bindings",
		}
	}
	if err := ctx.Err(); err != nil {
		status := StatusInterrupted
		if errors.Is(err, context.DeadlineExceeded) {
			status = StatusTimeout
		}
		return &Error{
			Status:  status,
			Message: "cannot restore binding with canceled context: " + err.Error(),
			Cause:   err,
		}
	}

	callerTok, hasTok := floorTokenFromContext(ctx)
	var ownedTurn bool

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrClosed
	}
	if s.maintActive {
		s.mu.Unlock()
		return &Error{
			Status:  StatusBusy,
			Message: "cannot restore binding while another maintenance operation is active",
		}
	}
	if len(s.floor) > 0 {
		top := s.floor[len(s.floor)-1]
		ownedByTopTurn := hasTok &&
			callerTok.sessionID == s.id &&
			callerTok.frameID == top.id &&
			callerTok.turnID != 0 &&
			callerTok.turnID == top.activeTurnID &&
			top.activeTurn &&
			!top.finishing &&
			!top.closing
		if !ownedByTopTurn {
			s.mu.Unlock()
			return &Error{
				Status:  StatusBusy,
				Message: "cannot restore binding while session is busy with another turn",
			}
		}
		ownedTurn = true
	}
	s.maintActive = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.maintActive = false
		s.mu.Unlock()
	}()

	preWriteCheck := func() error {
		if err := ctx.Err(); err != nil {
			status := StatusInterrupted
			if errors.Is(err, context.DeadlineExceeded) {
				status = StatusTimeout
			}
			return &Error{
				Status:  status,
				Message: "cannot restore binding with canceled context: " + err.Error(),
				Cause:   err,
			}
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed {
			return ErrClosed
		}
		if ownedTurn {
			if len(s.floor) == 0 {
				return &Error{
					Status:  StatusBusy,
					Message: "cannot restore binding after owning turn completed",
				}
			}
			top := s.floor[len(s.floor)-1]
			if top.id != callerTok.frameID || !top.activeTurn || top.activeTurnID != callerTok.turnID || top.finishing || top.closing {
				return &Error{
					Status:  StatusBusy,
					Message: "cannot restore binding after owning turn completed",
				}
			}
		}
		return nil
	}

	if err := s.rt.RestoreBindingWithGuard(ctx, name, rawJSON, isConst, preWriteCheck); err != nil {
		if errors.Is(err, engine.ErrRuntimeClosed) || s.Closed() {
			return ErrClosed
		}
		if errors.Is(err, engine.ErrLoopReentrant) {
			return &Error{
				Status:  StatusBusy,
				Message: "cannot restore binding from the event loop goroutine",
			}
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return &Error{
				Status:  StatusTimeout,
				Message: "restore binding timed out: " + err.Error(),
				Cause:   err,
			}
		}
		if errors.Is(err, context.Canceled) {
			return &Error{
				Status:  StatusInterrupted,
				Message: "restore binding canceled: " + err.Error(),
				Cause:   err,
			}
		}
		return err
	}
	return nil
}
