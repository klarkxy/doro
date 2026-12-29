package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moejs"
)

type hostNilError struct{ cause error }

func (*hostNilError) Error() string   { return "nil host error" }
func (e *hostNilError) Unwrap() error { return e.cause }
func (e *hostNilError) Is(error) bool { panic("called Is on typed nil") }
func (e *hostNilError) As(any) bool   { panic("called As on typed nil") }

func TestAsyncArgumentWithTypedNilBranch(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	detail := &InputError{Category: ErrInvalidArgument, Path: "arg[0].private", Message: "expected text"}
	var empty *hostNilError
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
	var matched *hostNilError
	var absent *moejs.Exception
	if !errors.As(err, &matched) || matched != nil || errors.As(err, &absent) {
		t.Fatal("unexpected type matching for a typed nil branch")
	}
	got, err := r.Eval(ctx, "try { await inputs.fn() } catch (e) { return e instanceof GoError }", inputs)
	if err != nil || got.Value != true {
		t.Fatalf("next call did not reject normally: %v, %v", got.Value, err)
	}
}

type batchSliceErr []byte

func (batchSliceErr) Error() string { return "leaf" }

type wrapSliceErr []error

func (wrapSliceErr) Error() string     { return "wrap-slice" }
func (w wrapSliceErr) Unwrap() []error { return w }

type capSliceWrapErr []error

func (capSliceWrapErr) Error() string   { return "cap-slice" }
func (w capSliceWrapErr) Unwrap() error { return w[:cap(w)][cap(w)-1] }

type fnWrapErr func() error

func (fnWrapErr) Error() string   { return "fn-wrap" }
func (f fnWrapErr) Unwrap() error { return f() }

type sliceStructWrapErr struct {
	pad []byte
	err error
}

func (sliceStructWrapErr) Error() string   { return "slice-struct" }
func (s sliceStructWrapErr) Unwrap() error { return s.err }

type nilExitAsError struct{}

func (nilExitAsError) Error() string { return "custom nil exit match" }
func (nilExitAsError) As(target any) bool {
	if p, ok := target.(**exitRequestError); ok {
		*p = nil
		return true
	}
	return false
}

