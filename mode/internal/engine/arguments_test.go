package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dop251/goja"
)

// Only the engine knows the concrete JS exception type. The public
// session test independently checks its exposed stack and host cause.
func TestSyncArgumentExceptionChain(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	cause := &InputError{Category: ErrInvalidArgument, Path: "arg[0]", Message: "bad input"}
	fn := NewSyncFunc("check", func(context.Context, []any) (any, error) { return nil, cause })
	_, err = r.Eval(t.Context(), `
		const original = Promise.prototype.then
		Promise.prototype.then = function() { Promise.prototype.then = original; inputs.fn() }
		1`, map[string]any{"fn": fn})
	var ex *goja.Exception
	if !errors.As(err, &ex) || !errors.Is(err, cause) || len(ex.Stack()) == 0 {
		t.Fatalf("missing synchronous exception, stack or cause: %v", err)
	}
}

func TestArgumentGetterOverflowAfterAwait(t *testing.T) {
	for _, syncCall := range []bool{true, false} {
		name := "async"
		if syncCall {
			name = "sync"
		}
		t.Run(name, func(t *testing.T) {
			r, err := NewRuntime(RuntimeOptions{MaxCallStackSize: 32})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			var calls atomic.Int32
			fn := NewHostFunc(HostFuncOptions{Name: "echo", Sync: syncCall}, func(_ context.Context, args []any) (any, error) {
				calls.Add(1)
				return args[0], nil
			})
			inputs := map[string]any{"echo": fn}
			const call = `await inputs.echo(null, {get secret() { return this.secret }})`
			// A lost rejection previously left the turn waiting until cancellation.
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			_, err = r.Eval(ctx, "await sleep(1); "+call, inputs)
			var ev *EvalError
			if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime ||
				!strings.Contains(ev.Message, "TypeError:") || !strings.Contains(ev.Message, "arg[1]") ||
				strings.Contains(ev.Message, "secret") {
				t.Fatalf("expected a bounded argument failure after await, got %v", err)
			}

			got := mustEval(t, r, `
				await sleep(1)
				let caught = false
				try { `+call+` } catch (e) { caught = e instanceof TypeError }
				caught && await inputs.echo(42)
			`, inputs)
			if got.Value != int64(42) || calls.Load() != 1 {
				t.Fatalf("after recovery: value=%v, handler calls=%d", got.Value, calls.Load())
			}
		})
	}
}

func TestRethrownGoErrorDoesNotReadValue(t *testing.T) {
	const rethrow = `
		try { inputs.fail() } catch (err) {
			globalThis.caught = err
			Object.defineProperty(err, "value", {get() {
				if (++reads === 4) throw Error("read during error recording")
			}})
			throw err
		}
	`
	for name, code := range map[string]string{
		"rejection": rethrow,
		"exception": `
			const original = Promise.prototype.then
			Promise.prototype.then = function() {
				Promise.prototype.then = original
				` + rethrow + `
			}
			1`,
	} {
		t.Run(name, func(t *testing.T) {
			r, err := NewRuntime(RuntimeOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			fn := NewSyncFunc("fail", func(context.Context, []any) (any, error) { return nil, ErrInvalidArgument })
			// A panic after the turn commits can strand Eval even after cancellation.
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := r.Eval(ctx, "let reads = 0; "+code, map[string]any{"fail": fn})
				done <- err
			}()
			select {
			case err = <-done:
			case <-time.After(4 * time.Second):
				t.Fatal("no outcome after cancellation")
			}
			var ev *EvalError
			if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime || !strings.Contains(ev.Message, "GoError:") {
				t.Fatalf("lost original exception: %v", err)
			}
			// Ordinary host-side error inspection must not re-enter the VM.
			if errors.Is(err, context.Canceled) {
				t.Fatal("unexpected cancellation")
			}
			if got := mustEval(t, r, `[_error === caught, reads].join("|")`, nil); got.Value != "true|0" {
				t.Fatalf("recorded original error | getter reads = %v", got.Value)
			}
		})
	}
}

func TestHostArgumentWithJSException(t *testing.T) {
	foreign := goja.New()
	if err := foreign.Set("bad", foreign.NewGoError(errors.New("foreign"))); err != nil {
		t.Fatal(err)
	}
	_, thrown := foreign.RunString(`
		var reads = 0
		Object.defineProperty(bad, "value", {get() { reads++; throw Error("unexpected read") }})
		throw bad
	`)
	ex, ok := thrown.(*goja.Exception)
	if !ok {
		t.Fatal("missing foreign exception")
	}
	wrapped := fmt.Errorf("%w: %w", ErrInvalidArgument, ex)
	if _, err := foreign.RunString(`bad.toString = () => { reads++; return "foreign" }`); err != nil {
		t.Fatal(err)
	}
	for name, failure := range map[string]error{
		"wrapped": wrapped,
		"joined":  errors.Join(ex, ErrInvalidArgument),
	} {
		t.Run(name, func(t *testing.T) {
			r, err := NewRuntime(RuntimeOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			fn := NewFunc("op", func(context.Context, []any) (any, error) { return nil, failure })
			inputs := map[string]any{"fn": fn}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			_, err = r.Eval(ctx, "await inputs.fn()", inputs)
			var ev *EvalError
			if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime || !strings.Contains(ev.Message, "GoError: host function") ||
				!strings.Contains(ev.Message, "help()") {
				t.Fatalf("expected settled argument rejection, got %v", err)
			}
			var nested *goja.Exception
			if !errors.Is(err, failure) || !errors.Is(err, ErrInvalidArgument) || !errors.As(err, &nested) || nested != ex || errors.Is(err, context.Canceled) {
				t.Fatal("lost host category or nested exception")
			}
			if got := mustEval(t, r, `try { await inputs.fn() } catch (e) { return String(e) === String(_error) }`, inputs); got.Value != true {
				t.Fatalf("unable to catch the next rejection: %v", got.Value)
			}
			validator := NewHostFunc(HostFuncOptions{
				Name: "validate", Sync: true, ValidateArgs: func([]any) error { return failure },
			}, func(context.Context, []any) (any, error) { return nil, nil })
			if got := mustEval(t, r, `try { inputs.fn() } catch (e) { return e instanceof TypeError && String(e).includes("help()") }`,
				map[string]any{"fn": validator}); got.Value != true {
				t.Fatalf("validator did not issue a TypeError: %v", got.Value)
			}
			if n := foreign.Get("reads").ToInteger(); n != 0 {
				t.Fatalf("host error inspection executed JS %d times", n)
			}
		})
	}
}

func TestJoinedDiagnosticsWithRepeatedPath(t *testing.T) {
	first := &InputError{Category: ErrInvalidArgument, Path: "arg[0].private", Message: "expected text"}
	second := &InputError{Category: ErrInvalidArgument, Path: first.Path, Message: "expected lowercase"}
	if got := argumentMessage(errors.Join(first, second)); got != "arg[0]: expected text\narg[0]: expected lowercase" {
		t.Errorf("dropped safe details for a repeated path: %q", got)
	}
	// An exact copy elsewhere must not legitimize a partially hidden path.
	partial := &partlyRedactedInput{second}
	if got := argumentMessage(errors.Join(first, partial)); strings.Contains(got, "priv") {
		t.Errorf("leaked a partly redacted duplicate: %q", got)
	}
}

type partlyRedactedInput struct{ error }

func (e *partlyRedactedInput) Unwrap() error { return e.error }
func (e *partlyRedactedInput) Error() string {
	return strings.ReplaceAll(e.error.Error(), "private", "priv***")
}
