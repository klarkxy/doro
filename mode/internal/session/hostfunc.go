package session

import (
	"context"
	"fmt"
	"strings"

	"github.com/klarkxy/doro/mode/internal/engine"
)

// Validation and capability boundary constants (zero engine-type exposure).
const (
	MaxSafeInteger       = engine.MaxSafeInteger
	MinSafeInteger       = engine.MinSafeInteger
	DefaultMaxInputDepth = engine.DefaultMaxInputDepth
	DefaultMaxInputBytes = engine.DefaultMaxInputBytes
	UnlimitedInputLimit  = engine.UnlimitedInputLimit
)

// Validation and capability sentinel errors (zero engine-type exposure).
var (
	// ErrInvalidInput indicates host-provided inputs or native module exports failed validation.
	ErrInvalidInput = engine.ErrInvalidInput

	// ErrInvalidArgument indicates JS arguments passed to a host function failed validation.
	ErrInvalidArgument = engine.ErrInvalidArgument

	// ErrUnsafeInteger indicates an integer exceeds JavaScript's safe integer range [-(2^53-1), 2^53-1].
	ErrUnsafeInteger = engine.ErrUnsafeInteger

	// ErrInputDepthExceeded indicates nesting depth exceeded InputLimits.MaxDepth.
	ErrInputDepthExceeded = engine.ErrInputDepthExceeded

	// ErrInputSizeExceeded indicates estimated payload size exceeded InputLimits.MaxBytes.
	ErrInputSizeExceeded = engine.ErrInputSizeExceeded

	// ErrUnsupportedType indicates a Go or JS value type is not permitted across the host boundary.
	ErrUnsupportedType = engine.ErrUnsupportedType

	// ErrCapabilityNotFound indicates a script requested an unregistered module or host capability.
	ErrCapabilityNotFound = engine.ErrCapabilityNotFound
)

// Host-facing input validation and host function types (zero engine-type exposure).
type (
	InputLimits     = engine.InputLimits
	HostFuncHandler = engine.HostFuncHandler
	HostFuncOptions = engine.HostFuncOptions
	HostFunc        = engine.HostFunc
	HostResult      = engine.HostResult
	SourceWarning   = engine.SourceWarning
)

// AppendSourceNotice combines per-call receipts with a frontend's existing
// lifecycle notice. A partial page does not prove the final aggregate is
// incomplete: the script might have read subsequent pages in the same turn.
func (r Result) AppendSourceNotice(notice string) string {
	if len(r.SourceWarnings) == 0 {
		return notice
	}
	var out strings.Builder
	if notice != "" {
		out.WriteString(notice)
		out.WriteByte(' ')
	}
	for i, w := range r.SourceWarnings {
		if i > 0 {
			out.WriteByte(' ')
		}
		if w.Truncated {
			fmt.Fprintf(&out, "Upstream %s returned partial data (%s).", w.Source, w.Reason)
		} else {
			fmt.Fprintf(&out, "Upstream %s coverage is uncertain (%s).", w.Source, w.Reason)
		}
		if w.Hint != "" {
			out.WriteByte(' ')
			out.WriteString(w.Hint)
		}
		if w.NextOffset > 0 {
			// Built-in hints already spell out the offset. Custom hosts may only set NextOffset.
			offset := fmt.Sprintf("offset: %d", w.NextOffset)
			_, tail, found := strings.Cut(w.Hint, offset)
			if !found || (len(tail) > 0 && tail[0] >= '0' && tail[0] <= '9') {
				fmt.Fprintf(&out, " Next %s.", offset)
			}
		}
	}
	if r.SourceWarningsDropped > 0 {
		fmt.Fprintf(&out, " Source warnings for %d additional calls omitted.", r.SourceWarningsDropped)
	}
	return out.String()
}

// NewHostFunc constructs a controlled HostFunc using the given options and handler.
// Unless opts.Sync is explicitly true, the function runs asynchronously and returns a Promise.
func NewHostFunc(opts HostFuncOptions, handler HostFuncHandler) *HostFunc {
	return engine.NewHostFunc(opts, handler)
}

// NewFunc constructs a default asynchronous HostFunc (returns a Promise and executes in a goroutine).
func NewFunc(name string, handler HostFuncHandler) *HostFunc {
	return engine.NewFunc(name, handler)
}

// NewSyncFunc constructs an explicitly synchronous HostFunc.
//
// WARNING: Synchronous host functions run on the JS event loop and cannot be
// preempted by turn timeouts or cancellation; the host must bound duration itself.
func NewSyncFunc(name string, handler HostFuncHandler) *HostFunc {
	return engine.NewSyncFunc(name, handler)
}

// RequestExit signals a clean turn exit with status code from a synchronous
// HostFunc (Sync: true), reusing the exact same immediate-stop and OnExit
// lifecycle as the window builtin exit(code).
func RequestExit(ctx context.Context, code int) error {
	return engine.RequestExit(ctx, code)
}
