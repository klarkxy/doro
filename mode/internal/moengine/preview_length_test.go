package moengine

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"
	"weak"

	"github.com/MoeForge/moejs"
)

func TestImportedPreviewCheckpoints(t *testing.T) {
	// Force a four-byte rune across a checkpoint. Include malformed bytes
	// so range and the existing Go-to-JS counting rule stay consistent.
	text := strings.Repeat("a", (32<<10)-1) + "😀" + strings.Repeat("界😀\xff", 20000)
	polls := 0
	n, ok := countImportedUnits(text, func() bool {
		polls++
		return false
	})
	if !ok || n != (32<<10)-1+2+4*20000 || polls < 3 {
		t.Fatalf("units=%d polls=%d ok=%v", n, polls, ok)
	}
	polls = 0
	n, ok = countImportedUnits(text, func() bool {
		polls++
		return polls == 2
	})
	if ok || n != 0 || polls != 2 {
		t.Fatalf("partial count published: units=%d polls=%d ok=%v", n, polls, ok)
	}
}

func TestPreviewLengthFastPaths(t *testing.T) {
	vm := moejs.NewRuntime(moejs.Options{MutableIntrinsics: true})
	r := Runtime{samplePreviews: true, maxResultBytes: 64}
	ascii := mustRunScript(t, vm, `"a".repeat(100000)`)
	_, _, w := r.stringEdges(ascii.AsString(), 64, nil)
	if w.total != 100000 {
		t.Fatalf("native ASCII length not available at the edges: %+v", w)
	}

	jsVal := moejs.String(strings.Repeat("😀", 50000))
	otherVal := moejs.String(strings.Repeat("a", 200000))
	js := jsVal.AsString()
	other := otherVal.AsString()
	got := r.buildResult(vm, jsVal)
	if got.Coverage.Total != 100000 {
		t.Fatal(got)
	}
	got.ResultRef = "_1"
	r.rememberPreviewLength(jsVal, got)
	runtime.GC() // the live binding must still hit after collection
	// Mark closed to distinguish cache hits from fresh reads.
	r.closed.Store(true)
	if n, ok := r.importedPreviewUnits(js, nil); !ok || n != 100000 {
		t.Fatalf("repeated import: %d %v", n, ok)
	}
	if _, ok := r.importedPreviewUnits(other, nil); ok {
		t.Fatal("different import reused the previous count while closed")
	}
	r.rememberPreviewLength(moejs.Undefined(), ExecResult{})
	if _, ok := r.importedPreviewUnits(js, nil); ok {
		t.Fatal("count retained past a different result")
	}
	r.closed.Store(false)
	if n, ok := r.importedPreviewUnits(other, nil); !ok || n != 200000 {
		t.Fatalf("MoeJS O(1) string length: %d %v", n, ok)
	}
}

func TestPreviewLengthReleasedAfterFailedTurn(t *testing.T) {
	for _, kind := range []ErrorKind{ErrKindRuntime, ErrKindInterrupted} {
		t.Run(string(kind), func(t *testing.T) {
			r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: 64})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			cached := func() bool {
				ch := make(chan bool, 1)
				if !r.loop.RunOnLoop(func(*moejs.Runtime) { ch <- r.lastPreviewLength.identity.Value() != nil }) {
					t.Fatal("loop closed")
				}
				return <-ch
			}
			mustEval(t, r, "inputs.text", map[string]any{"text": strings.Repeat("界", 50000)})
			if !cached() {
				t.Fatal("expected a cached import")
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			stop := NewSyncFunc("stop", func(context.Context, []any) (any, error) {
				cancel()
				return nil, nil
			})
			end := `throw Error("failed")`
			if kind == ErrKindInterrupted {
				end = `inputs.stop(); await new Promise(() => {})`
			}
			_, err = r.Eval(ctx, `globalThis._ = undefined; delete globalThis._1; `+end, map[string]any{"stop": stop})
			var ev *EvalError
			if !errors.As(err, &ev) || ev.Kind != kind || ev.Stuck {
				t.Fatalf("expected %s, got %v", kind, err)
			}
			if cached() {
				t.Fatal("failed turn retained the deleted import")
			}
		})
	}
}

