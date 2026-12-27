package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dop251/goja"
)

type nilHostError struct{ cause error }

func (*nilHostError) Error() string   { return "nil host error" }
func (e *nilHostError) Unwrap() error { return e.cause }
func (e *nilHostError) Is(error) bool { panic("called Is on typed nil") }
func (e *nilHostError) As(any) bool   { panic("called As on typed nil") }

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
	var matched *nilHostError
	var absent *goja.Exception
	if !errors.As(err, &matched) || matched != nil || errors.As(err, &absent) {
		t.Fatal("unexpected type matching for a typed nil branch")
	}
	got, err := r.Eval(ctx, "try { await inputs.fn() } catch (e) { return e instanceof GoError }", inputs)
	if err != nil || got.Value != true {
		t.Fatalf("next call did not reject normally: %v, %v", got.Value, err)
	}
}

type classifiedHostError struct {
	exception *goja.Exception
	detail    *InputError
}

func (e *classifiedHostError) Error() string        { return e.exception.Error() }
func (e *classifiedHostError) Unwrap() error        { return e.exception }
func (e *classifiedHostError) Is(target error) bool { return target == ErrInvalidArgument }
func (e *classifiedHostError) As(target any) bool {
	p, ok := target.(**InputError)
	if ok {
		*p = e.detail
	}
	return ok
}

func TestHostExceptionPreservesWrapperMatching(t *testing.T) {
	foreign := goja.New()
	_, thrown := foreign.RunString(`
		var reads = 0
		const bad = new GoError("foreign")
		bad.toString = () => { reads++; return "foreign" }
		Object.defineProperty(bad, "value", {get() { reads++ }})
		throw bad
	`)
	ex, ok := thrown.(*goja.Exception)
	if !ok {
		t.Fatal("expected a foreign exception")
	}
	failure := &classifiedHostError{exception: ex, detail: &InputError{Message: "custom detail"}}
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	fn := NewFunc("check", func(context.Context, []any) (any, error) { return nil, failure })
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, err = r.Eval(ctx, "await inputs.fn()", map[string]any{"fn": fn})
	var ev *EvalError
	var matched *classifiedHostError
	var detail *InputError
	var nested *goja.Exception
	if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime || !strings.Contains(ev.Message, "help()") ||
		!errors.Is(err, ErrInvalidArgument) || !errors.Is(err, failure) {
		t.Errorf("lost classification or identity: %v", err)
	}
	if !errors.As(err, &matched) || matched != failure || !errors.As(err, &detail) || detail != failure.detail {
		t.Error("lost the original wrapper type or its custom As result")
	}
	if !errors.As(err, &nested) || nested != ex || errors.Is(err, context.Canceled) || foreign.Get("reads").ToInteger() != 0 {
		t.Error("lost the nested exception or re-entered the foreign VM")
	}
}

func TestDetachedErrorMappingPreservesScriptStack(t *testing.T) {
	vm := goja.New()
	_, thrown := vm.RunScript("test.js", "throw new Error('script')")
	ex, ok := thrown.(*goja.Exception)
	if !ok {
		t.Fatal("expected a script error")
	}
	// Source mapping also runs independently of a bound event loop.
	r := new(Runtime)
	for _, ev := range []*EvalError{r.mapRuntimeError("test.js", ex), r.mapRejectedReason("test.js", ex.Value())} {
		if ev.Message != "Error: script" || len(ev.Stack) == 0 || ev.Stack[0].Filename != "test.js" {
			t.Fatalf("lost script error or stack: %+v", ev)
		}
	}
}
