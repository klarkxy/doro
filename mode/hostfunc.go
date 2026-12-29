package mode

import (
	"context"

	"github.com/klarkxy/doro/mode/internal/session"
)

// Validation and safe-integer boundary constants (zero engine-type exposure).
const (
	MaxSafeInteger       = session.MaxSafeInteger
	MinSafeInteger       = session.MinSafeInteger
	DefaultMaxInputDepth = session.DefaultMaxInputDepth
	DefaultMaxInputBytes = session.DefaultMaxInputBytes
	UnlimitedInputLimit  = session.UnlimitedInputLimit
)

// Validation and capability sentinel errors (zero engine-type exposure).
var (
	ErrInvalidInput       = session.ErrInvalidInput
	ErrInvalidArgument    = session.ErrInvalidArgument
	ErrUnsafeInteger      = session.ErrUnsafeInteger
	ErrInputDepthExceeded = session.ErrInputDepthExceeded
	ErrInputSizeExceeded  = session.ErrInputSizeExceeded
	ErrUnsupportedType    = session.ErrUnsupportedType
	ErrCapabilityNotFound = session.ErrCapabilityNotFound
)

// Host function and input validation types (zero engine-type exposure).
type (
	InputLimits     = session.InputLimits
	HostFuncHandler = session.HostFuncHandler
	HostFuncOptions = session.HostFuncOptions
	HostFunc        = session.HostFunc
	HostResult      = session.HostResult
	SourceWarning   = session.SourceWarning

	BackgroundSourceWarning = session.BackgroundSourceWarning
)

// NewHostFunc constructs a controlled host function that can be passed via
// Request.Inputs or registered as an export on a host native module.
// Unless opts.Sync is explicitly true, the function executes asynchronously
// in a goroutine and returns a JS Promise.
func NewHostFunc(opts HostFuncOptions, handler HostFuncHandler) *HostFunc {
	return session.NewHostFunc(opts, handler)
}

// NewFunc constructs a default asynchronous host function returning a JS Promise.
func NewFunc(name string, handler HostFuncHandler) *HostFunc {
	return session.NewFunc(name, handler)
}

// NewSyncFunc constructs an explicitly synchronous host function.
//
// WARNING: Synchronous host functions run on the JS event loop and cannot be
// preempted by execution timeouts or cancellation; the host must bound duration itself.
func NewSyncFunc(name string, handler HostFuncHandler) *HostFunc {
	return session.NewSyncFunc(name, handler)
}

// RequestExit signals a clean turn exit with status code from a synchronous
// HostFunc (Sync: true), reusing the exact same immediate-stop and OnExit
// lifecycle as the window builtin exit(code).
func RequestExit(ctx context.Context, code int) error {
	return session.RequestExit(ctx, code)
}
