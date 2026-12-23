package engine

import "fmt"

// ErrorKind classifies an EvalError returned by the JS engine.
type ErrorKind string

const (
	ErrKindSyntax      ErrorKind = "SyntaxError"
	ErrKindRuntime     ErrorKind = "RuntimeError"
	ErrKindInterrupted ErrorKind = "InterruptedError"
)

// StackFrame describes a single mapped JS stack frame.
type StackFrame struct {
	FuncName string
	Filename string
	Line     int // 1-based line in user source (0 if unknown)
	Column   int // 1-based column in user source (0 if unknown)
}

// EvalError represents a syntax, runtime, or interrupt error with user-source position.
type EvalError struct {
	Kind     ErrorKind
	TurnSeq  int64 // globally monotonic turn sequence number (0 if error occurred before sequence allocation)
	Message  string
	Filename string
	Line     int // 1-based line in user source (0 if unknown)
	Column   int // 1-based column in user source (0 if unknown)
	Stack    []StackFrame
	Started  bool // true when user JS execution had started before interruption
	Stuck    bool // true when an interrupt failed to stop the event loop within InterruptGrace
	Cause    error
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
