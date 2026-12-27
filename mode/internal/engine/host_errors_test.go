package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

type nilHostError struct{ cause error }

func (*nilHostError) Error() string   { return "nil host error" }
func (e *nilHostError) Unwrap() error { return e.cause }

func TestAsyncArgumentWithTypedNilBranch(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	detail := &InputError{Category: ErrInvalidArgument, Path: "arg[0].private", Message: "expected text"}
	var empty *nilHostError
	failure := errors.Join(detail, empty)
	fn := NewFunc("check", func(context.Context, []any) (any, error) { return nil, failure })
	inputs := map[string]any{"fn": fn}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, err = r.Eval(ctx, "await inputs.fn()", inputs)
	var ev *EvalError
	if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime || !strings.Contains(ev.Message, "help()") ||
		strings.Contains(ev.Message, "private") {
		t.Fatalf("expected a settled argument rejection, got %v", err)
	}
	// Even a negative match must traverse the whole tree without calling
	// methods on the typed nil after the submission has returned.
	if !errors.Is(err, failure) || !errors.Is(err, detail) || !errors.Is(err, ErrInvalidArgument) ||
		!errors.Is(err, empty) || errors.Is(err, context.Canceled) {
		t.Fatal("lost or misclassified a joined host error")
	}
	got, err := r.Eval(ctx, "try { await inputs.fn() } catch (e) { return e instanceof GoError }", inputs)
	if err != nil || got.Value != true {
		t.Fatalf("next call did not reject normally: %v, %v", got.Value, err)
	}
}