func TestSyncFuncWithTypedNilBranch(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	detail := &InputError{Category: ErrInvalidArgument, Path: "arg[0].private", Message: "expected text"}
	var empty *hostNilError
	failure := errors.Join(detail, empty)
	fn := NewSyncFunc("checkSync", func(context.Context, []any) (any, error) { return nil, failure })
	nilAs := NewSyncFunc("nilAs", func(context.Context, []any) (any, error) { return nil, nilExitAsError{} })
	exitJoin := NewSyncFunc("exitJoin", func(ctx context.Context, _ []any) (any, error) {
		return nil, errors.Join(RequestExit(ctx, 19), empty)
	})
	inputs := map[string]any{"fn": fn, "nilAs": nilAs, "exitJoin": exitJoin}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	_, err = r.Eval(ctx, "inputs.fn()", inputs)
	var ev *EvalError
	if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime || !strings.Contains(ev.Message, "help()") ||
		strings.Contains(ev.Message, "private") {
		t.Fatalf("expected sync typed-nil error delivered safely, got %v", err)
	}
	if !errors.Is(err, failure) || !errors.Is(err, detail) || !errors.Is(err, ErrInvalidArgument) ||
		!errors.Is(err, empty) || errors.Is(err, context.Canceled) {
		t.Fatal("lost or misclassified sync joined host error with typed nil")
	}
	got, err := r.Eval(ctx, "try { inputs.fn() } catch (e) { return e instanceof GoError }", inputs)
	if err != nil || got.Value != true {
		t.Fatalf("sync typed-nil call did not throw GoError: %v, %v", got.Value, err)
	}

	// Custom error whose As() matches *exitRequestError with a nil pointer must be
	// delivered as a normal catchable GoError rather than panicking.
	gotNilAs, err := r.Eval(ctx, "try { inputs.nilAs() } catch (e) { return e instanceof GoError }", inputs)
	if err != nil || gotNilAs.Value != true {
		t.Fatalf("nilExitAsError did not throw catchable GoError: %v, %v", gotNilAs.Value, err)
	}

	// Joined RequestExit + typed-nil error must still exit cleanly without panicking.
	exitRes, err := r.Eval(ctx, "inputs.exitJoin()", inputs)
	if err != nil || !exitRes.ExitRequested || exitRes.ExitCode != 19 {
		t.Fatalf("joined RequestExit + typed-nil = (%+v, %v), want ExitRequested=true ExitCode=19", exitRes, err)
	}

	// 70-layer wrapped RequestExit AND mixed stale+active joined RequestExit must still exit cleanly.
	var staleExitErr error
	captureStale := NewSyncFunc("captureStale", func(ctx context.Context, _ []any) (any, error) {
		staleExitErr = RequestExit(ctx, 99)
		return "ok", nil
	})
	deepExit := NewSyncFunc("deepExit", func(ctx context.Context, _ []any) (any, error) {
		e := RequestExit(ctx, 27)
		for range 70 {
			e = fmt.Errorf("layer: %w", e)
		}
		return nil, e
	})
	mixedExit := NewSyncFunc("mixedExit", func(ctx context.Context, _ []any) (any, error) {
		return nil, errors.Join(staleExitErr, RequestExit(ctx, 31))
	})
	moreInputs := map[string]any{"captureStale": captureStale, "deepExit": deepExit, "mixedExit": mixedExit}
	if _, err := r.Eval(ctx, "inputs.captureStale()", moreInputs); err != nil {
		t.Fatalf("captureStale: %v", err)
	}
	deepRes, err := r.Eval(ctx, `try { inputs.deepExit() } catch (e) {} return "continued"`, moreInputs)
	if err != nil || !deepRes.ExitRequested || deepRes.ExitCode != 27 {
		t.Fatalf("70-layer wrapped RequestExit = (%+v, %v), want ExitRequested=true ExitCode=27", deepRes, err)
	}
	mixedRes, err := r.Eval(ctx, `try { inputs.mixedExit() } catch (e) {} return "continued"`, moreInputs)
	if err != nil || !mixedRes.ExitRequested || mixedRes.ExitCode != 31 {
		t.Fatalf("mixed stale+active RequestExit = (%+v, %v), want ExitRequested=true ExitCode=31", mixedRes, err)
	}

	// Wide errors.Join with >65536 non-comparable leaf errors before a valid RequestExit must still exit.
	wideExit := NewSyncFunc("wideExit", func(ctx context.Context, _ []any) (any, error) {
		errs := make([]error, 65538)
		for i := 0; i < 65537; i++ {
			errs[i] = batchSliceErr(nil)
		}
		errs[65537] = RequestExit(ctx, 37)
		return nil, errors.Join(errs...)
	})
	wideRes, err := r.Eval(ctx, `try { inputs.wideExit() } catch (e) {} return "continued"`, map[string]any{"wideExit": wideExit})
	if err != nil || !wideRes.ExitRequested || wideRes.ExitCode != 37 {
		t.Fatalf("wide non-comparable errors.Join RequestExit = (%+v, %v), want ExitRequested=true ExitCode=37", wideRes, err)
	}

	// Deep (>1024) slice-wrapper chain sharing a node with a shallow path must still exit.
	deepSharedExit := NewSyncFunc("deepSharedExit", func(ctx context.Context, _ []any) (any, error) {
		shared := errors.Join(wrapSliceErr{RequestExit(ctx, 41)})
		var deep error = shared
		for range 1030 {
			deep = wrapSliceErr{deep}
		}
		return nil, errors.Join(deep, shared)
	})
	dsRes, err := r.Eval(ctx, `try { inputs.deepSharedExit() } catch (e) {} return "continued"`, map[string]any{"deepSharedExit": deepSharedExit})
	if err != nil || !dsRes.ExitRequested || dsRes.ExitCode != 41 {
		t.Fatalf("deep shared slice-wrapper RequestExit = (%+v, %v), want ExitRequested=true ExitCode=41", dsRes, err)
	}

	// Distinct-cap slices sharing the same backing pointer and length must not collide.
	capSliceExit := NewSyncFunc("capSliceExit", func(ctx context.Context, _ []any) (any, error) {
		backing := capSliceWrapErr{staleExitErr, RequestExit(ctx, 43)}
		return nil, errors.Join(backing[:1:1], backing[:1:2])
	})
	capRes, err := r.Eval(ctx, `try { inputs.capSliceExit() } catch (e) {} return "continued"`, map[string]any{"capSliceExit": capSliceExit})
	if err != nil || !capRes.ExitRequested || capRes.ExitCode != 43 {
		t.Fatalf("distinct-cap slice wrapper RequestExit = (%+v, %v), want ExitRequested=true ExitCode=43", capRes, err)
	}

	// Distinct closures from the same function literal must not collide on code pointer.
	closureExit := NewSyncFunc("closureExit", func(ctx context.Context, _ []any) (any, error) {
		targets := []error{staleExitErr, RequestExit(ctx, 45)}
		wrappers := make([]error, 0, len(targets))
		for _, target := range targets {
			tErr := target
			wrappers = append(wrappers, fnWrapErr(func() error { return tErr }))
		}
		return nil, errors.Join(wrappers...)
	})
	clRes, err := r.Eval(ctx, `try { inputs.closureExit() } catch (e) {} return "continued"`, map[string]any{"closureExit": closureExit})
	if err != nil || !clRes.ExitRequested || clRes.ExitCode != 45 {
		t.Fatalf("distinct closure wrapper RequestExit = (%+v, %v), want ExitRequested=true ExitCode=45", clRes, err)
	}

	// Deep (>1024) non-comparable struct containing a slice field with no shallow path must still exit.
	deepStructExit := NewSyncFunc("deepStructExit", func(ctx context.Context, _ []any) (any, error) {
		e := RequestExit(ctx, 47)
		pad := []byte("tag")
		for range 1200 {
			e = sliceStructWrapErr{pad: pad, err: e}
		}
		return nil, e
	})
	dstRes, err := r.Eval(ctx, `try { inputs.deepStructExit() } catch (e) {} return "continued"`, map[string]any{"deepStructExit": deepStructExit})
	if err != nil || !dstRes.ExitRequested || dstRes.ExitCode != 47 {
		t.Fatalf("deep non-comparable struct wrapper RequestExit = (%+v, %v), want ExitRequested=true ExitCode=47", dstRes, err)
	}
}

