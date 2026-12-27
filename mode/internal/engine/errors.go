package engine

import (
	"fmt"
	"reflect"
	"slices"
	"weak"

	"github.com/dop251/goja"
)

// ErrorKind classifies an EvalError returned by the JS engine.
type ErrorKind string

const (
	ErrKindSyntax      ErrorKind = "SyntaxError"
	ErrKindRuntime     ErrorKind = "RuntimeError"
	ErrKindInterrupted ErrorKind = "InterruptedError"
)

const (
	// maxStackFrames is the maximum number of stack frames emitted verbatim
	// before collapsing middle frames into a single omission marker.
	maxStackFrames      = 32
	stackHeadFrameCount = 15
	stackTailFrameCount = 15
)

// StackFrame describes a single mapped JS stack frame.
type StackFrame struct {
	FuncName string
	Filename string
	Line     int // 1-based line in user source (0 if unknown)
	Column   int // 1-based column in user source (0 if unknown)
}

func omittedFramesMarker(omitted int) StackFrame {
	return StackFrame{
		FuncName: fmt.Sprintf("... (%d frames omitted)", omitted),
	}
}

// collapseStackFrames bounds deep stack traces (such as stack overflow from
// infinite recursion) by keeping the head stackHeadFrameCount frames, a single
// omission summary marker, and the tail stackTailFrameCount frames whenever
// len(frames) > maxStackFrames.
func collapseStackFrames(frames []StackFrame) []StackFrame {
	if len(frames) <= maxStackFrames {
		return frames
	}
	omitted := len(frames) - stackHeadFrameCount - stackTailFrameCount
	out := make([]StackFrame, 0, stackHeadFrameCount+1+stackTailFrameCount)
	out = append(out, frames[:stackHeadFrameCount]...)
	out = append(out, omittedFramesMarker(omitted))
	out = append(out, frames[len(frames)-stackTailFrameCount:]...)
	return out
}

// EvalError represents a syntax, runtime, or interrupt error with user-source position.
type EvalError struct {
	Kind      ErrorKind
	TurnSeq   int64 // globally monotonic turn sequence number (0 if error occurred before sequence allocation)
	Message   string
	Filename  string
	Line      int // 1-based line in user source (0 if unknown)
	Column    int // 1-based column in user source (0 if unknown)
	Stack     []StackFrame
	Started   bool // true when user JS execution had started before interruption
	Stuck     bool // true when an interrupt failed to stop the event loop within InterruptGrace
	Cause     error
	HintAdded bool // enrichRuntimeError appended a hint to Message
}

func (e *EvalError) Error() string {
	if e.Line > 0 {
		return fmt.Sprintf("%s: %s (%s:%d:%d)", e.Kind, e.Message, e.Filename, e.Line, e.Column)
	}
	return fmt.Sprintf("%s: %s", e.Kind, e.Message)
}

func (e *EvalError) Unwrap() error {
	return e.Cause
}

// Goja's Exception.Unwrap reads the mutable JS property "value". Keep the
// exception available to errors.As, but only unwrap the cause captured on
// the event loop. Later errors.Is/As calls must never re-enter the VM.
type exceptionCause struct {
	exception *goja.Exception
	message   string
	cause     error
}

func (e *exceptionCause) Error() string        { return e.message }
func (e *exceptionCause) Unwrap() error        { return e.cause }
func (e *exceptionCause) Is(target error) bool { return target == e.exception }
func (e *exceptionCause) As(target any) bool {
	p, ok := target.(**goja.Exception)
	if ok {
		*p = e.exception
	}
	return ok
}

// A host can forward a live exception from another VM or a typed nil
// pointer. Calling Error or Unwrap on either can execute JS or panic.
// Replace affected branches before formatting or matching host failures.
func safeHostError(err error) error {
	if snapshot := snapshotHostBranch(err); snapshot != nil {
		return snapshot
	}
	return err
}

func nilErrorPointer(err error) bool {
	v := reflect.ValueOf(err)
	return v.Kind() == reflect.Pointer && v.IsNil()
}

