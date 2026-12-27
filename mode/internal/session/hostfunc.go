package session

import (
	"github.com/klarkxy/doro/mode/internal/engine"
)

// Validation and capability boundary constants (zero goja exposure).
const (
	MaxSafeInteger       = engine.MaxSafeInteger
	MinSafeInteger       = engine.MinSafeInteger
	DefaultMaxInputDepth = engine.DefaultMaxInputDepth
	DefaultMaxInputBytes = engine.DefaultMaxInputBytes
	UnlimitedInputLimit  = engine.UnlimitedInputLimit
)

// Validation and capability sentinel errors (zero goja exposure).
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

// Host-facing input validation and host function types (zero goja exposure).
type (
	InputLimits     = engine.InputLimits
	HostFuncHandler = engine.HostFuncHandler
	HostFuncOptions = engine.HostFuncOptions
	HostFunc        = engine.HostFunc
	HostResult      = engine.HostResult
	SourceWarning   = engine.SourceWarning
)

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