type hostClassifiedError struct {
	exception *moejs.Exception
	detail    *InputError
}

func (e *hostClassifiedError) Error() string        { return e.exception.Error() }
func (e *hostClassifiedError) Unwrap() error        { return e.exception }
func (e *hostClassifiedError) Is(target error) bool { return target == ErrInvalidArgument }
func (e *hostClassifiedError) As(target any) bool {
	p, ok := target.(**InputError)
	if ok {
		*p = e.detail
	}
	return ok
}

func TestHostExceptionPreservesWrapperMatching(t *testing.T) {
	foreign := moejs.NewRuntime(moejs.Options{MutableIntrinsics: true})
	installGoError(foreign.Realm())
	_, thrown := runForeignScript(t, foreign, `
		var reads = 0
		const bad = new GoError("foreign")
		bad.toString = () => { reads++; return "foreign" }
		Object.defineProperty(bad, "value", {get() { reads++ }})
		throw bad
	`)
	ex, ok := thrown.(*moejs.Exception)
	if !ok {
		t.Fatalf("expected a foreign exception: %v", thrown)
	}
	failure := &hostClassifiedError{exception: ex, detail: &InputError{Message: "custom detail"}}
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
	var matched *hostClassifiedError
	var detail *InputError
	var nested *moejs.Exception
	if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime || !strings.Contains(ev.Message, "help()") ||
		!errors.Is(err, ErrInvalidArgument) || !errors.Is(err, failure) {
		t.Errorf("lost classification or identity: %v", err)
	}
	if !errors.As(err, &matched) || matched != failure || !errors.As(err, &detail) || detail != failure.detail {
		t.Error("lost the original wrapper type or its custom As result")
	}
	readsVal := getGlobal(foreign.Realm(), "reads")
	reads, _ := valueToInt64(readsVal)
	if !errors.As(err, &nested) || nested != ex || errors.Is(err, context.Canceled) || reads != 0 {
		t.Errorf("lost the nested exception or re-entered the foreign VM (reads=%d)", reads)
	}
}

func TestDetachedErrorMappingPreservesScriptStack(t *testing.T) {
	vm := moejs.NewRuntime(moejs.Options{MutableIntrinsics: true})
	sc, err := moejs.CompileScript("test.js", "throw new Error('script')")
	if err != nil {
		t.Fatal(err)
	}
	_, thrown := vm.RunScript(sc)
	ex, ok := thrown.(*moejs.Exception)
	if !ok {
		t.Fatalf("expected a script error, got %v", thrown)
	}
	if ex.Stack == "" {
		ex.Stack = vm.StackTrace(ex)
	}
	// Source mapping also runs independently of a bound event loop.
	r := new(Runtime)
	ev := r.mapRuntimeError("test.js", ex)
	if ev.Message != "Error: script" || len(ev.Stack) == 0 || ev.Stack[0].Filename != "test.js" {
		t.Fatalf("lost script error or stack: %+v", ev)
	}
}
