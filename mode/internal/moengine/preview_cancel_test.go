package moengine

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moejs"
)

func TestDetachedPreviewStopsAfterFirstEdge(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release := make(chan struct{})
	edges := 0
	r, err := NewRuntime(RuntimeOptions{
		SamplePreviews: true, MaxResultBytes: 64, InterruptGrace: 20 * time.Millisecond,
		Redact: func(s string) string { return s },
		RedactPreviewEdge: func(s string, tail bool) (string, bool) {
			edges++
			if !tail {
				cancel()
				<-release
			}
			return s, false
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	got, err := r.Eval(ctx, "inputs.text", map[string]any{"text": strings.Repeat("界", 100000)})
	// Eval has already unregistered the interrupted scope, but the runtime
	// itself is still open. Let the callback resume and drain the loop.
	close(release)
	var ev *EvalError
	if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted || !ev.Stuck || got.HasResult {
		t.Fatalf("expected a detached turn, got %+v, %v", got, err)
	}
	idle := make(chan struct{})
	if !r.loop.RunOnLoop(func(*moejs.Runtime) { close(idle) }) {
		t.Fatal("loop closed")
	}
	select {
	case <-idle:
	case <-time.After(2 * time.Second):
		t.Fatal("preview did not unwind")
	}
	if edges != 1 {
		t.Fatalf("detached preview invoked %d edge callbacks", edges)
	}
}

func TestPreviewCancelDuringWholeField(t *testing.T) {
	for _, code := range []string{
		`["first", "later"]`, `({first:"later", second:"later"})`,
		`({a:["first", "later"], b:"later"})`,
		`[undefined, "first", "later"]`, `({first:undefined, second:"later"})`,
	} {
		t.Run(code, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var calls []string
			r, err := NewRuntime(RuntimeOptions{
				SamplePreviews: true, MaxResultBytes: 64,
				Redact: func(s string) string {
					calls = append(calls, s)
					if s == "first" {
						cancel()
					}
					return s
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			mustEval(t, r, "7", nil)
			got, err := r.Eval(ctx, code, nil)
			var ev *EvalError
			if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted || ev.Stuck || got.HasResult ||
				len(calls) == 0 || calls[len(calls)-1] != "first" {
				t.Fatalf("result=%+v err=%v callbacks=%q", got, err, calls)
			}
			if v := mustEval(t, r, `_ === 7 && typeof _2 === "undefined"`, nil); v.Value != true {
				t.Fatalf("interrupted turn changed history: %+v", v)
			}
		})
	}
}

func TestPreviewCancelWinsOverThenThrow(t *testing.T) {
	// Let the loop observe synchronous cancellation before the watcher runs.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, err := NewRuntime(RuntimeOptions{
		SamplePreviews: true, MaxResultBytes: 64,
		Redact: func(s string) string { return s },
		RedactPreviewEdge: func(s string, tail bool) (string, bool) {
			cancel()
			return s, false
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got, err := r.Eval(ctx, `
		const original = Promise.prototype.then;
		Promise.prototype.then = function(resolve) {
			Promise.prototype.then = original;
			resolve("a".repeat(20000));
			throw Error("after preview");
		};
		1`, nil)
	var ev *EvalError
	if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted || ev.Stuck || got.HasResult || !errors.Is(err, context.Canceled) {
		t.Fatalf("throw replaced interrupt: %+v %v", got, err)
	}
	if v := mustEval(t, r, `typeof _1 === "undefined"`, nil); v.Value != true {
		t.Fatalf("interrupted result was recorded: %+v", v)
	}
}