func TestCancelImportedPreviewKeepsSession(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var r *Runtime
	var err error
	edges := 0
	r, err = NewRuntime(RuntimeOptions{
		SamplePreviews: true, MaxResultBytes: 64,
		Redact: func(s string) string { return s },
		RedactPreviewEdge: func(s string, tail bool) (string, bool) {
			edges++
			if edges == 1 {
				// Synchronize with the real interrupt watcher while still
				// in the first callback, without relying on a slow redactor.
				scope := r.getScope(r.loop.CurrentExecScope())
				stopped := make(chan struct{})
				unregister := scope.registerHostCancel(func() { close(stopped) })
				defer unregister()
				cancel()
				select {
				case <-stopped:
				case <-time.After(2 * time.Second):
					t.Error("scope cancellation never reached the loop")
				}
			}
			return s, false
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	const count = 250000
	mustEval(t, r, "const saved=inputs.text; 7", map[string]any{"text": strings.Repeat("界😀", count)})
	got, err := r.Eval(ctx, "await Promise.resolve(saved)", nil)
	var ev *EvalError
	if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted || ev.Stuck || !ev.Started || got.HasResult || edges != 1 {
		t.Fatalf("expected a soft interrupt after one edge: %+v %+v edges=%d", got, err, edges)
	}
	if v := mustEval(t, r, `[_, typeof _2].join("|")`, nil); v.Value != "7|undefined" {
		t.Fatalf("canceled preview changed history: %+v", v)
	}
	for range 2 {
		if v := mustEval(t, r, "saved", nil); v.Coverage.Total != 3*count || !v.Truncated || v.ResultRef == "" {
			t.Fatalf("cannot recover saved string: %+v", v)
		}
	}
}

func TestPreviewLengthReleasedAfterBackgroundDelete(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: 64})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	// Allocate inside the host call so the timer's inputs cannot retain
	// the text. Observe the backing allocation without keeping it alive.
	var data weak.Pointer[byte]
	generate := NewSyncFunc("generate", func(context.Context, []any) (any, error) {
		text := strings.Repeat("界😀", 100000)
		data = weak.Make(unsafe.StringData(text))
		return text, nil
	})
	dropped := make(chan bool, 1)
	done := NewSyncFunc("done", func(_ context.Context, args []any) (any, error) {
		dropped <- args[0] == true
		return nil, nil
	})
	got := mustEval(t, r, `setTimeout(() => {
		const published = typeof _1 === "string" && _ === _1;
		globalThis._ = undefined;
		delete globalThis._1;
		inputs.done(published && _ === undefined && typeof _1 === "undefined");
	}, 0); inputs.generate()`, map[string]any{"generate": generate, "done": done})
	if got.ResultRef != "_1" || got.Coverage.Total != 300000 {
		t.Fatalf("expected a sampled import: %+v", got)
	}
	select {
	case ok := <-dropped:
		if !ok {
			t.Fatal("timer did not remove both bindings")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timer did not finish")
	}
	// Allow the callback to unwind and release MoeJS interpreter scratch slots
	// without submitting another turn (verifying lastPreviewLength does not retain).
	idle := make(chan struct{})
	if !r.loop.RunOnLoop(func(vm *moejs.Runtime) {
		vm.Realm().ReleaseScratch()
		close(idle)
	}) {
		t.Fatal("loop closed")
	}
	<-idle
	for range 5 {
		runtime.GC()
		if data.Value() == nil {
			return
		}
	}
	t.Fatal("idle runtime retained the deleted string")
}

func TestPreviewCancelDuringFirstMask(t *testing.T) {
	for _, code := range []string{`"a".repeat(20000)`, `await Promise.resolve("界".repeat(20000))`, `[inputs.text]`} {
		t.Run(code, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var heads, tails, whole int
			r, err := NewRuntime(RuntimeOptions{
				SamplePreviews: true, MaxResultBytes: 64,
				Redact: func(s string) string {
					whole++
					return s
				},
				RedactPreviewEdge: func(s string, tail bool) (string, bool) {
					if tail {
						tails++
					} else {
						heads++
						cancel() // do not wait for the interrupt watcher
					}
					return s, false
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			mustEval(t, r, "7", nil)
			// The setup turn may now redact numeric literals too. Count
			// only the calls made while building the canceled preview.
			whole = 0
			got, err := r.Eval(ctx, code, map[string]any{"text": strings.Repeat("界", 20000)})
			var ev *EvalError
			if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted || ev.Stuck || got.HasResult ||
				heads != 1 || tails != 0 || whole != 0 {
				t.Fatalf("unexpected result %+v err=%v head=%d tail=%d whole=%d", got, err, heads, tails, whole)
			}
			if v := mustEval(t, r, `_ === 7 && typeof _2 === "undefined"`, nil); v.Value != true {
				t.Fatalf("canceled preview changed history: %+v", v)
			}
		})
	}
}