func snapshotHostBranch(err error) error {
	// Do not leave a nil receiver in the tree for a later errors.Is/As
	// traversal, even when an earlier sibling supplied the classification.
	if nilErrorPointer(err) {
		return &hostErrorBranch{original: err}
	}
	switch e := err.(type) {
	case *goja.Exception:
		return &exceptionCause{exception: e, message: "JavaScript exception"}
	case *exceptionCause, *hostErrorBranch:
		return nil // already captured on the originating loop
	case interface{ Unwrap() error }:
		if child := snapshotHostBranch(e.Unwrap()); child != nil {
			return &hostErrorBranch{original: err, children: []error{child}}
		}
	case interface{ Unwrap() []error }:
		children := e.Unwrap()
		var saved []error
		for i, child := range children {
			if snapshot := snapshotHostBranch(child); snapshot != nil {
				if saved == nil {
					saved = slices.Clone(children)
				}
				saved[i] = snapshot
			}
		}
		if saved != nil {
			return &hostErrorBranch{original: err, children: saved}
		}
	}
	return nil
}

// Don't format the original wrapper or reconstruct its text from private
// children. Preserve identity and the safe branches for Go error inspection.
type hostErrorBranch struct {
	original error
	children []error
}

func (e *hostErrorBranch) Error() string   { return "host error (details unavailable)" }
func (e *hostErrorBranch) Unwrap() []error { return e.children }

// Match the original node only. Calling errors.Is or errors.As on it
// would traverse the live JS branch instead of the captured children.
func (e *hostErrorBranch) Is(target error) bool {
	if reflect.ValueOf(e.original).Comparable() && e.original == target {
		return true
	}
	matcher, ok := e.original.(interface{ Is(error) bool })
	return ok && !nilErrorPointer(e.original) && matcher.Is(target)
}

func (e *hostErrorBranch) As(target any) bool {
	dst := reflect.ValueOf(target).Elem()
	if v := reflect.ValueOf(e.original); v.Type().AssignableTo(dst.Type()) {
		dst.Set(v)
		return true
	}
	matcher, ok := e.original.(interface{ As(any) bool })
	return ok && !nilErrorPointer(e.original) && matcher.As(target)
}

// GoError.value is visible to scripts. Bind it to its original exception
// without giving scripts an Unwrap method or keeping discarded exceptions
// and their user properties alive through a retained value.
type hostFailure struct {
	message string
	cause   error
	owner   weak.Pointer[goja.Object]
}

func (e *hostFailure) Error() string { return e.message }

func (r *Runtime) newGoError(vm *goja.Runtime, err error) *goja.Object {
	return r.newHostFailure(vm, err.Error(), err)
}

func (r *Runtime) newHostFailure(vm *goja.Runtime, message string, cause error) *goja.Object {
	failure := &hostFailure{message: message, cause: cause}
	// Define the cause on the fresh object. An inherited setter must
	// not intercept the rejection or acquire the private cause.
	obj, err := vm.New(r.goErrorCtor, vm.ToValue(message))
	if err != nil {
		panic(err)
	}
	if err := obj.DefineDataProperty("value", vm.ToValue(failure), goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE); err != nil {
		panic(err)
	}
	failure.owner = weak.Make(obj)
	return obj
}

// Exporting an ordinary JS object recursively evaluates its enumerable getters.
func exportedError(obj *goja.Object) error {
	if typ := obj.ExportType(); typ == nil || !typ.Implements(reflect.TypeFor[error]()) {
		return nil
	}
	value, _ := safeExport(obj)
	err, _ := value.(error)
	return err
}

func (r *Runtime) hostErrorCause(obj *goja.Object) error {
	// Prototypes are mutable and even a script-created GoError can copy
	// another error's value. Only the original pair carries a Go cause.
	if r.loop == nil || isJSProxy(obj) || obj.ClassName() != "Error" {
		return nil
	}
	desc := r.safeOwnPropDesc(r.loop.vm, obj, "value")
	value, ok := desc.value.(*goja.Object)
	if !ok {
		return nil
	}
	failure, ok := exportedError(value).(*hostFailure)
	if !ok || failure.owner.Value() != obj {
		return nil
	}
	return safeHostError(failure.cause)
}
