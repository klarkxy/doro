package engine

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestSyncHostContextPreservesDeadlineExceededAfterFinish(t *testing.T) {
	parent, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	sc := &syncHostContext{
		parent:   parent,
		deadline: time.Now().Add(-time.Second),
		timed:    true,
	}
	sc.tok.active.Store(true)

	if err := sc.Err(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Err() before finish = %v, want DeadlineExceeded", err)
	}
	sc.finish()
	if err := sc.Err(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Err() after finish = %v, want DeadlineExceeded", err)
	}
}

func TestNonSampledSurrogateKeyDoesNotRunEarlierGetterTwice(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{SamplePreviews: false})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	mustEval(t, r, `
		let reads = 0;
		const obj = {
			get a() { reads++; return 1; },
			["\ud800"]: 2,
			["\ufffd"]: 3,
		};
		obj`, nil)
	got := mustEval(t, r, `reads`, nil)
	if got.Value != int64(1) {
		t.Fatalf("earlier getter ran %v times, want 1", got.Value)
	}
}

func TestSettledPromiseFastPathBindsUnderscoreBeforeGetterMicrotask(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{SamplePreviews: false})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	mustEval(t, r, `
		globalThis.__observedUnderscore = "unset";
		const res = {
			get v() {
				Promise.resolve().then(() => {
					globalThis.__observedUnderscore = typeof _ === "object" && _ !== null ? "bound" : String(_);
				});
				return 42;
			}
		};
		res`, nil)
	got := mustEval(t, r, `globalThis.__observedUnderscore`, nil)
	if got.Value != "bound" {
		t.Fatalf("getter microtask observed _ = %#v, want \"bound\"", got.Value)
	}
}

func TestPrepareInputsChargesEmptyMapWhenMaxBytesIsOne(t *testing.T) {
	if _, err := prepareInputs(map[string]any{}, InputLimits{MaxBytes: 1}); !errors.Is(err, ErrInputSizeExceeded) {
		t.Fatalf("prepareInputs(empty map, MaxBytes=1) err = %v, want ErrInputSizeExceeded", err)
	}
	if _, err := prepareInputs(nil, InputLimits{MaxBytes: 1}); err != nil {
		t.Fatalf("prepareInputs(nil, MaxBytes=1) err = %v, want nil", err)
	}
}
