package moengine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/MoeForge/moejs"
)

func runForeignScript(t *testing.T, rt *moejs.Runtime, src string) (moejs.Value, error) {
	t.Helper()
	sc, err := moejs.CompileScript("foreign.js", src)
	if err != nil {
		t.Fatalf("CompileScript: %v", err)
	}
	return rt.RunScript(sc)
}

// Only the engine knows the concrete JS exception type.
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
	var ex *moejs.Exception
	var ev *EvalError
	if !errors.As(err, &ex) || !errors.As(err, &ev) || !errors.Is(err, cause) || len(ev.Stack) == 0 {
		t.Fatalf("missing synchronous exception, stack or cause: err=%v ev=%+v", err, ev)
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
	foreign := moejs.NewRuntime(moejs.Options{MutableIntrinsics: true})
	installGoError(foreign.Realm())
	_, thrown := runForeignScript(t, foreign, `
		var reads = 0
		var bad = new GoError("foreign")
		Object.defineProperty(bad, "value", {get() { reads++; throw Error("unexpected read") }})
		throw bad
	`)
	ex, ok := thrown.(*moejs.Exception)
	if !ok {
		t.Fatalf("missing foreign exception: %v", thrown)
	}
	wrapped := fmt.Errorf("%w: %w", ErrInvalidArgument, ex)
	if _, err := runForeignScript(t, foreign, `bad.toString = () => { reads++; return "foreign" }`); err != nil {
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
			var nested *moejs.Exception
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
			readsVal := getGlobal(foreign.Realm(), "reads")
			if n, ok := valueToInt64(readsVal); !ok || n != 0 {
				t.Fatalf("host error inspection executed JS %v times", readsVal)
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

func TestArgumentDiagnosticRedactionAndBudget(t *testing.T) {
	secret := "private\"\\\n%s" + strings.Repeat("界", 180)
	redact := func(s string) string { return strings.ReplaceAll(s, secret, "***") }
	cause := errors.New("bad %s " + secret + strings.Repeat("读", 250))
	handlerErr := fmt.Errorf("%w: %w", ErrInvalidArgument, cause)

	for _, tc := range []struct {
		name     string
		sync     bool
		validate bool
	}{
		{"validator", true, true},
		{"async validator", false, true},
		{"handler", true, false},
		{"async handler", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := HostFuncOptions{Name: "op-" + secret + strings.Repeat("名", 150), Sync: tc.sync}
			if tc.validate {
				opts.ValidateArgs = func([]any) error { return cause }
			}
			fn := NewHostFunc(opts, func(context.Context, []any) (any, error) {
				return nil, handlerErr
			})
			r, err := NewRuntime(RuntimeOptions{Redact: redact})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			_, err = r.Eval(t.Context(), "await inputs.fn()", map[string]any{"fn": fn})
			var ev *EvalError
			if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime {
				t.Fatalf("expected runtime error, got %v", err)
			}
			if !tc.validate && (!errors.Is(err, ErrInvalidArgument) || !errors.Is(err, cause)) {
				t.Fatalf("lost handler cause: %v", err)
			}
			msg := BoundArgumentDiagnostic(ev.Message, redact(ev.Message))
			if len(msg) > maxArgumentBytes || !utf8.ValidString(msg) || strings.Contains(msg, "private") ||
				!strings.Contains(msg, "op-***") || !strings.Contains(msg, "bad %s ***读") ||
				!strings.HasSuffix(msg, "help() to inspect available operations)") {
				t.Errorf("unsafe or incomplete diagnostic (%d bytes): %q", len(msg), msg)
			}
			got := mustEval(t, r, `String(_error).includes("private") || String(_error).length > 512`, nil)
			if got.Value != false {
				t.Errorf("live error was not scrubbed before clipping: %v", got.Value)
			}
		})
	}
}
